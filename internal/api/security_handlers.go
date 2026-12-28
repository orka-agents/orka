package api

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	apiBooleanTrue                = "true"
	repositorySecurityTaskCreator = "repository-security"
)

type CreateRepositoryScanRequest struct {
	Name      string                          `json:"name"`
	Namespace string                          `json:"namespace"`
	Metadata  MetadataRequest                 `json:"metadata"`
	Spec      corev1alpha1.RepositoryScanSpec `json:"spec"`
}

type UpdateRepositoryScanRequest struct {
	Spec corev1alpha1.RepositoryScanSpec `json:"spec"`
}

type UpdateThreatModelRequest struct {
	Content         string `json:"content"`
	Source          string `json:"source,omitempty"`
	ExpectedVersion *int64 `json:"expectedVersion,omitempty"`
}

const (
	sourceProviderGitHub        = "github"
	securityScanRunPhasePending = "pending"
	securityScanRunPhaseRunning = "running"

	findingStateOpen         = "open"
	findingStateDismissed    = "dismissed"
	findingStatePatchPending = "patch_pending"
	findingStatePatchReady   = "patch_ready"
	findingStatePROpen       = "pr_open"

	patchProposalStatusPROpened  = "pr_opened"
	patchProposalStatusSucceeded = "succeeded"
)

func (h *Handlers) normalizeRepositoryScanSpec(spec *corev1alpha1.RepositoryScanSpec) {
	if spec.Provider == "" {
		spec.Provider = sourceProviderGitHub
	}
	if spec.ValidationMode == "" {
		spec.ValidationMode = "light"
	}
	if spec.Owner == "" || spec.Repository == "" {
		owner, repo := security.ParseRepositoryURL(spec.RepoURL)
		if spec.Owner == "" {
			spec.Owner = owner
		}
		if spec.Repository == "" {
			spec.Repository = repo
		}
	}
	if spec.PRBaseBranch == "" && spec.Branch != "" {
		spec.PRBaseBranch = spec.Branch
	}
}

func validateRepositoryScanSpecValues(spec corev1alpha1.RepositoryScanSpec) error {
	for _, limit := range []struct {
		path  string
		value *int32
	}{
		{path: "spec.historyDays", value: spec.HistoryDays},
		{path: "spec.maxFindingsPerRun", value: spec.MaxFindingsPerRun},
		{path: "spec.validationMaxFindingsPerRun", value: spec.ValidationMaxFindingsPerRun},
	} {
		if limit.value != nil && *limit.value < 0 {
			return fiber.NewError(fiber.StatusBadRequest, limit.path+" must not be negative")
		}
	}
	if spec.Schedule != "" {
		if _, err := controller.ParseRepositoryScanSchedule(spec.Schedule); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("spec.schedule is invalid: %v", err))
		}
	}
	if spec.PatchVerification != nil {
		profile := strings.TrimSpace(spec.PatchVerification.Profile)
		image := strings.TrimSpace(spec.PatchVerification.Image)
		command := strings.TrimSpace(spec.PatchVerification.Command)
		if profile != "" {
			if image != "" || command != "" {
				return fiber.NewError(fiber.StatusBadRequest, "spec.patchVerification.profile is mutually exclusive with image and command")
			}
		} else {
			if !tools.ValidRepositoryValidationImage(image) {
				return fiber.NewError(fiber.StatusBadRequest, "spec.patchVerification.image must be a digest-pinned OCI image reference with sha256")
			}
			if command == "" {
				return fiber.NewError(fiber.StatusBadRequest, "spec.patchVerification.command is required")
			}
		}
		if dep := spec.PatchVerification.DependencyResolution; dep != nil {
			if err := security.ValidateDependencyResolutionPolicy(security.DependencyResolutionPolicy{
				Ecosystem:       dep.Ecosystem,
				MirrorURL:       dep.MirrorURL,
				ResolverImage:   dep.ResolverImage,
				BundleClaimName: dep.BundleClaimName,
			}); err != nil {
				return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("spec.patchVerification.dependencyResolution is invalid: %v", err))
			}
			if dep.Timeout != nil && (dep.Timeout.Duration < time.Second || dep.Timeout.Duration > 30*time.Minute) {
				return fiber.NewError(fiber.StatusBadRequest, "spec.patchVerification.dependencyResolution.timeout must be between 1s and 30m")
			}
		}
	}
	if spec.PoCExecution != nil {
		image := strings.TrimSpace(spec.PoCExecution.Image)
		if image == "" && spec.PatchVerification != nil && strings.TrimSpace(spec.PatchVerification.Profile) == "" {
			image = strings.TrimSpace(spec.PatchVerification.Image)
		}
		if !tools.ValidRepositoryValidationImage(image) {
			return fiber.NewError(fiber.StatusBadRequest, "spec.pocExecution.image (or explicit spec.patchVerification.image) must be a digest-pinned OCI image reference with sha256")
		}
		for _, harness := range spec.PoCExecution.AllowedHarnesses {
			if !security.ValidPoCHarness(harness) {
				return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("spec.pocExecution.allowedHarnesses contains unsupported harness %q", harness))
			}
		}
		if spec.PoCExecution.Timeout != nil && spec.PoCExecution.Timeout.Duration < time.Second {
			return fiber.NewError(fiber.StatusBadRequest, "spec.pocExecution.timeout must be at least 1s")
		}
		if spec.PoCExecution.SandboxWorkspaceClassRef != nil && strings.TrimSpace(spec.PoCExecution.SandboxWorkspaceClassRef.Name) == "" {
			return fiber.NewError(fiber.StatusBadRequest, "spec.pocExecution.sandboxWorkspaceClassRef.name is required")
		}
	}
	return nil
}

func (h *Handlers) validateRepositoryScanAgentRuntimes(ctx context.Context, namespace string, spec corev1alpha1.RepositoryScanSpec) error {
	refs := []struct {
		field string
		ref   *corev1alpha1.AgentReference
	}{
		{field: "spec.analysisAgentRef", ref: &spec.AnalysisAgentRef},
		{field: "spec.scoutAgentRef", ref: spec.ScoutAgentRef},
		{field: "spec.validationAgentRef", ref: spec.ValidationAgentRef},
		{field: "spec.patchAgentRef", ref: spec.PatchAgentRef},
	}
	for _, candidate := range refs {
		if candidate.ref == nil || strings.TrimSpace(candidate.ref.Name) == "" {
			continue
		}
		isEffectiveValidationAgent := candidate.field == "spec.validationAgentRef" ||
			(candidate.field == "spec.analysisAgentRef" && (spec.ValidationAgentRef == nil || strings.TrimSpace(spec.ValidationAgentRef.Name) == ""))
		hasSandboxWorkspace := spec.PoCExecution != nil && spec.PoCExecution.SandboxWorkspaceClassRef != nil
		agentNamespace := strings.TrimSpace(candidate.ref.Namespace)
		crossNamespace := agentNamespace != "" && agentNamespace != namespace
		if crossNamespace && (!hasSandboxWorkspace || !isEffectiveValidationAgent) {
			continue
		}
		lookupNS := namespace
		if agentNamespace != "" {
			lookupNS = agentNamespace
		}
		var agent corev1alpha1.Agent
		if err := h.client.Get(ctx, types.NamespacedName{Name: candidate.ref.Name, Namespace: lookupNS}, &agent); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get agent %q: %v", candidate.ref.Name, err))
		}
		agentRuntime := agent.Spec.Runtime
		if !crossNamespace {
			if agentRuntime == nil || (strings.TrimSpace(string(agentRuntime.Type)) == "" && (agentRuntime.RuntimeRef == nil || strings.TrimSpace(agentRuntime.RuntimeRef.Name) == "")) {
				return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("%s agent %q has no runtime configured; repository scans run type: agent tasks, so the Agent must set spec.runtime.type or spec.runtime.runtimeRef", candidate.field, candidate.ref.Name))
			}
		}
		if hasSandboxWorkspace && isEffectiveValidationAgent &&
			agentRuntime != nil && agentRuntime.RuntimeRef != nil && strings.TrimSpace(agentRuntime.RuntimeRef.Name) != "" {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("spec.pocExecution.sandboxWorkspaceClassRef cannot be used with external runtimeRef on %s agent %q", candidate.field, candidate.ref.Name))
		}
	}
	return nil
}

func (h *Handlers) ensureSecurityStore() error {
	if h.securityStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "security store not configured")
	}
	return nil
}

func repositoryScanValidationExecution(scan *corev1alpha1.RepositoryScan) *corev1alpha1.ExecutionSpec {
	if scan == nil || scan.Spec.PoCExecution == nil || scan.Spec.PoCExecution.SandboxWorkspaceClassRef == nil {
		return nil
	}
	return &corev1alpha1.ExecutionSpec{
		Workspace: &corev1alpha1.ExecutionWorkspaceSpec{
			ClassRef: &corev1alpha1.WorkspaceClassReference{
				Name: strings.TrimSpace(scan.Spec.PoCExecution.SandboxWorkspaceClassRef.Name),
			},
		},
	}
}

func (h *Handlers) fetchRepositoryScan(ctx context.Context, namespace, name string) (*corev1alpha1.RepositoryScan, error) {
	scan := &corev1alpha1.RepositoryScan{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, scan); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fiber.NewError(fiber.StatusNotFound, "repository scan not found")
		}
		return nil, storageFailure(err, fmt.Sprintf("failed to get repository scan: %v", err))
	}
	return scan, nil
}

func (h *Handlers) ownerRefForRepositoryScan(scan *corev1alpha1.RepositoryScan) metav1.OwnerReference {
	return *metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind("RepositoryScan"))
}

func (h *Handlers) hasActiveSecurityScanPipelineTask(ctx context.Context, scan *corev1alpha1.RepositoryScan) (bool, error) {
	var tasks corev1alpha1.TaskList
	if err := h.client.List(ctx, &tasks,
		client.InNamespace(scan.Namespace),
		client.MatchingLabels(map[string]string{labels.LabelSecurityTarget: labels.SelectorValue(scan.Name)}),
	); err != nil {
		return false, storageFailure(err, fmt.Sprintf("failed to list scan tasks: %v", err))
	}
	current, err := security.CurrentRepositoryScanTasks(ctx, h.securityStore, scan, tasks.Items)
	if err != nil {
		return false, err
	}
	tasks.Items = current

	for i := range tasks.Items {
		task := &tasks.Items[i]
		stage := strings.TrimSpace(task.Labels[labels.LabelSecurityStage])
		if stage == security.StagePatch || stage == security.StagePatchVerify || stage == security.StageValidation || stage == security.StagePoCVerify {
			continue
		}
		if task.Status.Phase.IsActiveOrUnset() || task.Status.Phase == corev1alpha1.TaskPhaseScheduled {
			return true, nil
		}
	}
	return false, nil
}

func (h *Handlers) updateRepositoryScanRunStatus(ctx context.Context, scan *corev1alpha1.RepositoryScan, scanID, taskName string, resetBaseline bool) error {
	reader := h.apiReader
	if reader == nil {
		reader = h.client
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &corev1alpha1.RepositoryScan{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(scan), current); err != nil {
			return err
		}
		if current.UID != scan.UID {
			return fiber.NewError(fiber.StatusConflict, "repository scan changed before status update")
		}
		if current.Status.LastScanID != "" && current.Status.LastScanID != scan.Status.LastScanID && current.Status.LastScanID != scanID {
			return fiber.NewError(fiber.StatusConflict, "a newer scan run already owns repository scan status")
		}
		run, err := h.securityStore.GetScanRun(ctx, scan.Namespace, scanID)
		if err != nil {
			return err
		}
		if !security.ScanRunMatchesRepositoryScan(run, current) {
			return fiber.NewError(fiber.StatusConflict, "repository scan changed before status update")
		}
		if run.CancellationVersion != 0 {
			return fiber.NewError(fiber.StatusConflict, "scan run cancellation was requested before status update")
		}
		if run.Phase != securityScanRunPhasePending && run.Phase != securityScanRunPhaseRunning {
			return nil
		}
		before := current.DeepCopy()
		current.Status.Phase = "Scanning"
		current.Status.LastScanID = scanID
		current.Status.LastScanTaskName = taskName
		if resetBaseline {
			current.Status.LastProcessedCommit = ""
			current.Status.LastObservedHeadSHA = ""
		}
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "Scanning",
			Message:            "Security scan is running",
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: current.Generation,
		})
		if security.IsSuspended(current) {
			current.Status.Phase = "Suspended"
			meta.SetStatusCondition(&current.Status.Conditions, security.SuspendedCondition(current.Generation))
		}
		return h.client.Status().Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

func (h *Handlers) authorizeContextTokenRepositoryScanPolicyRefs(
	c fiber.Ctx,
	action string,
	namespace string,
	spec corev1alpha1.RepositoryScanSpec,
) error {
	if spec.CustomScanInstructionsRef != nil {
		if err := h.authorizeContextTokenPolicyConfigMapName(c, action+"CustomScanPolicy", namespace, spec.CustomScanInstructionsRef.Name); err != nil {
			return err
		}
	}
	if spec.FalsePositivePolicyRef != nil {
		if err := h.authorizeContextTokenPolicyConfigMapName(c, action+"FalsePositivePolicy", namespace, spec.FalsePositivePolicyRef.Name); err != nil {
			return err
		}
	}
	return nil
}

func authorizeContextTokenRepositoryScanPolicyRefsForUser(
	ui *UserInfo,
	cfg ContextTokenAuthorizationConfig,
	action string,
	namespace string,
	spec corev1alpha1.RepositoryScanSpec,
) error {
	if spec.CustomScanInstructionsRef != nil {
		if err := authorizeContextTokenPolicyConfigMapForUser(ui, cfg, action+"CustomScanPolicy", namespace, spec.CustomScanInstructionsRef.Name); err != nil {
			return err
		}
	}
	if spec.FalsePositivePolicyRef != nil {
		if err := authorizeContextTokenPolicyConfigMapForUser(ui, cfg, action+"FalsePositivePolicy", namespace, spec.FalsePositivePolicyRef.Name); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handlers) loadScannerPolicy(ctx context.Context, ui *UserInfo, namespace string, spec corev1alpha1.RepositoryScanSpec) (security.ScannerPolicy, error) {
	for _, ref := range []*corev1alpha1.PolicyConfigMapKeyRef{spec.CustomScanInstructionsRef, spec.FalsePositivePolicyRef} {
		if ref == nil || strings.TrimSpace(ref.Name) == "" {
			continue
		}
		if err := authorizeKubernetesResourceAction(ctx, h.clientset, ui,
			namespace, "get", "", "configmaps", strings.TrimSpace(ref.Name)); err != nil {
			return security.ScannerPolicy{}, err
		}
	}
	policy, err := security.LoadScannerPolicy(ctx, h.client, namespace, spec)
	if err != nil {
		return security.ScannerPolicy{}, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid repository scan policy: %v", err))
	}
	return policy, nil
}

func (h *Handlers) authorizeContextTokenRepositoryScanCredentialRefs(
	c fiber.Ctx,
	action string,
	namespace string,
	refs []repositoryScanCredentialRef,
) error {
	seen := map[string]struct{}{}
	for _, credential := range refs {
		name := ""
		if credential.ref != nil {
			name = strings.TrimSpace(credential.ref.Name)
		}
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if err := h.authorizeContextTokenGitCredentialSecretName(c, action+":"+credential.field, namespace, name); err != nil {
			return err
		}
	}
	return nil
}

func authorizeContextTokenRepositoryScanCredentialRefsForUser(
	ui *UserInfo,
	cfg ContextTokenAuthorizationConfig,
	action string,
	namespace string,
	refs []repositoryScanCredentialRef,
) error {
	seen := map[string]struct{}{}
	for _, credential := range refs {
		name := ""
		if credential.ref != nil {
			name = strings.TrimSpace(credential.ref.Name)
		}
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if err := authorizeContextTokenGitCredentialSecretForUser(ui, cfg, action+":"+credential.field, namespace, name); err != nil {
			return err
		}
	}
	return nil
}

//nolint:gocyclo // Keep scan policy checks adjacent to the run and Task they authorize.
func (h *Handlers) createSecurityScanRun(ctx context.Context, ui *UserInfo, scan *corev1alpha1.RepositoryScan, mode, baseCommit, headCommit string) (*store.ScanRun, error) {
	if err := h.ensureSecurityStore(); err != nil {
		return nil, err
	}
	staleStatus := false
	if scan.Status.LastScanID != "" {
		bound, err := h.securityStore.GetScanRun(ctx, scan.Namespace, scan.Status.LastScanID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		staleStatus = errors.Is(err, store.ErrNotFound) || !security.ScanRunMatchesRepositoryScan(bound, scan)
	}
	if staleStatus {
		baseCommit = ""
	}

	var threatModel string
	if model, err := h.securityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name); err == nil {
		threatModel = model.Content
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, storageFailure(err, fmt.Sprintf("failed to load threat model: %v", err))
	}

	if err := authorizeContextTokenRepositoryScanPolicyRefsForUser(ui, h.contextTokenAuthorization, "createSecurityScanTaskPolicy", scan.Namespace, scan.Spec); err != nil {
		return nil, err
	}
	policy, err := h.loadScannerPolicy(ctx, ui, scan.Namespace, scan.Spec)
	if err != nil {
		return nil, err
	}
	scanID := security.NewScanRunID()
	taskName := security.ScanStageTaskNameForRun(scan.Name, mode, security.StageThreatModel, "", scanID)
	idempotencyKey := security.ScanRunIdempotencyKey(scan.Namespace, scan.Name, mode, baseCommit, headCommit, scan.Spec.SubPath, policy.Digest)
	timeout := metav1.Duration{Duration: 2 * time.Hour}
	priority := int32(700)
	resultBinding := security.AgentResultBinding{
		RepositoryScan: scan.Name,
		ScanID:         scanID,
		PolicyDigest:   policy.Digest,
	}

	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:        apiBooleanTrue,
				labels.LabelCreatedBy:      repositorySecurityTaskCreator,
				labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID: scanID,
				labels.LabelSecurityMode:   mode,
				labels.LabelSecurityStage:  security.StageThreatModel,
			},
			OwnerReferences: []metav1.OwnerReference{h.ownerRefForRepositoryScan(scan)},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &scan.Spec.AnalysisAgentRef,
			Prompt:    security.BuildThreatModelResultPrompt(scan, mode, baseCommit, headCommit, threatModel, resultBinding, policy.PromptPolicy()),
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanTaskWorkspace(scan, corev1alpha1.WorkspaceIntentRead),
		},
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, h.uncachedReader(), task); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid analysis AgentRuntime policy: %v", err))
	}
	if err := authorizeContextTokenRepositoryScanCredentialRefsForUser(
		ui,
		h.contextTokenAuthorization,
		"createSecurityScanTaskCredential",
		scan.Namespace,
		[]repositoryScanCredentialRef{{field: credentialRoleSourceRead, ref: repositoryScanReadCredentialRef(scan)}},
	); err != nil {
		return nil, err
	}
	if err := authorizeAndStampTaskContext(ctx, h.uncachedReader(), h.clientset, contextTokenFromUserInfo(ui), h.contextTokenAuthorization, "createSecurityScanTask", ui, task); err != nil {
		return nil, err
	}
	task.Spec.Workspace = repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, headCommit)
	if err := security.EnsureRepositoryScanRunFinalizer(ctx, h.client, h.apiReader, scan); err != nil {
		if errors.Is(err, store.ErrConflict) || apierrors.IsConflict(err) {
			return nil, fiber.NewError(fiber.StatusConflict, "repository scan changed before run admission")
		}
		return nil, err
	}
	if _, err := security.RetireStaleScanRuns(ctx, h.securityStore, h.client, h.apiReader, scan); err != nil {
		if errors.Is(err, security.ErrScanRunCancellationPending) {
			return nil, fiber.NewError(fiber.StatusConflict, "obsolete scan tasks are still being cancelled; retry after cleanup")
		}
		if errors.Is(err, store.ErrConflict) || apierrors.IsConflict(err) {
			return nil, fiber.NewError(fiber.StatusConflict, "repository scan changed before run admission")
		}
		return nil, err
	}

	run := &store.ScanRun{
		ID:                       scanID,
		Namespace:                scan.Namespace,
		RepositoryScan:           scan.Name,
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		RepositoryScanSpecDigest: security.ScanRunSpecDigest(scan),
		TaskName:                 taskName,
		Mode:                     mode,
		Phase:                    securityScanRunPhasePending,
		BaseCommit:               baseCommit,
		HeadCommit:               headCommit,
		ScannerPolicyVersion:     security.ScannerPolicyVersion,
		PolicyDigest:             policy.Digest,
		IdempotencyKey:           idempotencyKey,
		StartedAt:                time.Now().UTC(),
	}
	if err := h.securityStore.CreateScanRun(ctx, run); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, fiber.NewError(fiber.StatusConflict, "a security scan is already running for this repository")
		}
		return nil, storageFailure(err, fmt.Sprintf("failed to create scan run: %v", err))
	}
	if err := security.CreateInitialScanTask(ctx, h.securityStore, h.client, h.apiReader, scan, run, task); err != nil {
		if errors.Is(err, security.ErrScanRunAdmissionNotRolledBack) {
			return nil, storageFailureAfterCommit(err, fmt.Sprintf("failed to create scan task: %v", err))
		}
		if apierrors.IsAlreadyExists(err) {
			return nil, fiber.NewError(fiber.StatusConflict, "a security scan is already running for this repository")
		}
		if errors.Is(err, store.ErrConflict) || apierrors.IsConflict(err) {
			return nil, fiber.NewError(fiber.StatusConflict, "repository scan changed during run admission")
		}
		return nil, storageFailure(err, fmt.Sprintf("failed to create scan task: %v", err))
	}
	sealRequesterStamp(ctx, h.client, task)
	if err := h.updateRepositoryScanRunStatus(ctx, scan, scanID, taskName, staleStatus); err != nil {
		apiErr, _ := errors.AsType[*fiber.Error](err)
		if apierrors.IsConflict(err) || (apiErr != nil && apiErr.Code == fiber.StatusConflict) {
			if rollbackErr := security.RollbackScanRunAdmission(ctx, h.securityStore, h.client, h.apiReader, scan, run); rollbackErr != nil {
				return nil, fiber.NewError(fiber.StatusInternalServerError, "failed to roll back conflicted scan admission")
			}
			return nil, fiber.NewError(fiber.StatusConflict, "repository scan status changed during run admission")
		}
		return nil, storageFailureAfterCommit(err, fmt.Sprintf("failed to update repository scan status: %v", err))
	}
	return run, nil
}

func (h *Handlers) createSecurityValidationTask(ctx context.Context, ui *UserInfo, scan *corev1alpha1.RepositoryScan, finding *store.Finding) error {
	if err := authorizeContextTokenRepositoryScanPolicyRefsForUser(ui, h.contextTokenAuthorization, "createSecurityValidationTaskPolicy", scan.Namespace, scan.Spec); err != nil {
		return err
	}
	policy, err := h.loadScannerPolicy(ctx, ui, scan.Namespace, scan.Spec)
	if err != nil {
		return err
	}
	pinnedCommit := strings.TrimSpace(finding.CommitSHA)
	if h.securityStore != nil && strings.TrimSpace(finding.ScanRunID) != "" {
		run, err := h.securityStore.GetScanRun(ctx, scan.Namespace, finding.ScanRunID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return storageFailure(err, fmt.Sprintf("failed to load scan run: %v", err))
		}
		if run != nil && (run.Phase == securityScanRunPhasePending || run.Phase == securityScanRunPhaseRunning) && run.PolicyDigest != "" && policy.Digest != "" && run.PolicyDigest != policy.Digest {
			return fiber.NewError(fiber.StatusConflict, "scanner policy changed during active scan run")
		}
		if run != nil && strings.TrimSpace(run.HeadCommit) != "" {
			pinnedCommit = strings.TrimSpace(run.HeadCommit)
		}
	}
	if pinnedCommit != "" && strings.TrimSpace(finding.TargetKey) != "" {
		logicalBranch := security.LogicalTargetBranch(scan)
		currentTargetKey := security.FindingV2TargetKey(scan.Spec.RepoURL, logicalBranch, scan.Spec.SubPath)
		pinnedTargetKey := security.FindingV2TargetKey(scan.Spec.RepoURL, "ref:"+pinnedCommit, scan.Spec.SubPath)
		if strings.TrimSpace(finding.TargetKey) != currentTargetKey && strings.TrimSpace(finding.TargetKey) != pinnedTargetKey {
			return fiber.NewError(fiber.StatusConflict, "finding belongs to a different scan target than the current RepositoryScan")
		}
	}
	timeout := metav1.Duration{Duration: 90 * time.Minute}
	priority := int32(725)
	taskScope := finding.ID
	if scanRunID := strings.TrimSpace(finding.ScanRunID); scanRunID != "" {
		taskScope += "-" + scanRunID
	}
	taskName := security.ScanStageTaskName(scan.Name, "validation", security.StageValidation, taskScope)
	resultBinding := security.AgentResultBinding{
		RepositoryScan: scan.Name,
		ScanID:         finding.ScanRunID,
		PolicyDigest:   policy.Digest,
	}

	validationAgentRef := securityValidationAgentRef(scan)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           apiBooleanTrue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    finding.ScanRunID,
				labels.LabelSecurityMode:      security.StageValidation,
				labels.LabelSecurityStage:     security.StageValidation,
				labels.LabelSecurityFindingID: finding.ID,
			},
			OwnerReferences: []metav1.OwnerReference{h.ownerRefForRepositoryScan(scan)},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &validationAgentRef,
			Prompt:    security.BuildValidationResultPrompt(scan, finding, resultBinding, policy.PromptPolicy()),
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanTaskWorkspace(scan, corev1alpha1.WorkspaceIntentRead),
			Execution: repositoryScanValidationExecution(scan),
		},
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, h.uncachedReader(), task); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid validation AgentRuntime policy: %v", err))
	}
	if err := authorizeContextTokenRepositoryScanCredentialRefsForUser(
		ui,
		h.contextTokenAuthorization,
		"createSecurityValidationTaskCredential",
		scan.Namespace,
		[]repositoryScanCredentialRef{{field: credentialRoleSourceRead, ref: repositoryScanReadCredentialRef(scan)}},
	); err != nil {
		return err
	}
	if err := authorizeAndStampTaskContext(ctx, h.uncachedReader(), h.clientset, contextTokenFromUserInfo(ui), h.contextTokenAuthorization, "createSecurityValidationTask", ui, task); err != nil {
		return err
	}
	task.Spec.Workspace = repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, pinnedCommit)
	createErr := h.client.Create(ctx, task)
	if createErr == nil {
		sealRequesterStamp(ctx, h.client, task)
	}
	if err := createErr; err != nil {
		return storageFailure(err, fmt.Sprintf("failed to create validation task: %v", err))
	}
	finding.ValidationStatus = "pending"
	if err := h.securityStore.UpsertFinding(ctx, finding); err != nil {
		return storageFailureAfterCommit(err, fmt.Sprintf("failed to update finding: %v", err))
	}
	return nil
}

func securityValidationAgentRef(scan *corev1alpha1.RepositoryScan) corev1alpha1.AgentReference {
	agentRef := scan.Spec.AnalysisAgentRef
	if scan.Spec.ValidationAgentRef != nil && strings.TrimSpace(scan.Spec.ValidationAgentRef.Name) != "" {
		agentRef = *scan.Spec.ValidationAgentRef
	}
	return agentRef
}

func securityPatchAgentRef(scan *corev1alpha1.RepositoryScan) corev1alpha1.AgentReference {
	agentRef := scan.Spec.AnalysisAgentRef
	if scan.Spec.PatchAgentRef != nil {
		agentRef = *scan.Spec.PatchAgentRef
	}
	return agentRef
}

func (h *Handlers) createSecurityPatchTask(ctx context.Context, ui *UserInfo, scan *corev1alpha1.RepositoryScan, finding *store.Finding) (*store.PatchProposal, error) {
	if err := h.ensureSecurityStore(); err != nil {
		return nil, err
	}
	credentialRefs, err := repositoryScanPatchCredentialRefs(scan)
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	agentRef := securityPatchAgentRef(scan)

	taskName := security.PatchTaskName(scan.Name, finding.ID, finding.ScanRunID)
	proposalID := security.PatchProposalID(taskName)
	branch := security.PatchBranch(finding.ID, taskName)
	timeout := metav1.Duration{Duration: 2 * time.Hour}
	priority := int32(750)

	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           apiBooleanTrue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    finding.ScanRunID,
				labels.LabelSecurityMode:      commandIntentPatch,
				labels.LabelSecurityStage:     security.StagePatch,
				labels.LabelSecurityFindingID: finding.ID,
			},
			OwnerReferences: []metav1.OwnerReference{h.ownerRefForRepositoryScan(scan)},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &agentRef,
			Prompt:    security.BuildPatchPrompt(scan, finding, branch),
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanPatchTaskWorkspace(scan, branch),
		},
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, h.uncachedReader(), task); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid patch AgentRuntime policy: %v", err))
	}
	if err := authorizeContextTokenRepositoryScanCredentialRefsForUser(
		ui,
		h.contextTokenAuthorization,
		"createSecurityPatchTaskCredential",
		scan.Namespace,
		credentialRefs,
	); err != nil {
		return nil, err
	}
	if err := authorizeAndStampTaskContext(ctx, h.uncachedReader(), h.clientset, contextTokenFromUserInfo(ui), h.contextTokenAuthorization, "createSecurityPatchTask", ui, task); err != nil {
		return nil, err
	}
	createErr := h.client.Create(ctx, task)
	if createErr == nil {
		sealRequesterStamp(ctx, h.client, task)
	}
	if err := createErr; err != nil {
		return nil, storageFailure(err, fmt.Sprintf("failed to create patch task: %v", err))
	}

	proposal := &store.PatchProposal{
		ID:             proposalID,
		Namespace:      scan.Namespace,
		RepositoryScan: scan.Name,
		FindingID:      finding.ID,
		TaskName:       taskName,
		Branch:         branch,
		Status:         "pending",
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	if err := h.securityStore.CreatePatchProposal(ctx, proposal); err != nil {
		return nil, storageFailureAfterCommit(err, fmt.Sprintf("failed to create patch proposal: %v", err))
	}
	return proposal, nil
}

func (h *Handlers) ListRepositoryScans(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listRepositoryScans", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}

	limit := c.Query("limit", "100")
	continueToken := c.Query(commandIntentContinue, "")
	opts := &client.ListOptions{Namespace: namespace}
	pagination, err := ParsePagination(limit, continueToken)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	opts.Limit = pagination.Limit
	opts.Continue = pagination.Continue

	filteredList := false
	var remainingItemCount *int64
	items, continueToken, err := collectAuthorizedPages(pagination.Limit, pagination.Continue, func(continueToken string, pageLimit int64) ([]corev1alpha1.RepositoryScan, string, error) {
		list := &corev1alpha1.RepositoryScanList{}
		pageOpts := *opts
		pageOpts.Continue = continueToken
		pageOpts.Limit = pageLimit
		if err := h.listPage(c.Context(), list, &pageOpts, "repository scans"); err != nil {
			return nil, "", err
		}
		remainingItemCount = list.RemainingItemCount
		items := list.Items
		if h.contextTokenAuthorization.Enabled() {
			filtered := make([]corev1alpha1.RepositoryScan, 0, len(list.Items))
			for i := range list.Items {
				scan := &list.Items[i]
				if h.contextTokenSecurityScanAllowed(c, scan, scan.Spec.AnalysisAgentRef) {
					filtered = append(filtered, *scan)
				}
			}
			if len(filtered) != len(list.Items) {
				filteredList = true
			}
			items = filtered
		}
		return items, list.Continue, nil
	})
	if err != nil {
		return err
	}
	if filteredList {
		remainingItemCount = nil
	}

	return c.JSON(ListResponse{
		Items: items,
		Metadata: ListMeta{
			Continue:           NormalizeListContinue(continueToken),
			RemainingItemCount: remainingItemCount,
		},
	})
}

func (h *Handlers) GetRepositoryScan(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getRepositoryScan", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "getRepositoryScan", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	return c.JSON(scan)
}

func (h *Handlers) CreateRepositoryScan(c fiber.Ctx) error {
	var req CreateRepositoryScanRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	name := req.Name
	if name == "" {
		name = req.Metadata.Name
	}
	if name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "name is required")
	}
	if req.Spec.RepoURL == "" {
		return fiber.NewError(fiber.StatusBadRequest, "spec.repoURL is required")
	}
	if req.Spec.AnalysisAgentRef.Name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "spec.analysisAgentRef.name is required")
	}

	explicitNamespace := req.Namespace
	if explicitNamespace == "" {
		explicitNamespace = req.Metadata.Namespace
	}
	namespace, err := h.resolveNamespace(c, explicitNamespace)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "createRepositoryScan", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	h.normalizeRepositoryScanSpec(&req.Spec)
	if err := security.ValidateRepositoryScanSource(req.Spec); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if err := validateRepositoryScanSpecValues(req.Spec); err != nil {
		return err
	}
	if err := h.authorizeContextTokenRepositoryScanPolicyRefs(c, "createRepositoryScanPolicy", namespace, req.Spec); err != nil {
		return err
	}
	if _, err := h.loadScannerPolicy(c.Context(), GetUserInfo(c), namespace, req.Spec); err != nil {
		return err
	}

	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: objectMetaFromRequest(name, namespace, req.Metadata),
		Spec:       req.Spec,
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "createRepositoryScan", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if scan.Spec.ScoutAgentRef != nil && strings.TrimSpace(scan.Spec.ScoutAgentRef.Name) != "" {
		if err := h.authorizeContextTokenSecurityScanTask(c, "createRepositoryScan", scan, *scan.Spec.ScoutAgentRef); err != nil {
			return err
		}
	}
	if scan.Spec.ValidationAgentRef != nil && strings.TrimSpace(scan.Spec.ValidationAgentRef.Name) != "" {
		if err := h.authorizeContextTokenSecurityScanTask(c, "createRepositoryScan", scan, *scan.Spec.ValidationAgentRef); err != nil {
			return err
		}
	}
	if err := authorizeAgentRefsUse(c.Context(), h.clientset, GetUserInfo(c), namespace, "repositoryscan", name,
		repositoryScanSpecAgentRefs(scan.Spec), nil); err != nil {
		return err
	}
	if err := h.authorizeContextTokenRepositoryScanCredentialRefs(
		c,
		"createRepositoryScanCredential",
		namespace,
		repositoryScanConfiguredCredentialRefs(scan),
	); err != nil {
		return err
	}
	if err := h.validateRepositoryScanAgentRuntimes(c.Context(), namespace, scan.Spec); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanValidationAgent(c, "createRepositoryScanValidation", scan, false); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanScoutAgent(c, "createRepositoryScanScout", scan, false); err != nil {
		return err
	}
	if err := authorizeRepositoryScanSandboxWorkspaceClassUse(c.Context(), h.clientset, GetUserInfo(c), scan); err != nil {
		return err
	}
	if err := authorizeRepositoryScanDependencyBundleUse(c.Context(), h.clientset, GetUserInfo(c), scan, nil); err != nil {
		return err
	}
	if err := h.client.Create(c.Context(), scan); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fiber.NewError(fiber.StatusConflict, "repository scan already exists")
		}
		if invalid := invalidObjectError("repository scan", err); invalid != nil {
			return invalid
		}
		return storageFailure(err, fmt.Sprintf("failed to create repository scan: %v", err))
	}
	return c.Status(fiber.StatusCreated).JSON(scan)
}

func (h *Handlers) UpdateRepositoryScan(c fiber.Ctx) error {
	var req UpdateRepositoryScanRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}

	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "updateRepositoryScan", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "updateRepositoryScan", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}

	if req.Spec.RepoURL == "" {
		return fiber.NewError(fiber.StatusBadRequest, "spec.repoURL is required")
	}
	if req.Spec.AnalysisAgentRef.Name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "spec.analysisAgentRef.name is required")
	}
	if req.Spec.RepoURL != scan.Spec.RepoURL {
		return fiber.NewError(fiber.StatusConflict, "spec.repoURL is immutable; create a new repository scan for a different repository")
	}

	h.normalizeRepositoryScanSpec(&req.Spec)
	if err := security.ValidateRepositoryScanSource(req.Spec); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if err := validateRepositoryScanSpecValues(req.Spec); err != nil {
		return err
	}
	if err := h.authorizeContextTokenRepositoryScanPolicyRefs(c, "updateRepositoryScanPolicy", namespace, req.Spec); err != nil {
		return err
	}
	if _, err := h.loadScannerPolicy(c.Context(), GetUserInfo(c), namespace, req.Spec); err != nil {
		return err
	}
	updated := scan.DeepCopy()
	updated.Spec = req.Spec
	if err := h.authorizeContextTokenSecurityScanTask(c, "updateRepositoryScan", updated, updated.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if updated.Spec.ScoutAgentRef != nil && strings.TrimSpace(updated.Spec.ScoutAgentRef.Name) != "" {
		if err := h.authorizeContextTokenSecurityScanTask(c, "updateRepositoryScan", updated, *updated.Spec.ScoutAgentRef); err != nil {
			return err
		}
	}
	if updated.Spec.ValidationAgentRef != nil && strings.TrimSpace(updated.Spec.ValidationAgentRef.Name) != "" {
		if err := h.authorizeContextTokenSecurityScanTask(c, "updateRepositoryScan", updated, *updated.Spec.ValidationAgentRef); err != nil {
			return err
		}
	}
	if err := authorizeAgentRefsUse(c.Context(), h.clientset, GetUserInfo(c), namespace, "repositoryscan", scan.Name,
		repositoryScanSpecAgentRefs(updated.Spec), repositoryScanSpecAgentRefs(scan.Spec)); err != nil {
		return err
	}
	if err := h.authorizeContextTokenRepositoryScanCredentialRefs(
		c,
		"updateRepositoryScanCredential",
		namespace,
		repositoryScanConfiguredCredentialRefs(updated),
	); err != nil {
		return err
	}
	if err := h.validateRepositoryScanAgentRuntimes(c.Context(), namespace, updated.Spec); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanValidationAgent(c, "updateRepositoryScanValidation", updated, false); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanScoutAgent(c, "updateRepositoryScanScout", updated, false); err != nil {
		return err
	}
	if err := authorizeRepositoryScanSandboxWorkspaceClassUse(c.Context(), h.clientset, GetUserInfo(c), updated); err != nil {
		return err
	}
	if err := authorizeRepositoryScanDependencyBundleUse(c.Context(), h.clientset, GetUserInfo(c), updated, &scan.Spec); err != nil {
		return err
	}
	if err := h.client.Update(c.Context(), updated); err != nil {
		if invalid := invalidObjectError("repository scan", err); invalid != nil {
			return invalid
		}
		return storageFailure(err, fmt.Sprintf("failed to update repository scan: %v", err))
	}
	return c.JSON(updated)
}

func (h *Handlers) DeleteRepositoryScan(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "deleteRepositoryScan", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "deleteRepositoryScan", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if err := h.client.Delete(c.Context(), scan); err != nil {
		return storageFailure(err, fmt.Sprintf("failed to delete repository scan: %v", err))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handlers) GetThreatModel(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getThreatModel", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "getThreatModel", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	model, err := h.securityStore.GetLatestThreatModel(c.Context(), namespace, c.Params("name"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "threat model not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get threat model: %v", err))
	}
	return c.JSON(model)
}

func (h *Handlers) UpdateThreatModel(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	var req UpdateThreatModelRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	req.Content = security.SanitizeThreatModel(req.Content)
	if strings.TrimSpace(req.Content) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "content is required")
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion < 0 {
		return fiber.NewError(fiber.StatusBadRequest, "expectedVersion must not be negative")
	}

	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "updateThreatModel", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "updateThreatModel", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}

	model := &store.ThreatModel{
		Namespace:      namespace,
		RepositoryScan: c.Params("name"),
		Content:        req.Content,
		Source:         req.Source,
	}
	if model.Source == "" {
		model.Source = "edited"
	}
	if req.ExpectedVersion != nil {
		err = h.securityStore.SaveThreatModelIfVersion(c.Context(), model, *req.ExpectedVersion)
	} else {
		err = h.securityStore.SaveThreatModel(c.Context(), model)
	}
	if errors.Is(err, store.ErrConflict) {
		return fiber.NewError(fiber.StatusConflict, "threat model changed since it was loaded")
	}
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to save threat model: %v", err))
	}
	return c.JSON(model)
}

func (h *Handlers) ListSecurityScanRuns(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecurityScanRuns", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "listSecurityScanRuns", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}

	limit, err := strconv.Atoi(c.Query("limit", "20"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid limit")
	}
	runs, next, err := h.securityStore.ListScanRuns(c.Context(), namespace, c.Params("name"), limit, c.Query("cursor"))
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list scan runs: %v", err))
	}
	return c.JSON(fiber.Map{apiFieldItems: runs, apiFieldMetadata: fiber.Map{commandIntentContinue: next}})
}

type SecurityScanProgressResponse struct {
	Scan     store.ScanRun            `json:"scan"`
	Stages   []security.StageProgress `json:"stages"`
	Complete bool                     `json:"complete"`
}

func (h *Handlers) GetSecurityScanProgress(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSecurityScanProgress", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "getSecurityScanProgress", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	scanID := strings.TrimSpace(c.Params("scanID"))
	run, err := h.securityStore.GetScanRun(c.Context(), namespace, scanID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "scan run not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get scan run: %v", err))
	}
	if run.RepositoryScan != scan.Name || run.Namespace != scan.Namespace {
		return fiber.NewError(fiber.StatusNotFound, "scan run not found")
	}
	var tasks corev1alpha1.TaskList
	if err := h.client.List(c.Context(), &tasks,
		client.InNamespace(scan.Namespace),
		client.MatchingLabels(map[string]string{
			labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
			labels.LabelSecurityScanID: run.ID,
		}),
	); err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list scan tasks: %v", err))
	}
	owned := make([]corev1alpha1.Task, 0, len(tasks.Items))
	for i := range tasks.Items {
		if security.ScanRunOwnsTask(run, scan, &tasks.Items[i]) {
			owned = append(owned, tasks.Items[i])
		}
	}
	return c.JSON(SecurityScanProgressResponse{
		Scan:     *run,
		Stages:   security.ScanStageProgress(owned),
		Complete: !security.IsActiveScanRunPhase(run.Phase),
	})
}

func (h *Handlers) CreateManualSecurityScan(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "createManualSecurityScan", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "createManualSecurityScan", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanValidationAgent(c, "createManualSecurityScanValidation", scan, true); err != nil {
		return err
	}
	if err := h.authorizeRepositoryScanScoutAgent(c, "createManualSecurityScanScout", scan, true); err != nil {
		return err
	}
	if err := authorizeRepositoryScanSandboxWorkspaceClassUse(c.Context(), h.clientset, GetUserInfo(c), scan); err != nil {
		return err
	}
	if err := security.ValidateRepositoryScanSource(scan.Spec); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	active, err := h.hasActiveSecurityScanPipelineTask(c.Context(), scan)
	if err != nil {
		return err
	}
	if active {
		return fiber.NewError(fiber.StatusConflict, "a security scan is already running for this repository")
	}
	run, err := h.createSecurityScanRun(c.Context(), GetUserInfo(c), scan, "manual", scan.Status.LastProcessedCommit, "")
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(run)
}

func (h *Handlers) ListSecurityFindings(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecurityFindings", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "listSecurityFindings", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}

	limit, err := strconv.Atoi(c.Query("limit", "50"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid limit")
	}
	filter := store.FindingFilter{
		Namespace:        namespace,
		RepositoryScan:   c.Params("name"),
		SliceID:          c.Query("sliceID"),
		Category:         c.Query("category"),
		Severity:         c.Query("severity"),
		ValidationStatus: c.Query("validationStatus"),
		State:            c.Query("state"),
		Recommended:      c.Query("recommended") == queryTrue,
		Limit:            limit,
		Cursor:           c.Query("cursor"),
	}
	findings, next, err := h.securityStore.ListFindings(c.Context(), filter)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list findings: %v", err))
	}
	if findings == nil {
		findings = []store.Finding{}
	}

	scanRuns := map[string]*store.ScanRun{}
	for i := range findings {
		id := findings[i].ScanRunID
		if id == "" {
			continue
		}
		run, loaded := scanRuns[id]
		if !loaded {
			found, runErr := h.securityStore.GetScanRun(c.Context(), namespace, id)
			if runErr != nil && !errors.Is(runErr, store.ErrNotFound) {
				continue
			}
			if runErr == nil {
				run = found
			}
			scanRuns[id] = run
		}
		if run != nil {
			findings[i].ScanTaskName = run.TaskName
		}
	}

	failOn := strings.TrimSpace(c.Query("failOn"))
	if failOn != "" {
		switch strings.ToLower(failOn) {
		case "critical", "high", "medium", "low":
		default:
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid failOn severity %q: must be one of critical, high, medium, low", failOn))
		}
	}
	if strings.EqualFold(strings.TrimSpace(c.Query("format")), "sarif") {
		if failOn != "" {
			return fiber.NewError(fiber.StatusBadRequest, "failOn cannot be combined with format=sarif; omit format=sarif to evaluate the findings gate")
		}
		sarifFindings := findings
		if next != "" || filter.Cursor != "" {
			allFindings, listErr := h.listAllMatchingSecurityFindings(c.Context(), filter)
			if listErr != nil {
				return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to export SARIF findings: %v", listErr))
			}
			sarifFindings = allFindings
		}
		return c.JSON(security.BuildSARIFLog(sarifFindings), "application/sarif+json")
	}
	resp := fiber.Map{apiFieldItems: findings, apiFieldMetadata: fiber.Map{commandIntentContinue: next}}
	if failOn != "" {
		gate, gateErr := h.evaluateSecurityFindingsGate(c.Context(), namespace, scan, filter, failOn, strings.TrimSpace(c.Query("commit")))
		if gateErr != nil {
			return gateErr
		}
		resp["gate"] = gate
	}
	return c.JSON(resp)
}

func (h *Handlers) evaluateSecurityFindingsGate(
	ctx context.Context,
	namespace string,
	scan *corev1alpha1.RepositoryScan,
	filter store.FindingFilter,
	failOn string,
	requestedCommit string,
) (security.GateResult, error) {
	gateCtx := security.GateScanContext{
		RequestedCommit: requestedCommit,
	}
	runs, nextCursor, runErr := h.securityStore.ListScanRuns(ctx, namespace, scan.Name, 50, "")
	if runErr != nil {
		return security.GateResult{}, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to load scan run for findings gate: %v", runErr))
	}
	if len(runs) > 0 && security.ScanRunMatchesRepositoryScan(&runs[0], scan) {
		latest := runs[0]
		gateCtx.LatestRun = &latest
		capped, capErr := h.scanRunChainHasCapDiagnostics(ctx, namespace, scan, runs, nextCursor)
		if capErr != nil {
			return security.GateResult{}, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to load cap diagnostics for findings gate: %v", capErr))
		}
		gateCtx.CappedFindings = capped
	}
	gateFindings, listErr := h.listAllMatchingSecurityFindings(ctx, filter)
	if listErr != nil {
		return security.GateResult{}, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to evaluate findings gate: %v", listErr))
	}
	recheckRuns, _, recheckErr := h.securityStore.ListScanRuns(ctx, namespace, scan.Name, 1, "")
	if recheckErr != nil {
		return security.GateResult{}, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to verify scan run snapshot for findings gate: %v", recheckErr))
	}
	var currentLatest *store.ScanRun
	if len(recheckRuns) > 0 && security.ScanRunMatchesRepositoryScan(&recheckRuns[0], scan) {
		latest := recheckRuns[0]
		currentLatest = &latest
	}
	if !scanRunSnapshotUnchanged(gateCtx.LatestRun, currentLatest) {
		res := security.EvaluateFindingsGateForRun(nil, failOn, gateCtx)
		res.Passed = false
		res.State = security.GateStateIncomplete
		res.Reason = "latest scan run changed while evaluating findings gate"
		return res, nil
	}
	gateFindings = filterGateFindingsForTarget(scan, gateCtx.LatestRun, gateFindings)
	return security.EvaluateFindingsGateForRun(gateFindings, failOn, gateCtx), nil
}

func scanRunSnapshotUnchanged(before, after *store.ScanRun) bool {
	if before == nil || after == nil {
		return before == nil && after == nil
	}
	return before.ID == after.ID &&
		before.Phase == after.Phase &&
		before.HeadCommit == after.HeadCommit &&
		before.SliceCount == after.SliceCount &&
		before.ReviewedSliceCount == after.ReviewedSliceCount &&
		before.SkippedSliceCount == after.SkippedSliceCount
}

func (h *Handlers) scanRunChainHasCapDiagnostics(
	ctx context.Context,
	namespace string,
	scan *corev1alpha1.RepositoryScan,
	initialPage []store.ScanRun,
	initialCursor string,
) (bool, error) {
	page := initialPage
	cursor := initialCursor
	for {
		for i := range page {
			run := &page[i]
			if !security.ScanRunMatchesRepositoryScan(run, scan) {
				return false, nil
			}
			droppedCap, _, err := h.securityStore.ListDroppedFindings(ctx, store.DroppedFindingFilter{
				Namespace:      namespace,
				RepositoryScan: scan.Name,
				ScanRunID:      run.ID,
				Layer:          "cap",
				Limit:          1,
			})
			if err != nil {
				return false, err
			}
			if len(droppedCap) > 0 {
				return true, nil
			}
			if scanRunClearsInheritedCapDiagnostics(run) {
				return false, nil
			}
		}
		if cursor == "" {
			return false, nil
		}
		nextPage, nextCursor, err := h.securityStore.ListScanRuns(ctx, namespace, scan.Name, 50, cursor)
		if err != nil {
			return false, err
		}
		page = nextPage
		cursor = nextCursor
	}
}

func scanRunClearsInheritedCapDiagnostics(run *store.ScanRun) bool {
	if run == nil || !strings.EqualFold(strings.TrimSpace(run.Phase), "succeeded") {
		return false
	}
	if run.SkippedSliceCount != 0 || (run.SliceCount > 0 && run.ReviewedSliceCount < run.SliceCount) {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(run.Mode))
	if mode == "incremental" || (mode == "manual" && strings.TrimSpace(run.BaseCommit) != "") {
		return false
	}
	return true
}

func filterGateFindingsForTarget(scan *corev1alpha1.RepositoryScan, latestRun *store.ScanRun, findings []store.Finding) []store.Finding {
	targetKey := security.FindingV2TargetKey(scan.Spec.RepoURL, security.LogicalTargetBranch(scan), scan.Spec.SubPath)
	pinnedTargetKey := ""
	if latestRun != nil && strings.TrimSpace(latestRun.HeadCommit) != "" {
		pinnedTargetKey = security.FindingV2TargetKey(scan.Spec.RepoURL, "ref:"+strings.TrimSpace(latestRun.HeadCommit), scan.Spec.SubPath)
	}
	if targetKey == "" {
		return findings
	}
	filtered := make([]store.Finding, 0, len(findings))
	for i := range findings {
		tk := strings.TrimSpace(findings[i].TargetKey)
		sameLatestRun := latestRun != nil && strings.TrimSpace(findings[i].ScanRunID) == latestRun.ID
		if tk == "" || tk == targetKey || (pinnedTargetKey != "" && tk == pinnedTargetKey) || sameLatestRun {
			filtered = append(filtered, findings[i])
		}
	}
	return filtered
}

func (h *Handlers) listAllMatchingSecurityFindings(ctx context.Context, base store.FindingFilter) ([]store.Finding, error) {
	filter := base
	filter.Cursor = ""
	if filter.Limit <= 0 || filter.Limit < 200 {
		filter.Limit = 200
	}
	var all []store.Finding
	for {
		page, next, err := h.securityStore.ListFindings(ctx, filter)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		filter.Cursor = next
	}
}

func (h *Handlers) ListSecurityReviewSlices(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecurityReviewSlices", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "listSecurityReviewSlices", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	limit, err := strconv.Atoi(c.Query("limit", "100"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid limit")
	}
	slices, next, err := h.securityStore.ListReviewSlices(c.Context(), store.ReviewSliceFilter{
		Namespace:      namespace,
		RepositoryScan: c.Params("name"),
		Status:         c.Query(apiFieldStatus),
		Limit:          limit,
		Cursor:         c.Query("cursor"),
	})
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list review slices: %v", err))
	}
	if slices == nil {
		slices = []store.ReviewSlice{}
	}
	return c.JSON(fiber.Map{apiFieldItems: slices, apiFieldMetadata: fiber.Map{commandIntentContinue: next}})
}

func (h *Handlers) GetSecurityReviewSlice(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSecurityReviewSlice", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "getSecurityReviewSlice", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	slice, err := h.securityStore.GetReviewSlice(c.Context(), namespace, c.Params("name"), c.Params("sliceID"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "review slice not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get review slice: %v", err))
	}
	return c.JSON(slice)
}

func (h *Handlers) ListSecurityDroppedFindings(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecurityDroppedFindings", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, c.Params("name"))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "listSecurityDroppedFindings", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	limit, err := strconv.Atoi(c.Query("limit", "50"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid limit")
	}
	reason := c.Query("reason")
	reasonContains := ""
	if after, ok := strings.CutPrefix(reason, "contains="); ok {
		reasonContains = after
		reason = ""
	}
	dropped, next, err := h.securityStore.ListDroppedFindings(c.Context(), store.DroppedFindingFilter{
		Namespace:      namespace,
		RepositoryScan: c.Params("name"),
		ScanRunID:      c.Query("scanRunID"),
		SliceID:        c.Query("sliceID"),
		Layer:          c.Query("layer"),
		Reason:         reason,
		ReasonContains: reasonContains,
		Limit:          limit,
		Cursor:         c.Query("cursor"),
	})
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list dropped findings: %v", err))
	}
	if dropped == nil {
		dropped = []store.DroppedFinding{}
	}
	return c.JSON(fiber.Map{apiFieldItems: dropped, apiFieldMetadata: fiber.Map{commandIntentContinue: next}})
}

func (h *Handlers) GetSecurityFinding(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSecurityFinding", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "getSecurityFinding", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if finding.ScanRunID != "" {
		if run, err := h.securityStore.GetScanRun(c.Context(), namespace, finding.ScanRunID); err == nil {
			finding.ScanTaskName = run.TaskName
		}
	}
	if strings.EqualFold(strings.TrimSpace(c.Query("format")), "rule") {
		rule, ruleErr := security.DistillFindingRule(finding)
		if ruleErr != nil {
			return fiber.NewError(fiber.StatusBadRequest, ruleErr.Error())
		}
		return c.JSON(rule)
	}
	return c.JSON(finding)
}

func (h *Handlers) DismissSecurityFinding(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "dismissSecurityFinding", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	finding, err = h.canonicalSecurityFinding(c.Context(), namespace, finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to resolve canonical finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "dismissSecurityFinding", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	if err := h.securityStore.UpdateFindingState(c.Context(), namespace, finding.ID, findingStateDismissed); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to dismiss finding: %v", err))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handlers) ReopenSecurityFinding(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "reopenSecurityFinding", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	finding, err = h.canonicalSecurityFinding(c.Context(), namespace, finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to resolve canonical finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "reopenSecurityFinding", scan, scan.Spec.AnalysisAgentRef); err != nil {
		return err
	}
	state, err := h.reopenedFindingState(c.Context(), finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to load patch proposals: %v", err))
	}
	if err := h.securityStore.UpdateFindingState(c.Context(), namespace, finding.ID, state); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to reopen finding: %v", err))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handlers) reopenedFindingState(ctx context.Context, finding *store.Finding) (string, error) {
	switch finding.State {
	case findingStateDismissed, findingStatePatchPending, findingStatePatchReady, findingStatePROpen:
	default:
		return findingStateOpen, nil
	}
	if finding.PatchProposalID != "" {
		proposals, err := h.securityStore.ListPatchProposals(ctx, finding.Namespace, finding.ID)
		if err != nil {
			return "", err
		}
		for i := range proposals {
			if proposals[i].ID != finding.PatchProposalID {
				continue
			}
			switch proposals[i].Status {
			case patchProposalStatusPROpened:
				return findingStatePROpen, nil
			case patchProposalStatusSucceeded:
				return findingStatePatchReady, nil
			case securityScanRunPhasePending, securityScanRunPhaseRunning:
				return findingStatePatchPending, nil
			}
		}
	}
	if finding.PRNumber != nil {
		return findingStatePROpen, nil
	}
	return findingStateOpen, nil
}

func (h *Handlers) ValidateSecurityFinding(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "validateSecurityFinding", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	finding, err = h.canonicalSecurityFinding(c.Context(), namespace, finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to resolve canonical finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "validateSecurityFinding", scan, securityValidationAgentRef(scan)); err != nil {
		return err
	}

	if err := h.createSecurityValidationTask(c.Context(), GetUserInfo(c), scan, finding); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusAccepted)
}

func (h *Handlers) GenerateSecurityPatch(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "generateSecurityPatch", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	finding, err = h.canonicalSecurityFinding(c.Context(), namespace, finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to resolve canonical finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	agentRef := securityPatchAgentRef(scan)
	if err := h.authorizeContextTokenSecurityScanTask(c, "generateSecurityPatch", scan, agentRef); err != nil {
		return err
	}

	proposal, err := h.createSecurityPatchTask(c.Context(), GetUserInfo(c), scan, finding)
	if err != nil {
		return err
	}
	finding.PatchProposalID = proposal.ID
	finding.State = findingStatePatchPending
	if err := h.securityStore.UpsertFinding(c.Context(), finding); err != nil {
		return storageFailureAfterCommit(err, fmt.Sprintf("failed to update finding: %v", err))
	}
	return c.Status(fiber.StatusCreated).JSON(proposal)
}

func (h *Handlers) ListSecurityPatchProposals(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecurityPatchProposals", h.contextTokenAuthorization.SecurityReadScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "listSecurityPatchProposals", scan, securityPatchAgentRef(scan)); err != nil {
		return err
	}
	proposals, err := h.securityStore.ListPatchProposals(c.Context(), namespace, finding.ID)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list patch proposals: %v", err))
	}
	return c.JSON(fiber.Map{apiFieldItems: proposals})
}

func contextTokenSecurityScanFailures(token *ContextToken, scan *corev1alpha1.RepositoryScan, agentRef corev1alpha1.AgentReference) []string {
	failures := []string{}
	if want, ok := contextString(token.TransactionContext, "namespace"); ok && scan.Namespace != want {
		failures = append(failures, fmt.Sprintf("namespace %q does not match token context %q", scan.Namespace, want))
	}
	if want, ok := contextString(token.TransactionContext, "repo"); ok && scan.Spec.RepoURL != want {
		failures = append(failures, fmt.Sprintf("repository %q does not match token context %q", scan.Spec.RepoURL, want))
	}
	ref := security.EffectiveRef(scan)
	wantRef, hasWantRef := contextString(token.TransactionContext, "ref")
	if want, ok := contextString(token.TransactionContext, "branch"); ok {
		refOnlyScanMatches := scan.Spec.Branch == "" && ref != "" && hasWantRef && ref == wantRef
		if !refOnlyScanMatches && security.EffectiveBranch(scan) != want {
			failures = append(failures, fmt.Sprintf("workspace branch %q does not match token context %q", security.EffectiveBranch(scan), want))
		}
	}
	if hasWantRef && ref != wantRef {
		failures = append(failures, fmt.Sprintf("workspace ref %q does not match token context %q", ref, wantRef))
	} else if _, branchScoped := contextString(token.TransactionContext, "branch"); !hasWantRef && branchScoped && ref != "" {
		failures = append(failures, fmt.Sprintf("workspace ref %q is not allowed by branch-only token context", ref))
	}

	agentNamespace := agentRef.Namespace
	if agentNamespace == "" {
		agentNamespace = scan.Namespace
	}
	if want, ok := contextString(token.TransactionContext, "agent"); ok && !agentMatches(agentRef.Name, agentNamespace, want) {
		failures = append(failures, fmt.Sprintf("agent %q does not match token context %q", namespacedNameString(agentNamespace, agentRef.Name), want))
	}
	if allowed, ok := contextStringList(token.TransactionContext, "allowedAgents"); ok && !agentAllowed(agentRef.Name, agentNamespace, allowed) {
		failures = append(failures, fmt.Sprintf("agent %q is not allowed by token context", namespacedNameString(agentNamespace, agentRef.Name)))
	}
	return failures
}

func (h *Handlers) contextTokenSecurityScanAllowed(c fiber.Ctx, scan *corev1alpha1.RepositoryScan, agentRef corev1alpha1.AgentReference) bool {
	if !h.contextTokenAuthorization.Enabled() {
		return true
	}
	ui := GetUserInfo(c)
	if ui == nil || ui.AuthType != AuthTypeContextToken || ui.ContextToken == nil {
		return true
	}
	failures := contextTokenSecurityScanFailures(ui.ContextToken, scan, agentRef)
	if len(failures) == 0 {
		return true
	}
	if h.contextTokenAuthorization.enforcing() {
		return false
	}
	_ = h.handleContextTokenAuthorizationFailures(ui.ContextToken, "listRepositoryScans", failures)
	return true
}

func (h *Handlers) authorizeRepositoryScanScoutAgent(
	c fiber.Ctx,
	action string,
	scan *corev1alpha1.RepositoryScan,
	enforceTaskCreate bool,
) error {
	if scan == nil || scan.Spec.ScoutAgentRef == nil || strings.TrimSpace(scan.Spec.ScoutAgentRef.Name) == "" {
		return nil
	}
	scoutAgentRef := *scan.Spec.ScoutAgentRef
	return h.authorizeRepositoryScanAgentProbe(c, action, "scout", scan, scoutAgentRef, enforceTaskCreate)
}

func (h *Handlers) authorizeRepositoryScanValidationAgent(
	c fiber.Ctx,
	action string,
	scan *corev1alpha1.RepositoryScan,
	enforceTaskCreate bool,
) error {
	if scan == nil || security.EffectiveValidationMode(scan) == "off" ||
		scan.Spec.ValidationAgentRef == nil || strings.TrimSpace(scan.Spec.ValidationAgentRef.Name) == "" {
		return nil
	}
	validationAgentRef := securityValidationAgentRef(scan)
	return h.authorizeRepositoryScanAgentProbe(c, action, "validation", scan, validationAgentRef, enforceTaskCreate)
}

func (h *Handlers) authorizeRepositoryScanAgentProbe(
	c fiber.Ctx,
	action string,
	role string,
	scan *corev1alpha1.RepositoryScan,
	agentRef corev1alpha1.AgentReference,
	enforceTaskCreate bool,
) error {
	if enforceTaskCreate {
		if err := h.authorizeContextTokenSecurityScanTask(c, "createManualSecurityScan", scan, agentRef); err != nil {
			return err
		}
	}
	probeTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: scan.Namespace,
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &agentRef,
			Workspace: repositoryScanTaskWorkspace(scan, corev1alpha1.WorkspaceIntentRead),
			Execution: repositoryScanValidationExecution(scan),
		},
	}
	ui := GetUserInfo(c)
	if err := refuseWorkerRootTaskForIdentityAgent(c.Context(), h.uncachedReader(), ui, probeTask); err != nil {
		return err
	}
	if enforceTaskCreate {
		if err := authorizeKubernetesTaskCreate(c.Context(), h.uncachedReader(), h.clientset, ui, probeTask); err != nil {
			return err
		}
	}
	if token := contextTokenFromUserInfo(ui); h.contextTokenAuthorization.Enabled() && token != nil {
		if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(c.Context(), h.uncachedReader(), probeTask); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid %s AgentRuntime policy: %v", role, err))
		}
		if err := authorizeContextTokenTaskContextObject(c.Context(), h.uncachedReader(), token, h.contextTokenAuthorization, action, probeTask); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handlers) authorizeContextTokenSecurityScanTask(c fiber.Ctx, action string, scan *corev1alpha1.RepositoryScan, agentRef corev1alpha1.AgentReference) error {
	if !h.contextTokenAuthorization.Enabled() {
		return nil
	}
	ui := GetUserInfo(c)
	if ui == nil || ui.AuthType != AuthTypeContextToken || ui.ContextToken == nil {
		return nil
	}

	token := ui.ContextToken
	failures := contextTokenSecurityScanFailures(token, scan, agentRef)
	if len(failures) == 0 {
		metrics.RecordContextTokenAuthorization(action, "allowed", "ok")
		return nil
	}
	return h.handleContextTokenAuthorizationFailures(token, action, failures)
}

func (h *Handlers) canonicalSecurityFinding(ctx context.Context, namespace string, finding *store.Finding) (*store.Finding, error) {
	repositoryScan := finding.RepositoryScan
	seen := map[string]struct{}{finding.ID: {}}
	for duplicateID := strings.TrimSpace(finding.DuplicateOf); duplicateID != ""; duplicateID = strings.TrimSpace(finding.DuplicateOf) {
		if _, ok := seen[duplicateID]; ok {
			return nil, fmt.Errorf("finding duplicate chain contains a cycle at %s", duplicateID)
		}
		seen[duplicateID] = struct{}{}
		canonical, err := h.securityStore.GetFinding(ctx, namespace, duplicateID)
		if err != nil {
			return nil, err
		}
		if canonical.RepositoryScan != repositoryScan {
			return nil, fmt.Errorf("finding duplicate %s points outside repository scan %s", finding.ID, repositoryScan)
		}
		finding = canonical
	}
	return finding, nil
}

func (h *Handlers) CreateSecurityPullRequest(c fiber.Ctx) error {
	if err := h.ensureSecurityStore(); err != nil {
		return err
	}
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "createSecurityPullRequest", h.contextTokenAuthorization.SecurityWriteScopes); err != nil {
		return err
	}
	finding, err := h.securityStore.GetFinding(c.Context(), namespace, c.Params("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "finding not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get finding: %v", err))
	}
	finding, err = h.canonicalSecurityFinding(c.Context(), namespace, finding)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to resolve canonical finding: %v", err))
	}
	scan, err := h.fetchRepositoryScan(c.Context(), namespace, finding.RepositoryScan)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenSecurityScanTask(c, "createSecurityPullRequest", scan, securityPatchAgentRef(scan)); err != nil {
		return err
	}

	proposals, err := h.securityStore.ListPatchProposals(c.Context(), namespace, finding.ID)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list patch proposals: %v", err))
	}
	currentProposalID := strings.TrimSpace(finding.PatchProposalID)
	if currentProposalID == "" {
		return fiber.NewError(fiber.StatusConflict, "governed pull request receipt is not available yet")
	}
	var proposal *store.PatchProposal
	for i := range proposals {
		if proposals[i].ID == currentProposalID && proposals[i].Status == patchProposalStatusPROpened && proposals[i].PRNumber != nil && proposals[i].PRURL != "" {
			proposal = &proposals[i]
			break
		}
	}
	if proposal == nil {
		return fiber.NewError(fiber.StatusConflict, "governed pull request receipt is not available yet")
	}

	return c.JSON(fiber.Map{
		"prNumber":     *proposal.PRNumber,
		"prURL":        proposal.PRURL,
		apiFieldStatus: "Open",
	})
}

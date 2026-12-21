/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workspace/statusrules"
)

const (
	defaultWorkspaceSlotName     = "default"
	acpWorkspaceSessionUIDMapKey = "sessionUID"
	acpWorkspaceSlotMapKey       = "workspaceSlot"
)

type ACPRuntimeWorkspaceBinding struct {
	Provider          corev1alpha1.WorkspaceProvider
	ReusePolicy       corev1alpha1.WorkspaceReusePolicy
	CleanupPolicy     corev1alpha1.WorkspaceCleanupPolicy
	WorkspaceSlot     string
	SessionUID        string
	SessionKey        string
	TemplateNamespace string
	TemplateName      string
	Class             *ACPWorkspaceClassBinding
	RestoreFrom       *corev1alpha1.WorkspaceCheckpointReference
	BindingDigest     string
}

func acpSubstratePoolSuspendMode(binding *ACPRuntimeWorkspaceBinding) string {
	if binding == nil || binding.Provider != corev1alpha1.WorkspaceProviderSubstrate || binding.Class == nil ||
		!slices.Contains(binding.Class.AllowedOnDetach, string(workspacev1alpha1.WorkspaceOnDetachSuspend)) {
		return ""
	}
	return binding.Class.SuspendMode
}

func resolveACPWorkspaceBindingWithClass(
	task *corev1alpha1.Task,
	sessionUID string,
	resolvedClass *acpResolvedWorkspaceClass,
) (*ACPRuntimeWorkspaceBinding, error) {
	if task == nil || task.Spec.Execution == nil || task.Spec.Execution.Workspace == nil {
		return nil, nil
	}
	ws := task.Spec.Execution.Workspace
	if ws.ClassRef == nil || strings.TrimSpace(ws.ClassRef.Name) == "" {
		return nil, fmt.Errorf("execution workspace classRef.name is required")
	}
	if resolvedClass == nil {
		return nil, fmt.Errorf("execution workspace classRef requires a resolved workspace class before binding")
	}
	return resolveACPClassWorkspaceBinding(task, sessionUID, resolvedClass)
}

func resolveACPWorkspaceSessionScope(
	task *corev1alpha1.Task,
	sessionUID string,
) (corev1alpha1.WorkspaceReusePolicy, string, string, string, error) {
	ws := task.Spec.Execution.Workspace
	reuse := ws.ReusePolicy
	if reuse == "" {
		reuse = corev1alpha1.WorkspaceReusePolicyNone
	}
	slot := strings.TrimSpace(ws.WorkspaceSlot)
	if slot == "" {
		slot = defaultWorkspaceSlotName
	}
	sessionKey := ""
	switch reuse {
	case corev1alpha1.WorkspaceReusePolicyNone:
		if task.Spec.SessionRef != nil && strings.TrimSpace(task.Spec.SessionRef.Name) != "" {
			return "", "", "", "", fmt.Errorf("execution workspace reusePolicy none cannot be used with spec.sessionRef; use reusePolicy session")
		}
		sessionUID = ""
		sessionKey = "task:" + string(task.UID)
	case corev1alpha1.WorkspaceReusePolicySession:
		if task.Spec.SessionRef == nil || strings.TrimSpace(task.Spec.SessionRef.Name) == "" {
			return "", "", "", "", fmt.Errorf("execution workspace reusePolicy session requires spec.sessionRef.name")
		}
		if slot != defaultWorkspaceSlotName {
			return "", "", "", "", fmt.Errorf("execution workspace reusePolicy session supports only workspaceSlot %q until RuntimeSession controls are slot-scoped", defaultWorkspaceSlotName)
		}
		sessionUID = strings.TrimSpace(sessionUID)
		if sessionUID == "" {
			return "", "", "", "", fmt.Errorf("execution workspace reusePolicy session requires an immutable Session UID")
		}
		if err := store.ValidateControlIdentifier("execution workspace Session UID", sessionUID); err != nil {
			return "", "", "", "", err
		}
		sessionKey = "session:" + sessionUID
	default:
		return "", "", "", "", fmt.Errorf("execution workspace reusePolicy %q is not supported", reuse)
	}
	return reuse, slot, sessionUID, sessionKey, nil
}

func resolveACPClassWorkspaceBinding(
	task *corev1alpha1.Task,
	sessionUID string,
	resolvedClass *acpResolvedWorkspaceClass,
) (*ACPRuntimeWorkspaceBinding, error) {
	ws := task.Spec.Execution.Workspace
	if task.UID == "" {
		return nil, fmt.Errorf("task UID is required for an execution workspace binding")
	}
	reuse, slot, sessionUID, sessionKey, err := resolveACPWorkspaceSessionScope(task, sessionUID)
	if err != nil {
		return nil, err
	}
	if !acpWorkspaceReuseScopeAllowed(reuse, resolvedClass) {
		return nil, fmt.Errorf(
			"execution workspace reusePolicy %q is not allowed by class %q; allowed reuse scopes are %v",
			reuse, resolvedClass.Binding.Name, resolvedClass.AllowedReuseScopes,
		)
	}
	effectiveOnDetach, err := effectiveACPWorkspaceOnDetach(ws.OnDetach, resolvedClass)
	if err != nil {
		return nil, err
	}
	if effectiveOnDetach == workspacev1alpha1.WorkspaceOnDetachSuspend &&
		reuse != corev1alpha1.WorkspaceReusePolicySession {
		return nil, fmt.Errorf(
			"execution workspace onDetach Suspend requires reusePolicy session; a per-Task workspace has no continuation to resume into",
		)
	}
	if resolvedClass.Binding.ControllerName == "" || string(resolvedClass.Backend) != resolvedClass.Binding.ControllerName || resolvedClass.SubstrateTemplateNamespace != "" || resolvedClass.SubstrateTemplateName != "" {
		return nil, fmt.Errorf("execution workspace bindings require a registered external provider; legacy bindings are cleanup-only")
	}
	class := resolvedClass.Binding
	class.EffectiveOnDetach = string(effectiveOnDetach)
	binding := &ACPRuntimeWorkspaceBinding{
		Provider:      resolvedClass.Backend,
		ReusePolicy:   reuse,
		CleanupPolicy: corev1alpha1.WorkspaceCleanupPolicyDelete,
		WorkspaceSlot: slot, SessionUID: sessionUID, SessionKey: sessionKey,
		Class:       &class,
		RestoreFrom: ws.RestoreFrom.DeepCopy(),
	}
	if err := validateACPWorkspaceRestoreReference(binding); err != nil {
		return nil, err
	}
	digest, err := acpWorkspaceBindingDigest(binding)
	if err != nil {
		return nil, err
	}
	binding.BindingDigest = digest
	return binding, nil
}

func validateSubstrateWorkspaceTemplateReference(namespace, name string) error {
	if errs := validation.IsDNS1123Label(namespace); len(errs) != 0 {
		return fmt.Errorf("execution workspace substrate templateRef.namespace %q is invalid: %s", namespace, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
		return fmt.Errorf("execution workspace substrate templateRef.name %q is invalid: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

func validateACPWorkspaceBindingRequestWithClass(
	task *corev1alpha1.Task,
	resolvedClass *acpResolvedWorkspaceClass,
) (*ACPRuntimeWorkspaceBinding, error) {
	validationSessionUID := ""
	if task != nil && task.Spec.Execution != nil && task.Spec.Execution.Workspace != nil &&
		task.Spec.Execution.Workspace.ReusePolicy == corev1alpha1.WorkspaceReusePolicySession {
		validationSessionUID = "validation-only"
	}
	return resolveACPWorkspaceBindingWithClass(task, validationSessionUID, resolvedClass)
}

func acpWorkspaceSessionIdentityRequest(task *corev1alpha1.Task) (string, string, bool, error) {
	if task == nil || task.Spec.Execution == nil || task.Spec.Execution.Workspace == nil ||
		task.Spec.Execution.Workspace.ReusePolicy != corev1alpha1.WorkspaceReusePolicySession {
		return "", "", false, nil
	}
	if task.Spec.SessionRef == nil || strings.TrimSpace(task.Spec.SessionRef.Name) == "" {
		return "", "", false, fmt.Errorf("execution workspace reusePolicy session requires spec.sessionRef.name")
	}
	name := strings.TrimSpace(task.Spec.SessionRef.Name)
	transcriptBackedPrompt := task.Spec.SessionRef.PromptIncluded && strings.TrimSpace(task.Spec.SessionRef.ThroughMessageID) != ""
	sessionType := defaultACPSessionType
	if gatewaySessionRef(task.Spec.SessionRef) {
		sessionType = store.SessionTypeGateway
	}
	return name, sessionType, transcriptBackedPrompt, nil
}

func (r *TaskReconciler) planACPWorkspaceSessionUID(ctx context.Context, task *corev1alpha1.Task) (string, error) {
	name, sessionType, transcriptBackedPrompt, err := acpWorkspaceSessionIdentityRequest(task)
	if err != nil || name == "" {
		return "", err
	}
	if r.DurableControlStore == nil || r.SessionManager == nil || r.SessionManager.store == nil || r.ControllerEpochManager == nil {
		return "", errors.New("durable Session control, transcript store, and controller epoch are required for session-reused execution workspaces")
	}
	control, err := r.DurableControlStore.GetSessionControl(ctx, task.Namespace, name)
	if err == nil {
		if err := store.ValidateControlIdentifier("execution workspace Session UID", control.SessionUID); err != nil {
			return "", err
		}
		transcript, transcriptErr := r.SessionManager.store.GetSession(ctx, task.Namespace, name)
		if transcriptErr != nil {
			return "", fmt.Errorf("load transcript for execution-workspace Session control: %w", transcriptErr)
		}
		if err := validateTranscriptSession(transcript, sessionType); err != nil {
			return "", err
		}
		return control.SessionUID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if !task.Spec.SessionRef.Create && !transcriptBackedPrompt {
		missing := fmt.Errorf("session %s/%s does not exist and create=false: %w", task.Namespace, name, store.ErrNotFound)
		return "", missingSessionControlError(ctx, r.SessionManager.store, task.Namespace, name, missing)
	}
	transcript, transcriptErr := r.SessionManager.store.GetSession(ctx, task.Namespace, name)
	if transcriptErr == nil {
		if err := validateTranscriptSession(transcript, sessionType); err != nil {
			return "", err
		}
	} else if !errors.Is(transcriptErr, store.ErrNotFound) {
		return "", fmt.Errorf("load transcript session: %w", transcriptErr)
	} else if transcriptBackedPrompt && !task.Spec.SessionRef.Create {
		return "", fmt.Errorf("session %s/%s does not exist and create=false: %w", task.Namespace, name, store.ErrNotFound)
	}
	uid, err := newACPSessionUID()
	if err != nil {
		return "", fmt.Errorf("generate execution-workspace Session UID proposal: %w", err)
	}
	return uid, nil
}

func (r *TaskReconciler) ensureACPWorkspaceSessionUID(
	ctx context.Context,
	task *corev1alpha1.Task,
	proposedUID string,
) (string, error) {
	name, sessionType, transcriptBackedPrompt, err := acpWorkspaceSessionIdentityRequest(task)
	if err != nil || name == "" {
		return "", err
	}
	if r.DurableControlStore == nil || r.SessionManager == nil || r.SessionManager.store == nil || r.ControllerEpochManager == nil {
		return "", errors.New("durable Session control, transcript store, and controller epoch are required for session-reused execution workspaces")
	}
	proposedUID = strings.TrimSpace(proposedUID)
	if err := store.ValidateControlIdentifier("proposed execution workspace Session UID", proposedUID); err != nil {
		return "", err
	}
	if !task.Spec.SessionRef.Create && !transcriptBackedPrompt {
		if _, err := r.DurableControlStore.GetSessionControl(ctx, task.Namespace, name); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				missing := fmt.Errorf("session %s/%s does not exist and create=false: %w", task.Namespace, name, store.ErrNotFound)
				return "", missingSessionControlError(ctx, r.SessionManager.store, task.Namespace, name, missing)
			}
			return "", err
		}
	}
	fence, err := r.ControllerEpochManager.CurrentFence(ctx)
	if err != nil {
		return "", err
	}
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: r.DurableControlStore,
		Transcripts:     r.SessionManager.store,
		NewSessionUID:   func() (string, error) { return proposedUID, nil },
		Publications:    r.DurableControlStore,
		BranchClaims:    r.DurableControlStore,
	})
	if err != nil {
		return "", err
	}
	control, err := continuity.EnsureSession(ctx, ACPEnsureSessionRequest{
		Namespace: task.Namespace, SessionName: name, SessionType: sessionType,
		RequireExistingTranscript: transcriptBackedPrompt && !task.Spec.SessionRef.Create,
		Fence:                     fence,
	})
	if err != nil {
		return "", err
	}
	return control.SessionUID, nil
}

func acpWorkspaceBindingDigest(binding *ACPRuntimeWorkspaceBinding) (string, error) {
	return acpWorkspaceBindingDigestWithClassOnDetach(binding, false)
}

func legacyACPWorkspaceBindingDigest(binding *ACPRuntimeWorkspaceBinding) (string, error) {
	return acpWorkspaceBindingDigestWithClassOnDetach(binding, true)
}

func acpWorkspaceBindingDigestWithClassOnDetach(
	binding *ACPRuntimeWorkspaceBinding,
	includeClassOnDetach bool,
) (string, error) {
	if binding == nil {
		return "", fmt.Errorf("execution workspace binding is required")
	}
	fields := map[string]string{
		"provider":                   string(binding.Provider),
		"reusePolicy":                string(binding.ReusePolicy),
		"cleanupPolicy":              string(binding.CleanupPolicy),
		acpWorkspaceSlotMapKey:       binding.WorkspaceSlot,
		acpWorkspaceSessionUIDMapKey: binding.SessionUID,
		"sessionKey":                 binding.SessionKey,
		"templateNamespace":          binding.TemplateNamespace,
		"templateName":               binding.TemplateName,
	}
	if binding.RestoreFrom != nil {
		fields["restoreName"], fields["restoreUID"], fields["restoreDigest"] = binding.RestoreFrom.Name, binding.RestoreFrom.UID, binding.RestoreFrom.Digest
	}
	if binding.Class != nil {
		fields["className"] = binding.Class.Name
		fields["classUID"] = binding.Class.UID
		fields["classGeneration"] = fmt.Sprintf("%d", binding.Class.Generation)
		fields["classProfileHash"] = binding.Class.ProfileHash
		fields["classProviderName"] = binding.Class.ProviderName
		fields["classProviderUID"] = binding.Class.ProviderUID
		fields["classProviderConfigUID"] = binding.Class.ProviderConfigUID
		if binding.Class.ControllerName != "" {
			externalDigest, err := acpDomainDigest("external-workspace-binding", map[string]any{
				"controllerName":            binding.Class.ControllerName,
				"lifecycleContractVersion":  binding.Class.LifecycleContractVersion,
				"providerConfigRef":         binding.Class.ProviderConfigRef,
				"providerConfigBinding":     binding.Class.ProviderConfigBinding,
				workspaceParametersRefField: binding.Class.ParametersRef,
				"parametersBinding":         binding.Class.ParametersBinding,
			})
			if err != nil {
				return "", err
			}
			fields["classExternalBinding"] = externalDigest
		}
		if includeClassOnDetach {
			fields["classOnDetach"] = binding.Class.EffectiveOnDetach
		}
		if binding.Class.SuspendMode != "" {
			fields["classSuspendMode"] = binding.Class.SuspendMode
		}
		if binding.Class.SandboxVolume != nil {
			fields["classSandboxVolume"] = strings.Join([]string{
				binding.Class.SandboxVolume.StorageClassName,
				binding.Class.SandboxVolume.StorageClassUID,
				strings.Join(binding.Class.SandboxVolume.AccessModes, ","),
				binding.Class.SandboxVolume.Capacity,
			}, "|")
		}
		if binding.Class.MaxSuspendedWorkspaces != nil {
			fields["classMaxSuspended"] = fmt.Sprintf("%d", *binding.Class.MaxSuspendedWorkspaces)
		}
		if binding.Class.SuspendAfterDetach != "" {
			fields["classSuspendAfterDetach"] = binding.Class.SuspendAfterDetach
		}
	}
	return acpDomainDigest("execution-workspace-binding", fields)
}

func applyACPWorkspaceBindingToPlan(plan ACPRuntimePlan, binding *ACPRuntimeWorkspaceBinding) (ACPRuntimePlan, error) {
	if binding == nil {
		return plan, nil
	}
	if strings.TrimSpace(binding.BindingDigest) == "" {
		return ACPRuntimePlan{}, fmt.Errorf("execution workspace binding digest is required")
	}
	identityFields := map[string]string{"workspaceBindingDigest": binding.BindingDigest}
	poolKind := plan.Profile.ProviderKind
	if binding.ReusePolicy == corev1alpha1.WorkspaceReusePolicySession {
		identityFields = map[string]string{
			acpWorkspaceSessionUIDMapKey: binding.SessionUID,
			acpWorkspaceSlotMapKey:       binding.WorkspaceSlot,
		}
		poolKind = "session"
	} else {
		identityFields[acpRuntimePoolIdentityProfileDigestKey] = string(plan.Digest)
		identityFields[acpRuntimePoolIdentityRuntimeImageKey] = plan.Image
	}
	identity, err := acpDomainDigest("runtime-pool-identity", identityFields)
	if err != nil {
		return ACPRuntimePlan{}, err
	}
	workspace := *binding
	plan.PoolName = acpWorkspaceRuntimePoolName(poolKind, harnessv2.ProfileDigest(identity))
	plan.Workspace = &workspace
	return plan, nil
}

func acpWorkspaceRuntimePoolName(providerKind string, digest harnessv2.ProfileDigest) string {
	hexDigest := strings.TrimPrefix(string(digest), "sha256:")
	return fmt.Sprintf("acp-ws-%s-%s", providerKind, hexDigest[:16])
}

func (r *TaskReconciler) projectACPExecutionWorkspaceStatus(ctx context.Context, task *corev1alpha1.Task) error {
	current := task.Status.ExecutionWorkspace
	if task.Spec.Type != corev1alpha1.TaskTypeAgent || current == nil || task.Status.Execution == nil || !taskManagedByACP(task) {
		return nil
	}
	if (task.Status.Execution.State == corev1alpha1.TaskExecutionStateRunning ||
		task.Status.Execution.State == corev1alpha1.TaskExecutionStateSettling) &&
		current.Phase == corev1alpha1.ExecutionWorkspacePhaseReady {
		return r.refreshACPClassAttachmentIdentity(ctx, task)
	}
	update := statusrules.Update{
		Provider:      current.Provider,
		ReusePolicy:   current.ReusePolicy,
		CleanupPolicy: current.CleanupPolicy,
		Reused:        current.Reused,
	}
	switch {
	case taskExecutionStateTerminal(task.Status.Execution.State):
		if task.Status.Execution.State == corev1alpha1.TaskExecutionStateSucceeded &&
			(task.Status.Delivery == nil || !store.IsTerminalPromptDeliveryState(store.PromptDeliveryState(task.Status.Delivery.State))) {
			return nil
		}
		if current.Phase != corev1alpha1.ExecutionWorkspacePhasePending && current.Phase != corev1alpha1.ExecutionWorkspacePhaseReady {
			return nil
		}
		update.Phase = corev1alpha1.ExecutionWorkspacePhaseReleased
		update.Reason = corev1alpha1.ExecutionWorkspaceReasonReleased
		update.Message = "RuntimeSession attempt settled; this Task's workspace demand is released"
	case task.Status.Execution.State == corev1alpha1.TaskExecutionStateRunning ||
		task.Status.Execution.State == corev1alpha1.TaskExecutionStateSettling:
		if current.Phase != corev1alpha1.ExecutionWorkspacePhasePending {
			return nil
		}
		update.Phase = corev1alpha1.ExecutionWorkspacePhaseReady
		update.Reason = corev1alpha1.ExecutionWorkspaceReasonReady
		update.Message = "RuntimeSession is executing in a workspace-provider-backed RuntimePool"
	default:
		return nil
	}
	next := update.Status()
	statusrules.PreserveReadyTelemetry(next, current)
	if err := r.projectACPClassAttachmentIdentity(ctx, task, next); err != nil {
		return err
	}
	base := task.DeepCopy()
	task.Status.ExecutionWorkspace = next
	return r.Status().Patch(ctx, task, client.MergeFrom(base))
}

func (r *TaskReconciler) refreshACPClassAttachmentIdentity(ctx context.Context, task *corev1alpha1.Task) error {
	current := task.Status.ExecutionWorkspace
	if current == nil || strings.TrimSpace(task.Labels[acpExecutionWorkspaceLinkLabel]) == "" {
		return nil
	}
	next := current.DeepCopy()
	next.ClassRef = nil
	next.WorkspaceRef = nil
	next.State = ""
	next.AttachedEpoch = 0
	if err := r.projectACPClassAttachmentIdentity(ctx, task, next); err != nil {
		return err
	}
	if reflect.DeepEqual(current.ClassRef, next.ClassRef) &&
		reflect.DeepEqual(current.WorkspaceRef, next.WorkspaceRef) &&
		current.State == next.State && current.AttachedEpoch == next.AttachedEpoch {
		return nil
	}
	now := metav1.Now()
	next.LastUpdateTime = &now
	base := task.DeepCopy()
	task.Status.ExecutionWorkspace = next
	return r.Status().Patch(ctx, task, client.MergeFrom(base))
}

func (r *TaskReconciler) projectACPClassAttachmentIdentity(
	ctx context.Context,
	task *corev1alpha1.Task,
	next *corev1alpha1.ExecutionWorkspaceStatus,
) error {
	name := strings.TrimSpace(task.Labels[acpExecutionWorkspaceLinkLabel])
	if name == "" || next == nil {
		return nil
	}
	workspace := &workspacev1alpha1.ExecutionWorkspace{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: name}, workspace); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("project class attachment identity: %w", err)
	}
	if recorded := task.Annotations[acpExecutionWorkspaceUIDAnnotation]; recorded != "" &&
		recorded != string(workspace.UID) {
		return nil
	}
	if workspace.Spec.ClassBinding.Name != "" {
		next.ClassRef = &corev1alpha1.WorkspaceClassReference{Name: workspace.Spec.ClassBinding.Name}
	}
	next.WorkspaceRef = &corev1alpha1.WorkspaceObjectReference{Name: workspace.Name, UID: string(workspace.UID)}
	next.State = string(workspace.Status.State)
	if attachment := workspace.Spec.Attachment; attachment != nil && attachment.TaskRef.UID == task.UID &&
		workspace.Status.AttachedEpoch == attachment.Epoch {
		next.AttachedEpoch = attachment.Epoch
	}
	return nil
}

//nolint:gocyclo // Frozen binding validation keeps all fail-closed identity checks in one auditable boundary.
func validateACPWorkspaceBindingValues(binding *ACPRuntimeWorkspaceBinding) error {
	if binding == nil {
		return nil
	}
	if binding.Class == nil {
		return fmt.Errorf("frozen execution workspace binding requires a class; direct provider bindings are no longer supported")
	}
	if err := validateACPWorkspaceRestoreReference(binding); err != nil {
		return err
	}
	external := binding.Class.ControllerName != ""
	if external {
		if string(binding.Provider) != binding.Class.ControllerName || binding.TemplateNamespace != "" || binding.TemplateName != "" {
			return fmt.Errorf("external workspace binding has a mismatched controller identity or native template")
		}
	} else {
		switch binding.Provider {
		case corev1alpha1.WorkspaceProviderAgentSandbox:
			if binding.TemplateNamespace != "" || binding.TemplateName != "" {
				return fmt.Errorf("frozen agent-sandbox execution workspace binding must not carry a template reference")
			}
		case corev1alpha1.WorkspaceProviderSubstrate:
			if strings.TrimSpace(binding.TemplateNamespace) == "" || strings.TrimSpace(binding.TemplateName) == "" {
				return fmt.Errorf("frozen substrate execution workspace binding is missing the infrastructure template reference")
			}
			if err := validateSubstrateWorkspaceTemplateReference(binding.TemplateNamespace, binding.TemplateName); err != nil {
				return fmt.Errorf("frozen substrate execution workspace binding is invalid: %w", err)
			}
		default:
			return fmt.Errorf("frozen execution workspace provider %q is not supported", binding.Provider)
		}
	}
	if binding.Class != nil && strings.TrimSpace(binding.Class.ProviderConfigUID) == "" {
		return fmt.Errorf("frozen class-backed execution workspace binding is missing the provider config identity")
	}
	if binding.CleanupPolicy != corev1alpha1.WorkspaceCleanupPolicyDelete {
		return fmt.Errorf("frozen execution workspace cleanup policy %q is not supported", binding.CleanupPolicy)
	}
	if binding.ReusePolicy != corev1alpha1.WorkspaceReusePolicyNone && binding.ReusePolicy != corev1alpha1.WorkspaceReusePolicySession {
		return fmt.Errorf("frozen execution workspace reuse policy %q is not supported", binding.ReusePolicy)
	}
	if strings.TrimSpace(binding.WorkspaceSlot) == "" || strings.TrimSpace(binding.SessionKey) == "" {
		return fmt.Errorf("frozen execution workspace binding is incomplete")
	}
	switch binding.ReusePolicy {
	case corev1alpha1.WorkspaceReusePolicyNone:
		if binding.SessionUID != "" || !strings.HasPrefix(binding.SessionKey, "task:") || strings.TrimPrefix(binding.SessionKey, "task:") == "" {
			return fmt.Errorf("frozen per-Task execution workspace binding carries an invalid session identity")
		}
	case corev1alpha1.WorkspaceReusePolicySession:
		if strings.TrimSpace(binding.SessionUID) == "" || binding.SessionKey != "session:"+binding.SessionUID || binding.WorkspaceSlot != defaultWorkspaceSlotName {
			return fmt.Errorf("frozen session-reused execution workspace binding carries an invalid immutable Session identity")
		}
		if err := store.ValidateControlIdentifier("frozen execution workspace Session UID", binding.SessionUID); err != nil {
			return err
		}
	}
	if err := validateACPWorkspaceClassBindingValues(binding.Class); err != nil {
		return err
	}
	if binding.Class != nil && binding.Class.EffectiveOnDetach == string(workspacev1alpha1.WorkspaceOnDetachSuspend) {
		if !external {
			switch binding.Provider {
			case corev1alpha1.WorkspaceProviderSubstrate:
				if binding.Class.SandboxVolume != nil {
					return fmt.Errorf("frozen substrate execution workspace binding must not carry an agent-sandbox durable volume")
				}
			case corev1alpha1.WorkspaceProviderAgentSandbox:
				if binding.Class.SandboxVolume == nil {
					return fmt.Errorf("frozen agent-sandbox execution workspace binding permits Suspend without a frozen durable volume")
				}
			default:
				return fmt.Errorf("frozen execution workspace binding permits Suspend for provider %q", binding.Provider)
			}
		}
		if binding.ReusePolicy != corev1alpha1.WorkspaceReusePolicySession {
			return fmt.Errorf("frozen execution workspace binding permits Suspend without session reuse")
		}
	}
	digest, err := acpWorkspaceBindingDigest(binding)
	if err != nil {
		return err
	}
	if digest != binding.BindingDigest {
		return fmt.Errorf("frozen execution workspace binding digest does not match its canonical identity")
	}
	return nil
}

func validateACPWorkspaceRestoreReference(binding *ACPRuntimeWorkspaceBinding) error {
	ref := binding.RestoreFrom
	if ref == nil {
		return nil
	}
	if binding.Class != nil && binding.Class.ControllerName != "" {
		if binding.Class.LifecycleContractVersion != workspacev1alpha1.LifecycleContractV1 || binding.Class.SuspendMode != "DataOnly" ||
			!slices.Contains(binding.Class.AllowedOnDetach, string(workspacev1alpha1.WorkspaceOnDetachSuspend)) {
			return fmt.Errorf("restoreFrom requires an external lifecycle class permitting DataOnly suspension")
		}
	} else if binding.Provider != corev1alpha1.WorkspaceProviderSubstrate || binding.Class == nil ||
		acpSubstratePoolSuspendMode(binding) != acpWorkspaceSuspendDataOnly {
		return fmt.Errorf("restoreFrom requires a Substrate class permitting DataOnly suspension")
	}
	if len(validation.IsDNS1123Subdomain(ref.Name)) != 0 || strings.TrimSpace(ref.UID) == "" || len(ref.UID) > 128 || !validSHA256Digest(ref.Digest) {
		return fmt.Errorf("restoreFrom requires a valid checkpoint name, exact UID, and SHA-256 digest")
	}
	return nil
}

func acpWorkspaceWorkloadCheckpointReference(ref *corev1alpha1.WorkspaceCheckpointReference) *workspacev1alpha1.WorkloadCheckpointReference {
	if ref == nil {
		return nil
	}
	return &workspacev1alpha1.WorkloadCheckpointReference{Name: ref.Name, UID: types.UID(ref.UID), Digest: ref.Digest}
}

func validateSnapshotACPWorkspaceBindingValues(binding *ACPRuntimeWorkspaceBinding) error {
	if binding == nil {
		return nil
	}
	currentDigest, err := acpWorkspaceBindingDigest(binding)
	if err != nil {
		return err
	}
	canonical := *binding
	canonical.BindingDigest = currentDigest
	if err := validateACPWorkspaceBindingValues(&canonical); err != nil {
		return err
	}
	if binding.BindingDigest == currentDigest {
		return nil
	}
	if binding.Class != nil {
		legacyDigest, err := legacyACPWorkspaceBindingDigest(binding)
		if err != nil {
			return err
		}
		if binding.BindingDigest == legacyDigest {
			return nil
		}
	}
	return fmt.Errorf("frozen execution workspace binding digest does not match its canonical identity")
}

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	prePushMode                     = "prepush"
	prePushDeltaCapabilityTTL       = artifactcap.MaxCapabilityTTL
	prePushDeltaPollInterval        = 2 * time.Second
	prePushDeltaWaitTimeout         = 30 * time.Minute
	prePushDeltaWaitAllowance       = 5 * time.Minute
	prePushValidationInvalidReason  = "PrePushPatchValidationInvalid"
	prePushValidationConflictReason = "PrePushPatchValidationConflict"
	prePushResolverFailedReason     = "PrePushDependencyResolutionFailed"
	prePushValidationFailedReason   = "PrePushPatchValidationFailed"
)

func (d *ACPDispatcher) validateSecurityPatchDeltaBeforePublication(
	ctx context.Context,
	task *corev1alpha1.Task,
	baseline harnessv2.WorkspaceBaseline,
	delta harnessv2.WorkspaceDeltaDescriptor,
) error {
	if !isRepositoryScanOwnedWriteTask(task) || delta.Artifact == nil {
		return nil
	}
	scan, err := d.owningRepositoryScanForPatchTask(ctx, task)
	if err != nil {
		return err
	}
	if scan == nil {
		return &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  "PrePushPatchValidationOwnerMissing",
			message: "owning RepositoryScan could not be resolved for security patch Task",
		}
	}
	if scan.Spec.PatchVerification == nil {
		return nil
	}
	step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, d.VerificationProfileCatalog)
	if errMsg != "" {
		return &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  prePushValidationInvalidReason,
			message: errMsg,
		}
	}
	if len(d.ArtifactCapabilitySecret) < artifactcap.MinSecretBytes || d.ArtifactReservations == nil {
		return &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  "PrePushPatchValidationUnavailable",
			message: "artifact capability authority is unavailable for pre-push patch validation",
		}
	}

	workspace := prePushDeltaValidationWorkspace(task, scan, baseline.Revision)
	if workspace == nil {
		return &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  prePushValidationInvalidReason,
			message: "security patch Task workspace is required for pre-push validation",
		}
	}
	if step.requireFailBeforePass {
		baseStep := step
		if step.dependencyResolution != nil {
			baseDepDigest, err := d.runPrePushDependencyResolution(ctx, scan, task, workspace, "prepush-base", baseline.Revision, nil, step.dependencyResolution)
			if err != nil {
				return err
			}
			baseStep.dependencyDigest = baseDepDigest
		}
		if err := d.runPrePushBaselineVerification(ctx, scan, task, workspace, baseline.Revision, baseStep); err != nil {
			return err
		}
	}

	if step.dependencyResolution != nil {
		patchedDepDigest, err := d.runPrePushDependencyResolution(ctx, scan, task, workspace, "prepush", baseline.Revision, &delta, step.dependencyResolution)
		if err != nil {
			return err
		}
		step.dependencyDigest = patchedDepDigest
	}

	depClaim, depEco := dependencyBindingFields(step.dependencyResolution)
	validationTaskName := prePushDeltaValidationTaskNameWithBindings(
		scan.Name,
		task.Name,
		"patched",
		baseline.Revision,
		workspace.GitRepo,
		workspace.SubPath,
		delta.Artifact.Digest,
		step.image,
		step.command,
		step.platform,
		step.backend,
		depClaim,
		depEco,
		step.dependencyDigest,
	)
	capabilitySecretName := validationTaskName + "-delta-cap"
	findingID := strings.TrimSpace(task.Labels[labels.LabelSecurityFindingID])
	scanRunID := strings.TrimSpace(task.Labels[labels.LabelSecurityScanID])

	binding := artifactcap.OperationRequest{
		Operation:     artifactcap.OperationDownload,
		ObjectDigest:  delta.Artifact.Digest,
		Identity:      artifactcap.Identity{Namespace: task.Namespace, TaskID: string(task.UID)},
		ContentLength: delta.Artifact.SizeBytes,
		MediaType:     artifactcap.MediaTypeWorkspaceDelta,
		OperationID:   "prepush-validate-" + validationTaskName,
	}
	authz, err := d.grantPrePushDeltaDownload(ctx, scan, capabilitySecretName, binding)
	if err != nil {
		return err
	}
	defer d.cleanupPrePushDeltaCapabilitySecret(context.WithoutCancel(ctx), scan, capabilitySecretName)

	timeout := metav1.Duration{Duration: patchVerifyTimeout}
	priority := int32(745)
	verifyTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      validationTaskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           scheduledRunLabelValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    scanRunID,
				labels.LabelSecurityMode:      prePushMode,
				labels.LabelSecurityStage:     security.StagePatchVerify,
				labels.LabelSecurityFindingID: findingID,
			},
			Annotations: map[string]string{
				labels.AnnotationWorkspaceInitContainer:          scheduledRunLabelValue,
				labels.AnnotationValidationDeltaDigest:           delta.Artifact.Digest,
				labels.AnnotationValidationDeltaSize:             strconv.FormatInt(delta.Artifact.SizeBytes, 10),
				labels.AnnotationValidationDeltaRelativeRoot:     strings.TrimSpace(delta.RelativeRoot),
				labels.AnnotationValidationDeltaRequestDigest:    authz.RequestDigest,
				labels.AnnotationValidationDeltaCapabilitySecret: capabilitySecretName,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeContainer,
			Image:     step.image,
			Command:   []string{patchVerifyShell, "-c"},
			Args:      []string{step.command},
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: workspace,
		},
	}
	applyDependencyBundleAnnotations(verifyTask, step.dependencyResolution, step.dependencyDigest)
	applyVerificationBackendAnnotation(verifyTask, step.backend)

	applyVerificationPlatformExecution(verifyTask, step.platform)
	ensured, err := d.ensurePrePushValidationTask(ctx, scan, verifyTask)
	if err != nil {
		return err
	}

	return d.waitForPrePushDeltaValidation(ctx, scan, verifyTask, ensured.UID, prePushExpectation{harness: step.harness, requireTestPass: step.requireFailBeforePass, renewGrant: d.prePushDeltaGrantRenewal(scan, capabilitySecretName, binding)})
}

func (d *ACPDispatcher) runPrePushBaselineVerification(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	workspace *corev1alpha1.WorkspaceConfig,
	baselineRevision string,
	step patchVerificationStep,
) error {
	depClaim, depEco := dependencyBindingFields(step.dependencyResolution)
	baseTaskName := prePushDeltaValidationTaskNameWithBindings(
		scan.Name,
		patchTask.Name,
		"base",
		baselineRevision,
		workspace.GitRepo,
		workspace.SubPath,
		"",
		step.image,
		step.command,
		step.platform,
		step.backend,
		depClaim,
		depEco,
		step.dependencyDigest,
	)
	timeout := metav1.Duration{Duration: patchVerifyTimeout}
	priority := int32(745)
	baseTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      baseTaskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           scheduledRunLabelValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    strings.TrimSpace(patchTask.Labels[labels.LabelSecurityScanID]),
				labels.LabelSecurityMode:      "prepush-base",
				labels.LabelSecurityStage:     security.StagePatchVerify,
				labels.LabelSecurityFindingID: strings.TrimSpace(patchTask.Labels[labels.LabelSecurityFindingID]),
			},
			Annotations: map[string]string{
				labels.AnnotationWorkspaceInitContainer: scheduledRunLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeContainer,
			Image:     step.image,
			Command:   []string{patchVerifyShell, "-c"},
			Args:      []string{step.command},
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: workspace.DeepCopy(),
		},
	}
	applyVerificationPlatformExecution(baseTask, step.platform)
	applyDependencyBundleAnnotations(baseTask, step.dependencyResolution, step.dependencyDigest)
	applyVerificationBackendAnnotation(baseTask, step.backend)
	ensured, err := d.ensurePrePushValidationTask(ctx, scan, baseTask)
	if err != nil {
		return err
	}
	return d.waitForPrePushDeltaValidation(ctx, scan, baseTask, ensured.UID, prePushExpectation{harness: step.harness, expectNonZeroExit: true})
}

func applyVerificationPlatformExecution(task *corev1alpha1.Task, platform string) {
	if task == nil || strings.TrimSpace(platform) == "" {
		return
	}
	osName, arch, err := security.ParseVerificationPlatform(platform)
	if err != nil || osName == "" || arch == "" {
		return
	}
	if task.Spec.Execution == nil {
		task.Spec.Execution = &corev1alpha1.ExecutionSpec{}
	}
	if task.Spec.Execution.NodeSelector == nil {
		task.Spec.Execution.NodeSelector = map[string]string{}
	}
	task.Spec.Execution.NodeSelector["kubernetes.io/os"] = osName
	task.Spec.Execution.NodeSelector["kubernetes.io/arch"] = arch
}

func applyVerificationBackendAnnotation(task *corev1alpha1.Task, backend string) {
	if task == nil {
		return
	}
	backend = strings.TrimSpace(backend)
	if backend == "" || backend == security.VerificationBackendConfinedK8sJob {
		return
	}
	if task.Annotations == nil {
		task.Annotations = map[string]string{}
	}
	task.Annotations[labels.AnnotationVerificationBackend] = backend
}

func applyDependencyBundleAnnotations(
	task *corev1alpha1.Task,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	digest string,
) {
	if task == nil || spec == nil || strings.TrimSpace(digest) == "" {
		return
	}
	if task.Annotations == nil {
		task.Annotations = map[string]string{}
	}
	task.Annotations[labels.AnnotationDependencyBundleClaim] = strings.TrimSpace(spec.BundleClaimName)
	task.Annotations[labels.AnnotationDependencyBundleDigest] = strings.TrimSpace(digest)
	task.Annotations[labels.AnnotationDependencyBundleEcosystem] = security.NormalizeDependencyEcosystem(spec.Ecosystem)
}

func (d *ACPDispatcher) runPrePushDependencyResolution(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	workspace *corev1alpha1.WorkspaceConfig,
	phase string,
	baselineRevision string,
	delta *harnessv2.WorkspaceDeltaDescriptor,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
) (string, error) {
	keyRef := baselineRevision
	if delta != nil && delta.Artifact != nil && strings.TrimSpace(delta.Artifact.Digest) != "" {
		keyRef = baselineRevision + "+" + strings.TrimSpace(delta.Artifact.Digest)
	}
	subPath := scan.Spec.SubPath
	if workspace != nil {
		subPath = workspace.SubPath
	}
	desired, digest, err := buildDesiredDependencyResolverTaskWithSubPath(scan, spec, phase, keyRef, subPath, false)
	if err != nil {
		return "", &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  prePushValidationInvalidReason,
			message: fmt.Sprintf("build pre-push dependency resolver task: %v", err),
		}
	}
	if patchTask != nil && strings.TrimSpace(string(patchTask.UID)) != "" {
		desired.Name = dependencyResolverTaskName(
			scan.Name,
			phase,
			keyRef+"@"+string(patchTask.UID),
			spec.Ecosystem,
			digest,
			spec.ResolverImage,
			spec.BundleClaimName,
			desired.Spec.Args[0],
			effectiveDependencyResolverTimeout(spec),
		)
	}
	desired.Spec.Workspace = workspace.DeepCopy()
	baseName := desired.Name
	for attempt := range dependencyResolverMaxAttempts {
		task := desired.DeepCopy()
		task.Name = dependencyResolverAttemptName(baseName, attempt)
		err = d.runPrePushDependencyResolverTask(ctx, scan, patchTask, task, delta)
		failure, ok := errors.AsType[*acpDeliveryError](err)
		if !ok || failure.reason != prePushResolverFailedReason {
			break
		}
		failure.reason = prePushValidationFailedReason
	}
	if err != nil {
		return "", err
	}
	return digest, nil
}

func (d *ACPDispatcher) runPrePushDependencyResolverTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	desired *corev1alpha1.Task,
	delta *harnessv2.WorkspaceDeltaDescriptor,
) error {
	var renewGrant func(context.Context) error
	if delta != nil && delta.Artifact != nil {
		capabilitySecretName := desired.Name + "-delta-cap"
		binding := artifactcap.OperationRequest{
			Operation:     artifactcap.OperationDownload,
			ObjectDigest:  delta.Artifact.Digest,
			Identity:      artifactcap.Identity{Namespace: patchTask.Namespace, TaskID: string(patchTask.UID)},
			ContentLength: delta.Artifact.SizeBytes,
			MediaType:     artifactcap.MediaTypeWorkspaceDelta,
			OperationID:   "prepush-deps-" + desired.Name,
		}
		authz, err := d.grantPrePushDeltaDownload(ctx, scan, capabilitySecretName, binding)
		if err != nil {
			return err
		}
		defer d.cleanupPrePushDeltaCapabilitySecret(context.WithoutCancel(ctx), scan, capabilitySecretName)
		renewGrant = d.prePushDeltaGrantRenewal(scan, capabilitySecretName, binding)
		desired.Annotations[labels.AnnotationValidationDeltaDigest] = delta.Artifact.Digest
		desired.Annotations[labels.AnnotationValidationDeltaSize] = strconv.FormatInt(delta.Artifact.SizeBytes, 10)
		desired.Annotations[labels.AnnotationValidationDeltaRelativeRoot] = strings.TrimSpace(delta.RelativeRoot)
		desired.Annotations[labels.AnnotationValidationDeltaRequestDigest] = authz.RequestDigest
		desired.Annotations[labels.AnnotationValidationDeltaCapabilitySecret] = capabilitySecretName
	}
	ensured, err := d.ensurePrePushValidationTask(ctx, scan, desired)
	if err != nil {
		return err
	}
	return d.waitForPrePushDeltaValidation(ctx, scan, desired, ensured.UID, prePushExpectation{renewGrant: renewGrant})
}

func (r *TaskReconciler) isVerifiedPrePushPatchVerifyTask(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	if isPublicationCheck(task) {
		err := verifyPublicationCheckOwner(ctx, uncachedReader(r.APIReader, r.Client), task, r.ArtifactCapabilitySecret)
		return err == nil, nil
	}
	if !isRepositoryScanPatchVerifyTask(task) && !isRepositoryScanDependencyResolverTask(task) {
		return false, nil
	}
	mode := strings.TrimSpace(task.Labels[labels.LabelSecurityMode])
	if mode != prePushMode && mode != "prepush-base" {
		return false, nil
	}
	owner := metav1.GetControllerOf(task)
	if owner == nil {
		return false, nil
	}
	reader := uncachedReader(r.APIReader, r.Client)
	scan := &corev1alpha1.RepositoryScan{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: owner.Name}, scan); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if scan.UID != owner.UID || scan.Spec.PatchVerification == nil {
		return false, nil
	}
	if isRepositoryScanDependencyResolverTask(task) && scan.Spec.PatchVerification.DependencyResolution == nil {
		return false, nil
	}
	return true, nil
}

func isRepositoryScanOwnedWriteTask(task *corev1alpha1.Task) bool {
	if task == nil || task.Spec.Workspace == nil || task.Spec.Workspace.Intent != corev1alpha1.WorkspaceIntentWrite {
		return false
	}
	owner := metav1.GetControllerOf(task)
	return owner != nil &&
		owner.Kind == repositoryScanResourceKind &&
		owner.APIVersion == corev1alpha1.GroupVersion.String()
}

func prePushDeltaValidationWorkspace(
	task *corev1alpha1.Task,
	scan *corev1alpha1.RepositoryScan,
	baselineRevision string,
) *corev1alpha1.WorkspaceConfig {
	if task == nil || task.Spec.Workspace == nil {
		return nil
	}
	src := task.Spec.Workspace
	repo := strings.TrimSpace(src.GitRepo)
	if repo == "" && scan != nil {
		repo = strings.TrimSpace(scan.Spec.RepoURL)
	}
	if repo == "" {
		return nil
	}
	readCred := src.ReadCredentialRef
	if readCred == nil && scan != nil {
		if secretRef := repositoryScanReadCredentialRef(scan); secretRef != nil {
			readCred = &corev1alpha1.WorkspaceCredentialReference{Name: secretRef.Name}
		}
	}
	ws := &corev1alpha1.WorkspaceConfig{
		Intent:            corev1alpha1.WorkspaceIntentRead,
		GitRepo:           repo,
		SubPath:           strings.TrimSpace(src.SubPath),
		ReadCredentialRef: readCred.DeepCopy(),
	}
	if rev := strings.TrimSpace(baselineRevision); rev != "" {
		ws.Ref = rev
	} else if ref := strings.TrimSpace(src.Ref); ref != "" {
		ws.Ref = ref
	} else if branch := strings.TrimSpace(src.Branch); branch != "" {
		ws.Branch = branch
	}
	return ws
}

func (d *ACPDispatcher) ensurePrePushValidationTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	desired *corev1alpha1.Task,
) (*corev1alpha1.Task, error) {
	existing := &corev1alpha1.Task{}
	err := d.Client.Get(ctx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, existing)
	if apierrors.IsNotFound(err) {
		createErr := d.Client.Create(ctx, desired)
		if createErr == nil {
			return desired, nil
		}
		if !apierrors.IsAlreadyExists(createErr) {
			return nil, fmt.Errorf("create pre-push patch validation task: %w", createErr)
		}
		if getErr := d.Client.Get(ctx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, existing); getErr != nil {
			return nil, fmt.Errorf("read existing pre-push patch validation task: %w", getErr)
		}
	} else if err != nil {
		return nil, fmt.Errorf("read pre-push patch validation task: %w", err)
	}
	if !prePushValidationTaskMatchesDesired(scan, existing, desired) {
		return nil, &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  prePushValidationConflictReason,
			message: fmt.Sprintf("existing pre-push patch validation task %s does not match expected owner, spec, or delta metadata", desired.Name),
		}
	}
	return existing, nil
}

func prePushValidationTaskMatchesDesired(scan *corev1alpha1.RepositoryScan, existing, desired *corev1alpha1.Task) bool {
	if existing == nil || desired == nil || !metav1.IsControlledBy(existing, scan) {
		return false
	}
	for _, key := range []string{
		labels.LabelManaged,
		labels.LabelCreatedBy,
		labels.LabelSecurityTarget,
		labels.LabelSecurityScanID,
		labels.LabelSecurityMode,
		labels.LabelSecurityStage,
		labels.LabelSecurityFindingID,
	} {
		if existing.Labels[key] != desired.Labels[key] {
			return false
		}
	}
	for _, key := range []string{
		labels.AnnotationWorkspaceInitContainer,
		labels.AnnotationValidationDeltaDigest,
		labels.AnnotationValidationDeltaSize,
		labels.AnnotationValidationDeltaRelativeRoot,
		labels.AnnotationValidationDeltaCapabilitySecret,
		labels.AnnotationDependencyBundleClaim,
		labels.AnnotationDependencyBundleDigest,
		labels.AnnotationDependencyBundleEcosystem,
		labels.AnnotationDependencyResolverMirrorURL,
		labels.AnnotationVerificationBackend,
	} {
		if existing.Annotations[key] != desired.Annotations[key] {
			return false
		}
	}
	have := taskSpecWithServerDefaults(existing.Spec)
	want := taskSpecWithServerDefaults(desired.Spec)
	return reflect.DeepEqual(have, want)
}

func (d *ACPDispatcher) owningRepositoryScanForPatchTask(ctx context.Context, task *corev1alpha1.Task) (*corev1alpha1.RepositoryScan, error) {
	owner := metav1.GetControllerOf(task)
	if owner == nil || owner.Kind != repositoryScanResourceKind || owner.APIVersion != corev1alpha1.GroupVersion.String() {
		return nil, nil
	}
	scan := &corev1alpha1.RepositoryScan{}
	reader := d.APIReader
	if reader == nil {
		reader = d.Client
	}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: owner.Name}, scan); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if scan.UID != owner.UID {
		return nil, nil
	}
	return scan, nil
}

func prePushDeltaValidationTaskName(scanName, patchTaskName, phase, baselineRevision, repoURL, subPath, deltaDigest, image, command string) string {
	return prePushDeltaValidationTaskNameWithPlatform(scanName, patchTaskName, phase, baselineRevision, repoURL, subPath, deltaDigest, image, command, "")
}

func dependencyBindingFields(spec *corev1alpha1.RepositoryScanDependencyResolutionSpec) (string, string) {
	if spec == nil {
		return "", ""
	}
	return spec.BundleClaimName, spec.Ecosystem
}

func prePushDeltaValidationTaskNameWithPlatform(scanName, patchTaskName, phase, baselineRevision, repoURL, subPath, deltaDigest, image, command, platform string) string {
	return prePushDeltaValidationTaskNameWithBindings(scanName, patchTaskName, phase, baselineRevision, repoURL, subPath, deltaDigest, image, command, platform, "", "", "", "")
}

func prePushDeltaValidationTaskNameWithBindings(scanName, patchTaskName, phase, baselineRevision, repoURL, subPath, deltaDigest, image, command, platform, backend, depClaim, depEco, depDigest string) string {
	parts := []string{
		scanName,
		patchTaskName,
		strings.TrimSpace(phase),
		strings.TrimSpace(baselineRevision),
		strings.TrimSpace(repoURL),
		strings.TrimSpace(subPath),
		strings.TrimSpace(deltaDigest),
		strings.TrimSpace(image),
		strings.TrimSpace(command),
	}
	if trimmedPlatform := strings.ToLower(strings.TrimSpace(platform)); trimmedPlatform != "" {
		parts = append(parts, trimmedPlatform)
	}
	if trimmedBackend := strings.ToLower(strings.TrimSpace(backend)); trimmedBackend != "" && trimmedBackend != security.VerificationBackendConfinedK8sJob {
		parts = append(parts, trimmedBackend)
	}
	if strings.TrimSpace(depDigest) != "" || strings.TrimSpace(depClaim) != "" || strings.TrimSpace(depEco) != "" {
		parts = append(parts,
			strings.TrimSpace(depClaim),
			security.NormalizeDependencyEcosystem(depEco),
			strings.TrimSpace(depDigest),
		)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	suffix := hex.EncodeToString(sum[:8])
	prefix := strings.ToLower(strings.TrimSpace(scanName)) + "-pv-pre-"
	maxPrefix := patchVerifyMaxTaskNameBytes - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if !strings.HasSuffix(prefix, "-") && len(prefix) < maxPrefix {
			prefix += "-"
		}
	}
	return prefix + suffix
}

func (d *ACPDispatcher) ensurePrePushDeltaCapabilitySecret(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	name string,
	capability string,
) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       scan.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			repositoryMonitorValidationDeltaCapabilityKey: []byte(capability),
		},
	}
	if err := d.Client.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create pre-push delta capability secret: %w", err)
		}
		existing := &corev1.Secret{}
		if getErr := d.Client.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: name}, existing); getErr != nil {
			return fmt.Errorf("read existing pre-push delta capability secret: %w", getErr)
		}
		if !metav1.IsControlledBy(existing, scan) {
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  prePushValidationConflictReason,
				message: fmt.Sprintf("existing secret %s is not owned by RepositoryScan %s", name, scan.Name),
			}
		}
		existing.Data = secret.Data
		if err := d.Client.Update(ctx, existing); err != nil {
			return fmt.Errorf("renew pre-push delta capability secret: %w", err)
		}
		return nil
	}
	return nil
}

func (d *ACPDispatcher) cleanupPrePushDeltaCapabilitySecret(ctx context.Context, scan *corev1alpha1.RepositoryScan, name string) {
	if d.Client == nil || scan == nil || name == "" {
		return
	}
	existing := &corev1.Secret{}
	if err := d.Client.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: name}, existing); err != nil {
		return
	}
	if !metav1.IsControlledBy(existing, scan) {
		return
	}
	_ = d.Client.Delete(ctx, existing)
}

type prePushExpectation struct {
	harness           string
	expectNonZeroExit bool
	requireTestPass   bool
	renewGrant        func(context.Context) error
}

func (d *ACPDispatcher) grantPrePushDeltaDownload(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	secretName string,
	binding artifactcap.OperationRequest,
) (artifactcap.Authorization, error) {
	now := time.Now().UTC()
	authz, err := artifactcap.Issue(d.ArtifactCapabilitySecret, binding, now, prePushDeltaCapabilityTTL)
	if err != nil {
		return authz, fmt.Errorf("issue pre-push delta download capability: %w", err)
	}
	if err := d.ArtifactReservations.Reserve(ctx, binding, now.Add(prePushDeltaCapabilityTTL+artifactcap.MaxClockSkew)); err != nil {
		return authz, fmt.Errorf("reserve pre-push delta download capability: %w", err)
	}
	return authz, d.ensurePrePushDeltaCapabilitySecret(ctx, scan, secretName, authz.Capability)
}

func (d *ACPDispatcher) prePushDeltaGrantRenewal(
	scan *corev1alpha1.RepositoryScan,
	secretName string,
	binding artifactcap.OperationRequest,
) func(context.Context) error {
	renewAt := time.Now().Add(publicationCheckRenewInterval)
	return func(ctx context.Context) error {
		if time.Now().Before(renewAt) {
			return nil
		}
		if _, err := d.grantPrePushDeltaDownload(ctx, scan, secretName, binding); err != nil {
			return err
		}
		renewAt = time.Now().Add(publicationCheckRenewInterval)
		return nil
	}
}

func prePushWaitTimeout(task *corev1alpha1.Task) time.Duration {
	if task.Spec.Timeout == nil {
		return prePushDeltaWaitTimeout
	}
	return max(prePushDeltaWaitTimeout, task.Spec.Timeout.Duration+prePushDeltaWaitAllowance)
}

func (d *ACPDispatcher) waitForPrePushDeltaValidation(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	desired *corev1alpha1.Task,
	expectedUID types.UID,
	expected prePushExpectation,
) error {
	waitTimeout := prePushWaitTimeout(desired)
	waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	reader := d.APIReader
	if reader == nil {
		reader = d.Client
	}
	ticker := time.NewTicker(prePushDeltaPollInterval)
	defer ticker.Stop()

	for {
		current := &corev1alpha1.Task{}
		if err := reader.Get(waitCtx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, current); err != nil {
			return fmt.Errorf("poll pre-push patch validation task %s: %w", desired.Name, err)
		}
		if (expectedUID != "" && current.UID != expectedUID) || !prePushValidationTaskMatchesDesired(scan, current, desired) {
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  prePushValidationConflictReason,
				message: fmt.Sprintf("pre-push patch validation task %s was modified or replaced while waiting for completion", desired.Name),
			}
		}
		if current.Status.Phase.IsTerminal() {
			if isRepositoryScanDependencyResolverTask(current) {
				if current.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
					return nil
				}
				msg := strings.TrimSpace(current.Status.Message)
				if msg == "" {
					msg = "pre-push dependency resolution failed before publication"
				}
				var reason corev1alpha1.TaskDeliveryReason = prePushResolverFailedReason
				if current.Status.Phase == corev1alpha1.TaskPhaseCancelled {
					reason = prePushValidationFailedReason
				}
				return &acpDeliveryError{
					state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
					outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
					reason:  reason,
					message: msg,
				}
			}
			stdout := ""
			if d.ResultStore != nil {
				if current.Status.ResultRef == nil || !current.Status.ResultRef.Available {
					return &acpDeliveryError{
						state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
						outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
						reason:  prePushValidationFailedReason,
						message: fmt.Sprintf("pre-push patch validation task %s completed without a readable result", desired.Name),
					}
				}
				raw, err := d.ResultStore.GetResult(waitCtx, current.Namespace, current.Name)
				if err != nil {
					if store.IsTemporaryStorageError(err) {
						select {
						case <-waitCtx.Done():
							return &acpDeliveryError{
								state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
								outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
								reason:  prePushValidationFailedReason,
								message: fmt.Sprintf("pre-push patch validation task %s did not yield a readable result within %s", desired.Name, waitTimeout),
							}
						case <-ticker.C:
							continue
						}
					}
					return &acpDeliveryError{
						state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
						outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
						reason:  prePushValidationFailedReason,
						message: fmt.Sprintf("failed to read pre-push patch validation result: %v", err),
					}
				}
				stdout = string(raw)
			}
			if expected.expectNonZeroExit {
				if patchVerifyBaseCommandExitedNonZeroWithOutput(current, expected.harness, stdout) {
					return nil
				}
				return &acpDeliveryError{
					state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
					outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
					reason:  prePushValidationFailedReason,
					message: "pre-push baseline verification did not fail with a valid test assertion failure",
				}
			}
			if current.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
				exitCode := 0
				assessment := security.ClassifyVerificationExit(security.VerificationExitInput{
					Harness:         expected.harness,
					Command:         strings.Join(current.Spec.Args, " "),
					Succeeded:       true,
					ExitCode:        &exitCode,
					Stdout:          stdout,
					RequireTestPass: expected.requireTestPass,
				})
				if assessment.Classification != security.VerificationFailureClassPassed {
					return &acpDeliveryError{
						state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
						outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
						reason:  prePushValidationFailedReason,
						message: fmt.Sprintf("pre-push patch validation rejected (%s): %s", assessment.Classification, assessment.Message),
					}
				}
				return nil
			}
			msg := strings.TrimSpace(current.Status.Message)
			if msg == "" {
				msg = "pre-push patch validation failed before publication"
			}
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  prePushValidationFailedReason,
				message: msg,
			}
		}
		if expected.renewGrant != nil {
			if permanent, ok := errors.AsType[*acpDeliveryError](expected.renewGrant(waitCtx)); ok {
				return permanent
			}
		}
		select {
		case <-waitCtx.Done():
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  "PrePushPatchValidationTimeout",
				message: "timed out waiting for pre-push patch validation task to complete",
			}
		case <-ticker.C:
		}
	}
}

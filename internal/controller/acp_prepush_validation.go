package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
)

const (
	prePushDeltaCapabilityTTL = artifactcap.MaxCapabilityTTL
	prePushDeltaPollInterval  = 2 * time.Second
	prePushDeltaWaitTimeout   = 30 * time.Minute
)

func (d *ACPDispatcher) validateSecurityPatchDeltaBeforePublication(
	ctx context.Context,
	task *corev1alpha1.Task,
	baseline harnessv2.WorkspaceBaseline,
	delta harnessv2.WorkspaceDeltaDescriptor,
) error {
	if !isSecurityPatchTask(task) || delta.Artifact == nil {
		return nil
	}
	scan, err := d.owningRepositoryScanForPatchTask(ctx, task)
	if err != nil {
		return err
	}
	if scan == nil || scan.Spec.PatchVerification == nil {
		return nil
	}
	if errMsg := validateRepositoryScanPatchVerificationSpec(scan.Spec.PatchVerification); errMsg != "" {
		return &acpDeliveryError{
			state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
			outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason:  "PrePushPatchValidationInvalid",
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

	validationTaskName := prePushDeltaValidationTaskName(scan.Name, task.Name, delta.Artifact.Digest)
	capabilitySecretName := validationTaskName + "-delta-cap"
	findingID := strings.TrimSpace(task.Labels[labels.LabelSecurityFindingID])
	scanRunID := strings.TrimSpace(task.Labels[labels.LabelSecurityScanID])

	now := time.Now().UTC()
	binding := artifactcap.OperationRequest{
		Operation:     artifactcap.OperationDownload,
		ObjectDigest:  delta.Artifact.Digest,
		Identity:      artifactcap.Identity{Namespace: task.Namespace, TaskID: string(task.UID)},
		ContentLength: delta.Artifact.SizeBytes,
		MediaType:     artifactcap.MediaTypeWorkspaceDelta,
		OperationID:   "prepush-validate-" + validationTaskName,
	}
	authz, err := artifactcap.Issue(d.ArtifactCapabilitySecret, binding, now, prePushDeltaCapabilityTTL)
	if err != nil {
		return fmt.Errorf("issue pre-push delta download capability: %w", err)
	}
	if err := d.ArtifactReservations.Reserve(ctx, binding, now.Add(prePushDeltaCapabilityTTL+artifactcap.MaxClockSkew)); err != nil {
		return fmt.Errorf("reserve pre-push delta download capability: %w", err)
	}

	timeout := metav1.Duration{Duration: patchVerifyTimeout}
	priority := int32(745)
	workspace := repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, baseline.Revision)
	verifyTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      validationTaskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           scheduledRunLabelValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    scanRunID,
				labels.LabelSecurityMode:      "prepush",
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
			Image:     strings.TrimSpace(scan.Spec.PatchVerification.Image),
			Command:   []string{patchVerifyShell, "-c"},
			Args:      []string{strings.TrimSpace(scan.Spec.PatchVerification.Command)},
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: workspace,
		},
	}

	if err := d.ensurePrePushDeltaCapabilitySecret(ctx, scan, capabilitySecretName, authz.Capability); err != nil {
		return err
	}
	defer d.cleanupPrePushDeltaCapabilitySecret(context.WithoutCancel(ctx), scan.Namespace, capabilitySecretName)

	existing := &corev1alpha1.Task{}
	if err := d.Client.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: validationTaskName}, existing); apierrors.IsNotFound(err) {
		if createErr := d.Client.Create(ctx, verifyTask); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			return fmt.Errorf("create pre-push patch validation task: %w", createErr)
		}
	} else if err != nil {
		return fmt.Errorf("read pre-push patch validation task: %w", err)
	}

	return d.waitForPrePushDeltaValidation(ctx, scan.Namespace, validationTaskName)
}

func isSecurityPatchTask(task *corev1alpha1.Task) bool {
	if task == nil || task.Labels == nil {
		return false
	}
	return task.Labels[labels.LabelCreatedBy] == repositorySecurityTaskCreator &&
		task.Labels[labels.LabelSecurityStage] == security.StagePatch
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

func prePushDeltaValidationTaskName(scanName, patchTaskName, deltaDigest string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{scanName, patchTaskName, deltaDigest}, "\n")))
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
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create pre-push delta capability secret: %w", err)
	}
	return nil
}

func (d *ACPDispatcher) cleanupPrePushDeltaCapabilitySecret(ctx context.Context, namespace, name string) {
	if d.Client == nil || name == "" {
		return
	}
	_ = d.Client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
}

func (d *ACPDispatcher) waitForPrePushDeltaValidation(ctx context.Context, namespace, taskName string) error {
	waitCtx, cancel := context.WithTimeout(ctx, prePushDeltaWaitTimeout)
	defer cancel()
	reader := d.APIReader
	if reader == nil {
		reader = d.Client
	}
	ticker := time.NewTicker(prePushDeltaPollInterval)
	defer ticker.Stop()

	for {
		current := &corev1alpha1.Task{}
		if err := reader.Get(waitCtx, types.NamespacedName{Namespace: namespace, Name: taskName}, current); err != nil {
			return fmt.Errorf("poll pre-push patch validation task %s: %w", taskName, err)
		}
		if current.Status.Phase.IsTerminal() {
			if current.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
				return nil
			}
			msg := strings.TrimSpace(current.Status.Message)
			if msg == "" {
				msg = "pre-push patch validation failed before publication"
			}
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  "PrePushPatchValidationFailed",
				message: msg,
			}
		}
		select {
		case <-waitCtx.Done():
			return &acpDeliveryError{
				state:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
				outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
				reason:  "PrePushPatchValidationTimedOut",
				message: "pre-push patch validation did not complete before publication deadline",
			}
		case <-ticker.C:
		}
	}
}

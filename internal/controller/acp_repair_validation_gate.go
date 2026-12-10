/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	defaultRepairValidationPollInterval      = 3 * time.Second
	repairValidationWaitSlack                = 15 * time.Minute
	defaultRepairValidationCapabilityRefresh = time.Minute
	repairValidationCallTimeout              = 30 * time.Second
)

const repairValidationCancelled tools.RepositoryRepairValidationStatus = "cancelled"

var errRepairValidationDeltaConflict = errors.New("repair validation delta binding conflict")

type repairValidationGateOutcome struct {
	required bool
	status   tools.RepositoryRepairValidationStatus
	evidence string
}

func (d *ACPDispatcher) repositoryMonitorRepairGateMonitor(ctx context.Context, task *corev1alpha1.Task) (*corev1alpha1.RepositoryMonitor, bool, string) {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeAgent || task.Spec.Workspace == nil ||
		task.Spec.Workspace.Intent != corev1alpha1.WorkspaceIntentWrite ||
		strings.TrimSpace(task.Spec.Workspace.ExpectedRemoteSHA) == "" {
		return nil, false, ""
	}
	owner := metav1.GetControllerOf(task)
	if owner == nil || owner.APIVersion != corev1alpha1.GroupVersion.String() || owner.Kind != repositoryMonitorResourceKind {
		if taskAutomationMarker(task) == repositoryMonitorResourceKind {
			return nil, true, "The RepositoryMonitor that owns this repair is missing."
		}
		return nil, false, ""
	}
	monitor := &corev1alpha1.RepositoryMonitor{}
	if err := uncachedReader(d.APIReader, d.Client).Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: owner.Name}, monitor); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, true, "The RepositoryMonitor that owns this repair is missing."
		}
		return nil, true, "The RepositoryMonitor that owns this repair could not be read."
	}
	if monitor.UID != owner.UID {
		return nil, true, "The RepositoryMonitor that owns this repair was replaced."
	}
	if monitor.Spec.Validation.RepairCommand == "" {
		return nil, false, ""
	}
	return monitor, true, ""
}

func (d *ACPDispatcher) boundedRepairGateMonitor(ctx context.Context, task *corev1alpha1.Task) (*corev1alpha1.RepositoryMonitor, bool, string) {
	callCtx, cancel := context.WithTimeout(ctx, repairValidationCallTimeout)
	defer cancel()
	return d.repositoryMonitorRepairGateMonitor(callCtx, task)
}

func (d *ACPDispatcher) recheckRepairValidationConfiguration(
	ctx context.Context, task *corev1alpha1.Task, validated *corev1alpha1.RepositoryMonitor, outcome repairValidationGateOutcome,
) repairValidationGateOutcome {
	live, required, unavailable := d.boundedRepairGateMonitor(ctx, task)
	switch {
	case unavailable != "":
		return repairValidationUnavailable("%s", unavailable)
	case !required || live == nil:
		return repairValidationUnavailable("spec.validation.repairCommand was removed while the repair patch was being validated. Nothing was pushed.")
	case live.UID != validated.UID ||
		strings.TrimSpace(live.Spec.Validation.Image) != strings.TrimSpace(validated.Spec.Validation.Image) ||
		tools.RepositoryValidationCommandDigest(live.Spec.Validation.RepairCommand) != tools.RepositoryValidationCommandDigest(validated.Spec.Validation.RepairCommand):
		return repairValidationUnavailable("spec.validation changed while the repair patch was being validated. Nothing was pushed.")
	}
	return outcome
}

func (d *ACPDispatcher) gateRepositoryMonitorRepairPublication(
	ctx context.Context, task *corev1alpha1.Task, attemptID string, fence store.ControllerEpochFence, delta harnessv2.WorkspaceDeltaDescriptor,
) (corev1alpha1.TaskDeliveryStatus, error) {
	ctx = context.WithoutCancel(ctx)
	monitor, required, unavailable := d.boundedRepairGateMonitor(ctx, task)
	if !required {
		return corev1alpha1.TaskDeliveryStatus{}, nil
	}
	outcome := repairValidationGateOutcome{required: true, status: tools.RepositoryRepairValidationUnavailable, evidence: unavailable}
	if unavailable == "" {
		outcome = d.runRepositoryMonitorRepairValidation(ctx, task, monitor, delta)
	}
	if outcome.status == tools.RepositoryRepairValidationPassed {
		outcome = d.recheckRepairValidationConfiguration(ctx, task, monitor, outcome)
	}
	logger := logf.FromContext(ctx)
	switch outcome.status {
	case tools.RepositoryRepairValidationPassed:
		logger.Info("repair patch passed pre-publication validation", "namespace", task.Namespace, "task", task.Name)
		return corev1alpha1.TaskDeliveryStatus{}, nil
	case repairValidationCancelled:
		status := corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateCancelledBeforePublish, Outcome: corev1alpha1.TaskDeliveryOutcomeCancelledBeforePublish,
			Message: "cancellation was requested while the repair patch was being validated; nothing was pushed", LastTransitionTime: nowMeta(),
		}
		settleCtx, cancelSettle := context.WithTimeout(ctx, repairValidationCallTimeout)
		defer cancelSettle()
		if err := d.transitionDelivery(settleCtx, attemptID, fence, store.PromptDeliveryValidating, store.PromptDeliveryCancelledBeforePublish, "cancel-before-publish", status.Message); err != nil {
			return corev1alpha1.TaskDeliveryStatus{}, err
		}
		return status, errACPPublicationCancelled
	case tools.RepositoryRepairValidationFailed:
		logger.Info("repair patch failed pre-publication validation; not publishing", "namespace", task.Namespace, "task", task.Name)
		return corev1alpha1.TaskDeliveryStatus{}, &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason: repositoryMonitorRepairValidationFailedDeliveryReason, message: repairValidationDeliveryMessage(outcome.evidence),
		}
	default:
		logger.Info("repair patch validation was unavailable; failing closed", "namespace", task.Namespace, "task", task.Name)
		return corev1alpha1.TaskDeliveryStatus{}, &acpDeliveryError{
			state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			reason: repositoryMonitorRepairValidationUnavailableDeliveryReason, message: repairValidationDeliveryMessage(outcome.evidence),
		}
	}
}

const repairValidationDeliveryMessageLimit = 960

func repairValidationDeliveryMessage(evidence string) string {
	evidence = strings.TrimSpace(evidence)
	if evidence == "" {
		evidence = "The repair patch did not pass validation. Nothing was pushed."
	}
	if len([]rune(evidence)) <= repairValidationDeliveryMessageLimit {
		return evidence
	}
	return string([]rune(evidence)[:repairValidationDeliveryMessageLimit]) + " [truncated]"
}

func repairValidationUnavailable(format string, args ...any) repairValidationGateOutcome {
	return repairValidationGateOutcome{
		required: true, status: tools.RepositoryRepairValidationUnavailable,
		evidence: boundRepositoryMonitorValidationEvidence(fmt.Sprintf(format, args...)),
	}
}

//nolint:gocyclo // The ordered bind/create/wait/record steps are easier to audit together.
func (d *ACPDispatcher) runRepositoryMonitorRepairValidation(
	ctx context.Context, task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, delta harnessv2.WorkspaceDeltaDescriptor,
) repairValidationGateOutcome {
	if d.RepositoryValidationBindings == nil || d.Client == nil || len(d.ArtifactCapabilitySecret) < artifactcap.MinSecretBytes || d.ArtifactReservations == nil {
		return repairValidationUnavailable("Repair validation is not configured on this controller.")
	}
	if delta.Artifact == nil || delta.Artifact.MediaType != artifactcap.MediaTypeWorkspaceDelta || delta.Artifact.SizeBytes <= 0 {
		return repairValidationUnavailable("The repair patch artifact is unavailable.")
	}
	interval := d.RepairValidationPollInterval
	if interval <= 0 {
		interval = defaultRepairValidationPollInterval
	}
	refresh := d.RepairValidationCapabilityRefresh
	if refresh <= 0 {
		refresh = defaultRepairValidationCapabilityRefresh
	}
	wait := d.RepairValidationWaitTimeout
	if wait <= 0 {
		wait = tools.RepositoryValidationTimeout + repairValidationWaitSlack
	}
	deadline := time.Now().Add(wait)
	runCtx, cancelRun := context.WithDeadline(ctx, deadline)
	defer cancelRun()
	record := func(validationTask *corev1alpha1.Task, outcome repairValidationGateOutcome, binding *store.MonitorEvent, input tools.RepositoryRepairValidationInput) repairValidationGateOutcome {
		recordCtx, cancel := context.WithTimeout(ctx, repairValidationCallTimeout)
		defer cancel()
		return d.recordRepairValidationOutcome(recordCtx, binding, validationTask, input, outcome)
	}

	command := monitor.Spec.Validation.RepairCommand
	input := tools.RepositoryRepairValidationInput{
		Monitor: monitor, RepairTask: task, Image: strings.TrimSpace(monitor.Spec.Validation.Image),
		Command: command, DeltaDigest: delta.Artifact.Digest, RelativeRoot: delta.RelativeRoot,
	}
	validationTask, err := tools.BuildRepositoryRepairValidationTask(input)
	if err != nil {
		return repairValidationUnavailable("The repair validation request is invalid: %v.", err)
	}
	binding, err := tools.RepositoryRepairValidationBindingEvent(input, validationTask)
	if err != nil {
		return repairValidationUnavailable("The repair validation binding is invalid: %v.", err)
	}
	if err := tools.EnsureRepositoryRepairValidationBinding(runCtx, d.RepositoryValidationBindings, binding); err != nil {
		return repairValidationUnavailable("The repair validation binding could not be persisted.")
	}
	if recorded, err := tools.FindRepositoryRepairValidationResult(runCtx, d.RepositoryValidationBindings, task.Namespace, validationTask.Name); err != nil {
		return repairValidationUnavailable("The recorded repair validation result could not be read.")
	} else if recorded != nil {
		verifyCtx, cancel := context.WithTimeout(ctx, repairValidationCallTimeout)
		defer cancel()
		return d.verifiedRepairValidationOutcome(verifyCtx, validationTask.Name, delta.Artifact.Digest, recorded)
	}
	if err := tools.EnsureRepositoryRepairValidationCommandSecret(runCtx, d.Client, tools.BuildRepositoryRepairValidationCommandSecret(task, validationTask, command)); err != nil {
		return repairValidationUnavailable("The repair validation command Secret could not be persisted.")
	}
	if err := d.Client.Create(runCtx, validationTask); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return repairValidationUnavailable("The repair validation Task could not be created.")
		}
		existing := &corev1alpha1.Task{}
		if err := uncachedReader(d.APIReader, d.Client).Get(runCtx, client.ObjectKeyFromObject(validationTask), existing); err != nil {
			return repairValidationUnavailable("The existing repair validation Task could not be read.")
		}
		if !tools.RepositoryRepairValidationTaskMatches(existing, input) {
			return repairValidationUnavailable("An existing repair validation Task does not match this repair.")
		}
		validationTask = existing
	}
	if validationTask.UID == "" {
		return repairValidationUnavailable("The repair validation Task has no identity to bind its patch capability to.")
	}

	var lastIssued time.Time
	bound := false
	capabilityDone := false
	for {
		current := &corev1alpha1.Task{}
		if err := uncachedReader(d.APIReader, d.Client).Get(runCtx, client.ObjectKeyFromObject(validationTask), current); err != nil {
			if apierrors.IsNotFound(err) {
				return record(validationTask, repairValidationUnavailable("The repair validation Task disappeared before it finished."), binding, input)
			}
		} else {
			if current.UID != validationTask.UID {
				return repairValidationUnavailable("The repair validation Task was replaced while it ran.")
			}
			if current.Status.Phase.IsTerminal() {
				cancelled, err := d.taskCancellationRequested(runCtx, task)
				if err != nil {
					return record(current, repairValidationUnavailable("The repair Task cancellation state could not be read."), binding, input)
				}
				if cancelled {
					return repairValidationGateOutcome{required: true, status: repairValidationCancelled}
				}
				return record(current, classifyRepairValidationTask(monitor, current, command), binding, input)
			}
			if !capabilityDone && bound {
				capabilityDone = d.repairValidationPatchDownloadStarted(runCtx, current)
			}
			if !capabilityDone && (lastIssued.IsZero() || time.Since(lastIssued) >= refresh) {
				if err := d.refreshRepairValidationCapability(runCtx, current, delta.Artifact); err != nil {
					if errors.Is(err, errRepairValidationDeltaConflict) {
						return record(current, repairValidationUnavailable("The repair validation capability Secret belongs to another Task."), binding, input)
					}
					logf.FromContext(ctx).Error(err, "refresh repair validation patch capability", "namespace", current.Namespace, "task", current.Name)
				} else {
					lastIssued = time.Now()
				}
			}
			if !bound && !lastIssued.IsZero() {
				if err := d.bindRepairValidationDelta(runCtx, current, delta.Artifact); err != nil {
					if errors.Is(err, errRepairValidationDeltaConflict) {
						return record(current, repairValidationUnavailable("The repair validation Task is bound to a different patch."), binding, input)
					}
					logf.FromContext(ctx).Error(err, "bind repair validation patch", "namespace", current.Namespace, "task", current.Name)
				} else {
					bound = true
				}
			}
		}
		if cancelled, err := d.taskCancellationRequested(runCtx, task); err == nil && cancelled {
			return repairValidationGateOutcome{required: true, status: repairValidationCancelled}
		}
		if runCtx.Err() != nil || time.Now().After(deadline) {
			return record(validationTask, repairValidationUnavailable("The repair validation Task did not finish within %s.", wait), binding, input)
		}
		timer := time.NewTimer(interval)
		select {
		case <-runCtx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (d *ACPDispatcher) repairValidationPatchDownloadStarted(ctx context.Context, validationTask *corev1alpha1.Task) bool {
	var pods corev1.PodList
	if err := uncachedReader(d.APIReader, d.Client).List(ctx, &pods, client.InNamespace(validationTask.Namespace),
		client.MatchingLabels{labels.LabelTask: labels.SelectorValue(validationTask.Name)}); err != nil {
		return false
	}
	for i := range pods.Items {
		for _, status := range pods.Items[i].Status.InitContainerStatuses {
			if status.Name == repositoryMonitorValidationDeltaApplyContainer && status.State.Terminated != nil {
				return true
			}
		}
	}
	return false
}

func (d *ACPDispatcher) bindRepairValidationDelta(ctx context.Context, validationTask *corev1alpha1.Task, artifact *harnessv2.ArtifactReference) error {
	if artifact == nil || artifact.Digest != validationTask.Annotations[labels.AnnotationRepositoryValidationPatchDigest] {
		return errRepairValidationDeltaConflict
	}
	expected, err := repairValidationDeltaAnnotations(validationTask, artifact.SizeBytes)
	if err != nil {
		return fmt.Errorf("%w: %v", errRepairValidationDeltaConflict, err)
	}
	present := false
	for _, key := range repairValidationDeltaAnnotationKeys {
		if value, ok := validationTask.Annotations[key]; ok {
			present = true
			if value != expected[key] {
				return errRepairValidationDeltaConflict
			}
		}
	}
	if present {
		if bound, err := repairValidationDeltaBound(validationTask); err != nil || !bound {
			return errRepairValidationDeltaConflict
		}
		return nil
	}
	patched := validationTask.DeepCopy()
	maps.Copy(patched.Annotations, expected)
	if err := d.Client.Patch(ctx, patched, client.MergeFromWithOptions(validationTask, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("bind repair validation patch annotations: %w", err)
	}
	return nil
}

func (d *ACPDispatcher) refreshRepairValidationCapability(ctx context.Context, validationTask *corev1alpha1.Task, artifact *harnessv2.ArtifactReference) error {
	request := repairValidationDeltaRequest(validationTask, artifact.SizeBytes)
	issuedAt := time.Now().UTC()
	authorization, err := artifactcap.Issue(d.ArtifactCapabilitySecret, request, issuedAt, artifactcap.MaxCapabilityTTL)
	if err != nil {
		return fmt.Errorf("authorize repair patch download: %w", err)
	}
	if err := d.ArtifactReservations.Reserve(ctx, request, issuedAt.Add(artifactcap.MaxCapabilityTTL+artifactcap.MaxClockSkew)); err != nil {
		return fmt.Errorf("reserve repair patch download: %w", err)
	}
	return d.ensureRepairValidationCapabilitySecret(ctx, validationTask, authorization.Capability)
}

func repairValidationCapabilitySecret(validationTask *corev1alpha1.Task, capability string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            tools.RepositoryRepairValidationCapabilitySecretName(validationTask.Name),
			Namespace:       validationTask.Namespace,
			Labels:          repositoryMonitorValidationResourceLabels(validationTask),
			OwnerReferences: []metav1.OwnerReference{repositoryMonitorValidationOwnerReference(validationTask)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{repositoryMonitorValidationDeltaCapabilityKey: []byte(capability)},
	}
}

func (d *ACPDispatcher) ensureRepairValidationCapabilitySecret(ctx context.Context, validationTask *corev1alpha1.Task, capability string) error {
	expected := repairValidationCapabilitySecret(validationTask, capability)
	if err := d.Client.Create(ctx, expected); err == nil {
		return nil
	} else if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create repair validation capability Secret: %w", err)
	}
	existing := &corev1.Secret{}
	if err := d.Client.Get(ctx, client.ObjectKeyFromObject(expected), existing); err != nil {
		return fmt.Errorf("load repair validation capability Secret: %w", err)
	}
	if !metav1.IsControlledBy(existing, validationTask) || existing.Type != corev1.SecretTypeOpaque ||
		!repositoryMonitorValidationMetadataContains(existing.Labels, expected.Labels) {
		return errRepairValidationDeltaConflict
	}
	existing.Data = expected.Data
	if err := d.Client.Update(ctx, existing); err != nil {
		return fmt.Errorf("refresh repair validation capability Secret: %w", err)
	}
	return nil
}

func classifyRepairValidationTask(monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, command string) repairValidationGateOutcome {
	message := strings.TrimSpace(task.Status.Message)
	environmentFailure := ""
	if task.Status.Phase == corev1alpha1.TaskPhaseFailed {
		environmentFailure = repositoryMonitorValidationEnvironmentFailure(monitor, task.Status.ExecutionOutcome)
	}
	switch {
	case task.Status.Phase == corev1alpha1.TaskPhaseSucceeded:
		return repairValidationGateOutcome{required: true, status: tools.RepositoryRepairValidationPassed}
	case environmentFailure != "":
		evidence := fmt.Sprintf("%s The repair validation Task %s could not check the patch. Nothing was pushed.", environmentFailure, task.Name)
		return repairValidationGateOutcome{required: true, status: tools.RepositoryRepairValidationUnavailable, evidence: boundRepositoryMonitorValidationEvidence(evidence)}
	case task.Status.Phase == corev1alpha1.TaskPhaseFailed && task.Status.ExecutionOutcome != nil &&
		task.Status.ExecutionOutcome.Phase == corev1alpha1.TaskPhaseFailed:
		evidence := fmt.Sprintf("The repair patch did not pass spec.validation.repairCommand %q in validation Task %s. Nothing was pushed.", command, task.Name)
		if message != "" {
			evidence += "\n" + message
		}
		return repairValidationGateOutcome{required: true, status: tools.RepositoryRepairValidationFailed, evidence: boundRepositoryMonitorValidationEvidence(evidence)}
	default:
		evidence := fmt.Sprintf("The repair validation Task %s could not run spec.validation.repairCommand and ended in phase %s. Nothing was pushed.", task.Name, task.Status.Phase)
		if message != "" {
			evidence += "\n" + message
		}
		return repairValidationGateOutcome{required: true, status: tools.RepositoryRepairValidationUnavailable, evidence: boundRepositoryMonitorValidationEvidence(evidence)}
	}
}

func (d *ACPDispatcher) recordRepairValidationOutcome(
	ctx context.Context, binding *store.MonitorEvent, validationTask *corev1alpha1.Task,
	input tools.RepositoryRepairValidationInput, outcome repairValidationGateOutcome,
) repairValidationGateOutcome {
	result := tools.RepositoryRepairValidationResult{
		RepairTaskName: input.RepairTask.Name, RepairTaskUID: string(input.RepairTask.UID),
		ValidationTaskName: validationTask.Name, ValidationTaskUID: string(validationTask.UID),
		PatchDigest: input.DeltaDigest, CommandDigest: tools.RepositoryValidationCommandDigest(input.Command),
		Image: input.Image, Status: outcome.status, Evidence: outcome.evidence,
	}
	if err := tools.RecordRepositoryRepairValidationResult(ctx, d.RepositoryValidationBindings, binding, result); err != nil {
		return repairValidationUnavailable("The repair validation result could not be recorded.")
	}
	recorded, err := tools.FindRepositoryRepairValidationResult(ctx, d.RepositoryValidationBindings, validationTask.Namespace, validationTask.Name)
	if err != nil || recorded == nil {
		return repairValidationUnavailable("The recorded repair validation result could not be read back.")
	}
	return d.verifiedRepairValidationOutcome(ctx, validationTask.Name, input.DeltaDigest, recorded)
}

func (d *ACPDispatcher) verifiedRepairValidationOutcome(_ context.Context, validationTaskName, patchDigest string, recorded *tools.RepositoryRepairValidationResult) repairValidationGateOutcome {
	if recorded.ValidationTaskName != validationTaskName || recorded.PatchDigest != patchDigest {
		return repairValidationUnavailable("The recorded repair validation result is for a different patch.")
	}
	switch recorded.Status {
	case tools.RepositoryRepairValidationPassed, tools.RepositoryRepairValidationFailed, tools.RepositoryRepairValidationUnavailable:
		evidence := recorded.Evidence
		if evidence == "" && recorded.Status != tools.RepositoryRepairValidationPassed {
			evidence = "The repair patch did not pass validation. Nothing was pushed."
		}
		return repairValidationGateOutcome{required: true, status: recorded.Status, evidence: evidence}
	default:
		return repairValidationUnavailable("The recorded repair validation result is invalid.")
	}
}

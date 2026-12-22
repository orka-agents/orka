package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	promptResultReceiptRecord = "PromptResultReceipt"
	promptAttemptRecord       = "PromptAttempt"
	taskResultRecord          = "TaskResult"
)

type taskStorageRecordHold struct {
	reason       string
	record       string
	key          string
	expected     string
	terminalTask bool
	afterLoss    string
	taskUID      string
}

func (h taskStorageRecordHold) id() string {
	identity := h.reason + "\x00" + h.record + "\x00" + h.key + "\x00" + h.expected
	if h.taskUID != "" {
		identity += "\x00" + h.taskUID
	}
	sum := sha256.Sum256([]byte(identity))
	return "record-" + hex.EncodeToString(sum[:8])
}

func (h taskStorageRecordHold) message() string {
	what := "is missing"
	if h.reason == corev1alpha1.StorageRecoveryConflictingRecordReason {
		what = "differs from the Kubernetes record"
	}
	expected := "the Kubernetes record no longer holds its digest"
	if h.expected != "" {
		expected = "expected digest " + h.expected
	}
	if h.terminalTask {
		return fmt.Sprintf("hold %s: store record %s %q %s (%s); the Task keeps its terminal status and is not recovered again. "+
			"After recovering storage, set the %s annotation to %s to continue, which resumes recovery if the record is found and otherwise %s",
			h.id(), h.record, h.key, what, expected, corev1alpha1.StorageRecoveryAcknowledgedAnnotation, h.id(), h.afterLoss)
	}
	return fmt.Sprintf("hold %s: store record %s %q %s (%s); the prompt is not run again and success is not reported. "+
		"After recovering storage, set the %s annotation to %s to continue, which records the outcome as unknown if the record is still missing",
		h.id(), h.record, h.key, what, expected, corev1alpha1.StorageRecoveryAcknowledgedAnnotation, h.id())
}

type taskStorageRecordObservation struct {
	fence          store.ControllerEpochFence
	attempt        store.PromptAttempt
	attemptMissing bool
	recordMissing  func(context.Context) (bool, error)
}

type taskStorageRecordHoldError struct {
	hold taskStorageRecordHold
}

func (e *taskStorageRecordHoldError) Error() string {
	return fmt.Sprintf("%v: %s", store.ErrStorageRecoveryRequired, e.hold.message())
}

func (e *taskStorageRecordHoldError) Is(target error) bool {
	return target == store.ErrStorageRecoveryRequired || target == store.ErrNotReady
}

func (d *ACPDispatcher) settleTaskStorageRecordHold(
	ctx context.Context, task *corev1alpha1.Task, observed taskStorageRecordObservation, hold taskStorageRecordHold,
) error {
	if strings.TrimSpace(task.Annotations[corev1alpha1.StorageRecoveryAcknowledgedAnnotation]) == hold.id() {
		_, err := d.setTaskStorageRecordCondition(ctx, task, observed, metav1.Condition{
			Type: corev1alpha1.ConditionStorageRecoveryRequired, Status: metav1.ConditionFalse,
			Reason:  corev1alpha1.StorageRecoveryAcknowledgedReason,
			Message: fmt.Sprintf("hold %s was acknowledged; recovery continued without the store record", hold.id()),
		})
		return err
	}
	changed, err := d.setTaskStorageRecordCondition(ctx, task, observed, metav1.Condition{
		Type: corev1alpha1.ConditionStorageRecoveryRequired, Status: metav1.ConditionTrue,
		Reason: hold.reason, Message: hold.message(),
	})
	if err != nil {
		return err
	}
	if changed {
		logf.FromContext(ctx).Error(store.ErrStorageRecoveryRequired, "ACP Task is held for storage recovery",
			"namespace", task.Namespace, "task", task.Name, "hold", hold.id(), "reason", hold.reason,
			"record", hold.record, "key", hold.key)
	}
	return &taskStorageRecordHoldError{hold: hold}
}

func (d *ACPDispatcher) clearTaskStorageRecordHold(ctx context.Context, task *corev1alpha1.Task, observed taskStorageRecordObservation) error {
	if !meta.IsStatusConditionTrue(task.Status.Conditions, corev1alpha1.ConditionStorageRecoveryRequired) {
		return nil
	}
	_, err := d.setTaskStorageRecordCondition(ctx, task, observed, metav1.Condition{
		Type: corev1alpha1.ConditionStorageRecoveryRequired, Status: metav1.ConditionFalse,
		Reason:  corev1alpha1.StorageRecoveryRecordFoundReason,
		Message: "the store record the Task was held for was found",
	})
	return err
}

func (d *ACPDispatcher) releaseSettledTaskStorageHold(ctx context.Context, latest *corev1alpha1.Task) (bool, error) {
	if !meta.IsStatusConditionTrue(latest.Status.Conditions, corev1alpha1.ConditionStorageRecoveryRequired) {
		return false, nil
	}
	attemptID, err := promptAttemptIDFromTaskUID(latest, acpTaskControlUID(latest))
	if err != nil {
		return false, err
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch attempt.ExecutionState {
	case store.PromptExecutionSucceeded:
	case store.PromptExecutionOutcomeUnknown:
		found, err := d.settledResultReceiptFound(ctx, latest, attempt)
		if err != nil || !found {
			return false, err
		}
	case store.PromptExecutionQueued, store.PromptExecutionReserved,
		store.PromptExecutionSessionStarting, store.PromptExecutionPlanned, store.PromptExecutionSubmitting,
		store.PromptExecutionSubmittedUnknown, store.PromptExecutionAccepted, store.PromptExecutionRunning,
		store.PromptExecutionSettling, store.PromptExecutionFailed, store.PromptExecutionCancelled:
		fallthrough
	default:
		return false, nil
	}
	meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
		Type: corev1alpha1.ConditionStorageRecoveryRequired, Status: metav1.ConditionFalse,
		Reason: corev1alpha1.StorageRecoveryRecordFoundReason, ObservedGeneration: latest.Generation,
		Message: "the store record the Task was held for was found",
	})
	return true, nil
}

func (d *ACPDispatcher) settledResultReceiptFound(ctx context.Context, task *corev1alpha1.Task, attempt *store.PromptAttempt) (bool, error) {
	receipts, ok := d.ResultStore.(store.PromptResultReceiptStore)
	if !ok {
		return false, nil
	}
	receipt, err := receipts.GetPromptResultReceipt(ctx, attempt.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	version, ok := acpSettlingOperationVersion(receipt.OperationID)
	if !ok || version >= attempt.Version {
		return false, nil
	}
	digest, err := acpSettlingTransitionDigest(attempt.ID, version, receipt.Data)
	if err != nil {
		return false, err
	}
	return receipt.Namespace == task.Namespace && receipt.TaskName == task.Name &&
		receipt.OperationID == acpSettlingOperationID(version) && receipt.OperationDigest == digest, nil
}

func (d *ACPDispatcher) setTaskStorageRecordCondition(
	ctx context.Context, task *corev1alpha1.Task, observed taskStorageRecordObservation, condition metav1.Condition,
) (bool, error) {
	if current := meta.FindStatusCondition(task.Status.Conditions, condition.Type); current != nil &&
		current.Status == condition.Status && current.Reason == condition.Reason && current.Message == condition.Message {
		return false, nil
	}
	key := types.NamespacedName{Namespace: task.Namespace, Name: task.Name}
	changed := false
	err := recoveryRetryOnConflict(ctx, func() error {
		return d.withTaskStorageRecordAuthority(ctx, observed.fence, func(ctx context.Context) error {
			latest := &corev1alpha1.Task{}
			if err := d.Client.Get(ctx, key, latest); err != nil {
				return err
			}
			if latest.UID != task.UID {
				return fmt.Errorf("%w: Task %s/%s was replaced", store.ErrConflict, task.Namespace, task.Name)
			}
			if err := d.requireTaskStorageRecordObservation(ctx, latest, observed); err != nil {
				return err
			}
			base := latest.DeepCopy()
			condition.LastTransitionTime = metav1.Now()
			condition.ObservedGeneration = latest.Generation
			if !meta.SetStatusCondition(&latest.Status.Conditions, condition) {
				task.Status.Conditions = latest.Status.Conditions
				changed = false
				return nil
			}
			if err := store.CallerDeadlineError(ctx); err != nil {
				return err
			}
			if err := d.Client.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
			task.Status.Conditions = latest.Status.Conditions
			changed = true
			return nil
		})
	})
	return changed, err
}

func (d *ACPDispatcher) withTaskStorageRecordAuthority(
	ctx context.Context, fence store.ControllerEpochFence, write func(context.Context) error,
) error {
	admitted := func(ctx context.Context) error {
		return d.Epochs.AdmitWork(ctx, write)
	}
	if guard, ok := d.Store.(store.ControllerEpochMutationStore); ok {
		return guard.WithControllerEpochMutation(ctx, fence, admitted)
	}
	current, err := d.Store.GetControllerEpoch(ctx, fence.Name)
	if err != nil {
		return err
	}
	if current.Epoch != fence.Epoch || current.HolderID != fence.HolderID {
		return store.ConflictErrorf("controller epoch fence %s/%d/%s does not match current %d/%s",
			fence.Name, fence.Epoch, fence.HolderID, current.Epoch, current.HolderID)
	}
	return admitted(ctx)
}

func (d *ACPDispatcher) requireTaskStorageRecordObservation(
	ctx context.Context, latest *corev1alpha1.Task, observed taskStorageRecordObservation,
) error {
	if latest.Status.Execution != nil && latest.Status.Execution.ControllerEpoch > observed.fence.Epoch {
		return store.ConflictErrorf("Task %s/%s was recovered under controller epoch %d after epoch %d read its store record",
			latest.Namespace, latest.Name, latest.Status.Execution.ControllerEpoch, observed.fence.Epoch)
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, observed.attempt.ID)
	if observed.attemptMissing {
		if err == nil {
			return store.ConflictErrorf("prompt attempt %s appeared after recovery found it missing", observed.attempt.ID)
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	if attempt.Version != observed.attempt.Version || attempt.ExecutionState != observed.attempt.ExecutionState ||
		attempt.DeliveryState != observed.attempt.DeliveryState || attempt.LastOperationID != observed.attempt.LastOperationID ||
		attempt.LastOperationDigest != observed.attempt.LastOperationDigest {
		return store.ConflictErrorf("prompt attempt %s changed after recovery read its store record", observed.attempt.ID)
	}
	if observed.recordMissing != nil {
		missing, err := observed.recordMissing(ctx)
		if err != nil {
			return err
		}
		if !missing {
			return store.ConflictErrorf("a store record for prompt attempt %s appeared after recovery found it missing", observed.attempt.ID)
		}
	}
	return nil
}

func terminalTaskMissingAttemptHold(attemptID string) taskStorageRecordHold {
	return taskStorageRecordHold{
		reason: corev1alpha1.StorageRecoveryMissingRecordReason, record: promptAttemptRecord, key: attemptID, terminalTask: true,
		afterLoss: "adopts the Task under the current controller epoch without changing its terminal status",
	}
}

func terminalTaskMissingResultHold(task *corev1alpha1.Task) taskStorageRecordHold {
	return taskStorageRecordHold{
		reason: corev1alpha1.StorageRecoveryMissingRecordReason, record: taskResultRecord,
		key: task.Namespace + "/" + task.Name, taskUID: string(task.UID), terminalTask: true,
		afterLoss: "reports the result unavailable and adopts the Task under the current controller epoch without changing its terminal status",
	}
}

func terminalTaskRecordHolds(task *corev1alpha1.Task) []taskStorageRecordHold {
	holds := []taskStorageRecordHold{terminalTaskMissingResultHold(task)}
	if attemptID, err := promptAttemptIDFromTask(task); err == nil {
		holds = append(holds, terminalTaskMissingAttemptHold(attemptID))
	}
	return holds
}

func (d *ACPDispatcher) settleTerminalTaskMissingAttempt(
	ctx context.Context, task *corev1alpha1.Task, attemptID string, fence store.ControllerEpochFence,
) error {
	observed := taskStorageRecordObservation{fence: fence, attempt: store.PromptAttempt{ID: attemptID}, attemptMissing: true}
	return d.settleTerminalTaskMissingRecord(ctx, task, observed, terminalTaskMissingAttemptHold(attemptID))
}

func (d *ACPDispatcher) settleTerminalTaskMissingResult(
	ctx context.Context, task *corev1alpha1.Task, attempt *store.PromptAttempt, fence store.ControllerEpochFence,
) (bool, error) {
	if task.Spec.SessionRef != nil || !task.Status.Phase.IsTerminal() || !taskBehindRecoveryEpoch(task, fence) ||
		!resultLossSettlesWithoutOtherRecords(attempt.DeliveryState) {
		return false, nil
	}
	hold := terminalTaskMissingResultHold(task)
	recordMissing := func(ctx context.Context) (bool, error) {
		_, err := d.ResultStore.GetResult(ctx, task.Namespace, task.Name)
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	missing, err := recordMissing(ctx)
	if err != nil {
		return false, err
	}
	if !missing {
		if err := d.clearTerminalTaskRecordHold(ctx, task, hold, taskStorageRecordObservation{fence: fence, attempt: *attempt}); err != nil {
			return false, err
		}
		if task.Status.ResultRef == nil || task.Status.ResultRef.Available {
			return false, nil
		}
		return false, d.restoreTaskResultReference(ctx, task, fence)
	}
	observed := taskStorageRecordObservation{fence: fence, attempt: *attempt, recordMissing: recordMissing}
	if err := d.settleTaskStorageRecordHold(ctx, task, observed, hold); err != nil {
		return false, err
	}
	return true, nil
}

func (d *ACPDispatcher) settleTerminalTaskMissingRecord(
	ctx context.Context, task *corev1alpha1.Task, observed taskStorageRecordObservation, hold taskStorageRecordHold,
) error {
	if err := d.settleTaskStorageRecordHold(ctx, task, observed, hold); err != nil {
		return err
	}
	cleanupComplete, err := d.cleanupRecoveredTaskScopedRuntimeSession(ctx, task)
	if err != nil || !cleanupComplete {
		return err
	}
	return d.patchRecoveredTerminalEpoch(ctx, task, observed.fence.Epoch)
}

func (d *ACPDispatcher) clearTerminalTaskMissingAttemptHold(
	ctx context.Context, task *corev1alpha1.Task, attempt *store.PromptAttempt, fence store.ControllerEpochFence,
) error {
	return d.clearTerminalTaskRecordHold(ctx, task, terminalTaskMissingAttemptHold(attempt.ID),
		taskStorageRecordObservation{fence: fence, attempt: *attempt})
}

func (d *ACPDispatcher) clearTerminalTaskRecordHold(
	ctx context.Context, task *corev1alpha1.Task, hold taskStorageRecordHold, observed taskStorageRecordObservation,
) error {
	if !terminalTaskRecordHoldRaised(task, hold) {
		return nil
	}
	return d.clearTaskStorageRecordHold(ctx, task, observed)
}

func terminalTaskRecordHoldRaised(task *corev1alpha1.Task, hold taskStorageRecordHold) bool {
	condition := meta.FindStatusCondition(task.Status.Conditions, corev1alpha1.ConditionStorageRecoveryRequired)
	return condition != nil && condition.Status == metav1.ConditionTrue &&
		condition.Reason == corev1alpha1.StorageRecoveryMissingRecordReason &&
		strings.HasPrefix(condition.Message, "hold "+hold.id()+":")
}

func terminalTaskAwaitsRecordAcknowledgement(task *corev1alpha1.Task) bool {
	if !task.Status.Phase.IsTerminal() {
		return false
	}
	acknowledged := strings.TrimSpace(task.Annotations[corev1alpha1.StorageRecoveryAcknowledgedAnnotation])
	for _, hold := range terminalTaskRecordHolds(task) {
		if terminalTaskRecordHoldRaised(task, hold) && acknowledged != hold.id() {
			return true
		}
	}
	return false
}

func resultLossSettlesWithoutOtherRecords(state store.PromptDeliveryState) bool {
	switch state {
	case store.PromptDeliveryNotRequested, store.PromptDeliveryReadValidated, store.PromptDeliveryNoChange:
		return true
	case store.PromptDeliveryValidating, store.PromptDeliveryPreparing, store.PromptDeliveryPrepared,
		store.PromptDeliveryPublishing, store.PromptDeliveryVerifying, store.PromptDeliveryVerifiedExact,
		store.PromptDeliveryDeliveredSuperseded, store.PromptDeliveryCancelledBeforePublish,
		store.PromptDeliveryReadOnlyWorkspaceModified, store.PromptDeliveryConflict,
		store.PromptDeliveryCredentialBlocked, store.PromptDeliveryPublicationOutcomeUnknown:
	}
	return false
}

func taskBehindRecoveryEpoch(task *corev1alpha1.Task, fence store.ControllerEpochFence) bool {
	return task.Status.Execution != nil && task.Status.Execution.ControllerEpoch < fence.Epoch
}

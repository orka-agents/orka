package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

var terminalRecoveryTaskKey = types.NamespacedName{Namespace: "default", Name: "task"}

func newTerminalTaskRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	fixture := newACPRecoveryFixture(t, store.PromptExecutionSucceeded)
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateSucceeded
	task.Status.Execution.Outcome = corev1alpha1.TaskExecutionOutcomeSucceeded
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("terminal result")); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func withMissingPromptAttempt(fixture *recoveryFixture) *missingRecoveryPromptAttemptStore {
	missing := &missingRecoveryPromptAttemptStore{DurableControlStore: fixture.controlStore}
	fixture.dispatcher.Store = missing
	return missing
}

func getTerminalRecoveryTask(t *testing.T, fixture *recoveryFixture) *corev1alpha1.Task {
	t.Helper()
	task := &corev1alpha1.Task{}
	if err := fixture.kubeClient.Get(fixture.ctx, terminalRecoveryTaskKey, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func acknowledgeTerminalRecoveryHold(t *testing.T, fixture *recoveryFixture) {
	t.Helper()
	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingAttemptHold(fixture.attemptID).id())
}

func acknowledgeTerminalRecoveryHoldID(t *testing.T, fixture *recoveryFixture, id string) {
	t.Helper()
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	if task.Annotations == nil {
		task.Annotations = map[string]string{}
	}
	task.Annotations[corev1alpha1.StorageRecoveryAcknowledgedAnnotation] = id
	if err := fixture.kubeClient.Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
}

func requireTerminalRecoveryCondition(t *testing.T, task *corev1alpha1.Task, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	condition := apiMeta.FindStatusCondition(task.Status.Conditions, corev1alpha1.ConditionStorageRecoveryRequired)
	if condition == nil || condition.Status != status || condition.Reason != reason {
		t.Fatalf("%s condition = %#v, want %s/%s", corev1alpha1.ConditionStorageRecoveryRequired, condition, status, reason)
	}
	return condition
}

func requireTerminalStatusUnchanged(t *testing.T, task *corev1alpha1.Task) {
	t.Helper()
	if task.Status.Phase != corev1alpha1.TaskPhaseSucceeded || task.Status.Execution == nil ||
		task.Status.Execution.State != corev1alpha1.TaskExecutionStateSucceeded ||
		task.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeSucceeded {
		t.Fatalf("terminal Task status changed: phase %s, execution %#v", task.Status.Phase, task.Status.Execution)
	}
}

func TestACPDispatcherRecoveryStopsRereadingTerminalTaskWithMissingRecord(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	missing := withMissingPromptAttempt(fixture)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	first := missing.calls.Load()
	if first == 0 {
		t.Fatal("first recovery pass did not read the PromptAttempt")
	}
	for range 3 {
		_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	}
	if again := missing.calls.Load() - first; again != 0 {
		t.Fatalf("later recovery passes read the missing PromptAttempt %d more times, want 0: the terminal Task stays in epoch recovery forever", again)
	}

	task := getTerminalRecoveryTask(t, fixture)
	condition := requireTerminalRecoveryCondition(t, task, metav1.ConditionTrue, corev1alpha1.StorageRecoveryMissingRecordReason)
	hold := terminalTaskMissingAttemptHold(fixture.attemptID)
	if !strings.HasPrefix(condition.Message, "hold "+hold.id()+":") || !strings.Contains(condition.Message, promptAttemptRecord) ||
		!strings.Contains(condition.Message, "keeps its terminal status") {
		t.Fatalf("hold message = %q", condition.Message)
	}
	if task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want it left below %d until the hold is acknowledged", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireTerminalStatusUnchanged(t, task)

	if !terminalTaskAwaitsRecordAcknowledgement(task) {
		t.Fatal("the dispatcher scan would schedule the held terminal Task again")
	}
}

func TestACPDispatcherRecoveryAdoptsAcknowledgedTerminalTaskWithMissingRecord(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	missing := withMissingPromptAttempt(fixture)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	acknowledgeTerminalRecoveryHold(t, fixture)
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
	}

	task := getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryAcknowledgedReason)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want the acknowledged Task adopted under %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireTerminalStatusUnchanged(t, task)

	reads := missing.calls.Load()
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	if again := missing.calls.Load() - reads; again != 0 {
		t.Fatalf("adopted Task read the missing PromptAttempt %d more times, want 0", again)
	}
}

func TestACPDispatcherRecoveryCleansRuntimeSessionBeforeAdoptingTaskWithMissingAttempt(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	task.Status.Execution.RuntimePoolName = "absent-pool"
	task.Status.Execution.RuntimeInstanceID = acpRecoveryRuntimeInstanceID
	task.Status.Execution.RuntimeSessionUID = acpRecoveryRuntimeSessionUID
	task.Status.Execution.RuntimeSessionGeneration = 1
	task.Status.Execution.RuntimeSessionCleanupDigest = ""
	if err := fixture.kubeClient.Status().Update(fixture.ctx, task); err != nil {
		t.Fatal(err)
	}
	missing := withMissingPromptAttempt(fixture)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	acknowledgeTerminalRecoveryHold(t, fixture)
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
	}

	task = getTerminalRecoveryTask(t, fixture)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want the acknowledged Task adopted under %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	if !taskScopedRuntimeSessionCleanupComplete(task) {
		t.Fatalf("adopted Task has no RuntimeSession cleanup receipt (%q); no later scan would clean it up", task.Status.Execution.RuntimeSessionCleanupDigest)
	}
	if missing.calls.Load() == 0 {
		t.Fatal("recovery never read the missing PromptAttempt")
	}
}

func TestACPDispatcherRecoveryResumesAcknowledgedTerminalTaskWhenRecordReturns(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	withMissingPromptAttempt(fixture)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	fixture.dispatcher.Store = fixture.controlStore
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	if task := getTerminalRecoveryTask(t, fixture); task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
		t.Fatal("an unacknowledged hold was recovered before the operator acknowledged it")
	}

	acknowledgeTerminalRecoveryHold(t, fixture)
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() with the record back error = %v", err)
	}
	task := getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryRecordFoundReason)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want normal recovery to adopt it under %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireTerminalStatusUnchanged(t, task)
}

func TestACPDispatcherRecoveryAdoptsTerminalTaskWithRecordAfterRestart(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)

	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	task := getTerminalRecoveryTask(t, fixture)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	if condition := apiMeta.FindStatusCondition(task.Status.Conditions, corev1alpha1.ConditionStorageRecoveryRequired); condition != nil {
		t.Fatalf("ordinary restart raised %#v", condition)
	}
	requireTerminalStatusUnchanged(t, task)
}

func TestACPDispatcherRecoveryClearsHoldWhenFailedTaskRecordReturns(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixture(t, store.PromptExecutionPlanned)
	defer fixture.close(t)
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controlStore.TransitionPromptAttemptExecution(fixture.ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fixture.fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionFailed, OperationID: "fail-before-switch",
		OperationDigest: testControlDigestForDispatcher("fail-before-switch"), TerminalReason: "PromptFailed",
		OutcomeMarker: acpRecoveryPromptFailedMessage, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Phase = corev1alpha1.TaskPhaseFailed
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateFailed
	task.Status.Execution.Outcome = corev1alpha1.TaskExecutionOutcomeFailed
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	withMissingPromptAttempt(fixture)
	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	requireTerminalRecoveryCondition(t, getTerminalRecoveryTask(t, fixture), metav1.ConditionTrue, corev1alpha1.StorageRecoveryMissingRecordReason)

	fixture.dispatcher.Store = fixture.controlStore
	acknowledgeTerminalRecoveryHold(t, fixture)
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() with the record back error = %v", err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryRecordFoundReason)
	if task.Status.Phase != corev1alpha1.TaskPhaseFailed {
		t.Fatalf("Task phase = %s, want Failed", task.Status.Phase)
	}
}

func TestACPDispatcherRecoveryLeavesCancelledTaskWithQueuedExecutionUnheld(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixture(t, store.PromptExecutionQueued)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Phase = corev1alpha1.TaskPhaseCancelled
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateQueued
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	withMissingPromptAttempt(fixture)

	if err := fixture.dispatcher.recoverStaleTask(fixture.ctx, getTerminalRecoveryTask(t, fixture), fixture.fence); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recoverStaleTask() for a cancelled Task with a queued execution error = %v, want not found", err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	if condition := apiMetaFindStorageRecoveryCondition(task); condition != nil {
		t.Fatalf("cancelled Task with a queued execution raised %#v; adopting it would hand pre-admission settlement a missing PromptAttempt", condition)
	}
	if task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want it left below %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
}

func TestACPDispatcherRecoveryReleasesDeletingTerminalTaskWithMissingAttempt(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	deleteACPOutageTestTask(t, fixture, nil)
	missing := withMissingPromptAttempt(fixture)

	for range 3 {
		if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
			t.Fatalf("recoverStaleAttempts() for a deleting terminal Task error = %v", err)
		}
	}
	task := getTerminalRecoveryTask(t, fixture)
	reconciler := &TaskReconciler{Client: fixture.kubeClient, DurableControlStore: missing}
	if ready, err := reconciler.acpTaskDeletionReady(fixture.ctx, task); err != nil || !ready {
		t.Fatalf("Task deletion ready = %t, err %v; want the finalizer released", ready, err)
	}
}

func waitForScheduledStaleRecoveries(d *ACPDispatcher) {
	d.staleRecoveryMu.Lock()
	defer d.staleRecoveryMu.Unlock()
}

func TestACPDispatcherScanSkipsTerminalTaskAwaitingAcknowledgement(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	missing := withMissingPromptAttempt(fixture)
	fixture.dispatcher.active = map[types.UID]struct{}{}
	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	reads := missing.calls.Load()

	for range 3 {
		tasks := []corev1alpha1.Task{*getTerminalRecoveryTask(t, fixture)}
		fixture.dispatcher.scheduleStaleAttemptRecoveries(fixture.ctx, tasks, fixture.fence)
		waitForScheduledStaleRecoveries(fixture.dispatcher)
	}
	if again := missing.calls.Load() - reads; again != 0 {
		t.Fatalf("dispatcher scans read the missing PromptAttempt %d more times, want 0 while the hold awaits acknowledgement", again)
	}
}

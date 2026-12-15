package controller

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type countingResultStore struct {
	store.ResultStore
	reads atomic.Int32
}

func (s *countingResultStore) GetResult(ctx context.Context, namespace, name string) ([]byte, error) {
	s.reads.Add(1)
	return s.ResultStore.GetResult(ctx, namespace, name)
}

func newTerminalTaskMissingResultFixture(t *testing.T, delivery store.PromptDeliveryState, deleting bool) (*recoveryFixture, *countingResultStore) {
	t.Helper()
	fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionSucceeded, &attemptRuntimeBinding{
		RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
	})
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if delivery != store.PromptDeliveryNotRequested {
		for _, state := range []store.PromptDeliveryState{store.PromptDeliveryValidating, delivery} {
			attempt, err = fixture.controlStore.TransitionPromptAttemptDelivery(fixture.ctx, store.PromptAttemptDeliveryTransition{
				ID: attempt.ID, Fence: fixture.fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.DeliveryState,
				NewState: state, OperationID: "deliver-" + string(state), OperationDigest: testControlDigestForDispatcher(string(state)),
				UpdatedAt: time.Now().UTC(),
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateSucceeded
	task.Status.Execution.Outcome = corev1alpha1.TaskExecutionOutcomeSucceeded
	task.Status.Delivery = deliveryStatusFromPromptState(attempt.DeliveryState)
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if deleting {
		deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
			receipt, err := taskScopedRuntimeSessionCleanupDigest(
				task.UID, task.Status.Execution.Attempt, attempt.RuntimeInstanceID, attempt.SessionUID, attempt.SessionLeaseGeneration,
			)
			if err != nil {
				t.Fatal(err)
			}
			task.Status.Execution.RuntimeSessionCleanupDigest = receipt
		})
	}
	results := &countingResultStore{ResultStore: fixture.controlStore}
	fixture.dispatcher.ResultStore = results
	return fixture, results
}

var terminalResultDeliveryStates = []store.PromptDeliveryState{
	store.PromptDeliveryNotRequested, store.PromptDeliveryReadValidated, store.PromptDeliveryNoChange,
}

func TestACPDispatcherRecoveryHoldsTerminalTaskWithMissingResult(t *testing.T) {
	t.Parallel()
	for _, delivery := range terminalResultDeliveryStates {
		t.Run(string(delivery), func(t *testing.T) {
			fixture, results := newTerminalTaskMissingResultFixture(t, delivery, false)
			defer fixture.close(t)

			_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
			first := results.reads.Load()
			if first == 0 {
				t.Fatal("first recovery pass did not read the Task result")
			}
			for range 3 {
				_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
			}
			if again := results.reads.Load() - first; again != 0 {
				t.Fatalf("later recovery passes read the missing Task result %d more times, want 0: the terminal Task stays in epoch recovery forever", again)
			}
			task := getTerminalRecoveryTask(t, fixture)
			condition := requireTerminalRecoveryCondition(t, task, metav1.ConditionTrue, corev1alpha1.StorageRecoveryMissingRecordReason)
			if !strings.HasPrefix(condition.Message, "hold "+terminalTaskMissingResultHold(task).id()+":") ||
				!strings.Contains(condition.Message, taskResultRecord) {
				t.Fatalf("hold message = %q", condition.Message)
			}
			if task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
				t.Fatalf("Task epoch = %d, want it left below %d until the hold is acknowledged", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
			}
			requireTerminalStatusUnchanged(t, task)
		})
	}
}

func TestACPDispatcherRecoveryAdoptsAcknowledgedTerminalTaskWithMissingResult(t *testing.T) {
	t.Parallel()
	fixture, results := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryReadValidated, false)
	defer fixture.close(t)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(getTerminalRecoveryTask(t, fixture)).id())
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
	}
	task := getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryAcknowledgedReason)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want the acknowledged Task adopted under %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireTerminalStatusUnchanged(t, task)
	if _, err := fixture.controlStore.GetResult(fixture.ctx, task.Namespace, task.Name); err == nil {
		t.Fatal("recovery fabricated a Task result")
	}
	requireTerminalProjectionRecreated(t, fixture)
	requireResultReferenceWithdrawn(t, fixture)
	reads := results.reads.Load()
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	if again := results.reads.Load() - reads; again != 0 {
		t.Fatalf("adopted Task read the missing result %d more times, want 0", again)
	}
}

func TestACPDispatcherRecoveryResumesTerminalTaskWhenResultReturns(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	task := getTerminalRecoveryTask(t, fixture)
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("terminal result")); err != nil {
		t.Fatal(err)
	}
	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(task).id())
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() with the result back error = %v", err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryRecordFoundReason)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want normal recovery to adopt it under %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireTerminalStatusUnchanged(t, task)
}

func apiMetaFindStorageRecoveryCondition(task *corev1alpha1.Task) *metav1.Condition {
	for i := range task.Status.Conditions {
		if task.Status.Conditions[i].Type == corev1alpha1.ConditionStorageRecoveryRequired {
			return &task.Status.Conditions[i]
		}
	}
	return nil
}

func requireResultReferenceWithdrawn(t *testing.T, fixture *recoveryFixture) {
	t.Helper()
	if ref := getTerminalRecoveryTask(t, fixture).Status.ResultRef; ref == nil || ref.Available {
		t.Fatalf("status.resultRef = %#v, want the lost result reported unavailable", ref)
	}
}

func requireTerminalProjectionRecreated(t *testing.T, fixture *recoveryFixture) {
	t.Helper()
	task := getTerminalRecoveryTask(t, fixture)
	projectionID := standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, task.Status.Execution.Attempt)
	if _, err := fixture.controlStore.GetOutboxProjection(fixture.ctx, projectionID); err != nil {
		t.Fatalf("terminal projection after acknowledged result loss: %v", err)
	}
}

func TestACPTaskDeletionFinishesAfterAcknowledgedResultLoss(t *testing.T) {
	t.Parallel()
	for _, delivery := range terminalResultDeliveryStates {
		t.Run(string(delivery), func(t *testing.T) {
			fixture, _ := newTerminalTaskMissingResultFixture(t, delivery, true)
			defer fixture.close(t)
			reconciler := &TaskReconciler{
				Client: fixture.kubeClient, DurableControlStore: fixture.controlStore, ResultStore: fixture.controlStore,
				ControllerEpochManager: fixture.dispatcher.Epochs,
			}
			projector := &ACPOutboxProjector{
				Client: fixture.kubeClient, Store: fixture.controlStore, Epochs: fixture.dispatcher.Epochs, WorkerID: "result-loss-test",
			}

			for range 2 {
				_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
			}
			task := getTerminalRecoveryTask(t, fixture)
			requireTerminalRecoveryCondition(t, task, metav1.ConditionTrue, corev1alpha1.StorageRecoveryMissingRecordReason)
			if ready, err := reconciler.acpTaskDeletionReady(fixture.ctx, task); err != nil || ready {
				t.Fatalf("Task deletion ready = %t, err %v; want cleanup held until the result loss is acknowledged", ready, err)
			}

			acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(task).id())
			if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
				t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
			}
			requireTerminalProjectionRecreated(t, fixture)
			if err := projector.projectOnce(fixture.ctx); err != nil {
				t.Fatal(err)
			}
			task = getTerminalRecoveryTask(t, fixture)
			requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryAcknowledgedReason)
			requireTerminalStatusUnchanged(t, task)
			requireResultReferenceWithdrawn(t, fixture)
			if ready, err := reconciler.acpTaskDeletionReady(fixture.ctx, task); err != nil || !ready {
				t.Fatalf("Task deletion ready = %t, err %v; want the finalizer released after the acknowledged result loss", ready, err)
			}
			retired := false
			for attempt := 0; attempt < 5 && !retired; attempt++ {
				var err error
				retired, err = reconciler.retireACPArtifactIdentities(fixture.ctx, getTerminalRecoveryTask(t, fixture))
				if err != nil {
					t.Fatalf("retireACPArtifactIdentities() error = %v", err)
				}
			}
			if !retired {
				t.Fatal("PromptAttempt reclamation did not finish after the acknowledged result loss")
			}
			if _, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetPromptAttempt() after reclamation error = %v, want not found", err)
			}
			if _, err := fixture.controlStore.GetResult(fixture.ctx, task.Namespace, task.Name); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetResult() = %v, want the lost result left absent", err)
			}
		})
	}
}

func TestACPDispatcherRecoveryLeavesSessionTaskWithMissingResultUnheld(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "result-loss-session"}
	if err := fixture.kubeClient.Update(fixture.ctx, task); err != nil {
		t.Fatal(err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}

	resultLost, err := fixture.dispatcher.settleTerminalTaskMissingResult(fixture.ctx, task, attempt, fixture.fence)
	if err != nil || resultLost {
		t.Fatalf("settleTerminalTaskMissingResult() = %t, %v; want a Session Task left to its Session finalization, which still needs the result", resultLost, err)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("Session Task raised %#v", condition)
	}
}

type reappearingResultStore struct {
	store.ResultStore
	reads atomic.Int32
}

func (s *reappearingResultStore) GetResult(ctx context.Context, namespace, name string) ([]byte, error) {
	if s.reads.Add(1) == 1 {
		return nil, store.ErrNotFound
	}
	return s.ResultStore.GetResult(ctx, namespace, name)
}

func TestACPDispatcherRecoveryRaisesNoHoldWhenResultReappears(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("terminal result")); err != nil {
		t.Fatal(err)
	}
	fixture.dispatcher.ResultStore = &reappearingResultStore{ResultStore: fixture.controlStore}

	err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("recoverStaleAttempts() error = %v, want a conflict when the result reappears before the hold is written", err)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("recovery raised %#v for a result that exists", condition)
	}
}

func TestACPDispatcherRecoveryLeavesDeletingTaskWithReclaimedAttemptUnheld(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	task := deleteACPOutageTestTask(t, fixture, nil)
	withMissingPromptAttempt(fixture)

	err := fixture.dispatcher.recoverStaleTask(fixture.ctx, task, fixture.fence)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recoverStaleTask() error = %v, want not found so the caller rechecks the deleting Task", err)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("deleting Task raised %#v after its PromptAttempt was reclaimed", condition)
	}
}

func TestACPDispatcherRecoveryHoldsResultOnlyForSelfContainedDelivery(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryConflict, false)
	defer fixture.close(t)
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}

	resultLost, err := fixture.dispatcher.settleTerminalTaskMissingResult(fixture.ctx, getTerminalRecoveryTask(t, fixture), attempt, fixture.fence)
	if err != nil || resultLost {
		t.Fatalf("settleTerminalTaskMissingResult() = %t, %v; want delivery %s left to recovery that needs its publication records", resultLost, err, attempt.DeliveryState)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("recovery raised %#v for delivery %s", condition, attempt.DeliveryState)
	}
}

func TestACPDispatcherRecoveryWithdrawsResultReferenceBeforeSettling(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(getTerminalRecoveryTask(t, fixture)).id())

	watchClient, ok := fixture.kubeClient.(client.WithWatch)
	if !ok {
		t.Fatal("recovery fake client does not implement client.WithWatch")
	}
	var failedWithdrawal atomic.Bool
	fixture.dispatcher.Client = interceptor.NewClient(watchClient, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if task, isTask := obj.(*corev1alpha1.Task); isTask && task.Status.ResultRef != nil && !task.Status.ResultRef.Available &&
				failedWithdrawal.CompareAndSwap(false, true) {
				return errors.New("injected status write failure")
			}
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	})
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err == nil {
		t.Fatal("recoverStaleAttempts() succeeded although withdrawing the result reference failed")
	}
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() retry error = %v", err)
	}
	task := getTerminalRecoveryTask(t, fixture)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireResultReferenceWithdrawn(t, fixture)
}

func TestTerminalTaskMissingResultHoldIsBoundToTaskUID(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{}
	task.Namespace, task.Name, task.UID = "default", "task", types.UID("first")
	first := terminalTaskMissingResultHold(task).id()
	task.UID = types.UID("second")
	if second := terminalTaskMissingResultHold(task).id(); second == first {
		t.Fatalf("hold ID %s is shared by two Tasks with the same name, so an old acknowledgement would release the new one", first)
	}
}

func TestACPDispatcherRecoveryLeavesSessionTaskWithMissingAttemptUnheld(t *testing.T) {
	t.Parallel()
	fixture := newTerminalTaskRecoveryFixture(t)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "attempt-loss-session"}
	if err := fixture.kubeClient.Update(fixture.ctx, task); err != nil {
		t.Fatal(err)
	}
	withMissingPromptAttempt(fixture)

	err := fixture.dispatcher.recoverStaleTask(fixture.ctx, getTerminalRecoveryTask(t, fixture), fixture.fence)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recoverStaleTask() error = %v, want the Session Task to keep failing closed", err)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("Session Task raised %#v; acknowledging it would adopt the Task without finalizing its Session turn", condition)
	}
}

func TestACPDispatcherRecoveryHoldsTaskWhoseProjectionSurvivedItsResult(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	oldEpoch := task.Status.Execution.ControllerEpoch
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("terminal result")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	requireTerminalProjectionRecreated(t, fixture)
	if err := fixture.controlStore.DeleteResult(fixture.ctx, task.Namespace, task.Name); err != nil {
		t.Fatal(err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Execution.ControllerEpoch = oldEpoch
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	task = getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionTrue, corev1alpha1.StorageRecoveryMissingRecordReason)
	if task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want it held below %d although its projection survived", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}

	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(task).id())
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	requireTerminalRecoveryCondition(t, task, metav1.ConditionFalse, corev1alpha1.StorageRecoveryAcknowledgedReason)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	requireResultReferenceWithdrawn(t, fixture)
	requireTerminalStatusUnchanged(t, task)
}

func TestWithdrawTaskResultReferenceIsFencedToTheRecoveryEpoch(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)

	staleFence := fixture.fence
	staleFence.Epoch--
	if err := fixture.dispatcher.withdrawTaskResultReference(fixture.ctx, task, staleFence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("withdrawTaskResultReference() with a superseded fence error = %v, want conflict", err)
	}

	base := task.DeepCopy()
	task.Status.Execution.ControllerEpoch = fixture.fence.Epoch + 1
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.dispatcher.withdrawTaskResultReference(fixture.ctx, task, fixture.fence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("withdrawTaskResultReference() after a newer recovery error = %v, want conflict", err)
	}
	if ref := getTerminalRecoveryTask(t, fixture).Status.ResultRef; ref == nil || !ref.Available {
		t.Fatalf("status.resultRef = %#v, want the reference left to the newer recovery", ref)
	}
}

func TestWithdrawTaskResultReferenceKeepsAReappearedResult(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("restored result")); err != nil {
		t.Fatal(err)
	}

	if err := fixture.dispatcher.withdrawTaskResultReference(fixture.ctx, task, fixture.fence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("withdrawTaskResultReference() with the result restored error = %v, want conflict", err)
	}
	if ref := getTerminalRecoveryTask(t, fixture).Status.ResultRef; ref == nil || !ref.Available {
		t.Fatalf("status.resultRef = %#v, want the restored result kept visible", ref)
	}
}

func withdrawnResultReferenceTask(t *testing.T, fixture *recoveryFixture) *corev1alpha1.Task {
	t.Helper()
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: false}
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	return getTerminalRecoveryTask(t, fixture)
}

func TestRestoreTaskResultReferenceIsFencedToTheRecoveryEpoch(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := withdrawnResultReferenceTask(t, fixture)
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("restored result")); err != nil {
		t.Fatal(err)
	}

	staleFence := fixture.fence
	staleFence.Epoch--
	if err := fixture.dispatcher.restoreTaskResultReference(fixture.ctx, task, staleFence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("restoreTaskResultReference() with a superseded fence error = %v, want conflict", err)
	}
	requireResultReferenceWithdrawn(t, fixture)

	base := task.DeepCopy()
	task.Status.Execution.ControllerEpoch = fixture.fence.Epoch + 1
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.dispatcher.restoreTaskResultReference(fixture.ctx, task, fixture.fence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("restoreTaskResultReference() after a newer recovery error = %v, want conflict", err)
	}
	requireResultReferenceWithdrawn(t, fixture)
}

func TestRestoreTaskResultReferenceKeepsAMissingResultWithdrawn(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := withdrawnResultReferenceTask(t, fixture)

	if err := fixture.dispatcher.restoreTaskResultReference(fixture.ctx, task, fixture.fence); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("restoreTaskResultReference() without a result error = %v, want conflict", err)
	}
	requireResultReferenceWithdrawn(t, fixture)
}

func TestRestoreTaskResultReferenceIgnoresAReplacedTask(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := withdrawnResultReferenceTask(t, fixture)
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("restored result")); err != nil {
		t.Fatal(err)
	}

	replaced := task.DeepCopy()
	replaced.UID = "replaced-task-uid"
	if err := fixture.dispatcher.restoreTaskResultReference(fixture.ctx, replaced, fixture.fence); err != nil {
		t.Fatalf("restoreTaskResultReference() for a replaced Task error = %v", err)
	}
	requireResultReferenceWithdrawn(t, fixture)
}

func TestACPDispatcherRecoveryRaisesNoHoldForCurrentEpochTask(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Execution.ControllerEpoch = fixture.fence.Epoch
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}

	if resultLost, err := fixture.dispatcher.settleTerminalTaskMissingResult(fixture.ctx, task, attempt, fixture.fence); err != nil || resultLost {
		t.Fatalf("settleTerminalTaskMissingResult() = %t, %v; want a current-epoch Task left unheld because no scan would revisit it", resultLost, err)
	}
	withMissingPromptAttempt(fixture)
	if err := fixture.dispatcher.recoverStaleTask(fixture.ctx, task, fixture.fence); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("recoverStaleTask() for a current-epoch Task error = %v, want not found", err)
	}
	if condition := apiMetaFindStorageRecoveryCondition(getTerminalRecoveryTask(t, fixture)); condition != nil {
		t.Fatalf("current-epoch Task raised %#v", condition)
	}
}

func TestACPDispatcherRecoveryRestoresResultReferenceAfterInterruptedAcknowledgement(t *testing.T) {
	t.Parallel()
	fixture, _ := newTerminalTaskMissingResultFixture(t, store.PromptDeliveryNotRequested, false)
	defer fixture.close(t)
	oldEpoch := getTerminalRecoveryTask(t, fixture).Status.Execution.ControllerEpoch

	_ = fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	acknowledgeTerminalRecoveryHoldID(t, fixture, terminalTaskMissingResultHold(getTerminalRecoveryTask(t, fixture)).id())
	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() after acknowledgement error = %v", err)
	}
	requireTerminalProjectionRecreated(t, fixture)
	requireResultReferenceWithdrawn(t, fixture)

	task := getTerminalRecoveryTask(t, fixture)
	base := task.DeepCopy()
	task.Status.Execution.ControllerEpoch = oldEpoch
	if err := fixture.kubeClient.Status().Patch(fixture.ctx, task, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte("terminal result")); err != nil {
		t.Fatal(err)
	}

	if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatalf("recoverStaleAttempts() with the result restored error = %v", err)
	}
	task = getTerminalRecoveryTask(t, fixture)
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task epoch = %d, want %d", task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
	}
	if ref := task.Status.ResultRef; ref == nil || !ref.Available {
		t.Fatalf("status.resultRef = %#v, want the restored result reported available", ref)
	}
	requireTerminalStatusUnchanged(t, task)
}

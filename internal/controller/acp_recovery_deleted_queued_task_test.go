package controller

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestACPDispatcherCancelsPreSubmissionTaskDeletedDuringControllerOutage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		state   store.PromptExecutionState
		session bool
	}{
		{name: "Queued", state: store.PromptExecutionQueued},
		{name: "Reserved", state: store.PromptExecutionReserved},
		{name: "SessionStarting", state: store.PromptExecutionSessionStarting},
		{name: "QueuedSessionTask", state: store.PromptExecutionQueued, session: true},
		{name: "ReservedSessionTask", state: store.PromptExecutionReserved, session: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newACPRecoveryFixture(t, tc.state)
			defer fixture.close(t)
			ctx := fixture.ctx
			key := types.NamespacedName{Namespace: "default", Name: "task"}
			deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
				if tc.session {
					task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "outage-session"}
				}
			})
			wantQueued := int32(0)
			if tc.state == store.PromptExecutionQueued || tc.state == store.PromptExecutionReserved {
				wantQueued = 1
			}
			if queued := acpOutageTestQueuedTasks(t, fixture); queued != wantQueued {
				t.Fatalf("queuedTasks before recovery = %d, want %d for the deleting Task", queued, wantQueued)
			}

			recoverAndSettleACPOutageTestTask(t, fixture)

			task := &corev1alpha1.Task{}
			if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
				t.Fatal(err)
			}
			if task.Status.Execution.State != corev1alpha1.TaskExecutionStateCancelled ||
				task.Status.Execution.ControllerEpoch != fixture.fence.Epoch || task.Status.Phase != corev1alpha1.TaskPhaseCancelled {
				t.Fatalf("deleting Task after recovery: phase %s, state %s, epoch %d (current %d)",
					task.Status.Phase, task.Status.Execution.State, task.Status.Execution.ControllerEpoch, fixture.fence.Epoch)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != store.PromptExecutionCancelled {
				t.Fatalf("PromptAttempt state = %s, want Cancelled", attempt.ExecutionState)
			}
			if queued := acpOutageTestQueuedTasks(t, fixture); queued != 0 {
				t.Fatalf("queuedTasks after cancellation = %d, want 0", queued)
			}

			recoverAndSettleACPOutageTestTask(t, fixture)
			again, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if again.ExecutionState != store.PromptExecutionCancelled || again.Version != attempt.Version {
				t.Fatalf("PromptAttempt after a second scan = %s version %d, want Cancelled version %d",
					again.ExecutionState, again.Version, attempt.Version)
			}

			projector := &ACPOutboxProjector{
				Client: fixture.kubeClient, Store: fixture.controlStore, Epochs: fixture.dispatcher.Epochs, WorkerID: "outage-test",
			}
			if err := projector.projectOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
				t.Fatal(err)
			}
			reconciler := &TaskReconciler{Client: fixture.kubeClient, DurableControlStore: fixture.controlStore}
			if ready, err := reconciler.acpTaskDeletionReady(ctx, task); err != nil || !ready {
				t.Fatalf("Task deletion ready = %t, err %v; want the finalizer released", ready, err)
			}
		})
	}
}

func TestACPDispatcherRecoveryLeavesDeletedTaskWithRuntimeState(t *testing.T) {
	t.Parallel()
	const (
		runtimeInstanceID = "runtime-old"
		runtimeSessionUID = "runtime-session-old"
	)
	for _, tc := range []struct {
		name    string
		state   store.PromptExecutionState
		binding *attemptRuntimeBinding
		mutate  func(*corev1alpha1.Task)
	}{
		{name: "Accepted", state: store.PromptExecutionAccepted},
		{name: "Running", state: store.PromptExecutionRunning},
		{
			name: "PlannedWithRuntimeSessionBinding", state: store.PromptExecutionPlanned,
			binding: &attemptRuntimeBinding{RuntimeInstanceID: runtimeInstanceID, SessionUID: runtimeSessionUID, SessionGeneration: 1},
		},
		{
			name: "ReservedSessionTaskWithRuntimeSession", state: store.PromptExecutionReserved,
			mutate: func(task *corev1alpha1.Task) {
				task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "outage-session"}
				task.Status.Execution.RuntimeInstanceID = runtimeInstanceID
				task.Status.Execution.RuntimeSessionUID = runtimeSessionUID
				task.Status.Execution.RuntimeSessionGeneration = 1
			},
		},
		{
			name: "QueuedAttemptOnTerminalTask", state: store.PromptExecutionQueued,
			mutate: func(task *corev1alpha1.Task) {
				task.Status.Phase = corev1alpha1.TaskPhaseCancelled
				task.Status.Execution.State = corev1alpha1.TaskExecutionStateCancelled
				task.Status.Execution.Outcome = corev1alpha1.TaskExecutionOutcomeCancelled
				task.Status.Execution.Reason = acpTaskTimeoutReason
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newACPRecoveryFixtureWithBinding(t, tc.state, tc.binding)
			defer fixture.close(t)
			ctx := fixture.ctx
			before := deleteACPOutageTestTask(t, fixture, tc.mutate)
			attemptBefore, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}

			if err := fixture.dispatcher.recoverStaleAttempts(ctx); err != nil {
				t.Fatal(err)
			}

			task := &corev1alpha1.Task{}
			if err := fixture.kubeClient.Get(ctx, client.ObjectKeyFromObject(before), task); err != nil {
				t.Fatal(err)
			}
			if task.Status.Phase != before.Status.Phase || task.Status.Execution.State != before.Status.Execution.State ||
				task.Status.Execution.ControllerEpoch != before.Status.Execution.ControllerEpoch ||
				task.Status.Execution.RuntimeSessionUID != before.Status.Execution.RuntimeSessionUID {
				t.Fatalf("deleting Task after recovery: phase %s, state %s, epoch %d, runtime session %q; want it unchanged",
					task.Status.Phase, task.Status.Execution.State, task.Status.Execution.ControllerEpoch, task.Status.Execution.RuntimeSessionUID)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != attemptBefore.ExecutionState || attempt.Version != attemptBefore.Version ||
				attempt.SessionUID != attemptBefore.SessionUID || attempt.RuntimeInstanceID != attemptBefore.RuntimeInstanceID {
				t.Fatalf("PromptAttempt after recovery = %s version %d session %q, want %s version %d session %q",
					attempt.ExecutionState, attempt.Version, attempt.SessionUID,
					attemptBefore.ExecutionState, attemptBefore.Version, attemptBefore.SessionUID)
			}
		})
	}
}

func TestACPDispatcherSettlesDeletedTaskWithRetiredRuntimeSession(t *testing.T) {
	t.Parallel()
	const (
		runtimeInstanceID = "runtime-old"
		runtimeSessionUID = "runtime-session-old"
	)
	for _, tc := range []struct {
		name           string
		state          store.PromptExecutionState
		wantPhase      corev1alpha1.TaskPhase
		wantExecState  corev1alpha1.TaskExecutionState
		wantAttemptEnd store.PromptExecutionState
	}{
		{
			name:           "Planned",
			state:          store.PromptExecutionPlanned,
			wantPhase:      corev1alpha1.TaskPhaseCancelled,
			wantExecState:  corev1alpha1.TaskExecutionStateCancelled,
			wantAttemptEnd: store.PromptExecutionCancelled,
		},
		{
			name:           "Settling",
			state:          store.PromptExecutionSettling,
			wantPhase:      corev1alpha1.TaskPhaseFailed,
			wantExecState:  corev1alpha1.TaskExecutionStateOutcomeUnknown,
			wantAttemptEnd: store.PromptExecutionOutcomeUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := &attemptRuntimeBinding{
				RuntimeInstanceID: runtimeInstanceID,
				SessionUID:        runtimeSessionUID,
				SessionGeneration: 2,
			}
			fixture := newACPRecoveryFixtureWithBinding(t, tc.state, binding)
			defer fixture.close(t)
			ctx := fixture.ctx
			key := types.NamespacedName{Namespace: "default", Name: "task"}
			deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
				task.Status.Execution.RuntimeInstanceID = runtimeInstanceID
				task.Status.Execution.RuntimeSessionUID = runtimeSessionUID
				task.Status.Execution.RuntimeSessionGeneration = 2
				digest, err := taskScopedRuntimeSessionCleanupDigest(
					task.UID, task.Status.Execution.Attempt, runtimeInstanceID, runtimeSessionUID, 2,
				)
				if err != nil {
					t.Fatal(err)
				}
				task.Status.Execution.RuntimeSessionCleanupDigest = digest
			})

			recoverAndSettleACPOutageTestTask(t, fixture)

			task := &corev1alpha1.Task{}
			if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
				t.Fatal(err)
			}
			if task.Status.Phase != tc.wantPhase || task.Status.Execution.State != tc.wantExecState ||
				task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
				t.Fatalf("deleting Task after recovery: phase %s, state %s, epoch %d; want %s/%s/%d",
					task.Status.Phase, task.Status.Execution.State, task.Status.Execution.ControllerEpoch,
					tc.wantPhase, tc.wantExecState, fixture.fence.Epoch)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != tc.wantAttemptEnd {
				t.Fatalf("PromptAttempt state = %s, want %s", attempt.ExecutionState, tc.wantAttemptEnd)
			}

			projector := &ACPOutboxProjector{
				Client: fixture.kubeClient, Store: fixture.controlStore, Epochs: fixture.dispatcher.Epochs, WorkerID: "retired-outage-test",
			}
			if err := projector.projectOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
				t.Fatal(err)
			}
			reconciler := &TaskReconciler{Client: fixture.kubeClient, DurableControlStore: fixture.controlStore}
			if ready, err := reconciler.acpTaskDeletionReady(ctx, task); err != nil || !ready {
				t.Fatalf("Task deletion ready = %t, err %v; want finalizer released", ready, err)
			}
		})
	}
}

func TestACPDispatcherResumesDeletedReservedTaskAfterRepeatedRestart(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionPlanned, &attemptRuntimeBinding{
		RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
	})
	defer fixture.close(t)
	ctx := fixture.ctx
	attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err = fixture.controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fixture.fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionSubmitting, OperationID: "submit",
		OperationDigest: testControlDigestForDispatcher("submit"), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controlStore.RecoverPromptAttemptPreSubmission(ctx, store.PromptAttemptPreSubmissionRecovery{
		ID: attempt.ID, Fence: fixture.fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		ProvenNotAccepted: true, PreserveBindings: true, OperationID: "requeue",
		OperationDigest: testControlDigestForDispatcher("requeue"), RecoveredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	task := deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
		digest, err := taskScopedRuntimeSessionCleanupDigest(
			task.UID, task.Status.Execution.Attempt, acpRecoveryRuntimeInstanceID, acpRecoveryRuntimeSessionUID, 1,
		)
		if err != nil {
			t.Fatal(err)
		}
		task.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
		task.Status.Execution.RuntimeInstanceID = acpRecoveryRuntimeInstanceID
		task.Status.Execution.RuntimeSessionUID = acpRecoveryRuntimeSessionUID
		task.Status.Execution.RuntimeSessionGeneration = 1
		task.Status.Execution.RuntimeSessionCleanupDigest = digest
	})
	key := client.ObjectKeyFromObject(task)
	if err := fixture.dispatcher.recoverStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
		t.Fatal(err)
	}
	if task.Status.Execution.ControllerEpoch != fixture.fence.Epoch || task.Status.Execution.RuntimeSessionUID != "" {
		t.Fatalf("first recovery execution = %#v, want current epoch without a runtime session", task.Status.Execution)
	}
	task.Status.Execution.ControllerEpoch = fixture.fence.Epoch - 1
	if err := fixture.kubeClient.Status().Update(ctx, task); err != nil {
		t.Fatal(err)
	}

	recoverAndSettleACPOutageTestTask(t, fixture)

	if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
		t.Fatal(err)
	}
	if task.Status.Phase != corev1alpha1.TaskPhaseCancelled || task.Status.Execution.ControllerEpoch != fixture.fence.Epoch {
		t.Fatalf("Task after repeated restart: phase %s, execution %#v; want Cancelled in the current epoch", task.Status.Phase, task.Status.Execution)
	}
}

func TestACPDispatcherRecoveryLeavesDeletedTaskWithPublication(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionSucceeded, &attemptRuntimeBinding{
		RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
	})
	defer fixture.close(t)
	ctx := fixture.ctx
	if err := fixture.dispatcher.transitionDelivery(
		ctx, fixture.attemptID, fixture.fence, store.PromptDeliveryNotRequested, store.PromptDeliveryValidating, "validating", "",
	); err != nil {
		t.Fatal(err)
	}
	task := deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
		digest, err := taskScopedRuntimeSessionCleanupDigest(
			task.UID, task.Status.Execution.Attempt, acpRecoveryRuntimeInstanceID, acpRecoveryRuntimeSessionUID, 1,
		)
		if err != nil {
			t.Fatal(err)
		}
		task.Status.Execution.RuntimeInstanceID = acpRecoveryRuntimeInstanceID
		task.Status.Execution.RuntimeSessionUID = acpRecoveryRuntimeSessionUID
		task.Status.Execution.RuntimeSessionGeneration = 1
		task.Status.Execution.RuntimeSessionCleanupDigest = digest
	})
	if recoverable, err := fixture.dispatcher.deletingTaskRecoverable(ctx, task); err != nil || !recoverable {
		t.Fatalf("recoverable without a Publication = %t, err %v; want true", recoverable, err)
	}
	createACPRecoveryPublication(t, fixture, task, store.PublicationPreparing)
	if err := fixture.dispatcher.recoverStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.DeliveryState != store.PromptDeliveryValidating {
		t.Fatalf("delivery with a durable Publication = %s, want %s", attempt.DeliveryState, store.PromptDeliveryValidating)
	}
}

func TestACPDispatcherResumesInterruptedDeletedTaskCompletion(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionSettling, &attemptRuntimeBinding{
		RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
	})
	defer fixture.close(t)
	ctx := fixture.ctx
	task := configureRecoveryJournalIdentity(t, fixture)
	if err := fixture.controlStore.SaveResult(ctx, task.Namespace, task.Name, []byte("exact recovered result")); err != nil {
		t.Fatal(err)
	}
	appendRecoveryPromptTerminal(t, fixture, task, harnessv2.EventCompleted, false)
	deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
		digest, err := taskScopedRuntimeSessionCleanupDigest(
			task.UID, task.Status.Execution.Attempt, acpRecoveryRuntimeInstanceID, acpRecoveryRuntimeSessionUID, 1,
		)
		if err != nil {
			t.Fatal(err)
		}
		task.Status.Execution.RuntimeSessionCleanupDigest = digest
	})

	rawClient, ok := fixture.kubeClient.(client.WithWatch)
	if !ok {
		t.Fatal("recovery fake client does not implement client.WithWatch")
	}
	injectedErr := errors.New("injected result-reference patch failure")
	var resultReferencePatches atomic.Int32
	fixture.dispatcher.Client = interceptor.NewClient(rawClient, interceptor.Funcs{
		SubResourcePatch: func(
			ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch,
			opts ...client.SubResourcePatchOption,
		) error {
			task, isTask := obj.(*corev1alpha1.Task)
			if isTask && task.Status.ResultRef != nil && task.Status.ResultRef.Available && resultReferencePatches.Add(1) == 1 {
				return injectedErr
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	})
	if err := fixture.dispatcher.recoverStaleAttempts(ctx); !errors.Is(err, injectedErr) {
		t.Fatalf("first recovery error = %v, want injected result-reference failure", err)
	}
	attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionSucceeded || attempt.DeliveryState != store.PromptDeliveryValidating {
		t.Fatalf("interrupted attempt = %s/%s, want Succeeded/Validating", attempt.ExecutionState, attempt.DeliveryState)
	}

	recoverAndSettleACPOutageTestTask(t, fixture)

	attempt, err = fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.DeliveryState != store.PromptDeliveryConflict {
		t.Fatalf("recovered delivery = %s, want %s", attempt.DeliveryState, store.PromptDeliveryConflict)
	}
	projector := &ACPOutboxProjector{
		Client: rawClient, Store: fixture.controlStore, Epochs: fixture.dispatcher.Epochs, WorkerID: "interrupted-outage-test",
	}
	if err := projector.projectOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rawClient.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
		t.Fatal(err)
	}
	reconciler := &TaskReconciler{Client: rawClient, DurableControlStore: fixture.controlStore}
	if ready, err := reconciler.acpTaskDeletionReady(ctx, task); err != nil || !ready {
		t.Fatalf("Task deletion ready = %t, err %v; want finalizer released", ready, err)
	}
}

func TestACPDispatcherResumesWorkspaceValidationInterruptedAfterSuccess(t *testing.T) {
	t.Parallel()
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleting=%t", deleting), func(t *testing.T) {
			t.Parallel()
			fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionSettling, &attemptRuntimeBinding{
				RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
			})
			defer fixture.close(t)
			ctx := fixture.ctx
			task := configureRecoveryJournalIdentity(t, fixture)
			digest, err := taskScopedRuntimeSessionCleanupDigest(
				task.UID, task.Status.Execution.Attempt, acpRecoveryRuntimeInstanceID, acpRecoveryRuntimeSessionUID, 1,
			)
			if err != nil {
				t.Fatal(err)
			}
			task.Status.Execution.RuntimeSessionCleanupDigest = digest
			if err := fixture.kubeClient.Status().Update(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := fixture.controlStore.SaveResult(ctx, task.Namespace, task.Name, []byte("exact recovered result")); err != nil {
				t.Fatal(err)
			}
			appendRecoveryPromptTerminal(t, fixture, task, harnessv2.EventCompleted, false)
			if deleting {
				deleteACPOutageTestTask(t, fixture, nil)
			}
			fixture.dispatcher.Store = &failingDeliveryStore{DurableControlStore: fixture.controlStore, failures: 1}
			if err := fixture.dispatcher.recoverStaleAttempts(ctx); !errors.Is(err, errInjectedDeliveryTransition) {
				t.Fatalf("first recovery error = %v, want injected delivery failure", err)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != store.PromptExecutionSucceeded || attempt.DeliveryState != store.PromptDeliveryNotRequested {
				t.Fatalf("interrupted attempt = %s/%s, want Succeeded/NotRequested", attempt.ExecutionState, attempt.DeliveryState)
			}

			recoverAndSettleACPOutageTestTask(t, fixture)

			attempt, err = fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.kubeClient.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
				t.Fatal(err)
			}
			if attempt.DeliveryState != store.PromptDeliveryConflict || task.Status.Phase != corev1alpha1.TaskPhaseFailed {
				t.Fatalf("recovered delivery = %s, Task phase = %s; want DeliveryConflict and Failed", attempt.DeliveryState, task.Status.Phase)
			}
		})
	}
}

type recoverySessionTurnStore struct {
	store.DurableControlStore
	turn *store.SessionTurn
}

func (s *recoverySessionTurnStore) GetSessionTurn(context.Context, string) (*store.SessionTurn, error) {
	if s.turn == nil {
		return nil, store.ErrNotFound
	}
	return s.turn, nil
}

func TestACPDispatcherResumesSessionWorkspaceValidationOnlyForOpenTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		turn *store.SessionTurn
		want store.PromptDeliveryState
	}{
		{name: "open", turn: &store.SessionTurn{State: store.SessionTurnOpen}, want: store.PromptDeliveryValidating},
		{name: "finalized", turn: &store.SessionTurn{State: store.SessionTurnFinalized}, want: store.PromptDeliveryNotRequested},
		{name: "receipt only", want: store.PromptDeliveryNotRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionSettling, &attemptRuntimeBinding{
				RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
			})
			defer fixture.close(t)
			ctx := fixture.ctx
			if err := fixture.dispatcher.transitionAttempt(
				ctx, fixture.attemptID, fixture.fence, store.PromptExecutionSettling, store.PromptExecutionSucceeded,
				recoveredJournalSucceededOperation, nil,
			); err != nil {
				t.Fatal(err)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			task := &corev1alpha1.Task{}
			if err := fixture.kubeClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "task"}, task); err != nil {
				t.Fatal(err)
			}
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"}
			fixture.dispatcher.Store = &recoverySessionTurnStore{DurableControlStore: fixture.controlStore, turn: tc.turn}
			resumed, err := fixture.dispatcher.resumeRecoveredWorkspaceValidation(ctx, task, attempt, fixture.fence)
			if err != nil {
				t.Fatal(err)
			}
			if resumed.DeliveryState != tc.want {
				t.Fatalf("delivery = %s, want %s", resumed.DeliveryState, tc.want)
			}
		})
	}
}

func TestACPDispatcherRecoveryRejectsOldGenerationCleanupProof(t *testing.T) {
	t.Parallel()
	for _, cleared := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleared=%t", cleared), func(t *testing.T) {
			t.Parallel()
			fixture := newACPRecoveryFixtureWithBinding(t, store.PromptExecutionPlanned, &attemptRuntimeBinding{
				RuntimeInstanceID: acpRecoveryRuntimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 2,
			})
			defer fixture.close(t)
			ctx := fixture.ctx
			deleteACPOutageTestTask(t, fixture, func(task *corev1alpha1.Task) {
				digest, err := taskScopedRuntimeSessionCleanupDigest(
					task.UID, task.Status.Execution.Attempt, acpRecoveryRuntimeInstanceID, acpRecoveryRuntimeSessionUID, 1,
				)
				if err != nil {
					t.Fatal(err)
				}
				task.Status.Execution.RuntimeSessionCleanupDigest = digest
				if !cleared {
					task.Status.Execution.RuntimeInstanceID = acpRecoveryRuntimeInstanceID
					task.Status.Execution.RuntimeSessionUID = acpRecoveryRuntimeSessionUID
					task.Status.Execution.RuntimeSessionGeneration = 1
				}
			})
			if err := fixture.dispatcher.recoverStaleAttempts(ctx); err != nil {
				t.Fatal(err)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != store.PromptExecutionPlanned || attempt.SessionLeaseGeneration != 2 {
				t.Fatalf("attempt after recovery = %s generation %d, want untouched Planned generation 2", attempt.ExecutionState, attempt.SessionLeaseGeneration)
			}
		})
	}
}

func deleteACPOutageTestTask(t *testing.T, fixture *recoveryFixture, mutate func(*corev1alpha1.Task)) *corev1alpha1.Task {
	t.Helper()
	ctx := fixture.ctx
	key := types.NamespacedName{Namespace: "default", Name: "task"}
	task := &corev1alpha1.Task{}
	if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(task)
	}
	status := task.Status.DeepCopy()
	controllerutil.AddFinalizer(task, labels.TaskFinalizer)
	if err := fixture.kubeClient.Update(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.Status = *status
	if err := fixture.kubeClient.Status().Update(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := fixture.kubeClient.Delete(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := fixture.kubeClient.Get(ctx, key, task); err != nil {
		t.Fatal(err)
	}
	if task.DeletionTimestamp.IsZero() || task.Status.Execution.ControllerEpoch >= fixture.fence.Epoch {
		t.Fatalf("fixture Task is not a deleting old-epoch Task: deletion %v epoch %d", task.DeletionTimestamp, task.Status.Execution.ControllerEpoch)
	}
	return task
}

func recoverAndSettleACPOutageTestTask(t *testing.T, fixture *recoveryFixture) {
	t.Helper()
	dispatcher := fixture.dispatcher
	if dispatcher.active == nil {
		dispatcher.active = make(map[types.UID]struct{})
	}
	if err := dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
		t.Fatal(err)
	}
	err := dispatcher.dispatchOnce(fixture.ctx)
	dispatcher.staleRecoveryMu.Lock()
	dispatcher.staleRecoveryMu.Unlock() //nolint:staticcheck // SA2001: acquisition waits for the recovery worker to finish.
	if err != nil {
		t.Fatalf("dispatch scan: %v", err)
	}
}

func acpOutageTestQueuedTasks(t *testing.T, fixture *recoveryFixture) int32 {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool"},
		Spec:       corev1alpha1.RuntimePoolSpec{DesiredReplicas: 1},
	}
	pools := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.RuntimePool{}).WithObjects(pool).Build()
	var tasks corev1alpha1.TaskList
	if err := fixture.kubeClient.List(fixture.ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	reaper := &ACPDispatcher{Client: pools, Epochs: fixture.dispatcher.Epochs, IdlePoolTTL: time.Hour}
	if err := reaper.reapIdlePools(fixture.ctx, tasks.Items); err != nil {
		t.Fatal(err)
	}
	if err := pools.Get(fixture.ctx, client.ObjectKeyFromObject(pool), pool); err != nil {
		t.Fatal(err)
	}
	return pool.Status.Capacity.QueuedTasks
}

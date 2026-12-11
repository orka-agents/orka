/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type entraReservedFixture struct {
	ctx        context.Context
	kubeClient client.Client
	store      *controlTestStore
	epochs     *ControllerEpochManager
	fence      store.ControllerEpochFence
	task       *corev1alpha1.Task
	attemptID  string
	dispatcher *ACPDispatcher
}

func newEntraReservedFixture(t *testing.T, task *corev1alpha1.Task, objects ...client.Object) *entraReservedFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	binding := testACPExecuteBindingForDispatcher()
	binding.RuntimeType = corev1alpha1.AgentRuntimeClaude
	task.Status.AgentExecutionBinding = binding
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "entra-reserved.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	controlStore := newControlTestStore(t, sqlite.NewStore(db, "entra-reserved-test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(append([]client.Object{task.DeepCopy()}, objects...)...).Build()
	epochs := NewControllerEpochManager(controlStore, "entra-reserved-controller")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	t.Cleanup(func() {
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Errorf("controller epoch manager shutdown: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status.Execution.ControllerEpoch != fence.Epoch {
		t.Fatalf("fixture Task epoch %d, controller epoch %d", task.Status.Execution.ControllerEpoch, fence.Epoch)
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: controlStore, Epochs: epochs,
		runtimeSessions:               make(map[string]ACPRuntimeSessionBinding),
		ACPProviderProxyEntraIdentity: "models",
	}
	if err := dispatcher.transitionAttempt(ctx, attemptID, fence, store.PromptExecutionQueued, store.PromptExecutionReserved, "reserve-entra", nil); err != nil {
		t.Fatal(err)
	}
	return &entraReservedFixture{
		ctx: ctx, kubeClient: kubeClient, store: controlStore, epochs: epochs, fence: fence,
		task: task, attemptID: attemptID, dispatcher: dispatcher,
	}
}

func (f *entraReservedFixture) dispatchTwiceAndRequireFailure(t *testing.T) {
	t.Helper()
	var settled *store.PromptAttempt
	for pass := range 2 {
		reserved, _, err := f.dispatcher.reserveTask(f.ctx, f.task.DeepCopy())
		if err != nil || reserved != nil {
			t.Fatalf("pass %d: reserveTask() = %v, %v; want the refusal without runtime admission", pass, reserved, err)
		}
		attempt, err := f.store.GetPromptAttempt(f.ctx, f.attemptID)
		if err != nil {
			t.Fatal(err)
		}
		if attempt.ExecutionState != store.PromptExecutionFailed || attempt.TerminalReason != string(acpInvalidRuntimeProfileReason) ||
			!strings.Contains(attempt.OutcomeMarker, "Anthropic Messages API") {
			t.Fatalf("pass %d: PromptAttempt = %s/%s %q, want Failed/InvalidRuntimeProfile", pass, attempt.ExecutionState, attempt.TerminalReason, attempt.OutcomeMarker)
		}
		if settled != nil && attempt.Version != settled.Version {
			t.Fatalf("retry rewrote the settled PromptAttempt: version %d -> %d", settled.Version, attempt.Version)
		}
		settled = attempt
		updated := &corev1alpha1.Task{}
		if err := f.kubeClient.Get(f.ctx, client.ObjectKeyFromObject(f.task), updated); err != nil {
			t.Fatal(err)
		}
		if updated.Status.Phase != corev1alpha1.TaskPhaseFailed || updated.Status.Execution == nil ||
			updated.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
			updated.Status.Execution.Reason != acpInvalidRuntimeProfileReason {
			t.Fatalf("pass %d: Task status = %s %#v, want Failed/InvalidRuntimeProfile", pass, updated.Status.Phase, updated.Status.Execution)
		}
		f.task = updated
	}
}

func TestACPDispatcherReleasesTheReservationOfAClaudeAttemptRefusedInEntraMode(t *testing.T) {
	task := runtimePoolReservationTestTask("entra-reserved", "entra-reserved-uid", "pool-uid")
	now := time.Now().UTC()
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: "pool", UID: types.UID("pool-uid"), Generation: 1},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1},
			Capacity: corev1alpha1.RuntimePoolCapacityStatus{
				MaxResidentSessions: 1, MaxRunningPrompts: 1, ReservedSessions: 1, ReservedPrompts: 1,
				Reservations: []corev1alpha1.RuntimePoolCapacityReservationStatus{{
					PoolUID: "pool-uid", TaskUID: string(task.UID), Attempt: 1, ControllerEpoch: 1,
					RuntimeInstanceID: "pod-uid.boot-id", ResidentSlots: 1, PromptSlots: 1,
					ReservedAt: metav1.NewTime(now), ExpiresAt: metav1.NewTime(now.Add(time.Minute)),
				}},
			},
		},
	}
	fixture := newEntraReservedFixture(t, task, pool)

	fixture.dispatchTwiceAndRequireFailure(t)

	updatedPool := &corev1alpha1.RuntimePool{}
	if err := fixture.kubeClient.Get(fixture.ctx, client.ObjectKeyFromObject(pool), updatedPool); err != nil {
		t.Fatal(err)
	}
	if len(updatedPool.Status.Capacity.Reservations) != 0 {
		t.Fatalf("refused attempt kept RuntimePool capacity: %#v", updatedPool.Status.Capacity.Reservations)
	}
}

func TestACPDispatcherFinalizesTheSessionTurnOfAClaudeAttemptRefusedInEntraMode(t *testing.T) {
	task := runtimePoolReservationTestTask("entra-session", "entra-session-uid", "")
	task.Status.Execution.RuntimePoolName = ""
	task.Spec.Prompt = "review the change"
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "entra-session", Create: true, Append: true}
	fixture := newEntraReservedFixture(t, task)
	fixture.dispatcher.Sessions = newACPSessionTestContinuity(t, fixture.store, ACPBootstrapLimits{})
	opened, err := fixture.dispatcher.prepareTaskSession(
		fixture.ctx, task, fixture.fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-entra-session")),
		testControlDigestForDispatcher("mcp-entra-session"),
		harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
		testACPSessionLineageForDispatcher(""),
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if opened == nil || opened.Turn == nil {
		t.Fatalf("prepareTaskSession() = %#v, want an open SessionTurn", opened)
	}

	fixture.dispatchTwiceAndRequireFailure(t)

	turn, err := fixture.store.GetSessionTurn(fixture.ctx, opened.Turn.Turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.State != store.SessionTurnFinalized {
		t.Fatalf("SessionTurn state = %s, want %s", turn.State, store.SessionTurnFinalized)
	}
	control, err := fixture.store.GetSessionControl(fixture.ctx, task.Namespace, task.Spec.SessionRef.Name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Lease != nil {
		t.Fatalf("refused attempt kept the Session mutation lease: %#v", control.Lease)
	}
}

func TestACPDispatcherFinishesAnEntraRefusalInterruptedAfterTheAttemptFailed(t *testing.T) {
	timeout := metav1.Duration{Duration: time.Minute}
	for _, tc := range []struct {
		event      string
		bound      bool
		taskScoped bool
	}{
		{"", false, false}, {"", true, false}, {"cancel", false, false}, {"cancel", true, false},
		{"timeout", false, false}, {"timeout", true, false}, {"cancel", false, true}, {"timeout", false, true},
	} {
		bound := tc.bound
		name := "unbound"
		if bound {
			name = "bound"
		}
		if tc.taskScoped {
			name = "task-scoped"
		}
		if tc.event != "" {
			name += "-" + tc.event
		}
		t.Run(name, func(t *testing.T) {
			task := runtimePoolReservationTestTask("entra-interrupted-"+name, "entra-interrupted-"+name+"-uid", "")
			task.Status.Execution.RuntimePoolName = ""
			task.Spec.Prompt = "review the change"
			if !tc.taskScoped {
				task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "entra-interrupted-" + name, Create: true, Append: true}
			}
			switch tc.event {
			case "cancel":
				task.Annotations = map[string]string{labels.AnnotationCancelRequested: "cancelled after the refusal"}
			case "timeout":
				task.CreationTimestamp = metav1.NewTime(time.Now().UTC().Add(-2 * time.Minute))
				task.Spec.Timeout = &timeout
			}
			fixture := newEntraReservedFixture(t, task)
			fixture.dispatcher.Sessions = newACPSessionTestContinuity(t, fixture.store, ACPBootstrapLimits{})
			var opened *acpTaskSession
			if bound {
				var err error
				opened, err = fixture.dispatcher.prepareTaskSession(
					fixture.ctx, task, fixture.fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-"+name)),
					testControlDigestForDispatcher("mcp-"+name),
					harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
					testACPSessionLineageForDispatcher(""),
					false,
				)
				if err != nil {
					t.Fatal(err)
				}
			}
			refusal := checkBoundRuntimeServedByProviderProxy("models", task.Status.AgentExecutionBinding)
			if refusal == nil {
				t.Fatal("fixture binding is not refused in Entra mode")
			}
			if err := fixture.dispatcher.transitionAttemptToFailed(
				fixture.ctx, fixture.attemptID, fixture.fence, "provider-proxy-incompatible", acpInvalidRuntimeProfileReason, refusal.Error(),
			); err != nil {
				t.Fatal(err)
			}

			reconciler := &TaskReconciler{
				Client: fixture.kubeClient, APIReader: fixture.kubeClient,
				DurableControlStore: fixture.store, ControllerEpochManager: fixture.epochs,
				ACPProviderProxyEntraIdentity: "models",
			}
			if _, err := reconciler.failACPPlanningTask(fixture.ctx, task.DeepCopy(), acpInvalidRuntimeProfileReason, refusal.Error()); err != nil {
				t.Fatal(err)
			}
			if bound {
				projected := &corev1alpha1.Task{}
				if err := fixture.kubeClient.Get(fixture.ctx, client.ObjectKeyFromObject(task), projected); err != nil {
					t.Fatal(err)
				}
				if projected.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved {
					t.Fatalf("Task reconciler projected a session-bound refusal before the dispatcher closed its turn: %s", projected.Status.Execution.State)
				}
			}

			fixture.dispatchTwiceAndRequireFailure(t)

			if bound {
				turn, err := fixture.store.GetSessionTurn(fixture.ctx, opened.Turn.Turn.ID)
				if err != nil {
					t.Fatal(err)
				}
				if turn.State != store.SessionTurnFinalized {
					t.Fatalf("SessionTurn state = %s, want %s", turn.State, store.SessionTurnFinalized)
				}
				control, err := fixture.store.GetSessionControl(fixture.ctx, task.Namespace, task.Spec.SessionRef.Name)
				if err != nil {
					t.Fatal(err)
				}
				if control.Lease != nil {
					t.Fatalf("interrupted refusal kept the Session mutation lease: %#v", control.Lease)
				}
			}
		})
	}
}

func TestEntraRefusalOfAnUnboundAttemptHasOneTerminalProjection(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sessionRef      bool
		reconcilerFirst bool
	}{
		{"session-dispatcher-first", true, false}, {"session-reconciler-first", true, true},
		{"task-scoped-dispatcher-first", false, false}, {"task-scoped-reconciler-first", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := runtimePoolReservationTestTask("entra-projection-"+tc.name, "entra-projection-"+tc.name+"-uid", "")
			task.Status.Execution.RuntimePoolName = ""
			task.Spec.Prompt = "review the change"
			if tc.sessionRef {
				task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "entra-projection-" + tc.name, Create: true, Append: true}
			}
			fixture := newEntraReservedFixture(t, task)
			fixture.dispatcher.Sessions = newACPSessionTestContinuity(t, fixture.store, ACPBootstrapLimits{})
			refusal := checkBoundRuntimeServedByProviderProxy("models", task.Status.AgentExecutionBinding)
			reconciler := &TaskReconciler{
				Client: fixture.kubeClient, APIReader: fixture.kubeClient,
				DurableControlStore: fixture.store, ControllerEpochManager: fixture.epochs,
				ACPProviderProxyEntraIdentity: "models",
			}
			if tc.reconcilerFirst {
				if err := fixture.dispatcher.transitionAttemptToFailed(
					fixture.ctx, fixture.attemptID, fixture.fence, "provider-proxy-incompatible", acpInvalidRuntimeProfileReason, refusal.Error(),
				); err != nil {
					t.Fatal(err)
				}
				attempt, err := fixture.store.GetPromptAttempt(fixture.ctx, fixture.attemptID)
				if err != nil {
					t.Fatal(err)
				}
				if err := reconciler.enqueueACPPlanningFailureProjection(
					fixture.ctx, task.DeepCopy(), attempt, acpInvalidRuntimeProfileReason, refusal.Error(),
				); err != nil {
					t.Fatal(err)
				}
				fixture.dispatchTwiceAndRequireFailure(t)
				return
			}
			stale := task.DeepCopy()
			fixture.dispatchTwiceAndRequireFailure(t)
			if _, err := reconciler.failACPPlanningTask(fixture.ctx, stale, acpInvalidRuntimeProfileReason, refusal.Error()); err != nil {
				t.Fatalf("Task reconciler settling the dispatcher's refusal: %v", err)
			}
		})
	}
}

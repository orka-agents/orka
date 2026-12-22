package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

const stagedTeammateTestReply = "private staged reply about quinces"

type stagedTeammateFixture struct {
	*recoveryFixture
	task      *corev1alpha1.Task
	inbox     *fakeACPTeammateStore
	reference string
}

func newStagedTeammateFixture(t *testing.T, state store.PromptExecutionState, runtimeInstanceID string) *stagedTeammateFixture {
	t.Helper()
	fixture := newACPRecoveryFixtureWithBinding(t, state, &attemptRuntimeBinding{
		RuntimeInstanceID: runtimeInstanceID, SessionUID: acpRecoveryRuntimeSessionUID, SessionGeneration: 1,
	})
	t.Cleanup(func() { fixture.close(t) })
	_, inbox := configureACPTeammateRecovery(t, fixture, acpTeammateTurnStaged)
	inbox.reply = stagedTeammateTestReply
	task := configureRecoveryJournalIdentity(t, fixture)
	task.Status.AgentExecutionBinding.Task.UID = task.UID
	task.Status.AgentExecutionBinding.Agent = &corev1alpha1.AgentExecutionAgentRef{
		Namespace: task.Namespace, Name: "agent", UID: acpTeammateTestAgentUID, Generation: 1,
	}
	require.NoError(t, fixture.kubeClient.Status().Update(fixture.ctx, task))
	appendRecoveryOpenPrompt(t, fixture, task)
	return &stagedTeammateFixture{
		recoveryFixture: fixture, task: task, inbox: inbox,
		reference: acpTeammateStageReferencePrefix + store.CanonicalControlID(
			"teammate-stage", task.Namespace, acpTeammateTestUID, acpTeammateTestEntry, fixture.attemptID,
		),
	}
}

func (f *stagedTeammateFixture) updateTask(t *testing.T, change func(*corev1alpha1.Task)) {
	t.Helper()
	live := &corev1alpha1.Task{}
	require.NoError(t, f.kubeClient.Get(f.ctx, clientObjectKey(f.task), live))
	change(live)
	require.NoError(t, f.kubeClient.Update(f.ctx, live))
}

func (f *stagedTeammateFixture) updateTaskStatus(t *testing.T, change func(*corev1alpha1.Task)) {
	t.Helper()
	live := &corev1alpha1.Task{}
	require.NoError(t, f.kubeClient.Get(f.ctx, clientObjectKey(f.task), live))
	change(live)
	require.NoError(t, f.kubeClient.Status().Update(f.ctx, live))
}

func (f *stagedTeammateFixture) requireUnsettled(t *testing.T, state store.PromptExecutionState) {
	t.Helper()
	attempt := requireAttemptState(t, f.recoveryFixture, state)
	require.Equal(t, store.PromptDeliveryNotRequested, attempt.DeliveryState)
	_, err := f.controlStore.GetPromptResultReceipt(f.ctx, f.attemptID)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.controlStore.GetResult(f.ctx, f.task.Namespace, f.task.Name)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func (f *stagedTeammateFixture) requireSettledWithoutPublication(t *testing.T) {
	t.Helper()
	attempt := requireAttemptState(t, f.recoveryFixture, store.PromptExecutionSucceeded)
	require.Equal(t, store.PromptDeliveryConflict, attempt.DeliveryState)

	turn, reply := f.inbox.snapshot()
	require.Equal(t, acpTeammateTurnCompleted, turn.State)
	require.Equal(t, acpTeammateOutcomeInterrupted, turn.Outcome)
	require.Equal(t, stagedTeammateTestReply, reply)
	require.Empty(t, f.inbox.requested(acpTeammateActionStage))
	require.Empty(t, f.inbox.requested(acpTeammateActionReplay))
	for _, request := range f.inbox.requested(acpTeammateActionFinish) {
		require.Equal(t, acpTeammateOutcomeInterrupted, request.Outcome)
	}

	result, err := f.controlStore.GetResult(f.ctx, f.task.Namespace, f.task.Name)
	require.NoError(t, err)
	require.Equal(t, f.reference, string(result))
	receipt, err := f.controlStore.GetPromptResultReceipt(f.ctx, f.attemptID)
	require.NoError(t, err)
	require.Equal(t, f.reference, string(receipt.Data))

	task := &corev1alpha1.Task{}
	require.NoError(t, f.kubeClient.Get(f.ctx, clientObjectKey(f.task), task))
	require.Equal(t, corev1alpha1.TaskPhaseFailed, task.Status.Phase)
	require.Equal(t, corev1alpha1.TaskExecutionStateSucceeded, task.Status.Execution.State)
	require.NotNil(t, task.Status.Delivery)
	require.Equal(t, acpRecoveredWorkspaceLostReason, task.Status.Delivery.Reason)

	projection, err := f.controlStore.GetOutboxProjection(f.ctx, standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, 1))
	require.NoError(t, err)
	events, err := f.controlStore.ListExecutionEvents(f.ctx, store.ExecutionEventFilter{
		Namespace: task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: task.Name, Limit: 100,
	})
	require.NoError(t, err)
	public, err := json.Marshal(map[string]any{"task": task, "attempt": attempt, "events": events})
	require.NoError(t, err)
	for _, value := range []string{string(public), string(projection.Payload)} {
		require.NotContains(t, value, stagedTeammateTestReply)
		require.NotContains(t, value, acpTeammateTestInput)
	}
}

func TestStagedTeammateRecoveryResumesSettlement(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		lease      time.Duration
		adopts     int
		generation int64
	}{
		{name: "expired lease", lease: -time.Minute, adopts: 1, generation: 2},
		{name: "live lease", lease: time.Hour, generation: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
			f.inbox.turn.LeaseUntil = time.Now().Add(test.lease)
			require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
			f.requireSettledWithoutPublication(t)
			turn, _ := f.inbox.snapshot()
			require.Equal(t, test.generation, turn.ClaimGeneration)
			adopts := f.inbox.requested(acpTeammateActionAdopt)
			require.Len(t, adopts, test.adopts)
			for _, adopt := range adopts {
				require.Equal(t, f.fence, adopt.Fence)
				require.Equal(t, f.attemptID, adopt.AttemptID)
				require.Equal(t, string(f.task.UID), adopt.TaskUID)
				require.Empty(t, adopt.Reply)
			}
		})
	}
}

func TestStagedTeammateRecoveryRetriesStoreFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		action string
		err    error
	}{
		{name: "claim is unavailable", action: acpTeammateTestClaimAction, err: errors.New(acpTeammateTestInput)},
		{name: "turn is unavailable", action: acpTeammateActionInspect, err: errors.New(acpTeammateTestInput)},
		{name: "adoption is unavailable", action: acpTeammateActionAdopt, err: errors.New(acpTeammateTestInput)},
		{name: "adoption conflicts", action: acpTeammateActionAdopt, err: store.ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
			f.inbox.failures[test.action] = []error{test.err}
			err := f.dispatcher.recoverStaleAttempts(f.ctx)
			require.ErrorIs(t, err, test.err)
			require.NotContains(t, err.Error(), acpTeammateTestInput)
			f.requireUnsettled(t, store.PromptExecutionRunning)

			require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
			f.requireSettledWithoutPublication(t)
		})
	}
}

func TestStagedTeammateRecoveryRetriesFinish(t *testing.T) {
	t.Parallel()
	f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
	f.inbox.failures[acpTeammateActionFinish] = []error{errors.New(acpTeammateTestInput)}
	err := f.dispatcher.recoverStaleAttempts(f.ctx)
	require.Error(t, err)
	require.NotContains(t, err.Error(), acpTeammateTestInput)
	turn, _ := f.inbox.snapshot()
	require.Equal(t, acpTeammateTurnStaged, turn.State)

	require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
	f.requireSettledWithoutPublication(t)
	require.Len(t, f.inbox.requested(acpTeammateActionAdopt), 1)
}

func TestStagedTeammateRecoveryWaitsForConfiguration(t *testing.T) {
	t.Parallel()
	f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
	turns := f.dispatcher.TeammateTurns
	f.dispatcher.TeammateTurns = nil
	require.ErrorIs(t, f.dispatcher.recoverStaleAttempts(f.ctx), store.ErrNotReady)
	f.requireUnsettled(t, store.PromptExecutionRunning)

	f.dispatcher.TeammateTurns = turns
	require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
	f.requireSettledWithoutPublication(t)
}

type stagedTeammateDeliveryStore struct {
	*controlTestStore
	target store.PromptDeliveryState
	err    error
}

func (s *stagedTeammateDeliveryStore) TransitionPromptAttemptDelivery(
	ctx context.Context, transition store.PromptAttemptDeliveryTransition,
) (*store.PromptAttempt, error) {
	if s.err != nil && transition.NewState == s.target {
		err := s.err
		s.err = nil
		return nil, err
	}
	return s.controlTestStore.TransitionPromptAttemptDelivery(ctx, transition)
}

func TestStagedTeammateRecoveryKeepsWorkspaceGate(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		target    store.PromptDeliveryState
		execution store.PromptExecutionState
		delivery  store.PromptDeliveryState
	}{
		{name: "before validation is requested", target: store.PromptDeliveryValidating,
			execution: store.PromptExecutionSettling, delivery: store.PromptDeliveryNotRequested},
		{name: "before validation is settled", target: store.PromptDeliveryConflict,
			execution: store.PromptExecutionSucceeded, delivery: store.PromptDeliveryValidating},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
			unavailable := errors.New("control store unavailable")
			f.dispatcher.Store = &stagedTeammateDeliveryStore{controlTestStore: f.controlStore, target: test.target, err: unavailable}
			require.ErrorIs(t, f.dispatcher.recoverStaleAttempts(f.ctx), unavailable)
			attempt := requireAttemptState(t, f.recoveryFixture, test.execution)
			require.Equal(t, test.delivery, attempt.DeliveryState)
			require.Empty(t, f.inbox.requested(acpTeammateActionFinish))

			require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
			f.requireSettledWithoutPublication(t)
		})
	}
}

func TestStagedTeammateRecoveryRefusesUnverifiedStages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		state           store.PromptExecutionState
		runtimeInstance string
		change          func(*testing.T, *stagedTeammateFixture)
	}{
		{name: "claim is suspended", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.suspend() }},
		{name: "claim was stopped and resumed", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.claim.StopGeneration++ }},
		{name: "conversation epoch moved", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.claim.Epoch++ }},
		{name: "claim generation moved", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.claim.Generation++ }},
		{name: "claim names another agent", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.claim.AgentUID = "other-agent" }},
		{name: "another entry is active", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.claim.ActiveEntryID = "entry-9" }},
		{name: "stage belongs to another attempt", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.turn.AttemptID = "attempt-0" }},
		{name: "stage belongs to another task", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.turn.TaskUID = "other-task-uid" }},
		{name: "reply is not staged", change: func(_ *testing.T, f *stagedTeammateFixture) { f.inbox.turn.State = acpTeammateTurnRunning }},
		{name: "scope is refused", change: func(_ *testing.T, f *stagedTeammateFixture) {
			f.dispatcher.TeammateTurns.Scope = func(context.Context, ACPTeammateTurnRef) (ACPTeammateTurnScope, error) {
				return ACPTeammateTurnScope{}, ErrACPTeammateTurnRefused
			}
		}},
		{name: "prompt was only accepted", state: store.PromptExecutionAccepted},
		{name: "attempt ran in another runtime", runtimeInstance: "other-runtime-instance"},
		{name: "event journal is unavailable", change: func(_ *testing.T, f *stagedTeammateFixture) { f.dispatcher.EventStore = nil }},
		{name: "prompt already failed", change: func(t *testing.T, f *stagedTeammateFixture) {
			appendRecoveryPromptTerminal(t, f.recoveryFixture, f.task, harnessv2.EventFailed, false)
		}},
		{name: "cancellation is requested", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTask(t, func(task *corev1alpha1.Task) { task.Annotations[labels.AnnotationCancelRequested] = booleanTrueValue })
		}},
		{name: "task names another entry", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTask(t, func(task *corev1alpha1.Task) { task.Annotations[acpTeammateEntryAnnotation] = "entry-9" })
		}},
		{name: "workspace is writable", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTask(t, func(task *corev1alpha1.Task) {
				task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentWrite}
			})
		}},
		{name: "task has a generic session", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTask(t, func(task *corev1alpha1.Task) { task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"} })
		}},
		{name: "task is gone", change: func(t *testing.T, f *stagedTeammateFixture) {
			require.NoError(t, f.kubeClient.Delete(f.ctx, f.task.DeepCopy()))
		}},
		{name: "task is terminal", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTaskStatus(t, func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseCancelled })
		}},
		{name: "binding has no agent", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTaskStatus(t, func(task *corev1alpha1.Task) { task.Status.AgentExecutionBinding.Agent = nil })
		}},
		{name: "binding belongs to another task", change: func(t *testing.T, f *stagedTeammateFixture) {
			f.updateTaskStatus(t, func(task *corev1alpha1.Task) { task.Status.AgentExecutionBinding.Task.UID = "other-task-uid" })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			state, runtimeInstance := store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID
			if test.state != "" {
				state = test.state
			}
			if test.runtimeInstance != "" {
				runtimeInstance = test.runtimeInstance
			}
			f := newStagedTeammateFixture(t, state, runtimeInstance)
			if test.change != nil {
				test.change(t, f)
			}
			attempt := requireAttemptState(t, f.recoveryFixture, state)
			resumed, err := f.dispatcher.resumeStagedTeammateSettlement(f.ctx, f.task, attempt, f.fence)
			require.NoError(t, err)
			require.False(t, resumed)
			f.requireUnsettled(t, state)
			require.Empty(t, f.inbox.requested(acpTeammateActionAdopt))
			require.Empty(t, f.inbox.requested(acpTeammateActionFinish))
		})
	}
}

func TestStagedTeammateRecoveryLeavesRefusedStagesUnpublished(t *testing.T) {
	t.Parallel()
	f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
	f.inbox.suspend()
	require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
	f.requireUnsettled(t, store.PromptExecutionOutcomeUnknown)
	turn, _ := f.inbox.snapshot()
	require.Equal(t, acpTeammateTurnCompleted, turn.State)
	require.Equal(t, acpTeammateOutcomeInterrupted, turn.Outcome)
}

func TestStagedTeammateRecoveryIgnoresOrdinaryTasks(t *testing.T) {
	t.Parallel()
	f := newStagedTeammateFixture(t, store.PromptExecutionRunning, acpRecoveryRuntimeInstanceID)
	f.updateTask(t, func(task *corev1alpha1.Task) {
		delete(task.Labels, acpTeammateLabel)
		delete(task.Annotations, acpTeammateEntryAnnotation)
		task.OwnerReferences = nil
	})
	require.NoError(t, f.dispatcher.recoverStaleAttempts(f.ctx))
	f.requireUnsettled(t, store.PromptExecutionOutcomeUnknown)
	require.Zero(t, f.inbox.calls())
}

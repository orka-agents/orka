package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func acpTeammateRefusedProjection(reason corev1alpha1.TaskExecutionReason) taskTerminalProjection {
	payload := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateFailed, corev1alpha1.TaskPhaseFailed)
	payload.Execution.Reason = reason
	return payload
}

func TestACPTeammateTerminalOutcomeNamesRefusals(t *testing.T) {
	t.Parallel()
	size, conflict := errACPTeammateInputTooLarge.reason, errACPTeammateConfigurationConflict.reason
	for _, test := range []struct {
		name    string
		reason  corev1alpha1.TaskExecutionReason
		state   string
		attempt string
		change  func(*taskTerminalProjection, *storagev1.TeammateClaim)
		want    string
	}{
		{name: "size after begin", reason: size, state: acpTeammateTurnRunning, attempt: acpTeammateTestAttempt,
			want: acpTeammateFinishInputTooLarge},
		{name: "size before begin", reason: size, state: acpTeammateTurnBound, want: acpTeammateOutcomeFailed},
		{name: "size after staging", reason: size, state: acpTeammateTurnStaged, attempt: acpTeammateTestAttempt,
			want: acpTeammateOutcomeFailed},
		{name: "configuration before begin", reason: conflict, state: acpTeammateTurnBound,
			want: acpTeammateFinishConfigurationConflict},
		{name: "configuration after begin", reason: conflict, state: acpTeammateTurnRunning, attempt: acpTeammateTestAttempt,
			want: acpTeammateFinishConfigurationConflict},
		{name: "configuration after staging", reason: conflict, state: acpTeammateTurnStaged, attempt: acpTeammateTestAttempt,
			want: acpTeammateOutcomeFailed},
		{name: "unsupported runtime", reason: errACPTeammateUnsupported.reason, state: acpTeammateTurnBound,
			want: acpTeammateOutcomeFailed},
		{name: "unverified turn", reason: errACPTeammateUnverified.reason, state: acpTeammateTurnBound,
			want: acpTeammateOutcomeFailed},
		{name: "runtime failure", reason: acpPromptFailedReason, state: acpTeammateTurnRunning, attempt: acpTeammateTestAttempt,
			want: acpTeammateOutcomeFailed},
		{name: "another attempt", reason: size, state: acpTeammateTurnRunning, attempt: "attempt-0",
			want: acpTeammateOutcomeInterrupted},
		{name: "unknown outcome", reason: size, state: acpTeammateTurnRunning, attempt: acpTeammateTestAttempt,
			want: acpTeammateOutcomeInterrupted, change: func(payload *taskTerminalProjection, _ *storagev1.TeammateClaim) {
				payload.Execution.State = corev1alpha1.TaskExecutionStateOutcomeUnknown
			}},
		{name: "cancelled", reason: conflict, state: acpTeammateTurnBound,
			want: acpTeammateOutcomeCancelled, change: func(payload *taskTerminalProjection, _ *storagev1.TeammateClaim) {
				payload.Execution.State, payload.Phase = corev1alpha1.TaskExecutionStateCancelled, corev1alpha1.TaskPhaseCancelled
			}},
		{name: "suspended", reason: conflict, state: acpTeammateTurnBound,
			want: acpTeammateOutcomeCancelled, change: func(_ *taskTerminalProjection, claim *storagev1.TeammateClaim) {
				claim.State = teammateClaimSuspended
			}},
		{name: "stopped and resumed", reason: size, state: acpTeammateTurnRunning, attempt: acpTeammateTestAttempt,
			want: acpTeammateOutcomeCancelled, change: func(_ *taskTerminalProjection, claim *storagev1.TeammateClaim) {
				claim.StopGeneration++
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			payload := acpTeammateRefusedProjection(test.reason)
			claim := storagev1.TeammateClaim{State: acpTeammateClaimHeld, StopGeneration: 1}
			turn := storagev1.TeammateTurn{State: test.state, StopGeneration: 1, AttemptID: test.attempt}
			if test.change != nil {
				test.change(&payload, &claim)
			}
			require.Equal(t, test.want, acpTeammateTerminalOutcome(payload, claim, turn, acpTeammateTestAttempt))
		})
	}
}

func TestSettleACPTeammateRefusal(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("store unavailable")
	for _, test := range []struct {
		name     string
		reason   corev1alpha1.TaskExecutionReason
		failures []error
		expired  bool
		want     error
		outcomes []string
	}{
		{name: "recorded", reason: errACPTeammateInputTooLarge.reason, outcomes: []string{acpTeammateFinishInputTooLarge}},
		{name: "recorded after adoption", reason: errACPTeammateInputTooLarge.reason, expired: true,
			outcomes: []string{acpTeammateFinishInputTooLarge}},
		{name: "conflict keeps the reason", reason: errACPTeammateConfigurationConflict.reason, failures: []error{store.ErrConflict},
			outcomes: []string{acpTeammateFinishConfigurationConflict, acpTeammateFinishConfigurationConflict}},
		{name: "provider knows only failure", reason: errACPTeammateInputTooLarge.reason,
			failures: []error{store.ValidationErrorf("unknown teammate turn outcome")},
			outcomes: []string{acpTeammateFinishInputTooLarge, acpTeammateOutcomeFailed}},
		{name: "provider is unavailable", reason: errACPTeammateInputTooLarge.reason, failures: []error{unavailable},
			want: unavailable, outcomes: []string{acpTeammateFinishInputTooLarge}},
		{name: "ordinary failure is not repeated", reason: acpPromptFailedReason,
			failures: []error{store.ValidationErrorf("invalid")}, want: store.ErrValidation, outcomes: []string{acpTeammateOutcomeFailed}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, "")
			f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnRunning, acpTeammateTestAttempt
			f.inbox.turn.LeaseUntil = time.Now().Add(time.Hour)
			if test.expired {
				f.inbox.turn.LeaseUntil = time.Now().Add(-time.Minute)
			}
			f.inbox.failures[acpTeammateActionFinish] = test.failures
			err := f.dispatcher.settleACPTeammateTurn(
				t.Context(), f.task, f.task.UID, acpTeammateTestAttempt, store.ControllerEpochFence{Epoch: 1},
				acpTeammateRefusedProjection(test.reason),
			)
			if test.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, test.want)
			}
			requests := f.inbox.requested(acpTeammateActionFinish)
			outcomes := make([]string, 0, len(requests))
			for _, request := range requests {
				require.Empty(t, request.Reply)
				outcomes = append(outcomes, request.Outcome)
			}
			require.Equal(t, test.outcomes, outcomes)
			require.Empty(t, f.inbox.requested(acpTeammateActionBegin))
			require.Empty(t, f.inbox.requested(acpTeammateActionReplay))
		})
	}
}

func (r *acpTeammateSQLiteRun) setCharter(text string) {
	r.t.Helper()
	charter := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: "installation-charter"}
	require.NoError(r.t, r.kube.Get(r.ctx, key, charter))
	charter.Data["charter.md"] = text
	require.NoError(r.t, r.kube.Update(r.ctx, charter))
}

func (r *acpTeammateSQLiteRun) requireRefusal(
	turn storagev1.TeammateTurn, attemptID string, refusal *acpTeammateRefusal, code string, private ...string,
) {
	r.t.Helper()
	failed := r.task(turn.TaskName)
	require.Equal(r.t, corev1alpha1.TaskPhaseFailed, failed.Status.Phase)
	require.Equal(r.t, refusal.reason, failed.Status.Execution.Reason)
	require.Equal(r.t, refusal.message, failed.Status.Execution.Message)
	attempt, err := r.control.GetPromptAttempt(r.ctx, attemptID)
	require.NoError(r.t, err)
	require.Equal(r.t, store.PromptExecutionFailed, attempt.ExecutionState)

	refused := r.turn(turn.EntryID)
	require.Equal(r.t, acpTeammateTurnCompleted, refused.State)
	require.Equal(r.t, acpTeammateOutcomeFailed, refused.Outcome)
	notices := r.answers(turn.EntryID)
	require.Len(r.t, notices, 1)
	require.Equal(r.t, teammateLifecycleNotice, notices[0].Kind)
	require.Contains(r.t, notices[0].Text, "Reason: "+code+".")
	for _, text := range private {
		require.NotContains(r.t, notices[0].Text, text)
	}
	require.Empty(r.t, r.claim().ActiveEntryID)
}

func TestACPDispatcherExplainsTeammateConfigurationConflictWithSQLite(t *testing.T) {
	t.Parallel()
	const (
		refusedQuestion = "Which harbor crane stopped overnight?"
		nextQuestion    = "Did the lighthouse relay recover afterwards?"
		changedCharter  = "Report only lighthouse repairs."
	)
	r := newACPTeammateSQLiteRun(t)
	r.reconcile()
	receipt := r.send("refused", refusedQuestion)
	bound, task := r.bindNext(receipt)
	queued, attemptID := r.queue(task)
	r.setCharter(changedCharter)
	dispatchQueuedTask(r.ctx, t, r.dispatcher, queued)

	require.Zero(t, r.sessions.Load())
	require.Empty(t, r.sentPrompts())
	r.requireRefusal(bound, attemptID, errACPTeammateConfigurationConflict, "ConfigurationConflict",
		refusedQuestion, changedCharter, teammateLifecycleCharter)

	r.setCharter(teammateLifecycleCharter)
	r.reconcile()
	require.Len(t, r.tasks(), 1)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: receipt.EntryID, State: acpTeammateOutcomeFailed},
		r.send("refused", refusedQuestion))
	next, task := r.bindNext(r.send("next", nextQuestion))
	r.dispatch(next, task)
	require.Len(t, r.sentPrompts(), 1)
	r.requirePrivateTextOnlyInInbox(refusedQuestion, nextQuestion)
}

func TestACPDispatcherExplainsOversizedTeammateInstructionsWithSQLite(t *testing.T) {
	t.Parallel()
	const question = "Which harbor crane stopped overnight?"
	r := newACPTeammateSQLiteRun(t)
	charter := strings.Repeat("Report failures. ", 1<<16)
	r.setCharter(charter)
	teammate := &corev1alpha1.Teammate{}
	key := client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: teammateLifecycleName}
	require.NoError(t, r.kube.Get(r.ctx, key, teammate))
	teammate.Spec.Charter.Digest = store.CanonicalBytesDigest([]byte(charter))
	require.NoError(t, r.kube.Update(r.ctx, teammate))

	r.reconcile()
	receipt := r.send("question", question)
	bound, task := r.bindNext(receipt)
	queued, attemptID := r.queue(task)
	dispatchQueuedTask(r.ctx, t, r.dispatcher, queued)

	require.Empty(t, r.sentPrompts())
	r.requireRefusal(bound, attemptID, errACPTeammateInputTooLarge, "InputTooLarge", question, "Report failures.")
	require.Equal(t, attemptID, r.turn(bound.EntryID).AttemptID)
	r.reconcile()
	require.Len(t, r.tasks(), 1)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: receipt.EntryID, State: acpTeammateOutcomeFailed},
		r.send("question", question))
}

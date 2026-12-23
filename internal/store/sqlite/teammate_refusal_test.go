package sqlite

import (
	"testing"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const refusalTestQuestion = "which private orchard failed inspection"

func (f *teammateFixture) requireRefusedOnce(entryID, notice, reason string) {
	f.t.Helper()
	page, err := f.list("", 0)
	require.NoError(f.t, err)
	var notices []storagev1.TeammateMessage
	for _, message := range page.Messages {
		if message.EntryID == entryID && message.Role == teammateRoleAssistant {
			notices = append(notices, message)
		}
	}
	require.Len(f.t, notices, 1)
	require.Equal(f.t, teammateKindNotice, notices[0].Kind)
	require.Equal(f.t, notice, notices[0].Text)
	require.Contains(f.t, notice, "Reason: "+reason+".")
	require.Contains(f.t, notice, "will not be retried")
	require.Contains(f.t, notice, "administrator")
	require.NotContains(f.t, notice, refusalTestQuestion)
	require.NotEqual(f.t, teammateNotices[teammateOutcomeFailed], notice)
}

func TestTeammateSizeRefusalRecordsOneFixedNotice(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	first := f.mustSend("first", refusalTestQuestion)
	running := f.mustBegin()
	next := f.mustSend("next", "shorter question")

	refused := f.mustStep("finish", running, finishTeammateTest(teammateFinishInputTooLarge))
	require.Equal(t, teammateEntryCompleted, refused.State)
	require.Equal(t, teammateOutcomeFailed, refused.Outcome)
	for _, outcome := range []string{teammateFinishInputTooLarge, teammateOutcomeFailed} {
		require.Equal(t, refused, f.mustStep("finish", running, finishTeammateTest(outcome)), outcome)
	}
	_, err := f.step("finish", running, finishTeammateTest(teammateOutcomeInterrupted))
	require.ErrorIs(t, err, store.ErrConflict)
	notice := teammateNotices[teammateFinishInputTooLarge]
	f.requireRefusedOnce(first.EntryID, notice, "InputTooLarge")
	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: teammateOutcomeFailed},
		f.mustSend("first", refusalTestQuestion))

	following := f.mustBegin()
	require.Equal(t, next.EntryID, following.EntryID)
	require.Equal(t, []string{refusalTestQuestion, notice, "shorter question"},
		teammateTexts(f.mustStep("replay", following, nil).Messages))
	f.requireRefusedOnce(first.EntryID, notice, "InputTooLarge")
}

func TestTeammateConfigurationRefusalKeepsEpochPins(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("answered", "first question")
	answered := f.mustAnswer("first answer")

	changed := func(r *storagev1.TeammateTurnRequest) {
		beginTeammateTest(r)
		r.SoulDigest = controlTestDigest("changed soul")
	}
	receipt := f.mustSend("conflict", refusalTestQuestion)
	bound := f.mustBind()
	_, err := f.step("begin", bound, changed)
	require.ErrorIs(t, err, store.ErrSessionConfigurationMismatch)
	refused := f.mustStep("finish", bound, finishTeammateTest(teammateFinishConfigurationConflict))
	require.Equal(t, teammateOutcomeFailed, refused.Outcome)
	require.Empty(t, refused.AttemptID)
	f.requireRefusedOnce(receipt.EntryID, teammateNotices[teammateFinishConfigurationConflict], "ConfigurationConflict")
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)

	f.mustSend("restored", "next question")
	following := f.mustBind()
	require.Equal(t, answered.Epoch, following.Epoch)
	_, err = f.step("begin", following, changed)
	require.ErrorIs(t, err, store.ErrSessionConfigurationMismatch)
	require.Equal(t, teammateEntryRunning, f.mustStep("begin", following, beginTeammateTest).State)
}

func TestTeammateRefusalRequiresAnUnansweredTurn(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	refuse := func(turn storagev1.TeammateTurn, outcomes ...string) {
		t.Helper()
		for _, outcome := range outcomes {
			_, err := f.step("finish", turn, finishTeammateTest(outcome))
			require.ErrorIs(t, err, store.ErrConflict, "%s %s", turn.State, outcome)
			require.Equal(t, turn, f.mustStep("inspect", turn, nil))
		}
	}
	f.mustSend("answered", refusalTestQuestion)
	claimed, err := f.claimTurn()
	require.NoError(t, err)
	refuse(claimed, teammateFinishInputTooLarge, teammateFinishConfigurationConflict)
	bound := f.mustBind()
	refuse(bound, teammateFinishInputTooLarge)
	running := f.mustStep("begin", bound, beginTeammateTest)
	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "the answer" })
	refuse(staged, teammateFinishInputTooLarge, teammateFinishConfigurationConflict)

	f.mustStep("finish", staged, finishTeammateTest(teammateOutcomeSucceeded))
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{refusalTestQuestion, "the answer"}, teammateTexts(page.Messages))
}

func TestTeammateRefusalCannotReplaceCancellation(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("stopped", refusalTestQuestion)
	running := f.mustBegin()
	f.mustClaim("suspend")
	for _, outcome := range []string{teammateFinishInputTooLarge, teammateFinishConfigurationConflict} {
		_, err := f.step("finish", running, finishTeammateTest(outcome))
		require.ErrorIs(t, err, store.ErrConflict, outcome)
	}
	f.mustStep("finish", running, finishTeammateTest(teammateOutcomeCancelled))
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{refusalTestQuestion, teammateNotices[teammateOutcomeCancelled]}, teammateTexts(page.Messages))
}

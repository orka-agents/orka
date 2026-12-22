package sqlite

import (
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func (f *teammateFixture) history(turn storagev1.TeammateTurn, after string, size int) (storagev1.TeammateTurn, error) {
	return f.step("history", turn, func(r *storagev1.TeammateTurnRequest) {
		r.TaskName, r.After, r.PageSize = turn.TaskName, after, size
	})
}

func (f *teammateFixture) mustHistory(turn storagev1.TeammateTurn, after string, size int) storagev1.TeammateTurn {
	f.t.Helper()
	page, err := f.history(turn, after, size)
	require.NoError(f.t, err)
	return page
}

func TestTeammateHistoryPagesAcrossRetainedEpochs(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 4})
	first := f.mustSend("one", "question one")
	f.mustAnswer("answer one")
	f.mustSend("two", "question two")
	f.mustAnswer("answer two")
	f.mustSend("three", "question three")
	running := f.mustBegin()
	require.Equal(t, int64(3), running.Epoch)
	f.mustSend("four", "queued question")

	page := f.mustHistory(running, "", 2)
	require.Equal(t, running.EntryID, page.EntryID)
	require.Len(t, page.Messages, 3)
	journal := page.Messages[0]
	require.Equal(t, "journal", journal.Kind)
	require.Empty(t, journal.ID)
	require.Contains(t, journal.Text, "No handover summary is available")
	require.Contains(t, journal.Text, first.EntryID)
	require.NotContains(t, journal.Text, "question")

	texts := teammateTexts(page.Messages[1:])
	for page.Next != "" {
		require.Equal(t, page.Messages[len(page.Messages)-1].ID, page.Next)
		page = f.mustHistory(running, page.Next, 2)
		require.LessOrEqual(t, len(page.Messages), 2)
		texts = append(texts, teammateTexts(page.Messages)...)
	}
	require.Equal(t, []string{"question one", "answer one", "question two", "answer two", "question three"}, texts)
}

func TestTeammateHistoryHidesQueuedInputs(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question one")
	f.mustSend("two", "question two")
	f.mustSend("three", "question three")
	f.mustAnswer("answer one")
	running := f.mustBegin()
	f.mustSend("four", "question four")
	history := f.mustHistory(running, "", 0)
	require.Equal(t, []string{"question one", "question two", "answer one"}, teammateTexts(history.Messages))
	require.Empty(t, history.Next)

	_, missing := f.history(running, "absent", 0)
	require.ErrorIs(t, missing, storagev1.ErrTeammateCursorExpired)
	listed, err := f.list("", 0)
	require.NoError(t, err)
	hidden := 0
	for _, message := range listed.Messages {
		if message.Text != "question three" && message.Text != "question four" {
			continue
		}
		hidden++
		_, err := f.history(running, message.ID, 0)
		require.Equal(t, missing, err)
	}
	require.Equal(t, 2, hidden)
}

func TestTeammateHistoryOmitsSuspendedWork(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("active", "cancelled question")
	active := f.mustBegin()
	f.mustSend("waiting", "suspended question")
	f.mustClaim("suspend")
	_, err := f.history(active, "", 0)
	require.ErrorIs(t, err, store.ErrConflict)
	f.mustStep("finish", active, finishTeammateTest("Cancelled"))
	f.mustClaim("resume")
	f.mustSend("fresh", "fresh question")
	history := f.mustHistory(f.mustBegin(), "", 0)
	require.Equal(t, []string{"fresh question"}, teammateTexts(history.Messages))
}

func TestTeammateHistoryStopsAtTheRetentionBoundary(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 1})
	f.mustSend("one", "question one")
	listed, err := f.list("", 0)
	require.NoError(t, err)
	expired := listed.Messages[0].ID
	f.mustAnswer("answer one")
	f.mustSend("two", "question two")
	f.mustAnswer("answer two")
	f.mustSend("three", "question three")
	running := f.mustBegin()

	listed, err = f.list("", 0)
	require.NoError(t, err)
	history := f.mustHistory(running, "", 0)
	require.Equal(t, "journal", history.Messages[0].Kind)
	require.Equal(t, listed.Messages, history.Messages[1:])
	require.NotContains(t, teammateTexts(history.Messages), "question one")
	_, err = f.history(running, expired, 0)
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
}

func TestTeammateHistoryRequiresTheLiveAttempt(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question")
	bound := f.mustBind()
	_, err := f.step("history", bound, func(r *storagev1.TeammateTurnRequest) {
		r.TaskName, r.AttemptID = bound.TaskName, "attempt"
	})
	require.ErrorIs(t, err, store.ErrConflict)
	running := f.mustStep("begin", bound, beginTeammateTest)

	for name, test := range map[string]struct {
		change func(*storagev1.TeammateTurnRequest)
		want   error
	}{
		"other Task name":        {func(r *storagev1.TeammateTurnRequest) { r.TaskName = "other" }, store.ErrConflict},
		"other Task UID":         {func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "other" }, store.ErrConflict},
		"other attempt":          {func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "other" }, store.ErrConflict},
		"other entry":            {func(r *storagev1.TeammateTurnRequest) { r.EntryID = "other" }, store.ErrNotFound},
		"other claim generation": {func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration++ }, store.ErrConflict},
		"other stop generation":  {func(r *storagev1.TeammateTurnRequest) { r.StopGeneration++ }, store.ErrConflict},
		"other epoch":            {func(r *storagev1.TeammateTurnRequest) { r.Epoch++ }, store.ErrConflict},
		"other resource claim":   {func(r *storagev1.TeammateTurnRequest) { r.Generation++ }, store.ErrConflict},
		"other owner":            {func(r *storagev1.TeammateTurnRequest) { r.Subject = "other" }, store.ErrConflict},
		"other controller":       {func(r *storagev1.TeammateTurnRequest) { r.Fence.HolderID = "other" }, store.ErrFenced},
		"no Task name":           {func(r *storagev1.TeammateTurnRequest) { r.TaskName = "" }, store.ErrValidation},
		"no Task UID":            {func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "" }, store.ErrValidation},
		"no attempt":             {func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "" }, store.ErrValidation},
		"a lease":                {func(r *storagev1.TeammateTurnRequest) { r.LeaseDuration = time.Minute }, store.ErrValidation},
		"an outcome":             {func(r *storagev1.TeammateTurnRequest) { r.Outcome = "Succeeded" }, store.ErrValidation},
		"a negative page":        {func(r *storagev1.TeammateTurnRequest) { r.PageSize = -1 }, store.ErrValidation},
		"an oversized page":      {func(r *storagev1.TeammateTurnRequest) { r.PageSize = teammateMaxPageMessages + 1 }, store.ErrValidation},
	} {
		page, err := f.step("history", running, func(r *storagev1.TeammateTurnRequest) {
			r.TaskName = running.TaskName
			test.change(r)
		})
		require.ErrorIs(t, err, test.want, name)
		require.Zero(t, page, name)
	}
	_, err = f.step("replay", running, func(r *storagev1.TeammateTurnRequest) { r.PageSize = 1 })
	require.ErrorIs(t, err, store.ErrValidation)

	f.mustHistory(running, "", 0)
	require.Equal(t, running, f.mustStep("inspect", running, nil))
	require.Zero(t, f.count("operation_receipts")+f.count("sessions")+f.count("session_messages"))

	started := f.now
	f.now = started.Add(teammateTestLease)
	_, err = f.history(running, "", 0)
	require.ErrorIs(t, err, store.ErrConflict)
	f.now = started
	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "answer" })
	_, err = f.history(staged, "", 0)
	require.ErrorIs(t, err, store.ErrConflict)
}

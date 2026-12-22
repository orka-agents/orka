package sqlite

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const teammateTestLease = 20 * time.Minute

type teammateFixture struct {
	t     *testing.T
	s     *Store
	scope storagev1.TeammateScope
	now   time.Time
}

func newTeammateFixture(t *testing.T) *teammateFixture {
	t.Helper()
	f := &teammateFixture{
		t: t, s: setupTestStore(t), now: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		scope: storagev1.TeammateScope{
			Namespace: "ns", UID: "teammate-1", Issuer: "https://login.example.org", Subject: "4127", Fence: testWriteFence,
		},
	}
	for _, statement := range teammateSchemaStatements() {
		_, err := f.s.db.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	f.s.clock = func() time.Time { return f.now }
	advanceTestEpoch(t, f.s, testWriteFence)
	return f
}

func newHeldTeammate(t *testing.T, limits storagev1.TeammateClaimRequest) *teammateFixture {
	t.Helper()
	f := newTeammateFixture(t)
	limits.AgentUID, limits.ServiceAccountUID = "agent-1", "account-1"
	claim, err := f.claim("reserve", limits)
	require.NoError(t, err)
	require.Equal(t, "Pending", claim.State)
	f.scope.Generation = claim.Generation
	claim, err = f.claim("activate", limits)
	require.NoError(t, err)
	require.Equal(t, "Held", claim.State)
	return f
}

func (f *teammateFixture) claim(action string, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	request.TeammateScope, request.Action = f.scope, action
	return f.s.ReconcileTeammateClaim(f.t.Context(), request)
}

func (f *teammateFixture) mustClaim(action string) storagev1.TeammateClaim {
	f.t.Helper()
	claim, err := f.claim(action, storagev1.TeammateClaimRequest{})
	require.NoError(f.t, err, action)
	return claim
}

func (f *teammateFixture) send(key, text string) (storagev1.TeammateReceipt, error) {
	return f.s.AdmitTeammateInput(f.t.Context(), storagev1.TeammateInput{TeammateScope: f.scope, Kind: "message", Key: key, Text: text})
}

func (f *teammateFixture) mustSend(key, text string) storagev1.TeammateReceipt {
	f.t.Helper()
	receipt, err := f.send(key, text)
	require.NoError(f.t, err)
	return receipt
}

func (f *teammateFixture) wake(at time.Time) (storagev1.TeammateReceipt, error) {
	return f.s.AdmitTeammateInput(f.t.Context(), storagev1.TeammateInput{TeammateScope: f.scope, Kind: "wake", ScheduledAt: at})
}

func (f *teammateFixture) mustWake(at time.Time) storagev1.TeammateReceipt {
	f.t.Helper()
	receipt, err := f.wake(at)
	require.NoError(f.t, err)
	return receipt
}

func (f *teammateFixture) list(after string, limit int) (storagev1.TeammatePage, error) {
	return f.s.ListTeammateMessages(f.t.Context(), storagev1.TeammatePageRequest{TeammateScope: f.scope, After: after, Limit: limit})
}

func (f *teammateFixture) step(action string, turn storagev1.TeammateTurn, change func(*storagev1.TeammateTurnRequest)) (storagev1.TeammateTurn, error) {
	request := storagev1.TeammateTurnRequest{
		TeammateScope: f.scope, Action: action, EntryID: turn.EntryID, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
	if change != nil {
		change(&request)
	}
	return f.s.AdvanceTeammateTurn(f.t.Context(), request)
}

func (f *teammateFixture) mustStep(action string, turn storagev1.TeammateTurn, change func(*storagev1.TeammateTurnRequest)) storagev1.TeammateTurn {
	f.t.Helper()
	next, err := f.step(action, turn, change)
	require.NoError(f.t, err, action)
	return next
}

func (f *teammateFixture) claimTurn() (storagev1.TeammateTurn, error) {
	return f.step("claim", storagev1.TeammateTurn{}, func(r *storagev1.TeammateTurnRequest) {
		r.LeaseDuration, r.CharterDigest = teammateTestLease, controlTestDigest("charter")
	})
}

func (f *teammateFixture) mustBind() storagev1.TeammateTurn {
	f.t.Helper()
	turn, err := f.claimTurn()
	require.NoError(f.t, err)
	return f.mustStep("bind", turn, func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task-" + turn.EntryID })
}

func beginTeammateTest(r *storagev1.TeammateTurnRequest) {
	r.AttemptID = "attempt-" + r.EntryID
	r.CharterDigest = controlTestDigest("charter")
	r.SoulDigest = controlTestDigest("soul")
}

func (f *teammateFixture) mustBegin() storagev1.TeammateTurn {
	f.t.Helper()
	return f.mustStep("begin", f.mustBind(), beginTeammateTest)
}

func (f *teammateFixture) mustStage(reply string) storagev1.TeammateTurn {
	f.t.Helper()
	return f.mustStep("stage", f.mustBegin(), func(r *storagev1.TeammateTurnRequest) { r.Reply = reply })
}

func finishTeammateTest(outcome string) func(*storagev1.TeammateTurnRequest) {
	return func(r *storagev1.TeammateTurnRequest) { r.Outcome = outcome }
}

func (f *teammateFixture) mustAnswer(reply string) storagev1.TeammateTurn {
	f.t.Helper()
	return f.mustStep("finish", f.mustStage(reply), finishTeammateTest("Succeeded"))
}

func (f *teammateFixture) count(table string) int {
	f.t.Helper()
	var count int
	require.NoError(f.t, f.s.db.QueryRowContext(f.t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
	return count
}

func teammateTexts(messages []storagev1.TeammateMessage) []string {
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		texts = append(texts, message.Text)
	}
	return texts
}

func TestTeammateClaimsReserveEachResourceOnce(t *testing.T) {
	t.Parallel()
	for name, resources := range map[string][2]string{
		"shared agent":   {"agent-1", "account-2"},
		"shared account": {"agent-2", "account-1"},
		"shared pair":    {"agent-1", "account-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateFixture(t)
			errs := make([]error, 2)
			var group sync.WaitGroup
			for i, pair := range [][2]string{{"agent-1", "account-1"}, resources} {
				group.Go(func() {
					scope := f.scope
					scope.UID = fmt.Sprintf("teammate-%d", i+1)
					_, errs[i] = f.s.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
						TeammateScope: scope, Action: "reserve", AgentUID: pair[0], ServiceAccountUID: pair[1],
					})
				})
			}
			group.Wait()
			if errs[0] == nil {
				require.ErrorIs(t, errs[1], store.ErrConflict)
			} else {
				require.ErrorIs(t, errs[0], store.ErrConflict)
				require.NoError(t, errs[1])
			}
			require.Equal(t, 1, f.count("teammate_claims"))
		})
	}
}

func TestTeammateClaimRecoversAndRefusesStaleRelease(t *testing.T) {
	t.Parallel()
	f := newTeammateFixture(t)
	_, err := f.claim("inspect", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotFound)
	resources := storagev1.TeammateClaimRequest{AgentUID: "agent-1", ServiceAccountUID: "account-1"}
	first, err := f.claim("reserve", resources)
	require.NoError(t, err)
	recovered, err := f.claim("reserve", resources)
	require.NoError(t, err)
	require.Equal(t, first, recovered)

	stranger := f.scope
	stranger.Subject = "other"
	_, err = f.s.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: stranger, Action: "reserve", AgentUID: "agent-1", ServiceAccountUID: "account-1",
	})
	require.ErrorIs(t, err, store.ErrConflict)

	f.scope.Generation = first.Generation
	_, err = f.send("early", "not yet")
	require.ErrorIs(t, err, store.ErrNotReady)
	_, err = f.claim("activate", storagev1.TeammateClaimRequest{AgentUID: "replacement", ServiceAccountUID: "account-1"})
	require.ErrorIs(t, err, store.ErrConflict)
	f.mustClaim("releasePending")
	f.mustClaim("releasePending")

	stale := f.scope
	f.scope.Generation = 0
	second, err := f.claim("reserve", resources)
	require.NoError(t, err)
	require.Greater(t, second.Generation, first.Generation)
	f.scope = stale
	_, err = f.claim("releasePending", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrConflict)
	require.Equal(t, second.Generation, f.mustClaim("inspect").Generation)
}

func TestTeammateFirstSendRacesWake(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	var group sync.WaitGroup
	var sendErr, wakeErr error
	group.Go(func() { _, sendErr = f.send("first", "question") })
	group.Go(func() { _, wakeErr = f.wake(f.now) })
	group.Wait()
	require.NoError(t, sendErr)
	require.NoError(t, wakeErr)
	claim := f.mustClaim("inspect")
	require.Equal(t, int64(1), claim.Epoch)
	require.Equal(t, int64(2), claim.Queued)
	require.Equal(t, 1, f.count("teammate_epochs"))

	turn, err := f.claimTurn()
	require.NoError(t, err)
	again, err := f.claimTurn()
	require.NoError(t, err)
	require.Equal(t, turn, again)
	require.Equal(t, turn.EntryID, f.mustClaim("inspect").ActiveEntryID)
}

func TestTeammateReplayExcludesLaterInputs(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustWake(f.now)
	bound := f.mustBind()
	followUp := f.mustSend("follow-up", "which failures are new?")
	running := f.mustStep("begin", bound, beginTeammateTest)
	replay := f.mustStep("replay", running, nil)
	require.Equal(t, []string{teammateDefaultWakeText}, teammateTexts(replay.Messages))

	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "the report" })
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.NotContains(t, teammateTexts(page.Messages), "the report")
	require.Empty(t, staged.Messages)
	_, err = f.step("stage", staged, func(r *storagev1.TeammateTurnRequest) { r.Reply = "another report" })
	require.ErrorIs(t, err, store.ErrConflict)
	require.NotContains(t, err.Error(), "report")

	done := f.mustStep("finish", staged, finishTeammateTest("Succeeded"))
	require.Equal(t, done, f.mustStep("finish", staged, finishTeammateTest("Succeeded")))
	_, err = f.step("finish", staged, finishTeammateTest("Failed"))
	require.ErrorIs(t, err, store.ErrConflict)

	next := f.mustBegin()
	require.Equal(t, followUp.EntryID, next.EntryID)
	replay = f.mustStep("replay", next, nil)
	require.Equal(t, []string{teammateDefaultWakeText, "the report", "which failures are new?"}, teammateTexts(replay.Messages))
	require.Zero(t, f.count("sessions")+f.count("session_messages")+f.count("operation_receipts"))
}

func TestTeammateAdmissionIsIdempotentAndBounded(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{HourlyLimit: 2})
	limit := teammateWindowBytes - teammateMessageHeaderBytes
	exact := strings.Repeat("é", limit/2)
	_, err := f.send("large", exact+"x")
	require.ErrorIs(t, err, storagev1.ErrTeammateInputTooLarge)
	require.Zero(t, f.count("teammate_receipts")+f.count("teammate_conversations"))

	receipt := f.mustSend("large", exact)
	require.Equal(t, receipt, f.mustSend("large", exact))
	_, err = f.send("large", "private text")
	require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)
	require.NotContains(t, err.Error(), "private text")
	f.mustSend("second", "two")
	_, err = f.send("third", "three")
	require.ErrorIs(t, err, store.ErrCapacity)
	require.Equal(t, receipt, f.mustSend("large", exact))
	require.Equal(t, 2, f.count("teammate_entries"))
	f.now = f.now.Add(time.Hour + time.Second)
	f.mustSend("third", "three")

	intruder := f.scope
	intruder.Issuer = "https://elsewhere.example.org"
	_, err = f.s.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{TeammateScope: intruder})
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.s.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{TeammateScope: intruder, Kind: "message", Key: "k", Text: "t"})
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestTeammateWakesAreBounded(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{WakeHourlyLimit: 2, WakeDailyLimit: 3})
	first := f.now
	accepted := f.mustWake(first)
	require.Equal(t, "Queued", accepted.State)
	require.Equal(t, accepted, f.mustWake(first))
	require.Equal(t, "SkippedMissed", f.mustWake(first.Add(-time.Minute)).State)
	f.now = first.Add(time.Minute)
	waiting := f.mustWake(f.now)
	require.Equal(t, storagev1.TeammateReceipt{State: "SkippedWaiting"}, waiting)
	require.Equal(t, waiting, f.mustWake(f.now))
	f.mustAnswer("one")
	f.now = first.Add(2 * time.Minute)
	require.Equal(t, "Queued", f.mustWake(f.now).State)
	f.mustAnswer("two")
	f.now = first.Add(3 * time.Minute)
	require.Equal(t, "SkippedHourlyLimit", f.mustWake(f.now).State)
	f.now = first.Add(2 * time.Hour)
	require.Equal(t, "Queued", f.mustWake(f.now).State)
	f.mustAnswer("three")
	f.now = first.Add(4 * time.Hour)
	require.Equal(t, "SkippedDailyLimit", f.mustWake(f.now).State)
	_, err := f.wake(f.now.Add(time.Hour))
	require.ErrorIs(t, err, store.ErrValidation)
}

func TestTeammateSuspendDiscardsStagedAndQueuedWork(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("active", "active question")
	staged := f.mustStage("late answer")
	f.mustSend("waiting", "waiting question")
	f.mustWake(f.now)

	suspended := f.mustClaim("suspend")
	require.Equal(t, "Suspended", suspended.State)
	require.Equal(t, staged.EntryID, suspended.ActiveEntryID)
	require.Zero(t, suspended.Queued)
	require.Greater(t, suspended.StopGeneration, staged.StopGeneration)
	require.Equal(t, suspended, f.mustClaim("suspend"))
	require.Zero(t, f.count("teammate_stages"))
	require.Equal(t, "Suspended", f.mustSend("waiting", "waiting question").State)
	require.Equal(t, "Suspended", f.mustSend("new", "sent while suspended").State)
	require.Equal(t, "SkippedSuspended", f.mustWake(f.now.Add(time.Second)).State)

	_, err := f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.claim("resume", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)
	f.mustStep("finish", staged, finishTeammateTest("Cancelled"))
	require.Equal(t, "Held", f.mustClaim("resume").State)
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)

	f.mustSend("fresh", "fresh question")
	replay := f.mustStep("replay", f.mustBegin(), nil)
	require.Equal(t, []string{"fresh question"}, teammateTexts(replay.Messages))
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.NotContains(t, teammateTexts(page.Messages), "late answer")
}

func TestTeammateCompletionBeforeSuspendKeepsItsAnswer(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question")
	f.mustAnswer("answer")
	f.mustClaim("suspend")
	require.Equal(t, "Succeeded", f.mustSend("one", "question").State)
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"question", "answer"}, teammateTexts(page.Messages))
}

func TestTeammateRotationRetainsReceiptsAndExpiresCursors(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 1})
	first := f.mustSend("one", "question one")
	page, err := f.list("", 0)
	require.NoError(t, err)
	cursor := page.Messages[0].ID
	waiting := f.mustSend("two", "question two")
	require.Equal(t, int64(1), f.mustAnswer("answer one").Epoch)

	bound := f.mustBind()
	require.Equal(t, waiting.EntryID, bound.EntryID)
	require.Equal(t, int64(2), bound.Epoch)
	replay := f.mustStep("replay", bound, nil)
	require.Len(t, replay.Messages, 2)
	require.Equal(t, "journal", replay.Messages[0].Kind)
	require.Contains(t, replay.Messages[0].Text, first.EntryID)
	require.NotContains(t, replay.Messages[0].Text, "question")
	require.Equal(t, "question two", replay.Messages[1].Text)
	running := f.mustStep("begin", bound, beginTeammateTest)
	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "answer two" })
	f.mustStep("finish", staged, finishTeammateTest("Succeeded"))
	_, err = f.list(cursor, 0)
	require.NoError(t, err)

	f.mustSend("three", "question three")
	require.Equal(t, int64(3), f.mustAnswer("answer three").Epoch)
	_, err = f.list(cursor, 0)
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
	page, err = f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"question two", "answer one", "answer two", "question three", "answer three"}, teammateTexts(page.Messages))
	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: "Succeeded"}, f.mustSend("one", "question one"))
	_, err = f.send("one", "changed")
	require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)
}

func TestTeammateReplayKeepsNewestCompleteTurnsThatFit(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	large := strings.Repeat("x", 50*1024)
	for i := range 3 {
		f.mustSend(fmt.Sprintf("key-%d", i), fmt.Sprintf("%d", i)+large)
		f.mustAnswer(fmt.Sprintf("answer %d", i))
	}
	f.mustSend("current", "current")
	replay := f.mustStep("replay", f.mustBegin(), nil)
	require.Len(t, replay.Messages, 5)
	require.Equal(t, "answer 1", replay.Messages[1].Text)
	require.Equal(t, "answer 2", replay.Messages[3].Text)
	require.Equal(t, "current", replay.Messages[4].Text)
}

func TestTeammateAdoptionFencesTheStaleClaimant(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question")
	staged := f.mustStage("answer")
	lease := func(r *storagev1.TeammateTurnRequest) { r.LeaseDuration = teammateTestLease }
	_, err := f.step("adopt", staged, lease)
	require.ErrorIs(t, err, store.ErrConflict)
	f.now = f.now.Add(teammateTestLease)
	_, err = f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)

	successor := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 2, HolderID: "successor"}
	advanceTestEpoch(t, f.s, successor)
	_, err = f.step("adopt", staged, lease)
	require.ErrorIs(t, err, store.ErrFenced)
	f.scope.Fence = successor
	_, err = f.step("adopt", staged, func(r *storagev1.TeammateTurnRequest) {
		lease(r)
		r.AttemptID = "another attempt"
	})
	require.ErrorIs(t, err, store.ErrConflict)
	adopted := f.mustStep("adopt", staged, lease)
	require.Equal(t, "Staged", adopted.State)
	require.Equal(t, staged.TaskName, adopted.TaskName)
	require.Equal(t, staged.AttemptID, adopted.AttemptID)
	_, err = f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)
	f.mustStep("finish", adopted, finishTeammateTest("Succeeded"))
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"question", "answer"}, teammateTexts(page.Messages))
}

func TestTeammateTurnRequiresExactProvenance(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question")
	bound := f.mustBind()
	for name, change := range map[string]func(*storagev1.TeammateTurnRequest){
		"task":             func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "replacement" },
		"claim generation": func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration++ },
		"stop generation":  func(r *storagev1.TeammateTurnRequest) { r.StopGeneration++ },
		"epoch":            func(r *storagev1.TeammateTurnRequest) { r.Epoch++ },
		"resource claim":   func(r *storagev1.TeammateTurnRequest) { r.Generation++ },
		"owner":            func(r *storagev1.TeammateTurnRequest) { r.Subject = "other" },
	} {
		for _, action := range []string{"bind", "begin", "replay"} {
			_, err := f.step(action, bound, func(r *storagev1.TeammateTurnRequest) {
				if action == "begin" {
					beginTeammateTest(r)
				}
				change(r)
			})
			require.ErrorIs(t, err, store.ErrConflict, "%s %s", action, name)
		}
	}
	running := f.mustStep("begin", bound, beginTeammateTest)
	require.Equal(t, running, f.mustStep("begin", running, beginTeammateTest))
	_, err := f.step("begin", running, func(r *storagev1.TeammateTurnRequest) {
		beginTeammateTest(r)
		r.AttemptID = "second attempt"
	})
	require.ErrorIs(t, err, store.ErrConflict)
	inspected := f.mustStep("inspect", storagev1.TeammateTurn{}, nil)
	require.Equal(t, running, inspected)
	require.Empty(t, inspected.Messages)
}

func TestTeammateEpochPinsSoulIncludingAbsence(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	absent := func(r *storagev1.TeammateTurnRequest) {
		beginTeammateTest(r)
		r.SoulDigest = ""
	}
	f.mustSend("one", "question")
	running := f.mustStep("begin", f.mustBind(), absent)
	f.mustStep("finish", running, finishTeammateTest("Interrupted"))
	f.mustSend("two", "question")
	bound := f.mustBind()
	_, err := f.step("begin", bound, beginTeammateTest)
	require.ErrorIs(t, err, store.ErrSessionConfigurationMismatch)
	_, err = f.step("begin", bound, func(r *storagev1.TeammateTurnRequest) {
		absent(r)
		r.CharterDigest = controlTestDigest("changed")
	})
	require.ErrorIs(t, err, store.ErrSessionConfigurationMismatch)
	f.mustStep("begin", bound, absent)
}

func TestTeammateClaimRotatesChangedSoulAndPinsOnBegin(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	soul, edited, removed := controlTestDigest("soul"), controlTestDigest("edited"), controlTestDigest("")
	claim := func(digest string) (storagev1.TeammateTurn, error) {
		return f.step("claim", storagev1.TeammateTurn{}, func(r *storagev1.TeammateTurnRequest) {
			r.LeaseDuration, r.CharterDigest, r.SoulDigest = teammateTestLease, controlTestDigest("charter"), digest
		})
	}
	var previous int64
	for i, turn := range []struct {
		claimed, begun string
		epoch          int64
	}{
		{claimed: soul, begun: soul, epoch: 1},
		{claimed: "", begun: soul, epoch: 1},
		{claimed: edited, begun: edited, epoch: 2},
		{claimed: edited, begun: edited, epoch: 2},
		{claimed: removed, begun: removed, epoch: 3},
		{claimed: soul, begun: edited, epoch: 4},
		{claimed: edited, begun: edited, epoch: 4},
	} {
		receipt := f.mustSend(fmt.Sprintf("key-%d", i), "question")
		_, err := claim("not a digest")
		require.ErrorIs(t, err, store.ErrValidation)
		waiting := f.mustClaim("inspect")
		require.Equal(t, int64(1), waiting.Queued)
		require.Empty(t, waiting.ActiveEntryID)

		claimed, err := claim(turn.claimed)
		require.NoError(t, err)
		require.Equal(t, receipt.EntryID, claimed.EntryID)
		require.Equal(t, turn.epoch, claimed.Epoch, "turn %d", i)
		require.Empty(t, claimed.SoulDigest)
		var pinned bool
		require.NoError(t, f.s.db.QueryRowContext(t.Context(),
			`SELECT soul_pinned FROM teammate_epochs WHERE epoch = ?`, claimed.Epoch).Scan(&pinned))
		require.Equal(t, claimed.Epoch == previous, pinned, "turn %d", i)
		previous = claimed.Epoch

		bound := f.mustStep("bind", claimed, func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task-" + claimed.EntryID })
		running := f.mustStep("begin", bound, func(r *storagev1.TeammateTurnRequest) {
			beginTeammateTest(r)
			r.SoulDigest = turn.begun
		})
		require.Equal(t, turn.begun, running.SoulDigest)
		f.mustStep("finish", running, finishTeammateTest("Interrupted"))
	}
}

func TestTeammatePagesInAppendOrder(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.NotNil(t, page.Messages)
	require.Empty(t, page.Messages)
	for i := range 5 {
		f.mustSend(fmt.Sprintf("key-%d", i), fmt.Sprintf("message %d", i))
	}
	var texts []string
	after := ""
	for {
		page, err := f.list(after, 2)
		require.NoError(t, err)
		texts = append(texts, teammateTexts(page.Messages)...)
		if after = page.Next; after == "" {
			break
		}
	}
	require.Equal(t, []string{"message 0", "message 1", "message 2", "message 3", "message 4"}, texts)
	_, err = f.list("unknown", 2)
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
	_, err = f.list("", teammateMaxPageMessages+1)
	require.ErrorIs(t, err, store.ErrValidation)
}

func TestTeammateRetirementPurgesBeforeRelease(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustSend("one", "question")
	f.mustAnswer("answer")
	f.mustSend("two", "active")
	staged := f.mustStage("unpublished")
	f.mustSend("three", "waiting")

	_, err := f.claim("purge", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrConflict)
	require.Equal(t, "Retiring", f.mustClaim("retire").State)
	f.mustClaim("retire")
	_, err = f.list("", 0)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.send("four", "closed")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.claim("resume", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.claim("purge", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)
	_, err = f.claim("release", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)

	f.mustStep("finish", staged, finishTeammateTest("Cancelled"))
	f.mustClaim("purge")
	f.mustClaim("purge")
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}
	_, err = f.step("finish", staged, finishTeammateTest("Cancelled"))
	require.ErrorIs(t, err, store.ErrNotFound)
	f.mustClaim("release")
	f.mustClaim("release")
	require.Zero(t, f.count("teammate_claims"))

	old := f.scope
	f.scope.UID, f.scope.Generation = "teammate-2", 0
	replacement, err := f.claim("reserve", storagev1.TeammateClaimRequest{AgentUID: "agent-1", ServiceAccountUID: "account-1"})
	require.NoError(t, err)
	require.Greater(t, replacement.Generation, old.Generation)
	f.scope = old
	f.mustClaim("release")
	f.scope.UID = "teammate-2"
	require.Equal(t, replacement, f.mustClaim("inspect"))
}

func TestTeammateWritesRequireTheCurrentController(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	advanceTestEpoch(t, f.s, store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 2, HolderID: "successor"})
	_, err := f.send("one", "question")
	require.ErrorIs(t, err, store.ErrFenced)
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrFenced)
	_, err = f.claim("suspend", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrFenced)
	require.Equal(t, "Held", f.mustClaim("inspect").State)
	_, err = f.list("", 0)
	require.NoError(t, err)
}

func TestTeammateExplicitZeroRetention(t *testing.T) {
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochsSet: true})
	f.mustSend("one", "first question")
	f.mustAnswer("first answer")
	f.mustSend("two", "next question")
	f.mustAnswer("next answer")
	page, err := f.list("", 0)
	require.NoError(t, err)
	for _, msg := range page.Messages {
		require.NotContains(t, msg.Text, "first")
	}
	require.NotEmpty(t, page.Messages)
}

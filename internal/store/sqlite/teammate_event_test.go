package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const (
	teammateEventSource = "ci.example.org"
	teammateEventType   = "deployment.finished"
	teammateEventRule   = "deployments"
)

func teammateEventText(rule string) string {
	return fmt.Sprintf("Event subscription %q fired. Follow your charter.", rule)
}

func (f *teammateFixture) eventInput(id, rule string) storagev1.TeammateInput {
	return storagev1.TeammateInput{
		TeammateScope: f.scope, Kind: "event",
		EventActiveUntil: f.now.Add(time.Hour), Text: teammateEventText(rule),
		Key: store.CanonicalControlID("teammate-event", teammateEventSource, teammateEventType, id),
	}
}

func (f *teammateFixture) event(id string) (storagev1.TeammateReceipt, error) {
	return f.s.AdmitTeammateInput(f.t.Context(), f.eventInput(id, teammateEventRule))
}

func (f *teammateFixture) mustEvent(id string) storagev1.TeammateReceipt {
	f.t.Helper()
	receipt, err := f.event(id)
	require.NoError(f.t, err)
	require.NotEmpty(f.t, receipt.EntryID)
	return receipt
}

func (f *teammateFixture) requireEventRefused(id string, want error) {
	f.t.Helper()
	before := f.privateRecords()
	watermark := f.wakeWatermark()
	receipt, err := f.event(id)
	require.ErrorIs(f.t, err, want)
	require.Empty(f.t, receipt)
	require.Equal(f.t, before, f.privateRecords())
	require.Equal(f.t, watermark, f.wakeWatermark())
}

func (f *teammateFixture) wakeWatermark() int64 {
	f.t.Helper()
	var watermark int64
	require.NoError(f.t, f.s.db.QueryRowContext(f.t.Context(),
		`SELECT last_wake_at_ns FROM teammate_claims WHERE namespace = ? AND teammate_uid = ?`,
		f.scope.Namespace, f.scope.UID).Scan(&watermark))
	return watermark
}

func TestTeammateEventExpiryAtAdmission(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	before := f.privateRecords()
	input := f.eventInput("delayed", teammateEventRule)
	f.now = input.EventActiveUntil
	for _, expiry := range []time.Time{f.now, f.now.Add(-time.Nanosecond), {}} {
		input.EventActiveUntil = expiry
		receipt, err := f.s.AdmitTeammateInput(t.Context(), input)
		require.Error(t, err)
		require.Empty(t, receipt)
		require.Equal(t, before, f.privateRecords())
	}
	f.mustEvent("delayed")
}

func TestTeammateEventIsAdmittedOnceAsAPrivateWake(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	first := f.mustEvent("run-81723")
	require.Equal(t, "Queued", first.State)
	require.Equal(t, []teammateProvenance{{kind: "event", method: "controller", channel: "event"}}, f.provenance())
	for _, table := range []string{"teammate_entries", "teammate_receipts"} {
		var kind string
		require.NoError(t, f.s.db.QueryRowContext(t.Context(), `SELECT kind FROM `+table).Scan(&kind))
		require.Equal(t, "wake", kind, table)
	}

	before := f.privateRecords()
	f.now = f.now.Add(time.Minute)
	require.Equal(t, first, f.mustEvent("run-81723"))
	_, err := f.s.AdmitTeammateInput(t.Context(), f.eventInput("run-81723", "renamed"))
	require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)
	require.NotContains(t, err.Error(), "renamed")
	require.Equal(t, before, f.privateRecords())
	for table, records := range before {
		for _, private := range []string{teammateEventSource, teammateEventType, "run-81723", f.eventInput("run-81723", "").Key} {
			require.NotContains(t, records, private, table)
		}
	}

	require.Equal(t, first.EntryID, f.mustAnswer("the deployment is healthy").EntryID)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: "Succeeded"}, f.mustEvent("run-81723"))
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Zero(t, f.count("sessions")+f.count("session_messages")+f.count("operation_receipts"))
}

func TestTeammateEventKeysAreSeparateFromOwnerAndScheduleKeys(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	input := f.eventInput("one", teammateEventRule)
	input.Key = f.now.UTC().Format(time.RFC3339Nano)
	admitted, err := f.s.AdmitTeammateInput(t.Context(), input)
	require.NoError(t, err)
	f.mustAnswer("event answer")
	sent := f.mustSend(input.Key, input.Text)
	woken := f.mustWake(f.now)
	require.Equal(t, "Queued", sent.State)
	require.Equal(t, "Queued", woken.State)
	require.NotEqual(t, admitted.EntryID, sent.EntryID)
	require.NotEqual(t, admitted.EntryID, woken.EntryID)
	require.NotEqual(t, sent.EntryID, woken.EntryID)

	var requests int
	require.NoError(t, f.s.db.QueryRowContext(t.Context(),
		`SELECT COUNT(DISTINCT request_digest) FROM teammate_receipts`).Scan(&requests))
	require.Equal(t, 3, requests)
}

func TestTeammateEventsNeverMoveTheScheduleClock(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustEvent("one")
	require.Zero(t, f.wakeWatermark())
	f.mustAnswer("event answer")

	nominal := f.now.Add(-time.Minute)
	require.Equal(t, "Queued", f.mustWake(nominal).State)
	require.Equal(t, nominal.UnixNano(), f.wakeWatermark())
	f.mustAnswer("schedule answer")

	f.now = f.now.Add(time.Hour)
	require.Equal(t, "Queued", f.mustEvent("two").State)
	require.Equal(t, nominal.UnixNano(), f.wakeWatermark())
	f.mustAnswer("event answer")
	require.Equal(t, "SkippedMissed", f.mustWake(nominal.Add(-time.Minute)).State)
	require.Equal(t, "Queued", f.mustWake(nominal.Add(time.Minute)).State)
}

func TestTeammateEventsShareWakeLimitsAndTheWaitingSlot(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{HourlyLimit: 1, WakeHourlyLimit: 2, WakeDailyLimit: 3})
	start := f.now
	f.mustEvent("one")
	f.requireEventRefused("two", store.ErrCapacity)
	require.Equal(t, "SkippedWaiting", f.mustWake(f.now).State)
	f.mustAnswer("answer one")

	f.now = start.Add(time.Minute)
	require.Equal(t, "Queued", f.mustEvent("two").State)
	f.mustAnswer("answer two")
	f.requireEventRefused("three", store.ErrCapacity)
	require.Equal(t, "SkippedHourlyLimit", f.mustWake(f.now).State)
	require.Equal(t, "Queued", f.mustSend("owner", "question").State)
	f.mustAnswer("owner answer")

	f.now = start.Add(2 * time.Hour)
	require.Equal(t, "Queued", f.mustWake(f.now).State)
	f.requireEventRefused("three", store.ErrCapacity)
	f.mustAnswer("schedule answer")
	f.now = start.Add(4 * time.Hour)
	f.requireEventRefused("three", store.ErrCapacity)
	require.Equal(t, "SkippedDailyLimit", f.mustWake(f.now).State)
	require.Equal(t, "Succeeded", f.mustEvent("two").State)

	f.now = start.Add(25 * time.Hour)
	require.Equal(t, "Queued", f.mustEvent("three").State)
}

func TestTeammateEventWaitsBehindARunningTurn(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustEvent("one")
	running := f.mustBegin()
	waiting := f.mustEvent("two")
	require.Equal(t, "Queued", waiting.State)
	f.requireEventRefused("three", store.ErrCapacity)
	require.Len(t, f.mustStep("replay", running, nil).Messages, 1)
	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "answer one" })
	f.mustStep("finish", staged, finishTeammateTest("Succeeded"))
	require.Equal(t, waiting.EntryID, f.mustBegin().EntryID)
}

func TestTeammateSuspensionRefusesEventsWithoutAReceipt(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	queued := f.mustEvent("queued")
	f.mustClaim("suspend")
	cancelled := storagev1.TeammateReceipt{EntryID: queued.EntryID, State: "Cancelled"}
	require.Equal(t, cancelled, f.mustEvent("queued"))
	require.Equal(t, []teammateProvenance{{kind: "event", method: "controller", channel: "event"}}, f.provenance())
	f.requireEventRefused("new", store.ErrConflict)
	_, err := f.s.AdmitTeammateInput(t.Context(), f.eventInput("queued", "renamed"))
	require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)

	f.now = f.now.Add(time.Minute)
	f.mustClaim("resume")
	require.Equal(t, cancelled, f.mustEvent("queued"))
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)
	retried := f.mustEvent("new")
	require.Equal(t, "Queued", retried.State)
	require.Equal(t, retried.EntryID, f.mustAnswer("answer").EntryID)
}

func TestTeammateEventReplaysAsAnEvent(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustEvent("run-81723")
	running := f.mustBegin()
	replay := f.mustStep("replay", running, nil)
	require.Len(t, replay.Messages, 1)
	require.Equal(t, "event", replay.Messages[0].Kind)
	require.Equal(t, "user", replay.Messages[0].Role)
	require.Equal(t, teammateEventText(teammateEventRule), replay.Messages[0].Text)
	staged := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "the report" })
	f.mustStep("finish", staged, finishTeammateTest("Succeeded"))

	f.mustSend("follow-up", "what changed?")
	next := f.mustBegin()
	page, err := f.list("", 0)
	require.NoError(t, err)
	for name, messages := range map[string][]storagev1.TeammateMessage{
		"replay":  f.mustStep("replay", next, nil).Messages,
		"history": f.mustHistory(next, "", 0).Messages,
		"page":    page.Messages,
	} {
		require.Equal(t, []string{teammateEventText(teammateEventRule), "the report", "what changed?"}, teammateTexts(messages), name)
		require.Equal(t, "event", messages[0].Kind, name)
		encoded, err := json.Marshal(messages)
		require.NoError(t, err)
		for _, private := range []string{teammateEventSource, teammateEventType, "run-81723", "teammate-event", `"controller"`} {
			require.NotContains(t, string(encoded), private, name)
		}
	}
}

func TestTeammateEventRequiresAValidInputAndCurrentClaim(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	for name, test := range map[string]struct {
		change func(*storagev1.TeammateInput)
		want   error
	}{
		"missing key":      {func(i *storagev1.TeammateInput) { i.Key = "" }, store.ErrValidation},
		"control key":      {func(i *storagev1.TeammateInput) { i.Key = "one\ntwo" }, store.ErrValidation},
		"missing text":     {func(i *storagev1.TeammateInput) { i.Text = " \n" }, store.ErrValidation},
		"invalid text":     {func(i *storagev1.TeammateInput) { i.Text = "\xff" }, store.ErrValidation},
		"schedule time":    {func(i *storagev1.TeammateInput) { i.ScheduledAt = f.now }, store.ErrValidation},
		"large text":       {func(i *storagev1.TeammateInput) { i.Text = strings.Repeat("x", teammateWindowBytes) }, storagev1.ErrTeammateInputTooLarge},
		"stale generation": {func(i *storagev1.TeammateInput) { i.Generation++ }, store.ErrConflict},
		"other owner":      {func(i *storagev1.TeammateInput) { i.Subject = "other" }, store.ErrConflict},
		"other teammate":   {func(i *storagev1.TeammateInput) { i.UID = "teammate-2" }, store.ErrNotFound},
		"stale controller": {func(i *storagev1.TeammateInput) { i.Fence.Epoch++ }, store.ErrFenced},
	} {
		input := f.eventInput("one", teammateEventRule)
		test.change(&input)
		_, err := f.s.AdmitTeammateInput(t.Context(), input)
		require.ErrorIs(t, err, test.want, name)
	}
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}
	f.mustClaim("retire")
	f.requireEventRefused("one", store.ErrNotFound)
}

func TestTeammateEventCommitsWithItsReceiptAcrossCrashes(t *testing.T) {
	t.Parallel()
	f := newTeammateOnDisk(t)
	f.holdAcrossCrashes("teammate-1")
	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.AdmitTeammateInput(ctx, f.eventInput("one", teammateEventRule))
		return err
	})
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}

	_, err := f.s.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_receipts BEFORE INSERT ON teammate_receipts
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	require.NoError(t, err)
	_, err = f.event("one")
	require.Error(t, err)
	_, err = f.s.db.ExecContext(t.Context(), `DROP TRIGGER refuse_receipts`)
	require.NoError(t, err)
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}

	input := f.eventInput("one", teammateEventRule)
	unacknowledged, err := f.s.AdmitTeammateInput(f.enveloped("AdmitTeammateInput", input), input)
	require.NoError(t, err)
	f.crash()
	require.Equal(t, unacknowledged, f.mustEvent("one"))
	require.Equal(t, 1, f.count("teammate_entries"))
	require.Equal(t, 1, f.count("teammate_receipts"))
	require.Equal(t, unacknowledged.EntryID, f.mustAnswer("answer").EntryID)
}

func TestTeammateConnectionsShareOneEventSlot(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		rival    func(*teammateFixture) (storagev1.TeammateReceipt, error)
		same     bool
		state    string
		want     error
		receipts int
	}{
		"same event": {
			rival: func(f *teammateFixture) (storagev1.TeammateReceipt, error) { return f.event("one") },
			same:  true, receipts: 1,
		},
		"changed event": {
			rival: func(f *teammateFixture) (storagev1.TeammateReceipt, error) {
				return f.s.AdmitTeammateInput(f.t.Context(), f.eventInput("one", "renamed"))
			},
			want: storagev1.ErrDuplicateMismatch, receipts: 1,
		},
		"another event": {
			rival: func(f *teammateFixture) (storagev1.TeammateReceipt, error) { return f.event("two") },
			want:  store.ErrCapacity, receipts: 1,
		},
		"scheduled wake": {
			rival: func(f *teammateFixture) (storagev1.TeammateReceipt, error) {
				return f.wake(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC))
			},
			state: "SkippedWaiting", receipts: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			peers := newTeammatePeers(t)
			var receipts [2]storagev1.TeammateReceipt
			errs := peers.contend(func(i int) error {
				var err error
				if i == 0 {
					receipts[i], err = peers[i].event("one")
				} else {
					receipts[i], err = test.rival(peers[i])
				}
				return err
			})
			require.NoError(t, errs[0])
			require.Equal(t, "Queued", receipts[0].State)
			require.ErrorIs(t, errs[1], test.want)
			if test.same {
				require.Equal(t, receipts[0], receipts[1])
			} else {
				require.Equal(t, storagev1.TeammateReceipt{State: test.state}, receipts[1])
			}
			for _, peer := range peers {
				require.Equal(t, 1, peer.count("teammate_entries"))
				require.Equal(t, 1, peer.count("teammate_messages"))
				require.Equal(t, test.receipts, peer.count("teammate_receipts"))
			}
		})
	}
}

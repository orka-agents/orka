package sqlite

import (
	"context"
	"fmt"
	"testing"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func (f *teammateFixture) privateRecords() map[string]string {
	f.t.Helper()
	records := map[string]string{}
	for _, table := range teammatePrivateTables {
		records[table] = f.dump(table)
	}
	return records
}

func TestTeammateSuspendedNoticesStayWithinRetention(t *testing.T) {
	t.Parallel()
	const sends = 12
	for _, retain := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("retain %d", retain), func(t *testing.T) {
			t.Parallel()
			f := newHeldTeammate(t, storagev1.TeammateClaimRequest{
				RotateAtMessages: 2, RetainEpochs: int64(retain), RetainEpochsSet: true,
			})
			f.mustClaim("suspend")
			question := func(i int) string { return fmt.Sprintf("question %d", i) }
			receipts := make([]storagev1.TeammateReceipt, 0, sends)
			for i := range sends {
				receipts = append(receipts, f.mustSend(fmt.Sprintf("key-%d", i), question(i)))
				require.Equal(t, "Suspended", receipts[i].State)
				var retained []string
				for kept := max(i-retain, 0); kept <= i; kept++ {
					retained = append(retained, question(kept), teammateNotices[teammateOutcomeSuspended])
				}
				require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
				require.Equal(t, len(retained)/2, f.count("teammate_epochs"))
				require.Equal(t, int64(i+1), f.mustClaim("inspect").Epoch)
			}

			before := f.privateRecords()
			for i, receipt := range receipts {
				require.Equal(t, receipt, f.mustSend(fmt.Sprintf("key-%d", i), question(i)))
			}
			_, err := f.send("key-0", "changed question")
			require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)
			require.Equal(t, before, f.privateRecords())
			require.Equal(t, sends, f.count("teammate_receipts"))

			f.mustClaim("resume")
			fresh := f.mustSend("fresh", "fresh question")
			require.Equal(t, fresh.EntryID, f.mustAnswer("fresh answer").EntryID)
		})
	}
}

func TestTeammateSuspendedRotationKeepsCharterAndContinuity(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		charter string
		epoch   int64
	}{
		"same charter":    {controlTestDigest("charter"), 2},
		"changed charter": {controlTestDigest("changed"), 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 4})
			answered := f.mustSend("answered", "earlier question")
			f.mustAnswer("earlier answer")
			f.mustClaim("suspend")
			f.mustSend("one", "suspended one")
			require.Equal(t, int64(1), f.mustClaim("inspect").Epoch)
			f.mustSend("two", "suspended two")
			require.Equal(t, int64(2), f.mustClaim("inspect").Epoch)
			var pinned string
			require.NoError(t, f.s.db.QueryRowContext(t.Context(),
				`SELECT charter_digest FROM teammate_epochs WHERE epoch = 2`).Scan(&pinned))
			require.Equal(t, controlTestDigest("charter"), pinned)

			f.mustClaim("resume")
			fresh := f.mustSend("fresh", "fresh question")
			claimed := f.mustStep("claim", storagev1.TeammateTurn{}, func(r *storagev1.TeammateTurnRequest) {
				r.LeaseDuration, r.CharterDigest = teammateTestLease, test.charter
			})
			require.Equal(t, fresh.EntryID, claimed.EntryID)
			require.Equal(t, test.epoch, claimed.Epoch)
			bound := f.mustStep("bind", claimed, func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task" })
			running := f.mustStep("begin", bound, func(r *storagev1.TeammateTurnRequest) {
				beginTeammateTest(r)
				r.CharterDigest = test.charter
			})
			replay := f.mustStep("replay", running, nil)
			require.Len(t, replay.Messages, 2)
			require.Equal(t, "journal", replay.Messages[0].Kind)
			require.Contains(t, replay.Messages[0].Text, answered.EntryID)
			require.Equal(t, "fresh question", replay.Messages[1].Text)
			history := f.mustHistory(running, "", 0)
			require.Equal(t, []string{"earlier question", "earlier answer", "fresh question"}, teammateTexts(history.Messages[1:]))
		})
	}
}

func TestTeammateSuspendedRotationWaitsForTheActiveTurn(t *testing.T) {
	t.Parallel()
	for state, start := range map[string]func(*teammateFixture) storagev1.TeammateTurn{
		"claimed": func(f *teammateFixture) storagev1.TeammateTurn {
			turn, err := f.claimTurn()
			require.NoError(f.t, err)
			return turn
		},
		"bound":   (*teammateFixture).mustBind,
		"running": (*teammateFixture).mustBegin,
		"staged":  func(f *teammateFixture) storagev1.TeammateTurn { return f.mustStage("unpublished answer") },
	} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochsSet: true})
			f.mustSend("answered", "earlier question")
			f.mustAnswer("earlier answer")
			f.mustSend("active", "active question")
			active := start(f)
			require.Equal(t, int64(2), active.Epoch)
			f.mustClaim("suspend")
			for i := range 3 {
				f.mustSend(fmt.Sprintf("key-%d", i), fmt.Sprintf("suspended %d", i))
				claim := f.mustClaim("inspect")
				require.Equal(t, active.Epoch, claim.Epoch)
				require.Equal(t, active.EntryID, claim.ActiveEntryID)
				require.Equal(t, "active question", f.mustListContiguous()[0].Text)
			}

			cancelled := f.mustStep("finish", active, finishTeammateTest("Cancelled"))
			f.mustSend("drained", "suspended after draining")
			require.Equal(t, int64(3), f.mustClaim("inspect").Epoch)
			require.Equal(t, []string{"suspended after draining", teammateNotices[teammateOutcomeSuspended]},
				teammateTexts(f.mustListContiguous()))
			require.Equal(t, cancelled, f.mustStep("finish", active, finishTeammateTest("Cancelled")))
		})
	}
}

func TestTeammateSuspendedRotationIsAtomicWithItsReceipt(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{HourlyLimit: 2, RotateAtMessages: 2, RetainEpochsSet: true})
	f.mustClaim("suspend")
	f.mustSend("one", "question one")
	before := f.privateRecords()

	_, err := f.s.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_receipts BEFORE INSERT ON teammate_receipts
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	require.NoError(t, err)
	_, err = f.send("two", "question two")
	require.Error(t, err)
	require.Equal(t, before, f.privateRecords())
	_, err = f.s.db.ExecContext(t.Context(), `DROP TRIGGER refuse_receipts`)
	require.NoError(t, err)

	f.mustSend("two", "question two")
	retained := []string{"question two", teammateNotices[teammateOutcomeSuspended]}
	require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
	before = f.privateRecords()
	_, err = f.send("three", "question three")
	require.ErrorIs(t, err, store.ErrCapacity)
	require.Equal(t, before, f.privateRecords())
}

func TestTeammateSuspendedPruningLeavesNoTextOnDisk(t *testing.T) {
	t.Parallel()
	f := newTeammateOnDisk(t)
	f.holdAcrossCrashes("teammate-1")
	_, err := f.claim("activate", storagev1.TeammateClaimRequest{
		AgentUID: "agent-1", ServiceAccountUID: "account-1", RotateAtMessages: 2, RetainEpochsSet: true,
	})
	require.NoError(t, err)
	f.mustClaim("suspend")
	expired := f.mustSend("expired", restartQuestion)
	kept := f.mustSend("kept", "question kept after pruning")
	require.False(t, f.s.pendingWALTruncate.Load())
	requireNoCopyInFiles(t, f.s, map[string][]byte{"expired question": []byte(restartQuestion)})

	retained := []string{"question kept after pruning", teammateNotices[teammateOutcomeSuspended]}
	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.AdmitTeammateInput(ctx, storagev1.TeammateInput{
			TeammateScope: f.scope, Kind: "message", Key: "uncommitted", Text: "uncommitted question",
		})
		return err
	})
	require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
	require.Equal(t, int64(2), f.mustClaim("inspect").Epoch)

	f.s.pendingWALTruncate.Store(true)
	require.Equal(t, expired, f.mustSend("expired", restartQuestion))
	require.False(t, f.s.pendingWALTruncate.Load())
	require.Equal(t, kept, f.mustSend("kept", "question kept after pruning"))
	require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
	requireNoCopyInFiles(t, f.s, map[string][]byte{"expired question": []byte(restartQuestion)})
}

func TestTeammateHeldAdmissionNeverRotates(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochsSet: true})
	f.mustSend("one", "question one")
	f.mustAnswer("answer one")
	for _, key := range []string{"two", "three"} {
		require.Equal(t, "Queued", f.mustSend(key, "question "+key).State)
		require.Equal(t, int64(1), f.mustClaim("inspect").Epoch)
	}
	require.Equal(t, []string{"question one", "answer one", "question two", "question three"},
		teammateTexts(f.mustListContiguous()))
}

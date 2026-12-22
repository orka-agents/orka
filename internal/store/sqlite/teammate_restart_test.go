package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

const (
	restartQuestion = "which failures started after the deployment"
	restartReply    = "two failures started after the deployment"
)

func newTeammateOnDisk(t *testing.T) *teammateFixture {
	t.Helper()
	f := &teammateFixture{
		t: t, now: time.Date(2026, 12, 14, 9, 12, 0, 0, time.UTC),
		scope: storagev1.TeammateScope{
			Namespace: "ns", Issuer: "https://login.example.org", Subject: "4127",
			Fence: store.ControllerEpochFence{Name: store.DefaultControllerEpochName},
		},
	}
	f.openAsNextController(filepath.Join(t.TempDir(), "teammates.db"))
	return f
}

func (f *teammateFixture) openAsNextController(path string) {
	f.t.Helper()
	s, err := OpenLockedStore(path)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = s.Close() })
	require.NoError(f.t, checkSchemaIntegrity(f.t.Context(), s.db))
	s.clock = func() time.Time { return f.now }
	f.s = s
	f.scope.Fence.Epoch++
	f.scope.Fence.HolderID = fmt.Sprintf("controller-%d", f.scope.Fence.Epoch)
	advanceTestEpoch(f.t, s, f.scope.Fence)
}

func (f *teammateFixture) databaseImage() map[string][]byte {
	f.t.Helper()
	image := map[string][]byte{}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(f.s.dbPath + suffix)
		require.NoError(f.t, err)
		image[suffix] = data
	}
	return image
}

func (f *teammateFixture) reopenImage(image map[string][]byte) {
	f.t.Helper()
	path := f.s.dbPath
	require.NoError(f.t, f.s.Close())
	require.NoError(f.t, os.RemoveAll(path+"-shm"))
	for suffix, data := range image {
		require.NoError(f.t, os.WriteFile(path+suffix, data, 0o600))
	}
	f.openAsNextController(path)
}

func (f *teammateFixture) crash() {
	f.t.Helper()
	f.reopenImage(f.databaseImage())
}

func (f *teammateFixture) crashBeforeCommit(write func(context.Context) error) {
	f.t.Helper()
	tx, err := f.s.db.BeginTx(f.t.Context(), nil)
	require.NoError(f.t, err)
	ctx := context.WithValue(f.t.Context(), taskDataTransactionKey{}, taskDataTransaction{db: f.s.db, tx: tx})
	require.NoError(f.t, write(ctx))
	image := f.databaseImage()
	require.NoError(f.t, tx.Rollback())
	f.reopenImage(image)
}

func (f *teammateFixture) enveloped(method string, request any) context.Context {
	f.t.Helper()
	_, envelope := testEnvelope(f.t, f.t.Context(), describeDataset(f.t, f.s), method, f.now, request)
	envelope.Fence = f.scope.Fence
	return storagev1.WithWriteEnvelope(f.t.Context(), envelope)
}

func (f *teammateFixture) turnRequest(action string, turn storagev1.TeammateTurn) storagev1.TeammateTurnRequest {
	return storagev1.TeammateTurnRequest{
		TeammateScope: f.scope, Action: action, EntryID: turn.EntryID, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
}

func (f *teammateFixture) holdAcrossCrashes(uid string) {
	f.t.Helper()
	f.scope.UID, f.scope.Generation = uid, 0
	resources := storagev1.TeammateClaimRequest{AgentUID: "agent-1", ServiceAccountUID: "account-1"}
	pending, err := f.claim("reserve", resources)
	require.NoError(f.t, err)
	f.crash()
	recovered, err := f.claim("reserve", resources)
	require.NoError(f.t, err)
	require.Equal(f.t, pending, recovered)
	f.scope.Generation = recovered.Generation
	held, err := f.claim("activate", resources)
	require.NoError(f.t, err)
	f.crash()
	require.Equal(f.t, "Held", held.State)
	require.Equal(f.t, held, f.mustClaim("inspect"))
}

func (f *teammateFixture) requireBodiesStayPrivate(baseline map[string][]string, bodies ...string) {
	f.t.Helper()
	for table, records := range applicationRows(f.t, f.s.db) {
		if !strings.HasPrefix(table, "teammate_") && table != "controller_epochs" {
			require.Equal(f.t, baseline[table], records, table)
		}
		if table == "teammate_messages" || table == "teammate_stages" {
			continue
		}
		for _, body := range bodies {
			require.NotContains(f.t, strings.Join(records, "\n"), body, table)
		}
	}
}

func (f *teammateFixture) requireRetiredAndClosed() {
	f.t.Helper()
	require.Equal(f.t, "Retiring", f.mustClaim("inspect").State)
	_, err := f.list("", 0)
	require.ErrorIs(f.t, err, store.ErrNotFound)
	_, err = f.send("closed", "sent during deletion")
	require.ErrorIs(f.t, err, store.ErrNotFound)
}

func extendTeammateTestLease(r *storagev1.TeammateTurnRequest) {
	r.LeaseDuration = teammateTestLease
}

func TestTeammateTurnSurvivesCrashAtEveryStep(t *testing.T) {
	t.Parallel()
	f := newTeammateOnDisk(t)
	baseline := applicationRows(t, f.s.db)
	f.holdAcrossCrashes("teammate-1")

	input := storagev1.TeammateInput{TeammateScope: f.scope, Kind: "message", Key: "first", Text: restartQuestion}
	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.AdmitTeammateInput(ctx, input)
		return err
	})
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}

	input.TeammateScope = f.scope
	unacknowledged, err := f.s.AdmitTeammateInput(f.enveloped("AdmitTeammateInput", input), input)
	require.NoError(t, err)
	f.crash()
	require.Equal(t, unacknowledged, f.mustSend("first", restartQuestion))
	for _, table := range []string{"teammate_conversations", "teammate_epochs", "teammate_entries", "teammate_messages", "teammate_receipts"} {
		require.Equal(t, 1, f.count(table), table)
	}

	claimed, err := f.claimTurn()
	require.NoError(t, err)
	require.Equal(t, unacknowledged.EntryID, claimed.EntryID)
	f.crash()
	recovered, err := f.claimTurn()
	require.NoError(t, err)
	require.Equal(t, claimed, recovered)

	bindTask := func(uid string) func(*storagev1.TeammateTurnRequest) {
		return func(r *storagev1.TeammateTurnRequest) { r.TaskUID = uid }
	}
	bound := f.mustStep("bind", claimed, bindTask("task-uid"))
	f.crash()
	require.Equal(t, bound, f.mustStep("bind", claimed, bindTask("task-uid")))
	_, err = f.step("bind", claimed, bindTask("replacement-uid"))
	require.ErrorIs(t, err, store.ErrConflict)

	running := f.mustStep("begin", bound, beginTeammateTest)
	f.crash()
	require.Equal(t, running, f.mustStep("begin", bound, beginTeammateTest))
	_, err = f.step("begin", bound, func(r *storagev1.TeammateTurnRequest) {
		beginTeammateTest(r)
		r.AttemptID = "second-attempt"
	})
	require.ErrorIs(t, err, store.ErrConflict)
	require.Equal(t, []string{restartQuestion}, teammateTexts(f.mustStep("replay", running, nil).Messages))

	stage := f.turnRequest("stage", running)
	stage.Reply = restartReply
	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.AdvanceTeammateTurn(ctx, stage)
		return err
	})
	require.Zero(t, f.count("teammate_stages"))
	require.Equal(t, running, f.mustStep("inspect", running, nil))

	stage.TeammateScope = f.scope
	staged, err := f.s.AdvanceTeammateTurn(f.enveloped("AdvanceTeammateTurn", stage), stage)
	require.NoError(t, err)
	previousFence := f.scope.Fence
	f.crash()
	require.Equal(t, staged, f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = restartReply }))
	require.Equal(t, 1, f.count("teammate_stages"))
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{restartQuestion}, teammateTexts(page.Messages))
	f.requireBodiesStayPrivate(baseline, restartQuestion, restartReply)
	_, err = f.step("finish", staged, func(r *storagev1.TeammateTurnRequest) {
		r.Outcome, r.Fence = "Succeeded", previousFence
	})
	require.ErrorIs(t, err, store.ErrFenced)

	f.now = f.now.Add(teammateTestLease)
	adopted := f.mustStep("adopt", staged, extendTeammateTestLease)
	require.Greater(t, adopted.ClaimGeneration, staged.ClaimGeneration)
	f.crash()
	require.Equal(t, adopted, f.mustStep("inspect", storagev1.TeammateTurn{}, nil))
	_, err = f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)

	finish := f.turnRequest("finish", adopted)
	finish.Outcome = "Succeeded"
	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.AdvanceTeammateTurn(ctx, finish)
		return err
	})
	require.Equal(t, adopted, f.mustStep("inspect", adopted, nil))
	require.Equal(t, 1, f.count("teammate_messages"))
	require.Equal(t, 1, f.count("teammate_stages"))

	finish.TeammateScope = f.scope
	done, err := f.s.AdvanceTeammateTurn(f.enveloped("AdvanceTeammateTurn", finish), finish)
	require.NoError(t, err)
	f.crash()
	require.Equal(t, done, f.mustStep("finish", adopted, finishTeammateTest("Succeeded")))
	_, err = f.step("finish", adopted, finishTeammateTest("Interrupted"))
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: unacknowledged.EntryID, State: "Succeeded"}, f.mustSend("first", restartQuestion))
	page, err = f.list("", 0)
	require.NoError(t, err)
	require.Equal(t, []string{restartQuestion, restartReply}, teammateTexts(page.Messages))
	require.Zero(t, f.count("teammate_stages"))
	f.requireBodiesStayPrivate(baseline, restartQuestion, restartReply)
}

func TestTeammateLostAttemptBecomesOneVisibleInterruption(t *testing.T) {
	t.Parallel()
	f := newTeammateOnDisk(t)
	f.holdAcrossCrashes("teammate-1")
	lost := f.mustSend("lost", restartQuestion)
	running := f.mustBegin()
	f.crash()

	f.now = f.now.Add(teammateTestLease)
	adopted := f.mustStep("adopt", running, extendTeammateTestLease)
	require.Equal(t, "Running", adopted.State)
	_, err := f.step("finish", adopted, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)
	interrupted := f.mustStep("finish", adopted, finishTeammateTest("Interrupted"))
	f.crash()

	require.Equal(t, interrupted, f.mustStep("finish", adopted, finishTeammateTest("Interrupted")))
	require.Equal(t, storagev1.TeammateReceipt{EntryID: lost.EntryID, State: "Interrupted"}, f.mustSend("lost", restartQuestion))
	_, err = f.claimTurn()
	require.ErrorIs(t, err, store.ErrNotFound)

	f.mustSend("next", "ask again")
	next := f.mustBegin()
	f.crash()
	require.Equal(t, []string{restartQuestion, teammateNotices["Interrupted"], "ask again"},
		teammateTexts(f.mustStep("replay", next, nil).Messages))
}

func TestTeammateDeletionResumesAfterCrashesAndNameReuse(t *testing.T) {
	t.Parallel()
	const unpublished, waiting, orphaned = "unpublished draft answer", "question still waiting", "orphaned draft answer"
	bodies := []string{restartQuestion, restartReply, unpublished, waiting, orphaned}
	f := newTeammateOnDisk(t)
	baseline := applicationRows(t, f.s.db)
	f.holdAcrossCrashes("teammate-1")
	answered := f.mustSend("answered", restartQuestion)
	f.mustAnswer(restartReply)
	f.mustSend("active", "active question")
	staged := f.mustStage(unpublished)
	f.mustSend("waiting", waiting)

	retired := f.mustClaim("retire")
	f.crash()
	require.Equal(t, retired, f.mustClaim("inspect"))
	require.Equal(t, staged.EntryID, retired.ActiveEntryID)
	require.Zero(t, retired.Queued)
	f.requireRetiredAndClosed()
	_, err := f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = f.claim("purge", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)
	cancelled := f.mustStep("finish", staged, finishTeammateTest("Cancelled"))
	f.crash()
	require.Equal(t, cancelled, f.mustStep("finish", staged, finishTeammateTest("Cancelled")))

	_, err = f.s.db.ExecContext(t.Context(), `DELETE FROM teammate_entries WHERE namespace = ? AND teammate_uid = ?`,
		f.scope.Namespace, f.scope.UID)
	require.NoError(t, err)
	_, err = f.s.db.ExecContext(t.Context(), `INSERT INTO teammate_stages
		(namespace, teammate_uid, entry_id, attempt_id, claim_generation, body, created_at_ns) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		f.scope.Namespace, f.scope.UID, staged.EntryID, staged.AttemptID, staged.ClaimGeneration, orphaned, f.now.UnixNano())
	require.NoError(t, err)
	f.crash()
	f.requireRetiredAndClosed()
	_, err = f.claim("release", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)

	f.crashBeforeCommit(func(ctx context.Context) error {
		_, err := f.s.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{TeammateScope: f.scope, Action: "purge"})
		return err
	})
	f.requireRetiredAndClosed()
	require.Equal(t, 1, f.count("teammate_stages"))
	require.Equal(t, 3, f.count("teammate_receipts"))
	_, err = f.claim("release", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotReady)

	purged := f.mustClaim("purge")
	f.crash()
	copies := map[string][]byte{}
	for _, body := range bodies {
		copies[body] = []byte(body)
	}
	requireNoCopyInFiles(t, f.s, copies)
	f.requireRetiredAndClosed()
	require.Equal(t, purged, f.mustClaim("purge"))
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}
	f.requireBodiesStayPrivate(baseline, bodies...)

	f.mustClaim("release")
	f.crash()
	f.mustClaim("release")
	_, err = f.claim("inspect", storagev1.TeammateClaimRequest{})
	require.ErrorIs(t, err, store.ErrNotFound)

	deleted := f.scope
	f.holdAcrossCrashes("teammate-2")
	require.Greater(t, f.scope.Generation, deleted.Generation)
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Empty(t, page.Messages)
	fresh := f.mustSend("answered", restartQuestion)
	require.Equal(t, "Queued", fresh.State)
	require.NotEqual(t, answered.EntryID, fresh.EntryID)

	successor := f.mustClaim("inspect")
	deleted.Fence = f.scope.Fence
	_, err = f.step("finish", staged, func(r *storagev1.TeammateTurnRequest) {
		r.TeammateScope, r.Outcome = deleted, "Cancelled"
	})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.step("finish", staged, finishTeammateTest("Cancelled"))
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = f.s.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{TeammateScope: deleted, Action: "release"})
	require.NoError(t, err)
	f.crash()
	require.Equal(t, successor, f.mustClaim("inspect"))
	require.Equal(t, []string{restartQuestion}, teammateTexts(f.mustStep("replay", f.mustBegin(), nil).Messages))
	f.requireBodiesStayPrivate(baseline, bodies...)
}

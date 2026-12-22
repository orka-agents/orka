package storagetest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateHistory         = "history"
	teammateHistoryPageSize = 2
	teammateUnknownMessage  = "message-unknown"
)

func (f *teammateFixture) historyRequest(turn storagev1.TeammateTurn, after string, size int) storagev1.TeammateTurnRequest {
	request := f.turnRequest(teammateHistory, turn)
	request.SoulDigest, request.CharterDigest, request.LeaseDuration = "", "", 0
	request.After, request.PageSize = after, size
	return request
}

func (f *teammateFixture) refuseHistory(t *testing.T, request storagev1.TeammateTurnRequest, what string) {
	t.Helper()
	page, err := f.store.AdvanceTeammateTurn(t.Context(), request)
	requireTeammateRefused(t, err, "history "+what)
	require.NotErrorIs(t, err, storagev1.ErrTeammateCursorExpired, "history %s is refused before its cursor is read", what)
	require.Empty(t, page.Messages, what)
	require.Empty(t, page.Next, what)
}

func (f *teammateFixture) refuseTurnHistory(t *testing.T, turn storagev1.TeammateTurn, what string) {
	t.Helper()
	f.refuseHistory(t, f.historyRequest(turn, "", 0), what)
	f.refuseHistory(t, f.historyRequest(turn, teammateUnknownMessage, 0), what+" with a cursor")
}

func (f *teammateFixture) expiredHistory(t *testing.T, turn storagev1.TeammateTurn, cursor string) string {
	t.Helper()
	page, err := f.store.AdvanceTeammateTurn(t.Context(), f.historyRequest(turn, cursor, 0))
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
	require.Empty(t, page.Messages)
	require.Empty(t, page.Next)
	return err.Error()
}

func (f *teammateFixture) requireHistory(t *testing.T, turn storagev1.TeammateTurn, queued []string) []storagev1.TeammateMessage {
	t.Helper()
	before := f.advance(t, f.turnRequest(teammateInspect, turn))
	unknown := f.expiredHistory(t, turn, teammateUnknownMessage)
	var visible, read []storagev1.TeammateMessage
	hidden := 0
	for _, message := range f.messages(t) {
		if !slices.Contains(queued, message.EntryID) {
			visible = append(visible, message)
			continue
		}
		hidden++
		require.Equal(t, unknown, f.expiredHistory(t, turn, message.ID), "a queued cursor reads like an unknown one")
	}
	require.Equal(t, len(queued), hidden)

	after := ""
	for range teammateMaxPages {
		page := f.advance(t, f.historyRequest(turn, after, teammateHistoryPageSize))
		require.Equal(t, turn.EntryID, page.EntryID)
		require.Equal(t, teammateRunning, page.State)
		require.LessOrEqual(t, len(page.Messages), teammateHistoryPageSize)
		read = append(read, page.Messages...)
		if after = page.Next; after == "" {
			break
		}
	}
	require.Empty(t, after, "history ends")
	require.Equal(t, visible, read, "history pages hold the input and completed turns in conversation order")
	require.Equal(t, before, f.advance(t, f.turnRequest(teammateInspect, turn)), "reading history changes neither the turn nor its lease")
	return read
}

func runTeammateHistory(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("only a running attempt reads it", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		entries := make([]string, 3)
		for index := range entries {
			entries[index] = f.admit(t, f.message(fmt.Sprintf("key-%d", index), fmt.Sprintf("Question %d.", index))).EntryID
		}
		for index, entryID := range entries {
			queued := entries[index+1:]
			claimed := f.claimTurn(t)
			require.Equal(t, entryID, claimed.EntryID)
			recorded := claimed
			recorded.TaskUID = f.bindRequest(claimed).TaskUID
			recorded.AttemptID = f.beginRequest(claimed).AttemptID
			f.refuseTurnHistory(t, recorded, "before its Task is bound")
			bound := f.advance(t, f.bindRequest(claimed))
			f.refuseTurnHistory(t, recorded, "before its attempt begins")

			running := f.advance(t, f.beginRequest(bound))
			require.Len(t, f.requireHistory(t, running, queued), 2*index+1)
			for _, waiting := range queued {
				other := running
				other.EntryID = waiting
				f.refuseTurnHistory(t, other, "for a queued entry")
			}

			staged := f.stageReply(t, running, fmt.Sprintf("Answer %d.", index))
			f.refuseTurnHistory(t, staged, "after its reply is staged")
			f.refuseTurnHistory(t, f.finishTurn(t, staged, teammateSucceeded), "after its turn completes")
		}
	})

	t.Run("it needs the exact turn", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		f.admit(t, f.message("question", "Which evidence is current?"))
		running := f.startTurn(t)
		changes := map[string]func(*storagev1.TeammateTurnRequest){
			"another entry":            func(r *storagev1.TeammateTurnRequest) { r.EntryID = "entry-unknown" },
			"another Task name":        func(r *storagev1.TeammateTurnRequest) { r.TaskName = "task-replacement" },
			"another Task UID":         func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task-replacement" },
			"another attempt":          func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "attempt-replacement" },
			"another claim generation": func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration++ },
			"another stop generation":  func(r *storagev1.TeammateTurnRequest) { r.StopGeneration++ },
			"another epoch":            func(r *storagev1.TeammateTurnRequest) { r.Epoch++ },
			"no entry":                 func(r *storagev1.TeammateTurnRequest) { r.EntryID = "" },
			"no Task name":             func(r *storagev1.TeammateTurnRequest) { r.TaskName = "" },
			"no Task UID":              func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "" },
			"no attempt":               func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "" },
			"no claim generation":      func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration = 0 },
			"no stop generation":       func(r *storagev1.TeammateTurnRequest) { r.StopGeneration = 0 },
			"no epoch":                 func(r *storagev1.TeammateTurnRequest) { r.Epoch = 0 },
			"no resource generation":   func(r *storagev1.TeammateTurnRequest) { r.Generation = 0 },
			"no owner issuer":          func(r *storagev1.TeammateTurnRequest) { r.Issuer = "" },
			"no owner subject":         func(r *storagev1.TeammateTurnRequest) { r.Subject = "" },
			"no fence":                 func(r *storagev1.TeammateTurnRequest) { r.Fence = storagev1.ControllerEpochFence{} },
			"a reply":                  func(r *storagev1.TeammateTurnRequest) { r.Reply = "Misplaced answer" },
			"an outcome":               func(r *storagev1.TeammateTurnRequest) { r.Outcome = teammateSucceeded },
			"a soul digest":            func(r *storagev1.TeammateTurnRequest) { r.SoulDigest = f.soul },
			"a charter digest":         func(r *storagev1.TeammateTurnRequest) { r.CharterDigest = controlDigest("charter") },
			"a lease":                  func(r *storagev1.TeammateTurnRequest) { r.LeaseDuration = time.Minute },
			"a negative page":          func(r *storagev1.TeammateTurnRequest) { r.PageSize = -1 },
		}
		for name, change := range teammateScopeChanges() {
			changes[name+" in the scope"] = func(r *storagev1.TeammateTurnRequest) { change(&r.TeammateScope) }
		}
		for name, change := range changes {
			for _, cursor := range []string{"", teammateUnknownMessage} {
				request := f.historyRequest(running, cursor, 0)
				change(&request)
				f.refuseHistory(t, request, "with "+name)
			}
		}
		for name, stale := range staleTeammateFences(f.request.Fence) {
			for _, cursor := range []string{"", teammateUnknownMessage} {
				request := f.historyRequest(running, cursor, 0)
				request.Fence = stale
				page, err := f.store.AdvanceTeammateTurn(t.Context(), request)
				requireFenced(t, err)
				require.Empty(t, page.Messages, name)
				require.Empty(t, page.Next, name)
			}
		}
		require.Len(t, f.requireHistory(t, running, nil), 1, "refused reads leave the running turn readable")
	})

	t.Run("suspending a staged turn does not reopen it", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		f.admit(t, f.message("question", "What is running?"))
		staged := f.stageReply(t, f.startTurn(t), "Unpublished answer")
		f.reconcile(t, teammateSuspend)
		stopped := f.inspectTurn(t, staged)
		f.refuseTurnHistory(t, stopped, "after suspension")
		current := stopped
		current.StopGeneration = f.claim.StopGeneration
		f.refuseTurnHistory(t, current, "under the new stop generation")
		f.refuseTurnHistory(t, f.finishTurn(t, stopped, teammateCancelled), "after cancellation")
	})
}

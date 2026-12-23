package storagetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type TeammateInboxFactory func(t *testing.T) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence)

const (
	teammateReserve        = "reserve"
	teammateActivate       = "activate"
	teammateSuspend        = "suspend"
	teammateResume         = "resume"
	teammateReleasePending = "releasePending"
	teammateRetire         = "retire"
	teammatePurge          = "purge"
	teammateRelease        = "release"

	teammatePending   = "Pending"
	teammateHeld      = "Held"
	teammateSuspended = "Suspended"
	teammateRetiring  = "Retiring"

	teammateInspect = "inspect"
	teammateClaim   = "claim"
	teammateBind    = "bind"
	teammateBegin   = "begin"
	teammateReplay  = "replay"
	teammateStage   = "stage"
	teammateFinish  = "finish"
	teammateAdopt   = "adopt"

	teammateQueued    = "Queued"
	teammateClaimed   = "Claimed"
	teammateBound     = "Bound"
	teammateRunning   = "Running"
	teammateStaged    = "Staged"
	teammateCompleted = "Completed"

	teammateSucceeded   = "Succeeded"
	teammateFailed      = "Failed"
	teammateInterrupted = "Interrupted"
	teammateCancelled   = "Cancelled"

	teammateMessageKind = "message"
	teammateWakeKind    = "wake"

	teammatePageLimit      = 3
	teammateMaxPages       = 100
	teammateFramedLimit    = 128 << 10
	teammateShortLease     = 2 * time.Second
	teammateAdoptionWindow = 30 * time.Second
)

var teammateRefusals = []error{
	storagev1.ErrConflict, storagev1.ErrDuplicateMismatch, storagev1.ErrNotFound, storagev1.ErrNotReady,
	storagev1.ErrValidation, storagev1.ErrSessionConfigurationMismatch, storagev1.ErrTeammateCursorExpired,
}

type teammateFixture struct {
	store   storagev1.TeammateInboxStore
	request storagev1.TeammateClaimRequest
	claim   storagev1.TeammateClaim
	lease   time.Duration
	soul    string
}

func RunTeammateInbox(t *testing.T, newStore TeammateInboxFactory) {
	t.Helper()
	for _, family := range []struct {
		name string
		run  func(t *testing.T, newStore TeammateInboxFactory)
	}{
		{"claims", runTeammateClaims},
		{"claim-contention", runTeammateClaimContention},
		{"claim-succession", runTeammateClaimSuccession},
		{"admission", runTeammateAdmission},
		{"isolation", runTeammateIsolation},
		{"turns", runTeammateTurns},
		{"turn-evidence", runTeammateTurnEvidence},
		{"replay", runTeammateReplay},
		{"history", runTeammateHistory},
		{"outcomes", runTeammateOutcomes},
		{"adoption", runTeammateAdoption},
		{"suspension", runTeammateSuspension},
		{"rotation", runTeammateRotation},
		{"retirement", runTeammateRetirement},
	} {
		t.Run(family.name, func(t *testing.T) { family.run(t, newStore) })
	}
}

func newTeammateFixture(store storagev1.TeammateInboxStore, fence storagev1.ControllerEpochFence, name string) *teammateFixture {
	return &teammateFixture{
		store: store,
		request: storagev1.TeammateClaimRequest{
			TeammateScope: storagev1.TeammateScope{
				Namespace: "tenant-a", UID: "uid-" + name, Issuer: "https://login.example.org", Subject: "4127", Fence: fence,
			},
			AgentUID: "agent-" + name, ServiceAccountUID: "account-" + name,
			HourlyLimit: 100, WakeHourlyLimit: 6, WakeDailyLimit: 48, RotateAtMessages: 40, RetainEpochs: 4,
			MaxAge: 168 * time.Hour,
		},
		lease: time.Minute,
		soul:  controlDigest("soul"),
	}
}

func heldTeammate(t *testing.T, newStore TeammateInboxFactory) *teammateFixture {
	t.Helper()
	store, fence := newStore(t)
	f := newTeammateFixture(store, fence, "installation")
	f.hold(t)
	return f
}

func (f *teammateFixture) hold(t *testing.T) {
	t.Helper()
	require.Equal(t, teammatePending, f.reconcile(t, teammateReserve).State)
	require.Equal(t, teammateHeld, f.reconcile(t, teammateActivate).State)
}

func (f *teammateFixture) claimRequest(action string) storagev1.TeammateClaimRequest {
	request := f.request
	request.Action = action
	if action != teammateReserve {
		request.Generation = f.claim.Generation
		request.StopGeneration = f.claim.StopGeneration
	}
	return request
}

func (f *teammateFixture) reconcile(t *testing.T, action string) storagev1.TeammateClaim {
	t.Helper()
	claim, err := f.store.ReconcileTeammateClaim(t.Context(), f.claimRequest(action))
	require.NoError(t, err, "claim action %s", action)
	f.claim = claim
	return claim
}

func (f *teammateFixture) lookup(ctx context.Context) (storagev1.TeammateClaim, error) {
	return f.store.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		Action:        teammateInspect,
		TeammateScope: storagev1.TeammateScope{Namespace: f.request.Namespace, UID: f.request.UID},
	})
}

func (f *teammateFixture) inspect(t *testing.T) storagev1.TeammateClaim {
	t.Helper()
	claim, err := f.lookup(t.Context())
	require.NoError(t, err)
	return claim
}

func (f *teammateFixture) scope() storagev1.TeammateScope {
	scope := f.request.TeammateScope
	scope.Generation = f.claim.Generation
	return scope
}

func (f *teammateFixture) message(key, text string) storagev1.TeammateInput {
	return storagev1.TeammateInput{TeammateScope: f.scope(), Kind: teammateMessageKind, Key: key, Text: text}
}

func (f *teammateFixture) wake(at time.Time) storagev1.TeammateInput {
	return storagev1.TeammateInput{TeammateScope: f.scope(), Kind: teammateWakeKind, Text: "Check the listed monitors.", ScheduledAt: at}
}

func (f *teammateFixture) admit(t *testing.T, input storagev1.TeammateInput) storagev1.TeammateReceipt {
	t.Helper()
	receipt, err := f.store.AdmitTeammateInput(t.Context(), input)
	require.NoError(t, err)
	require.NotEmpty(t, receipt.EntryID)
	return receipt
}

func (f *teammateFixture) page(after string) storagev1.TeammatePageRequest {
	scope := f.scope()
	scope.Fence = storagev1.ControllerEpochFence{}
	return storagev1.TeammatePageRequest{TeammateScope: scope, After: after, Limit: teammatePageLimit}
}

func (f *teammateFixture) messages(t *testing.T) []storagev1.TeammateMessage {
	t.Helper()
	var listed []storagev1.TeammateMessage
	seen := map[string]bool{}
	after := ""
	for range teammateMaxPages {
		page, err := f.store.ListTeammateMessages(t.Context(), f.page(after))
		require.NoError(t, err)
		require.LessOrEqual(t, len(page.Messages), teammatePageLimit)
		for _, message := range page.Messages {
			require.NotEmpty(t, message.ID)
			require.NotEmpty(t, message.EntryID)
			require.False(t, seen[message.ID], "message %s is listed twice", message.ID)
			seen[message.ID] = true
			if len(listed) > 0 {
				require.Greater(t, message.Order, listed[len(listed)-1].Order, "messages list in conversation order")
			}
			listed = append(listed, message)
		}
		if page.Next == "" || len(page.Messages) == 0 {
			return listed
		}
		after = page.Next
	}
	t.Fatalf("messages did not end within %d pages", teammateMaxPages)
	return nil
}

func (f *teammateFixture) turnRequest(action string, turn storagev1.TeammateTurn) storagev1.TeammateTurnRequest {
	request := storagev1.TeammateTurnRequest{
		TeammateScope: f.scope(), Action: action,
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
		SoulDigest: f.soul, CharterDigest: controlDigest("charter"), LeaseDuration: f.lease,
	}
	if turn.EntryID == "" {
		request.StopGeneration = f.claim.StopGeneration
	}
	return request
}

func (f *teammateFixture) try(ctx context.Context, request storagev1.TeammateTurnRequest) error {
	_, err := f.store.AdvanceTeammateTurn(ctx, request)
	return err
}

func (f *teammateFixture) advance(t *testing.T, request storagev1.TeammateTurnRequest) storagev1.TeammateTurn {
	t.Helper()
	turn, err := f.store.AdvanceTeammateTurn(t.Context(), request)
	require.NoError(t, err, "turn action %s", request.Action)
	return turn
}

func (f *teammateFixture) claimTurn(t *testing.T) storagev1.TeammateTurn {
	t.Helper()
	turn := f.advance(t, f.turnRequest(teammateClaim, storagev1.TeammateTurn{}))
	require.NotEmpty(t, turn.EntryID)
	require.NotEmpty(t, turn.TaskName)
	require.Positive(t, turn.ClaimGeneration)
	return turn
}

func (f *teammateFixture) bindRequest(turn storagev1.TeammateTurn) storagev1.TeammateTurnRequest {
	request := f.turnRequest(teammateBind, turn)
	request.TaskUID = "task-" + turn.EntryID
	return request
}

func (f *teammateFixture) beginRequest(turn storagev1.TeammateTurn) storagev1.TeammateTurnRequest {
	request := f.turnRequest(teammateBegin, turn)
	request.AttemptID = "attempt-" + turn.EntryID
	return request
}

func (f *teammateFixture) startTurn(t *testing.T) storagev1.TeammateTurn {
	t.Helper()
	claimed := f.claimTurn(t)
	require.Equal(t, teammateClaimed, claimed.State)
	bound := f.advance(t, f.bindRequest(claimed))
	require.Equal(t, teammateBound, bound.State)
	require.Equal(t, "task-"+claimed.EntryID, bound.TaskUID)
	running := f.advance(t, f.beginRequest(bound))
	require.Equal(t, teammateRunning, running.State)
	require.Equal(t, "attempt-"+claimed.EntryID, running.AttemptID)
	return running
}

func (f *teammateFixture) stageRequest(turn storagev1.TeammateTurn, reply string) storagev1.TeammateTurnRequest {
	request := f.turnRequest(teammateStage, turn)
	request.Reply = reply
	return request
}

func (f *teammateFixture) stageReply(t *testing.T, turn storagev1.TeammateTurn, reply string) storagev1.TeammateTurn {
	t.Helper()
	staged := f.advance(t, f.stageRequest(turn, reply))
	require.Equal(t, teammateStaged, staged.State)
	return staged
}

func (f *teammateFixture) finishRequest(turn storagev1.TeammateTurn, outcome string) storagev1.TeammateTurnRequest {
	request := f.turnRequest(teammateFinish, turn)
	request.Outcome = outcome
	return request
}

func (f *teammateFixture) finishTurn(t *testing.T, turn storagev1.TeammateTurn, outcome string) storagev1.TeammateTurn {
	t.Helper()
	finished := f.advance(t, f.finishRequest(turn, outcome))
	require.Equal(t, turn.EntryID, finished.EntryID)
	require.Equal(t, teammateCompleted, finished.State)
	require.Equal(t, outcome, finished.Outcome)
	return finished
}

func (f *teammateFixture) answer(t *testing.T, turn storagev1.TeammateTurn, reply string) storagev1.TeammateTurn {
	t.Helper()
	return f.finishTurn(t, f.stageReply(t, turn, reply), teammateSucceeded)
}

func (f *teammateFixture) inspectTurn(t *testing.T, turn storagev1.TeammateTurn) storagev1.TeammateTurn {
	t.Helper()
	inspected := f.advance(t, f.turnRequest(teammateInspect, turn))
	require.Empty(t, inspected.Messages, "inspecting a turn returns metadata only")
	inspected.LeaseUntil = time.Time{}
	inspected.Messages = nil
	return inspected
}

func (f *teammateFixture) replay(t *testing.T, turn storagev1.TeammateTurn) []storagev1.TeammateMessage {
	t.Helper()
	return f.advance(t, f.turnRequest(teammateReplay, turn)).Messages
}

func (f *teammateFixture) requireNoWork(t *testing.T) {
	t.Helper()
	require.ErrorIs(t, f.try(t.Context(), f.turnRequest(teammateClaim, storagev1.TeammateTurn{})), storagev1.ErrNotFound)
	claim := f.inspect(t)
	require.Empty(t, claim.ActiveEntryID)
	require.Zero(t, claim.Queued)
}

func requireTeammateRefused(t *testing.T, err error, what string) {
	t.Helper()
	require.Error(t, err, what)
	for _, refusal := range teammateRefusals {
		if errors.Is(err, refusal) {
			return
		}
	}
	require.Failf(t, "unexpected refusal", "%s: %v is not a contract refusal", what, err)
}

func requireTeammateMismatch(t *testing.T, err error, what string) {
	t.Helper()
	require.Error(t, err, what)
	require.True(t, errors.Is(err, storagev1.ErrConflict) || errors.Is(err, storagev1.ErrDuplicateMismatch), "%s: %v", what, err)
}

func teammateTextCount(messages []storagev1.TeammateMessage, text string) int {
	count := 0
	for _, message := range messages {
		if strings.Contains(message.Text, text) {
			count++
		}
	}
	return count
}

func teammateScopeChanges() map[string]func(*storagev1.TeammateScope) {
	return map[string]func(*storagev1.TeammateScope){
		"another namespace":  func(s *storagev1.TeammateScope) { s.Namespace = "tenant-b" },
		"another UID":        func(s *storagev1.TeammateScope) { s.UID = "uid-unknown" },
		"another issuer":     func(s *storagev1.TeammateScope) { s.Issuer = "https://other.example.org" },
		"another subject":    func(s *storagev1.TeammateScope) { s.Subject = "5209" },
		"another generation": func(s *storagev1.TeammateScope) { s.Generation++ },
	}
}

func staleTeammateFences(current storagev1.ControllerEpochFence) map[string]storagev1.ControllerEpochFence {
	otherHolder, otherEpoch := current, current
	otherHolder.HolderID += "-other"
	otherEpoch.Epoch++
	return map[string]storagev1.ControllerEpochFence{"another holder": otherHolder, "another epoch": otherEpoch}
}

func runTeammateClaims(t *testing.T, newStore TeammateInboxFactory) {
	store, fence := newStore(t)
	f := newTeammateFixture(store, fence, "installation")

	_, err := f.lookup(t.Context())
	require.ErrorIs(t, err, storagev1.ErrNotFound)
	for name, stale := range staleTeammateFences(fence) {
		request := f.claimRequest(teammateReserve)
		request.Fence = stale
		_, err := store.ReconcileTeammateClaim(t.Context(), request)
		requireFenced(t, err)
		_, err = f.lookup(t.Context())
		require.ErrorIs(t, err, storagev1.ErrNotFound, "%s reserves nothing", name)
	}

	reserved := make([]storagev1.TeammateClaim, concurrentCallers)
	for caller, err := range runConcurrently(func(caller int) error {
		var err error
		reserved[caller], err = store.ReconcileTeammateClaim(t.Context(), f.claimRequest(teammateReserve))
		return err
	}) {
		require.NoError(t, err, "caller %d", caller)
		require.Equal(t, teammatePending, reserved[caller].State)
		require.Equal(t, reserved[0].Generation, reserved[caller].Generation, "a retry recovers the reserved generation")
	}
	f.claim = reserved[0]
	require.Equal(t, f.request.UID, f.claim.UID)
	require.Equal(t, f.request.AgentUID, f.claim.AgentUID)
	require.Equal(t, f.request.ServiceAccountUID, f.claim.ServiceAccountUID)
	require.Positive(t, f.claim.Generation)

	pending := f.inspect(t)
	_, err = store.AdmitTeammateInput(t.Context(), f.message("early", "Is the claim live?"))
	requireTeammateRefused(t, err, "an input before activation")
	requireTeammateRefused(t, f.try(t.Context(), f.turnRequest(teammateClaim, storagev1.TeammateTurn{})), "a turn before activation")

	refuseClaimChanges := func(action string, before storagev1.TeammateClaim) {
		for name, change := range teammateScopeChanges() {
			request := f.claimRequest(action)
			change(&request.TeammateScope)
			_, err := store.ReconcileTeammateClaim(t.Context(), request)
			requireTeammateRefused(t, err, action+" with "+name)
			require.Equal(t, before, f.inspect(t), "%s with %s", action, name)
		}
		for name, stale := range staleTeammateFences(fence) {
			request := f.claimRequest(action)
			request.Fence = stale
			_, err := store.ReconcileTeammateClaim(t.Context(), request)
			requireFenced(t, err)
			require.Equal(t, before, f.inspect(t), "%s with %s", action, name)
		}
	}
	refuseClaimChanges(teammateActivate, pending)

	require.Equal(t, teammateHeld, f.reconcile(t, teammateActivate).State)
	held := f.inspect(t)
	require.Equal(t, teammateHeld, held.State)
	require.Equal(t, pending.Generation, held.Generation)
	refuseClaimChanges(teammateSuspend, held)
	refuseClaimChanges(teammateRetire, held)

	_, err = store.ReconcileTeammateClaim(t.Context(), f.claimRequest(teammateReleasePending))
	requireTeammateRefused(t, err, "dropping a held claim as pending")
	replaced := f.claimRequest(teammateReserve)
	replaced.AgentUID = "agent-replacement"
	_, err = store.ReconcileTeammateClaim(t.Context(), replaced)
	requireTeammateRefused(t, err, "a replacement Agent")
	require.Equal(t, held, f.inspect(t))
}

func runTeammateClaimContention(t *testing.T, newStore TeammateInboxFactory) {
	for name, share := range map[string]func(*storagev1.TeammateClaimRequest){
		"only the Agent":          func(r *storagev1.TeammateClaimRequest) { r.AgentUID = "agent-shared" },
		"only the ServiceAccount": func(r *storagev1.TeammateClaimRequest) { r.ServiceAccountUID = "account-shared" },
		"both resources": func(r *storagev1.TeammateClaimRequest) {
			r.AgentUID, r.ServiceAccountUID = "agent-shared", "account-shared"
		},
	} {
		t.Run("claimants sharing "+name, func(t *testing.T) {
			store, fence := newStore(t)
			contenders := make([]*teammateFixture, concurrentCallers)
			for caller := range contenders {
				contenders[caller] = newTeammateFixture(store, fence, fmt.Sprintf("contender-%d", caller))
				share(&contenders[caller].request)
			}
			winner := requireOneWinner(t, runConcurrently(func(caller int) error {
				claim, err := store.ReconcileTeammateClaim(t.Context(), contenders[caller].claimRequest(teammateReserve))
				if err == nil {
					contenders[caller].claim = claim
				}
				return err
			}), storagev1.ErrConflict)
			require.Equal(t, teammateHeld, contenders[winner].reconcile(t, teammateActivate).State)

			for caller, loser := range contenders {
				if caller == winner {
					continue
				}
				_, err := loser.lookup(t.Context())
				require.ErrorIs(t, err, storagev1.ErrNotFound, "loser %d holds no claim", caller)
				heir := newTeammateFixture(store, fence, fmt.Sprintf("heir-%d", caller))
				if loser.request.AgentUID != contenders[winner].request.AgentUID {
					heir.request.AgentUID = loser.request.AgentUID
				}
				if loser.request.ServiceAccountUID != contenders[winner].request.ServiceAccountUID {
					heir.request.ServiceAccountUID = loser.request.ServiceAccountUID
				}
				heir.hold(t)
			}
		})
	}
}

func runTeammateClaimSuccession(t *testing.T, newStore TeammateInboxFactory) {
	store, fence := newStore(t)
	first := newTeammateFixture(store, fence, "first")
	first.reconcile(t, teammateReserve)
	dropped := first.claim
	stale := first.claimRequest(teammateReleasePending)
	_, err := store.ReconcileTeammateClaim(t.Context(), stale)
	require.NoError(t, err)
	_, err = first.lookup(t.Context())
	require.ErrorIs(t, err, storagev1.ErrNotFound)

	again := first.reconcile(t, teammateReserve)
	require.NotEqual(t, dropped.Generation, again.Generation, "a dropped generation is not reused")
	pending := first.inspect(t)
	for _, action := range []string{teammateActivate, teammateReleasePending, teammateRelease} {
		request := first.claimRequest(action)
		request.Generation = dropped.Generation
		_, err := store.ReconcileTeammateClaim(t.Context(), request)
		if err != nil || action == teammateActivate {
			requireTeammateRefused(t, err, action+" of the dropped generation")
		}
		require.Equal(t, pending, first.inspect(t), "%s of the dropped generation", action)
	}

	_, err = store.ReconcileTeammateClaim(t.Context(), first.claimRequest(teammateReleasePending))
	require.NoError(t, err)
	successor := newTeammateFixture(store, fence, "successor")
	successor.request.AgentUID, successor.request.ServiceAccountUID = first.request.AgentUID, first.request.ServiceAccountUID
	successor.hold(t)
	held := successor.inspect(t)
	for _, action := range []string{teammateReleasePending, teammateRelease} {
		stale.Action = action
		_, err := store.ReconcileTeammateClaim(t.Context(), stale)
		if err != nil {
			requireTeammateRefused(t, err, "a stale "+action)
		}
		require.Equal(t, held, successor.inspect(t), "a stale %s leaves the successor's claim", action)
	}
}

func runTeammateAdmission(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("simultaneous first sends and a wake share one epoch", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		at := time.Now().UTC().Truncate(time.Minute)
		inputs := make([]storagev1.TeammateInput, concurrentCallers)
		const distinct = concurrentCallers / 2
		for caller := range inputs {
			if group := caller % distinct; group == 0 {
				inputs[caller] = f.wake(at)
			} else {
				inputs[caller] = f.message(fmt.Sprintf("key-%d", group), fmt.Sprintf("Question from sender group %d", group))
			}
		}
		receipts := make([]storagev1.TeammateReceipt, concurrentCallers)
		for caller, err := range runConcurrently(func(caller int) error {
			var err error
			receipts[caller], err = f.store.AdmitTeammateInput(t.Context(), inputs[caller])
			return err
		}) {
			require.NoError(t, err, "caller %d", caller)
		}
		entries := map[string]bool{}
		for caller, receipt := range receipts {
			require.NotEmpty(t, receipt.EntryID)
			require.Equal(t, receipts[caller%distinct].EntryID, receipt.EntryID, "one key has one entry")
			entries[receipt.EntryID] = true
		}
		require.Len(t, entries, distinct)

		listed := f.messages(t)
		require.Len(t, listed, distinct)
		wakes := 0
		for _, message := range listed {
			require.True(t, entries[message.EntryID])
			require.Equal(t, listed[0].Epoch, message.Epoch, "racing first inputs create one epoch")
			if message.Kind == teammateWakeKind {
				wakes++
			}
		}
		require.Equal(t, 1, wakes)
		require.EqualValues(t, distinct, f.inspect(t).Queued)

		_, err := f.store.AdmitTeammateInput(t.Context(), f.wake(at.Add(-time.Minute)))
		if err != nil && !errors.Is(err, storagev1.ErrCapacity) {
			requireTeammateRefused(t, err, "a second waiting wake")
		}
		require.EqualValues(t, distinct, f.inspect(t).Queued, "one scheduled wake waits at a time")

		for _, message := range listed {
			turn := f.startTurn(t)
			require.Equal(t, message.EntryID, turn.EntryID, "entries run oldest first")
			f.answer(t, turn, "Answer to "+message.EntryID)
		}
		f.requireNoWork(t)
	})

	t.Run("retries precede quota and changed content conflicts", func(t *testing.T) {
		store, fence := newStore(t)
		f := newTeammateFixture(store, fence, "installation")
		f.request.HourlyLimit = 2
		f.hold(t)
		first := f.admit(t, f.message("first", "Which checks failed?"))
		require.Equal(t, teammateQueued, first.State)
		require.Equal(t, first, f.admit(t, f.message("first", "Which checks failed?")))
		second := f.admit(t, f.message("second", "Which checks passed?"))
		require.NotEqual(t, first.EntryID, second.EntryID)

		before := f.inspect(t)
		_, err := store.AdmitTeammateInput(t.Context(), f.message("third", "Which checks are waiting?"))
		require.ErrorIs(t, err, storagev1.ErrCapacity)
		_, err = store.AdmitTeammateInput(t.Context(), f.message("first", "Which checks changed?"))
		requireTeammateMismatch(t, err, "a key reused with changed text")
		require.Equal(t, first, f.admit(t, f.message("first", "Which checks failed?")), "a retry is free once the quota is spent")
		require.Equal(t, before, f.inspect(t))

		listed := f.messages(t)
		require.Len(t, listed, 2)
		require.Equal(t, "Which checks failed?", listed[0].Text)
		require.Equal(t, "Which checks passed?", listed[1].Text)
		for _, message := range listed {
			require.Equal(t, teammateMessageKind, message.Kind)
			require.False(t, message.CreatedAt.IsZero())
		}

		answered := f.answer(t, f.startTurn(t), "Two checks failed.")
		require.Equal(t, first.EntryID, answered.EntryID)
		retried := f.admit(t, f.message("first", "Which checks failed?"))
		require.Equal(t, first.EntryID, retried.EntryID, "a retry after completion recovers the original entry")
		require.Equal(t, second.EntryID, f.claimTurn(t).EntryID, "a retry after completion queues nothing")
	})

	t.Run("a refused input leaves nothing", func(t *testing.T) {
		store, fence := newStore(t)
		f := newTeammateFixture(store, fence, "installation")
		f.request.HourlyLimit = 1
		f.hold(t)
		before := f.inspect(t)

		oversized := strings.Repeat("é", teammateFramedLimit/len("é")+1)
		_, err := store.AdmitTeammateInput(t.Context(), f.message("large", oversized))
		require.ErrorIs(t, err, storagev1.ErrTeammateInputTooLarge)
		require.Equal(t, before, f.inspect(t))

		for name, change := range teammateScopeChanges() {
			input := f.message("scoped", "Who may send this?")
			change(&input.TeammateScope)
			_, err := store.AdmitTeammateInput(t.Context(), input)
			requireTeammateRefused(t, err, "an input with "+name)
			require.Equal(t, before, f.inspect(t), name)
		}
		for name, stale := range staleTeammateFences(fence) {
			input := f.message("fenced", "Which controller admitted this?")
			input.Fence = stale
			_, err := store.AdmitTeammateInput(t.Context(), input)
			requireFenced(t, err)
			require.Equal(t, before, f.inspect(t), name)
		}
		unknown := f.message("unknown", "Which kind is this?")
		unknown.Kind = "unknown"
		_, err = store.AdmitTeammateInput(t.Context(), unknown)
		requireTeammateRefused(t, err, "an unknown input kind")
		require.Equal(t, before, f.inspect(t))
		require.Empty(t, f.messages(t))

		f.admit(t, f.message("large", "A shorter question."))
		require.Len(t, f.messages(t), 1, "refused inputs charge no quota and keep no key")
	})
}

func runTeammateIsolation(t *testing.T, newStore TeammateInboxFactory) {
	store, fence := newStore(t)
	left, right := newTeammateFixture(store, fence, "left"), newTeammateFixture(store, fence, "right")
	left.hold(t)
	right.hold(t)
	leftReceipt := left.admit(t, left.message("shared-key", "Left question"))
	rightReceipt := right.admit(t, right.message("shared-key", "Right question"))
	require.NotEqual(t, leftReceipt.EntryID, rightReceipt.EntryID, "a key belongs to one Teammate UID")

	leftTurn := left.startTurn(t)
	require.Equal(t, leftReceipt.EntryID, leftTurn.EntryID)
	rightTurn := right.startTurn(t)
	require.Equal(t, rightReceipt.EntryID, rightTurn.EntryID, "each Teammate has its own active turn")
	require.NotEqual(t, leftTurn.TaskName, rightTurn.TaskName)
	for _, request := range []storagev1.TeammateTurnRequest{
		right.turnRequest(teammateInspect, leftTurn),
		right.turnRequest(teammateReplay, leftTurn),
		right.stageRequest(leftTurn, "Misdirected answer"),
		right.finishRequest(leftTurn, teammateFailed),
	} {
		requireTeammateRefused(t, right.try(t.Context(), request), request.Action+" of another Teammate's entry")
	}
	rightReplay := right.replay(t, rightTurn)
	require.Equal(t, 1, teammateTextCount(rightReplay, "Right question"))
	require.Zero(t, teammateTextCount(rightReplay, "Left question"))
	left.answer(t, leftTurn, "Left answer")
	right.answer(t, rightTurn, "Right answer")

	leftMessages, rightMessages := left.messages(t), right.messages(t)
	for name, listed := range map[string][]storagev1.TeammateMessage{"Left": leftMessages, "Right": rightMessages} {
		require.Len(t, listed, 2)
		require.Equal(t, name+" question", listed[0].Text)
		require.Equal(t, name+" answer", listed[1].Text)
		require.Equal(t, listed[0].EntryID, listed[1].EntryID, "a reply names the entry it answers")
	}

	resumed, err := store.ListTeammateMessages(t.Context(), left.page(leftMessages[0].ID))
	require.NoError(t, err)
	require.Len(t, resumed.Messages, 1)
	require.Equal(t, leftMessages[1].ID, resumed.Messages[0].ID)
	_, err = store.ListTeammateMessages(t.Context(), right.page(leftMessages[0].ID))
	requireTeammateRefused(t, err, "a cursor from another Teammate")
	for name, change := range teammateScopeChanges() {
		request := left.page("")
		change(&request.TeammateScope)
		page, err := store.ListTeammateMessages(t.Context(), request)
		requireTeammateRefused(t, err, "a listing with "+name)
		require.Empty(t, page.Messages, name)
	}
}

func runTeammateTurns(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	f.requireNoWork(t)
	first := f.admit(t, f.message("first", "What failed first?"))
	second := f.admit(t, f.message("second", "What failed second?"))

	claimed := make([]storagev1.TeammateTurn, concurrentCallers)
	for caller, err := range runConcurrently(func(caller int) error {
		var err error
		claimed[caller], err = f.store.AdvanceTeammateTurn(t.Context(), f.turnRequest(teammateClaim, storagev1.TeammateTurn{}))
		return err
	}) {
		require.NoError(t, err, "caller %d", caller)
		require.Equal(t, first.EntryID, claimed[caller].EntryID, "the oldest entry is the only active turn")
		require.Equal(t, teammateClaimed, claimed[caller].State)
		require.Equal(t, claimed[0].TaskName, claimed[caller].TaskName)
		require.Equal(t, claimed[0].ClaimGeneration, claimed[caller].ClaimGeneration)
	}
	turn := claimed[0]
	require.NotEmpty(t, turn.TaskName)
	require.Equal(t, first.EntryID, f.inspect(t).ActiveEntryID)

	bind := f.bindRequest(turn)
	bound := f.advance(t, bind)
	require.Equal(t, teammateBound, bound.State)
	require.Equal(t, bind.TaskUID, f.advance(t, bind).TaskUID, "binding the same Task UID again recovers the binding")
	replacement := bind
	replacement.TaskUID = "task-replacement"
	require.ErrorIs(t, f.try(t.Context(), replacement), storagev1.ErrConflict)
	require.Equal(t, bind.TaskUID, f.inspectTurn(t, bound).TaskUID)

	running := f.advance(t, f.beginRequest(bound))
	require.Equal(t, teammateRunning, running.State)
	otherAttempt := f.beginRequest(bound)
	otherAttempt.AttemptID = "attempt-replacement"
	requireTeammateRefused(t, f.try(t.Context(), otherAttempt), "a second attempt")
	again := f.claimTurn(t)
	require.Equal(t, first.EntryID, again.EntryID)
	require.Equal(t, teammateRunning, again.State, "claiming returns the running turn without restarting it")
	require.Equal(t, running.AttemptID, again.AttemptID)
	require.Equal(t, running.ClaimGeneration, again.ClaimGeneration)
	require.Equal(t, f.inspectTurn(t, running), f.inspectTurn(t, storagev1.TeammateTurn{}), "the active turn is found by UID")

	f.answer(t, running, "The build failed first.")
	next := f.startTurn(t)
	require.Equal(t, second.EntryID, next.EntryID)
	require.NotEqual(t, turn.TaskName, next.TaskName)
	f.answer(t, next, "The tests failed second.")
	f.requireNoWork(t)
}

func runTeammateTurnEvidence(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("a write needs the exact turn", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		f.admit(t, f.message("question", "Which evidence is current?"))
		running := f.startTurn(t)
		before := f.inspectTurn(t, running)
		changes := map[string]func(*storagev1.TeammateTurnRequest){
			"another entry":            func(r *storagev1.TeammateTurnRequest) { r.EntryID = "entry-unknown" },
			"another claim generation": func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration++ },
			"another stop generation":  func(r *storagev1.TeammateTurnRequest) { r.StopGeneration++ },
			"another epoch":            func(r *storagev1.TeammateTurnRequest) { r.Epoch++ },
			"another Task UID":         func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "task-replacement" },
			"another attempt":          func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "attempt-replacement" },
		}
		for name, change := range teammateScopeChanges() {
			changes[name+" in the scope"] = func(r *storagev1.TeammateTurnRequest) { change(&r.TeammateScope) }
		}
		refuse := func(turn, want storagev1.TeammateTurn, base storagev1.TeammateTurnRequest) {
			for name, change := range changes {
				request := base
				change(&request)
				requireTeammateRefused(t, f.try(t.Context(), request), base.Action+" with "+name)
				require.Equal(t, want, f.inspectTurn(t, turn), "%s with %s", base.Action, name)
			}
			for name, stale := range staleTeammateFences(f.request.Fence) {
				request := base
				request.Fence = stale
				requireFenced(t, f.try(t.Context(), request))
				require.Equal(t, want, f.inspectTurn(t, turn), "%s with %s", base.Action, name)
			}
		}
		refuse(running, before, f.stageRequest(running, "Unauthorized answer"))
		staged := f.stageReply(t, running, "Authorized answer")
		refuse(staged, f.inspectTurn(t, staged), f.finishRequest(staged, teammateSucceeded))
		requireTeammateRefused(t, f.try(t.Context(), f.turnRequest(teammateAdopt, staged)), "adopting a live lease")
		require.Zero(t, teammateTextCount(f.messages(t), "answer"))

		f.finishTurn(t, staged, teammateSucceeded)
		listed := f.messages(t)
		require.Equal(t, 1, teammateTextCount(listed, "Authorized answer"))
		require.Zero(t, teammateTextCount(listed, "Unauthorized answer"))
	})

	for name, claimed := range map[string]string{
		"with the pinned soul digest": controlDigest("soul"),
		"without a soul digest":       "",
	} {
		t.Run("a claim "+name+" keeps its epoch and soul", func(t *testing.T) {
			f := heldTeammate(t, newStore)
			f.admit(t, f.message("first", "Which soul is pinned?"))
			f.admit(t, f.message("second", "Is it still pinned?"))
			first := f.startTurn(t)
			f.answer(t, first, "The first one.")

			claim := f.turnRequest(teammateClaim, storagev1.TeammateTurn{})
			claim.SoulDigest = claimed
			turn := f.advance(t, claim)
			require.Equal(t, first.Epoch, turn.Epoch)
			bound := f.advance(t, f.bindRequest(turn))
			before := f.inspectTurn(t, bound)
			pinned := f.soul
			for change, digest := range map[string]string{
				"edited": controlDigest("another soul"), "removed": controlDigest(""),
			} {
				f.soul = digest
				requireTeammateRefused(t, f.try(t.Context(), f.beginRequest(bound)), "a soul "+change+" after the claim")
				require.Equal(t, before, f.inspectTurn(t, bound), change)
			}
			f.soul = pinned
			require.Equal(t, teammateRunning, f.advance(t, f.beginRequest(bound)).State)
		})
	}

	for name, souls := range map[string][2]string{
		"an edited soul": {controlDigest("soul"), controlDigest("another soul")},
		"a removed soul": {controlDigest("soul"), controlDigest("")},
		"an added soul":  {controlDigest(""), controlDigest("soul")},
	} {
		t.Run(name+" starts a new epoch at the next claim", func(t *testing.T) {
			f := heldTeammate(t, newStore)
			f.soul = souls[0]
			f.admit(t, f.message("first", "Which soul answers first?"))
			second := f.admit(t, f.message("second", "Which soul answers second?"))
			third := f.admit(t, f.message("third", "Which soul answers third?"))
			first := f.startTurn(t)
			require.Equal(t, souls[0], first.SoulDigest)
			f.answer(t, first, "The first one.")

			f.soul = souls[1]
			rotated := f.startTurn(t)
			require.Equal(t, second.EntryID, rotated.EntryID, "rotation consumes no waiting entry")
			require.Greater(t, rotated.Epoch, first.Epoch)
			require.Equal(t, souls[1], rotated.SoulDigest)
			replayed := f.replay(t, rotated)
			require.Equal(t, 1, teammateTextCount(replayed, "Which soul answers second?"))
			require.Zero(t, teammateTextCount(replayed, "Which soul answers first?"))
			require.Zero(t, teammateTextCount(replayed, "The first one."))
			f.answer(t, rotated, "The second one.")

			next := f.startTurn(t)
			require.Equal(t, third.EntryID, next.EntryID)
			require.Equal(t, rotated.Epoch, next.Epoch, "an unchanged soul keeps the epoch")
			require.Equal(t, 1, teammateTextCount(f.replay(t, next), "The second one."))
		})
	}
}

func runTeammateReplay(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	f.admit(t, f.message("report", "Write the report."))
	report := f.startTurn(t)
	f.admit(t, f.message("follow-up", "Explain the failure."))
	f.admit(t, f.message("later", "Suggest a repair."))

	replayed := f.replay(t, report)
	require.Equal(t, 1, teammateTextCount(replayed, "Write the report."))
	require.Zero(t, teammateTextCount(replayed, "Explain the failure."), "a queued successor is not replayed")
	require.Zero(t, teammateTextCount(replayed, "Suggest a repair."))
	f.answer(t, report, "Deployment checks failed.")

	followUp := f.startTurn(t)
	replayed = f.replay(t, followUp)
	require.Equal(t, 1, teammateTextCount(replayed, "Write the report."))
	require.Equal(t, 1, teammateTextCount(replayed, "Deployment checks failed."), "a reply committed after the input arrived is replayed")
	require.Equal(t, 1, teammateTextCount(replayed, "Explain the failure."))
	require.Zero(t, teammateTextCount(replayed, "Suggest a repair."), "a later input stays hidden although it was appended before the reply")
	f.answer(t, followUp, "The configuration changed.")

	last := f.startTurn(t)
	replayed = f.replay(t, last)
	for _, text := range []string{
		"Write the report.", "Deployment checks failed.", "Explain the failure.", "The configuration changed.", "Suggest a repair.",
	} {
		require.Equal(t, 1, teammateTextCount(replayed, text), text)
	}
}

func runTeammateOutcomes(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("a completion is recorded once", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		f.admit(t, f.message("question", "Did it finish?"))
		running := f.startTurn(t)
		requireTeammateRefused(t, f.try(t.Context(), f.finishRequest(running, teammateSucceeded)), "success without a staged reply")
		staged := f.stageReply(t, running, "It finished.")
		require.Zero(t, teammateTextCount(f.messages(t), "It finished."), "a staged reply is private until its turn finishes")

		finish := f.finishRequest(staged, teammateSucceeded)
		for caller, err := range runConcurrently(func(int) error { return f.try(t.Context(), finish) }) {
			require.NoError(t, err, "caller %d", caller)
		}
		completed := f.inspectTurn(t, staged)
		require.Equal(t, teammateCompleted, completed.State)
		require.Equal(t, teammateSucceeded, completed.Outcome)
		requireTeammateMismatch(t, f.try(t.Context(), f.finishRequest(staged, teammateFailed)), "a different outcome")
		requireTeammateRefused(t, f.try(t.Context(), f.stageRequest(running, "It never finished.")), "staging a completed entry")
		require.Equal(t, completed, f.inspectTurn(t, staged))

		listed := f.messages(t)
		require.Len(t, listed, 2)
		require.Equal(t, 1, teammateTextCount(listed, "It finished."))
		f.requireNoWork(t)
	})

	for _, outcome := range []string{teammateFailed, teammateInterrupted, teammateCancelled} {
		t.Run(outcome+" discards the staged reply", func(t *testing.T) {
			f := heldTeammate(t, newStore)
			f.admit(t, f.message("first", "Did it finish?"))
			f.admit(t, f.message("second", "What happened next?"))
			staged := f.stageReply(t, f.startTurn(t), "Discarded answer")
			f.finishTurn(t, staged, outcome)
			require.Equal(t, outcome, f.inspectTurn(t, staged).Outcome)
			require.Zero(t, teammateTextCount(f.messages(t), "Discarded answer"))

			next := f.startTurn(t)
			require.NotEqual(t, staged.EntryID, next.EntryID, "a completed entry is not reclaimed")
			require.Zero(t, teammateTextCount(f.replay(t, next), "Discarded answer"))
			f.finishTurn(t, next, outcome)
			f.requireNoWork(t)
		})
	}
}

func runTeammateAdoption(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	f.lease = teammateShortLease
	f.admit(t, f.message("question", "Who recovers this turn?"))
	staged := f.stageReply(t, f.startTurn(t), "The new claimant.")

	f.lease = time.Minute
	adopt := f.turnRequest(teammateAdopt, staged)
	var adopted storagev1.TeammateTurn
	for deadline := time.Now().Add(teammateAdoptionWindow); ; time.Sleep(100 * time.Millisecond) {
		var err error
		if adopted, err = f.store.AdvanceTeammateTurn(t.Context(), adopt); err == nil {
			break
		}
		requireTeammateRefused(t, err, "adopting before the lease expires")
		require.True(t, time.Now().Before(deadline), "the expired turn was never adopted: %v", err)
	}
	require.Equal(t, staged.EntryID, adopted.EntryID)
	require.Equal(t, staged.TaskUID, adopted.TaskUID)
	require.Equal(t, staged.AttemptID, adopted.AttemptID, "adoption keeps the recorded attempt")
	require.Equal(t, teammateStaged, adopted.State)
	require.Greater(t, adopted.ClaimGeneration, staged.ClaimGeneration)
	f.refuseTurnHistory(t, adopted, "after adopting a staged reply")

	requireTeammateRefused(t, f.try(t.Context(), f.finishRequest(staged, teammateSucceeded)), "a completion from the lost claim")
	require.Zero(t, teammateTextCount(f.messages(t), "The new claimant."))
	f.finishTurn(t, adopted, teammateSucceeded)
	require.Equal(t, 1, teammateTextCount(f.messages(t), "The new claimant."))
	f.requireNoWork(t)
}

func runTeammateSuspension(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("suspending stops old work and resuming starts fresh", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		f.admit(t, f.message("kept", "What was answered?"))
		f.answer(t, f.startTurn(t), "Kept answer")
		active := f.admit(t, f.message("active", "What is running?"))
		staged := f.stageReply(t, f.startTurn(t), "Late answer")
		waiting := f.admit(t, f.message("waiting", "What is waiting?"))
		f.admit(t, f.wake(time.Now().UTC().Truncate(time.Minute)))

		stopped := f.claim.StopGeneration
		require.Greater(t, f.reconcile(t, teammateSuspend).StopGeneration, stopped)
		claim := f.inspect(t)
		require.Equal(t, active.EntryID, claim.ActiveEntryID, "active work stays recorded until it settles")
		require.Zero(t, claim.Queued, "suspending answers every waiting entry")
		requireTeammateRefused(t, f.try(t.Context(), f.finishRequest(staged, teammateSucceeded)), "a result after suspension")
		f.finishTurn(t, f.inspectTurn(t, staged), teammateCancelled)
		claim = f.inspect(t)
		require.Equal(t, teammateSuspended, claim.State)
		require.Empty(t, claim.ActiveEntryID)

		retried := f.admit(t, f.message("waiting", "What is waiting?"))
		require.Equal(t, waiting.EntryID, retried.EntryID)
		require.NotEqual(t, teammateQueued, retried.State)
		require.NotEqual(t, teammateQueued, f.admit(t, f.message("during", "Is anyone there?")).State)
		require.Zero(t, f.inspect(t).Queued)
		requireTeammateRefused(t, f.try(t.Context(), f.turnRequest(teammateClaim, storagev1.TeammateTurn{})), "a turn while suspended")

		require.Equal(t, teammateHeld, f.reconcile(t, teammateResume).State)
		f.requireNoWork(t)
		fresh := f.admit(t, f.message("fresh", "Can you continue?"))
		turn := f.startTurn(t)
		require.Equal(t, fresh.EntryID, turn.EntryID)
		f.answer(t, turn, "Fresh answer")
		listed := f.messages(t)
		require.Equal(t, 1, teammateTextCount(listed, "Kept answer"))
		require.Equal(t, 1, teammateTextCount(listed, "Fresh answer"))
		require.Zero(t, teammateTextCount(listed, "Late answer"))
	})

	t.Run("a completion racing suspension commits wholly or not at all", func(t *testing.T) {
		store, fence := newStore(t)
		const rounds = 4
		for round := range rounds {
			f := newTeammateFixture(store, fence, fmt.Sprintf("racing-%d", round))
			f.hold(t)
			f.admit(t, f.message("question", "Which came first?"))
			staged := f.stageReply(t, f.startTurn(t), "The answer.")
			finish, suspend := f.finishRequest(staged, teammateSucceeded), f.claimRequest(teammateSuspend)
			var suspended storagev1.TeammateClaim
			errs := runConcurrently(func(caller int) error {
				var err error
				switch caller {
				case 0:
					err = f.try(t.Context(), finish)
				case 1:
					suspended, err = store.ReconcileTeammateClaim(t.Context(), suspend)
				default:
					_, err = f.lookup(t.Context())
				}
				return err
			})
			for caller, err := range errs[1:] {
				require.NoError(t, err, "round %d caller %d", round, caller+1)
			}
			f.claim = suspended
			want := 1
			if errs[0] != nil {
				requireTeammateRefused(t, errs[0], "a completion that lost to suspension")
				f.finishTurn(t, f.inspectTurn(t, staged), teammateCancelled)
				want = 0
			}
			require.Equal(t, want, teammateTextCount(f.messages(t), "The answer."), "round %d", round)
			claim := f.inspect(t)
			require.Equal(t, teammateSuspended, claim.State, "round %d", round)
			require.Empty(t, claim.ActiveEntryID, "round %d", round)
		}
	})
}

func runTeammateRotation(t *testing.T, newStore TeammateInboxFactory) {
	store, fence := newStore(t)
	f := newTeammateFixture(store, fence, "installation")
	f.request.RotateAtMessages, f.request.RetainEpochs = 4, 1
	f.hold(t)
	question := func(i int) storagev1.TeammateInput {
		return f.message(fmt.Sprintf("key-%02d", i), fmt.Sprintf("Question %02d.", i))
	}
	const waiting, maxTurns, wantEpochs = 2, 24, 3
	receipts := make([]storagev1.TeammateReceipt, 0, maxTurns+waiting)
	for i := range waiting {
		receipts = append(receipts, f.admit(t, question(i)))
	}
	first := f.messages(t)[0]
	require.Equal(t, receipts[0].EntryID, first.EntryID)

	epochs := map[int64]bool{}
	var current int64
	for i := 0; i < maxTurns && len(epochs) < wantEpochs; i++ {
		receipts = append(receipts, f.admit(t, question(i+waiting)))
		turn := f.startTurn(t)
		require.Equal(t, receipts[i].EntryID, turn.EntryID, "rotation keeps waiting entries in order")
		require.GreaterOrEqual(t, turn.Epoch, current, "an epoch number is never reused")
		current = turn.Epoch
		epochs[current] = true
		replayed := f.replay(t, turn)
		require.Equal(t, 1, teammateTextCount(replayed, question(i).Text), "turn %d receives its input intact", i)
		for later := i + 1; later <= i+waiting; later++ {
			require.Zero(t, teammateTextCount(replayed, question(later).Text), "turn %d sees no queued input", i)
		}
		f.answer(t, turn, fmt.Sprintf("Answer %02d.", i))
	}
	require.Len(t, epochs, wantEpochs, "the conversation rotated within %d turns", maxTurns)

	_, err := store.ListTeammateMessages(t.Context(), f.page(first.ID))
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
	retained := f.messages(t)
	require.NotEmpty(t, retained)
	require.Zero(t, teammateTextCount(retained, question(0).Text), "text beyond the retained epochs is purged")

	before := f.inspect(t)
	require.EqualValues(t, waiting, before.Queued)
	require.Equal(t, receipts[0].EntryID, f.admit(t, question(0)).EntryID, "deduplication outlives the purged text")
	changed := question(0)
	changed.Text = "Changed after rotation."
	_, err = store.AdmitTeammateInput(t.Context(), changed)
	requireTeammateMismatch(t, err, "a rotated key reused with changed text")
	require.Equal(t, before, f.inspect(t))
}

func runTeammateRetirement(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	f.admit(t, f.message("answered", "What was kept?"))
	answered := f.answer(t, f.startTurn(t), "Private answer")
	f.admit(t, f.message("active", "What is running?"))
	staged := f.stageReply(t, f.startTurn(t), "Unpublished answer")
	f.admit(t, f.message("waiting", "What is waiting?"))
	late := f.finishRequest(staged, teammateSucceeded)

	require.Equal(t, teammateRetiring, f.reconcile(t, teammateRetire).State)
	requireClosed := func(what string) {
		t.Helper()
		page, err := f.store.ListTeammateMessages(t.Context(), f.page(""))
		requireTeammateRefused(t, err, "a listing "+what)
		require.Empty(t, page.Messages)
		_, err = f.store.AdmitTeammateInput(t.Context(), f.message("closed", "Is anyone there?"))
		requireTeammateRefused(t, err, "an input "+what)
	}
	requireClosed("after retirement")
	requireTeammateRefused(t, f.try(t.Context(), late), "a result after retirement")
	f.finishTurn(t, f.inspectTurn(t, staged), teammateCancelled)
	requireTeammateRefused(t, f.try(t.Context(), f.turnRequest(teammateClaim, storagev1.TeammateTurn{})), "a turn after retirement")

	retiring := f.inspect(t)
	require.Empty(t, retiring.ActiveEntryID)
	require.Zero(t, retiring.Queued, "retirement expires queued entries")
	_, err := f.store.ReconcileTeammateClaim(t.Context(), f.claimRequest(teammateRelease))
	requireTeammateRefused(t, err, "releasing a claim whose private records remain")
	require.Equal(t, retiring, f.inspect(t))

	for range 2 {
		_, err = f.store.ReconcileTeammateClaim(t.Context(), f.claimRequest(teammatePurge))
		require.NoError(t, err, "purging is idempotent")
	}
	requireClosed("after the purge")
	for _, turn := range []storagev1.TeammateTurn{answered, staged} {
		requireTeammateRefused(t, f.try(t.Context(), f.turnRequest(teammateInspect, turn)), "a purged entry")
	}
	release := f.claimRequest(teammateRelease)
	_, err = f.store.ReconcileTeammateClaim(t.Context(), release)
	require.NoError(t, err)
	_, err = f.lookup(t.Context())
	require.ErrorIs(t, err, storagev1.ErrNotFound)

	successor := newTeammateFixture(f.store, f.request.Fence, "successor")
	successor.request.AgentUID, successor.request.ServiceAccountUID = f.request.AgentUID, f.request.ServiceAccountUID
	successor.hold(t)
	require.Empty(t, successor.messages(t), "a replacement starts empty")
	held := successor.inspect(t)
	_, err = f.store.ReconcileTeammateClaim(t.Context(), release)
	if err != nil {
		requireTeammateRefused(t, err, "a repeated release")
	}
	requireTeammateRefused(t, f.try(t.Context(), late), "an old completion")
	late.TeammateScope = successor.scope()
	requireTeammateRefused(t, f.try(t.Context(), late), "an old completion under the replacement's scope")
	require.Equal(t, held, successor.inspect(t))

	fresh := successor.admit(t, successor.message("answered", "What was kept?"))
	require.NotEqual(t, answered.EntryID, fresh.EntryID, "a replacement recovers no old receipt")
	turn := successor.startTurn(t)
	require.Equal(t, fresh.EntryID, turn.EntryID)
	require.Zero(t, teammateTextCount(successor.replay(t, turn), "Private answer"))
	successor.answer(t, turn, "Nothing was kept.")
	require.Len(t, successor.messages(t), 2)
}

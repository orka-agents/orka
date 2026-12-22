package storagetest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type TeammateInboxReopen func(
	t *testing.T, store storagev1.TeammateInboxStore, fence storagev1.ControllerEpochFence,
) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence)

const (
	teammateEventKind      = "event"
	teammateEventKeyDomain = "teammate-event"
	teammateEventSource    = "builds.example.org"
	teammateEventType      = "build.failed"
	teammateEventText      = `Event subscription "builds" fired. Follow your charter.`
	teammateEventAmple     = 100
	teammateEventMaxTurns  = 12
)

func RunTeammateEvents(t *testing.T, newStore TeammateInboxFactory, reopen TeammateInboxReopen) {
	t.Helper()
	require.NotNil(t, reopen, "Teammate event conformance needs a way to reopen the store")
	for _, family := range []struct {
		name string
		run  func(t *testing.T, newStore TeammateInboxFactory)
	}{
		{"identity", runTeammateEventIdentity},
		{"validation", runTeammateEventValidation},
		{"authority", runTeammateEventAuthority},
		{"waiting", runTeammateEventWaiting},
		{"limits", runTeammateEventLimits},
		{"schedule", runTeammateEventSchedule},
		{"suspension", runTeammateEventSuspension},
		{"replay", runTeammateEventReplay},
	} {
		t.Run(family.name, func(t *testing.T) { family.run(t, newStore) })
	}
	t.Run("durability", func(t *testing.T) { runTeammateEventDurability(t, newStore, reopen) })
}

func (f *teammateFixture) event(id string) storagev1.TeammateInput {
	return storagev1.TeammateInput{
		TeammateScope: f.scope(), Kind: teammateEventKind,
		EventActiveUntil: time.Now().UTC().Add(time.Hour), Text: teammateEventText,
		Key: storagev1.CanonicalControlID(teammateEventKeyDomain, teammateEventSource, teammateEventType, id),
	}
}

func (f *teammateFixture) admitQueued(t *testing.T, input storagev1.TeammateInput) storagev1.TeammateReceipt {
	t.Helper()
	receipt := f.admit(t, input)
	require.Equal(t, teammateQueued, receipt.State)
	return receipt
}

func (f *teammateFixture) refuseEvent(t *testing.T, input storagev1.TeammateInput, want error) {
	t.Helper()
	claim, messages := f.inspect(t), f.messages(t)
	receipt, err := f.store.AdmitTeammateInput(t.Context(), input)
	require.ErrorIs(t, err, want)
	require.NotErrorIs(t, err, storagev1.ErrFenced)
	require.NotErrorIs(t, err, storagev1.ErrDuplicateMismatch)
	require.Zero(t, receipt)
	require.Equal(t, claim, f.inspect(t), "a refused event changes no claim or queue")
	require.Equal(t, messages, f.messages(t), "a refused event appends nothing")
}

func (f *teammateFixture) answerEntry(t *testing.T, receipt storagev1.TeammateReceipt) {
	t.Helper()
	turn := f.startTurn(t)
	require.Equal(t, receipt.EntryID, turn.EntryID)
	f.answer(t, turn, "Answer to "+receipt.EntryID)
}

func (f *teammateFixture) requireRecordedEvent(t *testing.T, input storagev1.TeammateInput, original storagev1.TeammateReceipt) {
	t.Helper()
	claim, messages := f.inspect(t), f.messages(t)
	retried := f.admit(t, input)
	require.Equal(t, original.EntryID, retried.EntryID, "a duplicate recovers the original entry")
	require.NotEqual(t, teammateQueued, retried.State, "a settled event is not queued again")
	require.Equal(t, claim, f.inspect(t))
	require.Equal(t, messages, f.messages(t))
}

func (f *teammateFixture) reopen(t *testing.T, reopen TeammateInboxReopen) {
	t.Helper()
	claim, messages := f.inspect(t), f.messages(t)
	f.store, f.request.Fence = reopen(t, f.store, f.request.Fence)
	require.Equal(t, claim, f.inspect(t), "the claim survives reopening")
	require.Equal(t, messages, f.messages(t), "the conversation survives reopening")
}

func runTeammateEventIdentity(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("concurrent duplicates share one entry", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		input := f.event("build-1")
		receipts := make([]storagev1.TeammateReceipt, concurrentCallers)
		for caller, err := range runConcurrently(func(caller int) error {
			var err error
			receipts[caller], err = f.store.AdmitTeammateInput(t.Context(), input)
			return err
		}) {
			require.NoError(t, err, "caller %d", caller)
			require.NotEmpty(t, receipts[caller].EntryID)
			require.Equal(t, teammateQueued, receipts[caller].State)
			require.Equal(t, receipts[0], receipts[caller])
		}
		require.EqualValues(t, 1, f.inspect(t).Queued)
		listed := f.messages(t)
		require.Len(t, listed, 1)
		require.Equal(t, receipts[0].EntryID, listed[0].EntryID)
		require.Equal(t, teammateEventKind, listed[0].Kind)
		require.Equal(t, teammateEventText, listed[0].Text)
		require.False(t, listed[0].CreatedAt.IsZero())

		f.answerEntry(t, receipts[0])
		f.requireRecordedEvent(t, input, receipts[0])
		f.requireNoWork(t)
	})

	t.Run("a duplicate never replaces the recorded input", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		original := f.admitQueued(t, f.event("build-1"))
		before := f.messages(t)
		changed := f.event("build-1")
		changed.Text = `Event subscription "renamed" fired. Follow your charter.`
		receipt, err := f.store.AdmitTeammateInput(t.Context(), changed)
		if err != nil {
			requireTeammateMismatch(t, err, "an event key reused with changed text")
		} else {
			require.Equal(t, original, receipt)
		}
		require.Equal(t, before, f.messages(t))
		require.EqualValues(t, 1, f.inspect(t).Queued)
		require.Equal(t, original, f.admit(t, f.event("build-1")))
	})

	t.Run("an owner message with the same key is separate", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		input := f.event("build-1")
		message := f.message(input.Key, input.Text)
		event, sent := f.admitQueued(t, input), f.admitQueued(t, message)
		require.NotEqual(t, event.EntryID, sent.EntryID)
		require.Equal(t, event, f.admit(t, input))
		require.Equal(t, sent, f.admit(t, message))
		listed := f.messages(t)
		require.Len(t, listed, 2)
		require.Equal(t, teammateEventKind, listed[0].Kind)
		require.Equal(t, teammateMessageKind, listed[1].Kind)
	})

	t.Run("each Teammate has its own receipts", func(t *testing.T) {
		store, fence := newStore(t)
		left, right := newTeammateFixture(store, fence, "left"), newTeammateFixture(store, fence, "right")
		left.hold(t)
		right.hold(t)
		leftReceipt := left.admitQueued(t, left.event("build-1"))
		rightReceipt := right.admitQueued(t, right.event("build-1"))
		require.NotEqual(t, leftReceipt.EntryID, rightReceipt.EntryID)
		require.Len(t, left.messages(t), 1)
		require.Len(t, right.messages(t), 1)
	})
}

func runTeammateEventValidation(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	for name, change := range map[string]func(*storagev1.TeammateInput){
		"no key":                       func(i *storagev1.TeammateInput) { i.Key = "" },
		"a control character in a key": func(i *storagev1.TeammateInput) { i.Key += "\n" },
		"an oversized key": func(i *storagev1.TeammateInput) {
			i.Key = strings.Repeat("k", storagev1.MaxControlIdentifierBytes+1)
		},
		"blank text":      func(i *storagev1.TeammateInput) { i.Text = " " },
		"no expiry":       func(i *storagev1.TeammateInput) { i.EventActiveUntil = time.Time{} },
		"a schedule time": func(i *storagev1.TeammateInput) { i.ScheduledAt = time.Now().UTC() },
	} {
		t.Run(name, func(t *testing.T) {
			input := f.event("build-1")
			change(&input)
			f.refuseEvent(t, input, storagev1.ErrValidation)
		})
	}
	expired := f.event("build-1")
	expired.EventActiveUntil = time.Unix(1, 0).UTC()
	f.refuseEvent(t, expired, storagev1.ErrConflict)
	oversized := f.event("build-1")
	oversized.Text = strings.Repeat("x", teammateFramedLimit)
	f.refuseEvent(t, oversized, storagev1.ErrTeammateInputTooLarge)
	f.admitQueued(t, f.event("build-1"))
}

func runTeammateEventAuthority(t *testing.T, newStore TeammateInboxFactory) {
	store, fence := newStore(t)
	f := newTeammateFixture(store, fence, "installation")
	f.reconcile(t, teammateReserve)
	_, err := store.AdmitTeammateInput(t.Context(), f.event("build-1"))
	requireTeammateRefused(t, err, "an event before activation")
	f.reconcile(t, teammateActivate)

	before := f.inspect(t)
	for name, change := range teammateScopeChanges() {
		input := f.event("build-1")
		change(&input.TeammateScope)
		_, err := store.AdmitTeammateInput(t.Context(), input)
		requireTeammateRefused(t, err, "an event with "+name)
		require.Equal(t, before, f.inspect(t), name)
	}
	for name, stale := range staleTeammateFences(fence) {
		input := f.event("build-1")
		input.Fence = stale
		_, err := store.AdmitTeammateInput(t.Context(), input)
		requireFenced(t, err)
		require.Equal(t, before, f.inspect(t), name)
	}
	require.Empty(t, f.messages(t))
	f.admitQueued(t, f.event("build-1"))

	f.reconcile(t, teammateRetire)
	_, err = store.AdmitTeammateInput(t.Context(), f.event("build-2"))
	requireTeammateRefused(t, err, "an event after retirement")
	require.Zero(t, f.inspect(t).Queued)
}

func runTeammateEventWaiting(t *testing.T, newStore TeammateInboxFactory) {
	t.Run("one of several concurrent events waits", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		inputs := make([]storagev1.TeammateInput, concurrentCallers)
		receipts := make([]storagev1.TeammateReceipt, concurrentCallers)
		for caller := range inputs {
			inputs[caller] = f.event(fmt.Sprintf("build-%d", caller))
		}
		winner := requireOneWinner(t, runConcurrently(func(caller int) error {
			var err error
			receipts[caller], err = f.store.AdmitTeammateInput(t.Context(), inputs[caller])
			return err
		}), storagev1.ErrCapacity)
		require.EqualValues(t, 1, f.inspect(t).Queued)
		require.Len(t, f.messages(t), 1)

		loser := (winner + 1) % concurrentCallers
		f.refuseEvent(t, inputs[loser], storagev1.ErrCapacity)
		require.Equal(t, receipts[winner], f.admit(t, inputs[winner]), "a duplicate is recovered while the slot is taken")

		turn := f.startTurn(t)
		require.Equal(t, receipts[winner].EntryID, turn.EntryID)
		retried := f.admitQueued(t, inputs[loser])
		require.NotEqual(t, receipts[winner].EntryID, retried.EntryID, "a refused event kept no receipt")
		f.answer(t, turn, "The first build failed.")
		f.answerEntry(t, retried)
		f.requireNoWork(t)
	})

	t.Run("a scheduled wake holds the slot", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		wake := f.admitQueued(t, f.wake(time.Now().UTC().Truncate(time.Minute)))
		f.refuseEvent(t, f.event("build-1"), storagev1.ErrCapacity)
		f.answerEntry(t, wake)
		f.answerEntry(t, f.admitQueued(t, f.event("build-1")))
		f.requireNoWork(t)
	})

	t.Run("an event holds the slot", func(t *testing.T) {
		f := heldTeammate(t, newStore)
		event := f.admitQueued(t, f.event("build-1"))
		receipt, err := f.store.AdmitTeammateInput(t.Context(), f.wake(time.Now().UTC().Truncate(time.Minute)))
		if err != nil {
			require.ErrorIs(t, err, storagev1.ErrCapacity)
		}
		require.Empty(t, receipt.EntryID)
		require.EqualValues(t, 1, f.inspect(t).Queued)
		message := f.admitQueued(t, f.message("question", "Which build failed?"))
		f.answerEntry(t, event)
		f.answerEntry(t, message)
		f.requireNoWork(t)
	})
}

func runTeammateEventLimits(t *testing.T, newStore TeammateInboxFactory) {
	for name, limits := range map[string]struct{ hourly, daily int64 }{
		"hourly": {hourly: 2, daily: teammateEventAmple},
		"daily":  {hourly: teammateEventAmple, daily: 2},
	} {
		t.Run(name, func(t *testing.T) {
			store, fence := newStore(t)
			f := newTeammateFixture(store, fence, "installation")
			f.request.HourlyLimit = 1
			f.request.WakeHourlyLimit, f.request.WakeDailyLimit = limits.hourly, limits.daily
			f.hold(t)
			first := f.admitQueued(t, f.event("build-1"))
			f.answerEntry(t, first)
			f.answerEntry(t, f.admitQueued(t, f.wake(time.Now().UTC().Truncate(time.Minute))))

			for range 2 {
				f.refuseEvent(t, f.event("build-2"), storagev1.ErrCapacity)
			}
			f.requireRecordedEvent(t, f.event("build-1"), first)
			f.answerEntry(t, f.admitQueued(t, f.message("question", "Which build failed?")))
			f.requireNoWork(t)
		})
	}

	t.Run("owner messages leave the wake limit alone", func(t *testing.T) {
		store, fence := newStore(t)
		f := newTeammateFixture(store, fence, "installation")
		f.request.HourlyLimit, f.request.WakeHourlyLimit = 1, 1
		f.hold(t)
		f.answerEntry(t, f.admitQueued(t, f.message("question", "Which build failed?")))
		f.answerEntry(t, f.admitQueued(t, f.event("build-1")))
		f.requireNoWork(t)
	})
}

func runTeammateEventSchedule(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	f.answerEntry(t, f.admitQueued(t, f.event("build-1")))
	earlier := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	first := f.admitQueued(t, f.wake(earlier))
	f.answerEntry(t, first)
	f.answerEntry(t, f.admitQueued(t, f.event("build-2")))
	f.answerEntry(t, f.admitQueued(t, f.wake(earlier.Add(30*time.Second))))
	require.Equal(t, first.EntryID, f.admit(t, f.wake(earlier)).EntryID)
	f.requireNoWork(t)
}

func runTeammateEventSuspension(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	dropped := f.admitQueued(t, f.event("build-1"))
	require.Equal(t, teammateSuspended, f.reconcile(t, teammateSuspend).State)
	require.Zero(t, f.inspect(t).Queued, "suspending drops a waiting event")
	f.requireRecordedEvent(t, f.event("build-1"), dropped)
	for range 2 {
		f.refuseEvent(t, f.event("build-2"), storagev1.ErrConflict)
	}

	require.Equal(t, teammateHeld, f.reconcile(t, teammateResume).State)
	f.requireNoWork(t)
	f.requireRecordedEvent(t, f.event("build-1"), dropped)
	fresh := f.admitQueued(t, f.event("build-2"))
	require.NotEqual(t, dropped.EntryID, fresh.EntryID)
	f.answerEntry(t, fresh)
	f.requireNoWork(t)
}

func runTeammateEventReplay(t *testing.T, newStore TeammateInboxFactory) {
	f := heldTeammate(t, newStore)
	question := f.admitQueued(t, f.message("question", "Which build is running?"))
	event := f.admitQueued(t, f.event("build-1"))
	turn := f.startTurn(t)
	require.Equal(t, question.EntryID, turn.EntryID)
	require.Zero(t, teammateTextCount(f.replay(t, turn), teammateEventText), "a waiting event stays hidden")
	f.answer(t, turn, "The nightly build.")

	turn = f.startTurn(t)
	require.Equal(t, event.EntryID, turn.EntryID)
	replayed := f.replay(t, turn)
	require.Equal(t, 1, teammateTextCount(replayed, teammateEventText))
	for _, message := range replayed {
		require.Equal(t, message.EntryID == event.EntryID, message.Kind == teammateEventKind)
	}
	f.answer(t, turn, "The nightly build failed.")

	f.admitQueued(t, f.message("follow-up", "Why did it fail?"))
	turn = f.startTurn(t)
	replayed = f.replay(t, turn)
	require.Equal(t, 1, teammateTextCount(replayed, teammateEventText))
	require.Equal(t, 1, teammateTextCount(replayed, "The nightly build failed."))
	f.answer(t, turn, "A test timed out.")
	f.requireNoWork(t)
}

func runTeammateEventDurability(t *testing.T, newStore TeammateInboxFactory, reopen TeammateInboxReopen) {
	store, fence := newStore(t)
	f := newTeammateFixture(store, fence, "installation")
	f.request.RotateAtMessages, f.request.RetainEpochs = 2, 1
	f.hold(t)
	original := f.admitQueued(t, f.event("build-1"))
	f.refuseEvent(t, f.event("build-2"), storagev1.ErrCapacity)

	f.reopen(t, reopen)
	require.Equal(t, original, f.admit(t, f.event("build-1")), "a waiting event keeps its receipt")
	require.EqualValues(t, 1, f.inspect(t).Queued)
	f.answerEntry(t, original)

	f.reopen(t, reopen)
	f.requireRecordedEvent(t, f.event("build-1"), original)
	f.requireNoWork(t)

	for i := 0; i < teammateEventMaxTurns && teammateTextCount(f.messages(t), teammateEventText) > 0; i++ {
		f.answerEntry(t, f.admitQueued(t, f.message(fmt.Sprintf("key-%d", i), fmt.Sprintf("Question %d.", i))))
	}
	require.Zero(t, teammateTextCount(f.messages(t), teammateEventText), "rotation purges the event text")
	f.reopen(t, reopen)
	f.requireRecordedEvent(t, f.event("build-1"), original)
	f.requireNoWork(t)

	accepted := f.admitQueued(t, f.event("build-2"))
	require.NotEqual(t, original.EntryID, accepted.EntryID, "an event refused before reopening kept no receipt")
	f.answerEntry(t, accepted)
	f.requireNoWork(t)
}

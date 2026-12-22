package sqlite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
)

const commandEventStatusProcessed = "processed"

type commandEventFixture struct {
	t    *testing.T
	s    *Store
	now  time.Time
	next int
}

func newCommandEventFixture(t *testing.T, s *Store) *commandEventFixture {
	t.Helper()
	return &commandEventFixture{t: t, s: s, now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
}

func (f *commandEventFixture) event(mutations ...func(*store.CommandEvent)) *store.CommandEvent {
	f.next++
	id := fmt.Sprintf("command-%03d", f.next)
	event := &store.CommandEvent{
		ID: id, MonitorNamespace: "demo", MonitorName: "orka", Kind: "issue", Number: int64(f.next),
		Source: commandEventSourceComment, CommentID: id, DedupeKey: id, Author: "maintainer",
		Command: "ask", Intent: "ask", Status: commandEventStatusAccepted, CreatedAt: f.now,
	}
	for _, mutate := range mutations {
		mutate(event)
	}
	return event
}

func (f *commandEventFixture) admit(mutations ...func(*store.CommandEvent)) *store.CommandEvent {
	f.t.Helper()
	event := f.event(mutations...)
	require.NoError(f.t, f.s.CreateCommandEvent(f.t.Context(), event))
	return event
}

func (f *commandEventFixture) refuse(mutations ...func(*store.CommandEvent)) {
	f.t.Helper()
	event := f.event(mutations...)
	require.ErrorIs(f.t, f.s.CreateCommandEvent(f.t.Context(), event), store.ErrCapacity)
	f.requireAbsent(event)
}

func (f *commandEventFixture) requireAbsent(event *store.CommandEvent) {
	f.t.Helper()
	_, err := f.s.GetCommandEvent(f.t.Context(), event.MonitorNamespace, event.ID)
	require.ErrorIs(f.t, err, store.ErrNotFound, "a refused command leaves no row")
}

func (f *commandEventFixture) setStatus(event *store.CommandEvent, status string) {
	f.t.Helper()
	event.Status = status
	require.NoError(f.t, f.s.UpdateCommandEvent(f.t.Context(), event))
}

func (f *commandEventFixture) fillAuthor() []*store.CommandEvent {
	f.t.Helper()
	admitted := make([]*store.CommandEvent, 0, commandEventMaxPendingPerAuthor)
	for range commandEventMaxPendingPerAuthor {
		admitted = append(admitted, f.admit())
	}
	return admitted
}

func commandEventAuthor(author string) func(*store.CommandEvent) {
	return func(event *store.CommandEvent) { event.Author = author }
}

func commandEventStatus(status string) func(*store.CommandEvent) {
	return func(event *store.CommandEvent) { event.Status = status }
}

func commandEventTarget(kind string, number int64) func(*store.CommandEvent) {
	return func(event *store.CommandEvent) { event.Kind, event.Number = kind, number }
}

func TestCommandEventsCapPendingCommandsPerAuthor(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	recording := f.admit(commandEventStatus(commandEventStatusRecording), commandEventAuthor("Maintainer"))
	for range commandEventMaxPendingPerAuthor - 1 {
		f.admit()
	}
	f.refuse()
	f.refuse(commandEventAuthor("MAINTAINER"))
	f.refuse(commandEventStatus(commandEventStatusRecording))
	f.admit(commandEventAuthor("reviewer"))

	f.setStatus(recording, commandEventStatusAccepted)
	f.refuse()
	f.now = f.now.Add(2 * commandEventAdmissionWindow)
	f.refuse()

	f.setStatus(recording, commandEventStatusProcessed)
	f.admit()
	f.refuse()
}

func TestCommandEventsCapPendingCommandsPerMonitor(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	var first *store.CommandEvent
	for i := range commandEventMaxPendingPerMonitor {
		event := f.admit(commandEventAuthor(fmt.Sprintf("author-%d", i%5)))
		if first == nil {
			first = event
		}
	}
	newcomer := commandEventAuthor("newcomer")
	f.refuse(newcomer)

	f.admit(newcomer, func(event *store.CommandEvent) { event.Command, event.Intent = "stop", commandEventIntentStop })
	for _, source := range []string{"api", "github_label", "controller_policy"} {
		f.admit(newcomer, func(event *store.CommandEvent) { event.Source = source })
	}
	f.admit(newcomer, func(event *store.CommandEvent) { event.MonitorName = "other" })
	f.admit(newcomer, func(event *store.CommandEvent) { event.MonitorNamespace = "other" })
	f.refuse(newcomer)

	f.setStatus(first, "completed")
	f.admit(newcomer)
	f.refuse(newcomer)
}

func TestCommandEventsLimitAuthorsPerWindow(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	start := f.now
	for i := range commandEventMaxPerAuthorWindow {
		f.now = start.Add(time.Duration(i) * time.Minute)
		f.setStatus(f.admit(), commandEventStatusProcessed)
	}
	f.refuse()
	f.admit(commandEventAuthor("reviewer"))

	f.now = start.Add(commandEventAdmissionWindow - time.Nanosecond)
	f.refuse()
	f.now = start.Add(commandEventAdmissionWindow).In(time.FixedZone("ahead", 5*60*60))
	f.admit()
	f.refuse()
}

func TestCommandEventsLimitTargetsPerWindow(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	target := commandEventTarget("issue", 77)
	for i := range commandEventMaxPerTargetWindow {
		f.setStatus(f.admit(target, commandEventAuthor(fmt.Sprintf("author-%d", i%4))), commandEventStatusProcessed)
	}
	newcomer := commandEventAuthor("newcomer")
	f.refuse(target, newcomer)
	f.admit(newcomer, commandEventTarget("pull_request", 77))
	f.admit(newcomer, commandEventTarget("issue", 78))

	f.now = f.now.Add(commandEventAdmissionWindow)
	f.admit(target, newcomer)
}

func TestRefusedCommandEventsDoNotConsumeCapacity(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	target := commandEventTarget("issue", 77)
	for range commandEventMaxPerTargetWindow {
		f.admit(target, commandEventStatus("rejected"))
		f.admit(target, commandEventStatus("blocked"))
	}
	interrupted := f.admit(target, commandEventStatus(commandEventStatusRecording))
	f.setStatus(interrupted, "rejected")
	for range commandEventMaxPendingPerAuthor {
		f.admit(target)
	}
	f.refuse(target)
	f.admit(target, commandEventStatus("rejected"))
}

func TestCommandEventRetryAtCapacityReportsItsDuplicate(t *testing.T) {
	t.Parallel()
	for name, retry := range map[string]func(existing, event *store.CommandEvent){
		"same command": func(existing, event *store.CommandEvent) { *event = *existing },
		"same dedupe key": func(existing, event *store.CommandEvent) {
			event.DedupeKey = existing.DedupeKey
		},
		"same comment": func(existing, event *store.CommandEvent) { event.CommentID = existing.CommentID },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCommandEventFixture(t, setupTestStore(t))
			admitted := f.fillAuthor()
			f.setStatus(admitted[1], commandEventStatusProcessed)
			f.admit()
			for _, existing := range admitted[:2] {
				event := f.event()
				retry(existing, event)
				event.Status = commandEventStatusAccepted
				err := f.s.CreateCommandEvent(t.Context(), event)
				require.True(t, store.IsDuplicateCreate(err), "%v", err)
				require.NotErrorIs(t, err, store.ErrCapacity)
				stored, err := f.s.GetCommandEvent(t.Context(), existing.MonitorNamespace, existing.ID)
				require.NoError(t, err)
				require.Equal(t, existing.Status, stored.Status)
			}
			f.refuse()
		})
	}
}

func TestCommandEventEnvelopeRetriesKeepTheirOutcome(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupDiskStore(t))
	dataset := advanceTestEpoch(t, f.s, testWriteFence)
	envelope := func(event *store.CommandEvent) context.Context {
		ctx, _ := testEnvelope(t, t.Context(), dataset, "CreateCommandEvent", time.Now().UTC(), event)
		return ctx
	}
	committed := f.event()
	committedCtx := envelope(committed)
	require.NoError(t, f.s.CreateCommandEvent(committedCtx, committed))
	for range commandEventMaxPendingPerAuthor - 1 {
		f.admit()
	}
	require.NoError(t, f.s.CreateCommandEvent(committedCtx, committed), "a committed operation replays at capacity")

	refused := f.event()
	refusedCtx := envelope(refused)
	require.ErrorIs(t, f.s.CreateCommandEvent(refusedCtx, refused), store.ErrCapacity)
	f.requireAbsent(refused)
	f.setStatus(committed, commandEventStatusProcessed)
	require.NoError(t, f.s.CreateCommandEvent(refusedCtx, refused), "a refusal records no operation receipt")
}

func TestCommandEventRefusalKeepsTheSurroundingTransaction(t *testing.T) {
	t.Parallel()
	f := newCommandEventFixture(t, setupTestStore(t))
	kept, refused := f.event(), f.event()
	require.NoError(t, f.s.withTaskDataTransaction(t.Context(), func(ctx context.Context) error {
		if err := f.s.CreateCommandEvent(ctx, kept); err != nil {
			return err
		}
		for range commandEventMaxPendingPerAuthor - 1 {
			if err := f.s.CreateCommandEvent(ctx, f.event()); err != nil {
				return err
			}
		}
		if err := f.s.CreateCommandEvent(ctx, refused); !errors.Is(err, store.ErrCapacity) {
			return fmt.Errorf("create at capacity = %w, want ErrCapacity", err)
		}
		return nil
	}))
	_, err := f.s.GetCommandEvent(t.Context(), kept.MonitorNamespace, kept.ID)
	require.NoError(t, err)
	f.requireAbsent(refused)
}

func raceCommandEvents(t *testing.T, stores [2]*Store, events []*store.CommandEvent) []error {
	t.Helper()
	errs := make([]error, len(events))
	start := make(chan struct{})
	var group sync.WaitGroup
	for i, event := range events {
		group.Go(func() {
			<-start
			errs[i] = stores[i%len(stores)].CreateCommandEvent(t.Context(), event)
		})
	}
	close(start)
	group.Wait()
	return errs
}

func TestConcurrentCommandEventsStayWithinCapacity(t *testing.T) {
	t.Parallel()
	first, second := setupDiskStorePair(t)
	f := newCommandEventFixture(t, first)
	events := make([]*store.CommandEvent, 3*commandEventMaxPendingPerAuthor)
	for i := range events {
		events[i] = f.event()
	}
	admitted := 0
	for _, err := range raceCommandEvents(t, [2]*Store{first, second}, events) {
		if err == nil {
			admitted++
			continue
		}
		require.ErrorIs(t, err, store.ErrCapacity)
	}
	require.Equal(t, commandEventMaxPendingPerAuthor, admitted)
	stored, _, err := second.ListCommandEvents(t.Context(), store.CommandEventFilter{Namespace: "demo", MonitorName: "orka", Limit: 100})
	require.NoError(t, err)
	require.Len(t, stored, commandEventMaxPendingPerAuthor)
}

func TestConcurrentCommandEventRedeliveriesTakeTheLastSlotOnce(t *testing.T) {
	t.Parallel()
	first, second := setupDiskStorePair(t)
	f := newCommandEventFixture(t, first)
	for range commandEventMaxPendingPerAuthor - 1 {
		f.admit()
	}
	delivery := f.event()
	redelivery := *delivery
	admitted := 0
	for _, err := range raceCommandEvents(t, [2]*Store{first, second}, []*store.CommandEvent{delivery, &redelivery}) {
		if err == nil {
			admitted++
			continue
		}
		require.True(t, store.IsDuplicateCreate(err), "%v", err)
	}
	require.Equal(t, 1, admitted)
	f.refuse()
}

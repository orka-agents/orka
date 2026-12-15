package eventjournal

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/store/storetest"
)

func TestJournalAcceptsLiveUpdatesWithoutPersistingThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eventStore := storetest.NewFakeExecutionEventStore()
	journal := Journal{EventStore: eventStore, MapContext: testMapContext()}
	state, err := journal.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	thought := testUpdateEvent(2, now, harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantThoughtChunk, AssistantThought: &harnessv2.AssistantMessageChunk{Text: "private reasoning"},
	})
	if appended, isNew, err := state.AppendUpdateIfNew(ctx, thought); err != nil || isNew || appended != nil {
		t.Fatalf("append thought = %#v new=%t err=%v", appended, isNew, err)
	}

	old := "before"
	start := testUpdateEvent(3, now.Add(time.Millisecond), harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCall, ToolCall: &harnessv2.ToolCallUpdate{
		ToolCallID: "tool-1", Title: "Edit file", Kind: "edit", Status: harnessv2.ToolCallStatusPending, Name: "edit_file",
		RawInput: json.RawMessage(`{"path":"/w/a"}`), Diffs: []harnessv2.ToolCallDiff{{Path: "a", OldText: &old, NewText: "after"}},
	}})
	if _, isNew, err := state.AppendUpdateIfNew(ctx, start); err != nil || !isNew {
		t.Fatalf("append tool start new=%t err=%v", isNew, err)
	}
	inputOnly := testUpdateEvent(4, now.Add(2*time.Millisecond), harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCallUpdate, ToolCall: &harnessv2.ToolCallUpdate{
		ToolCallID: "tool-1", Status: harnessv2.ToolCallStatusInProgress, RawInput: json.RawMessage(`{"path":"/w/b"}`),
	}})
	if appended, isNew, err := state.AppendUpdateIfNew(ctx, inputOnly); err != nil || isNew || appended != nil {
		t.Fatalf("a live-only update after the start was persisted: %#v new=%t err=%v", appended, isNew, err)
	}
	done := testUpdateEvent(5, now.Add(3*time.Millisecond), harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCallUpdate, ToolCall: &harnessv2.ToolCallUpdate{
		ToolCallID: "tool-1", Status: harnessv2.ToolCallStatusCompleted,
	}})
	if _, isNew, err := state.AppendUpdateIfNew(ctx, done); err != nil || !isNew {
		t.Fatalf("append tool completion new=%t err=%v", isNew, err)
	}

	listed := listJournalEvents(t, ctx, eventStore)
	if len(listed) != 2 {
		t.Fatalf("persisted %d events, want the tool start and completion", len(listed))
	}
	var persisted strings.Builder
	for _, event := range listed {
		persisted.WriteString(event.Summary)
		persisted.Write(event.Content)
		persisted.WriteString(event.ContentText)
	}
	for _, liveOnly := range []string{"private reasoning", "/w/b", "after", "before"} {
		if strings.Contains(persisted.String(), liveOnly) {
			t.Fatalf("persisted events carry live-only %q: %s", liveOnly, persisted.String())
		}
	}
}

func TestJournalRejectsInvalidAssistantChunksBeforeBinding(t *testing.T) {
	t.Parallel()
	base := testUpdateEvent(2, time.Now().UTC(), harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "hello"},
	})
	for _, tc := range []struct {
		name   string
		change func(*harnessv2.Event)
	}{
		{"protocol", func(e *harnessv2.Event) { e.Protocol = "unsupported" }},
		{"event type", func(e *harnessv2.Event) { e.Type = harnessv2.EventCompleted }},
		{"identity", func(e *harnessv2.Event) { e.Identity.RequestDigest = "" }},
		{"empty message", func(e *harnessv2.Event) { e.Update.AssistantMessage = &harnessv2.AssistantMessageChunk{} }},
		{"thought with wrong payload", func(e *harnessv2.Event) { e.Update.Kind = harnessv2.UpdateAssistantThoughtChunk }},
		{"mixed payload", func(e *harnessv2.Event) { e.Update.AssistantThought = &harnessv2.AssistantMessageChunk{Text: "extra"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &State{journal: Journal{MapContext: testMapContext()}}
			event := base
			update := *base.Update
			event.Update = &update
			tc.change(&event)
			if _, _, err := state.AppendUpdateIfNew(t.Context(), event); err == nil {
				t.Fatal("accepted invalid chunk")
			}
			if state.promptIdentity.promptValid() || state.processedSequence != 0 {
				t.Fatal("invalid chunk changed prompt binding or sequence")
			}
		})
	}
}

func TestJournalAssistantChunkReplayPreservesPromptAndSequence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	eventStore := storetest.NewFakeExecutionEventStore()
	state, err := (Journal{EventStore: eventStore, MapContext: testMapContext()}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	message := testUpdateEvent(2, now, harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "hello"},
	})
	thought := testUpdateEvent(3, now, harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantThoughtChunk, AssistantThought: &harnessv2.AssistantMessageChunk{Text: "thinking"},
	})
	for _, chunk := range []harnessv2.Event{message, thought, message, thought} {
		if row, added, err := state.AppendUpdateIfNew(ctx, chunk); err != nil || added || row != nil || !state.HasUpdate(chunk) {
			t.Fatalf("append chunk %d: added=%t err=%v", chunk.Identity.Sequence, added, err)
		}
	}
	invalid := thought
	invalid.Identity.RequestDigest = ""
	if _, _, err := state.AppendUpdateIfNew(ctx, invalid); err == nil {
		t.Fatal("skipped validation on a duplicate")
	}
	other := message
	other.Identity.PromptID = "other-prompt"
	other.Identity.Sequence = 4
	if _, _, err := state.AppendUpdateIfNew(ctx, other); err == nil {
		t.Fatal("accepted a chunk from another prompt")
	}
	if state.processedSequence != 3 || !state.HasUpdate(thought) || state.HasUpdate(other) {
		t.Fatal("replay or invalid chunk changed prompt binding or sequence")
	}
	if got := len(listJournalEvents(t, ctx, eventStore)); got != 0 {
		t.Fatalf("persisted %d live chunks", got)
	}
}

type journalPlanReader interface {
	GetPlan(ctx context.Context, namespace, taskName string) (*store.PlanState, error)
}

func TestJournalStreamsChunksAndPlansAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		plans bool
		open  func(t *testing.T) func() store.ExecutionEventStore
	}{
		{name: "fake", open: func(*testing.T) func() store.ExecutionEventStore {
			eventStore := storetest.NewFakeExecutionEventStore()
			return func() store.ExecutionEventStore { return eventStore }
		}},
		{name: "sqlite", plans: true, open: func(t *testing.T) func() store.ExecutionEventStore {
			path := filepath.Join(t.TempDir(), "stream.db")
			var db *sql.DB
			t.Cleanup(func() {
				if db != nil {
					_ = db.Close()
				}
			})
			return func() store.ExecutionEventStore {
				if db != nil {
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				if db, err = sqlite.NewDB(path); err != nil {
					t.Fatal(err)
				}
				return sqlite.NewStore(db, "stream")
			}
		}},
		{name: "storage client", plans: true, open: func(t *testing.T) func() store.ExecutionEventStore {
			db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "stream-client.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return func() store.ExecutionEventStore { return orkaEventStore(t, db) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testJournalStreamsChunksAndPlansAcrossRestart(t, tc.plans, tc.open(t))
		})
	}
}

type journalStreamFixture struct {
	t                *testing.T
	ctx              context.Context
	open             func() store.ExecutionEventStore
	recoveryIdentity MappedUpdateIdentity
	first, second    harnessv2.Event
	thought, plan    harnessv2.Event
	third, terminal  harnessv2.Event
	transcript       string
	thoughtText      string
	secretSuffix     string
	transcriptSecret string
}

func newJournalStreamFixture(t *testing.T, open func() store.ExecutionEventStore) *journalStreamFixture {
	t.Helper()
	now := time.Now().UTC()
	f := &journalStreamFixture{
		t: t, ctx: t.Context(), open: open, thoughtText: "private-thought",
		secretSuffix: strings.Repeat("d", 24), transcriptSecret: testJournalSecretPrefix + strings.Repeat("c", 32),
	}
	if executionevents.RedactExecutionEventText(f.transcriptSecret) == f.transcriptSecret {
		t.Fatal("fixture must be a credential the redactor recognizes")
	}
	chunk := func(sequence uint64, text string) harnessv2.Event {
		return testUpdateEvent(sequence, now.Add(time.Duration(sequence)*time.Millisecond), harnessv2.UpdateEvent{
			Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: text},
		})
	}
	f.first, f.second = chunk(2, "chunk-alpha "), chunk(3, "chunk-beta ")
	f.thought = testUpdateEvent(4, now.Add(4*time.Millisecond), harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantThoughtChunk, AssistantThought: &harnessv2.AssistantMessageChunk{Text: f.thoughtText},
	})
	f.plan = testUpdateEvent(5, now.Add(5*time.Millisecond), harnessv2.UpdateEvent{
		Kind: harnessv2.UpdatePlan,
		Plan: &harnessv2.PlanUpdate{Entries: []harnessv2.PlanEntry{
			{Content: testJournalSecretPrefix, Status: harnessv2.PlanEntryCompleted},
			{Content: f.secretSuffix, Status: harnessv2.PlanEntryInProgress},
		}},
	})
	f.third = chunk(6, f.transcriptSecret)
	f.terminal = testTerminalEvent(7, now.Add(7*time.Millisecond))
	f.transcript = "chunk-alpha chunk-beta " + f.transcriptSecret
	f.recoveryIdentity = mappedUpdateIdentity(f.first)
	f.recoveryIdentity.Sequence = 0
	return f
}

func (f *journalStreamFixture) openState() (*State, store.ExecutionEventStore) {
	f.t.Helper()
	eventStore := f.open()
	state, err := (Journal{
		EventStore: eventStore, MapContext: testMapContext(), RecoveryIdentity: f.recoveryIdentity,
	}).Open(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return state, eventStore
}

func (f *journalStreamFixture) appendSkipped(state *State, events ...harnessv2.Event) {
	f.t.Helper()
	for _, event := range events {
		if row, added, err := state.AppendUpdateWithPlanIfNew(f.ctx, event, 9); err != nil || added || row != nil {
			f.t.Fatalf("append sequence %d: added=%t err=%v", event.Identity.Sequence, added, err)
		}
		if !state.HasUpdate(event) {
			f.t.Fatalf("sequence %d was not tracked", event.Identity.Sequence)
		}
	}
}

func (f *journalStreamFixture) appendTranscript(state *State, wantAdded bool) {
	f.t.Helper()
	row, added, err := state.AppendAssistantTranscriptIfNew(f.ctx, f.terminal, f.transcript, false)
	if err != nil || added != wantAdded || (row != nil) != wantAdded {
		f.t.Fatalf("append transcript: added=%t want %t err=%v", added, wantAdded, err)
	}
}

func testJournalStreamsChunksAndPlansAcrossRestart(t *testing.T, plans bool, open func() store.ExecutionEventStore) {
	t.Helper()
	f := newJournalStreamFixture(t, open)
	ctx := f.ctx

	state, eventStore := f.openState()
	f.appendSkipped(state, f.first, f.second, f.first, f.thought, f.second)
	if got := len(listJournalEvents(t, ctx, eventStore)); got != 0 {
		t.Fatalf("persisted %d rows for live chunks", got)
	}
	row, added, err := state.AppendUpdateWithPlanIfNew(ctx, f.plan, 1)
	switch {
	case !plans && (err == nil || added || row != nil || state.HasUpdate(f.plan)):
		t.Fatalf("plan without an atomic plan store: added=%t err=%v", added, err)
	case plans && (err != nil || !added || row == nil):
		t.Fatalf("append plan: added=%t err=%v", added, err)
	case plans:
		assertJournalPlan(t, ctx, eventStore, row, 1, f.secretSuffix)
		f.appendSkipped(state, f.second)
	}

	state, eventStore = f.openState()
	f.appendSkipped(state, f.first, f.second, f.thought)
	if plans {
		f.appendSkipped(state, f.plan)
		persisted := listJournalEvents(t, ctx, eventStore)
		if len(persisted) != 1 {
			t.Fatalf("persisted %d rows after replay, want the plan", len(persisted))
		}
		assertJournalPlan(t, ctx, eventStore, &persisted[0], 1, f.secretSuffix)
	}
	f.appendSkipped(state, f.third)
	f.appendTranscript(state, true)
	f.appendTranscript(state, false)

	state, eventStore = f.openState()
	f.appendTranscript(state, false)
	want := 1
	if plans {
		want = 2
	}
	assertJournalStreamRows(t, f, listJournalEvents(t, ctx, eventStore), want)
}

func assertJournalStreamRows(t *testing.T, f *journalStreamFixture, persisted []store.ExecutionEvent, want int) {
	t.Helper()
	if len(persisted) != want {
		t.Fatalf("persisted %d rows, want %d", len(persisted), want)
	}
	transcriptRows := 0
	for _, event := range persisted {
		text := event.Summary + string(event.Content) + event.ContentText
		if strings.Contains(text, f.thoughtText) || strings.Contains(text, f.transcriptSecret) || strings.Contains(text, f.secretSuffix) {
			t.Fatalf("row %d persisted unredacted or private text", event.Seq)
		}
		if event.Type == executionevents.ExecutionEventTypeModelMessage {
			transcriptRows++
			if !strings.Contains(event.ContentText, executionevents.ExecutionEventRedactedValue) {
				t.Fatalf("transcript row %d was not redacted", event.Seq)
			}
		}
	}
	if transcriptRows != 1 {
		t.Fatalf("persisted %d transcript rows, want 1", transcriptRows)
	}
}

func assertJournalPlan(
	t *testing.T,
	ctx context.Context,
	eventStore store.ExecutionEventStore,
	row *store.ExecutionEvent,
	iteration int,
	secretSuffix string,
) {
	t.Helper()
	reader, ok := eventStore.(journalPlanReader)
	if !ok {
		t.Fatalf("%T does not read plans", eventStore)
	}
	persisted, err := reader.GetPlan(ctx, testJournalNamespace, testJournalTaskName)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Namespace != testJournalNamespace || persisted.TaskName != testJournalTaskName || persisted.Iteration != iteration {
		t.Fatalf("plan identity = %s/%s iteration %d", persisted.Namespace, persisted.TaskName, persisted.Iteration)
	}
	if persisted.Summary != row.Summary || persisted.ProgressPct != 50 || persisted.GoalComplete {
		t.Fatalf("plan state differs from its event: summary %q, progress %d", persisted.Summary, persisted.ProgressPct)
	}
	for _, text := range []string{persisted.PlanDocument, persisted.Summary, row.Summary, row.ContentText, string(row.Content)} {
		if strings.Contains(text, secretSuffix) {
			t.Fatal("plan state or event exposed a credential split across entries")
		}
	}
	if !strings.Contains(persisted.PlanDocument, executionevents.ExecutionEventRedactedValue) ||
		!strings.Contains(row.ContentText, executionevents.ExecutionEventRedactedValue) {
		t.Fatal("plan state or event did not redact the split credential")
	}
}

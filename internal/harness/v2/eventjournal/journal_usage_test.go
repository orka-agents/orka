package eventjournal

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/store/storetest"
	"github.com/orka-agents/orka/internal/usage"
)

func TestJournalRejectsCacheCountsExceedingInput(t *testing.T) {
	t.Parallel()
	for _, terminalUsage := range []bool{false, true} {
		name := "update"
		if terminalUsage {
			name = "terminal"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "usage.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			eventStore := orkaEventStore(t, db)
			mapCtx := testMapContext()
			state, err := (Journal{EventStore: eventStore, MapContext: mapCtx}).Open(ctx)
			require.NoError(t, err)
			now := time.Now().UTC()
			accepted := testUpdateEvent(1, now, harnessv2.UpdateEvent{})
			accepted.Type, accepted.Update = harnessv2.EventAccepted, nil
			accepted.Accepted = &harnessv2.AcceptedEvent{
				AcceptedAt: now, ACPVersion: harnessv2.ACPProfileV1,
				Lease: harnessv2.PromptLease{Generation: 1, IssuedAt: now, ExpiresAt: now.Add(time.Minute)},
			}
			work := store.UsageWorkRequest{
				Namespace: mapCtx.Namespace, MonitorName: "monitor-1", MonitorUID: "monitor-uid-1",
				Repository: "org/repo", Kind: "issue", Number: 1, StartedAt: now,
			}
			require.NoError(t, eventStore.RegisterUsageWork(ctx, work))
			work.ID = store.UsageWorkID(work.Namespace, work.MonitorUID, work.Repository, work.Kind, work.Number)
			require.NoError(t, eventStore.RegisterUsageTask(ctx, store.UsageTask{
				Namespace: mapCtx.Namespace, TaskUID: string(accepted.Identity.TaskUID), TaskName: mapCtx.TaskName,
				WorkID: work.ID, Runtime: "agent", Phase: "Running", StartedAt: now,
			}))
			_, added, err := state.AppendPromptLifecycleIfNew(ctx, accepted)
			require.NoError(t, err)
			require.True(t, added)
			appendSnapshot := func(snapshot harnessv2.UsageUpdate) (*store.ExecutionEvent, bool, error) {
				if terminalUsage {
					event := testTerminalEvent(2, now.Add(time.Second))
					event.Completed = &harnessv2.CompletedEvent{StopReason: harnessv2.ACPStopReasonEndTurn,
						Result: harnessv2.PromptResult{Usage: snapshot,
							Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: testJournalDone}}}}
					return state.AppendTerminalUsageIfNew(ctx, event)
				}
				return state.AppendUpdateIfNew(ctx, testUpdateEvent(2, now.Add(time.Second), harnessv2.UpdateEvent{
					Kind: harnessv2.UpdateUsage, Usage: &snapshot,
				}))
			}
			filter := store.UsageFilter{Namespaces: []string{mapCtx.Namespace}, From: now, Until: now.Add(time.Minute), AsOf: now.Add(time.Minute)}
			loadReport := func() usage.Report {
				t.Helper()
				data, err := eventStore.LoadUsage(ctx, filter)
				require.NoError(t, err)
				report, err := usage.Build(data, filter)
				require.NoError(t, err)
				return report
			}
			snapshot := harnessv2.UsageUpdate{CachedInputTokens: new(uint64(100)), Reported: true, Complete: true}
			mapped, added, err := appendSnapshot(snapshot)
			if err == nil || added || mapped != nil {
				t.Errorf("invalid cache snapshot appended: added=%t, mapped=%t, err=%v", added, mapped != nil, err)
			}
			report := loadReport()
			require.Equal(t, 1, report.Summary.Measurements)
			require.Equal(t, "unavailable", report.Summary.Completeness)
			require.Equal(t, int64(0), report.Summary.TotalTokens)
			require.False(t, report.Summary.CachedUsageReported)

			snapshot.InputTokens = 100
			_, added, err = appendSnapshot(snapshot)
			require.NoError(t, err)
			require.True(t, added)
			report = loadReport()
			require.Equal(t, 1, report.Summary.Measurements)
			require.Equal(t, "complete", report.Summary.Completeness)
			require.Equal(t, int64(100), report.Summary.TotalTokens)
			require.Equal(t, int64(100), report.Summary.CachedInputTokens)
			require.True(t, report.Summary.CachedUsageReported)
		})
	}
}

func TestUsageStreamCannotClaimProviderTotals(t *testing.T) {
	event := testUpdateEvent(2, time.Now().UTC(), harnessv2.UpdateEvent{
		Kind:  harnessv2.UpdateUsage,
		Usage: &harnessv2.UsageUpdate{Scope: "attempt", Reported: true, ProviderReported: true},
	})
	_, err := mapUpdate(event, testMapContext(), mapUpdateOptions{})
	require.ErrorContains(t, err, "provider usage requires a terminal event")
}

func TestJournalContinuationRetainsProfileModelForUsage(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		runtimeModel  string
		usage         harnessv2.UsageUpdate
		completeness  string
		expectedTotal int64
	}{
		{name: "reported counts", runtimeModel: "gpt-test", usage: harnessv2.UsageUpdate{
			InputTokens: 100, OutputTokens: 25, Reported: true, Complete: true,
		}, completeness: "complete", expectedTotal: 125},
		{name: "provider counts", runtimeModel: "gpt-test", usage: harnessv2.UsageUpdate{
			InputTokens: 5560, OutputTokens: 363, CachedInputTokens: new(uint64(4274)), Scope: "attempt", ProviderReported: true, Reported: true, Complete: true,
		}, completeness: "complete", expectedTotal: 5923},
		{name: "unavailable counts", runtimeModel: "gpt-test", completeness: "unavailable"},
		{name: "untrusted runtime model", runtimeModel: strings.Repeat("b", 14), usage: harnessv2.UsageUpdate{
			InputTokens: 100, OutputTokens: 25, Reported: true, Complete: true,
		}, completeness: "complete", expectedTotal: 125},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "usage.db")
			db, err := sqlite.NewDB(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			eventStore := orkaEventStore(t, db)
			mapCtx := testMapContext()
			now := time.Now().UTC()
			first, err := (Journal{EventStore: eventStore, MapContext: mapCtx}).Open(ctx)
			require.NoError(t, err)
			prefix := testJournalSecretPrefix + strings.Repeat("a", 10)
			plan := testUpdateEvent(2, now, harnessv2.UpdateEvent{
				Kind: harnessv2.UpdatePlan,
				Plan: &harnessv2.PlanUpdate{Entries: []harnessv2.PlanEntry{{
					Content: prefix, Status: harnessv2.PlanEntryInProgress,
				}}},
			})
			if _, added, err := first.AppendUpdateIfNew(ctx, plan); err != nil || !added {
				t.Fatalf("append first turn: added=%t err=%v", added, err)
			}

			mapCtx.TaskName, mapCtx.StreamID = testJournalSecondTaskName, testJournalSecondTaskName
			journal := Journal{EventStore: eventStore, MapContext: mapCtx}
			continued, err := journal.Open(ctx)
			require.NoError(t, err)
			require.True(t, continued.logicalFieldHistorySaturated, "continuation must enter fail-closed redaction")
			accepted := testUpdateEvent(1, now.Add(time.Second), harnessv2.UpdateEvent{})
			accepted.Type, accepted.Update = harnessv2.EventAccepted, nil
			accepted.Identity.TaskUID, accepted.Identity.PromptID = "task-uid-2", "prompt-2"
			accepted.Accepted = &harnessv2.AcceptedEvent{
				AcceptedAt: accepted.Identity.Timestamp,
				Lease:      harnessv2.PromptLease{Generation: 1, IssuedAt: now, ExpiresAt: now.Add(time.Minute)},
				ACPVersion: harnessv2.ACPProfileV1,
			}
			if err := eventStore.RegisterUsageTask(ctx, store.UsageTask{
				Namespace: mapCtx.Namespace, TaskUID: string(accepted.Identity.TaskUID), TaskName: mapCtx.TaskName,
				SessionName: mapCtx.SessionName, Runtime: "agent", Phase: "Succeeded", StartedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if _, added, err := continued.AppendPromptLifecycleIfNew(ctx, accepted); err != nil || !added {
				t.Fatalf("append continuation acceptance: added=%t err=%v", added, err)
			}
			terminal := testTerminalEvent(3, now.Add(2*time.Second))
			terminal.Identity.TaskUID, terminal.Identity.PromptID = accepted.Identity.TaskUID, accepted.Identity.PromptID
			terminal.Completed = &harnessv2.CompletedEvent{StopReason: harnessv2.ACPStopReasonEndTurn,
				Result: harnessv2.PromptResult{Model: test.runtimeModel, Usage: test.usage,
					Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: testJournalDone}}}}
			if test.usage.Reported {
				if _, added, err := continued.AppendTerminalUsageIfNew(ctx, terminal); err != nil || !added {
					t.Fatalf("append continuation usage: added=%t err=%v", added, err)
				}
			}
			if _, added, err := continued.AppendPromptLifecycleIfNew(ctx, terminal); err != nil || !added {
				t.Fatalf("append continuation completion: added=%t err=%v", added, err)
			}
			listed, err := eventStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
				Namespace: mapCtx.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: mapCtx.StreamID,
			})
			require.NoError(t, err)
			for _, event := range listed {
				var content struct {
					Model string `json:"model"`
				}
				require.NoError(t, json.Unmarshal(event.Content, &content))
				require.Equal(t, executionevents.ExecutionEventRedactedValue, content.Model, "continuation public model")
			}
			for _, taskName := range []string{testJournalTaskName, testJournalSecondTaskName} {
				require.NoError(t, eventStore.DeleteExecutionEvents(ctx, mapCtx.Namespace, store.ExecutionEventStreamTypeTask, taskName))
			}
			require.NoError(t, db.Close())
			db, err = sqlite.NewDB(path)
			require.NoError(t, err)
			eventStore = orkaEventStore(t, db)
			filter := store.UsageFilter{Namespaces: []string{mapCtx.Namespace}, Model: mapCtx.Model,
				From: now.Add(-time.Minute), Until: now.Add(time.Minute), AsOf: now.Add(time.Minute)}
			data, err := eventStore.LoadUsage(ctx, filter)
			require.NoError(t, err)
			report, err := usage.BuildPage(data, filter, usage.Page{Limit: 100}, "unassociated")
			require.NoError(t, err)
			var tasks []usage.Task
			for _, group := range report.OtherWork {
				tasks = append(tasks, group.Tasks...)
			}
			require.Len(t, tasks, 1, "model-filtered retained tasks")
			got := tasks[0]
			require.Len(t, got.Measurements, 1)
			require.Equal(t, string(accepted.Identity.TaskUID), got.TaskUID)
			require.Equal(t, mapCtx.Model, got.Measurements[0].Model)
			if test.usage.ProviderReported {
				require.Equal(t, store.UsageSourceProvider, got.Measurements[0].Source)
				require.Equal(t, int64(4274), got.Totals.CachedInputTokens)
			} else {
				require.Equal(t, store.UsageSourceAgent, got.Measurements[0].Source)
			}
			require.Equal(t, test.expectedTotal, got.Totals.TotalTokens)
			require.Equal(t, test.completeness, got.Totals.Completeness)
		})
	}
}

func TestJournalTerminalUsageAccumulatesPerWorkAcrossTasksWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "usage.db")
	db, err := sqlite.NewDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	eventStore := orkaEventStore(t, db)
	baseCtx := testMapContext()
	now := time.Now().UTC()
	work := store.UsageWorkRequest{
		Namespace: baseCtx.Namespace, MonitorName: "monitor-1", MonitorUID: "monitor-uid-1",
		Repository: "org/repo", Kind: "issue", Number: 7, StartedAt: now,
	}
	require.NoError(t, eventStore.RegisterUsageWork(ctx, work))
	work.ID = store.UsageWorkID(work.Namespace, work.MonitorUID, work.Repository, work.Kind, work.Number)

	type turn struct {
		taskName, taskUID string
		usage             harnessv2.UsageUpdate
	}
	turns := []turn{
		{"review-task", "task-uid-review", harnessv2.UsageUpdate{
			InputTokens: 1000, OutputTokens: 50, CachedInputTokens: new(uint64(600)), Scope: "attempt", Reported: true,
		}},
		{"repair-task", "task-uid-repair", harnessv2.UsageUpdate{
			InputTokens: 2000, OutputTokens: 70, CachedInputTokens: new(uint64(1500)), Scope: "attempt", Reported: true,
		}},
	}
	terminals := make([]harnessv2.Event, 0, len(turns))
	contexts := make([]MapContext, 0, len(turns))
	for i, tr := range turns {
		mapCtx := baseCtx
		mapCtx.TaskName, mapCtx.StreamID = tr.taskName, tr.taskName
		require.NoError(t, eventStore.RegisterUsageTask(ctx, store.UsageTask{
			Namespace: mapCtx.Namespace, TaskUID: tr.taskUID, TaskName: tr.taskName,
			WorkID: work.ID, Runtime: "agent", Phase: "Succeeded", StartedAt: now,
		}))
		terminal := testTerminalEvent(uint64(i+2), now.Add(time.Duration(i+1)*time.Second))
		terminal.Identity.TaskUID = harnessv2.TaskUID(tr.taskUID)
		terminal.Identity.PromptID = harnessv2.PromptID("prompt-" + tr.taskName)
		terminal.Completed = &harnessv2.CompletedEvent{StopReason: harnessv2.ACPStopReasonEndTurn,
			Result: harnessv2.PromptResult{Usage: tr.usage,
				Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: testJournalDone}}}}
		state, err := (Journal{EventStore: eventStore, MapContext: mapCtx}).Open(ctx)
		require.NoError(t, err)
		_, added, err := state.AppendTerminalUsageIfNew(ctx, terminal)
		require.NoError(t, err)
		require.True(t, added)
		_, added, err = state.AppendTerminalUsageIfNew(ctx, terminal)
		require.NoError(t, err)
		require.False(t, added, "same-pass replay must not append usage again")
		terminals = append(terminals, terminal)
		contexts = append(contexts, mapCtx)
	}

	filter := store.UsageFilter{Namespaces: []string{baseCtx.Namespace}, From: now.Add(-time.Minute), Until: now.Add(time.Minute), AsOf: now.Add(time.Minute)}
	requireTotals := func() {
		t.Helper()
		data, err := eventStore.LoadUsage(ctx, filter)
		require.NoError(t, err)
		report, err := usage.Build(data, filter)
		require.NoError(t, err)
		require.Len(t, report.Works, 1)
		for _, summary := range []usage.Summary{report.Summary, report.Works[0].Summary} {
			require.Equal(t, int64(3000), summary.InputTokens)
			require.Equal(t, int64(120), summary.OutputTokens)
			require.Equal(t, int64(2100), summary.CachedInputTokens)
			require.Equal(t, int64(3120), summary.TotalTokens)
		}
		require.Len(t, report.Works[0].Tasks, 2)
	}
	requireTotals()

	require.NoError(t, db.Close())
	db, err = sqlite.NewDB(path)
	require.NoError(t, err)
	eventStore = orkaEventStore(t, db)
	for i, terminal := range terminals {
		recovered, err := (Journal{EventStore: eventStore, MapContext: contexts[i]}).Open(ctx)
		require.NoError(t, err)
		_, added, err := recovered.AppendTerminalUsageIfNew(ctx, terminal)
		require.NoError(t, err)
		require.False(t, added, "recovered journal must not append usage again")
	}
	requireTotals()
}

func TestJournalPreservesMissingAndZeroTerminalCounts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                 string
		input, output, cacheRead, cacheWrite *int64
	}{
		{name: "missing input", output: new(int64(7))},
		{name: "missing output", input: new(int64(7))},
		{name: "only cache counts", cacheRead: new(int64(100)), cacheWrite: new(int64(5))},
		{name: "reported zero", input: new(int64(0)), output: new(int64(0))},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			eventStore := storetest.NewFakeExecutionEventStore()
			state, err := (Journal{EventStore: eventStore, MapContext: testMapContext()}).Open(ctx)
			require.NoError(t, err)
			terminal := testTerminalEvent(3, time.Now().UTC())
			counts := harnessv2.UsageUpdate{
				MissingInputTokens: test.input == nil, MissingOutputTokens: test.output == nil,
				Reported: true, Scope: "attempt",
			}
			if test.input != nil {
				counts.InputTokens = uint64(*test.input)
			}
			if test.output != nil {
				counts.OutputTokens = uint64(*test.output)
			}
			if test.cacheRead != nil {
				counts.CachedInputTokens = new(uint64(*test.cacheRead))
			}
			if test.cacheWrite != nil {
				counts.CacheWriteInputTokens = new(uint64(*test.cacheWrite))
			}
			terminal.Completed = &harnessv2.CompletedEvent{
				StopReason: harnessv2.ACPStopReasonEndTurn,
				Result: harnessv2.PromptResult{
					Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: testJournalDone}},
					Usage:   counts,
				},
			}
			_, added, err := state.AppendTerminalUsageIfNew(ctx, terminal)
			require.NoError(t, err)
			require.True(t, added)
			listed := listJournalEvents(t, ctx, eventStore)
			require.Len(t, listed, 1)
			persisted, err := usage.ExecutionEventObservation(listed[0], store.UsageAttribution{})
			require.NoError(t, err)
			require.NotNil(t, persisted)
			require.Equal(t, test.input, persisted.Observation.InputTokens)
			require.Equal(t, test.output, persisted.Observation.OutputTokens)
			require.Equal(t, test.cacheRead, persisted.Observation.CachedInputTokens)
			require.Equal(t, test.cacheWrite, persisted.Observation.CacheWriteInputTokens)
		})
	}
}

func TestJournalPreservesNonSuccessUsageAcrossReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind   harnessv2.EventType
		status string
	}{
		{harnessv2.EventFailed, store.UsageStatusFailed},
		{harnessv2.EventCancelled, store.UsageStatusCancelled},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			ctx := t.Context()
			db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "usage.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			eventStore := orkaEventStore(t, db)
			mapCtx := testMapContext()
			now := time.Now().UTC()
			terminal := testTerminalEvent(3, now.Add(time.Second))
			terminal.Type = tc.kind
			counters := &harnessv2.UsageUpdate{Scope: "attempt", Reported: true, InputTokens: 91, OutputTokens: 14, CachedInputTokens: new(uint64(31))}
			if tc.kind == harnessv2.EventFailed {
				terminal.Failed = &harnessv2.FailedEvent{StopReason: harnessv2.ACPStopReasonMaxTokens, Code: "limit", Message: "limit exceeded", Usage: counters}
			} else {
				terminal.Cancelled = &harnessv2.CancelledEvent{StopReason: harnessv2.ACPStopReasonCancelled, Usage: counters}
			}
			work := store.UsageWorkRequest{Namespace: mapCtx.Namespace, MonitorName: "monitor-1", MonitorUID: "monitor-uid-1", Repository: "org/repo", Kind: "issue", Number: 7, StartedAt: now}
			require.NoError(t, eventStore.RegisterUsageWork(ctx, work))
			work.ID = store.UsageWorkID(work.Namespace, work.MonitorUID, work.Repository, work.Kind, work.Number)
			require.NoError(t, eventStore.RegisterUsageTask(ctx, store.UsageTask{Namespace: mapCtx.Namespace, TaskUID: string(terminal.Identity.TaskUID), TaskName: mapCtx.TaskName, WorkID: work.ID, Runtime: "agent", Phase: "Failed", StartedAt: now}))
			journal := Journal{EventStore: eventStore, MapContext: mapCtx}
			for _, first := range []bool{true, false} {
				state, err := journal.Open(ctx)
				require.NoError(t, err)
				_, added, err := state.AppendTerminalUsageIfNew(ctx, terminal)
				require.NoError(t, err)
				require.Equal(t, first, added)
				_, added, err = state.AppendPromptLifecycleIfNew(ctx, terminal)
				require.NoError(t, err)
				require.Equal(t, first, added)
			}
			filter := store.UsageFilter{Namespaces: []string{mapCtx.Namespace}, From: now.Add(-time.Minute), Until: now.Add(time.Minute), AsOf: now.Add(time.Minute)}
			data, err := eventStore.LoadUsage(ctx, filter)
			require.NoError(t, err)
			report, err := usage.Build(data, filter)
			require.NoError(t, err)
			require.Len(t, report.Works, 1)
			require.Len(t, report.Works[0].Tasks, 1)
			measurements := report.Works[0].Tasks[0].Measurements
			require.Len(t, measurements, 1)
			require.Equal(t, tc.status, measurements[0].Status)
			require.Equal(t, "partial", report.Summary.Completeness)
			require.Equal(t, int64(105), report.Summary.TotalTokens)
			require.Equal(t, int64(31), report.Summary.CachedInputTokens)
		})
	}
}

func TestJournalDoesNotInventUsageForOtherTerminals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	eventStore := storetest.NewFakeExecutionEventStore()
	state, err := (Journal{EventStore: eventStore, MapContext: testMapContext()}).Open(ctx)
	require.NoError(t, err)
	for _, event := range []harnessv2.Event{
		{Type: harnessv2.EventOutcomeUnknown, OutcomeUnknown: &harnessv2.OutcomeUnknownEvent{Code: "unknown", Message: "result unavailable"}},
		{Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{StopReason: harnessv2.ACPStopReasonRefusal, Code: "refused", Message: "prompt refused"}},
		{Type: harnessv2.EventCancelled, Cancelled: &harnessv2.CancelledEvent{StopReason: harnessv2.ACPStopReasonCancelled}},
	} {
		mapped, added, err := state.AppendTerminalUsageIfNew(ctx, event)
		require.NoError(t, err)
		require.Nil(t, mapped)
		require.False(t, added)
	}
	require.Empty(t, listJournalEvents(t, ctx, eventStore))
}

package supervisor

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func completedEventWithUsage(t *testing.T, usage *acp.PromptUsage) harnessv2.Event {
	t.Helper()
	return completedEventWithUsageSupport(t, usage, true)
}

func completedEventWithUsageSupport(t *testing.T, usage *acp.PromptUsage, partialUsage bool) harnessv2.Event {
	t.Helper()
	server := &Server{}
	prompt := &promptState{redactor: newCredentialRedactor(), partialUsage: partialUsage}
	prompt.assistant.WriteString("done")
	state := &sessionState{}
	settledAt := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	result := acp.PromptResult{
		Outcome: acp.PromptOutcomeCompleted, StopReason: acp.StopReasonEndTurn, Accepted: true,
		SettledAt: settledAt, Usage: usage,
	}
	event := server.buildTerminalEventLocked(state, prompt, result, settledAt)
	if event.Type != harnessv2.EventCompleted || event.Completed == nil {
		t.Fatalf("terminal event = %#v", event)
	}
	return event
}

func TestCompletedEventCarriesAgentReportedUsage(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{
		InputTokens: new(int64(120)), OutputTokens: new(int64(30)), CachedReadTokens: new(int64(80)), CachedWriteTokens: new(int64(10)),
	})
	usage := event.Completed.Result.Usage
	if usage.InputTokens != 120 || usage.OutputTokens != 30 || !usage.Reported || !usage.Complete || usage.Scope != "attempt" ||
		usage.CachedInputTokens == nil || *usage.CachedInputTokens != 80 ||
		usage.CacheWriteInputTokens == nil || *usage.CacheWriteInputTokens != 10 {
		t.Fatalf("completed usage = %#v", usage)
	}
	if err := event.Completed.Result.Validate(); err != nil {
		t.Fatalf("completed result is invalid: %v", err)
	}
}

func TestCompletedEventOnlyCarriesSuppliedUsageFields(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{OutputTokens: new(int64(7))})
	usage := event.Completed.Result.Usage
	if usage.OutputTokens != 7 || usage.InputTokens != 0 || !usage.MissingInputTokens || usage.MissingOutputTokens || !usage.Reported || usage.Complete ||
		usage.CachedInputTokens != nil || usage.CacheWriteInputTokens != nil {
		t.Fatalf("completed usage = %#v", usage)
	}
}

func TestCompletedEventDropsInconsistentUsageButKeepsResult(t *testing.T) {
	for _, test := range []struct {
		name                  string
		input, output, cached int64
		thought, total        *int64
	}{
		{name: "cache exceeds input without a total", input: 10, output: 5, cached: 11},
		{name: "total below input", input: 100, output: 20, cached: 10, total: new(int64(99))},
		{name: "total below input plus output", input: 100, output: 20, cached: 10, total: new(int64(119))},
		{name: "no matching split", input: 100, output: 20, cached: 10, total: new(int64(125))},
		{name: "ambiguous split", input: 100, output: 20, cached: 10, thought: new(int64(10)), total: new(int64(130))},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := completedEventWithUsage(t, &acp.PromptUsage{
				InputTokens: new(test.input), OutputTokens: new(test.output), CachedReadTokens: new(test.cached),
				ThoughtTokens: test.thought, TotalTokens: test.total,
			})
			if usage := event.Completed.Result.Usage; usage != (harnessv2.UsageUpdate{}) {
				t.Fatalf("completed usage = %#v, want it dropped", usage)
			}
			if len(event.Completed.Result.Content) != 1 || event.Completed.Result.Content[0].Text != "done" {
				t.Fatalf("completed result = %#v, want the result kept", event.Completed.Result)
			}
		})
	}
}

func TestCompletedEventDecodesForLegacyUsageConsumers(t *testing.T) {
	for _, test := range []struct {
		name          string
		input, output *int64
		wantReported  bool
	}{
		{name: "missing input", output: new(int64(7))},
		{name: "missing output", input: new(int64(10))},
		{name: "both counts", input: new(int64(10)), output: new(int64(7)), wantReported: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := completedEventWithUsageSupport(t, &acp.PromptUsage{InputTokens: test.input, OutputTokens: test.output}, false)
			encoded, err := json.Marshal(event.Completed.Result)
			if err != nil {
				t.Fatal(err)
			}
			var legacyResult struct {
				Content []harnessv2.ContentBlock `json:"content"`
				Model   string                   `json:"model,omitempty"`
				Usage   struct {
					InputTokens           uint64  `json:"inputTokens,omitempty"`
					OutputTokens          uint64  `json:"outputTokens,omitempty"`
					CachedInputTokens     *uint64 `json:"cachedInputTokens,omitempty"`
					CacheWriteInputTokens *uint64 `json:"cacheWriteInputTokens,omitempty"`
					Scope                 string  `json:"scope,omitempty"`
					Reported              bool    `json:"reported,omitempty"`
					Complete              bool    `json:"complete,omitempty"`
					ContextWindowUsed     *uint64 `json:"contextWindowUsed,omitempty"`
					ContextWindowSize     *uint64 `json:"contextWindowSize,omitempty"`
				} `json:"usage,omitempty"`
			}
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&legacyResult); err != nil {
				t.Fatalf("legacy decoder rejected completion: %v", err)
			}
			if legacyResult.Usage.Reported != test.wantReported || len(legacyResult.Content) != 1 || legacyResult.Content[0].Text != "done" {
				t.Fatalf("legacy result = %#v, want completion with usage reported: %t", legacyResult, test.wantReported)
			}
		})
	}
}

func TestCompletedEventWithoutAgentUsageHasNone(t *testing.T) {
	event := completedEventWithUsage(t, nil)
	if usage := event.Completed.Result.Usage; usage != (harnessv2.UsageUpdate{}) {
		t.Fatalf("completed usage = %#v, want none", usage)
	}
}

func TestCompletedEventAddsCacheBackToInputWhenAgentExcludesIt(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{
		InputTokens: new(int64(12)), OutputTokens: new(int64(300)), CachedReadTokens: new(int64(40000)),
		CachedWriteTokens: new(int64(500)), TotalTokens: new(int64(40812)),
	})
	usage := event.Completed.Result.Usage
	if usage.InputTokens != 40512 || usage.OutputTokens != 300 || !usage.Reported ||
		usage.CachedInputTokens == nil || *usage.CachedInputTokens != 40000 ||
		usage.CacheWriteInputTokens == nil || *usage.CacheWriteInputTokens != 500 {
		t.Fatalf("completed usage = %#v, want 40512 input including the cache", usage)
	}
}

func TestCompletedEventKeepsInputWhenAgentIncludesCache(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{
		InputTokens: new(int64(1000)), OutputTokens: new(int64(50)), CachedReadTokens: new(int64(600)),
		TotalTokens: new(int64(1050)),
	})
	if usage := event.Completed.Result.Usage; usage.InputTokens != 1000 || usage.CachedInputTokens == nil || *usage.CachedInputTokens != 600 {
		t.Fatalf("completed usage = %#v, want input kept as reported", usage)
	}
}

func TestCompletedEventReconcilesThoughtTokens(t *testing.T) {
	for _, test := range []struct {
		name   string
		output int64
	}{
		{name: "separate thought tokens", output: 20},
		{name: "thought tokens already in output", output: 25},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := completedEventWithUsage(t, &acp.PromptUsage{
				InputTokens: new(int64(10)), OutputTokens: new(test.output), ThoughtTokens: new(int64(5)),
				CachedReadTokens: new(int64(100)), TotalTokens: new(int64(135)),
			})
			usage := event.Completed.Result.Usage
			if total := usage.InputTokens + usage.OutputTokens; usage.InputTokens != 110 || usage.OutputTokens != 25 || total != 135 {
				t.Fatalf("completed usage = %#v, total = %d; want 110 input, 25 output, 135 total", usage, total)
			}
		})
	}
}

func TestCompletedEventPrefersCacheExclusiveSplitWhenCacheCannotFitInInput(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{
		InputTokens: new(int64(10)), OutputTokens: new(int64(200)), ThoughtTokens: new(int64(100)),
		CachedReadTokens: new(int64(100)), TotalTokens: new(int64(310)),
	})
	usage := event.Completed.Result.Usage
	if usage.InputTokens != 110 || usage.OutputTokens != 200 || usage.CachedInputTokens == nil || *usage.CachedInputTokens != 100 {
		t.Fatalf("completed usage = %#v, want 110 input with 100 cached", usage)
	}
}

func TestCompletedEventRequiresBothCountsToInferCacheSplit(t *testing.T) {
	for _, test := range []struct {
		name      string
		output    *int64
		wantInput uint64
	}{
		{name: "missing output", wantInput: 1000},
		{name: "explicitly zero output", output: new(int64(0)), wantInput: 1100},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := completedEventWithUsage(t, &acp.PromptUsage{
				InputTokens: new(int64(1000)), OutputTokens: test.output,
				CachedReadTokens: new(int64(100)), TotalTokens: new(int64(1100)),
			})
			encoded, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			var decoded harnessv2.Event
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			usage := decoded.Completed.Result.Usage
			if usage.InputTokens != test.wantInput || usage.MissingInputTokens || usage.MissingOutputTokens != (test.output == nil) {
				t.Fatalf("decoded usage = %#v, want %d input and output present: %t", usage, test.wantInput, test.output != nil)
			}
		})
	}
}

func TestCompletedEventPreservesCacheWithoutSupportedInputCount(t *testing.T) {
	event := completedEventWithUsage(t, &acp.PromptUsage{
		InputTokens: new(int64(10)), CachedReadTokens: new(int64(100)), CachedWriteTokens: new(int64(5)), TotalTokens: new(int64(115)),
	})
	usage := event.Completed.Result.Usage
	if !usage.Reported || !usage.MissingInputTokens || !usage.MissingOutputTokens || usage.InputTokens != 0 || usage.OutputTokens != 0 ||
		usage.CachedInputTokens == nil || *usage.CachedInputTokens != 100 || usage.CacheWriteInputTokens == nil || *usage.CacheWriteInputTokens != 5 {
		t.Fatalf("completed usage = %#v, want only cache counts", usage)
	}
	if err := event.Completed.Result.Validate(); err != nil {
		t.Fatalf("completed result is invalid: %v", err)
	}
}

func TestTerminalResultLimitDropsOptionalUsage(t *testing.T) {
	server := &Server{}
	prompt := &promptState{sequence: 1, redactor: newCredentialRedactor()}
	prompt.assistant.WriteString("done")
	state := &sessionState{}
	result := acp.PromptResult{
		Outcome: acp.PromptOutcomeCompleted, StopReason: acp.StopReasonEndTurn, Accepted: true,
		SettledAt: time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC),
	}
	baseline := server.buildTerminalEventLocked(state, prompt, result, result.SettledAt)
	encoded, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	limit := len(encoded)
	server.cfg.Capabilities.Limits.MaxTerminalResultBytes = limit
	result.Usage = &acp.PromptUsage{InputTokens: new(int64(10)), OutputTokens: new(int64(5))}
	if serializedEventWithinLimit(server.buildTerminalEventLocked(state, prompt, result, result.SettledAt), limit) {
		t.Fatal("test event with usage must exceed the limit")
	}
	prompt.sequence = 0
	event, settled, err := server.terminalEvent(state, prompt, result)
	if err != nil || settled.Outcome != acp.PromptOutcomeCompleted || event.Type != harnessv2.EventCompleted {
		t.Fatalf("terminal event = %#v, result = %#v, err = %v", event, settled, err)
	}
	if event.Completed.Result.Usage != (harnessv2.UsageUpdate{}) || !serializedEventWithinLimit(event, limit) {
		t.Fatalf("terminal result should fit without usage: %#v", event.Completed.Result)
	}
}

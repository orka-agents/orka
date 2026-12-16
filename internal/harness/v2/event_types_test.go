package v2

import "testing"

const (
	eventTypesTestToolCallID = "call-1"
	eventTypesTestResultText = "done"
)

func TestToolCallUpdateValidateRequiresOmittedContentToBeEmpty(t *testing.T) {
	for _, update := range []ToolCallUpdate{
		{
			ToolCallID: eventTypesTestToolCallID, Status: ToolCallStatusCompleted, ContentOmitted: true,
			Content: []ContentBlock{{Type: ContentBlockText, Text: "partial"}},
		},
		{
			ToolCallID: eventTypesTestToolCallID, Status: ToolCallStatusCompleted, ContentOmitted: true, ContentReplace: true,
		},
	} {
		if err := update.Validate(); err == nil {
			t.Fatalf("ToolCallUpdate.Validate(%#v) error = nil, want invalid omitted content rejection", update)
		}
	}
	if err := (ToolCallUpdate{
		ToolCallID: eventTypesTestToolCallID, Status: ToolCallStatusCompleted, ContentOmitted: true,
	}).Validate(); err != nil {
		t.Fatalf("validate omitted tool content: %v", err)
	}
}

func TestUsageUpdateValidateAllowsEmptySnapshot(t *testing.T) {
	event := UpdateEvent{Kind: UpdateUsage, Usage: &UsageUpdate{}}
	if err := event.Validate(); err != nil {
		t.Fatalf("validate zero usage snapshot: %v", err)
	}
}

func TestProviderUsageRequiresReportedAttemptCounts(t *testing.T) {
	valid := UsageUpdate{ProviderReported: true, Reported: true, Scope: "attempt"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*UsageUpdate){
		func(u *UsageUpdate) { u.Scope = "session" },
		func(u *UsageUpdate) { u.Reported = false },
		func(u *UsageUpdate) { u.MissingInputTokens = true },
		func(u *UsageUpdate) { u.MissingOutputTokens = true },
		func(u *UsageUpdate) { u.ContextWindowUsed, u.ContextWindowSize = new(uint64(1)), new(uint64(2)) },
	} {
		bad := valid
		change(&bad)
		if bad.Validate() == nil {
			t.Fatalf("accepted invalid provider counts: %+v", bad)
		}
	}
}

func TestUsageUpdateValidateCacheCountsWithinInput(t *testing.T) {
	for _, test := range []struct {
		name    string
		usage   UsageUpdate
		invalid bool
	}{
		{name: "unavailable cache", usage: UsageUpdate{Reported: true, Complete: true}},
		{name: "reported zero cache", usage: UsageUpdate{
			CachedInputTokens: new(uint64(0)), CacheWriteInputTokens: new(uint64(0)), Reported: true, Complete: true,
		}},
		{name: "cache below input", usage: UsageUpdate{
			InputTokens: 100, CachedInputTokens: new(uint64(60)), CacheWriteInputTokens: new(uint64(10)), Reported: true, Complete: true,
		}},
		{name: "cache equals input", usage: UsageUpdate{
			InputTokens: 100, CachedInputTokens: new(uint64(60)), CacheWriteInputTokens: new(uint64(40)), Reported: true, Complete: true,
		}},
		{name: "maximum inclusive input", usage: UsageUpdate{
			InputTokens: ^uint64(0), CachedInputTokens: new(^uint64(0)), CacheWriteInputTokens: new(uint64(0)),
		}},
		{name: "cache read exceeds zero input", usage: UsageUpdate{
			CachedInputTokens: new(uint64(100)), Reported: true, Complete: true,
		}, invalid: true},
		{name: "cache write exceeds input", usage: UsageUpdate{
			InputTokens: 50, CacheWriteInputTokens: new(uint64(100)), Reported: true, Complete: true,
		}, invalid: true},
		{name: "combined cache exceeds input", usage: UsageUpdate{
			InputTokens: 100, CachedInputTokens: new(uint64(60)), CacheWriteInputTokens: new(uint64(50)), Reported: true, Complete: true,
		}, invalid: true},
		{name: "combined cache overflows", usage: UsageUpdate{
			InputTokens: ^uint64(0), CachedInputTokens: new(^uint64(0)), CacheWriteInputTokens: new(uint64(1)),
		}, invalid: true},
		{name: "legacy cache exceeds input", usage: UsageUpdate{
			InputTokens: 10, CachedInputTokens: new(uint64(11)),
		}, invalid: true},
		{name: "partial cache exceeds input", usage: UsageUpdate{
			InputTokens: 10, CacheWriteInputTokens: new(uint64(11)), Reported: true,
		}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			update := UpdateEvent{Kind: UpdateUsage, Usage: &test.usage}
			result := PromptResult{
				Content: []ContentBlock{{Type: ContentBlockText, Text: eventTypesTestResultText}},
				Usage:   test.usage,
			}
			for name, err := range map[string]error{"update": update.Validate(), "result": result.Validate()} {
				if (err != nil) != test.invalid {
					t.Errorf("%s validation error = %v, want invalid=%t", name, err, test.invalid)
				}
			}
		})
	}
}

func TestPromptResultValidateRejectsInvalidContextWindowUsage(t *testing.T) {
	used, smallerSize, zero := uint64(2), uint64(1), uint64(0)
	tests := []struct {
		name  string
		usage UsageUpdate
	}{
		{name: "missing size", usage: UsageUpdate{ContextWindowUsed: &used}},
		{name: "zero size", usage: UsageUpdate{ContextWindowUsed: &zero, ContextWindowSize: &zero}},
		{name: "used exceeds size", usage: UsageUpdate{ContextWindowUsed: &used, ContextWindowSize: &smallerSize}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := PromptResult{
				Content: []ContentBlock{{Type: ContentBlockText, Text: eventTypesTestResultText}},
				Usage:   test.usage,
			}
			if err := result.Validate(); err == nil {
				t.Fatal("PromptResult.Validate() error = nil, want invalid usage rejection")
			}
		})
	}
}

func TestNonSuccessUsageRequiresPartialAttemptCounts(t *testing.T) {
	for _, tt := range []struct {
		name    string
		usage   *UsageUpdate
		invalid bool
	}{
		{name: "omitted"},
		{name: "zero", usage: &UsageUpdate{Scope: "attempt", Reported: true}},
		{name: "output only", usage: &UsageUpdate{Scope: "attempt", Reported: true, MissingInputTokens: true, OutputTokens: 8}},
		{name: "cache only", usage: &UsageUpdate{Scope: "attempt", Reported: true, MissingInputTokens: true, MissingOutputTokens: true, CachedInputTokens: new(uint64(27))}},
		{name: "absent", usage: &UsageUpdate{Scope: "attempt", Reported: true, MissingInputTokens: true, MissingOutputTokens: true}, invalid: true},
		{name: "unreported", usage: &UsageUpdate{Scope: "attempt", InputTokens: 7}, invalid: true},
		{name: "complete", usage: &UsageUpdate{Scope: "attempt", Reported: true, Complete: true}, invalid: true},
		{name: "session", usage: &UsageUpdate{Scope: "session", Reported: true, InputTokens: 9}, invalid: true},
		{name: "occupancy", usage: &UsageUpdate{Scope: "attempt", Reported: true, ContextWindowUsed: new(uint64(1)), ContextWindowSize: new(uint64(30))}, invalid: true},
		{name: "cache exceeds input", usage: &UsageUpdate{Scope: "attempt", Reported: true, InputTokens: 3, CachedInputTokens: new(uint64(4))}, invalid: true},
		{name: "contradictory count", usage: &UsageUpdate{Scope: "attempt", Reported: true, MissingInputTokens: true, InputTokens: 3}, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failed := FailedEvent{StopReason: ACPStopReasonMaxTokens, Code: "limit", Message: "limit exceeded", Usage: tt.usage}
			cancelled := CancelledEvent{StopReason: ACPStopReasonCancelled, Usage: tt.usage}
			for _, err := range []error{failed.Validate(), cancelled.Validate()} {
				if (err != nil) != tt.invalid {
					t.Fatalf("validation error = %v, want invalid = %t", err, tt.invalid)
				}
			}
		})
	}
}

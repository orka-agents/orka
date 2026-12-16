package v2

import (
	"strings"
	"testing"
)

func TestAgentSessionConfigurationWrapUpTurnPercent(t *testing.T) {
	base := AgentSessionConfiguration{AgentUID: "agent-uid", AgentGeneration: 1, ProviderKind: "claude", Model: "model", MaxTurns: 80}
	for _, tt := range []struct {
		name    string
		percent int32
		wantErr bool
	}{
		{"unset", 0, false},
		{"minimum", MinWrapUpTurnPercent, false},
		{"typical", 75, false},
		{"maximum", MaxWrapUpTurnPercent, false},
		{"hundred", 100, true},
		{"negative", -1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configuration := base
			configuration.WrapUpTurnPercent = tt.percent
			if err := configuration.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestAgentConfigurationDigestOmitsUnsetWrapUpTurnPercent(t *testing.T) {
	configuration := AgentSessionConfiguration{AgentUID: "agent-uid", AgentGeneration: 1, ProviderKind: "codex", Model: "model", MaxTurns: 80}
	canonical, err := CanonicalValue(configuration)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(canonical), "wrapUpTurnPercent") {
		t.Fatalf("unset wrap-up percent entered the canonical configuration: %s", canonical)
	}
	unset, err := CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	configuration.WrapUpTurnPercent = 75
	set, err := CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	if set == unset {
		t.Fatal("wrap-up percent does not bind the configuration digest")
	}
	if _, err := CanonicalLegacyAgentConfigurationDigest(configuration, true); err == nil {
		t.Fatal("legacy digest accepted a wrap-up percent")
	}
}

func TestWrapUpTurnThreshold(t *testing.T) {
	for _, tt := range []struct {
		maxTurns, percent, want int32
	}{
		{80, 75, 60},
		{40, 75, 30},
		{10, 33, 4},
		{4, 50, 2},
		{1, 75, 0},
		{2, 99, 0},
		{80, 0, 0},
		{80, 100, 0},
		{0, 75, 0},
	} {
		if got := WrapUpTurnThreshold(tt.maxTurns, tt.percent); got != tt.want {
			t.Errorf("WrapUpTurnThreshold(%d, %d) = %d, want %d", tt.maxTurns, tt.percent, got, tt.want)
		}
	}
}

func TestTerminalEventTurnBudgetValidation(t *testing.T) {
	completed := CompletedEvent{
		StopReason: ACPStopReasonEndTurn,
		Result:     PromptResult{Content: []ContentBlock{{Type: ContentBlockText, Text: "done"}}},
	}
	failed := FailedEvent{StopReason: ACPStopReasonMaxTurnRequests, Code: "turn_limit", Message: "limit"}
	for _, tt := range []struct {
		name    string
		budget  *TurnBudget
		wantErr bool
	}{
		{"absent", nil, false},
		{"at limit", &TurnBudget{Used: 80, Limit: 80}, false},
		{"unused", &TurnBudget{Used: 0, Limit: 1}, false},
		{"over limit", &TurnBudget{Used: 81, Limit: 80}, true},
		{"negative", &TurnBudget{Used: -1, Limit: 80}, true},
		{"zero limit", &TurnBudget{Used: 0, Limit: 0}, true},
		{"limit too large", &TurnBudget{Used: 1, Limit: MaxAgentMaxTurns + 1}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			completed.TurnBudget, failed.TurnBudget = tt.budget, tt.budget
			if err := completed.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("completed Validate() = %v, wantErr %t", err, tt.wantErr)
			}
			if err := failed.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("failed Validate() = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

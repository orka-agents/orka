package v2

import "testing"

func TestAgentSessionConfigurationToolOutputTokenLimit(t *testing.T) {
	base := AgentSessionConfiguration{AgentUID: "agent-uid", AgentGeneration: 1, ProviderKind: "codex", Model: "model", MaxTurns: 5}
	for _, tt := range []struct {
		name     string
		provider string
		limit    int32
		wantErr  bool
	}{
		{"unset", "codex", 0, false},
		{"minimum", "codex", MinToolOutputTokenLimit, false},
		{"maximum", "codex", MaxToolOutputTokenLimit, false},
		{"below", "codex", MinToolOutputTokenLimit - 1, true},
		{"above", "codex", MaxToolOutputTokenLimit + 1, true},
		{"negative", "codex", -1, true},
		{"claude", "claude", 4096, true},
		{"opencode", "opencode", 4096, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configuration := base
			configuration.ProviderKind, configuration.ToolOutputTokenLimit = tt.provider, tt.limit
			if err := configuration.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

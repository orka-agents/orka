package v2

import "testing"

func TestAgentSessionConfigurationAutoCompactTokenLimit(t *testing.T) {
	base := AgentSessionConfiguration{AgentUID: "agent-uid", AgentGeneration: 1, ProviderKind: "codex", Model: "model", MaxTurns: 5}
	for _, tt := range []struct {
		name     string
		provider string
		limit    int32
		wantErr  bool
	}{
		{"unset", "codex", 0, false},
		{"minimum", "codex", MinAutoCompactTokenLimit, false},
		{"maximum", "codex", MaxAutoCompactTokenLimit, false},
		{"below", "codex", MinAutoCompactTokenLimit - 1, true},
		{"above", "codex", MaxAutoCompactTokenLimit + 1, true},
		{"negative", "codex", -1, true},
		{"claude", "claude", 100000, true},
		{"copilot", "copilot", 100000, true},
		{"opencode", "opencode", 100000, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configuration := base
			configuration.ProviderKind, configuration.AutoCompactTokenLimit = tt.provider, tt.limit
			if err := configuration.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestAutoCompactTokenLimitChangesConfigurationDigestOnlyWhenSet(t *testing.T) {
	base := AgentSessionConfiguration{AgentUID: "agent-uid", AgentGeneration: 1, ProviderKind: "codex", Model: "model", MaxTurns: 5}
	unset, err := CanonicalAgentConfigurationDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	const preAutoCompactDigest = "sha256:df923e0641e2ebe182fac039c200d0f1f4353037e2f6c5861d015d62394c014b"
	if unset != preAutoCompactDigest {
		t.Fatalf("configuration digest without auto compact token limit = %q, want pre-change digest %q", unset, preAutoCompactDigest)
	}
	set := base
	set.AutoCompactTokenLimit = 100000
	withLimit, err := CanonicalAgentConfigurationDigest(set)
	if err != nil {
		t.Fatal(err)
	}
	if unset == withLimit {
		t.Fatal("auto compact token limit must change the configuration digest")
	}
	if _, err := CanonicalLegacyAgentConfigurationDigest(set, true); err == nil {
		t.Fatal("legacy configuration digest must reject an auto compact token limit")
	}
}

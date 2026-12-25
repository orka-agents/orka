/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package genai

import "testing"

func TestNormalizeProviderName(t *testing.T) {
	tests := map[string]string{
		"openai":          ProviderOpenAI,
		"azure-openai":    ProviderAzureOpenAI,
		"azure.ai.openai": ProviderAzureOpenAI,
		"anthropic":       ProviderAnthropic,
		"bedrock":         ProviderAWSBedrock,
		"unknown-gateway": "unknown-gateway",
	}
	for input, want := range tests {
		if got := NormalizeProviderName(input); got != want {
			t.Fatalf("NormalizeProviderName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAgentRuntimeProviderNamesTheWireAPI(t *testing.T) {
	for _, test := range []struct{ runtime, model, wantProvider, wantModel string }{
		{"claude", "claude-sonnet-4", ProviderAnthropic, "claude-sonnet-4"},
		{"codex", "gpt-5", ProviderOpenAI, "gpt-5"},
		{"opencode", "anthropic/claude-sonnet-4", ProviderOpenAI, "claude-sonnet-4"},
		{"opencode", "openai/gpt-5", ProviderOpenAI, "gpt-5"},
		{"opencode", "gpt-5", "", "gpt-5"},
	} {
		provider, model := AgentRuntimeProvider(test.runtime, test.model)
		if provider != test.wantProvider || model != test.wantModel {
			t.Errorf("AgentRuntimeProvider(%q, %q) = %q, %q; want %q, %q", test.runtime, test.model, provider, model, test.wantProvider, test.wantModel)
		}
	}
}

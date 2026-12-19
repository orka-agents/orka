package supervisor

import (
	"encoding/json"
	"testing"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func codexProjectionConfigWithAutoCompact(t *testing.T, limit int32, restore bool) map[string]any {
	t.Helper()
	request := testProviderProjectionRequest(t, providerKindCodex, "gpt-test", "", "", nil, nil, true)
	request.AgentConfiguration.AutoCompactTokenLimit = limit
	digest, err := harnessv2.CanonicalAgentConfigurationDigest(*request.AgentConfiguration)
	if err != nil {
		t.Fatal(err)
	}
	request.Profile.AgentConfigurationDigest = digest
	if restore {
		request.NativeRestore = &harnessv2.NativeSessionRestore{}
	}
	projection, err := codexSessionProjection(request, acp.SessionPaths{Home: "/sessions/private/home"}, ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session"}, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(projection.Environment["CODEX_CONFIG"]), &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestCodexSessionProjectionAutoCompactTokenLimit(t *testing.T) {
	config := codexProjectionConfigWithAutoCompact(t, 120000, false)
	if config["model_auto_compact_token_limit"] != float64(120000) {
		t.Fatalf("model_auto_compact_token_limit = %v, want 120000", config["model_auto_compact_token_limit"])
	}
	config = codexProjectionConfigWithAutoCompact(t, 120000, true)
	if config["model_auto_compact_token_limit"] != float64(120000) || config["sandbox_mode"] != "read-only" {
		t.Fatalf("restored native session config = %#v", config)
	}
	config = codexProjectionConfigWithAutoCompact(t, 0, false)
	if _, ok := config["model_auto_compact_token_limit"]; ok {
		t.Fatalf("model_auto_compact_token_limit set without a limit: %#v", config)
	}
}

func TestProviderCapabilitiesAutoCompactTokenLimit(t *testing.T) {
	for provider, want := range map[string]bool{providerKindCodex: true, providerKindClaude: false, providerKindCopilot: false, "opencode": false} {
		if got := providerCapabilities(provider, "model").SupportsAutoCompactTokenLimit; got != want {
			t.Fatalf("%s SupportsAutoCompactTokenLimit = %t, want %t", provider, got, want)
		}
	}
}

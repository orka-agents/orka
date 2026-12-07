package supervisor

import (
	"encoding/json"
	"testing"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func codexProjectionConfigWithLimit(t *testing.T, limit int32) map[string]any {
	t.Helper()
	request := testProviderProjectionRequest(t, providerKindCodex, "gpt-test", "", "", nil, nil, true)
	request.AgentConfiguration.ToolOutputTokenLimit = limit
	digest, err := harnessv2.CanonicalAgentConfigurationDigest(*request.AgentConfiguration)
	if err != nil {
		t.Fatal(err)
	}
	request.Profile.AgentConfigurationDigest = digest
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

func TestCodexSessionProjectionToolOutputTokenLimit(t *testing.T) {
	config := codexProjectionConfigWithLimit(t, 4096)
	if config["tool_output_token_limit"] != float64(4096) {
		t.Fatalf("tool_output_token_limit = %v, want 4096", config["tool_output_token_limit"])
	}
	config = codexProjectionConfigWithLimit(t, 0)
	if _, ok := config["tool_output_token_limit"]; ok {
		t.Fatalf("tool_output_token_limit set without a limit: %#v", config)
	}
}

func TestCodexNativeRestoreProjectsToolOutputTokenLimit(t *testing.T) {
	request := testProviderProjectionRequest(t, providerKindCodex, "gpt-test", "", "", nil, nil, true)
	request.AgentConfiguration.ToolOutputTokenLimit = 4096
	digest, err := harnessv2.CanonicalAgentConfigurationDigest(*request.AgentConfiguration)
	if err != nil {
		t.Fatal(err)
	}
	request.Profile.AgentConfigurationDigest = digest
	request.NativeRestore = &harnessv2.NativeSessionRestore{}
	projection, err := codexSessionProjection(request, acp.SessionPaths{Home: "/sessions/private/home"}, ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session"}, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(projection.Environment["CODEX_CONFIG"]), &config); err != nil {
		t.Fatal(err)
	}
	if config["tool_output_token_limit"] != float64(4096) || config["sandbox_mode"] != "read-only" {
		t.Fatalf("restored native session config = %#v", config)
	}
}

func TestProviderCapabilitiesToolOutputTokenLimit(t *testing.T) {
	for provider, want := range map[string]bool{providerKindCodex: true, providerKindClaude: false, providerKindCopilot: false, "opencode": false} {
		if got := providerCapabilities(provider, "model").SupportsToolOutputTokenLimit; got != want {
			t.Fatalf("%s SupportsToolOutputTokenLimit = %t, want %t", provider, got, want)
		}
	}
}

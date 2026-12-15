package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/tools"
)

func brokeredWaitProjectionRequest(t *testing.T, provider string, withWait bool) harnessv2.CreateRuntimeSessionRequest {
	t.Helper()
	allowed := []string{"Glob", "Grep", "Read"}
	if withWait {
		allowed = append(allowed, "wait_for_tasks")
	}
	request := testProviderProjectionRequest(t, provider, "gpt-test", "", "", allowed, nil, true)
	request.Profile.WorkspaceIntent = harnessv2.WorkspaceIntentRead
	return request
}

func TestMCPClientToolTimeoutOutlastsBrokeredWait(t *testing.T) {
	if harnessv2.MCPBrokeredWaitClientTimeout <= tools.RepositoryValidationWaitTimeout {
		t.Fatalf("client tool timeout %s does not outlast the brokered wait %s", harnessv2.MCPBrokeredWaitClientTimeout, tools.RepositoryValidationWaitTimeout)
	}
	if harnessv2.MCPBrokeredWaitClientTimeout <= 5*time.Minute {
		t.Fatalf("client tool timeout %s does not exceed the 300s Codex default", harnessv2.MCPBrokeredWaitClientTimeout)
	}
}

func TestCodexSessionProjectionRaisesMCPToolTimeoutForBrokeredWait(t *testing.T) {
	home := t.TempDir()
	if err := writeCodexHomeConfig(acp.SessionPaths{Home: home}, "http://127.0.0.1:43210/_orka/provider/session"); err != nil {
		t.Fatal(err)
	}
	request := brokeredWaitProjectionRequest(t, providerKindCodex, true)
	projection, err := codexSessionProjection(request, acp.SessionPaths{Home: home}, ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session"}, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	if projection.Environment[codexDisableMCPConfigFilteringEnv] != "true" {
		t.Fatalf("projection environment = %#v, want MCP config filtering disabled", projection.Environment)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[mcp_servers.orka]", "tool_timeout_sec = 660", `url = "http://127.0.0.1:1/"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("codex config.toml = %q, want containing %q", data, want)
		}
	}
}

func TestCodexSessionProjectionLeavesMCPToolTimeoutWithoutBrokeredWait(t *testing.T) {
	home := t.TempDir()
	if err := writeCodexHomeConfig(acp.SessionPaths{Home: home}, "http://127.0.0.1:43210/_orka/provider/session"); err != nil {
		t.Fatal(err)
	}
	request := brokeredWaitProjectionRequest(t, providerKindCodex, false)
	projection, err := codexSessionProjection(request, acp.SessionPaths{Home: home}, ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session"}, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := projection.Environment[codexDisableMCPConfigFilteringEnv]; ok {
		t.Fatalf("projection environment = %#v, want MCP config filtering untouched", projection.Environment)
	}
	data, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "mcp_servers") || strings.Contains(string(data), "tool_timeout_sec") {
		t.Fatalf("codex config.toml = %q, want no MCP server override", data)
	}
}

func TestOpenCodeSessionConfigRaisesMCPTimeoutForBrokeredWait(t *testing.T) {
	paths := acp.SessionPaths{Workspace: "/sessions/private/workspace", Home: "/sessions/private/home"}
	proxy := ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session", Credential: "placeholder"}
	for _, withWait := range []bool{true, false} {
		request := brokeredWaitProjectionRequest(t, providerKindOpencode, withWait)
		content, err := openCodeSessionConfig("openai/gpt-test", testOpenCodeModelLimits(), harnessv2.WorkspaceIntentWrite, request, paths, proxy)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Experimental map[string]any `json:"experimental"`
		}
		if err := json.Unmarshal(content, &config); err != nil {
			t.Fatal(err)
		}
		got, present := config.Experimental["mcp_timeout"]
		if withWait && got != float64(harnessv2.MCPBrokeredWaitClientTimeout.Milliseconds()) {
			t.Fatalf("mcp_timeout = %v, want %d", got, harnessv2.MCPBrokeredWaitClientTimeout.Milliseconds())
		}
		if !withWait && present {
			t.Fatalf("mcp_timeout set without the brokered wait tool: %#v", config.Experimental)
		}
	}
}

func TestAgentKitMCPCallTimeoutCoversBrokeredWait(t *testing.T) {
	waiting := brokeredWaitProjectionRequest(t, providerKindAgentKit, true)
	if got := agentKitMCPCallTimeout(waiting); got != harnessv2.MCPBrokeredWaitClientTimeout {
		t.Fatalf("AgentKit timeout with wait_for_tasks = %s, want %s", got, harnessv2.MCPBrokeredWaitClientTimeout)
	}
	if got := agentKitMCPCallTimeout(brokeredWaitProjectionRequest(t, providerKindAgentKit, false)); got != 0 {
		t.Fatalf("AgentKit timeout without wait_for_tasks = %s, want unset", got)
	}
	waiting.MCPConfiguration.ApprovalPolicy.RequiredTools = []string{"lookup"}
	if got := agentKitMCPCallTimeout(waiting); got != harnessv2.MCPApprovalCallTimeout {
		t.Fatalf("AgentKit timeout with approvals = %s, want %s", got, harnessv2.MCPApprovalCallTimeout)
	}
}

func TestClaudeSessionEnvironmentRaisesMCPToolTimeoutForBrokeredWait(t *testing.T) {
	profile, err := providerProfile(providerKindClaude, "claude-test", harnessv2.WorkspaceIntentRead)
	if err != nil {
		t.Fatal(err)
	}
	proxy := ProviderProxyBinding{BaseURL: "http://127.0.0.1:43210/_orka/provider/session", Credential: "placeholder"}
	waiting, err := profile.EnvironmentForSession(brokeredWaitProjectionRequest(t, providerKindClaude, true), acp.SessionPaths{Home: "/sessions/private/home"}, proxy)
	if err != nil {
		t.Fatal(err)
	}
	if waiting[claudeMCPToolTimeoutEnv] != "660000" {
		t.Fatalf("%s = %q, want 660000", claudeMCPToolTimeoutEnv, waiting[claudeMCPToolTimeoutEnv])
	}
	idle, err := profile.EnvironmentForSession(brokeredWaitProjectionRequest(t, providerKindClaude, false), acp.SessionPaths{Home: "/sessions/private/home"}, proxy)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := idle[claudeMCPToolTimeoutEnv]; ok {
		t.Fatalf("%s set without the brokered wait tool", claudeMCPToolTimeoutEnv)
	}
}

func TestBrokeredWaitCallTimeoutKeepsTheApprovalBound(t *testing.T) {
	request := brokeredWaitProjectionRequest(t, providerKindCodex, true)
	if got := brokeredWaitCallTimeout(request); got != harnessv2.MCPBrokeredWaitClientTimeout {
		t.Fatalf("timeout = %s, want %s", got, harnessv2.MCPBrokeredWaitClientTimeout)
	}
	request.MCPConfiguration.ApprovalPolicy.RequiredTools = []string{"lookup"}
	if got := brokeredWaitCallTimeout(request); got != harnessv2.MCPApprovalCallTimeout {
		t.Fatalf("timeout with approvals = %s, want %s", got, harnessv2.MCPApprovalCallTimeout)
	}
	if got := brokeredWaitCallTimeout(brokeredWaitProjectionRequest(t, providerKindCodex, false)); got != 0 {
		t.Fatalf("timeout without the wait tool = %s, want 0", got)
	}
}

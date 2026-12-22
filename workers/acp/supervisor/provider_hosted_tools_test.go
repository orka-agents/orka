package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/stretchr/testify/require"
)

func denyProviderHostedTools(cfg *Config) {
	cfg.Provider.Kind = providerKindClaude
	cfg.Capabilities.Provider.ProviderKinds = []string{providerKindClaude}
	cfg.ProviderProxy.ProviderKind = providerKindClaude
	cfg.ProviderProxy.DenyProviderHostedTools = true
	cfg.Capabilities.ProviderHostedTools = harnessv2.EnumeratedProviderHostedTools()
}

func newProviderHostedToolsServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	server, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Close(ctx)
	})
	return server
}

func TestProviderHostedToolsAreNegotiatedForExactOptIn(t *testing.T) {
	cfg, _ := newTestConfigWithUpstream(t, "immediate", "http://127.0.0.1:1", strings.Repeat("p", 32))
	denyProviderHostedTools(&cfg)
	server := newProviderHostedToolsServer(t, cfg)
	for _, test := range []struct {
		name    string
		values  []string
		present bool
	}{
		{name: "absent"},
		{name: "unsupported version", values: []string{"2"}},
		{name: "boolean", values: []string{"true"}},
		{name: "repeated", values: []string{"1", "1"}},
		{name: "exact", values: []string{"1"}, present: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, harnessv2.CapabilitiesPath, nil)
			for _, value := range test.values {
				request.Header.Add(harnessv2.ProviderHostedToolsHeader, value)
			}
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			require.Contains(t, response.Header().Get("Vary"), harnessv2.ProviderHostedToolsHeader)
			decoder := json.NewDecoder(bytes.NewReader(response.Body.Bytes()))
			decoder.DisallowUnknownFields()
			err := decoder.Decode(&legacyNativeCapabilities{})
			if test.present {
				require.Error(t, err)
				require.Contains(t, response.Body.String(), `"providerHostedTools":[]`)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, response.Body.String(), "providerHostedTools")
		})
	}

	endpoint := httptest.NewServer(server.Handler())
	defer endpoint.Close()
	client, err := harnessv2.NewClient(endpoint.URL)
	require.NoError(t, err)
	capabilities, err := client.CapabilitiesWithProviderHostedTools(t.Context())
	require.NoError(t, err)
	require.NoError(t, capabilities.RequireNoProviderHostedTools(cfg.Fence.RuntimeProfileDigest))
	_, err = client.Capabilities(t.Context())
	require.NoError(t, err)
}

func TestUnprovenRuntimeOmitsProviderHostedTools(t *testing.T) {
	server, cfg, _ := newTestServer(t, "immediate")
	endpoint := httptest.NewServer(server.Handler())
	defer endpoint.Close()
	client, err := harnessv2.NewClient(endpoint.URL)
	require.NoError(t, err)
	capabilities, err := client.CapabilitiesWithProviderHostedTools(t.Context())
	require.NoError(t, err)
	require.True(t, capabilities.ProviderHostedTools.IsZero())
	require.ErrorIs(t, capabilities.RequireNoProviderHostedTools(cfg.Fence.RuntimeProfileDigest), harnessv2.ErrProviderHostedToolsUnknown)
}

func TestConfigRejectsUnenforcedProviderHostedToolsClaim(t *testing.T) {
	base, _ := newTestConfigWithUpstream(t, "immediate", "http://127.0.0.1:1", strings.Repeat("p", 32))
	require.NoError(t, base.Validate())
	for _, test := range []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "claim without proxy enforcement", mutate: func(cfg *Config) { cfg.ProviderProxy.DenyProviderHostedTools = false }},
		{name: "enforcement without claim", mutate: func(cfg *Config) { cfg.Capabilities.ProviderHostedTools = harnessv2.ProviderHostedTools{} }},
		{name: "nonempty claim", mutate: func(cfg *Config) {
			cfg.Capabilities.ProviderHostedTools = harnessv2.EnumeratedProviderHostedTools("web_search")
		}},
		{name: "null claim", mutate: func(cfg *Config) {
			require.NoError(t, json.Unmarshal([]byte("null"), &cfg.Capabilities.ProviderHostedTools))
		}},
		{name: "unsupported provider", mutate: func(cfg *Config) {
			cfg.Provider.Kind = providerKindCodex
			cfg.Capabilities.Provider.ProviderKinds = []string{providerKindCodex}
			cfg.ProviderProxy.ProviderKind = providerKindCodex
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			denyProviderHostedTools(&cfg)
			require.NoError(t, cfg.Validate())
			test.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), "provider-hosted tools")
		})
	}
}

func TestCreateSessionRefusesWebToolsWhenProviderHostedToolsAreDenied(t *testing.T) {
	for _, test := range []struct {
		name      string
		allowed   []string
		allowBash bool
	}{
		{name: "web search", allowed: []string{providerToolRead, providerToolWebSearch}},
		{name: "web fetch", allowed: []string{providerToolRead, providerToolWebFetch}},
		{name: "unrestricted", allowBash: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, _ := newTestConfigWithUpstream(t, "immediate", "http://127.0.0.1:1", strings.Repeat("p", 32))
			denyProviderHostedTools(&cfg)
			projection := testProviderProjectionRequest(t, providerKindClaude, "test-model", "", "", test.allowed, nil, test.allowBash)
			digest, err := harnessv2.CanonicalProfileDigest(projection.Profile)
			require.NoError(t, err)
			cfg.Fence.RuntimeProfileDigest = digest
			cfg.Capabilities.RuntimeProfileDigest = digest
			server := newProviderHostedToolsServer(t, cfg)
			create := testCreateSessionRequest(t, cfg, projection.Profile)
			create.AgentConfiguration = projection.AgentConfiguration
			create.MCPConfiguration = projection.MCPConfiguration
			create.Metadata.RequestDigest = ""
			sealRequest(t, &create.Metadata.RequestDigest, create)
			response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg)
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "denies provider-hosted tools")
			server.mu.Lock()
			defer server.mu.Unlock()
			require.Empty(t, server.sessions)
		})
	}

	cfg := Config{}
	denyProviderHostedTools(&cfg)
	readOnly := testProviderProjectionRequest(t, providerKindClaude, "test-model", "", "", []string{providerToolGlob, providerToolGrep, providerToolRead}, nil, false)
	require.NoError(t, (&Server{cfg: cfg}).validateProviderHostedToolPolicy(readOnly.MCPConfiguration.ToolPolicy))
	unrestricted := testProviderProjectionRequest(t, providerKindClaude, "test-model", "", "", nil, nil, true)
	require.NoError(t, (&Server{cfg: Config{Provider: ProviderProfile{Kind: providerKindClaude}}}).validateProviderHostedToolPolicy(unrestricted.MCPConfiguration.ToolPolicy))
}

func TestProviderProxyEnforcesProviderHostedToolDenial(t *testing.T) {
	var reached atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	const hosted = `{"model":"test-model","tools":[{"type":"web_search_20250305","name":"web_search"}]}`
	for _, test := range []struct {
		name string
		deny bool
		body string
		want int
	}{
		{name: "ordinary runtime keeps hosted search", body: hosted, want: http.StatusOK},
		{name: "denied hosted search", deny: true, body: hosted, want: http.StatusForbidden},
		{name: "client tools", deny: true, body: `{"model":"test-model","tools":[{"name":"Read","input_schema":{}},{"type":"custom","name":"Glob","input_schema":{"type":"object"}}]}`, want: http.StatusOK},
		{name: "no tools", deny: true, body: `{"model":"test-model"}`, want: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			reached.Store(0)
			_, session, binding := activeTestProviderProxySession(t, ProviderProxyConfig{
				UpstreamBaseURL: upstream.URL, UpstreamBearerToken: testUpstreamToken,
				ProviderKind: providerKindClaude, DenyProviderHostedTools: test.deny,
			})
			defer session.close()
			response := doProviderProxyRequest(t, http.MethodPost, binding.BaseURL+"/v1/messages", binding.Credential, []byte(test.body), nil)
			defer func() { _ = response.Body.Close() }()
			require.Equal(t, test.want, response.StatusCode)
			require.Equal(t, test.want == http.StatusOK, reached.Load() == 1)
		})
	}
}

func TestValidateNoProviderHostedToolsFailsClosed(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"tools":null,"mcp_servers":null,"container":null}`,
		`{"tools":[],"mcp_servers":[]}`,
		`{"tools":[{"type":"custom","name":"Read"}],"messages":[{"content":[{"type":"server_tool_use"}]}]}`,
	} {
		require.NoError(t, validateNoProviderHostedTools([]byte(body)), body)
	}
	for _, body := range []string{
		`{"tools":[{"type":"web_fetch_20250910"}]}`,
		`{"tools":[{"name":"Read"},{"type":"code_execution_20250825"}]}`,
		`{"tools":[{"type":"future_hosted_tool"}]}`,
		`{"tools":[{"type":null}]}`,
		`{"tools":[{"type":"web_search_20250305","type":"custom"}]}`,
		`{"tools":[{"Type":"web_search_20250305"}]}`,
		`{"tools":[{"type":"web_search_20250305"}],"tools":[]}`,
		`{"Tools":[{"type":"web_search_20250305"}]}`,
		`{"tools":[null]}`,
		`{"tools":{}}`,
		`{"mcp_servers":[{"type":"url","url":"https://example.org"}]}`,
		`{"container":"container-id"}`,
		`{"tools":[]} {}`,
		`[]`,
		`null`,
		``,
	} {
		require.Error(t, validateNoProviderHostedTools([]byte(body)), body)
	}
}

func TestLoadConfigFromEnvProviderHostedToolsDenial(t *testing.T) {
	dir := t.TempDir()
	secrets := map[string]string{
		EnvControllerTokenFile: strings.Repeat("t", 32), EnvCapabilitySecretFile: strings.Repeat("s", 32),
		EnvProviderTokenFile: "provider-capability",
	}
	for name, value := range secrets {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(value), 0o600))
		t.Setenv(name, path)
	}
	for name, value := range map[string]string{
		EnvPodUID: "pod-uid", EnvSupervisorBootID: "boot", EnvControllerEpoch: "1", EnvRuntimePoolUID: "pool-uid",
		EnvRuntimePoolGeneration: "1", EnvProvider: providerKindClaude, EnvModel: "claude-test", EnvWorkspaceIntent: "read",
		EnvAgentConfigurationDigest: testDigest("agent"), EnvToolPolicyDigest: testDigest("tool"),
		EnvApprovalPolicyDigest: testDigest("approval"), EnvMCPConfigurationDigest: testDigest("mcp"),
		EnvProxyCredentialRole: "provider", EnvProxyCredentialScope: "model:claude-test", EnvResourceClass: "standard",
		EnvMCPBrokerURL: "http://orka-controller.orka-system.svc:8080", EnvTrustNamespace: "default",
		EnvSessionBaseDir: filepath.Join(dir, "sessions"), EnvFirstSessionUID: "20000", EnvLastSessionUID: "20010", EnvSessionGID: "20000",
		EnvProviderHostedToolsDeniedProfileDigest: "",
	} {
		t.Setenv(name, value)
	}
	baseline, err := LoadConfigFromEnv()
	require.NoError(t, err)
	require.True(t, baseline.Capabilities.ProviderHostedTools.IsZero())
	require.False(t, baseline.ProviderProxy.DenyProviderHostedTools)

	digest := string(baseline.Fence.RuntimeProfileDigest)
	t.Setenv(EnvProviderHostedToolsDeniedProfileDigest, digest)
	denied, err := LoadConfigFromEnv()
	require.NoError(t, err)
	require.NoError(t, denied.Capabilities.RequireNoProviderHostedTools(baseline.Fence.RuntimeProfileDigest))
	require.True(t, denied.ProviderProxy.DenyProviderHostedTools)

	for _, test := range []struct{ name, variable, value, want string }{
		{"malformed", EnvProviderHostedToolsDeniedProfileDigest, "not-a-digest", EnvProviderHostedToolsDeniedProfileDigest},
		{"mismatched", EnvProviderHostedToolsDeniedProfileDigest, testDigest("another-profile"), "does not match runtime profile digest"},
		{"policy drift", EnvToolPolicyDigest, testDigest("different-policy"), "does not match runtime profile digest"},
		{"unsupported provider", EnvProvider, providerKindCodex, "is unsupported for provider"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.variable, test.value)
			_, err := LoadConfigFromEnv()
			require.ErrorContains(t, err, test.want)
		})
	}
}

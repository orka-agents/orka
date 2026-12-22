package v2

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func hostedToolsCapabilitiesBody(t *testing.T, field string) string {
	t.Helper()
	body, err := json.Marshal(clientTestCapabilities(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "providerHostedTools") {
		t.Fatalf("unset provider-hosted tools reached the wire: %s", body)
	}
	if field == "" {
		return string(body)
	}
	return `{"providerHostedTools":` + field + "," + strings.TrimPrefix(string(body), "{")
}

func hostedToolsServer(t *testing.T, field string) (*Client, *[]http.Header) {
	t.Helper()
	body := hostedToolsCapabilitiesBody(t, field)
	seen := &[]http.Header{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return clientTestClient(t, server.URL), seen
}

func TestProviderHostedToolsNegotiationPreservesWireStates(t *testing.T) {
	for _, test := range []struct {
		name       string
		field      string
		wantNull   bool
		enumerated bool
		names      []string
		wantErr    error
	}{
		{name: "absent", wantErr: ErrProviderHostedToolsUnknown},
		{name: "null", field: "null", wantNull: true, wantErr: ErrProviderHostedToolsUnknown},
		{name: "empty", field: "[]", enumerated: true},
		{name: "nonempty", field: `["web_search"]`, enumerated: true, names: []string{"web_search"}, wantErr: ErrProviderHostedToolsPresent},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, seen := hostedToolsServer(t, test.field)
			response, err := client.CapabilitiesWithProviderHostedTools(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if got := (*seen)[0].Values(ProviderHostedToolsHeader); !slices.Equal(got, []string{"1"}) {
				t.Fatalf("opt-in header = %q", got)
			}
			names, enumerated := response.ProviderHostedTools.Names()
			if enumerated != test.enumerated || !slices.Equal(names, test.names) ||
				response.ProviderHostedTools.IsNull() != test.wantNull || response.ProviderHostedTools.IsZero() != (test.field == "") {
				t.Fatalf("decoded state = %#v", response.ProviderHostedTools)
			}
			if err := response.RequireNoProviderHostedTools(testFence(t).RuntimeProfileDigest); !errors.Is(err, test.wantErr) {
				t.Fatalf("RequireNoProviderHostedTools() = %v, want %v", err, test.wantErr)
			}
			encoded, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["providerHostedTools"]); got != test.field {
				t.Fatalf("re-encoded field = %q, want %q", got, test.field)
			}
		})
	}
}

func TestProviderHostedToolsNegotiationRejectsMalformedLists(t *testing.T) {
	for _, field := range []string{`"web_search"`, `{}`, `false`, `[1]`, `[null]`, `[""]`, `["web_search","web_search"]`} {
		t.Run(field, func(t *testing.T) {
			client, _ := hostedToolsServer(t, field)
			if _, err := client.CapabilitiesWithProviderHostedTools(t.Context()); !errors.Is(err, ErrClientProtocol) {
				t.Fatalf("malformed list error = %v, want ErrClientProtocol", err)
			}
		})
	}
}

func TestOrdinaryCapabilitiesDoNotNegotiateProviderHostedTools(t *testing.T) {
	client, seen := hostedToolsServer(t, "")
	if _, err := client.Capabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	header := (*seen)[0]
	if len(header.Values(ProviderHostedToolsHeader)) != 0 ||
		header.Get(NativeSessionLimitsHeader) != "1" || header.Get(WorkspaceMergeHeader) != "1" {
		t.Fatalf("ordinary capability request headers changed: %#v", header)
	}
	for _, field := range []string{"null", "[]", `["web_search"]`} {
		unsolicited, _ := hostedToolsServer(t, field)
		if _, err := unsolicited.Capabilities(t.Context()); !errors.Is(err, ErrClientProtocol) {
			t.Fatalf("unsolicited field %s error = %v, want ErrClientProtocol", field, err)
		}
	}
}

func TestRequireNoProviderHostedToolsBindsRuntimeProfile(t *testing.T) {
	response := clientTestCapabilities(t)
	response.ProviderHostedTools = EnumeratedProviderHostedTools()
	if err := response.RequireNoProviderHostedTools(response.RuntimeProfileDigest); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []ProfileDigest{"", "invalid", ProfileDigest(testSHA256("replacement-profile"))} {
		if err := response.RequireNoProviderHostedTools(digest); err == nil {
			t.Fatalf("profile digest %q was accepted", digest)
		}
	}
}

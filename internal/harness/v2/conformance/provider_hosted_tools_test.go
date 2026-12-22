package conformance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestCapabilityProbeRejectsUnsolicitedProviderHostedTools(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	response := CapabilitiesResponse{CapabilitiesResponse: harnessv2.CapabilitiesResponse{
		Protocol: harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
		RuntimeProfileDigest: harnessv2.ProfileDigest(digest), ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		AdapterDigests: map[string]string{"adapter": digest}, Limits: harnessv2.DefaultProtocolLimits(),
		Provider:            harnessv2.ProviderCapabilities{ProviderKinds: []string{"external"}},
		WorkspaceGovernance: harnessv2.StrictWorkspaceGovernanceCapabilities(),
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values(harnessv2.ProviderHostedToolsHeader)) != 0 {
			t.Error("conformance requested provider-hosted tools")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()
	if _, err := getCapabilities(t.Context(), server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	response.ProviderHostedTools = harnessv2.EnumeratedProviderHostedTools()
	if _, err := getCapabilities(t.Context(), server.Client(), server.URL); err == nil || !strings.Contains(err.Error(), "without an opt-in") {
		t.Fatalf("unsolicited field error = %v", err)
	}
}

package security

import (
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

func TestThreatModelOperationalNotesRoundTripAndSanitization(t *testing.T) {
	t.Parallel()
	base := "# Threat Model\n\nPrimary boundaries.\n"
	notes := []OperationalNote{
		{
			Kind:      "dismissed_pattern",
			Category:  "ssrf",
			FilePath:  "internal/proxy/client.go",
			Summary:   "Static metadata URL is allowlisted by controller",
			FindingID: "fnd_1",
		},
		{
			Kind:     "invalid_kind",
			Summary:  "Should be dropped",
			FilePath: "internal/foo.go",
		},
		{
			Kind:     "invariant",
			Summary:  "Token leak ghp_" + strings.Repeat("a", 36),
			FilePath: "internal/auth.go",
		},
		{
			Kind:     "fixed_pattern",
			Category: "authz",
			FilePath: "../outside/repo.go",
			Summary:  "Namespace check added to admin handler",
		},
	}

	rendered := RenderThreatModelOperationalNotes(base, notes)
	if !strings.Contains(rendered, threatModelOperationalNotesMarker) {
		t.Fatalf("rendered threat model missing marker: %q", rendered)
	}
	got := ThreatModelOperationalNotes(rendered)
	if len(got) != 2 {
		t.Fatalf("ThreatModelOperationalNotes() len = %d, want 2: %#v", len(got), got)
	}
	if got[0].Kind != "dismissed_pattern" || got[0].FilePath != "internal/proxy/client.go" {
		t.Fatalf("got[0] = %#v, want dismissed_pattern", got[0])
	}
	if got[1].Kind != "fixed_pattern" || got[1].FilePath != "" {
		t.Fatalf("got[1] = %#v, want unsafe path stripped", got[1])
	}

	rerendered := RenderThreatModelOperationalNotes(rendered, got[:1])
	if strings.Count(rerendered, threatModelOperationalNotesMarker) != 1 || len(ThreatModelOperationalNotes(rerendered)) != 1 {
		t.Fatalf("rerendered notes did not replace cleanly: %q", rerendered)
	}

	cleared := RenderThreatModelOperationalNotes(rendered, nil)
	if strings.Contains(cleared, threatModelOperationalNotesMarker) || !strings.Contains(cleared, "Primary boundaries.") {
		t.Fatalf("cleared threat model unexpected: %q", cleared)
	}
}

func TestBuildAndFormatOperationalNotesFromFindings(t *testing.T) {
	t.Parallel()
	findings := []store.Finding{
		{
			ID:        "fnd_fp",
			Title:     "False positive SSRF",
			Category:  "ssrf",
			FilePath:  "internal/api/proxy.go",
			State:     "false_positive",
			RootCause: "URL is validated against fixed host allowlist",
		},
		{
			ID:               "fnd_val",
			Title:            "Missing tenant check",
			Category:         "authz",
			FilePath:         "internal/api/tasks.go",
			State:            "open",
			ValidationStatus: validationStatusValidated,
			RootCause:        "Handler reads namespace from query without RBAC check",
		},
		{
			ID:               "fnd_open_unval",
			Title:            "Unvalidated speculation",
			State:            "open",
			ValidationStatus: "unvalidated",
		},
	}

	notes := BuildOperationalNotesFromFindings(findings)
	if len(notes) != 2 {
		t.Fatalf("BuildOperationalNotesFromFindings() len = %d, want 2: %#v", len(notes), notes)
	}
	formatted := FormatOperationalNotesForPrompt(notes)
	if !strings.Contains(formatted, "[dismissed_pattern / ssrf] internal/api/proxy.go:") {
		t.Fatalf("formatted notes missing dismissed entry: %q", formatted)
	}
	if !strings.Contains(formatted, "[validated_finding / authz] internal/api/tasks.go:") {
		t.Fatalf("formatted notes missing validated entry: %q", formatted)
	}

	var prompt strings.Builder
	appendCustomPolicyPrompt(&prompt, PromptPolicy{OperationalNotes: formatted}, "nonce123")
	if !strings.Contains(prompt.String(), "PRIOR SCAN OPERATIONAL NOTES") || !strings.Contains(prompt.String(), `<untrusted_data id="nonce123">`) {
		t.Fatalf("prompt missing fenced operational notes: %q", prompt.String())
	}
}

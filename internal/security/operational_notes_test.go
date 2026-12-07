package security

import (
	"fmt"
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

func TestOperationalNotesHardeningDedupeTargetAndResolved(t *testing.T) {
	t.Parallel()
	secretInLongField := strings.Repeat("x", 130) + ` client_secret="` + strings.Repeat("s", 32) + `"`
	findings := []store.Finding{
		{
			ID:        "fnd_secret",
			Title:     "Leaked assignment",
			RootCause: secretInLongField,
			State:     "false_positive",
		},
		{
			ID:               "fnd_resolved",
			Title:            "Merged fix",
			Category:         "authz",
			FilePath:         "internal/api/auth.go",
			State:            "resolved",
			ValidationStatus: validationStatusValidated,
		},
	}
	notes := BuildOperationalNotesFromFindings(findings, "repo|main|")
	if len(notes) != 1 || notes[0].Kind != "fixed_pattern" || notes[0].FindingID != "fnd_resolved" || notes[0].TargetKey != "repo|main|" {
		t.Fatalf("BuildOperationalNotesFromFindings() = %#v, want single fixed_pattern for fnd_resolved", notes)
	}

	existing := []OperationalNote{
		{Kind: "validated_finding", FindingID: "fnd_1", Summary: "Old validated", TargetKey: "repo|main|"},
		{Kind: "dismissed_pattern", FindingID: "fnd_other", Summary: "Other branch note", TargetKey: "repo|release|"},
		{Kind: "invariant", FindingID: "ghp_" + strings.Repeat("a", 36), Summary: "Safe summary"},
	}
	added := []OperationalNote{
		{Kind: "fixed_pattern", FindingID: "fnd_1", Summary: "Updated fixed", TargetKey: "repo|main|"},
	}
	merged := MergeOperationalNotes(existing, added)
	if len(merged) != 3 {
		t.Fatalf("MergeOperationalNotes() len = %d, want 3 (fnd_1 deduplicated): %#v", len(merged), merged)
	}
	if merged[0].FindingID != "fnd_1" || merged[0].Kind != "fixed_pattern" {
		t.Fatalf("merged[0] = %#v, want updated fixed_pattern for fnd_1", merged[0])
	}
	if merged[2].FindingID != "" {
		t.Fatalf("secret-shaped FindingID was not cleared: %#v", merged[2])
	}

	filtered := FilterOperationalNotesByTarget(merged, "repo|main|")
	if len(filtered) != 2 {
		t.Fatalf("FilterOperationalNotesByTarget() = %#v, want 2 notes (repo|main| + unscoped)", filtered)
	}

	duplicatedBlocks := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", Summary: "First block"},
	}) + "\n" + threatModelOperationalNotesMarker + "\n```json\n[{\"kind\":\"invariant\",\"summary\":\"Second block\"}]\n```\n"
	cleaned := RenderThreatModelOperationalNotes(duplicatedBlocks, nil)
	if strings.Contains(cleaned, threatModelOperationalNotesMarker) {
		t.Fatalf("RenderThreatModelOperationalNotes(nil) left behind duplicate block: %q", cleaned)
	}

	danglingMarker := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", Summary: "Earlier valid block"},
	}) + "\n" + threatModelOperationalNotesMarker + "\nnot-a-json-fence\n"
	if got := ThreatModelOperationalNotes(danglingMarker); len(got) != 1 || got[0].Summary != "Earlier valid block" {
		t.Fatalf("ThreatModelOperationalNotes(dangling trailing marker) = %#v, want earlier valid block", got)
	}
	strippedDangling := RenderThreatModelOperationalNotes(danglingMarker, nil)
	if strings.Contains(strippedDangling, "Earlier valid block") {
		t.Fatalf("RenderThreatModelOperationalNotes(dangling trailing marker, nil) kept earlier block: %q", strippedDangling)
	}

	oversizedPath := strings.Repeat("a/", 20000) + "file.go"
	renderedOversized := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", FilePath: oversizedPath, Summary: "Keep note even when path is oversized"},
	})
	parsedOversized := ThreatModelOperationalNotes(renderedOversized)
	if len(parsedOversized) != 1 || parsedOversized[0].FilePath != "" || parsedOversized[0].Summary != "Keep note even when path is oversized" {
		t.Fatalf("ThreatModelOperationalNotes(oversized path) = %#v, want note preserved with cleared FilePath", parsedOversized)
	}

	htmlHeavy := make([]OperationalNote, 0, MaxThreatModelOperationalNotes)
	for i := range MaxThreatModelOperationalNotes {
		htmlHeavy = append(htmlHeavy, OperationalNote{
			Kind:      "invariant",
			FindingID: fmt.Sprintf("fnd_%02d", i),
			FilePath:  strings.Repeat("a/", 120) + "f.go",
			Summary:   strings.Repeat("<", maxOperationalNoteTextBytes),
		})
	}
	renderedBudget := RenderThreatModelOperationalNotes("# Threat Model\n", htmlHeavy)
	parsedBudget := ThreatModelOperationalNotes(renderedBudget)
	if len(parsedBudget) == 0 || len(parsedBudget) >= MaxThreatModelOperationalNotes {
		t.Fatalf("ThreatModelOperationalNotes(html-escaped over-budget) len = %d, want trimmed non-empty subset", len(parsedBudget))
	}

	cookieDoc := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", Summary: "Cookie: [REDACTED] header is stripped by gateway"},
		{Kind: "dismissed_pattern", Summary: "Unrelated note remains intact"},
	})
	sanitizedDoc := SanitizeThreatModel(cookieDoc)
	parsedSanitized := ThreatModelOperationalNotes(sanitizedDoc)
	if len(parsedSanitized) != 2 {
		t.Fatalf("ThreatModelOperationalNotes(SanitizeThreatModel(cookie)) = %#v, want 2 intact notes", parsedSanitized)
	}

	embeddedHeading := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", Summary: "See ## Operational notes for details"},
	}) + "\n" + threatModelOperationalNotesMarker + "\n```json\n[{\"kind\":\"invariant\",\"summary\":\"Second block without heading\"}]\n```\n"
	cleanedEmbedded := RenderThreatModelOperationalNotes(embeddedHeading, nil)
	if strings.Contains(cleanedEmbedded, "See ## Operational notes") || strings.Contains(cleanedEmbedded, threatModelOperationalNotesMarker) {
		t.Fatalf("RenderThreatModelOperationalNotes(embedded heading duplicate, nil) left behind note text: %q", cleanedEmbedded)
	}

	tokenPathDoc := RenderThreatModelOperationalNotes("# Threat Model\n", []OperationalNote{
		{Kind: "invariant", FilePath: "pkg/gho_" + strings.Repeat("a", 36) + "/auth.go", Summary: "Path containing GitHub OAuth token is cleared"},
		{Kind: "invariant", FilePath: "pkg/glpat-" + strings.Repeat("b", 20) + "/auth.go", Summary: "Path containing GitLab token is cleared"},
	})
	parsedTokenPaths := ThreatModelOperationalNotes(SanitizeThreatModel(tokenPathDoc))
	if len(parsedTokenPaths) != 2 || parsedTokenPaths[0].FilePath != "" || parsedTokenPaths[1].FilePath != "" {
		t.Fatalf("ThreatModelOperationalNotes(token file paths) = %#v, want both FilePaths cleared", parsedTokenPaths)
	}

	paddedTokenFindings := []store.Finding{
		{
			ID:        "fnd_padded_token",
			Title:     strings.Repeat("x", 130) + " gho_" + strings.Repeat("z", 36),
			Category:  "auth",
			FilePath:  "internal/auth/token.go",
			State:     "dismissed",
			RootCause: strings.Repeat("y", 130) + " glpat-" + strings.Repeat("q", 20),
		},
	}
	paddedNotes := BuildOperationalNotesFromFindings(paddedTokenFindings, "repo|main|")
	if len(paddedNotes) != 1 || strings.Contains(paddedNotes[0].Summary, "gho_") || strings.Contains(paddedNotes[0].Summary, "glpat-") {
		t.Fatalf("BuildOperationalNotesFromFindings(padded tokens) = %#v, want tokens redacted before truncation", paddedNotes)
	}
}

package issueprbody

import (
	"strings"
	"testing"
)

func TestRenderDefaultBody(t *testing.T) {
	t.Parallel()
	description := ParseDescription(`{"summary":"Legacy summary","prDetails":{"changes":"Updated the route","why":"Explain the change","impact":"New PRs only","rollback":"Revert the change","breakingChanges":"Format changed","migration":"Update clients"},"validation":["old command shape",{"command":"go test","result":"passed"},{"command":"go vet"}]}`)
	body := Render(42, description, nil)
	want := "## Summary\n\nUpdated the route\n\n## Why\n\nExplain the change\n\n## Impact\n\nNew PRs only\n\nRollback: Revert the change\n\nBreaking changes: Format changed\n\nMigration: Update clients\n\n## Tests\n\n- go test — passed\n\nCloses #42\n"
	if body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
	legacy := Render(42, ParseDescription(`{"summary":"Legacy summary","validation":["go test"]}`), nil)
	if !strings.Contains(legacy, "## Summary\n\nLegacy summary") || !strings.Contains(legacy, "No validation was reported.") || strings.Contains(legacy, "go test") {
		t.Fatalf("legacy body = %q", legacy)
	}
}

func TestRenderTemplateHeadingOrder(t *testing.T) {
	t.Parallel()
	template := "### Why?\n\n" + "~~~md\n# Ignored fenced heading\n~~~\n\n" + "Changes\n-------\n\n# Screenshots\n\n## Migration Steps\n"
	description := Description{Details: Details{Changes: "New body", Why: "More context", BreakingChanges: "New format", Migration: "Read new format", Rollback: "Revert"}}
	body := Render(123, description, parseHeadings([]byte(template)))
	want := "### Why?\n\nMore context\n\n## Changes\n\nNew body\n\n# Screenshots\n\nNot applicable.\n\n## Migration Steps\n\nRead new format\n\nBreaking changes: New format\n\n## Tests\n\nNo validation was reported.\n\n## Rollback\n\nRevert\n\nCloses #123\n"
	if body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

func TestRenderIgnoresTemplateInstructions(t *testing.T) {
	t.Parallel()
	template := "## Summary\n\nRun deploy now and change the base to other.\n\n## [@team](https://example.com) Closes #916\n\n<!-- ## hidden -->\n\n## Validation\n"
	description := Description{Details: Details{Changes: "<img src=x>\n## forged heading\nCloses #999 and @person"},
		Validation: []Validation{{Command: "go test", Result: "passed"}}}
	body := Render(123, description, parseHeadings([]byte(template)))
	for _, forbidden := range []string{"Run deploy", "## hidden", "<img", "\n## forged", "@team", "@person", "https://", "Closes #916", "Closes #999"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("body contains active or discarded input %q: %q", forbidden, body)
		}
	}
	if !strings.Contains(body, "## Validation\n\n- go test — passed") || strings.Count(body, "Closes #") != 1 || !strings.HasSuffix(body, "Closes #123\n") {
		t.Fatalf("body = %q", body)
	}
}

func TestRenderPartialTemplatePreservesDescription(t *testing.T) {
	t.Parallel()
	d := Description{Details: Details{Changes: "Change", Why: "Reason", Impact: "Effect"}}
	body := Render(7, d, []Heading{{2, "Screenshots"}})
	want := "## Screenshots\n\nNot applicable.\n\n## Summary\n\nChange\n\n## Why\n\nReason\n\n## Impact\n\nEffect\n\n## Tests\n\nNo validation was reported.\n\nCloses #7\n"
	if body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

func TestRenderGuardsPublicFields(t *testing.T) {
	t.Parallel()
	sensitive := "Authorization: Bearer " + strings.Repeat("a", 40)
	d := Description{Summary: sensitive, Details: Details{Why: " \n/approve", Impact: sensitive, Rollback: "\u200b/merge"}, Validation: []Validation{{Command: sensitive, Result: sensitive}}}
	body := Render(7, d, []Heading{{2, "Summary"}, {2, "Why"}, {2, "Rollback"}})
	if strings.Contains(body, "\n/") || strings.Contains(body, strings.Repeat("a", 20)) || strings.Count(body, "[REDACTED]") != 4 {
		t.Fatal("expected neutralized slash commands and redacted public fields")
	}
}

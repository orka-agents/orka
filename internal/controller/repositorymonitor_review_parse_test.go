package controller

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRepositoryMonitorReviewResultFromACPOutput(t *testing.T) {
	t.Parallel()
	review := `{"schemaVersion":"orka.prReview.v1","repo":"owner/repo","prNumber":23,"headSHA":"exact-head","verdict":"needs_changes","confidence":"high","repairable":true,"summary":"Restore addition.","findings":[],"security":{"status":"clear"},"tests":{"status":"failed"}}`
	wrapped, err := json.Marshal(map[string]any{"version": 1, "summary": review})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		raw  string
	}{
		{name: "bare review", raw: review},
		{name: "structured worker result", raw: string(wrapped)},
		{name: "fenced review", raw: "```json\n" + review + "\n```"},
		{
			name: "code braces in earlier ACP commentary",
			raw: "The diff changed `function add(a, b) { return a + b; }` to " +
				"`function add(a, b) { return a - b; }`. Tests failed.\n```json\n" + review + "\n```",
		},
		{name: "unrelated diagnostic object", raw: "Progress: {\"phase\":\"running\"}\n" + review},
		{name: "lone opening brace in earlier commentary", raw: "Missing `{` in foo.go.\n```json\n" + review + "\n```"},
		{name: "several lone opening braces", raw: "`if x {` and `for {` are never closed.\n" + review},
		{name: "lone opening brace right before the review", raw: "The file ends with {\n" + review},
		{name: "lone opening brace after the review", raw: review + "\nMissing `{` in foo.go."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRepositoryMonitorReviewResult([]byte(tt.raw))
			if err != nil {
				t.Fatalf("parse review: %v", err)
			}
			if got.SchemaVersion != repositoryMonitorReviewSchemaVersion || got.Repo != "owner/repo" ||
				got.PRNumber != 23 || got.HeadSHA != "exact-head" || got.Verdict != "needs_changes" || got.Tests.Status != "failed" {
				t.Fatalf("review identity or verdict changed: %#v", got)
			}
		})
	}
}

func TestParseRepositoryMonitorReviewResultRejectsAmbiguousOrMissingReview(t *testing.T) {
	t.Parallel()
	review := `{"schemaVersion":"orka.prReview.v1","verdict":"needs_changes"}`
	for name, raw := range map[string]string{
		"no object":             "not a review result",
		"only code":             "function add(a, b) { return a + b; }",
		"only unrelated JSON":   "Progress: {\"phase\":\"running\"}",
		"truncated review":      "Review: {\"schemaVersion\":\"orka.prReview.v1\",",
		"two review objects":    review + "\n" + review,
		"nested review example": "Example: {\"example\":" + review + "}",
		"nested review example after a lone brace":   "Missing `{` in foo.go. Example: {\"example\":" + review + "}",
		"two review objects after a lone brace":      "Missing `{` in foo.go.\n" + review + "\n" + review,
		"nested review example in a broken object":   "Example: {\"example\": oops, \"review\": " + review,
		"nested review example with bare keys":       "Example: { example: " + review,
		"two review objects around many lone braces": review + strings.Repeat("\n{ x", 40) + "\n" + review,
		"two review objects around a lone brace":     review + "\nMissing `{` in foo.go.\n" + review,
		"review nested in a truncated object":        "Example: {\"example\":" + review,
		"review nested in a malformed object":        "Example: {\"example\":" + review + ", and more",
		"review nested in a truncated list of items": "Example: {\"examples\":[" + review + ",",
		"more lone braces than the scan limit":       strings.Repeat("{ ", 1<<20) + review,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseRepositoryMonitorReviewResult([]byte(raw)); err == nil {
				t.Fatalf("accepted ambiguous or missing review: %#v", got)
			}
		})
	}
}

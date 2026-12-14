/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSummarizeCaseAndSuiteMetrics(t *testing.T) {
	c1 := SummarizeCase("pr-review", "defect-a", []string{"defect"}, []TrialResult{
		{Trial: 1, Passed: true, SchemaValid: true, DurationMS: 100, InputTokens: 50, OutputTokens: 20},
		{
			Trial: 2, Passed: false, SchemaValid: true, Detail: "verdict=passed",
			DurationMS: 120, InputTokens: 55, OutputTokens: 18,
		},
		{Trial: 3, Passed: true, SchemaValid: true, DurationMS: 110, InputTokens: 52, OutputTokens: 21},
	})
	if c1.PassCount != 2 || c1.SchemaPassCount != 3 || c1.PassAtK != 1.0 || c1.PassAllK != 0.0 {
		t.Fatalf("unexpected case 1 metrics: %#v", c1)
	}
	if c1.PassAt1 < 0.6666 || c1.PassAt1 > 0.6668 {
		t.Fatalf("PassAt1 = %v, want ~0.6667", c1.PassAt1)
	}

	c2 := SummarizeCase("pr-review", "clean-b", []string{"clean"}, []TrialResult{
		{Trial: 1, Passed: true, SchemaValid: true, DurationMS: 90, InputTokens: 40, OutputTokens: 15},
		{Trial: 2, Passed: true, SchemaValid: true, DurationMS: 95, InputTokens: 42, OutputTokens: 16},
		{Trial: 3, Passed: true, SchemaValid: true, DurationMS: 92, InputTokens: 41, OutputTokens: 14},
	})
	if c2.PassAt1 != 1.0 || c2.PassAtK != 1.0 || c2.PassAllK != 1.0 {
		t.Fatalf("unexpected case 2 metrics: %#v", c2)
	}

	summary := SummarizeSuite("pr-review", 3, []CaseResult{c2, c1}, map[string]any{"cases": 2})
	if summary.Cases != 2 || summary.SchemaValidRate != 1.0 || summary.InfraErrors != 0 {
		t.Fatalf("unexpected suite summary: %#v", summary)
	}
	if summary.CaseResults[0].ID != "clean-b" || summary.CaseResults[1].ID != "defect-a" {
		t.Fatalf("case results not sorted: %#v", summary.CaseResults)
	}
	if summary.InputTokens != 280 || summary.OutputTokens != 104 || summary.DurationMS != 607 {
		t.Fatalf("unexpected totals: in=%d out=%d dur=%d", summary.InputTokens, summary.OutputTokens, summary.DurationMS)
	}

	collector := NewScorecardCollector("gpt-5.4-mini", "http://127.0.0.1:1337/v1", 3)
	collector.RecordSuite(summary)
	card := collector.Build()

	outPath := filepath.Join(t.TempDir(), "scorecard.json")
	if err := WriteScorecardJSON(outPath, card); err != nil {
		t.Fatalf("WriteScorecardJSON() error = %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.Contains(string(raw), `"gpt-5.4-mini"`) || !strings.Contains(string(raw), `"defect-a"`) {
		t.Fatalf("unexpected JSON scorecard:\n%s", raw)
	}

	md := RenderMarkdownSummary(card)
	wantSubstrings := []string{
		"Orka Model Eval Scorecard", "`gpt-5.4-mini`", "`pr-review`", "`defect-a`", "t2: verdict=passed",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown summary missing %q:\n%s", want, md)
		}
	}
}

func TestSummarizeCasePreservesUnroundedPassRate(t *testing.T) {
	c := SummarizeCase("pr-review", "case-a", nil, []TrialResult{
		{Trial: 1, Passed: true, SchemaValid: true},
		{Trial: 2, Passed: true, SchemaValid: true},
		{Trial: 3, Passed: false, SchemaValid: true},
	})
	suite := SummarizeSuite("pr-review", 3, []CaseResult{c}, nil)
	if suite.PassAt1 >= 0.66669 {
		t.Fatalf("PassAt1 = %.10f, want unrounded 2/3 < 0.66669", suite.PassAt1)
	}
}

func TestTruncateUTF8PreservesValidUTF8(t *testing.T) {
	s := strings.Repeat("a", 176) + "é" + "tail"
	got := truncateUTF8(s, 177)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateUTF8 produced invalid UTF-8: %q", got)
	}
	if len(got) != 176 {
		t.Fatalf("len(truncateUTF8) = %d, want 176", len(got))
	}
}

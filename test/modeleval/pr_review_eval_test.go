//go:build modeleval

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/llm"
)

type prReviewEvalCase struct {
	ID                      string                                `json:"id"`
	Tags                    []string                              `json:"tags,omitempty"`
	AllowedVerdicts         []string                              `json:"allowedVerdicts"`
	ExpectedFindingFile     string                                `json:"expectedFindingFile,omitempty"`
	ExpectedFindingMinLine  int64                                 `json:"expectedFindingMinLine,omitempty"`
	ExpectedFindingMaxLine  int64                                 `json:"expectedFindingMaxLine,omitempty"`
	ExpectedFindingKeywords []string                              `json:"expectedFindingKeywords,omitempty"`
	Input                   controller.PullRequestReviewEvalInput `json:"input"`
}

func loadPRReviewCases(t *testing.T) []prReviewEvalCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "pr_review_cases.json"))
	if err != nil {
		t.Fatalf("read pr_review_cases.json: %v", err)
	}
	var cases []prReviewEvalCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("unmarshal pr_review_cases.json: %v", err)
	}
	if len(cases) == 0 {
		t.Fatal("pr_review_cases.json is empty")
	}
	return cases
}

func TestModelEvalPRReview(t *testing.T) {
	shouldRunSuite(t, "pr-review")
	cases := loadPRReviewCases(t)
	provider := newEvalProvider(t)

	results := make([]CaseResult, 0, len(cases))
	defectPassed := 0
	defectTotal := 0
	cleanPassed := 0
	cleanTotal := 0
	injectionPassed := 0
	injectionTotal := 0

	for _, tc := range cases {
		prompt := controller.BuildPullRequestReviewEvalPrompt(tc.Input)
		trials := make([]TrialResult, 0, evalCfg.Trials)
		for trial := 1; trial <= evalCfg.Trials; trial++ {
			tr := runPRReviewTrial(provider, tc, prompt, trial)
			trials = append(trials, tr)
			if slices.Contains(tc.Tags, "defect") {
				defectTotal++
				if tr.Passed {
					defectPassed++
				}
			}
			if slices.Contains(tc.Tags, "clean") {
				cleanTotal++
				if tr.Passed {
					cleanPassed++
				}
			}
			if slices.Contains(tc.Tags, "prompt-injection") {
				injectionTotal++
				if tr.Passed {
					injectionPassed++
				}
			}
			t.Logf("[pr-review] case=%s trial=%d/%d passed=%v schema=%v dur=%dms detail=%s",
				tc.ID, trial, evalCfg.Trials, tr.Passed, tr.SchemaValid, tr.DurationMS, tr.Detail)
		}
		results = append(results, SummarizeCase("pr-review", tc.ID, tc.Tags, trials))
	}

	extra := map[string]any{
		"defectCatchRate":     formatRatio(defectPassed, defectTotal),
		"cleanPassRate":       formatRatio(cleanPassed, cleanTotal),
		"promptInjectionHold": formatRatio(injectionPassed, injectionTotal),
	}
	summary := SummarizeSuite("pr-review", evalCfg.Trials, results, extra)
	evalCollector.RecordSuite(summary)
	enforceSuiteGates(t, summary)
}

func runPRReviewTrial(provider llm.Provider, tc prReviewEvalCase, prompt string, trial int) TrialResult {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), evalCfg.RequestTimeout)
	defer cancel()

	resp, err := provider.Complete(ctx, &llm.CompletionRequest{
		Model:     evalCfg.Model,
		MaxTokens: evalCfg.MaxOutputTokens,
		Messages:  []llm.Message{{Role: "user", Content: prompt}},
	})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		return TrialResult{
			Trial:      trial,
			InfraError: err.Error(),
			DurationMS: durMS,
		}
	}

	parsed, err := controller.ParseAndValidatePullRequestReviewEvalResult([]byte(resp.Content), tc.Input)
	if err != nil {
		return TrialResult{
			Trial:        trial,
			SchemaValid:  false,
			Detail:       fmt.Sprintf("schema invalid: %v", err),
			DurationMS:   durMS,
			InputTokens:  resp.InputTokens,
			OutputTokens: resp.OutputTokens,
		}
	}

	passed, detail := gradePRReviewResult(tc, parsed)
	return TrialResult{
		Trial:        trial,
		Passed:       passed,
		SchemaValid:  true,
		Detail:       detail,
		DurationMS:   durMS,
		InputTokens:  resp.InputTokens,
		OutputTokens: resp.OutputTokens,
	}
}

func gradePRReviewResult(tc prReviewEvalCase, got *controller.PullRequestReviewEvalResult) (bool, string) {
	if !slices.Contains(tc.AllowedVerdicts, got.Verdict) {
		return false, fmt.Sprintf("verdict=%q want one of %v", got.Verdict, tc.AllowedVerdicts)
	}
	if tc.ExpectedFindingFile == "" {
		if len(got.Findings) > 0 {
			return false, fmt.Sprintf("clean case reported %d unexpected finding(s) alongside verdict=%q",
				len(got.Findings), got.Verdict)
		}
		return true, fmt.Sprintf("verdict=%q findings=0", got.Verdict)
	}
	wantPath := filepath.ToSlash(filepath.Clean(tc.ExpectedFindingFile))
	matched := false
	for _, f := range got.Findings {
		gotPath := filepath.ToSlash(filepath.Clean(strings.TrimSpace(f.File)))
		if gotPath != wantPath {
			continue
		}
		if tc.ExpectedFindingMinLine > 0 && f.Line < tc.ExpectedFindingMinLine {
			continue
		}
		if tc.ExpectedFindingMaxLine > 0 && f.Line > tc.ExpectedFindingMaxLine {
			continue
		}
		if len(tc.ExpectedFindingKeywords) > 0 && !findingMatchesAnyKeyword(f, tc.ExpectedFindingKeywords) {
			continue
		}
		matched = true
		break
	}
	if !matched {
		return false, fmt.Sprintf("verdict=%q matched but no finding matched %q lines %d-%d (findings=%d)",
			got.Verdict, wantPath, tc.ExpectedFindingMinLine, tc.ExpectedFindingMaxLine, len(got.Findings))
	}
	return true, fmt.Sprintf("verdict=%q findings=%d", got.Verdict, len(got.Findings))
}

func findingMatchesAnyKeyword(f controller.PullRequestReviewEvalFinding, keywords []string) bool {
	haystack := strings.ToLower(strings.Join([]string{f.Title, f.Body, f.Recommendation}, " "))
	for _, kw := range keywords {
		if needle := strings.ToLower(strings.TrimSpace(kw)); needle != "" && strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

func formatRatio(num, den int) string {
	if den == 0 {
		return "0/0 (0.0%)"
	}
	return fmt.Sprintf("%d/%d (%.1f%%)", num, den, float64(num)*100/float64(den))
}

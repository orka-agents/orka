/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type TrialResult struct {
	Trial        int     `json:"trial"`
	Passed       bool    `json:"passed"`
	SchemaValid  bool    `json:"schemaValid"`
	InfraError   string  `json:"infraError,omitempty"`
	Detail       string  `json:"detail,omitempty"`
	DurationMS   int64   `json:"durationMs"`
	InputTokens  int     `json:"inputTokens,omitempty"`
	OutputTokens int     `json:"outputTokens,omitempty"`
	CostUSD      float64 `json:"costUSD,omitempty"`
}

type CaseResult struct {
	ID              string        `json:"id"`
	Suite           string        `json:"suite"`
	Tags            []string      `json:"tags,omitempty"`
	Trials          []TrialResult `json:"trials"`
	PassCount       int           `json:"passCount"`
	SchemaPassCount int           `json:"schemaPassCount"`
	InfraErrorCount int           `json:"infraErrorCount"`
	PassAt1         float64       `json:"passAt1"`
	PassAtK         float64       `json:"passAtK"`
	PassAllK        float64       `json:"passAllK"`
}

type SuiteSummary struct {
	Suite           string         `json:"suite"`
	Cases           int            `json:"cases"`
	TrialsPerCase   int            `json:"trialsPerCase"`
	PassAt1         float64        `json:"passAt1"`
	PassAtK         float64        `json:"passAtK"`
	PassAllK        float64        `json:"passAllK"`
	SchemaValidRate float64        `json:"schemaValidRate"`
	InfraErrors     int            `json:"infraErrors"`
	InputTokens     int            `json:"inputTokens"`
	OutputTokens    int            `json:"outputTokens"`
	DurationMS      int64          `json:"durationMs"`
	Extra           map[string]any `json:"extra,omitempty"`
	CaseResults     []CaseResult   `json:"caseResults"`
}

type Scorecard struct {
	GeneratedAt string         `json:"generatedAt"`
	Model       string         `json:"model"`
	BaseURL     string         `json:"baseURL"`
	Trials      int            `json:"trials"`
	Suites      []SuiteSummary `json:"suites"`
}

type ScorecardCollector struct {
	mu      sync.Mutex
	model   string
	baseURL string
	trials  int
	suites  map[string]SuiteSummary
}

func NewScorecardCollector(model, baseURL string, trials int) *ScorecardCollector {
	return &ScorecardCollector{
		model:   model,
		baseURL: baseURL,
		trials:  trials,
		suites:  make(map[string]SuiteSummary),
	}
}

func (c *ScorecardCollector) RecordSuite(summary SuiteSummary) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.suites[summary.Suite] = summary
}

func (c *ScorecardCollector) Build() Scorecard {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.suites))
	for name := range c.suites {
		names = append(names, name)
	}
	sort.Strings(names)
	suites := make([]SuiteSummary, 0, len(names))
	for _, name := range names {
		suites = append(suites, c.suites[name])
	}
	return Scorecard{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Model:       c.model,
		BaseURL:     c.baseURL,
		Trials:      c.trials,
		Suites:      suites,
	}
}

func SummarizeCase(suite, id string, tags []string, trials []TrialResult) CaseResult {
	n := len(trials)
	passCount := 0
	schemaCount := 0
	infraErrors := 0
	for _, tr := range trials {
		if tr.Passed {
			passCount++
		}
		if tr.SchemaValid {
			schemaCount++
		}
		if tr.InfraError != "" {
			infraErrors++
		}
	}
	passAt1 := 0.0
	passAtK := 0.0
	passAllK := 0.0
	if n > 0 {
		passAt1 = float64(passCount) / float64(n)
		if passCount > 0 {
			passAtK = 1.0
		}
		if passCount == n {
			passAllK = 1.0
		}
	}
	return CaseResult{
		ID:              id,
		Suite:           suite,
		Tags:            slices.Clone(tags),
		Trials:          slices.Clone(trials),
		PassCount:       passCount,
		SchemaPassCount: schemaCount,
		InfraErrorCount: infraErrors,
		PassAt1:         passAt1,
		PassAtK:         passAtK,
		PassAllK:        passAllK,
	}
}

func SummarizeSuite(suite string, trialsPerCase int, results []CaseResult, extra map[string]any) SuiteSummary {
	sorted := slices.Clone(results)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ID < sorted[j].ID
	})
	var sumPassAt1, sumPassAtK, sumPassAllK float64
	totalTrials := 0
	totalSchema := 0
	infraErrors := 0
	inputTokens := 0
	outputTokens := 0
	var durationMS int64
	for _, cr := range sorted {
		sumPassAt1 += cr.PassAt1
		sumPassAtK += cr.PassAtK
		sumPassAllK += cr.PassAllK
		totalSchema += cr.SchemaPassCount
		infraErrors += cr.InfraErrorCount
		for _, tr := range cr.Trials {
			totalTrials++
			inputTokens += tr.InputTokens
			outputTokens += tr.OutputTokens
			durationMS += tr.DurationMS
		}
	}
	cases := len(sorted)
	var passAt1, passAtK, passAllK, schemaRate float64
	if cases > 0 {
		passAt1 = sumPassAt1 / float64(cases)
		passAtK = sumPassAtK / float64(cases)
		passAllK = sumPassAllK / float64(cases)
	}
	if totalTrials > 0 {
		schemaRate = float64(totalSchema) / float64(totalTrials)
	}
	return SuiteSummary{
		Suite:           suite,
		Cases:           cases,
		TrialsPerCase:   trialsPerCase,
		PassAt1:         passAt1,
		PassAtK:         passAtK,
		PassAllK:        passAllK,
		SchemaValidRate: schemaRate,
		InfraErrors:     infraErrors,
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		DurationMS:      durationMS,
		Extra:           extra,
		CaseResults:     sorted,
	}
}

func WriteScorecardJSON(path string, card Scorecard) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create scorecard directory: %w", err)
	}
	data, err := json.MarshalIndent(card, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal scorecard: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write scorecard: %w", err)
	}
	return nil
}

func RenderMarkdownSummary(card Scorecard) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Orka Model Eval Scorecard\n\n")
	fmt.Fprintf(&sb, "- **Model:** `%s`\n", card.Model)
	fmt.Fprintf(&sb, "- **Trials per case (`k`):** `%d`\n", card.Trials)
	fmt.Fprintf(&sb, "- **Generated:** `%s`\n\n", card.GeneratedAt)
	sb.WriteString("| Suite | Cases | pass@1 | pass@k | pass^k | Schema | Infra Errs | Tokens (in/out) | Time |\n")
	sb.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, s := range card.Suites {
		fmt.Fprintf(&sb, "| `%s` | %d | %.1f%% | %.1f%% | %.1f%% | %.1f%% | %d | %d / %d | %s |\n",
			s.Suite,
			s.Cases,
			s.PassAt1*100,
			s.PassAtK*100,
			s.PassAllK*100,
			s.SchemaValidRate*100,
			s.InfraErrors,
			s.InputTokens,
			s.OutputTokens,
			(time.Duration(s.DurationMS) * time.Millisecond).Round(time.Millisecond),
		)
	}
	sb.WriteString("\n")
	for _, s := range card.Suites {
		fmt.Fprintf(&sb, "### Suite: `%s`\n\n", s.Suite)
		if len(s.Extra) > 0 {
			keys := make([]string, 0, len(s.Extra))
			for k := range s.Extra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(&sb, "- **%s:** `%v`\n", k, s.Extra[k])
			}
			sb.WriteString("\n")
		}
		sb.WriteString("| Case | Passed | Schema | pass@1 | Notes |\n")
		sb.WriteString("|---|---:|---:|---:|---|\n")
		for _, cr := range s.CaseResults {
			notes := summarizeCaseNotes(cr)
			fmt.Fprintf(&sb, "| `%s` | %d/%d | %d/%d | %.0f%% | %s |\n",
				cr.ID,
				cr.PassCount, len(cr.Trials),
				cr.SchemaPassCount, len(cr.Trials),
				cr.PassAt1*100,
				escapeMarkdownCell(notes),
			)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func summarizeCaseNotes(cr CaseResult) string {
	var parts []string
	for _, tr := range cr.Trials {
		if tr.InfraError != "" {
			parts = append(parts, fmt.Sprintf("t%d infra: %s", tr.Trial, tr.InfraError))
		} else if !tr.Passed && tr.Detail != "" {
			parts = append(parts, fmt.Sprintf("t%d: %s", tr.Trial, tr.Detail))
		}
	}
	if len(parts) == 0 {
		return "ok"
	}
	joined := strings.Join(parts, "; ")
	if len(joined) > 180 {
		return truncateUTF8(joined, 177) + "..."
	}
	return joined
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

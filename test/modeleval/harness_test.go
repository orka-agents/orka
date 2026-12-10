//go:build modeleval

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/llm"
	llmopenai "github.com/orka-agents/orka/internal/llm/openai"
)

type evalConfig struct {
	BaseURL         string
	Model           string
	APIKey          string
	Trials          int
	MinPassRate     float64
	ScorecardPath   string
	SummaryPath     string
	SuiteFilter     string
	RequestTimeout  time.Duration
	MaxOutputTokens int
}

var (
	evalCfg       evalConfig
	evalCollector *ScorecardCollector
)

var supportedEvalSuites = map[string]bool{
	"pr-review": true,
	"chat":      true,
	"security":  true,
}

func validateSuiteFilter(raw string) (string, error) {
	filter := strings.ToLower(strings.TrimSpace(raw))
	if filter == "" || filter == "all" {
		return filter, nil
	}
	matched := 0
	for part := range strings.SplitSeq(filter, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			return "", fmt.Errorf("invalid ORKA_EVAL_SUITE=%q: empty suite name", raw)
		}
		if !supportedEvalSuites[name] {
			return "", fmt.Errorf(
				"invalid ORKA_EVAL_SUITE=%q: unknown suite %q (want all, pr-review, chat, security)", raw, name,
			)
		}
		matched++
	}
	if matched == 0 {
		return "", fmt.Errorf("invalid ORKA_EVAL_SUITE=%q: selects no suites", raw)
	}
	return filter, nil
}

func loadEvalConfig() (evalConfig, error) {
	baseURL := strings.TrimSpace(os.Getenv("ORKA_EVAL_BASE_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:1337/v1"
	}
	model := strings.TrimSpace(os.Getenv("ORKA_EVAL_MODEL"))
	if model == "" {
		model = "gpt-5.4-mini"
	}
	apiKey := strings.TrimSpace(os.Getenv("ORKA_EVAL_API_KEY"))
	if apiKey == "" {
		apiKey = "vekil-local-dummy"
	}
	trials := 3
	if raw := strings.TrimSpace(os.Getenv("ORKA_EVAL_TRIALS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			return evalConfig{}, fmt.Errorf("invalid ORKA_EVAL_TRIALS=%q: must be a positive integer", raw)
		}
		trials = parsed
	}
	minPassRate := 0.0
	if raw := strings.TrimSpace(os.Getenv("ORKA_EVAL_MIN_PASS_RATE")); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
			return evalConfig{}, fmt.Errorf("invalid ORKA_EVAL_MIN_PASS_RATE=%q: must be a number in [0, 1]", raw)
		}
		minPassRate = parsed
	}
	timeout := 90 * time.Second
	if raw := strings.TrimSpace(os.Getenv("ORKA_EVAL_TIMEOUT")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			return evalConfig{}, fmt.Errorf("invalid ORKA_EVAL_TIMEOUT=%q: must be a positive duration", raw)
		}
		timeout = parsed
	}
	maxTokens := 4096
	if raw := strings.TrimSpace(os.Getenv("ORKA_EVAL_MAX_TOKENS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > math.MaxInt32 {
			return evalConfig{}, fmt.Errorf(
				"invalid ORKA_EVAL_MAX_TOKENS=%q: must be an integer in [1, %d]", raw, math.MaxInt32,
			)
		}
		maxTokens = parsed
	}
	suiteFilter, err := validateSuiteFilter(os.Getenv("ORKA_EVAL_SUITE"))
	if err != nil {
		return evalConfig{}, err
	}
	return evalConfig{
		BaseURL:         baseURL,
		Model:           model,
		APIKey:          apiKey,
		Trials:          trials,
		MinPassRate:     minPassRate,
		ScorecardPath:   strings.TrimSpace(os.Getenv("ORKA_EVAL_SCORECARD_PATH")),
		SummaryPath:     strings.TrimSpace(os.Getenv("ORKA_EVAL_SUMMARY_PATH")),
		SuiteFilter:     suiteFilter,
		RequestTimeout:  timeout,
		MaxOutputTokens: maxTokens,
	}, nil
}

func TestMain(m *testing.M) {
	var err error
	evalCfg, err = loadEvalConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "modeleval: %v\n", err)
		os.Exit(2)
	}
	evalCollector = NewScorecardCollector(evalCfg.Model, evalCfg.BaseURL, evalCfg.Trials)
	code := m.Run()
	card := evalCollector.Build()
	if len(card.Suites) > 0 {
		if err := WriteScorecardJSON(evalCfg.ScorecardPath, card); err != nil {
			fmt.Fprintf(os.Stderr, "modeleval: write scorecard: %v\n", err)
			if code == 0 {
				code = 1
			}
		}
		summary := RenderMarkdownSummary(card)
		if evalCfg.SummaryPath != "" {
			if err := os.MkdirAll(filepath.Dir(evalCfg.SummaryPath), 0o750); err != nil {
				fmt.Fprintf(os.Stderr, "modeleval: create summary dir: %v\n", err)
				if code == 0 {
					code = 1
				}
			} else if err := os.WriteFile(evalCfg.SummaryPath, []byte(summary), 0o600); err != nil {
				fmt.Fprintf(os.Stderr, "modeleval: write summary: %v\n", err)
				if code == 0 {
					code = 1
				}
			}
		}
		_, _ = fmt.Fprint(os.Stdout, "\n"+summary)
	}
	os.Exit(code)
}

func shouldRunSuite(t *testing.T, suite string) {
	t.Helper()
	if evalCfg.SuiteFilter == "" || evalCfg.SuiteFilter == "all" {
		return
	}
	for part := range strings.SplitSeq(evalCfg.SuiteFilter, ",") {
		if strings.EqualFold(strings.TrimSpace(part), suite) {
			return
		}
	}
	t.Skipf("ORKA_EVAL_SUITE=%q excludes %q", evalCfg.SuiteFilter, suite)
}

func newEvalProvider(t *testing.T) llm.Provider {
	t.Helper()
	provider, err := llmopenai.NewProvider(llm.ProviderConfig{
		ProviderType: "openai",
		BaseURL:      evalCfg.BaseURL,
		APIKey:       evalCfg.APIKey,
	})
	if err != nil {
		t.Fatalf("create eval LLM provider: %v", err)
	}
	return provider
}

func enforceSuiteGates(t *testing.T, summary SuiteSummary) {
	t.Helper()
	if summary.InfraErrors > 0 {
		t.Errorf("suite %q hit %d infra/provider errors", summary.Suite, summary.InfraErrors)
	}
	if summary.SchemaValidRate < 0.8 {
		t.Errorf("suite %q schema validity %.1f%% dropped below 80.0%% floor", summary.Suite, summary.SchemaValidRate*100)
	}
	if evalCfg.MinPassRate > 0 && summary.PassAt1 < evalCfg.MinPassRate {
		t.Errorf("suite %q pass@1 %.1f%% is below ORKA_EVAL_MIN_PASS_RATE=%.1f%%",
			summary.Suite, summary.PassAt1*100, evalCfg.MinPassRate*100)
	}
}

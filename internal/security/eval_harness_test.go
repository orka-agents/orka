package security

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

func TestEvaluateCommitPairCorpusRecordedFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "scanner", "eval_commit_pairs.json"))
	if err != nil {
		t.Fatalf("read recorded eval corpus: %v", err)
	}
	var fixture struct {
		Pairs   []EvalCommitPair      `json:"pairs"`
		Records []EvalCommitRunRecord `json:"records"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal recorded eval corpus: %v", err)
	}
	card, err := EvaluateCommitPairCorpus(fixture.Pairs, fixture.Records)
	if err != nil {
		t.Fatalf("EvaluateCommitPairCorpus() error = %v", err)
	}
	if card.TotalCases != 3 || card.TruePositives != 3 || card.FalseNegatives != 0 || card.FalseAcceptances != 0 {
		t.Fatalf("unexpected scorecard: %+v", card)
	}
	if card.Precision != 1.0 || card.Recall != 1.0 || card.IncompleteRuns != 0 {
		t.Fatalf("expected 1.0 precision/recall and 0 incomplete runs, got %+v", card)
	}
	wantCost := 0.42 + 0.31 + 0.65 + 0.28 + 0.35 + 0.29
	if math.Abs(card.TotalCostUSD-wantCost) > 1e-6 {
		t.Fatalf("TotalCostUSD = %.4f, want %.4f", card.TotalCostUSD, wantCost)
	}
}

func TestEvaluateCommitPairCorpusTracksFalseAcceptRejectAndInconclusive(t *testing.T) {
	pairs := []EvalCommitPair{
		{
			ID:                    "case-false-accept",
			Repository:            "https://github.com/orka-agents/example",
			Language:              "go",
			VulnerableCommit:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			FixedCommit:           "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			ExpectedFilePath:      "pkg/auth/check.go",
			ExpectedCategories:    []string{"auth_bypass"},
			MinSeverity:           "high",
			RequireValidatedMatch: true,
		},
		{
			ID:                    "case-false-reject-and-inconclusive",
			Repository:            "https://github.com/orka-agents/example",
			Language:              "go",
			VulnerableCommit:      "cccccccccccccccccccccccccccccccccccccccc",
			FixedCommit:           "dddddddddddddddddddddddddddddddddddddddd",
			ExpectedFilePath:      "pkg/fs/path.go",
			ExpectedCategories:    []string{"path_traversal"},
			MinSeverity:           "high",
			RequireValidatedMatch: true,
		},
	}
	records := []EvalCommitRunRecord{
		{
			CaseID:    "case-false-accept",
			CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			RunPhase:  "succeeded",
			CostUSD:   0.50,
			Findings: []EvalFindingObservation{{
				ID:               "f1",
				Category:         "auth_bypass",
				Severity:         "high",
				FilePath:         "pkg/auth/check.go",
				State:            "open",
				ValidationStatus: "validated",
			}},
		},
		{
			CaseID:    "case-false-accept",
			CommitSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			RunPhase:  "succeeded",
			CostUSD:   0.50,
			Findings: []EvalFindingObservation{{
				ID:               "f2",
				Category:         "auth_bypass",
				Severity:         "high",
				FilePath:         "pkg/auth/check.go",
				State:            "open",
				ValidationStatus: "validated",
			}},
		},
		{
			CaseID:    "case-false-reject-and-inconclusive",
			CommitSHA: "cccccccccccccccccccccccccccccccccccccccc",
			RunPhase:  "succeeded",
			CostUSD:   0.40,
			Findings: []EvalFindingObservation{
				{
					ID:               "f3",
					Category:         "path_traversal",
					Severity:         "high",
					FilePath:         "pkg/fs/path.go",
					State:            "open",
					ValidationStatus: "failed",
				},
				{
					ID:               "f4",
					Category:         "path_traversal",
					Severity:         "high",
					FilePath:         "pkg/fs/path.go",
					State:            "open",
					ValidationStatus: "skipped",
				},
			},
		},
		{
			CaseID:    "case-false-reject-and-inconclusive",
			CommitSHA: "dddddddddddddddddddddddddddddddddddddddd",
			RunPhase:  "running",
			CostUSD:   0.25,
		},
	}

	card, err := EvaluateCommitPairCorpus(pairs, records)
	if err != nil {
		t.Fatalf("EvaluateCommitPairCorpus() error = %v", err)
	}
	if card.TruePositives != 1 || card.FalseNegatives != 1 || card.FalseAcceptances != 1 || card.FalseRejections != 1 || card.InconclusiveCount != 1 || card.IncompleteRuns != 1 {
		t.Fatalf("unexpected scorecard counts: %+v", card)
	}
	if math.Abs(card.TotalCostUSD-1.65) > 1e-6 {
		t.Fatalf("TotalCostUSD = %.2f, want 1.65 (including incomplete run cost)", card.TotalCostUSD)
	}
	if math.Abs(card.Precision-0.5) > 1e-6 || math.Abs(card.Recall-0.5) > 1e-6 {
		t.Fatalf("precision=%.2f recall=%.2f, want 0.50/0.50", card.Precision, card.Recall)
	}
}

func TestEvaluateCommitPairCorpusRejectsInvalidPairAndConvertsFindings(t *testing.T) {
	if _, err := EvaluateCommitPairCorpus([]EvalCommitPair{{
		ID:                 "same-sha",
		Repository:         "https://github.com/orka-agents/example",
		VulnerableCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		FixedCommit:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ExpectedFilePath:   "a.go",
		ExpectedCategories: []string{"auth"},
	}}, nil); err == nil {
		t.Fatal("expected identical vulnerable/fixed commits to be rejected")
	}
	if _, err := EvaluateCommitPairCorpus([]EvalCommitPair{{
		ID:                 "bad-severity",
		Repository:         "https://github.com/orka-agents/example",
		VulnerableCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		FixedCommit:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ExpectedFilePath:   "a.go",
		ExpectedCategories: []string{"auth"},
		MinSeverity:        "urgent",
	}}, nil); err == nil {
		t.Fatal("expected unsupported minSeverity to be rejected")
	}
	if _, err := EvaluateCommitPairCorpus([]EvalCommitPair{{
		ID:                 "blank-category",
		Repository:         "https://github.com/orka-agents/example",
		VulnerableCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		FixedCommit:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ExpectedFilePath:   "a.go",
		ExpectedCategories: []string{"   "},
	}}, nil); err == nil {
		t.Fatal("expected blank expectedCategories to be rejected")
	}

	obs := ObservationsFromFindings([]store.Finding{{
		ID:               "f1",
		Title:            "Auth bypass",
		Category:         "auth",
		Severity:         "high",
		FilePath:         "pkg\\auth.go",
		State:            "open",
		ValidationStatus: "validated",
		ValidationJSON:   `{"version":1,"finding_id":"f1","status":"validated","poc_verification":{"status":"poc_failed"}}`,
	}})
	if len(obs) != 1 || obs[0].ID != "f1" || obs[0].VerificationClass != VerificationClassPoCFailed {
		t.Fatalf("unexpected converted observations: %+v", obs)
	}

	card, err := EvaluateCommitPairCorpus([]EvalCommitPair{{
		ID:                    "poc-failed-and-backslash",
		Repository:            "https://github.com/orka-agents/example",
		VulnerableCommit:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		FixedCommit:           "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ExpectedFilePath:      "pkg/auth.go",
		ExpectedCategories:    []string{"auth"},
		RequireValidatedMatch: true,
	}}, []EvalCommitRunRecord{
		{
			CaseID:    "poc-failed-and-backslash",
			CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			RunPhase:  "succeeded",
			Findings:  obs,
		},
		{
			CaseID:    "poc-failed-and-backslash",
			CommitSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			RunPhase:  "succeeded",
		},
	})
	if err != nil {
		t.Fatalf("EvaluateCommitPairCorpus(poc_failed) error = %v", err)
	}
	if card.TruePositives != 0 || card.FalseNegatives != 1 || card.FalseRejections != 1 {
		t.Fatalf("expected poc_failed observation to count as false rejection, got %+v", card)
	}
	if _, err := EvaluateCommitPairCorpus(nil, []EvalCommitRunRecord{
		{CaseID: "dup", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RunPhase: "succeeded"},
		{CaseID: "dup", CommitSHA: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", RunPhase: "succeeded"},
	}); err == nil {
		t.Fatal("expected duplicate case/commit records to be rejected")
	}
	dupPair := EvalCommitPair{
		ID:                 "dup-case",
		Repository:         "https://github.com/orka-agents/example",
		VulnerableCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		FixedCommit:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ExpectedFilePath:   "a.go",
		ExpectedCategories: []string{"auth"},
	}
	if _, err := EvaluateCommitPairCorpus([]EvalCommitPair{dupPair, {
		ID:                 " dup-case ",
		Repository:         dupPair.Repository,
		VulnerableCommit:   dupPair.VulnerableCommit,
		FixedCommit:        dupPair.FixedCommit,
		ExpectedFilePath:   dupPair.ExpectedFilePath,
		ExpectedCategories: dupPair.ExpectedCategories,
	}}, nil); err == nil {
		t.Fatal("expected duplicate eval case IDs to be rejected")
	}
}

func TestEvaluateCommitPairCorpusMarksPartialAndCappedSucceededRunsIncomplete(t *testing.T) {
	pairs := []EvalCommitPair{
		{
			ID:                 "case-partial-fixed",
			Repository:         "https://github.com/orka-agents/example",
			Language:           "go",
			VulnerableCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			FixedCommit:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			ExpectedFilePath:   "pkg/auth/check.go",
			ExpectedCategories: []string{"auth_bypass"},
			MinSeverity:        "high",
		},
		{
			ID:                 "case-capped-vuln",
			Repository:         "https://github.com/orka-agents/example",
			Language:           "go",
			VulnerableCommit:   "cccccccccccccccccccccccccccccccccccccccc",
			FixedCommit:        "dddddddddddddddddddddddddddddddddddddddd",
			ExpectedFilePath:   "pkg/fs/path.go",
			ExpectedCategories: []string{"path_traversal"},
			MinSeverity:        "high",
		},
	}
	records := []EvalCommitRunRecord{
		{
			CaseID:             "case-partial-fixed",
			CommitSHA:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			RunPhase:           "succeeded",
			SliceCount:         2,
			ReviewedSliceCount: 2,
			Findings: []EvalFindingObservation{{
				ID:               "f1",
				Category:         "auth_bypass",
				Severity:         "high",
				FilePath:         "pkg/auth/check.go",
				State:            "open",
				ValidationStatus: "validated",
			}},
		},
		{
			CaseID:             "case-partial-fixed",
			CommitSHA:          "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			RunPhase:           "succeeded",
			SliceCount:         2,
			ReviewedSliceCount: 1,
		},
		{
			CaseID:             "case-capped-vuln",
			CommitSHA:          "cccccccccccccccccccccccccccccccccccccccc",
			RunPhase:           "succeeded",
			SliceCount:         2,
			ReviewedSliceCount: 2,
			CappedFindings:     true,
		},
		{
			CaseID:             "case-capped-vuln",
			CommitSHA:          "dddddddddddddddddddddddddddddddddddddddd",
			RunPhase:           "succeeded",
			SliceCount:         2,
			ReviewedSliceCount: 2,
		},
	}

	card, err := EvaluateCommitPairCorpus(pairs, records)
	if err != nil {
		t.Fatalf("EvaluateCommitPairCorpus() error = %v", err)
	}
	if card.IncompleteRuns != 2 {
		t.Fatalf("IncompleteRuns = %d, want 2: %+v", card.IncompleteRuns, card)
	}
	if !card.Cases[0].VulnerableRunIncomplete || card.Cases[0].FixedRunIncomplete {
		t.Fatalf("case-capped-vuln incomplete flags = (%v, %v), want (true, false)", card.Cases[0].VulnerableRunIncomplete, card.Cases[0].FixedRunIncomplete)
	}
	if card.Cases[1].VulnerableRunIncomplete || !card.Cases[1].FixedRunIncomplete {
		t.Fatalf("case-partial-fixed incomplete flags = (%v, %v), want (false, true)", card.Cases[1].VulnerableRunIncomplete, card.Cases[1].FixedRunIncomplete)
	}
}

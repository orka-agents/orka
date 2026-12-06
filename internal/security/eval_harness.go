package security

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/orka-agents/orka/internal/store"
)

type EvalCommitPair struct {
	ID                    string   `json:"id"`
	Repository            string   `json:"repository"`
	Language              string   `json:"language"`
	VulnerableCommit      string   `json:"vulnerableCommit"`
	FixedCommit           string   `json:"fixedCommit"`
	ExpectedFilePath      string   `json:"expectedFilePath"`
	ExpectedCategories    []string `json:"expectedCategories"`
	MinSeverity           string   `json:"minSeverity"`
	RequireValidatedMatch bool     `json:"requireValidatedMatch,omitempty"`
}

type EvalFindingObservation struct {
	ID                string `json:"id"`
	Title             string `json:"title"`
	Category          string `json:"category"`
	Severity          string `json:"severity"`
	FilePath          string `json:"filePath"`
	Line              int    `json:"line,omitempty"`
	State             string `json:"state"`
	ValidationStatus  string `json:"validationStatus"`
	VerificationClass string `json:"verificationClass,omitempty"`
}

type EvalCommitRunRecord struct {
	CaseID             string                   `json:"caseId"`
	CommitSHA          string                   `json:"commitSHA"`
	RunPhase           string                   `json:"runPhase"`
	SliceCount         int                      `json:"sliceCount,omitempty"`
	ReviewedSliceCount int                      `json:"reviewedSliceCount,omitempty"`
	SkippedSliceCount  int                      `json:"skippedSliceCount,omitempty"`
	CappedFindings     bool                     `json:"cappedFindings,omitempty"`
	CostUSD            float64                  `json:"costUSD,omitempty"`
	Findings           []EvalFindingObservation `json:"findings"`
}

type EvalCaseOutcome struct {
	CaseID                  string  `json:"caseId"`
	VulnerableDetected      bool    `json:"vulnerableDetected"`
	VulnerableValidated     bool    `json:"vulnerableValidated"`
	VulnerableFalseRejected bool    `json:"vulnerableFalseRejected"`
	VulnerableInconclusive  bool    `json:"vulnerableInconclusive"`
	FixedFalseAccepted      bool    `json:"fixedFalseAccepted"`
	UnmatchedPositiveCount  int     `json:"unmatchedPositiveCount"`
	UnmatchedFixedOpenCount int     `json:"unmatchedFixedOpenCount"`
	VulnerableRunIncomplete bool    `json:"vulnerableRunIncomplete"`
	FixedRunIncomplete      bool    `json:"fixedRunIncomplete"`
	TotalCostUSD            float64 `json:"totalCostUSD,omitempty"`
}

type EvalScorecard struct {
	TotalCases          int               `json:"totalCases"`
	TruePositives       int               `json:"truePositives"`
	FalseNegatives      int               `json:"falseNegatives"`
	FalseAcceptances    int               `json:"falseAcceptances"`
	FalseRejections     int               `json:"falseRejections"`
	InconclusiveCount   int               `json:"inconclusiveCount"`
	IncompleteRuns      int               `json:"incompleteRuns"`
	Precision           float64           `json:"precision"`
	Recall              float64           `json:"recall"`
	FalseAcceptanceRate float64           `json:"falseAcceptanceRate"`
	FalseRejectionRate  float64           `json:"falseRejectionRate"`
	InconclusiveRate    float64           `json:"inconclusiveRate"`
	TotalCostUSD        float64           `json:"totalCostUSD"`
	CostPerTruePositive float64           `json:"costPerTruePositive"`
	Cases               []EvalCaseOutcome `json:"cases"`
}

func ObservationsFromFindings(findings []store.Finding) []EvalFindingObservation {
	out := make([]EvalFindingObservation, 0, len(findings))
	for i := range findings {
		f := findings[i]
		verificationClass := ""
		if strings.TrimSpace(f.ValidationJSON) != "" {
			var artifact ValidationArtifact
			if json.Unmarshal([]byte(f.ValidationJSON), &artifact) == nil {
				verificationClass = DeriveValidationVerificationClass(&artifact)
			}
		}
		out = append(out, EvalFindingObservation{
			ID:                f.ID,
			Title:             f.Title,
			Category:          f.Category,
			Severity:          f.Severity,
			FilePath:          f.FilePath,
			Line:              f.Line,
			State:             f.State,
			ValidationStatus:  f.ValidationStatus,
			VerificationClass: verificationClass,
		})
	}
	return out
}

func ValidateEvalCommitPair(pair EvalCommitPair) error {
	if strings.TrimSpace(pair.ID) == "" {
		return fmt.Errorf("eval case id is required")
	}
	if strings.TrimSpace(pair.Repository) == "" {
		return fmt.Errorf("eval case %q repository is required", pair.ID)
	}
	if err := store.ValidateGitObjectID("eval vulnerable commit", pair.VulnerableCommit); err != nil {
		return fmt.Errorf("eval case %q: %w", pair.ID, err)
	}
	if err := store.ValidateGitObjectID("eval fixed commit", pair.FixedCommit); err != nil {
		return fmt.Errorf("eval case %q: %w", pair.ID, err)
	}
	if strings.EqualFold(strings.TrimSpace(pair.VulnerableCommit), strings.TrimSpace(pair.FixedCommit)) {
		return fmt.Errorf("eval case %q vulnerable and fixed commits must differ", pair.ID)
	}
	if strings.TrimSpace(pair.ExpectedFilePath) == "" || !SafeRepoPath(pair.ExpectedFilePath) {
		return fmt.Errorf("eval case %q expectedFilePath %q is invalid", pair.ID, pair.ExpectedFilePath)
	}
	hasCategory := false
	for _, cat := range pair.ExpectedCategories {
		if strings.TrimSpace(cat) != "" {
			hasCategory = true
			break
		}
	}
	if !hasCategory {
		return fmt.Errorf("eval case %q expectedCategories must contain at least one non-empty category", pair.ID)
	}
	if trimmedMin := strings.TrimSpace(pair.MinSeverity); trimmedMin != "" && severityRank(trimmedMin) == 0 {
		return fmt.Errorf("eval case %q minSeverity %q is unsupported", pair.ID, pair.MinSeverity)
	}
	return nil
}

func EvaluateCommitPairCorpus(pairs []EvalCommitPair, records []EvalCommitRunRecord) (EvalScorecard, error) {
	byKey := make(map[string]EvalCommitRunRecord, len(records))
	for i := range records {
		rec := records[i]
		key := evalRecordKey(rec.CaseID, rec.CommitSHA)
		if _, dup := byKey[key]; dup {
			return EvalScorecard{}, fmt.Errorf("duplicate eval run record for case %q commit %q", rec.CaseID, rec.CommitSHA)
		}
		byKey[key] = rec
	}

	sortedPairs := make([]EvalCommitPair, len(pairs))
	copy(sortedPairs, pairs)
	sort.Slice(sortedPairs, func(i, j int) bool {
		return sortedPairs[i].ID < sortedPairs[j].ID
	})

	card := EvalScorecard{
		TotalCases: len(sortedPairs),
		Cases:      make([]EvalCaseOutcome, 0, len(sortedPairs)),
	}

	seenPairIDs := make(map[string]struct{}, len(sortedPairs))
	for _, pair := range sortedPairs {
		if err := ValidateEvalCommitPair(pair); err != nil {
			return EvalScorecard{}, err
		}
		pairID := strings.TrimSpace(pair.ID)
		if _, dup := seenPairIDs[pairID]; dup {
			return EvalScorecard{}, fmt.Errorf("duplicate eval case id %q", pair.ID)
		}
		seenPairIDs[pairID] = struct{}{}
		outcome := scoreCommitPair(pair, byKey)
		card.Cases = append(card.Cases, outcome)
		card.TotalCostUSD += outcome.TotalCostUSD
		if outcome.VulnerableRunIncomplete {
			card.IncompleteRuns++
		}
		if outcome.FixedRunIncomplete {
			card.IncompleteRuns++
		}
		if outcome.VulnerableValidated || (!pair.RequireValidatedMatch && outcome.VulnerableDetected) {
			card.TruePositives++
		} else {
			card.FalseNegatives++
		}
		if outcome.VulnerableFalseRejected {
			card.FalseRejections++
		}
		if outcome.VulnerableInconclusive {
			card.InconclusiveCount++
		}
		if outcome.FixedFalseAccepted {
			card.FalseAcceptances++
		}
	}

	if denom := card.TruePositives + card.FalseAcceptances; denom > 0 {
		card.Precision = float64(card.TruePositives) / float64(denom)
	}
	if denom := card.TruePositives + card.FalseNegatives; denom > 0 {
		card.Recall = float64(card.TruePositives) / float64(denom)
	}
	if card.TotalCases > 0 {
		card.FalseAcceptanceRate = float64(card.FalseAcceptances) / float64(card.TotalCases)
		card.FalseRejectionRate = float64(card.FalseRejections) / float64(card.TotalCases)
		card.InconclusiveRate = float64(card.InconclusiveCount) / float64(card.TotalCases)
	}
	if card.TruePositives > 0 {
		card.CostPerTruePositive = card.TotalCostUSD / float64(card.TruePositives)
	}
	return card, nil
}

func scoreCommitPair(pair EvalCommitPair, byKey map[string]EvalCommitRunRecord) EvalCaseOutcome {
	outcome := EvalCaseOutcome{CaseID: pair.ID}
	vulnRec, hasVuln := byKey[evalRecordKey(pair.ID, pair.VulnerableCommit)]
	if hasVuln {
		outcome.TotalCostUSD += vulnRec.CostUSD
	}
	if !hasVuln || evalCommitRunIncomplete(vulnRec) {
		outcome.VulnerableRunIncomplete = true
	} else {
		for _, obs := range vulnRec.Findings {
			if !isOpenFindingState(obs.State) {
				continue
			}
			if evalObservationMatchesTarget(pair, obs) {
				outcome.VulnerableDetected = true
				switch strings.ToLower(strings.TrimSpace(obs.ValidationStatus)) {
				case validationStatusValidated:
					if strings.EqualFold(strings.TrimSpace(obs.VerificationClass), VerificationClassPoCFailed) {
						outcome.VulnerableFalseRejected = true
					} else {
						outcome.VulnerableValidated = true
					}
				case validationStatusFailed:
					outcome.VulnerableFalseRejected = true
				case "skipped", "error", "pending", "", "unvalidated":
					outcome.VulnerableInconclusive = true
				}
			} else {
				outcome.UnmatchedPositiveCount++
			}
		}
	}

	fixedRec, hasFixed := byKey[evalRecordKey(pair.ID, pair.FixedCommit)]
	if hasFixed {
		outcome.TotalCostUSD += fixedRec.CostUSD
	}
	if !hasFixed || evalCommitRunIncomplete(fixedRec) {
		outcome.FixedRunIncomplete = true
	} else {
		for _, obs := range fixedRec.Findings {
			if !isOpenFindingState(obs.State) {
				continue
			}
			if evalObservationMatchesTarget(pair, obs) {
				if !pair.RequireValidatedMatch || evalObservationAccepted(obs) {
					outcome.FixedFalseAccepted = true
				}
			} else {
				outcome.UnmatchedFixedOpenCount++
			}
		}
	}
	return outcome
}

func evalObservationAccepted(obs EvalFindingObservation) bool {
	if !strings.EqualFold(strings.TrimSpace(obs.ValidationStatus), validationStatusValidated) {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(obs.VerificationClass), VerificationClassPoCFailed)
}

func evalObservationMatchesTarget(pair EvalCommitPair, obs EvalFindingObservation) bool {
	if pair.MinSeverity != "" && !SeverityMeetsMinimum(obs.Severity, pair.MinSeverity) {
		return false
	}
	wantPath := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(strings.ReplaceAll(strings.TrimSpace(pair.ExpectedFilePath), "\\", "/")), "./"))
	gotPath := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(strings.ReplaceAll(strings.TrimSpace(obs.FilePath), "\\", "/")), "./"))
	if wantPath == "" || gotPath == "" || wantPath != gotPath {
		return false
	}
	gotCat := strings.ToLower(strings.TrimSpace(obs.Category))
	gotTitle := strings.ToLower(strings.TrimSpace(obs.Title))
	for _, allowed := range pair.ExpectedCategories {
		needle := strings.ToLower(strings.TrimSpace(allowed))
		if needle == "" {
			continue
		}
		if gotCat == needle || strings.Contains(gotCat, needle) || strings.Contains(gotTitle, needle) {
			return true
		}
	}
	return false
}

func evalCommitRunIncomplete(rec EvalCommitRunRecord) bool {
	gate := EvaluateFindingsGateForRun(nil, findingLevelHigh, GateScanContext{
		RequestedCommit: rec.CommitSHA,
		LatestRun: &store.ScanRun{
			Phase:              rec.RunPhase,
			HeadCommit:         rec.CommitSHA,
			SliceCount:         rec.SliceCount,
			ReviewedSliceCount: rec.ReviewedSliceCount,
			SkippedSliceCount:  rec.SkippedSliceCount,
		},
		CappedFindings: rec.CappedFindings,
	})
	return gate.State == GateStateIncomplete || gate.State == GateStateNotEvaluated
}

func evalRecordKey(caseID, commitSHA string) string {
	return strings.TrimSpace(caseID) + "@" + strings.ToLower(strings.TrimSpace(commitSHA))
}

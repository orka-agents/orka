package security

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/store"
)

const (
	SARIFSchemaURI    = "https://json.schemastore.org/sarif-2.1.0.json"
	SARIFVersion      = "2.1.0"
	SARIFToolName     = "Orka Security Scanner"
	sarifPropCategory = "category"
	sarifPropSeverity = "severity"
	sarifPropConf     = "confidence"
	sarifTagSecurity  = "security"
	sarifLevelNote    = "note"
)

type SARIFLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []SARIFRun `json:"runs"`
}

type SARIFRun struct {
	Tool    SARIFTool     `json:"tool"`
	Results []SARIFResult `json:"results"`
}

type SARIFTool struct {
	Driver SARIFToolDriver `json:"driver"`
}

type SARIFToolDriver struct {
	Name    string      `json:"name"`
	Version string      `json:"version"`
	Rules   []SARIFRule `json:"rules,omitempty"`
}

type SARIFRule struct {
	ID               string           `json:"id"`
	Name             string           `json:"name,omitempty"`
	ShortDescription SARIFMessageText `json:"shortDescription"`
	Properties       map[string]any   `json:"properties,omitempty"`
}

type SARIFMessageText struct {
	Text string `json:"text"`
}

type SARIFSuppression struct {
	Kind          string `json:"kind"`
	Status        string `json:"status,omitempty"`
	Justification string `json:"justification,omitempty"`
}

type SARIFResult struct {
	RuleID              string             `json:"ruleId"`
	Level               string             `json:"level"`
	Message             SARIFMessageText   `json:"message"`
	Locations           []SARIFLocation    `json:"locations,omitempty"`
	RelatedLocations    []SARIFLocation    `json:"relatedLocations,omitempty"`
	Suppressions        []SARIFSuppression `json:"suppressions,omitempty"`
	PartialFingerprints map[string]string  `json:"partialFingerprints,omitempty"`
	Properties          map[string]any     `json:"properties,omitempty"`
}

type SARIFLocation struct {
	ID               int                   `json:"id,omitempty"`
	Message          *SARIFMessageText     `json:"message,omitempty"`
	PhysicalLocation SARIFPhysicalLocation `json:"physicalLocation"`
}

type SARIFPhysicalLocation struct {
	ArtifactLocation SARIFArtifactLocation `json:"artifactLocation"`
	Region           *SARIFRegion          `json:"region,omitempty"`
}

type SARIFArtifactLocation struct {
	URI string `json:"uri"`
}

type SARIFRegion struct {
	StartLine int `json:"startLine"`
	EndLine   int `json:"endLine,omitempty"`
}

func BuildSARIFLog(findings []store.Finding) SARIFLog {
	ruleSeen := make(map[string]struct{}, len(findings))
	rules := make([]SARIFRule, 0)
	results := make([]SARIFResult, 0, len(findings))

	for i := range findings {
		finding := findings[i]
		state := strings.ToLower(strings.TrimSpace(finding.State))
		if state == "fixed" || state == "resolved" {
			continue
		}
		severity := strings.ToLower(strings.TrimSpace(finding.Severity))
		category := strings.TrimSpace(redact.SensitiveText(finding.Category))
		ruleID := sarifRuleID(category, severity)
		if _, ok := ruleSeen[ruleID]; !ok {
			ruleSeen[ruleID] = struct{}{}
			rules = append(rules, SARIFRule{
				ID:               ruleID,
				ShortDescription: SARIFMessageText{Text: category},
				Properties: map[string]any{
					"tags":              []string{sarifTagSecurity},
					"security-severity": sarifSecuritySeverity(severity),
				},
			})
		}

		msg := strings.TrimSpace(redact.SensitiveText(finding.Title))
		if summary := strings.TrimSpace(redact.SensitiveText(finding.Summary)); summary != "" {
			msg = fmt.Sprintf("%s: %s", msg, summary)
		}

		result := SARIFResult{
			RuleID:  ruleID,
			Level:   sarifLevel(severity),
			Message: SARIFMessageText{Text: msg},
			Properties: map[string]any{
				"findingId":        finding.ID,
				sarifPropCategory:  category,
				sarifPropSeverity:  finding.Severity,
				sarifPropConf:      finding.Confidence,
				"state":            finding.State,
				"validationStatus": finding.ValidationStatus,
			},
		}
		if isSuppressedFindingState(state) {
			result.Suppressions = []SARIFSuppression{{
				Kind:          "external",
				Status:        "accepted",
				Justification: state,
			}}
		}
		if fp := strings.TrimSpace(finding.Fingerprint); fp != "" {
			result.PartialFingerprints = map[string]string{"orkaFingerprint": fp}
		}
		primaryLocs, relatedLocs := sarifLocations(finding)
		if len(primaryLocs) > 0 {
			result.Locations = primaryLocs
		}
		if len(relatedLocs) > 0 {
			result.RelatedLocations = relatedLocs
		}
		results = append(results, result)
	}

	return SARIFLog{
		Schema:  SARIFSchemaURI,
		Version: SARIFVersion,
		Runs: []SARIFRun{
			{
				Tool: SARIFTool{
					Driver: SARIFToolDriver{
						Name:    SARIFToolName,
						Version: ScannerPolicyVersion,
						Rules:   rules,
					},
				},
				Results: results,
			},
		},
	}
}

func sarifRuleID(category, severity string) string {
	trimmed := strings.TrimSpace(category)
	clean := sanitizeName(trimmed)
	if clean == "" {
		clean = "security-finding"
	}
	sev := sarifCanonicalSeverity(severity)
	if trimmed == "" {
		return fmt.Sprintf("orka/%s/%s", clean, sev)
	}
	return fmt.Sprintf("orka/%s-%s/%s", clean, shortHash(strings.ToLower(trimmed))[:8], sev)
}

func sarifCanonicalSeverity(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case findingSeverityCritical:
		return findingSeverityCritical
	case findingLevelHigh:
		return findingLevelHigh
	case findingLevelMedium:
		return findingLevelMedium
	default:
		return findingLevelLow
	}
}

func sarifSecuritySeverity(severity string) string {
	switch sarifCanonicalSeverity(severity) {
	case findingSeverityCritical:
		return "9.5"
	case findingLevelHigh:
		return "8.0"
	case findingLevelMedium:
		return "5.5"
	default:
		return "2.5"
	}
}

func sarifLevel(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case findingSeverityCritical, findingLevelHigh:
		return "error"
	case findingLevelMedium:
		return "warning"
	default:
		return sarifLevelNote
	}
}

func sarifSafeRelativeURI(repoPath string) (string, bool) {
	trimmed := strings.TrimSpace(repoPath)
	if trimmed == "" || LooksLikeSecret(trimmed) || redact.SensitiveText(trimmed) != trimmed {
		return "", false
	}
	parts := strings.Split(trimmed, "/")
	for i := range parts {
		parts[i] = strings.ReplaceAll(url.PathEscape(parts[i]), ":", "%3A")
	}
	return strings.Join(parts, "/"), true
}

func sarifLocationPriority(ref store.FindingEvidenceRef, finding store.Finding) int {
	switch strings.ToLower(strings.TrimSpace(ref.Role)) {
	case "root_control":
		return 0
	case "sink":
		return 1
	}
	if strings.TrimSpace(finding.FilePath) != "" &&
		strings.TrimSpace(ref.Path) == strings.TrimSpace(finding.FilePath) &&
		(finding.Line <= 0 || ref.StartLine == finding.Line) {
		return 2
	}
	return 3
}

func sarifLocations(finding store.Finding) ([]SARIFLocation, []SARIFLocation) {
	type candidate struct {
		loc      SARIFLocation
		role     string
		priority int
	}
	candidates := make([]candidate, 0, len(finding.Evidence))
	for _, ref := range finding.Evidence {
		if ref.Kind != "file" {
			continue
		}
		uri, ok := sarifSafeRelativeURI(ref.Path)
		if !ok {
			continue
		}
		loc := SARIFLocation{
			PhysicalLocation: SARIFPhysicalLocation{
				ArtifactLocation: SARIFArtifactLocation{URI: uri},
			},
		}
		if ref.StartLine > 0 {
			region := &SARIFRegion{StartLine: ref.StartLine}
			if ref.EndLine >= ref.StartLine {
				region.EndLine = ref.EndLine
			}
			loc.PhysicalLocation.Region = region
		}
		candidates = append(candidates, candidate{
			loc:      loc,
			role:     strings.TrimSpace(ref.Role),
			priority: sarifLocationPriority(ref, finding),
		})
	}
	if len(candidates) == 0 {
		if uri, ok := sarifSafeRelativeURI(finding.FilePath); ok {
			loc := SARIFLocation{
				PhysicalLocation: SARIFPhysicalLocation{
					ArtifactLocation: SARIFArtifactLocation{URI: uri},
				},
			}
			if finding.Line > 0 {
				loc.PhysicalLocation.Region = &SARIFRegion{StartLine: finding.Line}
			}
			return []SARIFLocation{loc}, nil
		}
		return nil, nil
	}
	primaryIdx := 0
	for i := 1; i < len(candidates); i++ {
		if candidates[i].priority < candidates[primaryIdx].priority {
			primaryIdx = i
		}
	}
	primary := []SARIFLocation{candidates[primaryIdx].loc}
	if len(candidates) == 1 {
		return primary, nil
	}
	related := make([]SARIFLocation, 0, len(candidates)-1)
	nextID := 1
	for i, cand := range candidates {
		if i == primaryIdx {
			continue
		}
		loc := cand.loc
		loc.ID = nextID
		nextID++
		if cand.role != "" {
			loc.Message = &SARIFMessageText{Text: redact.SensitiveText(cand.role)}
		}
		related = append(related, loc)
	}
	return primary, related
}

const (
	GateStateClean        = "clean"
	GateStateFailed       = "failed"
	GateStateIncomplete   = "incomplete"
	GateStateNotEvaluated = "not_evaluated"
)

type GateResult struct {
	Passed          bool   `json:"passed"`
	State           string `json:"state"`
	FailOn          string `json:"failOn"`
	MatchedCount    int    `json:"matchedCount"`
	TotalOpen       int    `json:"totalOpen"`
	EvaluatedCommit string `json:"evaluatedCommit,omitempty"`
	RequestedCommit string `json:"requestedCommit,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

type GateScanContext struct {
	RequestedCommit string
	LatestRun       *store.ScanRun
	CappedFindings  bool
}

func EvaluateFindingsGate(findings []store.Finding, failOnSeverity string) GateResult {
	threshold := strings.ToLower(strings.TrimSpace(failOnSeverity))
	if threshold == "" {
		threshold = findingLevelHigh
	}
	res := GateResult{
		Passed: true,
		State:  GateStateClean,
		FailOn: threshold,
	}
	for i := range findings {
		f := findings[i]
		if !isOpenFindingState(f.State) {
			continue
		}
		res.TotalOpen++
		if SeverityMeetsMinimum(f.Severity, threshold) {
			res.MatchedCount++
		}
	}
	if res.MatchedCount > 0 {
		res.Passed = false
		res.State = GateStateFailed
	}
	return res
}

func EvaluateFindingsGateForRun(findings []store.Finding, failOnSeverity string, scanCtx GateScanContext) GateResult {
	res := EvaluateFindingsGate(findings, failOnSeverity)
	res.RequestedCommit = strings.TrimSpace(scanCtx.RequestedCommit)
	if scanCtx.LatestRun != nil {
		res.EvaluatedCommit = strings.TrimSpace(scanCtx.LatestRun.HeadCommit)
	}
	if scanCtx.LatestRun == nil {
		res.Passed = false
		res.State = GateStateNotEvaluated
		res.Reason = "no completed scan run recorded for repository scan"
		return res
	}
	phase := strings.ToLower(strings.TrimSpace(scanCtx.LatestRun.Phase))
	if phase != "succeeded" {
		res.Passed = false
		res.State = GateStateIncomplete
		res.Reason = fmt.Sprintf("latest scan run is in phase %q rather than succeeded", phase)
		return res
	}
	if scanCtx.LatestRun.SliceCount > 0 &&
		scanCtx.LatestRun.ReviewedSliceCount+scanCtx.LatestRun.SkippedSliceCount < scanCtx.LatestRun.SliceCount {
		res.Passed = false
		res.State = GateStateIncomplete
		res.Reason = fmt.Sprintf(
			"latest scan run reviewed %d and skipped %d of %d slices",
			scanCtx.LatestRun.ReviewedSliceCount,
			scanCtx.LatestRun.SkippedSliceCount,
			scanCtx.LatestRun.SliceCount,
		)
		return res
	}
	if scanCtx.CappedFindings {
		res.Passed = false
		res.State = GateStateIncomplete
		res.Reason = "latest scan run discarded findings due to the per-run cap"
		return res
	}
	if res.RequestedCommit != "" && !strings.EqualFold(res.EvaluatedCommit, res.RequestedCommit) {
		res.Passed = false
		res.State = GateStateNotEvaluated
		res.Reason = fmt.Sprintf("latest succeeded scan evaluated commit %q, not requested commit %q", res.EvaluatedCommit, res.RequestedCommit)
		return res
	}
	return res
}

func isOpenFindingState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "open", "patch_pending", "patch_ready", "pr_open":
		return true
	default:
		return false
	}
}

const (
	maxDismissedFeedbackItems     = 12
	maxDismissedFeedbackLineBytes = 200
)

func isSuppressedFindingState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "false_positive", "wont_fix", "dismissed", "suppressed":
		return true
	default:
		return false
	}
}

func BuildDismissedFindingsFeedback(findings []store.Finding) string {
	var lines []string
	for i := range findings {
		f := findings[i]
		state := strings.ToLower(strings.TrimSpace(f.State))
		if !isSuppressedFindingState(state) {
			continue
		}
		title := sanitizeDroppedSampleValue(redact.SensitiveText(f.Title))
		category := sanitizeDroppedSampleValue(redact.SensitiveText(f.Category))
		filePath := sanitizeDroppedSampleValue(redact.SensitiveText(f.FilePath))
		if title == "" {
			continue
		}
		entry := fmt.Sprintf("- [%s] %s", state, title)
		if category != "" {
			entry += fmt.Sprintf(" (category: %s)", category)
		}
		if filePath != "" {
			entry += fmt.Sprintf(" at %s", filePath)
		}
		entry = truncateUTF8(entry, maxDismissedFeedbackLineBytes)
		lines = append(lines, entry)
		if len(lines) >= maxDismissedFeedbackItems {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Previously dismissed repository findings (do not re-report unless new changes introduce a concrete exploit path):\n" + strings.Join(lines, "\n")
}

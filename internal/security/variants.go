package security

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/orka-agents/orka/internal/store"
)

type DistilledRule struct {
	RuleID         string `json:"ruleId"`
	Category       string `json:"category"`
	Severity       string `json:"severity"`
	SinkSymbol     string `json:"sinkSymbol,omitempty"`
	CandidateOnly  bool   `json:"candidateOnly,omitempty"`
	SemgrepYAML    string `json:"semgrepYaml,omitempty"`
	ScanPolicyHint string `json:"scanPolicyHint"`
}

var (
	safeSemgrepSymbolPattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
	safeRustSemgrepSymbolPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*((::|\.)[A-Za-z_][A-Za-z0-9_]*)*$`)
	safeJSSemgrepSymbolPattern   = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(\.[A-Za-z_$][A-Za-z0-9_$]*)*$`)
	semgrepMetavarSegmentPattern = regexp.MustCompile(`^\$[A-Z_][A-Z0-9_]*$`)
)

const (
	maxVariantTitleBytes    = 160
	maxVariantCategoryBytes = 120
	maxVariantRootBytes     = 1000
)

func BuildVariantInvestigation(finding *store.Finding) (SecurityInvestigation, bool) {
	if finding == nil {
		return SecurityInvestigation{}, false
	}
	title := singleLine(finding.Title)
	if title == "" {
		return SecurityInvestigation{}, false
	}
	category := singleLine(finding.Category)
	rootCause := singleLine(finding.RootCause)
	if LooksLikeSecret(finding.Title) || LooksLikeSecret(finding.Category) || LooksLikeSecret(finding.RootCause) ||
		LooksLikeSecret(title) || LooksLikeSecret(category) || LooksLikeSecret(rootCause) || LooksLikeSecret(finding.FilePath) {
		return SecurityInvestigation{}, false
	}
	shortTitle := truncateUTF8(title, maxVariantTitleBytes)
	shortCategory := truncateUTF8(category, maxVariantCategoryBytes)
	shortRootCause := truncateUTF8(rootCause, maxVariantRootBytes)
	var parts []string
	parts = append(parts, fmt.Sprintf("Hunt for sibling variants of confirmed finding %q (%s).", shortTitle, finding.ID))
	if shortCategory != "" {
		parts = append(parts, fmt.Sprintf("Vulnerability class: %s.", shortCategory))
	}
	if shortRootCause != "" {
		parts = append(parts, fmt.Sprintf("Root cause pattern: %s.", shortRootCause))
	}
	if finding.FilePath != "" {
		parts = append(parts, fmt.Sprintf("Original instance: %s:%d. Search all sibling handlers, controllers, and call sites across the repository for the same missing control or unsafe sink.", finding.FilePath, finding.Line))
	} else {
		parts = append(parts, "Search all sibling handlers, controllers, and call sites across the repository for the same missing control or unsafe sink.")
	}
	question := strings.Join(parts, " ")
	if LooksLikeSecret(question) {
		return SecurityInvestigation{}, false
	}

	paths := make([]string, 0, len(finding.Evidence)+1)
	seen := map[string]struct{}{}
	addPath := func(p string) bool {
		p = strings.TrimSuffix(strings.TrimSpace(p), "/")
		if p == "" {
			return true
		}
		if LooksLikeSecret(p) {
			return false
		}
		if !SafeRepoPath(p) {
			return true
		}
		if _, ok := seen[p]; ok {
			return true
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
		return true
	}
	if !addPath(finding.FilePath) {
		return SecurityInvestigation{}, false
	}
	for _, ref := range finding.Evidence {
		if ref.Kind == fileLocationKind {
			if !addPath(ref.Path) {
				return SecurityInvestigation{}, false
			}
		}
	}

	sanitized := SanitizeInvestigations([]SecurityInvestigation{{
		Title:    "Variant hunt: " + title,
		Question: question,
		Paths:    paths,
	}})
	if len(sanitized) == 0 {
		return SecurityInvestigation{}, false
	}
	return sanitized[0], true
}

const (
	defaultDistilledRuleCategory = "security"
	maxDistilledFieldBytes       = 160
)

func normalizeDistilledText(value string) string {
	return truncateUTF8(singleLine(value), maxDistilledFieldBytes)
}

func DistillFindingRule(finding *store.Finding) (DistilledRule, error) {
	if finding == nil {
		return DistilledRule{}, fmt.Errorf("finding is required")
	}
	if LooksLikeSecret(finding.Title) || LooksLikeSecret(finding.Category) || LooksLikeSecret(finding.RootCause) || LooksLikeSecret(finding.Summary) {
		return DistilledRule{}, fmt.Errorf("finding contains credential-shaped text and cannot be distilled")
	}
	title := normalizeDistilledText(finding.Title)
	if title == "" {
		return DistilledRule{}, fmt.Errorf("finding title is required")
	}
	category := normalizeDistilledText(finding.Category)
	if category == "" {
		category = defaultDistilledRuleCategory
	}
	ruleID := "orka-" + sanitizeName(category) + "-" + sanitizeName(finding.ID)
	sev := semgrepSeverity(finding.Severity)
	message := normalizeDistilledText(finding.RootCause)
	if message == "" {
		message = normalizeDistilledText(finding.Summary)
	}
	if message == "" {
		message = title
	}
	if LooksLikeSecret(message) || LooksLikeSecret(title) || LooksLikeSecret(category) {
		return DistilledRule{}, fmt.Errorf("finding contains credential-shaped text and cannot be distilled")
	}

	sinkSymbol, sinkPath := distilledSinkSymbol(finding)
	if sinkSymbol != "" && LooksLikeSecret(sinkSymbol) {
		return DistilledRule{}, fmt.Errorf("finding sink symbol contains credential-shaped text and cannot be distilled")
	}
	lang := semgrepLanguageForPath(sinkPath)
	var semgrepYAML string
	candidateOnly := false
	if sinkSymbol != "" && lang != "" {
		candidateOnly = true
		var yamlOut strings.Builder
		yamlOut.WriteString("rules:\n")
		fmt.Fprintf(&yamlOut, "  - id: %s\n", ruleID)
		fmt.Fprintf(&yamlOut, "    message: %q\n", "Candidate sink call requiring taint/guard review: "+message)
		fmt.Fprintf(&yamlOut, "    severity: %s\n", sev)
		fmt.Fprintf(&yamlOut, "    languages: [%s]\n", lang)
		yamlOut.WriteString("    metadata:\n")
		fmt.Fprintf(&yamlOut, "      category: %q\n", category)
		fmt.Fprintf(&yamlOut, "      sourceFindingId: %q\n", finding.ID)
		yamlOut.WriteString("      confidence: \"LOW\"\n")
		yamlOut.WriteString("      candidatePattern: true\n")
		yamlOut.WriteString("      patternScope: \"sink-call-candidate\"\n")
		yamlOut.WriteString("    pattern: |\n")
		fmt.Fprintf(&yamlOut, "      %s(...)\n", sinkSymbol)
		semgrepYAML = yamlOut.String()
	}

	hintTitle := truncateUTF8(title, 80)
	hintCategory := truncateUTF8(category, 60)
	hint := fmt.Sprintf("Check for variants of %q (category: %s): %s", hintTitle, hintCategory, message)
	return DistilledRule{
		RuleID:         ruleID,
		Category:       category,
		Severity:       finding.Severity,
		SinkSymbol:     sinkSymbol,
		CandidateOnly:  candidateOnly,
		SemgrepYAML:    semgrepYAML,
		ScanPolicyHint: truncateUTF8(hint, 400),
	}, nil
}

func distilledSinkSymbol(finding *store.Finding) (string, string) {
	if finding == nil {
		return "", ""
	}
	fallbackSym, fallbackPath := "", ""
	for _, ref := range finding.Evidence {
		if !strings.EqualFold(strings.TrimSpace(ref.Role), "sink") {
			continue
		}
		sym := strings.TrimSpace(ref.Symbol)
		path := strings.TrimSpace(ref.Path)
		if path == "" {
			path = finding.FilePath
		}
		lang := semgrepLanguageForPath(path)
		if !safeSinkSymbolForLanguage(sym, lang) {
			continue
		}
		if lang != "" {
			return sym, path
		}
		if fallbackSym == "" {
			fallbackSym, fallbackPath = sym, path
		}
	}
	return fallbackSym, fallbackPath
}

const maxDistilledSinkSymbolBytes = 128

func safeSinkSymbolForLanguage(sym, lang string) bool {
	if sym == "" || len(sym) > maxDistilledSinkSymbolBytes {
		return false
	}
	switch lang {
	case "rust":
		return safeRustSemgrepSymbolPattern.MatchString(sym)
	case "javascript", "typescript":
		if !safeJSSemgrepSymbolPattern.MatchString(sym) {
			return false
		}
		for seg := range strings.SplitSeq(sym, ".") {
			if semgrepMetavarSegmentPattern.MatchString(seg) {
				return false
			}
		}
		return true
	default:
		return safeSemgrepSymbolPattern.MatchString(sym)
	}
}

func semgrepLanguageForPath(filePath string) string {
	lower := strings.ToLower(strings.TrimSpace(filePath))
	switch {
	case strings.HasSuffix(lower, ".go"):
		return "go"
	case strings.HasSuffix(lower, ".py"):
		return "python"
	case strings.HasSuffix(lower, ".ts"), strings.HasSuffix(lower, ".tsx"):
		return "typescript"
	case strings.HasSuffix(lower, ".js"), strings.HasSuffix(lower, ".jsx"), strings.HasSuffix(lower, ".mjs"), strings.HasSuffix(lower, ".cjs"):
		return "javascript"
	case strings.HasSuffix(lower, ".rs"):
		return "rust"
	case strings.HasSuffix(lower, ".java"):
		return "java"
	default:
		return ""
	}
}

func semgrepSeverity(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case findingSeverityCritical, findingLevelHigh:
		return "ERROR"
	case findingLevelMedium:
		return "WARNING"
	default:
		return "INFO"
	}
}

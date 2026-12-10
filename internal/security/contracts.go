package security

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/orka-agents/orka/internal/store"
)

const (
	ArtifactSlices          = "security-slices.json"
	ArtifactFindingsV2      = "security-findings.v2.json"
	ArtifactDroppedFindings = "security-dropped-findings.json"

	EnvRepositoryScanName   = "ORKA_SECURITY_REPOSITORY_SCAN"
	EnvReviewSliceJSON      = "ORKA_SECURITY_REVIEW_SLICE_JSON"
	EnvStage                = "ORKA_SECURITY_STAGE"
	EnvScanID               = "ORKA_SECURITY_SCAN_ID"
	EnvSliceID              = "ORKA_SECURITY_SLICE_ID"
	EnvFindingID            = "ORKA_SECURITY_FINDING_ID"
	EnvPatchBranch          = "ORKA_SECURITY_PATCH_BRANCH"
	EnvScanBaseCommit       = "ORKA_SECURITY_SCAN_BASE_COMMIT"
	EnvScanHeadCommit       = "ORKA_SECURITY_SCAN_HEAD_COMMIT"
	EnvScannerPolicyVersion = "ORKA_SECURITY_SCANNER_POLICY_VERSION"
	EnvPolicyDigest         = "ORKA_SECURITY_POLICY_DIGEST"
	EnvPolicyProvenance     = "ORKA_SECURITY_POLICY_PROVENANCE"
	EnvInvestigations       = "ORKA_SECURITY_INVESTIGATIONS"
	EnvBaselineAudit        = "ORKA_SECURITY_BASELINE_AUDIT"

	ScannerPolicyVersion = "2026-10-orka-cross-component-v1"

	SchemaVersionReviewSlices  = 1
	SchemaVersionReviewContext = 1
	SchemaVersionFindingsV2    = 2
	SchemaVersionPatchSummary  = 1
)

type ChangedLineRange = store.ChangedLineRange

type ReviewSlicesArtifact struct {
	SchemaVersion        int                 `json:"schemaVersion"`
	BaseCommit           string              `json:"baseCommit,omitempty"`
	HeadCommit           string              `json:"headCommit,omitempty"`
	ChangedFilesComputed bool                `json:"changedFilesComputed,omitempty"`
	ChangedFiles         []string            `json:"changedFiles,omitempty"`
	ChangedLineRanges    []ChangedLineRange  `json:"changedLineRanges,omitempty"`
	DiffSummary          string              `json:"diffSummary,omitempty"`
	ChangedFilesError    string              `json:"changedFilesError,omitempty"`
	Slices               []store.ReviewSlice `json:"slices"`
}

type ReviewContextManifest struct {
	SchemaVersion     int                          `json:"schemaVersion"`
	SliceID           string                       `json:"sliceId"`
	ChangedFiles      []string                     `json:"changedFiles,omitempty"`
	ChangedLineRanges []ChangedLineRange           `json:"changedLineRanges,omitempty"`
	IncludedFiles     []ReviewContextIncludedFile  `json:"includedFiles"`
	OmittedFiles      []ReviewContextOmittedFile   `json:"omittedFiles,omitempty"`
	ReferenceFiles    []ReviewContextReferenceFile `json:"referenceFiles,omitempty"`
	DismissedFeedback string                       `json:"dismissedFeedback,omitempty"`
	PromptBytes       int                          `json:"promptBytes"`
	ApproximateTokens int                          `json:"approximateTokens"`
	Prompt            string                       `json:"prompt,omitempty"`
}

type ReviewContextReferenceFile struct {
	Path     string `json:"path"`
	Lines    int    `json:"lines"`
	Relation string `json:"relation"`
}

const (
	ReferenceRelationSlice      = "slice"
	ReferenceRelationImports    = "imports"
	ReferenceRelationImportedBy = "imported-by"
	ReferenceRelationRepository = "repository"
)

const (
	SliceKindInvestigation = "investigation"
	SliceKindBaseline      = "baseline"
)

type SecurityInvestigation struct {
	Title    string   `json:"title"`
	Question string   `json:"question"`
	Paths    []string `json:"paths,omitempty"`
}

type ReviewContextIncludedFile struct {
	Path               string                   `json:"path"`
	Role               string                   `json:"role"`
	Bytes              int                      `json:"bytes"`
	IncludedBytes      int                      `json:"includedBytes"`
	IncludedLineRanges []ReviewContextLineRange `json:"includedLineRanges"`
	Excerpt            string                   `json:"excerpt,omitempty"`
	Truncated          bool                     `json:"truncated"`
	Readable           bool                     `json:"readable"`
	SkippedReason      *string                  `json:"skippedReason"`
}

type ReviewContextLineRange struct {
	StartLine int `json:"startLine"`
	EndLine   int `json:"endLine"`
}

type ReviewContextOmittedFile struct {
	Path   string `json:"path"`
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

type FindingsV2Artifact struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Repository    FindingsV2Repository `json:"repository"`
	Scan          FindingsV2Scan       `json:"scan"`
	Findings      []FindingsV2Finding  `json:"findings"`
}

func (a *FindingsV2Artifact) UnmarshalJSON(data []byte) error {
	var raw struct {
		SchemaVersion     int                  `json:"schemaVersion"`
		Repository        FindingsV2Repository `json:"repository"`
		Scan              FindingsV2Scan       `json:"scan"`
		Findings          []FindingsV2Finding  `json:"findings"`
		ReviewedFiles     json.RawMessage      `json:"reviewedFiles"`
		ResolvedQuestions json.RawMessage      `json:"resolvedQuestions"`
		Limitations       json.RawMessage      `json:"limitations"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	*a = FindingsV2Artifact{
		SchemaVersion: raw.SchemaVersion,
		Repository:    raw.Repository,
		Scan:          raw.Scan,
		Findings:      raw.Findings,
	}
	if len(a.Scan.ReviewedFiles) == 0 && len(raw.ReviewedFiles) > 0 {
		a.Scan.ReviewedFiles = lenientStringList(raw.ReviewedFiles)
	}
	if len(a.Scan.ResolvedQuestions) == 0 && len(raw.ResolvedQuestions) > 0 {
		a.Scan.ResolvedQuestions = decodeResolvedQuestions(raw.ResolvedQuestions)
	}
	if len(a.Scan.Limitations) == 0 && len(raw.Limitations) > 0 {
		a.Scan.Limitations = lenientStringList(raw.Limitations)
	}
	return nil
}

type FindingsV2Repository struct {
	RepoURL string `json:"repoURL"`
	Branch  string `json:"branch"`
	SubPath string `json:"subPath"`
	BaseSHA string `json:"baseSHA"`
	HeadSHA string `json:"headSHA"`
}

type FindingsV2Scan struct {
	Mode              string                       `json:"mode"`
	SliceID           string                       `json:"sliceId"`
	Summary           string                       `json:"summary"`
	ReviewedFiles     []string                     `json:"reviewedFiles,omitempty"`
	ResolvedQuestions []FindingsV2ResolvedQuestion `json:"resolvedQuestions,omitempty"`
	Limitations       []string                     `json:"limitations,omitempty"`
}

func (s *FindingsV2Scan) UnmarshalJSON(data []byte) error {
	var raw struct {
		Mode              string          `json:"mode"`
		SliceID           string          `json:"sliceId"`
		Summary           FlexibleText    `json:"summary"`
		ReviewedFiles     json.RawMessage `json:"reviewedFiles"`
		ResolvedQuestions json.RawMessage `json:"resolvedQuestions"`
		Limitations       json.RawMessage `json:"limitations"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = FindingsV2Scan{Mode: raw.Mode, SliceID: raw.SliceID, Summary: string(raw.Summary)}
	s.ReviewedFiles = lenientStringList(raw.ReviewedFiles)
	s.Limitations = lenientStringList(raw.Limitations)
	s.ResolvedQuestions = decodeResolvedQuestions(raw.ResolvedQuestions)
	return nil
}

func decodeResolvedQuestions(raw json.RawMessage) []FindingsV2ResolvedQuestion {
	var questions []json.RawMessage
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	if json.Unmarshal(raw, &questions) != nil {
		questions = []json.RawMessage{raw}
	}
	out := make([]FindingsV2ResolvedQuestion, 0, len(questions))
	for _, item := range questions {
		var question struct {
			Question   FlexibleText `json:"question"`
			Resolution FlexibleText `json:"resolution"`
			Answer     FlexibleText `json:"answer"`
			Evidence   FlexibleText `json:"evidence"`
		}
		if json.Unmarshal(item, &question) != nil {
			var text string
			if json.Unmarshal(item, &text) == nil {
				out = append(out, FindingsV2ResolvedQuestion{Question: text})
			}
			continue
		}
		resolution := strings.TrimSpace(string(question.Resolution))
		if resolution == "" {
			resolution = strings.TrimSpace(string(question.Answer))
		}
		if evidence := strings.TrimSpace(string(question.Evidence)); evidence != "" {
			resolution = strings.TrimSpace(resolution + "\nEvidence: " + evidence)
		}
		out = append(out, FindingsV2ResolvedQuestion{
			Question: string(question.Question), Resolution: resolution,
		})
	}
	return out
}

func lenientStringList(data json.RawMessage) []string {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil
	}
	var list []FlexibleText
	if json.Unmarshal(data, &list) == nil {
		out := make([]string, 0, len(list))
		for _, item := range list {
			out = append(out, string(item))
		}
		return out
	}
	var single FlexibleText
	if json.Unmarshal(data, &single) == nil && single != "" {
		return []string{string(single)}
	}
	return nil
}

type FindingsV2ResolvedQuestion struct {
	Question   string `json:"question"`
	Resolution string `json:"resolution"`
}

type FindingsV2Finding struct {
	Title                         string                  `json:"title"`
	Category                      string                  `json:"category"`
	Attacker                      string                  `json:"attacker,omitempty"`
	TrustBoundary                 string                  `json:"trustBoundary,omitempty"`
	BrokenControl                 string                  `json:"brokenControl,omitempty"`
	Severity                      string                  `json:"severity"`
	Confidence                    string                  `json:"confidence"`
	Triage                        string                  `json:"triage"`
	Evidence                      []FindingsV2EvidenceRef `json:"evidence"`
	Summary                       string                  `json:"summary"`
	RootCause                     string                  `json:"rootCause"`
	Reproduction                  string                  `json:"reproduction"`
	Remediation                   string                  `json:"remediation"`
	SuggestedAction               string                  `json:"suggestedAction"`
	WhyTestsDoNotAlreadyCoverThis string                  `json:"whyTestsDoNotAlreadyCoverThis"`
	SuggestedRegressionTest       string                  `json:"suggestedRegressionTest"`
	MinimumFixScope               string                  `json:"minimumFixScope"`
}

func (f *FindingsV2Finding) UnmarshalJSON(data []byte) error {
	type plain FindingsV2Finding
	var raw struct {
		plain
		Attacker                      FlexibleText `json:"attacker"`
		TrustBoundary                 FlexibleText `json:"trustBoundary"`
		BrokenControl                 FlexibleText `json:"brokenControl"`
		Triage                        FlexibleText `json:"triage"`
		Summary                       FlexibleText `json:"summary"`
		RootCause                     FlexibleText `json:"rootCause"`
		Reproduction                  FlexibleText `json:"reproduction"`
		Remediation                   FlexibleText `json:"remediation"`
		SuggestedAction               FlexibleText `json:"suggestedAction"`
		WhyTestsDoNotAlreadyCoverThis FlexibleText `json:"whyTestsDoNotAlreadyCoverThis"`
		SuggestedRegressionTest       FlexibleText `json:"suggestedRegressionTest"`
		MinimumFixScope               FlexibleText `json:"minimumFixScope"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*f = FindingsV2Finding(raw.plain)
	f.Attacker = string(raw.Attacker)
	f.TrustBoundary = string(raw.TrustBoundary)
	f.BrokenControl = string(raw.BrokenControl)
	f.Triage = string(raw.Triage)
	f.Summary = string(raw.Summary)
	f.RootCause = string(raw.RootCause)
	f.Reproduction = string(raw.Reproduction)
	f.Remediation = string(raw.Remediation)
	f.SuggestedAction = string(raw.SuggestedAction)
	f.WhyTestsDoNotAlreadyCoverThis = string(raw.WhyTestsDoNotAlreadyCoverThis)
	f.SuggestedRegressionTest = string(raw.SuggestedRegressionTest)
	f.MinimumFixScope = string(raw.MinimumFixScope)
	return nil
}

type FindingsV2EvidenceRef struct {
	Path      string  `json:"path"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Symbol    *string `json:"symbol"`
	Quote     *string `json:"quote"`
	Role      string  `json:"role,omitempty"`
}

func (r *FindingsV2EvidenceRef) UnmarshalJSON(data []byte) error {
	type plain FindingsV2EvidenceRef
	var raw struct {
		plain
		File string `json:"file"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = FindingsV2EvidenceRef(raw.plain)
	if strings.TrimSpace(r.Path) == "" {
		r.Path = raw.File
	}
	return nil
}

var findingEvidenceRoles = map[string]struct{}{
	"entrypoint": {}, "source": {}, "propagation": {}, "root_control": {}, "sink": {}, "context": {},
}

type DroppedFindingArtifact struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Dropped       []DroppedFindingDiagnostic `json:"dropped"`
}

type DroppedFindingDiagnostic struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
	Sample any    `json:"sample,omitempty"`
	Layer  string `json:"layer"`
}

type PatchReattackCheck struct {
	Variant string `json:"variant"`
	Outcome string `json:"outcome"`
	Note    string `json:"note,omitempty"`
}

type PatchSummaryArtifact struct {
	SchemaVersion          int                          `json:"schemaVersion"`
	FindingID              string                       `json:"findingId"`
	Summary                string                       `json:"summary"`
	ChangedFiles           []string                     `json:"changedFiles"`
	TestsRun               []PatchTestRun               `json:"testsRun,omitempty"`
	ReattackChecks         []PatchReattackCheck         `json:"reattackChecks,omitempty"`
	ControllerVerification *PatchControllerVerification `json:"controllerVerification,omitempty"`
	Risk                   string                       `json:"risk"`
}

type PatchControllerVerification struct {
	Status                string                        `json:"status"`
	Backend               string                        `json:"backend,omitempty"`
	Profile               string                        `json:"profile,omitempty"`
	Image                 string                        `json:"image,omitempty"`
	SubPath               string                        `json:"subPath,omitempty"`
	DependencyDigest      string                        `json:"dependencyDigest,omitempty"`
	Platform              string                        `json:"platform,omitempty"`
	TestIdentity          string                        `json:"testIdentity,omitempty"`
	Command               string                        `json:"command,omitempty"`
	RequireFailBeforePass bool                          `json:"requireFailBeforePass,omitempty"`
	BaseCommit            string                        `json:"baseCommit,omitempty"`
	PatchedCommit         string                        `json:"patchedCommit,omitempty"`
	BaseTaskName          string                        `json:"baseTaskName,omitempty"`
	PatchedTaskName       string                        `json:"patchedTaskName,omitempty"`
	BasePassed            *bool                         `json:"basePassed,omitempty"`
	PatchedPassed         *bool                         `json:"patchedPassed,omitempty"`
	BaseEvidence          *VerificationPhaseEvidence    `json:"baseEvidence,omitempty"`
	PatchedEvidence       *VerificationPhaseEvidence    `json:"patchedEvidence,omitempty"`
	ControlEvidence       *VerificationPhaseEvidence    `json:"controlEvidence,omitempty"`
	Steps                 []PatchControllerVerification `json:"steps,omitempty"`
}

type PatchTestRun struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exitCode"`
}

func (r *PatchTestRun) UnmarshalJSON(data []byte) error {
	var raw struct {
		Command  string `json:"command"`
		ExitCode *int   `json:"exitCode"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	if raw.ExitCode == nil {
		return fmt.Errorf("patch testsRun exitCode is required")
	}
	r.Command = raw.Command
	r.ExitCode = *raw.ExitCode
	return nil
}

func ReviewContextArtifactName(sliceID string) string {
	return fmt.Sprintf("security-review-context-%s.json", sanitizeName(sliceID))
}

func ParseReviewSlicesArtifact(data []byte) (*ReviewSlicesArtifact, error) {
	var artifact ReviewSlicesArtifact
	if err := json.Unmarshal(data, &artifact); err != nil {
		return nil, err
	}
	if artifact.SchemaVersion != SchemaVersionReviewSlices {
		return nil, fmt.Errorf("unsupported security slices schemaVersion %d", artifact.SchemaVersion)
	}
	for _, file := range artifact.ChangedFiles {
		if !SafeRepoPath(file) {
			return nil, fmt.Errorf("changed file path %q is not repo-relative and safe", file)
		}
	}
	for _, lineRange := range artifact.ChangedLineRanges {
		if !validChangedLineRange(lineRange) {
			return nil, fmt.Errorf("changed line range for %q is invalid", lineRange.Path)
		}
	}
	for i := range artifact.Slices {
		if err := validateReviewSliceContract(artifact.Slices[i]); err != nil {
			return nil, fmt.Errorf("slice %d: %w", i, err)
		}
	}
	return &artifact, nil
}

func ParseReviewContextManifest(data []byte) (*ReviewContextManifest, error) {
	var manifest ReviewContextManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if manifest.SchemaVersion != SchemaVersionReviewContext {
		return nil, fmt.Errorf("unsupported review context schemaVersion %d", manifest.SchemaVersion)
	}
	if strings.TrimSpace(manifest.SliceID) == "" {
		return nil, fmt.Errorf("sliceId is required")
	}
	for _, file := range manifest.ChangedFiles {
		if !SafeRepoPath(file) {
			return nil, fmt.Errorf("changed file path %q is not repo-relative and safe", file)
		}
	}
	for _, lineRange := range manifest.ChangedLineRanges {
		if !validChangedLineRange(lineRange) {
			return nil, fmt.Errorf("changed line range for %q is invalid", lineRange.Path)
		}
	}
	for _, file := range manifest.IncludedFiles {
		if !SafeRepoPath(file.Path) {
			return nil, fmt.Errorf("included file path %q is not repo-relative and safe", file.Path)
		}
		for _, lineRange := range file.IncludedLineRanges {
			if lineRange.StartLine <= 0 || lineRange.EndLine < lineRange.StartLine {
				return nil, fmt.Errorf("included file %q has invalid line range", file.Path)
			}
		}
	}
	if len(manifest.ReferenceFiles) > MaxReviewContextReferenceFiles {
		return nil, fmt.Errorf("review context lists more than %d reference files", MaxReviewContextReferenceFiles)
	}
	for _, file := range manifest.ReferenceFiles {
		if !SafeRepoPath(file.Path) {
			return nil, fmt.Errorf("reference file path %q is not repo-relative and safe", file.Path)
		}
		if file.Lines <= 0 {
			return nil, fmt.Errorf("reference file %q has no lines", file.Path)
		}
	}
	return &manifest, nil
}

func validateReviewSliceContract(slice store.ReviewSlice) error {
	if slice.SchemaVersion != 0 && slice.SchemaVersion != SchemaVersionReviewSlices {
		return fmt.Errorf("unsupported schemaVersion %d", slice.SchemaVersion)
	}
	if strings.TrimSpace(slice.ID) == "" {
		return fmt.Errorf("id is required")
	}
	if strings.TrimSpace(slice.RepositoryScan) == "" {
		return fmt.Errorf("repositoryScan is required")
	}
	if strings.TrimSpace(slice.Source) == "" {
		return fmt.Errorf("source is required")
	}
	if strings.TrimSpace(slice.Title) == "" {
		return fmt.Errorf("title is required")
	}
	for _, file := range append(append([]store.ReviewSliceFile{}, slice.OwnedFiles...), slice.ContextFiles...) {
		if !SafeRepoPath(file.Path) {
			return fmt.Errorf("path %q is not repo-relative and safe", file.Path)
		}
	}
	for _, test := range slice.Tests {
		if test.Path != "" && !SafeRepoPath(test.Path) {
			return fmt.Errorf("test path %q is not repo-relative and safe", test.Path)
		}
	}
	for _, file := range slice.ChangedFiles {
		if !SafeRepoPath(file) {
			return fmt.Errorf("changed file path %q is not repo-relative and safe", file)
		}
	}
	for _, lineRange := range slice.ChangedLineRanges {
		if !validChangedLineRange(lineRange) {
			return fmt.Errorf("changed line range for %q is invalid", lineRange.Path)
		}
	}
	return nil
}

func validChangedLineRange(lineRange ChangedLineRange) bool {
	return SafeRepoPath(lineRange.Path) && lineRange.StartLine > 0 && lineRange.EndLine >= lineRange.StartLine
}

func SafeRepoPath(p string) bool {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" || strings.HasPrefix(p, "/") {
		return false
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return false
	}
	return cleaned == p
}

func FindingV2Fingerprint(namespace, repositoryScan, repoURL, branch, subPath, sliceID string, finding FindingsV2Finding) string {
	refs := make([]findingV2FingerprintEvidenceRef, 0, len(finding.Evidence))
	seenRefs := map[string]struct{}{}
	for _, ref := range finding.Evidence {
		canonicalRef := findingV2FingerprintEvidenceRef{
			Path:      strings.TrimSpace(strings.ReplaceAll(ref.Path, "\\", "/")),
			StartLine: ref.StartLine,
			EndLine:   ref.EndLine,
			Symbol:    canonicalFingerprintSymbol(ref.Symbol),
		}
		key := canonicalEvidenceKey(canonicalRef)
		if _, ok := seenRefs[key]; ok {
			continue
		}
		seenRefs[key] = struct{}{}
		refs = append(refs, canonicalRef)
	}
	sort.Slice(refs, func(i, j int) bool {
		left := canonicalEvidenceKey(refs[i])
		right := canonicalEvidenceKey(refs[j])
		return left < right
	})

	payload := struct {
		Version        int                               `json:"version"`
		Namespace      string                            `json:"namespace"`
		RepositoryScan string                            `json:"repositoryScan"`
		RepoURL        string                            `json:"repoURL"`
		Branch         string                            `json:"branch"`
		SubPath        string                            `json:"subPath"`
		SliceID        string                            `json:"sliceID"`
		Category       string                            `json:"category"`
		Title          string                            `json:"title"`
		Evidence       []findingV2FingerprintEvidenceRef `json:"evidence"`
	}{
		Version:        2,
		Namespace:      strings.TrimSpace(namespace),
		RepositoryScan: strings.TrimSpace(repositoryScan),
		RepoURL:        strings.TrimSpace(repoURL),
		Branch:         strings.TrimSpace(branch),
		SubPath:        strings.Trim(strings.TrimSpace(subPath), "/"),
		SliceID:        strings.TrimSpace(sliceID),
		Category:       strings.ToLower(strings.TrimSpace(finding.Category)),
		Title:          normalizeFingerprintText(finding.Title),
		Evidence:       refs,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "v2:" + hex.EncodeToString(sum[:])
}

func FindingV2TargetKey(repoURL, branch, subPath string) string {
	payload := struct {
		Version int    `json:"version"`
		RepoURL string `json:"repoURL"`
		Branch  string `json:"branch"`
		SubPath string `json:"subPath"`
	}{
		Version: 1,
		RepoURL: CanonicalRepositoryCloneURL(repoURL),
		Branch:  strings.TrimSpace(branch),
		SubPath: strings.Trim(strings.TrimSpace(subPath), "/"),
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "v1:" + hex.EncodeToString(sum[:])
}

type findingV2FingerprintEvidenceRef struct {
	Path      string  `json:"path"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Symbol    *string `json:"symbol,omitempty"`
}

func canonicalEvidenceKey(ref findingV2FingerprintEvidenceRef) string {
	symbol := ""
	if ref.Symbol != nil {
		symbol = strings.TrimSpace(*ref.Symbol)
	}
	return fmt.Sprintf("%s:%d:%d:%s", ref.Path, ref.StartLine, ref.EndLine, symbol)
}

func canonicalFingerprintSymbol(value *string) *string {
	if value == nil {
		return nil
	}
	symbol := strings.TrimSpace(*value)
	if symbol == "" {
		return nil
	}
	return &symbol
}

func normalizeFingerprintText(value string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(value)))
	return strings.Join(fields, " ")
}

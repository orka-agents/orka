package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/security"
)

const (
	repositoryMonitorReviewContextSchemaVersion    = "orka.prReview.context.v1"
	repositoryMonitorReviewContextMaxFiles         = 100
	repositoryMonitorReviewContextMaxFileEntries   = 2000
	repositoryMonitorReviewContextMaxBytes         = 700 << 10
	repositoryMonitorReviewContextMaxPatchBytes    = 64 << 10
	repositoryMonitorReviewDeltaMaxBytes           = 192 << 10
	repositoryMonitorReviewPrefixReserveBytes      = 66 << 10
	repositoryMonitorReviewContextMaxPathBytes     = 512
	repositoryMonitorReviewContextMaxStatusBytes   = 32
	repositoryMonitorReviewContextPatchTruncated   = "truncated"
	repositoryMonitorReviewContextStatusRemoved    = "removed"
	repositoryMonitorReviewContextStatusRenamed    = "renamed"
	repositoryMonitorReviewContextStatusModified   = "modified"
	repositoryMonitorReviewContextStatusChanged    = "changed"
	repositoryMonitorReviewContextStatusAdded      = "added"
	repositoryMonitorReviewContextStatusCopied     = "copied"
	repositoryMonitorReviewContextPatchUnavailable = "unavailable"
	repositoryMonitorReviewContextPatchCapped      = "capped"
	repositoryMonitorReviewContextPatchIncremental = "incremental"
	repositoryMonitorReviewContextBeginMarker      = "--- BEGIN orka.prReview.context.v1 ---"
	repositoryMonitorReviewContextEndMarker        = "--- END orka.prReview.context.v1 ---"
	repositoryMonitorReviewDeltaBeginMarker        = "--- BEGIN orka.prReview.followUpDelta ---"
	repositoryMonitorReviewDeltaEndMarker          = "--- END orka.prReview.followUpDelta ---"

	repositoryMonitorReviewContextErrorGitHubStatus   = "github_api_status_"
	repositoryMonitorReviewContextErrorTimeout        = "timeout"
	repositoryMonitorReviewContextErrorNetwork        = "network_error"
	repositoryMonitorReviewContextErrorInvalidPayload = "invalid_response"
	repositoryMonitorReviewContextErrorRequestFailed  = "request_failed"

	repositoryMonitorReviewContextArrayItemPrefix = "    "
	repositoryMonitorReviewContextIndent          = "  "
)

type repositoryMonitorReviewContextFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previousPath,omitempty"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Patch        string `json:"patch,omitempty"`
	PatchOmitted string `json:"patchOmitted,omitempty"`
	PatchSHA256  string `json:"patchSHA256,omitempty"`
}

type repositoryMonitorReviewContextTruncation struct {
	Files bool `json:"files"`
	Bytes bool `json:"bytes"`
}

type repositoryMonitorReviewContextThread struct {
	ThreadID string `json:"threadId"`
	Author   string `json:"author"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Body     string `json:"body"`
	URL      string `json:"url,omitempty"`
}

type repositoryMonitorReviewContext struct {
	SchemaVersion      string                                   `json:"schemaVersion"`
	Repo               string                                   `json:"repo"`
	PRNumber           int64                                    `json:"prNumber"`
	BaseSHA            string                                   `json:"baseSHA"`
	HeadSHA            string                                   `json:"headSHA"`
	MergeBaseSHA       string                                   `json:"mergeBaseSHA,omitempty"`
	ChangedFileCount   int                                      `json:"changedFileCount"`
	Files              []repositoryMonitorReviewContextFile     `json:"files"`
	ExistingThreads    []repositoryMonitorReviewContextThread   `json:"existingThreads,omitempty"`
	Truncated          repositoryMonitorReviewContextTruncation `json:"truncated"`
	ContextUnavailable string                                   `json:"contextUnavailable,omitempty"`
	RawPatches         bool                                     `json:"rawPatches,omitempty"`
}

type repositoryMonitorReviewContextDriftError struct {
	Number int64
	Field  string
	Want   string
	Got    string
}

func (e *repositoryMonitorReviewContextDriftError) Error() string {
	return fmt.Sprintf("pull request #%d %s changed during review context assembly: want %q, got %q", e.Number, e.Field, e.Want, e.Got)
}

func newRepositoryMonitorReviewContext(owner, repository string, pr repositoryMonitorPullRequest) repositoryMonitorReviewContext {
	return repositoryMonitorReviewContext{
		SchemaVersion: repositoryMonitorReviewContextSchemaVersion,
		Repo:          owner + "/" + repository,
		PRNumber:      pr.Number,
		BaseSHA:       pr.BaseSHA,
		HeadSHA:       pr.HeadSHA,
		Files:         []repositoryMonitorReviewContextFile{},
	}
}

type repositoryMonitorReviewSource struct {
	files        []repositoryMonitorPullRequestFileResponse
	threads      []repositoryMonitorReviewContextThread
	mergeBaseSHA string
	total        int
	unavailable  string
}

func (r *RepositoryMonitorReconciler) buildRepositoryMonitorReviewContext(ctx context.Context, owner, repository, token string, pr repositoryMonitorPullRequest) (repositoryMonitorReviewContext, error) {
	source, err := r.fetchRepositoryMonitorReviewSource(ctx, owner, repository, token, pr)
	if err != nil {
		return repositoryMonitorReviewContext{}, err
	}
	return source.render(owner, repository, pr, false), nil
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorReviewSource(ctx context.Context, owner, repository, token string, pr repositoryMonitorPullRequest) (repositoryMonitorReviewSource, error) {
	var source repositoryMonitorReviewSource
	logger := log.FromContext(ctx).WithName("repositorymonitor")
	comparison, filesErr := r.listRepositoryMonitorCompareFiles(ctx, owner, repository, token, pr.BaseSHA, pr.HeadSHA)
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, pr.Number)
	if err != nil {
		source.unavailable = repositoryMonitorReviewContextErrorClass(err)
		logger.Info("pull request review context unavailable", "pr", pr.Number, "operation", "refetch_pull_request", "errorClass", source.unavailable)
		return source, nil
	}
	if driftErr := repositoryMonitorReviewContextDrift(pr, *current); driftErr != nil {
		return source, driftErr
	}
	if filesErr != nil {
		source.unavailable = repositoryMonitorReviewContextErrorClass(filesErr)
		logger.Info("pull request review context unavailable", "pr", pr.Number, "operation", "list_files", "errorClass", source.unavailable)
		return source, nil
	}
	source.files = comparison.Files
	source.mergeBaseSHA = strings.TrimSpace(comparison.MergeBase.SHA)
	source.total = current.ChangedFiles
	return source, nil
}

func (s repositoryMonitorReviewSource) render(owner, repository string, pr repositoryMonitorPullRequest, legacyTrimPaths bool) repositoryMonitorReviewContext {
	current := newRepositoryMonitorReviewContext(owner, repository, pr)
	if s.unavailable != "" {
		current.ContextUnavailable = s.unavailable
	} else {
		current = current.withFiles(s.files, repositoryMonitorReviewContextMaxBytes, legacyTrimPaths)
		current.MergeBaseSHA = s.mergeBaseSHA
		current = repositoryMonitorReviewContextBindChangedFileCount(current, len(s.files), s.total)
	}
	if len(s.threads) == 0 {
		return current
	}
	current.ExistingThreads = slices.Clone(s.threads)
	for i, thread := range current.ExistingThreads {
		path := thread.Path
		if legacyTrimPaths {
			path = strings.TrimSpace(path)
		}
		current.ExistingThreads[i].Path = sanitizeRepositoryMonitorReviewPath(path, 256)
	}
	return repositoryMonitorReviewContextWithin(current, repositoryMonitorReviewContextMaxBytes)
}

func repositoryMonitorReviewContextBindChangedFileCount(reviewContext repositoryMonitorReviewContext, listed, total int) repositoryMonitorReviewContext {
	switch {
	case total > listed:
		reviewContext.ChangedFileCount = total
		reviewContext.Truncated.Files = true
	case total <= 0 && listed >= repositoryMonitorGitHubCompareMaxFiles:
		reviewContext.Truncated.Files = true
	}
	return reviewContext
}

func repositoryMonitorReviewContextDrift(expected, current repositoryMonitorPullRequest) error {
	checks := []struct {
		field     string
		want, got string
	}{
		{field: "head SHA", want: expected.HeadSHA, got: current.HeadSHA},
		{field: "base SHA", want: expected.BaseSHA, got: current.BaseSHA},
		{field: "head repository", want: expected.HeadRepo, got: current.HeadRepo},
	}
	for _, check := range checks {
		if strings.TrimSpace(check.want) != strings.TrimSpace(check.got) {
			return &repositoryMonitorReviewContextDriftError{Number: expected.Number, Field: check.field, Want: check.want, Got: check.got}
		}
	}
	return nil
}

func repositoryMonitorReviewContextErrorClass(err error) string {
	var apiErr *repositoryMonitorGitHubAPIError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &apiErr):
		return fmt.Sprintf("%s%d", repositoryMonitorReviewContextErrorGitHubStatus, apiErr.StatusCode)
	case errors.Is(err, context.DeadlineExceeded):
		return repositoryMonitorReviewContextErrorTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return repositoryMonitorReviewContextErrorTimeout
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return repositoryMonitorReviewContextErrorNetwork
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return repositoryMonitorReviewContextErrorInvalidPayload
	}
	return repositoryMonitorReviewContextErrorRequestFailed
}

func repositoryMonitorReviewContextFromFiles(owner, repository string, pr repositoryMonitorPullRequest, files []repositoryMonitorPullRequestFileResponse) repositoryMonitorReviewContext {
	return repositoryMonitorReviewContextFromFilesWithin(owner, repository, pr, files, repositoryMonitorReviewContextMaxBytes)
}

func repositoryMonitorReviewContextFromFilesWithin(owner, repository string, pr repositoryMonitorPullRequest, files []repositoryMonitorPullRequestFileResponse, maxBytes int) repositoryMonitorReviewContext {
	return newRepositoryMonitorReviewContext(owner, repository, pr).withFiles(files, maxBytes, false)
}

func (reviewContext repositoryMonitorReviewContext) withFiles(files []repositoryMonitorPullRequestFileResponse, maxBytes int, legacyTrimPaths bool) repositoryMonitorReviewContext {
	reviewContext.ChangedFileCount = len(files)
	reviewContext.RawPatches = true
	if len(files) > repositoryMonitorReviewContextMaxFileEntries {
		files = files[:repositoryMonitorReviewContextMaxFileEntries]
		reviewContext.Truncated.Files = true
	}

	entries := make([]repositoryMonitorReviewContextFile, 0, len(files))
	patches := make([]repositoryMonitorReviewContextFile, 0, min(len(files), repositoryMonitorReviewContextMaxFiles))
	used := repositoryMonitorReviewContextEncodedSize(reviewContext)
	for i, file := range files {
		entry := repositoryMonitorReviewContextFileIdentity(file, legacyTrimPaths)
		patch := repositoryMonitorReviewContextSanitize(file.Patch)
		if entry.Path != file.Filename || entry.PreviousPath != file.PreviousFilename || repositoryMonitorReviewContextDeletedLinesAltered(file.Patch, patch) {
			reviewContext.Truncated.Files = true
		}
		if patch != file.Patch {
			reviewContext.RawPatches = false
		}
		withPatch := repositoryMonitorReviewContextWithPatch(entry, patch, i >= repositoryMonitorReviewContextMaxFiles)
		identity := repositoryMonitorReviewContextDropPatch(withPatch)
		entrySize := repositoryMonitorReviewContextEntrySize(identity, len(entries))
		if used+entrySize > maxBytes {
			reviewContext.Truncated.Files = true
			reviewContext.Truncated.Bytes = true
			break
		}
		if i < repositoryMonitorReviewContextMaxFiles {
			patches = append(patches, withPatch)
		}
		entries = append(entries, identity)
		used += entrySize
	}
	for i, withPatch := range patches {
		if withPatch.Patch == "" {
			continue
		}
		delta := repositoryMonitorReviewContextEntrySize(withPatch, i) - repositoryMonitorReviewContextEntrySize(entries[i], i)
		if used+delta > maxBytes {
			reviewContext.Truncated.Bytes = true
			break
		}
		entries[i] = withPatch
		used += delta
	}
	reviewContext.Files = entries
	return repositoryMonitorReviewContextWithin(reviewContext, maxBytes)
}

func repositoryMonitorReviewContextWithin(reviewContext repositoryMonitorReviewContext, maxBytes int) repositoryMonitorReviewContext {
	reviewContext = repositoryMonitorReviewContextTrimToBudget(reviewContext, maxBytes)
	return repositoryMonitorReviewContextMarkUnreviewableOmissions(reviewContext)
}

func repositoryMonitorReviewContextMarkUnreviewableOmissions(reviewContext repositoryMonitorReviewContext) repositoryMonitorReviewContext {
	for _, file := range reviewContext.Files {
		if file.PatchOmitted == "" {
			if file.Patch != "" && !patchMatchesLineCounts(file.Patch, file.Additions, file.Deletions) {
				reviewContext.Truncated.Files = true
				return reviewContext
			}
			continue
		}
		if file.PatchOmitted == repositoryMonitorReviewContextPatchIncremental {
			continue
		}
		if (file.Status == repositoryMonitorReviewContextStatusAdded || file.Status == repositoryMonitorReviewContextStatusCopied) && file.Deletions == 0 {
			continue
		}
		reviewContext.Truncated.Files = true
		return reviewContext
	}
	return reviewContext
}

func repositoryMonitorReviewContextTrimToBudget(reviewContext repositoryMonitorReviewContext, maxBytes int) repositoryMonitorReviewContext {
	for repositoryMonitorReviewContextEncodedSize(reviewContext) > maxBytes && len(reviewContext.ExistingThreads) > 0 {
		reviewContext.ExistingThreads = reviewContext.ExistingThreads[:len(reviewContext.ExistingThreads)-1]
	}
	for repositoryMonitorReviewContextEncodedSize(reviewContext) > maxBytes && len(reviewContext.Files) > 0 {
		reviewContext.Truncated.Bytes = true
		if i := repositoryMonitorReviewContextLastPatchIndex(reviewContext.Files); i >= 0 {
			reviewContext.Files[i] = repositoryMonitorReviewContextDropPatch(reviewContext.Files[i])
			continue
		}
		reviewContext.Files = reviewContext.Files[:len(reviewContext.Files)-1]
		reviewContext.Truncated.Files = true
	}
	return reviewContext
}

func repositoryMonitorReviewContextLastPatchIndex(files []repositoryMonitorReviewContextFile) int {
	for i, file := range slices.Backward(files) {
		if file.Patch != "" {
			return i
		}
	}
	return -1
}

func repositoryMonitorReviewContextFileIdentity(file repositoryMonitorPullRequestFileResponse, legacyTrimPaths bool) repositoryMonitorReviewContextFile {
	return repositoryMonitorReviewContextFile{
		Path:         repositoryMonitorReviewContextBoundedField(file.Filename, repositoryMonitorReviewContextMaxPathBytes, legacyTrimPaths),
		PreviousPath: repositoryMonitorReviewContextBoundedField(file.PreviousFilename, repositoryMonitorReviewContextMaxPathBytes, legacyTrimPaths),
		Status:       repositoryMonitorReviewContextBoundedField(file.Status, repositoryMonitorReviewContextMaxStatusBytes, true),
		Additions:    max(file.Additions, 0),
		Deletions:    max(file.Deletions, 0),
	}
}

func repositoryMonitorReviewContextWithPatch(entry repositoryMonitorReviewContextFile, patch string, capped bool) repositoryMonitorReviewContextFile {
	if capped {
		entry.PatchOmitted = repositoryMonitorReviewContextPatchCapped
		return entry
	}
	if patch == "" {
		entry.PatchOmitted = repositoryMonitorReviewContextPatchUnavailable
		return entry
	}
	entry.Patch, entry.PatchOmitted = repositoryMonitorReviewContextTruncatePatch(patch, repositoryMonitorReviewContextMaxPatchBytes)
	return entry
}

func repositoryMonitorReviewContextDropPatch(entry repositoryMonitorReviewContextFile) repositoryMonitorReviewContextFile {
	if entry.Patch == "" {
		return entry
	}
	entry.Patch = ""
	entry.PatchOmitted = repositoryMonitorReviewContextPatchTruncated
	return entry
}

func repositoryMonitorReviewContextTruncatePatch(patch string, maxEncodedBytes int) (string, string) {
	if repositoryMonitorReviewContextEncodedStringSize(patch) <= maxEncodedBytes {
		return patch, ""
	}
	candidate := patch
	if len(candidate) > maxEncodedBytes {
		candidate = candidate[:maxEncodedBytes]
	}
	for {
		cut := strings.LastIndexByte(candidate, '\n')
		if cut < 0 {
			return "", repositoryMonitorReviewContextPatchTruncated
		}
		candidate = candidate[:cut]
		if repositoryMonitorReviewContextEncodedStringSize(candidate) <= maxEncodedBytes {
			return strings.Clone(candidate), repositoryMonitorReviewContextPatchTruncated
		}
	}
}

func repositoryMonitorReviewContextBoundedField(value string, maxBytes int, trim bool) string {
	shadow := strings.NewReplacer("\n", "", "\t", "").Replace(value)
	if sanitizedShadow := repositoryMonitorReviewContextSanitize(shadow); shadow == value || sanitizedShadow != shadow {
		value = sanitizedShadow
	} else {
		value = repositoryMonitorReviewContextSanitize(value)
	}
	if trim {
		value = strings.TrimSpace(value)
	}
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\n", " "), "\t", " ")
	if repositoryMonitorSensitiveAfterWhitespaceFolding(value) {
		value = repositoryMonitorEvidenceRedactedLine
	}
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func repositoryMonitorReviewContextDeletedLinesAltered(patch, cleaned string) bool {
	if patch == cleaned {
		return false
	}
	if !strings.HasPrefix(patch, "-") && !strings.Contains(patch, "\n-") {
		return false
	}
	original := strings.Split(patch, "\n")
	sanitized := strings.Split(cleaned, "\n")
	if len(original) != len(sanitized) {
		return true
	}
	for i, line := range original {
		if strings.HasPrefix(line, "-") && line != sanitized[i] {
			return true
		}
	}
	return false
}

var repositoryMonitorPatchHunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@(?: .*)?$`)

func repositoryMonitorPatchRangeCount(count string) int {
	if count == "" {
		return 1
	}
	value, err := strconv.Atoi(count)
	if err != nil {
		return -1
	}
	return value
}

func patchMatchesLineCounts(patch string, additions, deletions int) bool {
	if strings.HasPrefix(patch, "--- ") {
		_, rest, _ := strings.Cut(patch, "\n")
		if !strings.HasPrefix(rest, "+++ ") {
			return false
		}
		_, patch, _ = strings.Cut(rest, "\n")
	}
	adds, dels, oldLeft, newLeft := 0, 0, 0, 0
	inHunk, afterBodyLine := false, false
	for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
		if strings.HasPrefix(line, "@@") {
			header := repositoryMonitorPatchHunkHeader.FindStringSubmatch(line)
			if header == nil || oldLeft != 0 || newLeft != 0 {
				return false
			}
			oldLeft, newLeft = repositoryMonitorPatchRangeCount(header[1]), repositoryMonitorPatchRangeCount(header[2])
			if oldLeft < 0 || newLeft < 0 || (oldLeft == 0 && newLeft == 0) {
				return false
			}
			inHunk, afterBodyLine = true, false
			continue
		}
		if !inHunk || len(line) == 0 {
			return false
		}
		if line == `\ No newline at end of file` && afterBodyLine {
			afterBodyLine = false
			continue
		}
		switch line[0] {
		case '+':
			adds++
			newLeft--
		case '-':
			dels++
			oldLeft--
		case ' ':
			oldLeft--
			newLeft--
		default:
			return false
		}
		if oldLeft < 0 || newLeft < 0 {
			return false
		}
		afterBodyLine = true
	}
	return inHunk && oldLeft == 0 && newLeft == 0 && adds == additions && dels == deletions
}

const repositoryMonitorReviewContextSecretWindowLines = 8

func repositoryMonitorReviewContextSanitize(value string) string {
	stripped := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(value, ""))
	lines := strings.Split(stripped, "\n")
	prefixes := make([]string, len(lines))
	shadows := make([]string, len(lines))
	withheld := make([]bool, len(lines))
	for i, line := range lines {
		if len(line) > 0 && (line[0] == '+' || line[0] == '-' || line[0] == ' ') {
			prefixes[i] = line[:1]
		}
		shadows[i] = strings.ReplaceAll(line[len(prefixes[i]):], "\t", "")
	}
	for i, line := range lines {
		shadow := shadows[i]
		if redacted := redact.SensitiveText(shadow); redacted != shadow {
			if strings.ContainsRune(line, '\t') {
				lines[i] = prefixes[i] + redacted
			} else {
				lines[i] = redact.SensitiveText(line)
			}
			continue
		}
		if security.LooksLikeSecret(shadow) {
			lines[i] = prefixes[i] + "[REDACTED]"
			withheld[i] = true
			continue
		}
		lines[i] = redact.SensitiveText(line)
	}
	for i := range lines {
		if withheld[i] || !repositoryMonitorReviewContextLineMayContinue(shadows[i]) {
			continue
		}
		var window strings.Builder
		window.WriteString(shadows[i])
		for j := i + 1; j < len(lines) && j < i+repositoryMonitorReviewContextSecretWindowLines; j++ {
			if withheld[j] {
				break
			}
			window.WriteString("\n" + shadows[j])
			if !security.LooksLikeSecret(window.String()) {
				continue
			}
			for k := i; k <= j; k++ {
				lines[k] = prefixes[k] + "[REDACTED]"
				withheld[k] = true
			}
			break
		}
	}
	return redact.SensitiveText(strings.Join(lines, "\n"))
}

func repositoryMonitorReviewContextLineMayContinue(shadow string) bool {
	trimmed := strings.TrimRight(shadow, " ")
	if trimmed == "" || !strings.ContainsAny(trimmed, ":=") {
		return false
	}
	if strings.HasSuffix(trimmed, "\\") || strings.HasSuffix(trimmed, ":") || strings.HasSuffix(trimmed, "=") {
		return true
	}
	for _, indicator := range []string{"|", ">", "|-", ">-", "|+", ">+"} {
		if strings.HasSuffix(trimmed, ": "+indicator) || strings.HasSuffix(trimmed, ":"+indicator) {
			return true
		}
	}
	return strings.Count(trimmed, "\"")%2 == 1 || strings.Count(trimmed, "'")%2 == 1
}

func repositoryMonitorReviewContextEncodedSize(reviewContext repositoryMonitorReviewContext) int {
	encoded, err := json.MarshalIndent(reviewContext, "", repositoryMonitorReviewContextIndent)
	if err != nil {
		return repositoryMonitorReviewContextMaxBytes + 1
	}
	return len(encoded)
}

func repositoryMonitorReviewContextEncodedStringSize(value string) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return len(value) + 2
	}
	return len(encoded)
}

func repositoryMonitorReviewContextEntrySize(entry repositoryMonitorReviewContextFile, existingEntries int) int {
	encoded, err := json.MarshalIndent(entry, repositoryMonitorReviewContextArrayItemPrefix, repositoryMonitorReviewContextIndent)
	if err != nil {
		return repositoryMonitorReviewContextMaxBytes + 1
	}
	overhead := len(",\n") + len(repositoryMonitorReviewContextArrayItemPrefix)
	if existingEntries == 0 {
		overhead = len("\n") + len(repositoryMonitorReviewContextArrayItemPrefix) + len("\n") + len(repositoryMonitorReviewContextIndent)
	}
	return len(encoded) + overhead
}

func renderRepositoryMonitorReviewContext(reviewContext repositoryMonitorReviewContext) string {
	if reviewContext.Files == nil {
		reviewContext.Files = []repositoryMonitorReviewContextFile{}
	}
	encoded, err := json.MarshalIndent(reviewContext, "", repositoryMonitorReviewContextIndent)
	if err != nil {
		fallback := newRepositoryMonitorReviewContext("", "", repositoryMonitorPullRequest{})
		fallback.Repo = reviewContext.Repo
		fallback.PRNumber = reviewContext.PRNumber
		fallback.BaseSHA = reviewContext.BaseSHA
		fallback.HeadSHA = reviewContext.HeadSHA
		fallback.ContextUnavailable = repositoryMonitorReviewContextErrorInvalidPayload
		encoded, _ = json.MarshalIndent(fallback, "", repositoryMonitorReviewContextIndent)
	}
	return repositoryMonitorReviewContextBeginMarker + "\n" + string(encoded) + "\n" + repositoryMonitorReviewContextEndMarker
}

func renderRepositoryMonitorReviewDelta(delta repositoryMonitorReviewContext) string {
	rendered := renderRepositoryMonitorReviewContext(delta)
	rendered = strings.TrimPrefix(rendered, repositoryMonitorReviewContextBeginMarker)
	rendered = strings.TrimSuffix(rendered, repositoryMonitorReviewContextEndMarker)
	return repositoryMonitorReviewDeltaBeginMarker + rendered + repositoryMonitorReviewDeltaEndMarker
}

func repositoryMonitorReviewPromptDelta(prompt string) (repositoryMonitorReviewContext, bool) {
	beginLine := "\n" + repositoryMonitorReviewDeltaBeginMarker + "\n"
	endLine := "\n" + repositoryMonitorReviewDeltaEndMarker
	_, block, found := strings.Cut(prompt, beginLine)
	if !found {
		return repositoryMonitorReviewContext{}, false
	}
	block, _, found = strings.Cut(block, endLine)
	if !found {
		return repositoryMonitorReviewContext{}, false
	}
	var parsed repositoryMonitorReviewContext
	if err := json.Unmarshal([]byte(block), &parsed); err != nil {
		return repositoryMonitorReviewContext{}, false
	}
	return parsed, true
}

func repositoryMonitorReviewPromptContextBounds(prompt string) (int, int, bool) {
	beginLine := "\n" + repositoryMonitorReviewContextBeginMarker + "\n"
	endLine := "\n" + repositoryMonitorReviewContextEndMarker
	start := strings.Index(prompt, beginLine)
	if start < 0 {
		return 0, 0, false
	}
	start++
	end := strings.LastIndex(prompt, endLine)
	if end < start {
		return 0, 0, false
	}
	return start, end + len(endLine), true
}

func repositoryMonitorReviewPromptContext(prompt string) (repositoryMonitorReviewContext, bool) {
	start, end, found := repositoryMonitorReviewPromptContextBounds(prompt)
	if !found {
		return repositoryMonitorReviewContext{}, false
	}
	block := prompt[start:end]
	block = strings.TrimPrefix(block, repositoryMonitorReviewContextBeginMarker+"\n")
	block = strings.TrimSuffix(block, "\n"+repositoryMonitorReviewContextEndMarker)
	var parsed repositoryMonitorReviewContext
	if err := json.Unmarshal([]byte(block), &parsed); err != nil {
		return repositoryMonitorReviewContext{}, false
	}
	return parsed, true
}

func repositoryMonitorReviewContextIsUnavailableEnvelope(candidate, expected repositoryMonitorReviewContext) bool {
	if candidate.SchemaVersion != expected.SchemaVersion || candidate.Repo != expected.Repo || candidate.PRNumber != expected.PRNumber ||
		candidate.BaseSHA != expected.BaseSHA || candidate.HeadSHA != expected.HeadSHA {
		return false
	}
	if candidate.ChangedFileCount != 0 || len(candidate.Files) != 0 || candidate.Truncated.Files || candidate.Truncated.Bytes {
		return false
	}
	return repositoryMonitorReviewContextErrorClassWellFormed(candidate.ContextUnavailable)
}

func repositoryMonitorReviewContextErrorClassWellFormed(class string) bool {
	switch class {
	case repositoryMonitorReviewContextErrorTimeout, repositoryMonitorReviewContextErrorNetwork, repositoryMonitorReviewContextErrorInvalidPayload, repositoryMonitorReviewContextErrorRequestFailed:
		return true
	}
	status, ok := strings.CutPrefix(class, repositoryMonitorReviewContextErrorGitHubStatus)
	if !ok || len(status) != 3 {
		return false
	}
	for _, r := range status {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func repositoryMonitorReviewVerdictGateReason(prompt, verdict string) string {
	if strings.TrimSpace(verdict) != repositoryMonitorReviewVerdictPassed {
		return ""
	}
	return repositoryMonitorReviewContextGap(prompt)
}

func repositoryMonitorReviewPromptExistingThreadURLs(prompt string) map[string]string {
	reviewContext, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok || len(reviewContext.ExistingThreads) == 0 {
		return nil
	}
	threads := make(map[string]string, len(reviewContext.ExistingThreads))
	for _, thread := range reviewContext.ExistingThreads {
		id := strings.TrimSpace(thread.ThreadID)
		if id == "" {
			continue
		}
		threads[id] = strings.TrimSpace(thread.URL)
	}
	return threads
}

func repositoryMonitorReviewContextGap(prompt string) string {
	reviewContext, ok := repositoryMonitorReviewPromptContext(prompt)
	switch {
	case !ok:
		return "the review task carried no embedded diff context"
	case reviewContext.ContextUnavailable != "":
		return "the diff context was unavailable (" + reviewContext.ContextUnavailable + ")"
	case reviewContext.Truncated.Files:
		return "the change set was not completely represented in the diff context"
	}
	if delta, ok := repositoryMonitorReviewPromptDelta(prompt); ok && (delta.ContextUnavailable != "" || delta.Truncated.Files) {
		return "the changes since the last review were not completely represented"
	}
	return ""
}

const (
	repositoryMonitorIncrementalContextFull      = "full"
	repositoryMonitorIncrementalContextDeltaOnly = "deltaOnly"
	repositoryMonitorDeltaOnlyMaxSharePercent    = 30
)

func repositoryMonitorReviewContextChangedLines(files []repositoryMonitorReviewContextFile) int {
	total := 0
	for _, file := range files {
		total += file.Additions + file.Deletions
	}
	return total
}

func repositoryMonitorReviewDeltaOnlyApplies(monitor *corev1alpha1.RepositoryMonitor, plan repositoryMonitorReviewPlan, reviewContext, delta repositoryMonitorReviewContext) bool {
	if monitor == nil || strings.TrimSpace(monitor.Spec.Review.IncrementalContext) != repositoryMonitorIncrementalContextDeltaOnly {
		return false
	}
	if plan.Mode != repositoryMonitorReviewModeIncremental || plan.Base == nil {
		return false
	}
	if !repositoryMonitorReviewContextSupportsDelta(reviewContext, false) {
		return false
	}
	if len(delta.Files) == 0 || !repositoryMonitorReviewContextSupportsDelta(delta, false) {
		return false
	}
	if !repositoryMonitorReviewDeltaOnlyBaseCovers(plan, reviewContext, delta) {
		return false
	}
	total := repositoryMonitorReviewContextChangedLines(reviewContext.Files)
	if total == 0 {
		return false
	}
	return plan.DeltaChangedLines*100 <= total*repositoryMonitorDeltaOnlyMaxSharePercent
}

func repositoryMonitorReviewContextSupportsDelta(reviewContext repositoryMonitorReviewContext, allowIncremental bool) bool {
	if reviewContext.ContextUnavailable != "" || reviewContext.Truncated.Files || reviewContext.Truncated.Bytes {
		return false
	}
	for _, file := range reviewContext.Files {
		if file.PatchOmitted == "" && file.Patch != "" {
			continue
		}
		if !allowIncremental || file.PatchOmitted != repositoryMonitorReviewContextPatchIncremental || file.Patch != "" || len(file.PatchSHA256) != sha256.Size*2 {
			return false
		}
		if _, err := hex.DecodeString(file.PatchSHA256); err != nil {
			return false
		}
	}
	return true
}

func repositoryMonitorReviewDeltaPaths(delta repositoryMonitorReviewContext) map[string]struct{} {
	inDelta := make(map[string]struct{}, len(delta.Files)*2)
	for _, file := range delta.Files {
		inDelta[file.Path] = struct{}{}
		if file.PreviousPath != "" {
			inDelta[file.PreviousPath] = struct{}{}
		}
	}
	return inDelta
}

func repositoryMonitorReviewCanOmitPatch(file repositoryMonitorReviewContextFile, inDelta map[string]struct{}) bool {
	return file.Deletions == 0 && !repositoryMonitorPathInDelta(file.Path, file.PreviousPath, inDelta)
}

func repositoryMonitorPathInDelta(path, previous string, inDelta map[string]struct{}) bool {
	_, changed := inDelta[path]
	_, renamed := inDelta[previous]
	return changed || previous != "" && renamed
}

func repositoryMonitorReviewContextDeltaOnly(reviewContext, delta repositoryMonitorReviewContext) repositoryMonitorReviewContext {
	inDelta := repositoryMonitorReviewDeltaPaths(delta)
	files := slices.Clone(reviewContext.Files)
	for i, file := range files {
		if file.Patch == "" || file.PatchOmitted != "" || !repositoryMonitorReviewCanOmitPatch(file, inDelta) {
			continue
		}
		files[i].PatchSHA256 = repositoryMonitorReviewedFile(file).PatchSHA256
		files[i].Patch = ""
		files[i].PatchOmitted = repositoryMonitorReviewContextPatchIncremental
	}
	reviewContext.Files = files
	return reviewContext
}

type repositoryMonitorReviewedFileKey struct {
	Path         string
	PreviousPath string
	Status       string
	Additions    int
	Deletions    int
	PatchSHA256  string
}

func repositoryMonitorReviewedFile(file repositoryMonitorReviewContextFile) repositoryMonitorReviewedFileKey {
	key := repositoryMonitorReviewedFileKey{
		Path: file.Path, PreviousPath: file.PreviousPath, Status: file.Status, Additions: file.Additions, Deletions: file.Deletions,
	}
	switch {
	case file.PatchOmitted == "" && file.Patch != "":
		key.PatchSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(file.Patch)))
	case file.PatchOmitted == repositoryMonitorReviewContextPatchIncremental:
		key.PatchSHA256 = file.PatchSHA256
	}
	return key
}

func repositoryMonitorReviewBaseFiles(monitor *corev1alpha1.RepositoryMonitor, reviewContext repositoryMonitorReviewContext) []repositoryMonitorReviewedFileKey {
	if strings.TrimSpace(monitor.Spec.Review.IncrementalContext) != repositoryMonitorIncrementalContextDeltaOnly && repositoryMonitorCompleteRescan(reviewContext) {
		return repositoryMonitorReviewFileKeys(reviewContext)
	}
	return repositoryMonitorReviewContextReviewedFiles(reviewContext)
}

func repositoryMonitorReviewContextReviewedFiles(reviewContext repositoryMonitorReviewContext) []repositoryMonitorReviewedFileKey {
	if !repositoryMonitorReviewContextSupportsDelta(reviewContext, true) {
		return nil
	}
	return repositoryMonitorReviewFileKeys(reviewContext)
}

func repositoryMonitorReviewFileKeys(reviewContext repositoryMonitorReviewContext) []repositoryMonitorReviewedFileKey {
	files := make([]repositoryMonitorReviewedFileKey, 0, len(reviewContext.Files))
	for _, file := range reviewContext.Files {
		files = append(files, repositoryMonitorReviewedFile(file))
	}
	return files
}

func repositoryMonitorReviewDeltaOnlyBaseCovers(plan repositoryMonitorReviewPlan, reviewContext, delta repositoryMonitorReviewContext) bool {
	if plan.BaseSHA == "" || plan.BaseSHA != reviewContext.BaseSHA || plan.MergeBaseSHA == "" || plan.MergeBaseSHA != reviewContext.MergeBaseSHA || len(plan.BaseFiles) == 0 {
		return false
	}
	inDelta := repositoryMonitorReviewDeltaPaths(delta)
	reviewed := make(map[repositoryMonitorReviewedFileKey]struct{}, len(plan.BaseFiles))
	for _, file := range plan.BaseFiles {
		if !repositoryMonitorPathInDelta(file.Path, file.PreviousPath, inDelta) {
			reviewed[file] = struct{}{}
		}
	}
	for _, file := range reviewContext.Files {
		if repositoryMonitorPathInDelta(file.Path, file.PreviousPath, inDelta) {
			continue
		}
		key := repositoryMonitorReviewedFile(file)
		if _, ok := reviewed[key]; !ok {
			return false
		}
		delete(reviewed, key)
	}
	return len(reviewed) == 0
}

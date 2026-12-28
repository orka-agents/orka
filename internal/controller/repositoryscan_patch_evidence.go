/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/publisher"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	repositoryScanPublishedCommitMaxFiles    = 300
	repositoryScanPublishedCommitPageSize    = 100
	repositoryScanForgeCredentialKey         = defaultACPWorkspaceCredentialKey
	repositoryScanNonCanonicalTargetReason   = "repository scan publication target is not a canonical GitHub repository"
	repositoryScanArtifactStoreNotConfigured = "artifact store is not configured"
	artifactContentTypeJSON                  = "application/json"
	artifactContentTypeDiff                  = "text/x-diff"
)

func (r *RepositoryScanReconciler) verifyPatchTaskEvidence(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	findingID string,
	publication securityPatchPublicationReceipt,
) (patchVerificationResult, string, error) {
	if r.ArtifactStore == nil {
		return patchVerificationResult{}, repositoryScanArtifactStoreNotConfigured, nil
	}
	diffName, summaryName := patchArtifactNames(findingID)
	present, err := r.patchArtifactsPresent(ctx, task, diffName, summaryName)
	if err != nil {
		return patchVerificationResult{}, "", err
	}
	if present {
		verified, reason, err := r.verifyPatchTaskArtifacts(ctx, scan, task, findingID)
		if err != nil || reason != "" {
			return verified, reason, err
		}
		reason, err = r.verifyArtifactDiffMatchesPublishedCommit(ctx, scan, task, diffName, publication)
		if err != nil || reason != "" {
			return patchVerificationResult{}, reason, err
		}
		if err := r.persistSanitizedPatchArtifacts(ctx, task, diffName, summaryName, verified.summary); err != nil {
			return patchVerificationResult{}, "", err
		}
		return patchVerificationResult{diffArtifact: diffName, summaryArtifact: summaryName}, "", nil
	}

	result, validationProblem, err := r.loadAgentTaskResult(ctx, task)
	if err != nil {
		return patchVerificationResult{}, "", err
	}
	if validationProblem != "" {
		return patchVerificationResult{}, "patch artifacts are missing and the " + validationProblem, nil
	}
	summary, err := security.ParsePatchResult(result, security.PatchResultExpectation{RepositoryScan: scan.Name, FindingID: findingID})
	if err != nil {
		return patchVerificationResult{}, "patch terminal result is missing or invalid: " + err.Error(), nil
	}
	if publication.publication == nil || strings.TrimSpace(publication.publication.ExpectedCommitSHA) == "" {
		return patchVerificationResult{}, "verified patch publication commit is unavailable", nil
	}
	token, reason, err := r.repositoryScanForgeToken(ctx, scan)
	if err != nil || reason != "" {
		return patchVerificationResult{}, reason, err
	}
	targetRepo := security.CanonicalRepositoryCloneURL(scan.Spec.ForkRepo)
	if targetRepo == "" {
		targetRepo = security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL)
	}
	owner, repository, err := security.ParseGitHubRepositoryURL(targetRepo)
	if err != nil {
		return patchVerificationResult{}, repositoryScanNonCanonicalTargetReason, nil
	}
	diff, commitPaths, reason, err := r.fetchRepositoryScanPublishedDiff(ctx, owner, repository, publication.publication.ExpectedCommitSHA, token)
	if err != nil || reason != "" {
		return patchVerificationResult{}, reason, err
	}
	if _, err := repositoryMonitorPathsFromPatch(diff); err != nil {
		return patchVerificationResult{}, "published commit diff is not a canonical git diff: " + err.Error(), nil
	}
	if violations := security.CheckSecurityPatchDiffSafety(diff); len(violations) > 0 {
		return patchVerificationResult{}, security.FormatPatchSafetyFailure(violations), nil
	}
	if !sameStringSet(rootRelativePatchSummaryFiles(summary.ChangedFiles, scan), commitPaths) {
		return patchVerificationResult{}, "patch result changedFiles do not match the published commit", nil
	}
	summaryData, err := json.Marshal(summary)
	if err != nil {
		return patchVerificationResult{}, "", err
	}
	diff = repositoryMonitorReviewContextSanitize(diff)
	if err := r.ArtifactStore.SaveArtifact(ctx, store.SaveArtifactRequest{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: diffName, ContentType: artifactContentTypeDiff, Data: []byte(diff)}); err != nil {
		return patchVerificationResult{}, "", err
	}
	if err := r.ArtifactStore.SaveArtifact(ctx, store.SaveArtifactRequest{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: summaryName, ContentType: artifactContentTypeJSON, Data: summaryData}); err != nil {
		return patchVerificationResult{}, "", err
	}
	return patchVerificationResult{diffArtifact: diffName, summaryArtifact: summaryName}, "", nil
}

func (r *RepositoryScanReconciler) persistSanitizedPatchArtifacts(
	ctx context.Context,
	task *corev1alpha1.Task,
	diffName, summaryName string,
	summary *security.PatchSummaryArtifact,
) error {
	if summary == nil {
		return fmt.Errorf("validated patch summary is missing for %s", summaryName)
	}
	summaryData, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	if err := r.ArtifactStore.SaveArtifact(ctx, store.SaveArtifactRequest{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: summaryName, ContentType: artifactContentTypeJSON, Data: summaryData}); err != nil {
		return err
	}
	diffData, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: diffName})
	if err != nil {
		return err
	}
	if sanitized := repositoryMonitorReviewContextSanitize(string(diffData)); sanitized != string(diffData) {
		if err := r.ArtifactStore.SaveArtifact(ctx, store.SaveArtifactRequest{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: diffName, ContentType: artifactContentTypeDiff, Data: []byte(sanitized)}); err != nil {
			return err
		}
	}
	return nil
}

func (r *RepositoryScanReconciler) repositoryScanHTTPClient() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (r *RepositoryScanReconciler) verifyArtifactDiffMatchesPublishedCommit(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	diffName string,
	publication securityPatchPublicationReceipt,
) (string, error) {
	if publication.publication == nil || strings.TrimSpace(publication.publication.ExpectedCommitSHA) == "" {
		return "verified patch publication commit is unavailable", nil
	}
	token, reason, err := r.repositoryScanForgeToken(ctx, scan)
	if err != nil || reason != "" {
		return reason, err
	}
	targetRepo := security.CanonicalRepositoryCloneURL(scan.Spec.ForkRepo)
	if targetRepo == "" {
		targetRepo = security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL)
	}
	owner, repository, err := security.ParseGitHubRepositoryURL(targetRepo)
	if err != nil {
		return repositoryScanNonCanonicalTargetReason, nil
	}
	commitDiff, commitPaths, reason, err := r.fetchRepositoryScanPublishedDiff(ctx, owner, repository, publication.publication.ExpectedCommitSHA, token)
	if err != nil || reason != "" {
		return reason, err
	}
	diffData, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: diffName})
	if err != nil {
		return "", err
	}
	artifactPaths, err := repositoryMonitorPathsFromPatch(string(diffData))
	if err != nil {
		return "patch diff artifact is not a canonical git diff: " + err.Error(), nil
	}
	if !sameStringSet(artifactPaths, commitPaths) {
		return "patch diff artifact does not match the published commit", nil
	}
	if !samePatchHunks(string(diffData), commitDiff) &&
		!samePatchHunks(string(diffData), repositoryMonitorReviewContextSanitize(commitDiff)) {
		return "patch diff artifact content does not match the published commit", nil
	}
	if violations := security.CheckSecurityPatchDiffSafety(commitDiff); len(violations) > 0 {
		return security.FormatPatchSafetyFailure(violations), nil
	}
	return "", nil
}

var recognizedDiffMetadataPattern = regexp.MustCompile(`^(?:index [0-9a-f]+\.\.[0-9a-f]+(?: [0-7]{6})?|--- .+|\+\+\+ .+)$`)
var patchModeMetadataPattern = regexp.MustCompile(`^(?:old mode|new mode|new file mode|deleted file mode) [0-7]{6}$`)

type repositoryScanFilePatch struct {
	content string
	modes   string
}

//nolint:gocyclo // Keep the diff-block states explicit for the evidence comparison.
func patchHunksByFile(diff string) (map[string]repositoryScanFilePatch, bool) {
	const nullPath = "/dev/null"

	hunks := map[string]repositoryScanFilePatch{}
	seenPaths := map[string]struct{}{}
	var body []string
	var modes []string
	current := ""
	oldHeader := ""
	newHeader := ""
	inHunk := false
	duplicate := false
	invalidBlock := false
	flush := func() {
		if current != "" {
			wantOld := "a/" + current
			wantNew := "b/" + current
			headersValid := (oldHeader == wantOld && newHeader == wantNew) ||
				(oldHeader == nullPath && newHeader == wantNew) ||
				(oldHeader == wantOld && newHeader == nullPath)
			if !headersValid || len(body) == 0 {
				invalidBlock = true
			} else {
				hunks[current] = repositoryScanFilePatch{
					content: oldHeader + "\n" + newHeader + "\n" + strings.TrimRight(strings.Join(body, "\n"), "\n"),
					modes:   strings.Join(modes, "\n"),
				}
			}
		}
		body = nil
		modes = nil
		oldHeader = ""
		newHeader = ""
		inHunk = false
	}
	unknownPrefix := false
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			current = ""
			fields := strings.Fields(line)
			if len(fields) == 4 && strings.HasPrefix(fields[2], "a/") && strings.HasPrefix(fields[3], "b/") {
				candidate := strings.TrimPrefix(fields[3], "b/")
				if candidate != "" && fields[2] == "a/"+candidate {
					current = candidate
				} else {
					invalidBlock = true
				}
			} else {
				invalidBlock = true
			}
			if current != "" {
				if _, exists := seenPaths[current]; exists {
					duplicate = true
				}
				seenPaths[current] = struct{}{}
			}
			continue
		}
		if inHunk {
			body = append(body, line)
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			body = append(body, line)
			continue
		}
		if patchModeMetadataPattern.MatchString(line) && current != "" {
			modes = append(modes, line)
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			if oldHeader != "" || newHeader != "" {
				invalidBlock = true
			}
			oldHeader = strings.TrimPrefix(line, "--- ")
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			if oldHeader == "" || newHeader != "" {
				invalidBlock = true
			}
			newHeader = strings.TrimPrefix(line, "+++ ")
			continue
		}
		if !recognizedDiffMetadataLine(line) {
			unknownPrefix = true
		}
	}
	flush()
	return hunks, !duplicate && !unknownPrefix && !invalidBlock
}

func recognizedDiffMetadataLine(line string) bool {
	if strings.TrimSpace(line) == "" {
		return true
	}
	return recognizedDiffMetadataPattern.MatchString(line)
}

func samePatchHunks(a, b string) bool {
	hunksA, okA := patchHunksByFile(a)
	hunksB, okB := patchHunksByFile(b)
	if !okA || !okB || len(hunksA) != len(hunksB) {
		return false
	}
	for path, hunk := range hunksA {
		if other, ok := hunksB[path]; !ok || hunk != other {
			return false
		}
	}
	return true
}

func (r *RepositoryScanReconciler) patchArtifactsPresent(ctx context.Context, task *corev1alpha1.Task, names ...string) (bool, error) {
	for _, name := range names {
		if _, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: name}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

func (r *RepositoryScanReconciler) repositoryScanForgeToken(ctx context.Context, scan *corev1alpha1.RepositoryScan) (string, string, error) {
	if scan.Spec.ForgeCredentialRef == nil || strings.TrimSpace(scan.Spec.ForgeCredentialRef.Name) == "" {
		return "", "spec.forgeCredentialRef is required to verify the published patch", nil
	}
	var reader = r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return "", "forge credential client is not configured", nil
	}
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: scan.Namespace, Name: strings.TrimSpace(scan.Spec.ForgeCredentialRef.Name)}
	if err := reader.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "forge credential secret was not found", nil
		}
		return "", "", err
	}
	for _, name := range []string{repositoryScanForgeCredentialKey, "password", workerenv.GitHubToken} {
		if value := strings.TrimSpace(string(secret.Data[name])); value != "" {
			return value, "", nil
		}
	}
	return "", "forge credential secret carries no token", nil
}

type repositoryScanCommitFileResponse struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Patch            string `json:"patch"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
}

type repositoryScanCommitResponse struct {
	SHA   string                             `json:"sha"`
	Files []repositoryScanCommitFileResponse `json:"files"`
}

var errRepositoryScanPublishedCommitTransient = errors.New("published patch commit could not be read from GitHub; retrying")

func repositoryScanGitHubStatusTransient(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func (r *RepositoryScanReconciler) fetchRepositoryScanPublishedDiff(ctx context.Context, owner, repository, sha, token string) (string, []string, string, error) {
	files, reason, err := r.fetchRepositoryScanPublishedCommit(ctx, owner, repository, sha, token)
	if err != nil || reason != "" {
		return "", nil, reason, err
	}
	textDiff, paths, reason := repositoryScanDiffFromPublishedCommit(files)
	if reason != "" {
		return "", nil, reason, nil
	}
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s", baseURL, url.PathEscape(owner), url.PathEscape(repository), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, "", err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Accept", "application/vnd.github.diff")
	resp, err := r.repositoryScanHTTPClient().Do(req)
	if err != nil {
		return "", nil, "", errRepositoryScanPublishedCommitTransient
	}
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	_ = resp.Body.Close()
	if errors.Is(err, errRepositoryMonitorGitHubResponseTooLarge) {
		return "", nil, "published patch diff response exceeded the read limit", nil
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "published patch diff response could not be read", "owner", owner, "repository", repository, "sha", sha)
		return "", nil, "", errRepositoryScanPublishedCommitTransient
	}
	if repositoryScanGitHubStatusTransient(resp.StatusCode) {
		return "", nil, "", fmt.Errorf("%w (HTTP %d)", errRepositoryScanPublishedCommitTransient, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, fmt.Sprintf("published patch diff could not be read from GitHub (HTTP %d)", resp.StatusCode), nil
	}
	diff := string(body)
	actual, actualOK := patchHunksByFile(diff)
	expected, expectedOK := patchHunksByFile(textDiff)
	if !actualOK || !expectedOK || len(actual) != len(expected) {
		return "", nil, "published patch diff does not match the commit file listing", nil
	}
	for path, patch := range expected {
		if got, ok := actual[path]; !ok || got.content != patch.content {
			return "", nil, "published patch diff does not match the commit file listing", nil
		}
	}
	return diff, paths, "", nil
}

func (r *RepositoryScanReconciler) fetchRepositoryScanPublishedCommit(ctx context.Context, owner, repository, sha, token string) ([]repositoryScanCommitFileResponse, string, error) {
	if store.ValidateGitObjectID("published patch commit", sha) != nil {
		return nil, "verified patch publication commit is invalid", nil
	}
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	var files []repositoryScanCommitFileResponse
	maxPages := repositoryScanPublishedCommitMaxFiles / repositoryScanPublishedCommitPageSize
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, "published patch commit exceeds the supported file count", nil
		}
		endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s?per_page=%d&page=%d",
			baseURL, url.PathEscape(owner), url.PathEscape(repository), url.PathEscape(sha), repositoryScanPublishedCommitPageSize, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, "", err
		}
		repositoryMonitorSetGitHubHeaders(req, token)
		resp, err := r.repositoryScanHTTPClient().Do(req)
		if err != nil {
			log.FromContext(ctx).Error(err, "published patch commit request failed", "owner", owner, "repository", repository, "sha", sha)
			return nil, "", errRepositoryScanPublishedCommitTransient
		}
		body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
		_ = resp.Body.Close()
		if errors.Is(err, errRepositoryMonitorGitHubResponseTooLarge) {
			return nil, "published patch commit response exceeded the read limit", nil
		}
		if err != nil {
			log.FromContext(ctx).Error(err, "published patch commit response could not be read", "owner", owner, "repository", repository, "sha", sha)
			return nil, "", errRepositoryScanPublishedCommitTransient
		}
		if repositoryScanGitHubStatusTransient(resp.StatusCode) {
			log.FromContext(ctx).Info("published patch commit request returned a transient status", "status", resp.StatusCode, "owner", owner, "repository", repository, "sha", sha)
			return nil, "", fmt.Errorf("%w (HTTP %d)", errRepositoryScanPublishedCommitTransient, resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Sprintf("published patch commit could not be read from GitHub (HTTP %d)", resp.StatusCode), nil
		}
		var commit repositoryScanCommitResponse
		if err := json.Unmarshal(body, &commit); err != nil {
			return nil, "published patch commit response is not valid JSON", nil
		}
		if !strings.EqualFold(strings.TrimSpace(commit.SHA), sha) {
			return nil, "published patch commit response does not match the verified commit", nil
		}
		files = append(files, commit.Files...)
		if len(files) > repositoryScanPublishedCommitMaxFiles {
			return nil, "published patch commit exceeds the supported file count", nil
		}
		if !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			break
		}
	}
	if len(files) == 0 {
		return nil, "published patch commit contains no files", nil
	}
	return files, "", nil
}

func repositoryScanDiffFromPublishedCommit(files []repositoryScanCommitFileResponse) (string, []string, string) {
	var diff strings.Builder
	paths := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		path := strings.TrimSpace(file.Filename)
		if path != file.Filename {
			return "", nil, "published patch commit contains a whitespace-altered file path"
		}
		if path == "" || !security.SafeRepoPath(path) || strings.ContainsAny(path, " \"\\\t\r\n") {
			return "", nil, "published patch commit contains an unsafe file path"
		}
		if _, duplicate := seen[path]; duplicate {
			return "", nil, "published patch commit repeats a file path: " + path
		}
		seen[path] = struct{}{}
		if strings.TrimSpace(file.PreviousFilename) != "" && strings.TrimSpace(file.PreviousFilename) != path {
			return "", nil, "published patch commit renames or copies a file, which security patches do not support"
		}
		if strings.TrimSpace(file.Patch) == "" {
			return "", nil, "published patch commit contains a file without a text patch: " + path
		}
		if !patchMatchesLineCounts(file.Patch, file.Additions, file.Deletions) {
			return "", nil, "published patch commit contains an inconsistent file patch: " + path
		}
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n", path, path)
		switch strings.ToLower(strings.TrimSpace(file.Status)) {
		case "added":
			fmt.Fprintf(&diff, "--- /dev/null\n+++ b/%s\n", path)
		case "removed":
			fmt.Fprintf(&diff, "--- a/%s\n+++ /dev/null\n", path)
		case "modified", "changed", "":
			fmt.Fprintf(&diff, "--- a/%s\n+++ b/%s\n", path, path)
		default:
			return "", nil, "published patch commit contains an unsupported change: " + strings.TrimSpace(file.Status)
		}
		diff.WriteString(strings.TrimRight(file.Patch, "\n"))
		diff.WriteString("\n")
		paths = append(paths, path)
	}
	return diff.String(), paths, ""
}

const (
	repositoryScanIntentMarkerPrefix    = publisher.PullRequestMarkerPrefix + "intent.v1 key="
	repositoryScanPullRequestBodyField  = "body"
	repositoryScanPullRequestTitleField = "title"
)

func (r *RepositoryScanReconciler) loadPatchSummaryForDecoration(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	summaryArtifact string,
) *security.PatchSummaryArtifact {
	var summary *security.PatchSummaryArtifact
	owner := store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}
	if strings.TrimSpace(summaryArtifact) != "" {
		if data, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: owner, Filename: summaryArtifact}); err == nil {
			var parsed security.PatchSummaryArtifact
			if json.Unmarshal(data, &parsed) == nil {
				parsed.ControllerVerification = nil
				summary = &parsed
			}
		}
	}
	if summary != nil && scan != nil && (scan.Spec.PatchVerification != nil || scan.Spec.PoCExecution != nil) {
		if verification := r.loadControllerVerificationArtifact(ctx, task, summaryArtifact); verification != nil {
			summary.ControllerVerification = verification
		}
	}
	return summary
}

func (r *RepositoryScanReconciler) decorateSecurityPatchPullRequest(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, findingID string, prNumber int, generation int64, summaryArtifact string) {
	logger := log.FromContext(ctx).WithValues("namespace", task.Namespace, "task", task.Name, "finding", findingID, "pullRequest", prNumber)
	if prNumber <= 0 || r.SecurityStore == nil || r.ArtifactStore == nil {
		return
	}
	finding, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, findingID)
	if err != nil {
		logger.Info("skipping remediation pull request decoration", "reason", "finding unavailable")
		return
	}
	summary := r.loadPatchSummaryForDecoration(ctx, scan, task, summaryArtifact)
	token, reason, err := r.repositoryScanForgeToken(ctx, scan)
	if err != nil || reason != "" {
		logger.Info("skipping remediation pull request decoration", "reason", "forge credential unavailable")
		return
	}
	targetRepo := security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL)
	owner, repository, err := security.ParseGitHubRepositoryURL(targetRepo)
	if err != nil {
		return
	}
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", baseURL, url.PathEscape(owner), url.PathEscape(repository), prNumber)
	client := r.repositoryScanHTTPClient()
	current, ok := r.readRemediationPullRequest(ctx, client, endpoint, token, logger)
	if !ok {
		return
	}
	title, markers, ok := repositoryScanPublisherPresentation(task, generation, current)
	if !ok {
		logger.Info("skipping remediation pull request decoration", "reason", "publisher title or body is not the default")
		return
	}
	if finding != nil && strings.TrimSpace(finding.Title) != "" {
		title = security.RemediationPullRequestTitle(finding)
	}
	body := current.Body
	if task.Spec.Workspace == nil || task.Spec.Workspace.PRBody == "" {
		body = security.RemediationPullRequestBody(finding, summary) + "\n\nTask: `" + task.Namespace + "/" + task.Name + "`"
		body = (publisher.PullRequestIntent{Body: body, PublicationGeneration: generation}).Description() + "\n\n" + markers
	}
	if title == current.Title && body == current.Body {
		return
	}
	if security.LooksLikeSecret(title) || (body != current.Body && security.LooksLikeSecret(body)) {
		logger.Info("skipping remediation pull request decoration", "reason", "rendered text looks like a secret")
		return
	}
	update := map[string]string{repositoryScanPullRequestTitleField: title}
	if body != current.Body {
		update[repositoryScanPullRequestBodyField] = body
	}
	payload, err := json.Marshal(update)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		logger.Info("skipping remediation pull request decoration", "reason", "GitHub request failed")
		return
	}
	defer resp.Body.Close() //nolint:errcheck
	if _, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit); err != nil {
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Info("remediation pull request decoration rejected by GitHub", "status", resp.StatusCode)
		return
	}
	logger.Info("remediation pull request decorated with the finding")
}

func repositoryScanPublisherPresentation(task *corev1alpha1.Task, generation int64, current repositoryScanPullRequestResponse) (string, string, bool) {
	if task.Spec.Workspace != nil && task.Spec.Workspace.PRTitle != "" {
		return "", "", false
	}
	intent := withTaskPullRequestMetadata(publisher.PullRequestIntent{PublicationGeneration: generation}, task)
	legacy := publisher.PullRequestIntent{PublicationGeneration: generation}
	legacy.Title = publisher.DefaultPullRequestTitle("", generation)
	_, markers, ok := strings.Cut(current.Body, "\n\n"+repositoryScanIntentMarkerPrefix)
	if !ok {
		return "", "", false
	}
	markers = repositoryScanIntentMarkerPrefix + markers
	if !repositoryScanPublisherMarkersValid(markers) {
		return "", "", false
	}
	if (current.Title != intent.Title || current.Body != intent.Description()+"\n\n"+markers) &&
		(current.Title != legacy.Title || current.Body != legacy.Description()+"\n\n"+markers) {
		return "", "", false
	}
	return intent.Title, markers, true
}

func repositoryScanPublisherMarkersValid(markers string) bool {
	lines := strings.Split(markers, "\n\n")
	prefixes := []string{repositoryScanIntentMarkerPrefix, publisher.PullRequestMarkerPrefix + "session.v1 key="}
	if len(lines) > len(prefixes) {
		return false
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, prefixes[i]) || !strings.HasSuffix(line, " -->") {
			return false
		}
		key := strings.TrimSuffix(strings.TrimPrefix(line, prefixes[i]), " -->")
		if store.ValidateCanonicalDigest("publisher marker", key) != nil {
			return false
		}
	}
	return true
}

type repositoryScanPullRequestResponse struct {
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	Merged         bool       `json:"merged"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Base           struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type repositoryScanCompareResponse struct {
	Status string `json:"status"`
}

func repositoryScanMergedResolutionRetryable(failure *repositoryMonitorGitHubAPIError) bool {
	if failure == nil {
		return false
	}
	if failure.StatusCode == http.StatusUnauthorized || failure.StatusCode == http.StatusForbidden {
		return true
	}
	return repositoryMonitorFailedCommandRunRetryable("[" + repositoryMonitorRunFailureState(failure) + "]")
}

func (r *RepositoryScanReconciler) repositoryScanPullRequestMerged(ctx context.Context, owner, repository, token string, prNumber int, targetBranch, scanHeadCommit string) (bool, error) {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", baseURL, url.PathEscape(owner), url.PathEscape(repository), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	resp, err := r.repositoryScanHTTPClient().Do(req)
	if err != nil {
		return false, fmt.Errorf("read remediation pull request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := &repositoryMonitorGitHubAPIError{Operation: "read remediation pull request", StatusCode: resp.StatusCode, Body: string(body)}
		if repositoryScanMergedResolutionRetryable(failure) {
			return false, failure
		}
		return false, nil
	}
	var current repositoryScanPullRequestResponse
	if err := json.Unmarshal(body, &current); err != nil {
		return false, fmt.Errorf("decode remediation pull request: %w", err)
	}
	targetBranch = strings.TrimPrefix(strings.TrimSpace(targetBranch), "refs/heads/")
	baseBranch := strings.TrimPrefix(strings.TrimSpace(current.Base.Ref), "refs/heads/")
	mergeCommit := strings.TrimSpace(current.MergeCommitSHA)
	scanHeadCommit = strings.TrimSpace(scanHeadCommit)
	if targetBranch == "" || strings.HasPrefix(targetBranch, "ref:") || baseBranch != targetBranch || (!current.Merged && current.MergedAt == nil) ||
		store.ValidateGitObjectID("remediation merge commit", mergeCommit) != nil || store.ValidateGitObjectID("scan head commit", scanHeadCommit) != nil {
		return false, nil
	}
	return r.repositoryScanHeadContainsCommit(ctx, owner, repository, token, mergeCommit, scanHeadCommit)
}

func (r *RepositoryScanReconciler) repositoryScanHeadContainsCommit(ctx context.Context, owner, repository, token, commit, scanHeadCommit string) (bool, error) {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", baseURL, url.PathEscape(owner), url.PathEscape(repository), url.PathEscape(commit), url.PathEscape(scanHeadCommit))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	resp, err := r.repositoryScanHTTPClient().Do(req)
	if err != nil {
		return false, fmt.Errorf("compare remediation merge commit to scan head: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := &repositoryMonitorGitHubAPIError{Operation: "compare remediation merge commit to scan head", StatusCode: resp.StatusCode, Body: string(body)}
		if repositoryScanMergedResolutionRetryable(failure) {
			return false, failure
		}
		return false, nil
	}
	var comparison repositoryScanCompareResponse
	if err := json.Unmarshal(body, &comparison); err != nil {
		return false, fmt.Errorf("decode remediation merge comparison: %w", err)
	}
	switch strings.TrimSpace(comparison.Status) {
	case "ahead", "identical":
		return true, nil
	default:
		return false, nil
	}
}

func (r *RepositoryScanReconciler) readRemediationPullRequest(ctx context.Context, client *http.Client, endpoint, token string, logger logr.Logger) (repositoryScanPullRequestResponse, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return repositoryScanPullRequestResponse{}, false
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	resp, err := client.Do(req)
	if err != nil {
		logger.Info("skipping remediation pull request decoration", "reason", "GitHub request failed")
		return repositoryScanPullRequestResponse{}, false
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Info("skipping remediation pull request decoration", "reason", "pull request could not be read", "status", resp.StatusCode)
		return repositoryScanPullRequestResponse{}, false
	}
	var current repositoryScanPullRequestResponse
	if err := json.Unmarshal(body, &current); err != nil {
		return repositoryScanPullRequestResponse{}, false
	}
	return current, true
}

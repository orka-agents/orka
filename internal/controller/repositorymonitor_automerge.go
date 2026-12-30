package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	githubPermissionAdmin    = "admin"
	githubPermissionMaintain = "maintain"
	bearerAuthScheme         = "Bearer"
)

const (
	repositoryMonitorAutomergeStateMerged     = "merged"
	repositoryMonitorAutomergeStateMergeReady = "merge_ready"
	repositoryMonitorAutomergeStateBlocked    = "blocked"
	repositoryMonitorAutomergeStateStarted    = "started"
	repositoryMonitorAutomergeStatePending    = repositoryMonitorReviewTaskStatePending
	repositoryMonitorAutomergeReasonCIPending = "ci_pending"
	repositoryMonitorCIAwaitingApproval       = "ci_awaiting_approval"
	repositoryMonitorCIChecksIncomplete       = "ci_checks_incomplete"
)

func (r *RepositoryMonitorReconciler) repositoryMonitorValidationAllowsAutomerge(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, headSHA string) (bool, error) {
	if r.Store == nil || item == nil || strings.TrimSpace(item.LastReviewID) == "" {
		return false, nil
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("load readiness validation review record: %w", err)
	}
	if record.MonitorName != monitor.Name || record.Kind != repositoryMonitorPullRequestKind ||
		record.Number != item.Number || record.HeadSHA != headSHA || record.Verdict != repositoryMonitorReviewVerdictPassed {
		return false, nil
	}
	return r.repositoryMonitorReviewRecordAllowsAutomerge(ctx, monitor, record)
}

func repositoryMonitorAutomergeRepairStateBlocks(state string) bool {
	switch strings.TrimSpace(state) {
	case "", repositoryMonitorRepairPhaseSucceeded:
		return false
	default:
		return true
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCheckCI(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, sha string) (repositoryMonitorCIResult, error) {
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return repositoryMonitorCIResult{}, err
	}
	owner, repo, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		return repositoryMonitorCIResult{}, err
	}
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	result, err := r.repositoryMonitorCheckReportedCI(ctx, baseURL, owner, repo, token, sha)
	if err != nil || result.reason == repositoryMonitorCINotGreen || result.reason == repositoryMonitorCIChecksIncomplete {
		return result, err
	}
	awaiting, err := r.repositoryMonitorCIAwaitingApproval(ctx, baseURL, owner, repo, token, sha)
	if err != nil || !awaiting {
		return result, err
	}
	return repositoryMonitorCIResult{reason: repositoryMonitorCIAwaitingApproval}, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCIAwaitingApproval(ctx context.Context, baseURL, owner, repo, token, sha string) (bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/actions/runs?head_sha=%s&status=action_required&per_page=1", baseURL, url.PathEscape(owner), url.PathEscape(repo), url.QueryEscape(sha))
	var response struct {
		TotalCount int `json:"total_count"`
	}
	if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &response); err != nil {
		var apiErr *repositoryMonitorGitHubAPIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound ||
			apiErr.StatusCode == http.StatusForbidden && !apiErr.RateLimited && !repositoryMonitorGitHubErrorLooksRateLimited(apiErr.Body)) {
			return false, nil
		}
		return false, err
	}
	return response.TotalCount > 0, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCheckReportedCI(ctx context.Context, baseURL, owner, repo, token, sha string) (repositoryMonitorCIResult, error) {
	total := -1
	var checks []repositoryMonitorCheckRunResponse
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs?per_page=100&page=%d", baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha), page)
		var response struct {
			TotalCount int                                 `json:"total_count"`
			CheckRuns  []repositoryMonitorCheckRunResponse `json:"check_runs"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &response); err != nil {
			return repositoryMonitorCIResult{}, err
		}
		if total < 0 {
			total = response.TotalCount
		}
		checks = append(checks, response.CheckRuns...)
		if len(checks) >= total || len(response.CheckRuns) == 0 {
			break
		}
	}
	if total <= 0 {
		return r.repositoryMonitorCheckCommitStatus(ctx, baseURL, owner, repo, token, sha)
	}
	if len(checks) < total {
		return repositoryMonitorCIResult{reason: repositoryMonitorCIChecksIncomplete}, nil
	}
	var pending []repositoryMonitorCIFailure
	var failed []repositoryMonitorCIFailure
	considered := 0
	for _, check := range checks {
		considered++
		if check.Status != "completed" {
			pending = append(pending, check.failure())
			continue
		}
		if !repositoryMonitorCheckRunConclusionPassing(check.Conclusion) {
			failed = append(failed, check.failure())
		}
	}
	status, err := r.repositoryMonitorCheckCommitStatus(ctx, baseURL, owner, repo, token, sha)
	if err != nil {
		return repositoryMonitorCIResult{}, err
	}
	failed = append(failed, status.failed...)
	if len(failed) > 0 {
		return repositoryMonitorCIResult{reason: repositoryMonitorCINotGreen, failed: failed, pending: pending, statusPending: status.statusPending, incomplete: status.incomplete || status.reason == repositoryMonitorCIChecksIncomplete}, nil
	}
	if len(pending) > 0 {
		return repositoryMonitorCIResult{reason: repositoryMonitorAutomergeReasonCIPending, pending: pending, statusPending: status.statusPending}, nil
	}
	if status.reason == "ci_checks_missing" && considered > 0 {
		return repositoryMonitorCIResult{passed: true}, nil
	}
	return status, nil
}

func repositoryMonitorCheckRunConclusionPassing(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "success", "neutral", "skipped":
		return true
	default:
		return false
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCheckCommitStatus(ctx context.Context, baseURL, owner, repo, token, sha string) (repositoryMonitorCIResult, error) {
	owned, err := r.repositoryMonitorOwnedReadinessStatuses(ctx, sha)
	if err != nil {
		return repositoryMonitorCIResult{}, err
	}
	considered, incomplete := 0, false
	var failed, pending []repositoryMonitorCIFailure
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/status?per_page=100&page=%d", baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha), page)
		var response struct {
			TotalCount int                             `json:"total_count"`
			Statuses   []repositoryMonitorCommitStatus `json:"statuses"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &response); err != nil {
			return repositoryMonitorCIResult{}, err
		}
		for _, status := range response.Statuses {
			if _, skip := owned[status.ID]; skip {
				continue
			}
			considered++
			switch status.State {
			case repositoryMonitorStatusSuccess:
			case repositoryMonitorStatusPending:
				pending = append(pending, repositoryMonitorCIFailure{name: status.Context, source: repositoryMonitorCIFailureSourceStatus, id: status.ID, conclusion: status.State, description: status.Description, url: status.TargetURL})
			default:
				failed = append(failed, repositoryMonitorCIFailure{name: status.Context, source: repositoryMonitorCIFailureSourceStatus, id: status.ID, conclusion: status.State, description: status.Description, url: status.TargetURL})
			}
		}
		if len(response.Statuses) < 100 {
			incomplete = page*100-100+len(response.Statuses) < response.TotalCount
			break
		}
	}
	if len(failed) > 0 {
		return repositoryMonitorCIResult{reason: repositoryMonitorCINotGreen, failed: failed, statusPending: pending, incomplete: incomplete}, nil
	}
	if incomplete {
		return repositoryMonitorCIResult{reason: repositoryMonitorCIChecksIncomplete}, nil
	}
	if len(pending) > 0 {
		return repositoryMonitorCIResult{reason: repositoryMonitorAutomergeReasonCIPending, statusPending: pending}, nil
	}
	if considered == 0 {
		return repositoryMonitorCIResult{reason: "ci_checks_missing"}, nil
	}
	return repositoryMonitorCIResult{passed: true}, nil
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorAuthorizedJSON(ctx context.Context, endpoint, token string, out any) error {
	_, err := r.fetchRepositoryMonitorAuthorizedJSONWithHeaders(ctx, endpoint, token, "application/vnd.github+json", out)
	return err
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorAuthorizedJSONWithHeaders(ctx context.Context, endpoint, token, accept string, out any) (http.Header, error) {
	data, header, err := r.fetchRepositoryMonitorAuthorizedBody(ctx, endpoint, token, accept, repositoryMonitorGitHubResponseLimit+1)
	if err != nil {
		return nil, err
	}
	if len(data) > repositoryMonitorGitHubResponseLimit {
		return nil, fmt.Errorf("GitHub response exceeds %d bytes", repositoryMonitorGitHubResponseLimit)
	}
	return header, json.Unmarshal(data, out)
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorAuthorizedBody(ctx context.Context, endpoint, token, accept string, limit int64) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Accept", accept)
	httpClient := r.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &repositoryMonitorGitHubAPIError{Operation: "read of " + req.URL.Path, StatusCode: resp.StatusCode, Body: string(data), RateLimited: repositoryMonitorGitHubHeadersRateLimited(resp.Header)}
	}
	return data, resp.Header, nil
}

func repositoryMonitorGitHubHeadersRateLimited(header http.Header) bool {
	return strings.TrimSpace(header.Get("X-RateLimit-Remaining")) == "0" || strings.TrimSpace(header.Get("Retry-After")) != ""
}

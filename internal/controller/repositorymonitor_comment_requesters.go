package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func RepositoryMonitorCommentRequesterAdmitted(ctx context.Context, baseURL, token string, monitor *corev1alpha1.RepositoryMonitor, kind string, number int64, login string) (bool, bool, error) {
	if monitor == nil {
		return false, false, errors.New("repository monitor is missing")
	}
	if monitor.Spec.Triggers.GitHub.Comments.Requesters == nil {
		return true, false, nil
	}
	owner, repository, err := repositoryMonitorOwnerRepository(monitor)
	if err != nil {
		return false, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, repositoryMonitorCommentScopeTimeout)
	defer cancel()
	reader := &RepositoryMonitorReconciler{GitHubAPIBaseURL: baseURL, HTTPClient: &http.Client{Timeout: repositoryMonitorCommentScopeTimeout}}
	return reader.repositoryMonitorCommentRequesterAdmitted(ctx, monitor, owner, repository, token, kind, number, login)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommentRequesterAdmitted(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository, token, kind string, number int64, login string) (bool, bool, error) {
	configured := monitor.Spec.Triggers.GitHub.Comments.Requesters
	if configured == nil {
		return true, false, nil
	}
	requesters := *configured
	codeOwnersRef := ""
	if strings.TrimSpace(requesters.CodeOwners) == repositoryMonitorCodeOwnersRepository {
		ref, err := r.repositoryMonitorCommentCodeOwnersRef(ctx, monitor, owner, repository, token, kind, number)
		if err != nil {
			return false, false, err
		}
		if ref == "" {
			requesters.CodeOwners = ""
		}
		codeOwnersRef = ref
	}
	admitted, problem, err := r.repositoryMonitorRequesterPolicyAdmitted(withFreshRepositoryMonitorRequestersCache(ctx), &requesters, r.repositoryMonitorGitHubBaseURL(), token, owner, repository, codeOwnersRef, login)
	if err != nil {
		return false, false, err
	}
	if problem != nil {
		return false, false, problem
	}
	return admitted, requesters.CodeOwners != configured.CodeOwners, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommentCodeOwnersRef(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository, token, kind string, number int64) (string, error) {
	fullName := owner + "/" + repository
	endpoint := fmt.Sprintf("%s/repos/%s/%s", r.repositoryMonitorGitHubBaseURL(), url.PathEscape(owner), url.PathEscape(repository))
	switch kind {
	case repositoryMonitorIssueKind:
		var response struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &response); err != nil {
			return "", err
		}
		if !strings.EqualFold(response.FullName, fullName) || strings.TrimSpace(response.DefaultBranch) == "" {
			return "", errors.New("GitHub repository response does not name the monitored repository's default branch")
		}
		return response.DefaultBranch, nil
	case repositoryMonitorPullRequestKind:
		var response repositoryMonitorPullRequestResponse
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, fmt.Sprintf("%s/pulls/%d", endpoint, number), token, &response); err != nil {
			return "", err
		}
		if response.Number != number || !strings.EqualFold(response.Base.Repo.FullName, fullName) || strings.TrimSpace(response.Base.Ref) == "" {
			return "", errors.New("GitHub pull request response does not match the comment target")
		}
		if response.Base.Ref != effectiveRepositoryMonitorBranch(monitor) {
			return "", nil
		}
		return response.Base.Ref, nil
	default:
		return "", fmt.Errorf("unsupported comment target kind %q", kind)
	}
}

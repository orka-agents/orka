package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const repositoryMonitorCommentScopeTimeout = 10 * time.Second

func RepositoryMonitorAskPullRequestScope(ctx context.Context, baseURL, token string, monitor *corev1alpha1.RepositoryMonitor, number int64) (func(*corev1alpha1.RepositoryMonitor) bool, error) {
	owner, repository, err := repositoryMonitorOwnerRepository(monitor)
	if err != nil {
		return nil, err
	}
	reader := &RepositoryMonitorReconciler{GitHubAPIBaseURL: baseURL, HTTPClient: &http.Client{Timeout: repositoryMonitorCommentScopeTimeout}}
	response, err := reader.readRepositoryMonitorPullRequest(ctx, owner, repository, token, number)
	if err != nil {
		return nil, err
	}
	if response.Number != number || !strings.EqualFold(response.Base.Repo.FullName, owner+"/"+repository) {
		return nil, errors.New("GitHub pull request response does not match the comment target")
	}
	if strings.TrimSpace(response.State) == "" || strings.TrimSpace(response.Base.Ref) == "" {
		return nil, errors.New("GitHub pull request response omitted its state or base branch")
	}
	pr := repositoryMonitorPullRequestFromGitHub(response)
	return func(candidate *corev1alpha1.RepositoryMonitor) bool {
		return repositoryMonitorAskPullRequestInScope(candidate, pr)
	}, nil
}

func repositoryMonitorAskPullRequestInScope(monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) bool {
	return strings.EqualFold(strings.TrimSpace(pr.State), repositoryMonitorItemStateOpen) &&
		repositoryMonitorPullRequestsEnabled(monitor.Spec) &&
		pr.BaseBranch == effectiveRepositoryMonitorBranch(monitor) &&
		(!pr.Draft || monitor.Spec.Targets.PullRequests.IncludeDrafts) &&
		repositoryMonitorPullRequestIncluded(monitor.Spec, pr)
}

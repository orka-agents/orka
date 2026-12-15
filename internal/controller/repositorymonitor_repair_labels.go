package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorRepairSkipLabelActorNotPermitted = "repair_label_actor_not_permitted"

	githubPermissionRead   = "read"
	githubPermissionTriage = "triage"
)

const repositoryMonitorRepairSkipScopeWithdrawn = "repair_scope_withdrawn"

const repositoryMonitorRepairSkipNoIntroducedCIFailure = "no_introduced_ci_failure"

const repositoryMonitorIssueEventPageLimit = 10

func (r *RepositoryMonitorReconciler) repositoryMonitorPullRequestBrokeCI(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (bool, error) {
	failures, err := r.repositoryMonitorPullRequestCIFailures(ctx, monitor, pr)
	return failures.broke, err
}

type repositoryMonitorCIFailures struct {
	broke          bool
	incomplete     bool
	introduced     []repositoryMonitorCIFailure
	inherited      []repositoryMonitorCIFailure
	pending        []repositoryMonitorCIFailure
	headIncomplete bool
}

var errRepositoryMonitorCIIncomplete = errors.New("CI results for the pull request head or its base are incomplete")

type repositoryMonitorBaseCICacheKey struct{}

type repositoryMonitorBaseCICache struct {
	mu      sync.Mutex
	results map[string]repositoryMonitorCIResult
}

func withRepositoryMonitorBaseCICache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(repositoryMonitorBaseCICacheKey{}).(*repositoryMonitorBaseCICache); ok {
		return ctx
	}
	return context.WithValue(ctx, repositoryMonitorBaseCICacheKey{}, &repositoryMonitorBaseCICache{results: map[string]repositoryMonitorCIResult{}})
}

func (r *RepositoryMonitorReconciler) repositoryMonitorBaseCI(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, sha string) (repositoryMonitorCIResult, error) {
	cache, _ := ctx.Value(repositoryMonitorBaseCICacheKey{}).(*repositoryMonitorBaseCICache)
	key := strings.ToLower(strings.TrimSpace(monitor.Spec.RepoURL)) + "|" + sha
	if cache != nil {
		cache.mu.Lock()
		result, ok := cache.results[key]
		cache.mu.Unlock()
		if ok {
			return result, nil
		}
	}
	result, err := r.repositoryMonitorCheckCI(ctx, monitor, sha)
	if err == nil && cache != nil {
		cache.mu.Lock()
		cache.results[key] = result
		cache.mu.Unlock()
	}
	return result, err
}

func repositoryMonitorCIFailureNames(failures, other []repositoryMonitorCIFailure) []string {
	otherNames := make(map[string]struct{}, len(other))
	for _, failure := range other {
		otherNames[strings.ToLower(strings.TrimSpace(failure.name))] = struct{}{}
	}
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		name := failure.name
		if _, shared := otherNames[strings.ToLower(strings.TrimSpace(failure.name))]; shared {
			name = fmt.Sprintf("%s (%s)", failure.name, repositoryMonitorCIFailureSourceLabel(failure.source))
		}
		names = append(names, name)
	}
	return names
}

func repositoryMonitorCIFailureSourceLabel(source string) string {
	if app, ok := strings.CutPrefix(source, "check_run:"); ok {
		return "check run from GitHub App " + app
	}
	if source == repositoryMonitorCIFailureSourceStatus {
		return "commit status"
	}
	return source
}

func (r *RepositoryMonitorReconciler) repositoryMonitorPullRequestCIFailures(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (repositoryMonitorCIFailures, error) {
	head, err := r.repositoryMonitorCheckCI(ctx, monitor, pr.HeadSHA)
	if err != nil {
		return repositoryMonitorCIFailures{}, err
	}
	if head.reason == repositoryMonitorCIChecksIncomplete {
		return repositoryMonitorCIFailures{incomplete: true}, nil
	}
	if head.reason != repositoryMonitorCINotGreen {
		return repositoryMonitorCIFailures{}, nil
	}
	if strings.TrimSpace(pr.BaseSHA) == "" || len(head.failed) == 0 {
		failures := repositoryMonitorCIFailures{broke: true, pending: head.pending, headIncomplete: head.incomplete}
		failures.introduced = append(failures.introduced, head.failed...)
		return failures, nil
	}
	base, err := r.repositoryMonitorBaseCI(ctx, monitor, pr.BaseSHA)
	if err != nil {
		return repositoryMonitorCIFailures{}, err
	}
	if base.reason == repositoryMonitorCIChecksIncomplete || base.incomplete {
		return repositoryMonitorCIFailures{incomplete: true}, nil
	}
	baseFailed := make(map[string]struct{}, len(base.failed))
	for _, failure := range base.failed {
		baseFailed[failure.key()] = struct{}{}
	}
	failures := repositoryMonitorCIFailures{pending: head.pending, headIncomplete: head.incomplete}
	for _, failure := range head.failed {
		if _, ok := baseFailed[failure.key()]; ok {
			failures.inherited = append(failures.inherited, failure)
		} else {
			failures.introduced = append(failures.introduced, failure)
		}
	}
	failures.broke = len(failures.introduced) > 0
	return failures, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairLabelActorRole(ctx context.Context, baseURL, token, owner, repo, login string, gated bool) (string, *repositoryMonitorRequestersError, error) {
	if gated {
		return r.repositoryMonitorRequesterRepositoryRole(ctx, baseURL, token, owner, repo, login)
	}
	permission, err := r.repositoryMonitorCollaboratorPermission(ctx, baseURL, owner, repo, token, login)
	return permission, nil, err
}

type repositoryMonitorRepairActorDecision struct {
	permission       string
	requesterRefused bool
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairLabelActorPermitted(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, labels []string, reviewing bool) (bool, repositoryMonitorRepairActorDecision, error) {
	var decision repositoryMonitorRepairActorDecision
	present := repositoryMonitorPresentLabels(pr.Labels, labels)
	if len(present) == 0 {
		return false, decision, nil
	}
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return false, decision, err
	}
	baseURL := r.repositoryMonitorGitHubBaseURL()
	requests, complete, err := r.repositoryMonitorStandingLabelRequests(ctx, baseURL, token, owner, repo, pr.Number, present)
	if err != nil || !complete {
		return false, decision, err
	}
	gated := reviewing && repositoryMonitorReviewRequestersConfigured(monitor.Spec)
	for _, request := range requests {
		if request.actor == "" {
			continue
		}
		permission, problem, err := r.repositoryMonitorRepairLabelActorRole(ctx, baseURL, token, owner, repo, request.actor, gated)
		if err != nil {
			return false, decision, err
		}
		if problem != nil {
			repositoryMonitorRequestersCacheFrom(ctx).record(problem)
			continue
		}
		if permission == "" {
			permission = repositoryMonitorNoRepositoryPermission
		}
		decision.permission = repositoryMonitorStrongerPermission(decision.permission, permission)
		if !repositoryMonitorRepairActorPermissionAllowed(monitor.Spec, permission) {
			continue
		}
		if !gated {
			return true, repositoryMonitorRepairActorDecision{permission: permission}, nil
		}
		admitted, problem, err := r.repositoryMonitorRequesterAdmitted(ctx, monitor, baseURL, token, owner, repo, pr.BaseBranch, request.actor)
		if err != nil {
			return false, decision, err
		}
		repositoryMonitorRequestersCacheFrom(ctx).record(problem)
		if admitted {
			return true, repositoryMonitorRepairActorDecision{permission: permission}, nil
		}
		decision.requesterRefused = decision.requesterRefused || problem == nil
	}
	return false, decision, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCollaboratorPermission(ctx context.Context, baseURL, owner, repo, token, actor string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s/permission", baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(actor))
	var response struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
	}
	if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &response); err != nil {
		var apiErr *repositoryMonitorGitHubAPIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	switch role := strings.ToLower(strings.TrimSpace(response.RoleName)); role {
	case githubPermissionRead, githubPermissionTriage, githubPermissionWrite, githubPermissionMaintain, githubPermissionAdmin:
		return role, nil
	}
	return strings.ToLower(strings.TrimSpace(response.Permission)), nil
}

func repositoryMonitorRepairActorPermissionAllowed(spec corev1alpha1.RepositoryMonitorSpec, permission string) bool {
	if !repositoryMonitorRepairActorPermissionMeetsMinimum(spec, permission) {
		return false
	}
	policy := spec.Policy.AllowedRepositoryPermissions
	return len(policy) == 0 || repositoryMonitorPermissionListed(policy, permission)
}

func repositoryMonitorRepairActorPermissionMeetsMinimum(spec corev1alpha1.RepositoryMonitorSpec, permission string) bool {
	allowed := []string{"write", githubPermissionMaintain, githubPermissionAdmin}
	switch strings.ToLower(strings.TrimSpace(spec.Triggers.GitHub.Labels.RequireActorPermission)) {
	case githubPermissionAdmin:
		allowed = []string{githubPermissionAdmin}
	case githubPermissionMaintain:
		allowed = []string{githubPermissionMaintain, githubPermissionAdmin}
	}
	return repositoryMonitorPermissionListed(allowed, permission)
}

func repositoryMonitorStrongerPermission(current, candidate string) string {
	ranks := []string{repositoryMonitorNoRepositoryPermission, githubPermissionRead, githubPermissionTriage, githubPermissionWrite, githubPermissionMaintain, githubPermissionAdmin}
	if slices.Index(ranks, candidate) > slices.Index(ranks, current) {
		return candidate
	}
	return current
}

func repositoryMonitorPermissionListed(permissions []string, permission string) bool {
	return slices.ContainsFunc(permissions, func(candidate string) bool {
		return strings.EqualFold(strings.TrimSpace(candidate), permission)
	})
}

func (r *RepositoryMonitorReconciler) repositoryMonitorPolicyRepairWithdrawnReason(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, owner, repo string, pr repositoryMonitorPullRequest) (string, repositoryMonitorRepairActorDecision, error) {
	var actor repositoryMonitorRepairActorDecision
	if command == nil || command.Source != repositoryMonitorControllerPolicySource {
		return "", actor, nil
	}
	full, ciOnly, labelled := repositoryMonitorPullRequestRepairScope(monitor.Spec, pr)
	if !full && (!ciOnly || command.Intent != repositoryMonitorCommandIntentFixCI) {
		return repositoryMonitorRepairSkipScopeWithdrawn, actor, nil
	}
	if labelled {
		permitted, decision, err := r.repositoryMonitorRepairLabelActorPermitted(ctx, monitor, owner, repo, pr, repositoryMonitorRepairLabels(monitor.Spec, full), full)
		if err != nil {
			return "", actor, err
		}
		if !permitted {
			return repositoryMonitorRepairSkipLabelActorNotPermitted, decision, nil
		}
	} else if full {
		decision, err := r.repositoryMonitorReviewRequestDecision(ctx, monitor, owner, repo, pr)
		if err != nil {
			return "", actor, err
		}
		if decision.gated && !decision.admitted {
			return repositoryMonitorRepairSkipLabelActorNotPermitted, repositoryMonitorRepairActorDecision{requesterRefused: decision.problem == nil}, nil
		}
	}
	if command.Intent == repositoryMonitorCommandIntentFixCI {
		failures, err := r.repositoryMonitorPullRequestCIFailures(ctx, monitor, pr)
		if err != nil {
			return "", actor, err
		}
		if failures.incomplete {
			return "", actor, errRepositoryMonitorCIIncomplete
		}
		if !failures.broke {
			return repositoryMonitorRepairSkipNoIntroducedCIFailure, actor, nil
		}
	}
	return "", actor, nil
}

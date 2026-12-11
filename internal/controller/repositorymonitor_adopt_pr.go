package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorExistingPullRequestEvent  = "existing_pull_request"
	repositoryMonitorExistingPullRequestReason = "existing_pull_request"
	repositoryMonitorAdoptPullRequestPageSize  = 100
	repositoryMonitorAdoptPullRequestMaxPages  = 10
	repositoryMonitorAdoptCommentMaxPages      = 10
	repositoryMonitorAdoptQueryField           = "query"
)

type repositoryMonitorExistingPullRequest struct {
	Number  int64
	HTMLURL string
}

type repositoryMonitorAdoptPullRequestResponse struct {
	Number  int64  `json:"number"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

var errRepositoryMonitorForgeLoginUnresolved = errors.New("forge credential did not resolve to a GitHub login")

var errRepositoryMonitorAdoptResponseUnusable = errors.New("GitHub response could not be read or decoded")

var errRepositoryMonitorAdoptRetryable = errors.New("GitHub lookup is temporarily unavailable")

func repositoryMonitorGitHubLookupTransient(err error) bool {
	if apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); ok {
		return apiErr.StatusCode >= http.StatusInternalServerError || apiErr.StatusCode == http.StatusTooManyRequests ||
			(apiErr.StatusCode == http.StatusForbidden && repositoryMonitorGitHubErrorLooksRateLimited(apiErr.Body))
	}
	return !errors.Is(err, errRepositoryMonitorForgeLoginUnresolved) && !errors.Is(err, errRepositoryMonitorAdoptResponseUnusable)
}

func repositoryMonitorBotLogin(login string) string {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" || strings.HasSuffix(login, "[bot]") {
		return login
	}
	return login + "[bot]"
}

func repositoryMonitorIssueBranchPrefix(monitor *corev1alpha1.RepositoryMonitor, issueNumber int64) string {
	prefix := strings.TrimSpace(monitor.Spec.IssueWorkflow.Implementation.BranchPrefix)
	if prefix == "" {
		prefix = "orka/issue"
	}
	return fmt.Sprintf("%s-%d-", strings.TrimRight(prefix, "-"), issueNumber)
}

func repositoryMonitorPullRequestBodyClosesIssue(body string, issueNumber int64) bool {
	pattern := regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+#` + strconv.FormatInt(issueNumber, 10) + `\b`)
	return pattern.MatchString(body)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGitHubBaseURL() string {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	return baseURL
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGitHubGet(ctx context.Context, token, endpoint string, into any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRepositoryMonitorAdoptResponseUnusable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, &repositoryMonitorGitHubAPIError{Operation: "adopt existing pull request lookup", StatusCode: resp.StatusCode, Body: string(body)}
	}
	if into != nil {
		if err := json.Unmarshal(body, into); err != nil {
			return resp.Header, fmt.Errorf("%w: %v", errRepositoryMonitorAdoptResponseUnusable, err)
		}
	}
	return resp.Header, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorForgeLogin(ctx context.Context, token string) (string, error) {
	baseURL := r.repositoryMonitorGitHubBaseURL()
	var user struct {
		Login string `json:"login"`
	}
	_, userErr := r.repositoryMonitorGitHubGet(ctx, token, baseURL+"/user", &user)
	if userErr == nil && strings.TrimSpace(user.Login) != "" {
		return strings.ToLower(strings.TrimSpace(user.Login)), nil
	}
	if userErr != nil && repositoryMonitorGitHubLookupTransient(userErr) {
		return "", userErr
	}
	payload, _ := json.Marshal(map[string]string{repositoryMonitorAdoptQueryField: "query{viewer{login}}"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errRepositoryMonitorAdoptResponseUnusable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &repositoryMonitorGitHubAPIError{Operation: "resolve forge login", StatusCode: resp.StatusCode, Body: string(body)}
	}
	var parsed struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("%w: %v", errRepositoryMonitorAdoptResponseUnusable, err)
	}
	if strings.TrimSpace(parsed.Data.Viewer.Login) == "" {
		for _, graphqlErr := range parsed.Errors {
			message := strings.ToLower(graphqlErr.Message)
			if strings.EqualFold(graphqlErr.Type, "RATE_LIMITED") || repositoryMonitorGitHubErrorLooksRateLimited(message) || strings.Contains(message, "timeout") || strings.Contains(message, "timed out") {
				return "", fmt.Errorf("%w: %s", errRepositoryMonitorAdoptRetryable, graphqlErr.Message)
			}
		}
		return "", errRepositoryMonitorForgeLoginUnresolved
	}
	return repositoryMonitorBotLogin(parsed.Data.Viewer.Login), nil
}

func repositoryMonitorGitHubNextPage(header http.Header) bool {
	for _, link := range header.Values("Link") {
		for part := range strings.SplitSeq(link, ",") {
			if strings.Contains(part, `rel="next"`) {
				return true
			}
		}
	}
	return false
}

func (r *RepositoryMonitorReconciler) findExistingIssueImplementationPullRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, token, owner, repository string, issueNumber int64) (*repositoryMonitorExistingPullRequest, error) {
	login, err := r.repositoryMonitorForgeLogin(ctx, token)
	if err != nil {
		return nil, err
	}
	forge := strings.ToLower(strings.TrimSpace(login))
	if forge == "" {
		return nil, errRepositoryMonitorForgeLoginUnresolved
	}
	fullName := strings.ToLower(owner + "/" + repository)
	branchPrefix := repositoryMonitorIssueBranchPrefix(monitor, issueNumber)
	baseURL := r.repositoryMonitorGitHubBaseURL()
	for page := 1; page <= repositoryMonitorAdoptPullRequestMaxPages; page++ {
		query := url.Values{}
		query.Set("state", "open")
		query.Set("per_page", strconv.Itoa(repositoryMonitorAdoptPullRequestPageSize))
		query.Set("page", strconv.Itoa(page))
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s", baseURL, url.PathEscape(owner), url.PathEscape(repository), query.Encode())
		var pulls []repositoryMonitorAdoptPullRequestResponse
		header, err := r.repositoryMonitorGitHubGet(ctx, token, endpoint, &pulls)
		if err != nil {
			return nil, err
		}
		for _, pull := range pulls {
			if pull.Number <= 0 || pull.Head.Repo == nil || strings.ToLower(pull.Head.Repo.FullName) != fullName {
				continue
			}
			if strings.ToLower(strings.TrimSpace(pull.User.Login)) != forge {
				continue
			}
			if strings.HasPrefix(pull.Head.Ref, branchPrefix) || repositoryMonitorPullRequestBodyClosesIssue(pull.Body, issueNumber) {
				return &repositoryMonitorExistingPullRequest{Number: pull.Number, HTMLURL: pull.HTMLURL}, nil
			}
		}
		if !repositoryMonitorGitHubNextPage(header) {
			break
		}
	}
	return nil, nil
}

func repositoryMonitorExistingPullRequestMarker(monitor *corev1alpha1.RepositoryMonitor, issueNumber, prNumber int64) string {
	return fmt.Sprintf("<!-- orka:existing-pr monitor=%s issue=%d pr=%d -->", monitor.Name, issueNumber, prNumber)
}

func (r *RepositoryMonitorReconciler) postExistingPullRequestComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, token, owner, repository string, issueNumber int64, pr *repositoryMonitorExistingPullRequest) error {
	marker := repositoryMonitorExistingPullRequestMarker(monitor, issueNumber, pr.Number)
	baseURL := r.repositoryMonitorGitHubBaseURL()
	commentsURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", baseURL, url.PathEscape(owner), url.PathEscape(repository), issueNumber)
	for page := 1; page <= repositoryMonitorAdoptCommentMaxPages; page++ {
		var comments []struct {
			Body string `json:"body"`
		}
		header, err := r.repositoryMonitorGitHubGet(ctx, token, fmt.Sprintf("%s?per_page=%d&page=%d", commentsURL, repositoryMonitorAdoptPullRequestPageSize, page), &comments)
		if err != nil {
			return err
		}
		for _, comment := range comments {
			if strings.Contains(comment.Body, marker) {
				return nil
			}
		}
		if !repositoryMonitorGitHubNextPage(header) {
			break
		}
	}
	mutation, err := r.ensureRepositoryMonitorGitHubMutationStarted(ctx, monitor, &store.GitHubMutationRecord{ID: "ghmut-" + repositoryMonitorShortHash(marker), CommandEventID: command.ID, Operation: "create_comment", TargetKind: repositoryMonitorIssueKind, TargetNumber: issueNumber, Reason: repositoryMonitorExistingPullRequestReason})
	if err != nil {
		return err
	}
	if mutation.Status == repositoryMonitorRunPhaseSucceeded {
		return nil
	}
	fail := func(cause error) error {
		mutation.Status = repositoryMonitorRunPhaseFailed
		mutation.Error = cause.Error()
		if auditErr := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation); auditErr != nil {
			return fmt.Errorf("%w; audit update failed: %v", cause, auditErr)
		}
		return cause
	}
	body := fmt.Sprintf("%s\nAn implementation pull request already exists: #%d", marker, pr.Number)
	payload, _ := json.Marshal(map[string]string{repositoryScanPullRequestBodyField: body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, commentsURL, bytes.NewReader(payload))
	if err != nil {
		return fail(err)
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	respBody, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail(&repositoryMonitorGitHubAPIError{Operation: "create existing pull request comment", StatusCode: resp.StatusCode, Body: string(respBody)})
	}
	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	mutation.Status = repositoryMonitorRunPhaseSucceeded
	mutation.Error = ""
	mutation.GitHubURL = parsed.HTMLURL
	if parsed.ID > 0 {
		mutation.ExternalID = strconv.FormatInt(parsed.ID, 10)
	}
	return r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation)
}

func (r *RepositoryMonitorReconciler) adoptExistingIssueImplementationPullRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, owner, repository, actionKind string) (bool, error) {
	token, err := r.repositoryMonitorForgeToken(ctx, monitor)
	if err != nil || strings.TrimSpace(token) == "" {
		return false, nil
	}
	pr, err := r.findExistingIssueImplementationPullRequest(ctx, monitor, token, owner, repository, item.Number)
	if err != nil {
		if repositoryMonitorGitHubLookupTransient(err) {
			return false, err
		}
		log.FromContext(ctx).Info("could not look for an existing implementation pull request", "issue", item.Number, "error", err.Error())
		return false, nil
	}
	if pr == nil {
		return false, nil
	}
	if err := r.postExistingPullRequestComment(ctx, monitor, command, token, owner, repository, item.Number, pr); err != nil {
		if repositoryMonitorGitHubLookupTransient(err) {
			return false, err
		}
		log.FromContext(ctx).Info("could not post the existing pull request comment", "issue", item.Number, "pullRequest", pr.Number, "error", err.Error())
	}
	item.LinkedPRNumber = pr.Number
	item.WorkflowPhase = repositoryMonitorIssuePhasePROpened
	item.SkipReason = ""
	item.LastVerdict = repositoryMonitorRunPhaseSucceeded
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, actionKind, repositoryMonitorWorkActionStatusSucceeded, item.WorkflowPhase, "", repositoryMonitorExistingPullRequestReason); err != nil {
		return false, err
	}
	if err := r.recordRepositoryMonitorPrerequisiteImplementState(ctx, monitor, run, command, item, repositoryMonitorWorkActionStatusSucceeded, item.WorkflowPhase, "", repositoryMonitorExistingPullRequestReason); err != nil {
		return false, err
	}
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return false, err
	}
	if err := r.queueRepositoryMonitorLinkedPullRequest(ctx, monitor, pr.Number); err != nil {
		return false, err
	}
	return true, r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, repositoryMonitorExistingPullRequestEvent, fmt.Sprintf("Issue #%d already has implementation pull request #%d", item.Number, pr.Number), map[string]any{repositoryMonitorEventActionKindKey: actionKind, "pullRequest": pr.Number, "pullRequestURL": pr.HTMLURL})
}

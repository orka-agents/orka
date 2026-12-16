package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorExistingPullRequestEvent  = "existing_pull_request"
	repositoryMonitorExistingPullRequestReason = "existing_pull_request"
	repositoryMonitorAdoptPullRequestPageSize  = 100
	repositoryMonitorAdoptMaxPages             = 10
	repositoryMonitorAdoptQueryField           = "query"
	repositoryMonitorAdoptScanTimeout          = repositoryMonitorGitHubRequestTimeout
	repositoryMonitorAdoptCommentLease         = repositoryMonitorAdoptScanTimeout + repositoryMonitorGitHubRequestTimeout + repositoryMonitorMutationGraceMargin
)

type repositoryMonitorExistingPullRequest struct {
	Number  int64
	HTMLURL string
	Login   string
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
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

var errRepositoryMonitorForgeLoginUnresolved = errors.New("forge credential did not resolve to a GitHub login")

var errRepositoryMonitorAdoptResponseUnusable = errors.New("GitHub response could not be decoded")

var errRepositoryMonitorAdoptRetryable = errors.New("pull request adoption must retry")

func repositoryMonitorGitHubLookupTransient(err error) bool {
	switch repositoryMonitorRunFailureState(err) {
	case repositoryMonitorRunRetryScheduled, repositoryMonitorRunFailureGitHubRateLimited:
		return true
	default:
		return false
	}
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
	source := []byte(body)
	doc := goldmark.DefaultParser().Parse(text.NewReader(source))
	matched := false
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node.Kind() {
		case ast.KindBlockquote, ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindHTMLBlock:
			return ast.WalkSkipChildren, nil
		case ast.KindParagraph, ast.KindTextBlock, ast.KindHeading:
			matched = repositoryMonitorClosingTextMatches(node, source, pattern)
			if matched {
				return ast.WalkStop, nil
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return matched
}

func repositoryMonitorClosingTextMatches(block ast.Node, source []byte, pattern *regexp.Regexp) bool {
	var prose bytes.Buffer
	inHTMLCode := false
	for child := block.FirstChild(); child != nil; child = child.NextSibling() {
		switch inline := child.(type) {
		case *ast.RawHTML:
			if inline.Segments.Len() > 0 {
				segment := inline.Segments.At(0)
				if tag := repositoryMonitorInlineCodeTag.FindStringSubmatch(string(segment.Value(source))); tag != nil {
					inHTMLCode = tag[1] == ""
				}
			}
			prose.WriteByte(0)
		case *ast.Text:
			if inHTMLCode {
				continue
			}
			prose.Write(inline.Segment.Value(source))
			if inline.SoftLineBreak() || inline.HardLineBreak() {
				prose.WriteByte('\n')
			}
		default:
			prose.WriteByte(0)
		}
	}
	return pattern.Match(prose.Bytes())
}

var repositoryMonitorInlineCodeTag = regexp.MustCompile(`(?i)^<(/?)(?:code|pre)(?:\s|>)`)

func (r *RepositoryMonitorReconciler) repositoryMonitorAdoptRequest(req *http.Request, token, operation string) ([]byte, http.Header, error) {
	repositoryMonitorSetGitHubHeaders(req, token)
	if req.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: %w", errRepositoryMonitorAdoptRetryable, operation, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(io.LimitReader(resp.Body, repositoryMonitorGitHubResponseLimit+1))
	if err != nil {
		return nil, resp.Header, fmt.Errorf("%w: read %s: %w", errRepositoryMonitorAdoptRetryable, operation, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, &repositoryMonitorGitHubAPIError{
			Operation: operation, StatusCode: resp.StatusCode, Body: string(body),
			RateLimited: repositoryMonitorGitHubHeadersRateLimited(resp.Header),
			RetryAfter:  repositoryMonitorRateLimitBackoff(resp.Header, resp.StatusCode, time.Now()),
		}
	}
	if int64(len(body)) > repositoryMonitorGitHubResponseLimit {
		return nil, resp.Header, fmt.Errorf("%w: %s exceeded %d bytes", errRepositoryMonitorAdoptResponseUnusable, operation, repositoryMonitorGitHubResponseLimit)
	}
	return body, resp.Header, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGitHubGet(ctx context.Context, token, endpoint string, into any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRepositoryMonitorAdoptResponseUnusable, err)
	}
	body, header, err := r.repositoryMonitorAdoptRequest(req, token, "adopt existing pull request lookup")
	if err != nil {
		return header, err
	}
	if into != nil {
		if err := json.Unmarshal(body, into); err != nil {
			return header, fmt.Errorf("%w: %w", errRepositoryMonitorAdoptResponseUnusable, err)
		}
	}
	return header, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorForgeLogin(ctx context.Context, token string) (string, error) {
	baseURL := r.repositoryMonitorGitHubBaseURL()
	var user struct {
		Login string `json:"login"`
	}
	_, userErr := r.repositoryMonitorGitHubGet(ctx, token, baseURL+"/user", &user)
	if userErr == nil {
		if login := strings.ToLower(strings.TrimSpace(user.Login)); login != "" {
			return login, nil
		}
		return "", errRepositoryMonitorForgeLoginUnresolved
	}
	if repositoryMonitorGitHubLookupTransient(userErr) || errors.Is(userErr, errRepositoryMonitorAdoptResponseUnusable) {
		return "", userErr
	}
	apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](userErr)
	if !ok || (apiErr.StatusCode != http.StatusForbidden && apiErr.StatusCode != http.StatusNotFound) || !strings.HasPrefix(token, "ghs_") {
		return "", errRepositoryMonitorForgeLoginUnresolved
	}
	return r.repositoryMonitorForgeAppLogin(ctx, token, baseURL)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorForgeAppLogin(ctx context.Context, token, baseURL string) (string, error) {
	payload, _ := json.Marshal(map[string]string{repositoryMonitorAdoptQueryField: "query{viewer{login}}"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	body, _, err := r.repositoryMonitorAdoptRequest(req, token, "resolve forge login")
	if err != nil {
		return "", err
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
		return "", fmt.Errorf("%w: %w", errRepositoryMonitorAdoptResponseUnusable, err)
	}
	for _, graphqlErr := range parsed.Errors {
		message := strings.ToLower(graphqlErr.Message)
		if strings.EqualFold(graphqlErr.Type, "RATE_LIMITED") || repositoryMonitorGitHubErrorLooksRateLimited(message) || strings.Contains(message, "timeout") || strings.Contains(message, "timed out") {
			return "", fmt.Errorf("%w: %s", errRepositoryMonitorAdoptRetryable, graphqlErr.Message)
		}
	}
	if strings.TrimSpace(parsed.Data.Viewer.Login) == "" {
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
	baseBranch := effectiveRepositoryMonitorBranch(monitor)
	baseURL := r.repositoryMonitorGitHubBaseURL()
	scanCtx, cancel := context.WithTimeout(ctx, repositoryMonitorAdoptScanTimeout)
	defer cancel()
	for page := 1; page <= repositoryMonitorAdoptMaxPages; page++ {
		query := url.Values{}
		query.Set("state", "open")
		query.Set("base", baseBranch)
		query.Set("per_page", strconv.Itoa(repositoryMonitorAdoptPullRequestPageSize))
		query.Set("page", strconv.Itoa(page))
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s", baseURL, url.PathEscape(owner), url.PathEscape(repository), query.Encode())
		var pulls []repositoryMonitorAdoptPullRequestResponse
		header, err := r.repositoryMonitorGitHubGet(scanCtx, token, endpoint, &pulls)
		if err != nil {
			return nil, err
		}
		for _, pull := range pulls {
			if pull.Number <= 0 || pull.Base.Ref != baseBranch || pull.Head.Repo == nil || strings.ToLower(pull.Head.Repo.FullName) != fullName {
				continue
			}
			if strings.ToLower(strings.TrimSpace(pull.User.Login)) != forge {
				continue
			}
			if strings.HasPrefix(pull.Head.Ref, branchPrefix) || repositoryMonitorPullRequestBodyClosesIssue(pull.Body, issueNumber) {
				return &repositoryMonitorExistingPullRequest{Number: pull.Number, HTMLURL: pull.HTMLURL, Login: forge}, nil
			}
		}
		if !repositoryMonitorGitHubNextPage(header) {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("%w: adoption pull request lookup exceeded its page limit", errRepositoryMonitorAdoptRetryable)
}

func repositoryMonitorExistingPullRequestMarker(monitor *corev1alpha1.RepositoryMonitor, issueNumber, prNumber int64) string {
	return fmt.Sprintf("<!-- orka:existing-pr monitor=%s issue=%d pr=%d -->", monitor.Name, issueNumber, prNumber)
}

var errRepositoryMonitorAdoptCommentScanIncomplete = errors.New("adoption comment lookup exceeded its scan budget")

func (r *RepositoryMonitorReconciler) findExistingPullRequestComment(ctx context.Context, token, commentsURL, login, marker string) (*repositoryMonitorAdoptComment, error) {
	for page := 1; page <= repositoryMonitorAdoptMaxPages; page++ {
		var comments []struct {
			repositoryMonitorAdoptComment
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		header, err := r.repositoryMonitorGitHubGet(ctx, token, fmt.Sprintf("%s?per_page=%d&page=%d", commentsURL, repositoryMonitorAdoptPullRequestPageSize, page), &comments)
		if err != nil {
			return nil, err
		}
		for _, comment := range comments {
			firstLine, _, _ := strings.Cut(comment.Body, "\n")
			if strings.EqualFold(comment.User.Login, login) && strings.TrimSpace(firstLine) == marker {
				return &comment.repositoryMonitorAdoptComment, nil
			}
		}
		if !repositoryMonitorGitHubNextPage(header) {
			return nil, nil
		}
	}
	return nil, errRepositoryMonitorAdoptCommentScanIncomplete
}

func (r *RepositoryMonitorReconciler) claimExistingPullRequestComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, issueNumber int64, marker string, started time.Time, findComment func() (*repositoryMonitorAdoptComment, error)) (*store.GitHubMutationRecord, error) {
	var expired *store.GitHubMutationRecord
	for id := "ghmut-" + repositoryMonitorShortHash(marker); ; id = "ghmut-" + repositoryMonitorShortHash(id+"|retry") {
		existing, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, id)
		if err == nil {
			switch {
			case existing.Status == repositoryMonitorRunPhaseSucceeded:
				return nil, nil
			case existing.Status == repositoryMonitorAutomergeStateStarted && time.Since(existing.CreatedAt) < repositoryMonitorAdoptCommentLease:
				return nil, errRepositoryMonitorMutationInFlight
			case existing.Status == repositoryMonitorAutomergeStateStarted:
				expired = existing
			}
			continue
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: read adoption comment claim: %w", errRepositoryMonitorAdoptRetryable, err)
		}
		if expired != nil {
			comment, err := findComment()
			if err != nil {
				return nil, err
			}
			if comment != nil {
				return nil, r.completeExistingPullRequestComment(ctx, monitor, expired, comment)
			}
		}
		mutation := &store.GitHubMutationRecord{
			ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, MonitorGeneration: monitor.Generation,
			CommandEventID: command.ID, Operation: "create_comment", TargetKind: repositoryMonitorIssueKind, TargetNumber: issueNumber,
			Reason: repositoryMonitorExistingPullRequestReason, Actor: repositoryMonitorControllerActor,
			Status: repositoryMonitorAutomergeStateStarted, PendingAt: &started, CreatedAt: started,
		}
		if err := r.Store.CreateGitHubMutationRecord(ctx, mutation); err != nil {
			return nil, fmt.Errorf("%w: create adoption comment claim: %w", errRepositoryMonitorAdoptRetryable, err)
		}
		metrics.RecordRepositoryMonitorGitHubMutation(mutation.Operation, mutation.Status)
		return mutation, nil
	}
}

func (r *RepositoryMonitorReconciler) postExistingPullRequestComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, token, owner, repository string, issueNumber int64, pr *repositoryMonitorExistingPullRequest) error {
	marker := repositoryMonitorExistingPullRequestMarker(monitor, issueNumber, pr.Number)
	commentsURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", r.repositoryMonitorGitHubBaseURL(), url.PathEscape(owner), url.PathEscape(repository), issueNumber)
	started := time.Now()
	claimCtx, cancel := context.WithDeadline(ctx, started.Add(repositoryMonitorAdoptScanTimeout+repositoryMonitorGitHubRequestTimeout))
	defer cancel()
	findComment := sync.OnceValues(func() (*repositoryMonitorAdoptComment, error) {
		scanCtx, cancel := context.WithDeadline(ctx, started.Add(repositoryMonitorAdoptScanTimeout))
		defer cancel()
		comment, err := r.findExistingPullRequestComment(scanCtx, token, commentsURL, pr.Login, marker)
		if errors.Is(err, context.DeadlineExceeded) && scanCtx.Err() != nil && ctx.Err() == nil {
			return nil, errRepositoryMonitorAdoptCommentScanIncomplete
		}
		return comment, err
	})
	mutation, err := r.claimExistingPullRequestComment(claimCtx, monitor, command, issueNumber, marker, started, findComment)
	if err != nil || mutation == nil {
		return err
	}
	comment, err := findComment()
	if err == nil && comment == nil {
		postCtx, cancel := context.WithTimeout(claimCtx, repositoryMonitorGitHubRequestTimeout)
		defer cancel()
		comment, err = r.createExistingPullRequestComment(postCtx, token, commentsURL, marker, pr.Number)
	}
	if err == nil {
		return r.completeExistingPullRequestComment(ctx, monitor, mutation, comment)
	}
	if errors.Is(err, errRepositoryMonitorAdoptCommentOutcomeUnknown) {
		return err
	}
	mutation.Status = repositoryMonitorRunPhaseFailed
	mutation.Error = err.Error()
	if auditErr := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation); auditErr != nil {
		return fmt.Errorf("%w: update adoption comment claim: %w", errRepositoryMonitorAdoptRetryable, errors.Join(err, auditErr))
	}
	return err
}

func (r *RepositoryMonitorReconciler) completeExistingPullRequestComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, mutation *store.GitHubMutationRecord, comment *repositoryMonitorAdoptComment) error {
	mutation.Status = repositoryMonitorRunPhaseSucceeded
	mutation.GitHubURL = comment.HTMLURL
	if comment.ID > 0 {
		mutation.ExternalID = strconv.FormatInt(comment.ID, 10)
	}
	if err := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation); err != nil {
		return fmt.Errorf("%w: complete adoption comment audit: %w", errRepositoryMonitorAdoptRetryable, err)
	}
	return nil
}

var errRepositoryMonitorAdoptCommentOutcomeUnknown = errors.New("adoption comment creation outcome is unknown")

type repositoryMonitorAdoptComment struct {
	ID      int64  `json:"id"`
	HTMLURL string `json:"html_url"`
}

func (r *RepositoryMonitorReconciler) createExistingPullRequestComment(ctx context.Context, token, commentsURL, marker string, prNumber int64) (*repositoryMonitorAdoptComment, error) {
	var comment repositoryMonitorAdoptComment
	body := fmt.Sprintf("%s\nAn implementation pull request already exists: #%d", marker, prNumber)
	payload, _ := json.Marshal(map[string]string{repositoryScanPullRequestBodyField: body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, commentsURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	respBody, _, err := r.repositoryMonitorAdoptRequest(req, token, "create existing pull request comment")
	if err != nil {
		if apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); !ok || apiErr.StatusCode >= 500 || apiErr.StatusCode == http.StatusRequestTimeout {
			return nil, errors.Join(errRepositoryMonitorAdoptRetryable, errRepositoryMonitorAdoptCommentOutcomeUnknown, err)
		}
		return nil, err
	}
	_ = json.Unmarshal(respBody, &comment)
	return &comment, nil
}

func (r *RepositoryMonitorReconciler) reopenIssueAfterClosedPullRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, owner, repository string) error {
	if item.WorkflowPhase != repositoryMonitorIssuePhasePROpened || item.LinkedPRNumber <= 0 {
		return nil
	}
	token, err := r.repositoryMonitorCredentialToken(ctx, monitor, "forge credential Secret", monitor.Spec.ForgeCredentialRef)
	if errors.Is(err, errRepositoryMonitorCredentialEmpty) || apierrors.IsNotFound(err) || (err == nil && token == "") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errRepositoryMonitorAdoptRetryable, err)
	}
	var pull struct {
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", r.repositoryMonitorGitHubBaseURL(), url.PathEscape(owner), url.PathEscape(repository), item.LinkedPRNumber)
	if _, err := r.repositoryMonitorGitHubGet(ctx, token, endpoint, &pull); err != nil {
		if repositoryMonitorGitHubLookupTransient(err) {
			return err
		}
		return nil
	}
	if pull.State != "closed" || pull.Merged == nil || *pull.Merged {
		return nil
	}
	updated := *item
	updated.WorkflowPhase = repositoryMonitorIssuePhaseDiscovered
	updated.LinkedPRNumber = 0
	updated.SkipReason = ""
	updated.LastVerdict = ""
	if err := r.Store.UpsertMonitorItem(ctx, &updated); err != nil {
		return fmt.Errorf("%w: clear closed pull request: %w", errRepositoryMonitorAdoptRetryable, err)
	}
	*item = updated
	return nil
}

func (r *RepositoryMonitorReconciler) adoptExistingIssueImplementationPullRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, owner, repository, actionKind string) (bool, error) {
	token, err := r.repositoryMonitorCredentialToken(ctx, monitor, "forge credential Secret", monitor.Spec.ForgeCredentialRef)
	if errors.Is(err, errRepositoryMonitorCredentialEmpty) || apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", errRepositoryMonitorAdoptRetryable, err)
	}
	if token == "" {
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
	if err := r.finishExistingPullRequestAdoption(ctx, monitor, run, command, item, actionKind, pr); err != nil {
		return false, fmt.Errorf("%w: persist adopted pull request: %w", errRepositoryMonitorAdoptRetryable, err)
	}
	return true, nil
}

func (r *RepositoryMonitorReconciler) finishExistingPullRequestAdoption(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, actionKind string, pr *repositoryMonitorExistingPullRequest) error {
	if err := r.queueRepositoryMonitorLinkedPullRequest(ctx, monitor, pr.Number); err != nil {
		return err
	}
	updated := *item
	updated.LinkedPRNumber = pr.Number
	updated.WorkflowPhase = repositoryMonitorIssuePhasePROpened
	updated.SkipReason = ""
	updated.LastVerdict = repositoryMonitorRunPhaseSucceeded
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, actionKind, repositoryMonitorWorkActionStatusSucceeded, updated.WorkflowPhase, "", repositoryMonitorExistingPullRequestReason); err != nil {
		return err
	}
	if err := r.recordRepositoryMonitorPrerequisiteImplementState(ctx, monitor, run, command, &updated, repositoryMonitorWorkActionStatusSucceeded, updated.WorkflowPhase, "", repositoryMonitorExistingPullRequestReason); err != nil {
		return err
	}
	if err := r.recordExistingPullRequestAdoption(ctx, monitor, run, item, actionKind, pr); err != nil {
		return err
	}
	if err := r.Store.UpsertMonitorItem(ctx, &updated); err != nil {
		return err
	}
	*item = updated
	return nil
}

func (r *RepositoryMonitorReconciler) recordExistingPullRequestAdoption(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, item *store.MonitorItem, actionKind string, pr *repositoryMonitorExistingPullRequest) error {
	metadata, err := json.Marshal(map[string]any{repositoryMonitorEventActionKindKey: actionKind, "pullRequest": pr.Number, "pullRequestURL": pr.HTMLURL})
	if err != nil {
		return err
	}
	err = r.Store.CreateMonitorEvent(ctx, &store.MonitorEvent{
		ID:               "mevt-" + repositoryMonitorShortHash(run.ID+"|"+repositoryMonitorExistingPullRequestEvent+"|"+strconv.FormatInt(pr.Number, 10)),
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID,
		ItemKind: repositoryMonitorIssueKind, ItemNumber: item.Number, ItemSHA: item.SnapshotDigest,
		EventType: repositoryMonitorExistingPullRequestEvent, Actor: controllerNameValue,
		Summary: fmt.Sprintf("Issue #%d already has implementation pull request #%d", item.Number, pr.Number), MetadataJSON: string(metadata),
	})
	if repositoryMonitorDuplicateCreate(err) {
		return nil
	}
	return err
}

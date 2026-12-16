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
	"slices"
	"strconv"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var repositoryMonitorAddressedNote = regexp.MustCompile("^(?:✅ Addressed in `|(?:<a href=\"[^\"]+\">)?<img alt=\"Fixed\"[^>]*>(?:</a>)? in `|\\*\\*Fixed\\*\\* in `)")

const repositoryMonitorGraphQLNumberVariable = "number"

var repositoryMonitorInlineFindingMarker = regexp.MustCompile(`<!-- orka:repo-monitor-inline review=\S+ finding=(f-[0-9a-f]+) -->`)

type repositoryMonitorReviewComment struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	InReplyTo int64  `json:"in_reply_to_id"`
}

func (r *RepositoryMonitorReconciler) markRepositoryMonitorFixedFindingThreads(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord) error {
	if r.Store == nil || !monitor.Spec.Review.Publish.Enabled || record == nil || !repositoryMonitorReviewVerdictMarksHeadFresh(record.Verdict) {
		return nil
	}
	fixed, err := r.repositoryMonitorUnmarkedFixedFindings(ctx, monitor, record)
	if err != nil || len(fixed) == 0 {
		return err
	}
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return err
	}
	owner, repository, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		return err
	}
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, item.Number)
	if err != nil || !repositoryMonitorPullRequestThreadsMarkable(monitor, *current, record) {
		return err
	}
	targets, err := r.repositoryMonitorFixedFindingComments(ctx, monitor, owner, repository, token, item.Number, fixed)
	if err != nil || len(targets) == 0 {
		return err
	}
	threads, err := r.listRepositoryMonitorReviewThreads(ctx, owner, repository, token, item.Number)
	if err != nil {
		return err
	}
	note := r.commentArt().badge(repositoryMonitorBadgeFixed) + " in `" + shortRepositoryMonitorHead(record.HeadSHA) + "`.\n\n"
	for _, target := range targets {
		if err := r.markRepositoryMonitorFindingAddressed(ctx, monitor, item.Number, record, target, threads, owner, repository, token, note); err != nil {
			return err
		}
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorUnmarkedFixedFindings(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (map[string]bool, error) {
	restricted := !monitor.Spec.Review.Publish.PostSecuritySensitive
	if restricted &&
		(strings.EqualFold(strings.TrimSpace(record.SecurityStatus), repositoryMonitorReviewVerdictSecuritySensitive) ||
			strings.EqualFold(strings.TrimSpace(record.Verdict), repositoryMonitorReviewVerdictSecuritySensitive)) {
		return nil, nil
	}
	findings, err := repositoryMonitorReviewFindingsFromRecord(record)
	if err != nil {
		return nil, nil //nolint:nilerr // An unreadable record has no findings to mark.
	}
	fixed := map[string]bool{}
	for _, finding := range findings {
		if finding.SecuritySensitive && restricted {
			continue
		}
		if finding.Status == repositoryMonitorFindingStatusFixed && finding.ResolvedHead == record.HeadSHA && finding.ID != "" {
			fixed[finding.ID] = true
		}
	}
	for id := range fixed {
		mutation, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, repositoryMonitorFindingAddressedMutationID(record, id))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && mutation.Status == repositoryMonitorRunPhaseSucceeded {
			delete(fixed, id)
		}
	}
	return fixed, nil
}

func repositoryMonitorPullRequestThreadsMarkable(monitor *corev1alpha1.RepositoryMonitor, current repositoryMonitorPullRequest, record *store.ReviewRecord) bool {
	return strings.EqualFold(strings.TrimSpace(current.State), repositoryMonitorItemStateOpen) &&
		strings.TrimSpace(current.BaseBranch) == effectiveRepositoryMonitorBranch(monitor) &&
		strings.TrimSpace(current.HeadSHA) == record.HeadSHA &&
		(!current.Draft || monitor.Spec.Targets.PullRequests.IncludeDrafts) &&
		repositoryMonitorBlockedLabel(monitor.Spec, current.Labels) == "" &&
		repositoryMonitorPullRequestReviewed(monitor.Spec, current)
}

type repositoryMonitorFindingComment struct {
	findingID string
	comment   repositoryMonitorReviewComment
}

func (r *RepositoryMonitorReconciler) repositoryMonitorFixedFindingComments(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository, token string, number int64, fixed map[string]bool) ([]repositoryMonitorFindingComment, error) {
	var publishes []store.ReviewPublishRecord
	for cursor := ""; ; {
		page, next, err := r.Store.ListReviewPublishRecords(ctx, store.ReviewPublishRecordFilter{
			Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: number, Phase: repositoryMonitorPublishPhaseSucceeded, Limit: 100, Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		publishes = append(publishes, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	var targets []repositoryMonitorFindingComment
	found := map[string]bool{}
	for _, publish := range publishes {
		if len(found) == len(fixed) {
			break
		}
		if publish.InlineCommentCount == 0 {
			continue
		}
		reviewID, err := strconv.ParseInt(strings.TrimSpace(publish.GitHubReviewID), 10, 64)
		if err != nil || reviewID <= 0 {
			continue
		}
		comments, err := r.listRepositoryMonitorReviewComments(ctx, owner, repository, token, number, reviewID)
		if err != nil {
			return nil, err
		}
		for _, comment := range comments {
			if findingID := repositoryMonitorRootFindingID(comment); fixed[findingID] && !found[findingID] {
				found[findingID] = true
				targets = append(targets, repositoryMonitorFindingComment{findingID: findingID, comment: comment})
			}
		}
	}
	return targets, nil
}

func repositoryMonitorRootFindingID(comment repositoryMonitorReviewComment) string {
	if comment.ID > 0 && comment.InReplyTo == 0 {
		if match := repositoryMonitorInlineFindingMarker.FindStringSubmatch(comment.Body); match != nil {
			return match[1]
		}
	}
	return ""
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewThreadLinks(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord, reviewID int64, hasInline bool, findings []repositoryMonitorReviewFinding, owner, repository, token string) (repositoryMonitorReviewLinks, error) {
	links := r.repositoryMonitorReviewLinks(owner, repository, record.HeadSHA)
	links.threads = make(map[string]string)
	current := make(map[string]bool)
	historical := make(map[string]bool)
	for _, finding := range findings {
		if finding.ID == "" || (finding.SecuritySensitive && !monitor.Spec.Review.Publish.PostSecuritySensitive) {
			continue
		}
		current[finding.ID] = true
		if finding.ResolvedHead == record.HeadSHA || (repositoryMonitorFindingOpen(finding) && finding.FirstHead != "" && finding.FirstHead != record.HeadSHA) {
			historical[finding.ID] = true
		}
	}
	threadURL := func(commentID int64) string {
		return fmt.Sprintf("%s/pull/%d#discussion_r%d", links.repo, item.Number, commentID)
	}
	if hasInline && len(current) > 0 {
		comments, err := r.listRepositoryMonitorReviewComments(ctx, owner, repository, token, item.Number, reviewID)
		if err != nil {
			return links, err
		}
		for _, comment := range comments {
			if id := repositoryMonitorRootFindingID(comment); current[id] && links.threads[id] == "" {
				links.threads[id] = threadURL(comment.ID)
				delete(historical, id)
			}
		}
	}
	if len(historical) > 0 && r.Store != nil {
		comments, err := r.repositoryMonitorFixedFindingComments(ctx, monitor, owner, repository, token, item.Number, historical)
		if err != nil {
			return links, err
		}
		for _, target := range comments {
			links.threads[target.findingID] = threadURL(target.comment.ID)
		}
	}
	return links, nil
}

func (r *RepositoryMonitorReconciler) markRepositoryMonitorFindingAddressed(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, record *store.ReviewRecord, target repositoryMonitorFindingComment, threads map[int64]repositoryMonitorReviewThread, owner, repository, token, note string) error {
	mutationID := repositoryMonitorFindingAddressedMutationID(record, target.findingID)
	mutation, _, err := r.beginRepositoryMonitorGitHubMutation(ctx, monitor, &store.GitHubMutationRecord{ID: mutationID, Operation: "mark_finding_addressed", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: record.HeadSHA, Reason: target.findingID, ExternalID: strconv.FormatInt(target.comment.ID, 10)})
	if err != nil {
		return err
	}
	if mutation.Status == repositoryMonitorRunPhaseSucceeded {
		return nil
	}
	markErr := func() error {
		if !repositoryMonitorAddressedNote.MatchString(target.comment.Body) {
			if err := r.updateRepositoryMonitorReviewComment(ctx, owner, repository, token, target.comment.ID, note+target.comment.Body); err != nil {
				return err
			}
		}
		if thread, ok := threads[target.comment.ID]; ok && !thread.resolved {
			return r.resolveRepositoryMonitorReviewThread(ctx, token, thread.id)
		}
		return nil
	}()
	mutation.Status, mutation.Error = repositoryMonitorRunPhaseSucceeded, ""
	if markErr != nil {
		mutation.Status, mutation.Error = repositoryMonitorRunPhaseFailed, markErr.Error()
	}
	if err := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation); err != nil {
		return err
	}
	return markErr
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorReviewComments(ctx context.Context, owner, repository, token string, number, reviewID int64) ([]repositoryMonitorReviewComment, error) {
	var all []repositoryMonitorReviewComment
	baseURL := repositoryMonitorGitHubBaseURL(r)
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews/%d/comments?per_page=%d&page=%d", baseURL, url.PathEscape(owner), url.PathEscape(repository), number, reviewID, repositoryMonitorGitHubPerPage, page)
		var comments []repositoryMonitorReviewComment
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &comments); err != nil {
			return nil, err
		}
		all = append(all, comments...)
		if len(comments) < repositoryMonitorGitHubPerPage {
			return all, nil
		}
	}
}

func (r *RepositoryMonitorReconciler) updateRepositoryMonitorReviewComment(ctx context.Context, owner, repository, token string, commentID int64, body string) error {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/comments/%d", repositoryMonitorGitHubBaseURL(r), url.PathEscape(owner), url.PathEscape(repository), commentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return fmt.Errorf("GitHub review comment update request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	respBody, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &repositoryMonitorGitHubAPIError{Operation: "review comment update request", StatusCode: resp.StatusCode, Body: string(respBody)}
	}
	return nil
}

type repositoryMonitorReviewThread struct {
	id       string
	resolved bool
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorReviewThreads(ctx context.Context, owner, repository, token string, number int64) (map[int64]repositoryMonitorReviewThread, error) {
	const query = `query($owner:String!,$name:String!,$number:Int!,$after:String) {
 repository(owner:$owner,name:$name) { pullRequest(number:$number) {
  reviewThreads(first:100, after:$after) { nodes { id isResolved comments(first:1) { nodes { databaseId } } } pageInfo { hasNextPage endCursor } }
 } }
}`
	threads := map[int64]repositoryMonitorReviewThread{}
	var after any
	for {
		var response struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID         string `json:"id"`
							IsResolved bool   `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
									DatabaseID int64 `json:"databaseId"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := r.repositoryMonitorGitHubGraphQL(ctx, token, query, map[string]any{"owner": owner, "name": repository, repositoryMonitorGraphQLNumberVariable: number, "after": after}, &response); err != nil {
			return nil, err
		}
		page := response.Repository.PullRequest.ReviewThreads
		for _, node := range page.Nodes {
			if len(node.Comments.Nodes) > 0 {
				threads[node.Comments.Nodes[0].DatabaseID] = repositoryMonitorReviewThread{id: node.ID, resolved: node.IsResolved}
			}
		}
		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" {
			return threads, nil
		}
		after = page.PageInfo.EndCursor
	}
}

func (r *RepositoryMonitorReconciler) resolveRepositoryMonitorReviewThread(ctx context.Context, token, threadID string) error {
	const mutation = `mutation($thread:ID!) { resolveReviewThread(input:{threadId:$thread}) { thread { id isResolved } } }`
	var response struct {
		ResolveReviewThread struct {
			Thread struct {
				IsResolved bool `json:"isResolved"`
			} `json:"thread"`
		} `json:"resolveReviewThread"`
	}
	if err := r.repositoryMonitorGitHubGraphQL(ctx, token, mutation, map[string]any{"thread": threadID}, &response); err != nil {
		return err
	}
	if !response.ResolveReviewThread.Thread.IsResolved {
		return fmt.Errorf("GitHub did not resolve review thread %s", threadID)
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGitHubGraphQL(ctx context.Context, token, query string, variables map[string]any, out any) error {
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, repositoryMonitorGitHubBaseURL(r)+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	repositoryMonitorSetGitHubHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := repositoryMonitorHTTPClient(r).Do(req)
	if err != nil {
		return fmt.Errorf("GitHub GraphQL request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &repositoryMonitorGitHubAPIError{Operation: "GraphQL request", StatusCode: resp.StatusCode, Body: string(body)}
	}
	var decoded struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return fmt.Errorf("failed to parse GitHub GraphQL response: %w", err)
	}
	if len(decoded.Errors) > 0 {
		return &repositoryMonitorGraphQLError{Type: decoded.Errors[0].Type, Message: decoded.Errors[0].Message}
	}
	return json.Unmarshal(decoded.Data, out)
}

func repositoryMonitorGitHubBaseURL(r *RepositoryMonitorReconciler) string {
	if baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/"); baseURL != "" {
		return baseURL
	}
	return repositoryMonitorDefaultGitHubAPIBaseURL
}

func (r *RepositoryMonitorReconciler) markRepositoryMonitorFixedFindingThreadsBestEffort(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord) {
	markErr := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, record)
	if markErr != nil {
		log.FromContext(ctx).Info("could not mark fixed finding threads", "pr", item.Number, "review", record.ID, "error", markErr.Error())
	}
	if err := r.recordRepositoryMonitorFindingThreadMarking(ctx, monitor, record, markErr); err != nil {
		log.FromContext(ctx).Info("could not record fixed finding thread marking", "pr", item.Number, "review", record.ID, "error", err.Error())
	}
}

const (
	repositoryMonitorFindingThreadRetryWindow    = time.Hour
	repositoryMonitorFindingThreadRetryInterval  = 5 * time.Minute
	repositoryMonitorOperationMarkFindingThreads = "mark_finding_threads"
)

func repositoryMonitorFindingThreadMarkingID(record *store.ReviewRecord) string {
	return "ghmut-" + repositoryMonitorShortHash(record.MonitorNamespace+"|"+record.MonitorName+"|"+record.ID+"|mark-finding-threads")
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorFindingThreadMarking(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord, markErr error) error {
	if r.Store == nil || record == nil {
		return nil
	}
	id := repositoryMonitorFindingThreadMarkingID(record)
	attempt, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if markErr == nil {
		if err != nil || attempt.Status == repositoryMonitorRunPhaseSucceeded {
			return nil
		}
		attempt.Status, attempt.Error = repositoryMonitorRunPhaseSucceeded, ""
		return r.updateRepositoryMonitorGitHubMutation(ctx, monitor, attempt)
	}
	now := time.Now()
	if err != nil {
		return r.recordRepositoryMonitorGitHubMutation(ctx, monitor, &store.GitHubMutationRecord{
			ID: id, Operation: repositoryMonitorOperationMarkFindingThreads, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: record.Number, TargetSHA: record.HeadSHA,
			Reason: record.ID, Status: repositoryMonitorRunPhaseFailed, Error: markErr.Error(), PendingAt: &now,
		})
	}
	attempt.Status, attempt.Error, attempt.PendingAt = repositoryMonitorRunPhaseFailed, markErr.Error(), &now
	return r.updateRepositoryMonitorGitHubMutation(ctx, monitor, attempt)
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorFindingThreadMarking(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) error {
	if r.Store == nil || item == nil || strings.TrimSpace(item.LastReviewID) == "" || !monitor.Spec.Review.Publish.Enabled {
		return nil
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.HeadSHA != item.HeadSHA || time.Since(record.CreatedAt) > repositoryMonitorFindingThreadRetryWindow {
		return nil
	}
	attempt, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, repositoryMonitorFindingThreadMarkingID(record))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if attempt.Status != repositoryMonitorRunPhaseFailed || attempt.PendingAt != nil && time.Since(*attempt.PendingAt) < repositoryMonitorFindingThreadRetryInterval {
		return nil
	}
	r.markRepositoryMonitorFixedFindingThreadsBestEffort(ctx, monitor, item, record)
	return nil
}

const (
	repositoryMonitorSkipReasonPublishedOnGitHub = "already_published_on_github"
	repositoryMonitorGraphQLIDsVariable          = "ids"
)

var (
	repositoryMonitorReviewVerdictMarkerRegex = regexp.MustCompile(`\A<!-- orka:review-verdict ([a-z_]+) -->\n`)
	repositoryMonitorReviewVerdictLineRegex   = regexp.MustCompile(`\A## Orka review\n\n\*\*Verdict:\*\*[ \t]*([a-z_]+)\b`)
)

func repositoryMonitorReviewAuthoredByBot(review repositoryMonitorPullRequestReviewResponse) bool {
	if review.User == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(review.User.Type), "Bot")
}

func repositoryMonitorReviewSubmitted(review repositoryMonitorPullRequestReviewResponse) bool {
	switch strings.ToUpper(strings.TrimSpace(review.State)) {
	case "COMMENTED", "CHANGES_REQUESTED", "APPROVED":
		return true
	default:
		return false
	}
}

func repositoryMonitorSameHeadReviewCandidates(reviews []repositoryMonitorPullRequestReviewResponse, markerPrefix string) []repositoryMonitorPullRequestReviewResponse {
	var candidates []repositoryMonitorPullRequestReviewResponse
	for _, review := range slices.Backward(reviews) {
		if !repositoryMonitorReviewAuthoredByBot(review) || !strings.Contains(review.Body, markerPrefix) {
			continue
		}
		if !repositoryMonitorReviewSubmitted(review) {
			continue
		}
		candidates = append(candidates, review)
	}
	return candidates
}

func (r *RepositoryMonitorReconciler) newestRepositoryMonitorOwnReview(ctx context.Context, token string, candidates []repositoryMonitorPullRequestReviewResponse) (*repositoryMonitorPullRequestReviewResponse, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(candidates))
	for _, review := range candidates {
		id := strings.TrimSpace(review.NodeID)
		if id == "" {
			return nil, fmt.Errorf("GitHub review %d has no node ID", review.ID)
		}
		ids = append(ids, id)
	}
	const query = `query($ids:[ID!]!) { nodes(ids:$ids) { ... on PullRequestReview { id viewerDidAuthor } } }`
	var response struct {
		Nodes []*struct {
			ID              string `json:"id"`
			ViewerDidAuthor bool   `json:"viewerDidAuthor"`
		} `json:"nodes"`
	}
	if err := r.repositoryMonitorGitHubGraphQL(ctx, token, query, map[string]any{repositoryMonitorGraphQLIDsVariable: ids}, &response); err != nil {
		return nil, err
	}
	if len(response.Nodes) != len(ids) {
		return nil, fmt.Errorf("GitHub resolved %d of %d reviews", len(response.Nodes), len(ids))
	}
	for i, node := range response.Nodes {
		if node == nil || node.ID != ids[i] {
			return nil, fmt.Errorf("GitHub did not resolve review %d", candidates[i].ID)
		}
	}
	for i, node := range response.Nodes {
		if node.ViewerDidAuthor {
			return &candidates[i], nil
		}
	}
	return nil, nil
}

func repositoryMonitorExtractVerdictFromReviewBody(body string) string {
	body = strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), repositoryMonitorUpdatedReviewNote)
	match := repositoryMonitorReviewVerdictMarkerRegex.FindStringSubmatch(body)
	if match == nil {
		match = repositoryMonitorReviewVerdictLineRegex.FindStringSubmatch(body)
	}
	if len(match) < 2 {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(match[1])) {
	case repositoryMonitorReviewVerdictPassed:
		return repositoryMonitorReviewVerdictPassed
	case repositoryMonitorReviewVerdictNeedsChanges:
		return repositoryMonitorReviewVerdictNeedsChanges
	case repositoryMonitorReviewVerdictNeedsHuman:
		return repositoryMonitorReviewVerdictNeedsHuman
	case repositoryMonitorReviewVerdictSecuritySensitive:
		return repositoryMonitorReviewVerdictSecuritySensitive
	default:
		return ""
	}
}

func (r *RepositoryMonitorReconciler) checkRepositoryMonitorPublishedSameHeadOnGitHub(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	run *store.MonitorRun,
	owner, repository, token string,
	pr repositoryMonitorPullRequest,
	item *store.MonitorItem,
) (bool, error) {
	if r.Store == nil || monitor == nil || item == nil || !monitor.Spec.Review.Publish.Enabled {
		return false, nil
	}
	if effectiveRepositoryMonitorPublishSameHeadPolicy(monitor.Spec.Review.Publish) != repositoryMonitorPublishSameHeadPolicySkip {
		return false, nil
	}
	if strings.TrimSpace(pr.HeadSHA) == "" {
		return false, nil
	}
	records, _, err := r.listRepositoryMonitorReviewHistory(ctx, store.ReviewRecordFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Kind:        repositoryMonitorPullRequestKind,
		Number:      pr.Number,
		HeadSHA:     pr.HeadSHA,
		Limit:       1,
	})
	if err != nil {
		return false, err
	}
	if len(records) > 0 {
		return false, nil
	}
	published, err := r.repositoryMonitorSucceededReviewPublishRecord(ctx, monitor, item, pr.HeadSHA)
	if err != nil {
		return false, err
	}
	if published != nil {
		return false, nil
	}

	reviews, err := r.listRepositoryMonitorPullRequestReviews(ctx, owner, repository, token, pr.Number)
	if err != nil {
		log.FromContext(ctx).Info("could not list pull request reviews for same-head check", "pr", pr.Number, "head", pr.HeadSHA, "error", err.Error())
		return false, nil
	}
	markerPrefix := repositoryMonitorReviewMarkerPrefix(monitor, pr.Number, pr.HeadSHA)
	matched, err := r.newestRepositoryMonitorOwnReview(ctx, token, repositoryMonitorSameHeadReviewCandidates(reviews, markerPrefix))
	if err != nil {
		log.FromContext(ctx).Info("could not confirm the author of pull request reviews for same-head check", "pr", pr.Number, "head", pr.HeadSHA, "error", err.Error())
		return false, nil
	}
	if matched == nil {
		return false, nil
	}

	verdict := repositoryMonitorExtractVerdictFromReviewBody(matched.Body)
	if verdict == "" || verdict == repositoryMonitorReviewVerdictPassed {
		return false, nil
	}

	now := time.Now()
	importKey := fmt.Sprintf("%s|%s|%d|%s|%d", monitor.Namespace, monitor.Name, pr.Number, pr.HeadSHA, matched.ID)
	publishID := "monpub-gh-" + repositoryMonitorShortHash(importKey)
	reviewRecordID := "rev-gh-" + repositoryMonitorShortHash(importKey)
	reviewRecord := &store.ReviewRecord{
		ID:               reviewRecordID,
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Kind:             repositoryMonitorPullRequestKind,
		Number:           pr.Number,
		HeadSHA:          pr.HeadSHA,
		Verdict:          verdict,
		Repairable:       false,
		ValidationImage:  strings.TrimSpace(monitor.Spec.Validation.Image),
		FindingsJSON:     "[]",
		Summary:          "Imported from an existing Orka review on GitHub.",
		GitHubReviewID:   strconv.FormatInt(matched.ID, 10),
		CreatedAt:        now,
	}
	if err := r.Store.CreateReviewRecord(ctx, reviewRecord); err != nil && !store.IsDuplicateCreate(err) {
		return false, err
	}
	pubRecord := &store.ReviewPublishRecord{
		ID:               publishID,
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		ItemKind:         repositoryMonitorPullRequestKind,
		ItemNumber:       pr.Number,
		HeadSHA:          pr.HeadSHA,
		RunID:            run.ID,
		ReviewRecordID:   reviewRecordID,
		Event:            repositoryMonitorPublishEventComment,
		Phase:            repositoryMonitorPublishPhaseSucceeded,
		GitHubReviewID:   strconv.FormatInt(matched.ID, 10),
		GitHubReviewURL:  matched.HTMLURL,
		BodyDigest:       repositoryMonitorBodyDigest(matched.Body),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := r.Store.CreateReviewPublishRecord(ctx, pubRecord); err != nil && !isPublishRecordUniqueConflict(err) {
		return false, err
	}

	item.LastReviewedHeadSHA = pr.HeadSHA
	item.LastReviewID = reviewRecordID
	item.LastVerdict = verdict
	item.LastPublishID = publishID
	item.LastPublishPhase = repositoryMonitorPublishPhaseSucceeded
	item.LastPublishURL = matched.HTMLURL
	item.SkipReason = repositoryMonitorSkipReasonPublishedOnGitHub
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return false, err
	}
	if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, "review_imported_from_github", fmt.Sprintf("Pull request #%d head %s already has this monitor's Orka review (%s); skipping duplicate review task", pr.Number, shortRepositoryMonitorHead(pr.HeadSHA), verdict), map[string]any{
		"matchedReviewID": strconv.FormatInt(matched.ID, 10),
		"verdict":         verdict,
		"publishID":       publishID,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func repositoryMonitorFindingAddressedMutationID(record *store.ReviewRecord, findingID string) string {
	key := strings.Join([]string{record.MonitorNamespace, record.MonitorName, strconv.FormatInt(record.Number, 10), findingID, record.HeadSHA, "addressed"}, "|")
	return "ghmut-" + repositoryMonitorShortHash(key)
}

const (
	repositoryMonitorFindingDedupeOutcome        = "deduplicated"
	repositoryMonitorFindingDedupeEventType      = "review_inline_finding_deduplicated"
	repositoryMonitorFindingDedupeSourceOrka     = "orka"
	repositoryMonitorFindingDedupeMaxTitleRunes  = 240
	repositoryMonitorFindingDedupeReasonID       = "orka_finding_id"
	repositoryMonitorFindingDedupeReasonPosition = "orka_same_title_and_line"
)

type repositoryMonitorFindingThreadDuplicate struct {
	FindingID        string
	File             string
	Line             int64
	Priority         string
	Title            string
	ExistingThreadID string
	ExistingSource   string
	ExistingAuthor   string
	ExistingLine     int64
	MatchReason      string
}

type repositoryMonitorThreadIndexEntry struct {
	threadID  string
	author    string
	findingID string
	line      int64
	titleNorm string
}

var repositoryMonitorDedupeInlineTitle = regexp.MustCompile(`^(?:(?:<a href="[^"]+">)?<img alt="P[0-3]"[^>]*>(?:</a>)?\s*\*\*|\*\*P[0-3?]:\s*)(.+)\*\*`)

func repositoryMonitorNormalizeThreadPath(path string) string {
	path = strings.TrimSpace(path)
	path = strings.TrimPrefix(path, "./")
	return strings.TrimPrefix(path, "/")
}

func repositoryMonitorParseExistingReviewThreadsForDedupe(rawThreads []repositoryMonitorRawExternalThread) map[string][]repositoryMonitorThreadIndexEntry {
	byPath := map[string][]repositoryMonitorThreadIndexEntry{}
	for _, raw := range rawThreads {
		if raw.IsResolved || raw.IsOutdated || strings.TrimSpace(raw.ID) == "" || len(raw.Comments) == 0 {
			continue
		}
		path := repositoryMonitorNormalizeThreadPath(raw.Path)
		if path == "" || raw.Line <= 0 {
			continue
		}
		root := raw.Comments[0]
		body := strings.TrimSpace(root.Body)
		match := repositoryMonitorInlineFindingMarker.FindStringSubmatch(body)
		if len(match) < 2 {
			continue
		}
		cleanBody := strings.TrimSpace(repositoryMonitorInlineFindingMarker.ReplaceAllString(body, ""))
		if repositoryMonitorAddressedNote.MatchString(cleanBody) {
			if _, after, ok := strings.Cut(cleanBody, "\n\n"); ok {
				cleanBody = strings.TrimSpace(after)
			}
		}
		titleNorm := ""
		firstLine, _, _ := strings.Cut(cleanBody, "\n")
		if titleMatch := repositoryMonitorDedupeInlineTitle.FindStringSubmatch(strings.TrimSpace(firstLine)); len(titleMatch) >= 2 {
			titleNorm = repositoryMonitorNormalizedFindingText(boundedString(titleMatch[1], repositoryMonitorFindingDedupeMaxTitleRunes))
		}
		byPath[path] = append(byPath[path], repositoryMonitorThreadIndexEntry{
			threadID:  strings.TrimSpace(raw.ID),
			author:    strings.TrimSpace(root.Author),
			findingID: match[1],
			line:      int64(raw.Line),
			titleNorm: titleNorm,
		})
	}
	return byPath
}

func repositoryMonitorMatchFindingAgainstOpenThread(finding repositoryMonitorReviewFinding, candidates []repositoryMonitorThreadIndexEntry) (repositoryMonitorThreadIndexEntry, string, bool) {
	titleNorm := repositoryMonitorNormalizedFindingText(boundedString(sanitizeRepositoryMonitorPublishedText(repositoryMonitorOneLine(firstNonEmptyString(finding.Title, "Orka finding")), repositoryMonitorFindingDedupeMaxTitleRunes), repositoryMonitorFindingDedupeMaxTitleRunes))
	for _, cand := range candidates {
		if finding.ID != "" && finding.ID == cand.findingID && finding.Line == cand.line {
			return cand, repositoryMonitorFindingDedupeReasonID, true
		}
		if titleNorm != "" && titleNorm == cand.titleNorm && finding.Line == cand.line {
			return cand, repositoryMonitorFindingDedupeReasonPosition, true
		}
	}
	return repositoryMonitorThreadIndexEntry{}, "", false
}

var repositoryMonitorInlineFindingMarkerParts = regexp.MustCompile(`<!-- orka:repo-monitor-inline review=(\S+) finding=(f-[0-9a-f]+) -->`)

func (r *RepositoryMonitorReconciler) repositoryMonitorStoreBackedInlineThreads(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	item *store.MonitorItem,
	rawThreads []repositoryMonitorRawExternalThread,
) ([]repositoryMonitorRawExternalThread, error) {
	if r.Store == nil || monitor == nil || item == nil {
		return nil, nil
	}
	findingsByReview := map[string]map[string]struct{}{}
	backed := make([]repositoryMonitorRawExternalThread, 0, len(rawThreads))
	for _, raw := range rawThreads {
		if len(raw.Comments) == 0 {
			continue
		}
		match := repositoryMonitorInlineFindingMarkerParts.FindStringSubmatch(raw.Comments[0].Body)
		if len(match) < 3 {
			continue
		}
		reviewID, findingID := match[1], match[2]
		findings, seen := findingsByReview[reviewID]
		if !seen {
			findings = map[string]struct{}{}
			record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, reviewID)
			switch {
			case errors.Is(err, store.ErrNotFound):
			case err != nil:
				return nil, err
			case record.MonitorName == monitor.Name && record.Number == item.Number:
				if parsed, parseErr := repositoryMonitorReviewFindingsFromRecord(record); parseErr == nil {
					for _, finding := range parsed {
						findings[finding.ID] = struct{}{}
					}
				}
			}
			findingsByReview[reviewID] = findings
		}
		if _, ok := findings[findingID]; ok {
			backed = append(backed, raw)
		}
	}
	return backed, nil
}

func repositoryMonitorDeduplicateInlineFindings(
	findings []repositoryMonitorReviewFinding,
	rawThreads []repositoryMonitorRawExternalThread,
) ([]repositoryMonitorReviewFinding, []repositoryMonitorFindingThreadDuplicate) {
	if len(findings) == 0 || len(rawThreads) == 0 {
		return findings, nil
	}
	index := repositoryMonitorParseExistingReviewThreadsForDedupe(rawThreads)
	if len(index) == 0 {
		return findings, nil
	}
	kept := make([]repositoryMonitorReviewFinding, 0, len(findings))
	var duplicates []repositoryMonitorFindingThreadDuplicate
	for _, finding := range findings {
		path := repositoryMonitorNormalizeThreadPath(finding.File)
		if path == "" || finding.Line <= 0 {
			kept = append(kept, finding)
			continue
		}
		if matched, reason, ok := repositoryMonitorMatchFindingAgainstOpenThread(finding, index[path]); ok {
			duplicates = append(duplicates, repositoryMonitorFindingThreadDuplicate{
				FindingID:        finding.ID,
				File:             path,
				Line:             finding.Line,
				Priority:         finding.Priority,
				Title:            finding.Title,
				ExistingThreadID: matched.threadID,
				ExistingSource:   repositoryMonitorFindingDedupeSourceOrka,
				ExistingAuthor:   matched.author,
				ExistingLine:     matched.line,
				MatchReason:      reason,
			})
			continue
		}
		kept = append(kept, finding)
	}
	return kept, duplicates
}

func (r *RepositoryMonitorReconciler) deduplicateRepositoryMonitorInlineFindings(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	item *store.MonitorItem,
	task *corev1alpha1.Task,
	record *store.ReviewRecord,
	owner, repository, token string,
	candidates []repositoryMonitorReviewFinding,
) ([]repositoryMonitorReviewFinding, []repositoryMonitorFindingThreadDuplicate) {
	if len(candidates) == 0 {
		return candidates, nil
	}
	rawThreads, err := r.listRepositoryMonitorExternalReviewThreadsRaw(ctx, owner, repository, token, item.Number)
	if err != nil {
		log.FromContext(ctx).Info("could not list existing review threads for inline deduplication", "pr", item.Number, "review", record.ID, "error", err.Error())
		return candidates, nil
	}
	rawThreads, err = r.repositoryMonitorStoreBackedInlineThreads(ctx, monitor, item, rawThreads)
	if err != nil {
		log.FromContext(ctx).Info("could not verify existing Orka review threads for inline deduplication", "pr", item.Number, "review", record.ID, "error", err.Error())
		return candidates, nil
	}
	kept, duplicates := repositoryMonitorDeduplicateInlineFindings(candidates, rawThreads)
	r.recordRepositoryMonitorFindingThreadDuplicates(ctx, monitor, item, task, record, duplicates)
	return kept, duplicates
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorFindingThreadDuplicates(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	item *store.MonitorItem,
	task *corev1alpha1.Task,
	record *store.ReviewRecord,
	duplicates []repositoryMonitorFindingThreadDuplicate,
) {
	if len(duplicates) == 0 {
		return
	}
	logger := log.FromContext(ctx)
	counts := map[string]int{}
	for _, dup := range duplicates {
		counts[repositoryMonitorFindingMetricPriority(dup.Priority)]++
		if r.Store == nil || monitor == nil || item == nil || record == nil {
			continue
		}
		summary := fmt.Sprintf("Suppressed duplicate inline finding on %s:%d (matched existing %s thread %s)", dup.File, dup.Line, dup.ExistingSource, dup.ExistingThreadID)
		if err := r.createMonitorEvent(ctx, monitor, repositoryMonitorReviewRunID(task), repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, repositoryMonitorFindingDedupeEventType, summary, map[string]any{
			eventReviewIDField: record.ID,
			"findingID":        dup.FindingID,
			"file":             dup.File,
			"line":             dup.Line,
			"priority":         dup.Priority,
			"existingThreadID": dup.ExistingThreadID,
			"existingSource":   dup.ExistingSource,
			"existingAuthor":   dup.ExistingAuthor,
			"existingLine":     dup.ExistingLine,
			"matchReason":      dup.MatchReason,
		}); err != nil {
			logger.Info("could not record deduplicated finding audit event", "pr", item.Number, "review", record.ID, "finding", dup.FindingID, "error", err.Error())
		}
	}
	for priority, count := range counts {
		metrics.RecordRepositoryMonitorReviewFindings(priority, repositoryMonitorFindingDedupeOutcome, count)
	}
}

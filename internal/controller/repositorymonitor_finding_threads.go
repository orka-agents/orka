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
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const repositoryMonitorAddressedPrefix = "✅ Addressed in `"

const repositoryMonitorGraphQLNumberVariable = "number"

var repositoryMonitorInlineFindingMarker = regexp.MustCompile(`<!-- orka:repo-monitor-inline review=\S+ finding=(f-[0-9a-f]+) -->`)

type repositoryMonitorReviewComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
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
	note := repositoryMonitorAddressedPrefix + shortRepositoryMonitorHead(record.HeadSHA) + "`.\n\n"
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
			if match := repositoryMonitorInlineFindingMarker.FindStringSubmatch(comment.Body); match != nil && fixed[match[1]] && !found[match[1]] {
				found[match[1]] = true
				targets = append(targets, repositoryMonitorFindingComment{findingID: match[1], comment: comment})
			}
		}
	}
	return targets, nil
}

func (r *RepositoryMonitorReconciler) markRepositoryMonitorFindingAddressed(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, record *store.ReviewRecord, target repositoryMonitorFindingComment, threads map[int64]repositoryMonitorReviewThread, owner, repository, token, note string) error {
	mutationID := repositoryMonitorFindingAddressedMutationID(record, target.findingID)
	mutation, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, mutationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		mutation = &store.GitHubMutationRecord{ID: mutationID, Operation: "mark_finding_addressed", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: record.HeadSHA, Reason: target.findingID, ExternalID: strconv.FormatInt(target.comment.ID, 10), Status: repositoryMonitorAutomergeStateStarted}
		if err := r.recordRepositoryMonitorGitHubMutation(ctx, monitor, mutation); err != nil {
			return err
		}
	case err != nil:
		return err
	case mutation.Status == repositoryMonitorRunPhaseSucceeded:
		return nil
	}
	markErr := func() error {
		if !strings.HasPrefix(target.comment.Body, repositoryMonitorAddressedPrefix) {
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
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return fmt.Errorf("failed to parse GitHub GraphQL response: %w", err)
	}
	if len(decoded.Errors) > 0 {
		return fmt.Errorf("GitHub GraphQL error: %s", decoded.Errors[0].Message)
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
)

var repositoryMonitorReviewVerdictLineRegex = regexp.MustCompile(`(?m)^\*\*Verdict:\*\*\s*([a-z_]+)\b`)

func repositoryMonitorReviewAuthoredByBot(review repositoryMonitorPullRequestReviewResponse) bool {
	if review.User == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(review.User.Type), "Bot")
}

func repositoryMonitorExtractVerdictFromReviewBody(body string) string {
	match := repositoryMonitorReviewVerdictLineRegex.FindStringSubmatch(body)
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

func repositoryMonitorMarkerField(body, markerPrefix, key string) string {
	start := strings.Index(body, markerPrefix)
	if start < 0 {
		return ""
	}
	end := strings.Index(body[start:], "-->")
	if end < 0 {
		return ""
	}
	marker := body[start : start+end]
	prefix := key + "="
	for field := range strings.FieldsSeq(marker) {
		if after, ok := strings.CutPrefix(field, prefix); ok {
			return strings.Trim(after, " \t\n\r-<>")
		}
	}
	return ""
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
	records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{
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
	var matched *repositoryMonitorPullRequestReviewResponse
	for i := range reviews {
		review := reviews[i]
		if !repositoryMonitorReviewAuthoredByBot(review) {
			continue
		}
		if strings.Contains(review.Body, markerPrefix) {
			matched = &review
			break
		}
	}
	if matched == nil {
		return false, nil
	}

	verdict := repositoryMonitorExtractVerdictFromReviewBody(matched.Body)
	if verdict == "" || verdict == repositoryMonitorReviewVerdictPassed {
		return false, nil
	}

	now := time.Now()
	publishID := firstNonEmptyString(
		repositoryMonitorMarkerField(matched.Body, markerPrefix, "publish"),
		"monpub-gh-"+repositoryMonitorShortHash(fmt.Sprintf("%s|%s|%d|%s|%d", monitor.Namespace, monitor.Name, pr.Number, pr.HeadSHA, matched.ID)),
	)
	reviewRecordID := firstNonEmptyString(
		repositoryMonitorMarkerField(matched.Body, markerPrefix, "review"),
		"rev-gh-"+repositoryMonitorShortHash(fmt.Sprintf("%s|%s|%d|%s|%d", monitor.Namespace, monitor.Name, pr.Number, pr.HeadSHA, matched.ID)),
	)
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
	if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, "review_imported_from_github", fmt.Sprintf("Pull request #%d head %s already has a Bot-authored Orka review (%s); skipping duplicate review task", pr.Number, shortRepositoryMonitorHead(pr.HeadSHA), verdict), map[string]any{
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
	repositoryMonitorFindingDedupeLineWindow       = 15
	repositoryMonitorFindingDedupeOutcome          = "deduplicated"
	repositoryMonitorFindingDedupeEventType        = "review_inline_finding_deduplicated"
	repositoryMonitorFindingDedupeSourceOrka       = "orka"
	repositoryMonitorFindingDedupeSourceExternal   = "external"
	repositoryMonitorFindingDedupeMinSharedTokens  = 2
	repositoryMonitorFindingDedupeMinTokenOverlap  = 0.50
	repositoryMonitorFindingDedupeMinJaccard       = 0.40
	repositoryMonitorFindingDedupeMaxTitleRunes    = 240
	repositoryMonitorFindingDedupeMaxBodyRunes     = 2000
	repositoryMonitorFindingDedupeMinDistinctToken = 3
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
	threadID     string
	source       string
	author       string
	findingID    string
	path         string
	line         int64
	titleNorm    string
	titleTokens  map[string]struct{}
	bodyTokens   map[string]struct{}
	ruleCodes    map[string]struct{}
	symbolTokens map[string]struct{}
}

var (
	repositoryMonitorDedupeRulePattern   = regexp.MustCompile(`(?i)\b(?:[a-z]{1,8}[-_]?\d{2,5}|cwe-\d+|cve-\d{4}-\d+|go-[a-z0-9-]+|g\d{3}|sa\d{4}|st\d{4}|s\d{4}|no-[a-z0-9-]+)\b`)
	repositoryMonitorDedupeCodeSpanRegex = regexp.MustCompile("`([^`]{2,80})`")
	repositoryMonitorDedupeInlineTitle   = regexp.MustCompile(`^\*\*P[0-3?]:\s*([^*]+)\*\*`)
	repositoryMonitorDedupeStopWords     = func() map[string]struct{} {
		words := strings.Fields(
			"a an and are as at be been being by can could do does for from has have here if in into is it its " +
				"may might must not of on or should so that the their there these this to use using was we were " +
				"when where which while will with without would you your line lines file code issue bug problem " +
				"warning note suggestion consider ensure make sure check avoid instead also only just still " +
				"possible potential potentially likely seems appears",
		)
		set := make(map[string]struct{}, len(words))
		for _, w := range words {
			set[w] = struct{}{}
		}
		return set
	}()
)

func repositoryMonitorNormalizeThreadPath(path string) string {
	path = strings.TrimSpace(path)
	path = strings.TrimPrefix(path, "./")
	return strings.TrimPrefix(path, "/")
}

func repositoryMonitorExtractFindingRuleCodes(texts ...string) map[string]struct{} {
	var codes map[string]struct{}
	for _, text := range texts {
		for _, match := range repositoryMonitorDedupeRulePattern.FindAllString(text, -1) {
			norm := strings.ToLower(strings.TrimSpace(match))
			if norm == "" {
				continue
			}
			if codes == nil {
				codes = map[string]struct{}{}
			}
			codes[norm] = struct{}{}
		}
	}
	return codes
}

func repositoryMonitorExtractCodeSymbols(texts ...string) map[string]struct{} {
	var symbols map[string]struct{}
	for _, text := range texts {
		for _, match := range repositoryMonitorDedupeCodeSpanRegex.FindAllStringSubmatch(text, -1) {
			if len(match) < 2 {
				continue
			}
			for _, tok := range repositoryMonitorSignificantTokens(match[1]) {
				if len(tok) < repositoryMonitorFindingDedupeMinDistinctToken {
					continue
				}
				if symbols == nil {
					symbols = map[string]struct{}{}
				}
				symbols[tok] = struct{}{}
			}
		}
	}
	return symbols
}

func repositoryMonitorSignificantTokens(text string) []string {
	norm := repositoryMonitorNormalizedFindingText(text)
	if norm == "" {
		return nil
	}
	raw := strings.Fields(norm)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		tok = repositoryMonitorStemToken(tok)
		if len(tok) < 2 {
			continue
		}
		if _, stop := repositoryMonitorDedupeStopWords[tok]; stop {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func repositoryMonitorSignificantTokenSet(texts ...string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, text := range texts {
		for _, tok := range repositoryMonitorSignificantTokens(text) {
			set[tok] = struct{}{}
		}
	}
	return set
}

func repositoryMonitorStemToken(tok string) string {
	switch {
	case len(tok) > 5 && strings.HasSuffix(tok, "ing"):
		return tok[:len(tok)-3]
	case len(tok) > 4 && strings.HasSuffix(tok, "ed"):
		return tok[:len(tok)-2]
	case len(tok) > 4 && strings.HasSuffix(tok, "es"):
		return tok[:len(tok)-2]
	case len(tok) > 3 && strings.HasSuffix(tok, "s") && !strings.HasSuffix(tok, "ss"):
		return tok[:len(tok)-1]
	default:
		return tok
	}
}

func repositoryMonitorTokenOverlapStats(a, b map[string]struct{}) (shared int, containment, jaccard float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0, 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	for tok := range small {
		if _, ok := large[tok]; ok {
			shared++
		}
	}
	if shared == 0 {
		return 0, 0, 0
	}
	union := len(a) + len(b) - shared
	return shared, float64(shared) / float64(len(small)), float64(shared) / float64(union)
}

func repositoryMonitorLinesWithinWindow(a, b, window int64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return diff <= window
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
		if body == "" {
			continue
		}
		entry := repositoryMonitorThreadIndexEntry{
			threadID: strings.TrimSpace(raw.ID),
			source:   repositoryMonitorFindingDedupeSourceExternal,
			author:   strings.TrimSpace(root.Author),
			path:     path,
			line:     int64(raw.Line),
		}
		if match := repositoryMonitorInlineFindingMarker.FindStringSubmatch(body); len(match) >= 2 {
			entry.source = repositoryMonitorFindingDedupeSourceOrka
			entry.findingID = match[1]
		}
		cleanBody := repositoryMonitorInlineFindingMarker.ReplaceAllString(body, "")
		if strings.HasPrefix(cleanBody, repositoryMonitorAddressedPrefix) {
			if _, after, ok := strings.Cut(cleanBody, "\n\n"); ok {
				cleanBody = strings.TrimSpace(after)
			}
		}
		if titleMatch := repositoryMonitorDedupeInlineTitle.FindStringSubmatch(cleanBody); len(titleMatch) >= 2 {
			entry.titleNorm = repositoryMonitorNormalizedFindingText(titleMatch[1])
			entry.titleTokens = repositoryMonitorSignificantTokenSet(titleMatch[1])
		} else {
			firstLine, _, _ := strings.Cut(cleanBody, "\n")
			firstLine = strings.TrimSpace(strings.TrimLeft(firstLine, "#*- >"))
			entry.titleNorm = repositoryMonitorNormalizedFindingText(boundedString(firstLine, repositoryMonitorFindingDedupeMaxTitleRunes))
			entry.titleTokens = repositoryMonitorSignificantTokenSet(boundedString(firstLine, repositoryMonitorFindingDedupeMaxTitleRunes))
		}
		boundedBody := boundedString(cleanBody, repositoryMonitorFindingDedupeMaxBodyRunes)
		entry.bodyTokens = repositoryMonitorSignificantTokenSet(boundedBody)
		entry.ruleCodes = repositoryMonitorExtractFindingRuleCodes(boundedBody)
		entry.symbolTokens = repositoryMonitorExtractCodeSymbols(boundedBody)
		byPath[path] = append(byPath[path], entry)
	}
	return byPath
}

type repositoryMonitorFindingDedupeFeatures struct {
	id          string
	line        int64
	titleNorm   string
	titleTokens map[string]struct{}
	bodyTokens  map[string]struct{}
	ruleCodes   map[string]struct{}
	symbols     map[string]struct{}
}

func repositoryMonitorExtractFindingDedupeFeatures(finding repositoryMonitorReviewFinding) repositoryMonitorFindingDedupeFeatures {
	return repositoryMonitorFindingDedupeFeatures{
		id:          finding.ID,
		line:        finding.Line,
		titleNorm:   repositoryMonitorNormalizedFindingText(finding.Title),
		titleTokens: repositoryMonitorSignificantTokenSet(finding.Title),
		bodyTokens:  repositoryMonitorSignificantTokenSet(finding.Title, finding.Body, finding.Recommendation),
		ruleCodes:   repositoryMonitorExtractFindingRuleCodes(finding.Title, finding.Body, finding.Recommendation),
		symbols:     repositoryMonitorExtractCodeSymbols(finding.Title, finding.Body, finding.Recommendation),
	}
}

func repositoryMonitorSharedRuleCode(a, b map[string]struct{}) string {
	for code := range a {
		if _, ok := b[code]; ok {
			return code
		}
	}
	return ""
}

func repositoryMonitorScoreFindingThreadSimilarity(features repositoryMonitorFindingDedupeFeatures, cand repositoryMonitorThreadIndexEntry) (float64, string) {
	titleShared, titleContain, titleJaccard := repositoryMonitorTokenOverlapStats(features.titleTokens, cand.titleTokens)
	if titleShared >= repositoryMonitorFindingDedupeMinSharedTokens && (titleJaccard >= repositoryMonitorFindingDedupeMinJaccard || titleContain >= 0.66) {
		return 2.0 + titleJaccard + titleContain, "title_similarity"
	}
	bodyShared, bodyContain, _ := repositoryMonitorTokenOverlapStats(features.titleTokens, cand.bodyTokens)
	fullShared, _, fullJaccard := repositoryMonitorTokenOverlapStats(features.bodyTokens, cand.bodyTokens)
	if bodyShared >= repositoryMonitorFindingDedupeMinSharedTokens && bodyContain >= 0.66 && fullShared >= 3 && fullJaccard >= 0.25 {
		return 1.5 + bodyContain + fullJaccard, "topic_similarity"
	}
	if fullShared >= 4 && fullJaccard >= repositoryMonitorFindingDedupeMinJaccard {
		return 1.0 + fullJaccard, "body_similarity"
	}
	if len(features.symbols) > 0 && len(cand.symbolTokens) > 0 {
		symShared, _, _ := repositoryMonitorTokenOverlapStats(features.symbols, cand.symbolTokens)
		if symShared >= 1 && bodyShared >= repositoryMonitorFindingDedupeMinSharedTokens && bodyContain >= repositoryMonitorFindingDedupeMinTokenOverlap {
			return 1.2 + bodyContain, "symbol_and_topic"
		}
	}
	return 0, ""
}

func repositoryMonitorMatchFindingAgainstOpenThread(finding repositoryMonitorReviewFinding, candidates []repositoryMonitorThreadIndexEntry) (repositoryMonitorThreadIndexEntry, string, bool) {
	if len(candidates) == 0 {
		return repositoryMonitorThreadIndexEntry{}, "", false
	}
	features := repositoryMonitorExtractFindingDedupeFeatures(finding)

	var best repositoryMonitorThreadIndexEntry
	bestReason := ""
	bestScore := -1.0

	for _, cand := range candidates {
		if features.id != "" && cand.findingID != "" && features.id == cand.findingID {
			return cand, "orka_finding_id", true
		}

		if cand.source == repositoryMonitorFindingDedupeSourceOrka && features.titleNorm != "" && features.titleNorm == cand.titleNorm {
			if repositoryMonitorLinesWithinWindow(features.line, cand.line, repositoryMonitorFindingDedupeLineWindow*3) {
				return cand, "orka_exact_title", true
			}
		}

		if !repositoryMonitorLinesWithinWindow(features.line, cand.line, repositoryMonitorFindingDedupeLineWindow) {
			continue
		}

		if code := repositoryMonitorSharedRuleCode(features.ruleCodes, cand.ruleCodes); code != "" {
			return cand, "rule_code:" + code, true
		}

		if features.titleNorm != "" && features.titleNorm == cand.titleNorm {
			return cand, "exact_title_proximity", true
		}

		if score, reason := repositoryMonitorScoreFindingThreadSimilarity(features, cand); reason != "" && score > bestScore {
			bestScore = score
			best = cand
			bestReason = reason
		}
	}
	if bestReason != "" {
		return best, bestReason, true
	}
	return repositoryMonitorThreadIndexEntry{}, "", false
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
				ExistingSource:   matched.source,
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

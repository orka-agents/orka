package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorGitHubRequestTimeout       = 30 * time.Second
	repositoryMonitorGitHubCallAttempts         = 1
	repositoryMonitorMarkerLookupMaxPages       = 5
	repositoryMonitorMutationGraceMargin        = 30 * time.Second
	repositoryMonitorIssueStatusCreateOperation = "create_comment"
	repositoryMonitorIssueStatusUpdateOperation = "update_comment"
	repositoryMonitorIssueStatusCommentReason   = "issue_status_comment"
	repositoryMonitorMutationHistoryLimit       = 100
	repositoryMonitorMutationHistoryMaxPages    = 10

	repositoryMonitorGraphQLThreadVariable = "thread"
	repositoryMonitorGraphQLBeforeVariable = "before"
)

var errRepositoryMonitorMutationInFlight = errors.New("GitHub mutation is still in flight")

var errRepositoryMonitorMutationHistoryTruncated = errors.New("GitHub mutation history reached its page limit before every create was checked")

var errRepositoryMonitorMarkerLookupTruncated = errors.New("GitHub comment lookup reached its page limit before the marker was found")

func repositoryMonitorMutationGraceWindow(r *RepositoryMonitorReconciler) time.Duration {
	timeout := repositoryMonitorHTTPClient(r).Timeout
	if timeout <= 0 {
		timeout = repositoryMonitorGitHubRequestTimeout
	}
	calls := (repositoryMonitorMarkerLookupMaxPages + 1) * repositoryMonitorGitHubCallAttempts
	return time.Duration(calls)*timeout + repositoryMonitorMutationGraceMargin
}

func repositoryMonitorMutationAttemptInFlight(r *RepositoryMonitorReconciler, mutation *store.GitHubMutationRecord, now time.Time) bool {
	started := mutation.CreatedAt
	if mutation.PendingAt != nil {
		started = *mutation.PendingAt
	}
	if started.IsZero() {
		return false
	}
	return now.Sub(started) < repositoryMonitorMutationGraceWindow(r)
}

type repositoryMonitorOwnedComment struct {
	ID              string `json:"id"`
	FullDatabaseID  string `json:"fullDatabaseId"`
	URL             string `json:"url"`
	Body            string `json:"body"`
	ViewerDidAuthor bool   `json:"viewerDidAuthor"`
}

type repositoryMonitorOwnedCommentPage struct {
	Nodes    []repositoryMonitorOwnedComment `json:"nodes"`
	PageInfo struct {
		HasPreviousPage bool   `json:"hasPreviousPage"`
		StartCursor     string `json:"startCursor"`
	} `json:"pageInfo"`
}

func repositoryMonitorFindOwnedComment(marker string, fetch func(before string) (repositoryMonitorOwnedCommentPage, error)) (*repositoryMonitorOwnedComment, error) {
	before := ""
	for range repositoryMonitorMarkerLookupMaxPages {
		page, err := fetch(before)
		if err != nil {
			return nil, err
		}
		for i := len(page.Nodes) - 1; i >= 0; i-- {
			if page.Nodes[i].ViewerDidAuthor && strings.Contains(page.Nodes[i].Body, marker) {
				return &page.Nodes[i], nil
			}
		}
		if !page.PageInfo.HasPreviousPage {
			return nil, nil
		}
		if page.PageInfo.StartCursor == "" {
			return nil, errRepositoryMonitorMarkerLookupTruncated
		}
		before = page.PageInfo.StartCursor
	}
	return nil, errRepositoryMonitorMarkerLookupTruncated
}

func (r *RepositoryMonitorReconciler) findOwnedReviewThreadReply(ctx context.Context, token, threadID, marker string) (*repositoryMonitorOwnedComment, error) {
	const query = `query($thread:ID!,$before:String) { node(id:$thread) { ... on PullRequestReviewThread { comments(last:100, before:$before) { nodes { id url body viewerDidAuthor } pageInfo { hasPreviousPage startCursor } } } } }`
	comment, err := repositoryMonitorFindOwnedComment(marker, func(before string) (repositoryMonitorOwnedCommentPage, error) {
		var response struct {
			Node *struct {
				Comments repositoryMonitorOwnedCommentPage `json:"comments"`
			} `json:"node"`
		}
		variables := map[string]any{repositoryMonitorGraphQLThreadVariable: threadID, repositoryMonitorGraphQLBeforeVariable: repositoryMonitorNilIfEmpty(before)}
		if err := r.repositoryMonitorGitHubGraphQL(ctx, token, query, variables, &response); err != nil {
			return repositoryMonitorOwnedCommentPage{}, err
		}
		if response.Node == nil {
			return repositoryMonitorOwnedCommentPage{}, fmt.Errorf("GitHub review thread %s was not found", threadID)
		}
		return response.Node.Comments, nil
	})
	return comment, repositoryMonitorSafeLookupError(err)
}

func (r *RepositoryMonitorReconciler) findOwnedIssueComment(ctx context.Context, token, owner, repository string, number int64, marker string) (*repositoryMonitorOwnedComment, error) {
	const query = `query($owner:String!,$name:String!,$number:Int!,$before:String) { repository(owner:$owner,name:$name) { issue(number:$number) { comments(last:100, before:$before) { nodes { id fullDatabaseId url body viewerDidAuthor } pageInfo { hasPreviousPage startCursor } } } } }`
	comment, err := repositoryMonitorFindOwnedComment(marker, func(before string) (repositoryMonitorOwnedCommentPage, error) {
		var response struct {
			Repository *struct {
				Issue *struct {
					Comments repositoryMonitorOwnedCommentPage `json:"comments"`
				} `json:"issue"`
			} `json:"repository"`
		}
		variables := map[string]any{repositoryMonitorGraphQLOwnerVariable: owner, repositoryMonitorGraphQLNameVariable: repository, repositoryMonitorGraphQLNumberVariable: number, repositoryMonitorGraphQLBeforeVariable: repositoryMonitorNilIfEmpty(before)}
		if err := r.repositoryMonitorGitHubGraphQL(ctx, token, query, variables, &response); err != nil {
			return repositoryMonitorOwnedCommentPage{}, err
		}
		if response.Repository == nil || response.Repository.Issue == nil {
			return repositoryMonitorOwnedCommentPage{}, fmt.Errorf("GitHub issue %s/%s#%d was not found", owner, repository, number)
		}
		return response.Repository.Issue.Comments, nil
	})
	return comment, repositoryMonitorSafeLookupError(err)
}

type repositoryMonitorRecreateStatusCommentKey struct{}

var errRepositoryMonitorLookupTransient = errors.New("GitHub marker lookup failed transiently")

type repositoryMonitorGraphQLError struct {
	Type    string
	Message string
}

func (e *repositoryMonitorGraphQLError) Error() string {
	return fmt.Sprintf("GitHub GraphQL error: %s", e.Message)
}

func (e *repositoryMonitorGraphQLError) rateLimited() bool {
	if e.Type != "" {
		return e.Type == "RATE_LIMITED"
	}
	return repositoryMonitorGitHubErrorLooksRateLimited(e.Message)
}

type repositoryMonitorSafeLookupFailure struct {
	message   string
	transient bool
}

func (e *repositoryMonitorSafeLookupFailure) Error() string { return e.message }

func (e *repositoryMonitorSafeLookupFailure) Is(target error) bool {
	return e.transient && target == errRepositoryMonitorLookupTransient
}

func repositoryMonitorSafeLookupError(err error) error {
	if err == nil || errors.Is(err, errRepositoryMonitorMarkerLookupTruncated) {
		return err
	}
	if apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); ok {
		safe := &repositoryMonitorGitHubAPIError{Operation: "marker lookup", StatusCode: apiErr.StatusCode}
		if repositoryMonitorGitHubErrorLooksRateLimited(apiErr.Body) {
			safe.Body = "rate limit"
		}
		return safe
	}
	if gqlErr, ok := errors.AsType[*repositoryMonitorGraphQLError](err); ok && gqlErr.rateLimited() {
		return &repositoryMonitorGitHubAPIError{Operation: "marker lookup", StatusCode: http.StatusTooManyRequests}
	}
	return &repositoryMonitorSafeLookupFailure{
		message:   fmt.Sprintf("GitHub marker lookup failed (%s)", repositoryMonitorRunErrorCategory(err)),
		transient: repositoryMonitorLookupErrorIsTransient(err),
	}
}

func repositoryMonitorLookupErrorIsTransient(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr != nil && netErr.Timeout() {
		return true
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr != nil && (dnsErr.IsTemporary || dnsErr.IsTimeout) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "connection reset") || strings.Contains(lower, "connection refused") || strings.Contains(lower, "temporarily unavailable")
}

func repositoryMonitorNilIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (r *RepositoryMonitorReconciler) failRepositoryMonitorGitHubMutation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, mutation *store.GitHubMutationRecord, cause error) error {
	mutation.Status, mutation.Error = repositoryMonitorRunPhaseFailed, cause.Error()
	if auditErr := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, mutation); auditErr != nil {
		return errors.Join(cause, auditErr)
	}
	return cause
}

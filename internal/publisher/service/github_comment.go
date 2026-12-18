package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/publisher"
)

const (
	commentOutcomeUnknown = "OutcomeUnknown"
	MaxCommentBytes       = 65536
	commentMarkerPrefix   = publisher.PullRequestMarkerPrefix + "comment.v1 key="
	maxCommentPages       = 40
)

type PullRequestCommentRequest struct {
	Metadata          OperationMetadata    `json:"metadata"`
	CredentialRef     *CredentialReference `json:"credentialRef"`
	BaseRepository    publisher.Repository `json:"baseRepository"`
	HeadRepository    publisher.Repository `json:"headRepository"`
	BaseRef           string               `json:"baseRef,omitempty"`
	HeadRef           string               `json:"headRef"`
	ExpectedHeadOID   string               `json:"expectedHeadOid"`
	PullRequestNumber int64                `json:"pullRequestNumber,omitempty"`
	SessionUID        string               `json:"sessionUid,omitempty"`
	Body              string               `json:"body"`
	MaxBytes          int                  `json:"maxBytes"`
}

type PullRequestCommentResponse struct {
	OperationID       string `json:"operationId"`
	RequestDigest     string `json:"requestDigest"`
	State             string `json:"state"`
	PullRequestNumber int64  `json:"pullRequestNumber,omitempty"`
	CommentID         int64  `json:"commentId,omitempty"`
}

func (q PullRequestCommentRequest) Identity(number int64) string {
	kind, owner := "task", q.Metadata.TaskID
	if q.SessionUID != "" {
		kind, owner = "session", q.SessionUID
	}
	return "sha256:" + hashID("pull-request-comment.v1", strings.ToLower(q.BaseRepository.ID), strconv.FormatInt(number, 10), kind, owner)
}

func (q PullRequestCommentRequest) marker(number int64) string {
	return commentMarkerPrefix + q.Identity(number) + githubIntentMarkerSuffix
}

func (q PullRequestCommentRequest) TextLimit() int {
	return q.MaxBytes - len("\n\n") - len(q.marker(q.PullRequestNumber))
}

func (c *Client) CommentPullRequest(ctx context.Context, request PullRequestCommentRequest) (PullRequestCommentResponse, error) {
	var response PullRequestCommentResponse
	err := c.post(ctx, OperationPullRequestComment, request.Metadata, request, &response)
	return response, err
}

type commentReceiptRequest struct {
	Metadata      OperationMetadata `json:"metadata"`
	RequestDigest string            `json:"requestDigest"`
}

func (c *Client) LookupCommentReceipt(ctx context.Context, request PullRequestCommentRequest) (PullRequestCommentResponse, error) {
	var response PullRequestCommentResponse
	body, err := json.Marshal(request)
	if err != nil {
		return response, err
	}
	digest, err := RequestDigest(http.MethodPost, PullRequestCommentPath, body)
	if err != nil {
		return response, err
	}
	lookup := commentReceiptRequest{Metadata: request.Metadata, RequestDigest: digest}
	err = c.post(ctx, OperationPullRequestCommentReceipt, request.Metadata, lookup, &response)
	return response, err
}

func decodeCommentReceipt(body []byte) (OperationMetadata, any, error) {
	var lookup commentReceiptRequest
	if err := decodeStrict(body, &lookup); err != nil || !isDigest(lookup.RequestDigest) {
		return lookup.Metadata, nil, invalidRequest("comment receipt lookup is invalid", err)
	}
	return lookup.Metadata, lookup, nil
}

func (s *Server) handlePullRequestCommentReceipt(writer http.ResponseWriter, request *http.Request) {
	const operation = OperationPullRequestCommentReceipt
	s.withOperation(writer, request, operation, decodeCommentReceipt, func(metadata OperationMetadata, digest string, value any) {
		record, found, err := s.journal.commentReceipt(metadata, value.(commentReceiptRequest).RequestDigest)
		if err != nil {
			s.writeOperationError(writer, operation, metadata, digest, err)
			return
		}
		if !found {
			s.writePublicJSON(writer, http.StatusNotFound, ErrorResponse{Code: "receipt_unavailable", Message: "no confirmed comment receipt"})
			return
		}
		s.writeBytes(writer, record.StatusCode, record.Response)
	})
}

func (s *Server) decodeComment(body []byte) (OperationMetadata, any, error) {
	var q PullRequestCommentRequest
	if err := decodeStrict(body, &q); err != nil {
		return q.Metadata, nil, invalidRequest("pull request comment JSON is invalid", err)
	}
	if q.CredentialRef == nil || q.CredentialRef.Role != CredentialRoleForge ||
		validateCredentialReference(q.CredentialRef, CredentialForgeToken) != nil {
		return q.Metadata, nil, invalidRequest("pull request comment requires a forge credential", nil)
	}
	if q.PullRequestNumber < 0 || (q.PullRequestNumber == 0 && q.BaseRef == "") ||
		validateObjectID(q.ExpectedHeadOID) != nil || validateBranchRef(q.HeadRef) != nil ||
		(q.BaseRef != "" && validateBranchRef(q.BaseRef) != nil) ||
		(q.SessionUID != "" && validateOpaqueID("session UID", q.SessionUID, 253) != nil) {
		return q.Metadata, nil, invalidRequest("pull request comment target is invalid", nil)
	}
	for _, repo := range []publisher.Repository{q.BaseRepository, q.HeadRepository} {
		if err := validateRepository(repo, false, s.config.AllowedSCMHosts); err != nil {
			return q.Metadata, nil, err
		}
	}
	if q.MaxBytes < 1 || q.MaxBytes > MaxCommentBytes || len(q.Body) > q.TextLimit() || !utf8.ValidString(q.Body) ||
		strings.TrimSpace(q.Body) == "" || strings.Contains(q.Body, "<!--") || strings.ContainsRune(q.Body, '\x00') {
		return q.Metadata, nil, invalidRequest("pull request comment body is invalid", nil)
	}
	return q.Metadata, q, nil
}

func (s *Server) handlePullRequestComment(writer http.ResponseWriter, request *http.Request) {
	s.serveOperation(writer, request, OperationPullRequestComment, s.decodeComment,
		func(ctx context.Context, metadata OperationMetadata, digest string, record journalRecord, value any) (int, any, error) {
			factory, ok := s.config.PRFactory.(*GitHubPRReconcilerFactory)
			if !ok {
				return 0, nil, apiError(ErrNotConfigured, "pr_comment_unavailable", "pull request comments are unavailable", http.StatusNotImplemented, false, nil)
			}
			q := value.(PullRequestCommentRequest)
			credential, err := s.credentials.forgeCredential(ctx, OperationPullRequestComment, metadata, q.CredentialRef)
			if err != nil {
				return 0, nil, err
			}
			defer credential.cleanup()
			reconciler, err := factory.newReconciler(ctx, credential.filePath)
			if err != nil {
				return 0, nil, err
			}
			result, err := reconciler.comment(ctx, q, record.replay)
			if err != nil {
				if failure, ok := errors.AsType[*githubAPIRequestError](err); ok && failure.retryAfterSeconds > 0 {
					writer.Header().Set("Retry-After", strconv.FormatInt(failure.retryAfterSeconds, 10))
				}
				return 0, nil, err
			}
			result.OperationID, result.RequestDigest = metadata.OperationID, digest
			return http.StatusOK, result, nil
		})
}

type githubCommentActor struct {
	ID int64 `json:"id"`
}

type githubComment struct {
	ID      int64              `json:"id"`
	User    githubCommentActor `json:"user"`
	Body    string             `json:"body"`
	HTMLURL string             `json:"html_url"`
}

func (r *githubPRReconciler) commentTarget(ctx context.Context, q PullRequestCommentRequest) (githubRepositoryIntent, int64, error) {
	base, err := parseGitHubRepositoryIntent(q.BaseRepository, q.HeadRef)
	if err != nil {
		return base, 0, err
	}
	head, err := parseGitHubRepositoryIntent(q.HeadRepository, q.HeadRef)
	if err != nil {
		return base, 0, err
	}
	endpoint := "/repos/" + base.fullName + "/pulls"
	number := q.PullRequestNumber
	var candidate githubPullRequest
	if number > 0 {
		err = r.doJSON(ctx, http.MethodGet, r.endpoint(endpoint+"/"+strconv.FormatInt(number, 10), nil), nil, &candidate, http.StatusOK)
		if err != nil {
			return base, 0, err
		}
	} else {
		query := url.Values{"state": {"open"}, "base": {strings.TrimPrefix(q.BaseRef, "refs/heads/")}, "head": {head.owner + ":" + head.branch}, githubPerPage: {"2"}}
		var candidates []githubPullRequest
		headers, lookupErr := r.doJSONWithHeaders(ctx, http.MethodGet, r.endpoint(endpoint, query), nil, &candidates, http.StatusOK)
		if lookupErr != nil {
			return base, 0, lookupErr
		}
		if len(candidates) != 1 || hasGitHubNextPage(headers.Get("Link")) {
			return base, 0, githubConflict("missing or ambiguous comment target")
		}
		candidate = candidates[0]
		number = candidate.Number
	}
	if number <= 0 || candidate.Number != number ||
		!strings.EqualFold(candidate.HTMLURL, base.htmlURL+"/pull/"+strconv.FormatInt(number, 10)) ||
		verifyGitHubRepository(base, candidate.Base.Repo) != nil || verifyGitHubRepository(head, candidate.Head.Repo) != nil ||
		(q.BaseRef != "" && "refs/heads/"+candidate.Base.Ref != q.BaseRef) ||
		candidate.Head.Ref != head.branch {
		return base, 0, githubConflict("pull request does not match the published branch")
	}
	if candidate.State != githubPullRequestStateOpen || candidate.MergedAt != nil || candidate.Head.SHA != q.ExpectedHeadOID {
		return base, q.PullRequestNumber, githubConflict("pull request is no longer open at the published head")
	}
	return base, number, nil
}

func (r *githubPRReconciler) findComment(ctx context.Context, path, marker string, actor int64) (githubComment, error) {
	var found githubComment
	for page := 1; page <= maxCommentPages; page++ {
		query := url.Values{githubPerPage: {"25"}, "page": {strconv.Itoa(page)}}
		var comments []githubComment
		headers, err := r.doJSONWithHeaders(ctx, http.MethodGet, r.endpoint(path, query), nil, &comments, http.StatusOK)
		if err != nil {
			return githubComment{}, err
		}
		if comments == nil {
			return githubComment{}, githubConflict("missing comment list")
		}
		for _, item := range comments {
			if item.User.ID != actor || !strings.Contains(item.Body, marker) {
				continue
			}
			item.Body = strings.ReplaceAll(item.Body, "\r\n", "\n")
			if found.ID != 0 || item.ID <= 0 || !strings.HasSuffix(item.Body, "\n\n"+marker) || strings.Count(item.Body, commentMarkerPrefix) != 1 {
				return githubComment{}, githubConflict("ambiguous comment identity")
			}
			found = item
		}
		if !hasGitHubNextPage(headers.Get("Link")) {
			return found, nil
		}
	}
	return githubComment{}, githubConflict("comment history exceeds the reconciliation bound")
}

func (c githubComment) matches(base githubRepositoryIntent, number, actor int64) bool {
	expected := base.htmlURL + "/pull/" + strconv.FormatInt(number, 10) + "#issuecomment-" + strconv.FormatInt(c.ID, 10)
	return c.ID > 0 && c.User.ID == actor && strings.EqualFold(c.HTMLURL, expected)
}

type githubCommentBody struct {
	Body string `json:"body"`
}

func commentRequestError(err error) error {
	if failure, ok := errors.AsType[*githubAPIRequestError](err); ok && failure.retryable {
		if failure.retryAfterSeconds > 0 {
			return apiError(ErrSCMTransport, "github_rate_limited", "GitHub rate limit reached", http.StatusTooManyRequests, true, failure)
		}
		return translateGitHubAPIError(err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (r *githubPRReconciler) comment(ctx context.Context, q PullRequestCommentRequest, replay bool) (PullRequestCommentResponse, error) {
	result := PullRequestCommentResponse{State: "Refused"}
	if replay {
		result.State = commentOutcomeUnknown
	}
	base, number, targetErr := r.commentTarget(ctx, q)
	if targetErr != nil {
		if !replay && errors.Is(targetErr, publisher.ErrIdempotencyConflict) {
			result.State = "TargetMismatch"
		}
		if !replay || number == 0 {
			return result, commentRequestError(targetErr)
		}
	}
	result.PullRequestNumber = number
	var actor githubCommentActor
	if err := r.doJSON(ctx, http.MethodGet, r.endpoint("/user", nil), nil, &actor, http.StatusOK); err != nil || actor.ID <= 0 {
		return result, commentRequestError(err)
	}
	path := "/repos/" + base.fullName + "/issues/" + strconv.FormatInt(number, 10) + "/comments"
	marker := q.marker(number)
	found, err := r.findComment(ctx, path, marker, actor.ID)
	if err != nil || (found.ID != 0 && !found.matches(base, number, actor.ID)) {
		return result, commentRequestError(err)
	}
	body := strings.ReplaceAll(q.Body, "\r\n", "\n") + "\n\n" + marker
	if found.Body == body {
		result.State, result.CommentID = "Unchanged", found.ID
		return result, nil
	}
	if targetErr != nil {
		return result, nil
	}
	q.PullRequestNumber = number
	if _, _, err := r.commentTarget(ctx, q); err != nil {
		if !replay && errors.Is(err, publisher.ErrIdempotencyConflict) {
			result.State = "TargetMismatch"
		}
		return result, commentRequestError(err)
	}
	writePath := path
	method, status, success := http.MethodPost, http.StatusCreated, "Posted"
	if found.ID != 0 {
		method, status, success = http.MethodPatch, http.StatusOK, "Updated"
		writePath = "/repos/" + base.fullName + "/issues/comments/" + strconv.FormatInt(found.ID, 10)
	}
	var written githubComment
	err = r.doJSON(ctx, method, r.endpoint(writePath, nil), githubCommentBody{Body: body}, &written, status)
	if err != nil {
		if ctx.Err() != nil {
			result.State = commentOutcomeUnknown
			return result, nil
		}
		if failure, ok := errors.AsType[*githubAPIRequestError](err); ok && failure.retryAfterSeconds > 0 {
			return result, commentRequestError(err)
		}
		if !githubCreateMayHaveSucceeded(err) {
			return result, nil
		}
		written, err = r.findComment(ctx, path, marker, actor.ID)
		if err != nil {
			result.State = commentOutcomeUnknown
			return result, nil
		}
	}
	if !written.matches(base, number, actor.ID) || strings.ReplaceAll(written.Body, "\r\n", "\n") != body || (found.ID != 0 && written.ID != found.ID) {
		result.State = commentOutcomeUnknown
		return result, nil
	}
	result.State, result.CommentID = success, written.ID
	return result, nil
}

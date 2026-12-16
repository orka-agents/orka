package controller

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const mutationRecoverySentinel = "SENTINEL-upstream-detail"

type mutationRecoveryGitHub struct {
	mu           sync.Mutex
	comments     []map[string]any
	hasPrevious  bool
	lookupStatus int
	lookupErrMsg string
	posts        int
	patches      int
	patchPaths   []string
	patchStatus  int
	patchBodies  []string
	resolves     int
	replies      int
	lookups      int
	postBody     string
	postStatus   int
	postedBodies []string
	keepWrites   bool
	headSHA      string
	replyStatus  int
	replyFails   int
}

func (g *mutationRecoveryGitHub) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/graphql":
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if strings.Contains(body.Query, "resolveReviewThread") {
				g.resolves++
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"id": "PRRT_1", "isResolved": true}}}})
				return
			}
			if strings.Contains(body.Query, "addPullRequestReviewThreadReply") {
				g.replies++
				if g.replyFails > 0 {
					g.replyFails--
					w.WriteHeader(g.replyStatus)
					return
				}
				if g.keepWrites {
					replyBody, _ := body.Variables[repositoryMonitorGraphQLBodyVariable].(string)
					g.comments = append(g.comments, ownedMarkerComment(0, replyBody, true))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"addPullRequestReviewThreadReply": map[string]any{"comment": map[string]any{"id": "PRRC_new"}}}})
				return
			}
			g.lookups++
			if g.lookupStatus != 0 {
				w.WriteHeader(g.lookupStatus)
				_, _ = w.Write([]byte(mutationRecoverySentinel))
				return
			}
			if g.lookupErrMsg != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": g.lookupErrMsg}}})
				return
			}
			page := map[string]any{"nodes": g.comments, "pageInfo": map[string]any{"hasPreviousPage": g.hasPrevious, "startCursor": "cursor"}}
			comments := map[string]any{"comments": page}
			data := map[string]any{"node": comments}
			if strings.Contains(body.Query, "issue(number") {
				data = map[string]any{"repository": map[string]any{"issue": comments}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/pulls/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "state": "open", "head": map[string]any{"sha": g.headSHA, "ref": "feature"}, "base": map[string]any{"ref": "main"}})
		case req.Method == http.MethodPost:
			g.posts++
			status := g.postStatus
			if status == 0 {
				status = http.StatusCreated
			}
			postBody, _ := io.ReadAll(req.Body)
			g.postedBodies = append(g.postedBodies, string(postBody))
			if g.keepWrites && status < http.StatusMultipleChoices {
				var posted struct {
					Body string `json:"body"`
				}
				_ = json.Unmarshal(postBody, &posted)
				g.comments = append(g.comments, ownedMarkerComment(7001, posted.Body, true))
			}
			w.WriteHeader(status)
			if g.postBody != "" {
				_, _ = w.Write([]byte(g.postBody))
				return
			}
			_, _ = w.Write([]byte(`{"id":7001,"html_url":"https://github.com/orka-agents/orka/issues/44#issuecomment-7001"}`))
		case req.Method == http.MethodPatch:
			g.patches++
			g.patchPaths = append(g.patchPaths, req.URL.Path)
			patchBody, _ := io.ReadAll(req.Body)
			g.patchBodies = append(g.patchBodies, string(patchBody))
			if g.patchStatus != 0 {
				w.WriteHeader(g.patchStatus)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			commentID := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			_, _ = w.Write([]byte(`{"id":` + commentID + `,"html_url":"https://github.com/orka-agents/orka/issues/44#issuecomment-` + commentID + `"}`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
	})
}

type mutationRecoveryFixture struct {
	reconciler  *RepositoryMonitorReconciler
	monitor     *corev1alpha1.RepositoryMonitor
	forgeSecret *corev1.Secret
	db          store.RepositoryMonitorStore
	github      *mutationRecoveryGitHub
}

func newMutationRecoveryFixture(t *testing.T, name string) *mutationRecoveryFixture {
	t.Helper()
	monitor, forgeSecret := repositoryMonitorInventoryTestObjects(name)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	github := &mutationRecoveryGitHub{}
	server := httptest.NewServer(github.handler(t))
	t.Cleanup(server.Close)
	db := setupControllerSQLiteStore(t)
	return &mutationRecoveryFixture{
		reconciler: &RepositoryMonitorReconciler{
			Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(forgeSecret).Build(),
			Store:            db,
			GitHubAPIBaseURL: server.URL,
		},
		monitor:     monitor,
		forgeSecret: forgeSecret,
		db:          db,
		github:      github,
	}
}

func ownedMarkerComment(databaseID int64, body string, viewerDidAuthor bool) map[string]any {
	fullID := ""
	if databaseID != 0 {
		fullID = strconv.FormatInt(databaseID, 10)
	}
	return map[string]any{
		"id":              "IC_node",
		"fullDatabaseId":  fullID,
		"url":             "https://github.com/orka-agents/orka/issues/44#issuecomment-5005",
		"body":            body,
		"viewerDidAuthor": viewerDidAuthor,
	}
}

func (f *mutationRecoveryFixture) seedMutation(t *testing.T, mutation *store.GitHubMutationRecord) {
	t.Helper()
	mutation.MonitorNamespace = f.monitor.Namespace
	mutation.MonitorName = f.monitor.Name
	if err := f.db.CreateGitHubMutationRecord(t.Context(), mutation); err != nil {
		t.Fatal(err)
	}
}

func (f *mutationRecoveryFixture) seedItem(t *testing.T, item *store.MonitorItem) {
	t.Helper()
	seeded := *item
	if err := f.db.UpsertMonitorItem(t.Context(), &seeded); err != nil {
		t.Fatal(err)
	}
}

func (f *mutationRecoveryFixture) mutation(t *testing.T, id string) *store.GitHubMutationRecord {
	t.Helper()
	got, err := f.db.GetGitHubMutationRecord(t.Context(), f.monitor.Namespace, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *mutationRecoveryFixture) statusMarker() string {
	return repositoryMonitorIssueStatusMarker(f.monitor.Namespace, f.monitor.Name, 44)
}

func (f *mutationRecoveryFixture) seedUnsettledCreate(t *testing.T, item *store.MonitorItem) {
	t.Helper()
	prior := abandonedMutation("ghmut-prior-attempt", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseFailed, item)
	prior.Error = "rejected"
	f.seedMutation(t, prior)
}

func issueStatusRecoveryInputs(f *mutationRecoveryFixture, operation string) (*store.MonitorItem, *store.ActionRecord, string) {
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	record := &store.ActionRecord{ID: "plan-44", CommandEventID: "cmd-plan", ActionKind: repositoryMonitorIssueActionPlan}
	return item, record, "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+operation)
}

func abandonedMutation(id, operation, status string, item *store.MonitorItem) *store.GitHubMutationRecord {
	longAgo := time.Now().Add(-time.Hour)
	return &store.GitHubMutationRecord{
		ID: id, Operation: operation, Reason: repositoryMonitorIssueStatusCommentReason, TargetKind: item.Kind, TargetNumber: item.Number,
		Status: status, PendingAt: &longAgo, CreatedAt: longAgo,
	}
}

func TestRepositoryMonitorMutationGraceWindowCoversWorstCaseCalls(t *testing.T) {
	defaultWindow := repositoryMonitorMutationGraceWindow(&RepositoryMonitorReconciler{})
	worstCase := time.Duration((repositoryMonitorMarkerLookupMaxPages+1)*repositoryMonitorGitHubCallAttempts) * repositoryMonitorGitHubRequestTimeout
	if defaultWindow <= worstCase {
		t.Fatalf("default grace window %s does not exceed worst-case in-flight time %s", defaultWindow, worstCase)
	}
	slow := &RepositoryMonitorReconciler{HTTPClient: &http.Client{Timeout: 2 * time.Minute}}
	if got := repositoryMonitorMutationGraceWindow(slow); got <= time.Duration(repositoryMonitorMarkerLookupMaxPages+1)*2*time.Minute {
		t.Fatalf("grace window %s ignores the injected client timeout", got)
	}
}

func TestRepositoryMonitorMutationAttemptClockUsesPendingAt(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	reconciler := &RepositoryMonitorReconciler{}
	if !repositoryMonitorMutationAttemptInFlight(reconciler, &store.GitHubMutationRecord{PendingAt: &now, CreatedAt: old}, now) {
		t.Fatal("recent PendingAt on an old row must count as in flight")
	}
	if repositoryMonitorMutationAttemptInFlight(reconciler, &store.GitHubMutationRecord{PendingAt: &old, CreatedAt: now}, now) {
		t.Fatal("old PendingAt on a recently created row must count as abandoned")
	}
	if repositoryMonitorMutationAttemptInFlight(reconciler, &store.GitHubMutationRecord{}, now) {
		t.Fatal("a row without any timestamp must count as abandoned")
	}
}

func TestRepositoryMonitorStatusCommentAdoptsOwnedCommentAndPatchesCurrentBody(t *testing.T) {
	for _, status := range []string{repositoryMonitorAutomergeStateStarted, repositoryMonitorRunPhaseFailed} {
		t.Run("seeded "+status, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "adopt-"+status)
			item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
			f.seedItem(t, item)
			f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, status, item))
			f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker()+"\n\nold body", true)}

			if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
				t.Fatalf("upsert error = %v", err)
			}
			if f.github.posts != 0 || f.github.patches != 1 {
				t.Fatalf("posts = %d, patches = %d, want 0 and 1", f.github.posts, f.github.patches)
			}
			if !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/5005") {
				t.Fatalf("patched %q, want the adopted comment", f.github.patchPaths[0])
			}
			if got := f.mutation(t, mutationID); got.Status != status || got.ExternalID != "" {
				t.Fatalf("original create row = (%q, %q), want it left %s without an attributed comment", got.Status, got.ExternalID, status)
			}
			current, err := f.db.GetMonitorItem(t.Context(), f.monitor.Namespace, f.monitor.Name, item.Kind, item.ItemKey)
			if err != nil {
				t.Fatal(err)
			}
			if current.StatusCommentID != "5005" {
				t.Fatalf("status comment ID = %q, want the adopted comment 5005", current.StatusCommentID)
			}
			if len(f.github.patchBodies) != 1 || !strings.Contains(f.github.patchBodies[0], "Orka keeps this comment up to date") || strings.Contains(f.github.patchBodies[0], "old body") {
				t.Fatalf("patch bodies = %v, want one carrying the current status update", f.github.patchBodies)
			}
		})
	}
}

func TestRepositoryMonitorStatusCommentIgnoresMarkersItDidNotWrite(t *testing.T) {
	cases := map[string]map[string]any{
		"forged by another author":        ownedMarkerComment(5005, "", false),
		"another namespace's monitor":     ownedMarkerComment(5005, repositoryMonitorIssueStatusMarker("other-namespace", "forged-marker", 44), true),
		"legacy marker without namespace": ownedMarkerComment(5005, "<!-- orka:issue-status monitor=forged-marker issue=44 -->", true),
	}
	for name, comment := range cases {
		t.Run(name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "forged-marker")
			item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
			f.seedUnsettledCreate(t, item)
			if name == "forged by another author" {
				comment["body"] = f.statusMarker()
			}
			f.github.comments = []map[string]any{comment}

			if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
				t.Fatalf("upsert error = %v", err)
			}
			if f.github.posts != 1 || f.github.patches != 0 {
				t.Fatalf("posts = %d, patches = %d, want 1 and 0", f.github.posts, f.github.patches)
			}
		})
	}
}

func TestRepositoryMonitorStatusCommentPostsOnceWhenMarkerAbsent(t *testing.T) {
	f := newMutationRecoveryFixture(t, "marker-absent")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 1 || f.github.lookups != 1 {
		t.Fatalf("posts = %d, lookups = %d, want 1 and 1", f.github.posts, f.github.lookups)
	}
}

func TestRepositoryMonitorStatusCommentAdoptsIDBeyondInt32(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-large-id")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(4294967301, f.statusMarker(), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if len(f.github.patchPaths) != 1 || !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/4294967301") {
		t.Fatalf("patched %v, want comment 4294967301", f.github.patchPaths)
	}
}

func TestRepositoryMonitorStatusCommentRefusesAdoptionWithoutUsableID(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-no-id")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(0, f.statusMarker(), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded without a usable comment ID")
	}
	if f.github.posts != 0 || f.github.patches != 0 {
		t.Fatalf("posts = %d, patches = %d, want 0 and 0", f.github.posts, f.github.patches)
	}
}

func TestRepositoryMonitorStatusCommentFailsClosedWhenLookupIsTruncated(t *testing.T) {
	f := newMutationRecoveryFixture(t, "lookup-truncated")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	f.github.hasPrevious = true

	err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
	if !errors.Is(err, errRepositoryMonitorMarkerLookupTruncated) {
		t.Fatalf("upsert error = %v, want truncated lookup", err)
	}
	if f.github.posts != 0 {
		t.Fatalf("posted %d status comments after a truncated lookup, want 0", f.github.posts)
	}
	if f.github.lookups != repositoryMonitorMarkerLookupMaxPages {
		t.Fatalf("lookups = %d, want the %d-page cap", f.github.lookups, repositoryMonitorMarkerLookupMaxPages)
	}
}

func TestRepositoryMonitorLookupErrorsKeepUpstreamDetailOutOfErrorsAndAudit(t *testing.T) {
	cases := map[string]func(*mutationRecoveryGitHub){
		"non-200 response body": func(g *mutationRecoveryGitHub) { g.lookupStatus = http.StatusBadGateway },
		"graphql error message": func(g *mutationRecoveryGitHub) { g.lookupErrMsg = mutationRecoverySentinel },
	}
	for name, configure := range cases {
		t.Run("status comment "+name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "lookup-safe")
			item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
			f.seedUnsettledCreate(t, item)
			configure(f.github)

			err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
			if err == nil {
				t.Fatal("upsert succeeded despite a failed GitHub lookup")
			}
			if strings.Contains(err.Error(), mutationRecoverySentinel) {
				t.Fatalf("error leaks upstream detail: %v", err)
			}
			if f.github.posts != 0 {
				t.Fatalf("posted %d status comments after a failed lookup, want 0", f.github.posts)
			}
		})
		t.Run("external reply "+name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "lookup-safe-reply")
			job := externalReplyRecoveryJob()
			mutationID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
			longAgo := time.Now().Add(-time.Hour)
			f.seedMutation(t, &store.GitHubMutationRecord{ID: mutationID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: repositoryMonitorAutomergeStateStarted, PendingAt: &longAgo, CreatedAt: longAgo})
			configure(f.github)

			err := f.reconciler.postRepositoryMonitorExternalThreadReply(t.Context(), f.monitor, job, "PRRT_1", "body", "test-token")
			if err == nil {
				t.Fatal("reply succeeded despite a failed GitHub lookup")
			}
			if strings.Contains(err.Error(), mutationRecoverySentinel) {
				t.Fatalf("error leaks upstream detail: %v", err)
			}
			if got := f.mutation(t, mutationID); strings.Contains(got.Error, mutationRecoverySentinel) || got.Status != repositoryMonitorRunPhaseFailed {
				t.Fatalf("audit record = (%q, %q), want failed without upstream detail", got.Status, got.Error)
			}
			if f.github.replies != 0 {
				t.Fatalf("sent %d replies after a failed lookup, want 0", f.github.replies)
			}
		})
	}
}

func TestRepositoryMonitorSafeLookupErrorKeepsRateLimitClassification(t *testing.T) {
	limited := repositoryMonitorSafeLookupError(&repositoryMonitorGitHubAPIError{Operation: "GraphQL request", StatusCode: http.StatusForbidden, Body: "secondary rate limit " + mutationRecoverySentinel})
	if got := repositoryMonitorRunFailureState(limited); got != "github_rate_limited" {
		t.Fatalf("failure state = %q, want github_rate_limited", got)
	}
	if strings.Contains(limited.Error(), mutationRecoverySentinel) {
		t.Fatalf("error leaks upstream detail: %v", limited)
	}
}

func TestRepositoryMonitorGraphQLRateLimitEnvelopeStaysRateLimited(t *testing.T) {
	message := "API rate limit exceeded for user ID 1. " + mutationRecoverySentinel
	t.Run("status comment lookup", func(t *testing.T) {
		f := newMutationRecoveryFixture(t, "rate-limit-status")
		item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
		f.seedUnsettledCreate(t, item)
		f.github.lookupErrMsg = message

		err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
		if got := repositoryMonitorRunFailureState(err); got != "github_rate_limited" {
			t.Fatalf("failure state = %q (%v), want github_rate_limited", got, err)
		}
		if err == nil || strings.Contains(err.Error(), mutationRecoverySentinel) {
			t.Fatalf("error = %v, want a rate-limit error without upstream detail", err)
		}
		if f.github.posts != 0 {
			t.Fatalf("posted %d status comments while rate limited, want 0", f.github.posts)
		}
	})
	t.Run("external reply lookup", func(t *testing.T) {
		f := newMutationRecoveryFixture(t, "rate-limit-reply")
		job := externalReplyRecoveryJob()
		mutationID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
		longAgo := time.Now().Add(-time.Hour)
		f.seedMutation(t, &store.GitHubMutationRecord{ID: mutationID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: repositoryMonitorAutomergeStateStarted, PendingAt: &longAgo, CreatedAt: longAgo})
		f.github.lookupErrMsg = message

		err := f.reconciler.postRepositoryMonitorExternalThreadReply(t.Context(), f.monitor, job, "PRRT_1", "body", "test-token")
		if got := repositoryMonitorRunFailureState(err); got != "github_rate_limited" {
			t.Fatalf("failure state = %q (%v), want github_rate_limited", got, err)
		}
		if got := f.mutation(t, mutationID); strings.Contains(got.Error, mutationRecoverySentinel) {
			t.Fatalf("audit error leaks upstream detail: %q", got.Error)
		}
		if f.github.replies != 0 {
			t.Fatalf("sent %d replies while rate limited, want 0", f.github.replies)
		}
	})
}

func TestRepositoryMonitorLookupErrorsOnlyClassifyRateLimitFromGraphQLEnvelope(t *testing.T) {
	notFound := fmt.Errorf("GitHub issue %s/%s#%d was not found", "acme", "abuse-reports", 7)
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(notFound)); got != repositoryMonitorRunFailurePermanent {
		t.Fatalf("failure state for a missing issue in a repository named abuse-reports = %q, want permanent", got)
	}
	typed := repositoryMonitorSafeLookupError(&repositoryMonitorGraphQLError{Type: "RATE_LIMITED", Message: "something " + mutationRecoverySentinel})
	if got := repositoryMonitorRunFailureState(typed); got != "github_rate_limited" || strings.Contains(typed.Error(), mutationRecoverySentinel) {
		t.Fatalf("typed rate-limit envelope = (%q, %v), want github_rate_limited without upstream detail", got, typed)
	}
	other := repositoryMonitorSafeLookupError(&repositoryMonitorGraphQLError{Type: "NOT_FOUND", Message: "Could not resolve to an Issue"})
	if got := repositoryMonitorRunFailureState(other); got != repositoryMonitorRunFailurePermanent {
		t.Fatalf("failure state for a non-rate-limit envelope = %q, want permanent", got)
	}
}

type itemWriteFailStore struct {
	store.RepositoryMonitorStore
	failOn int
	calls  int
}

func (s *itemWriteFailStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	s.calls++
	if s.calls == s.failOn {
		return errors.New("item write failed")
	}
	return s.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func TestRepositoryMonitorStatusCommentRecoversSucceededCreateWhoseItemWriteWasLost(t *testing.T) {
	f := newMutationRecoveryFixture(t, "lost-item-write")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	prior := abandonedMutation("ghmut-succeeded-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
	prior.ExternalID, prior.GitHubURL = "5005", "https://github.com/orka-agents/orka/issues/44#issuecomment-5005"
	f.seedMutation(t, prior)

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 0 || len(f.github.patchPaths) != 1 || !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/5005") {
		t.Fatalf("posts = %d, patched %v, want the saved comment 5005 patched and nothing posted", f.github.posts, f.github.patchPaths)
	}
}

func TestRepositoryMonitorStatusCommentRecoversAdoptedCommentWhenItemWriteFails(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-item-write-fails")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedItem(t, item)
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
	f.reconciler.Store = &itemWriteFailStore{RepositoryMonitorStore: f.db, failOn: 1}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a failed item write")
	}
	f.reconciler.Store = f.db
	retryItem := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, retryItem, record); err != nil {
		t.Fatalf("retry upsert error = %v", err)
	}
	if f.github.posts != 0 || f.github.lookups != 2 || retryItem.StatusCommentID != "5005" {
		t.Fatalf("posts = %d, lookups = %d, comment ID = %q, want the comment found again and reused", f.github.posts, f.github.lookups, retryItem.StatusCommentID)
	}
}

func TestRepositoryMonitorStatusCommentRecoversRecreatedCommentWhenItemWriteFails(t *testing.T) {
	f := newMutationRecoveryFixture(t, "recreate-item-write-fails")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	item.StatusCommentID = "111"
	f.seedItem(t, item)
	f.github.patchStatus = http.StatusNotFound
	f.reconciler.Store = &itemWriteFailStore{RepositoryMonitorStore: f.db, failOn: 2}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a failed item write")
	}
	if f.github.posts != 1 {
		t.Fatalf("posts = %d, want the replacement posted once", f.github.posts)
	}
	f.github.patchStatus = 0
	f.reconciler.Store = f.db
	retryItem := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, retryItem, record); err != nil {
		t.Fatalf("retry upsert error = %v", err)
	}
	if f.github.posts != 1 || retryItem.StatusCommentID != "7001" {
		t.Fatalf("posts = %d, comment ID = %q, want the replacement 7001 reused and nothing posted again", f.github.posts, retryItem.StatusCommentID)
	}
}

func TestRepositoryMonitorStatusCommentIgnoresAskReplyMutations(t *testing.T) {
	f := newMutationRecoveryFixture(t, "ask-reply-rows")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	succeededAsk := abandonedMutation("ghmut-ask-succeeded", repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseSucceeded, item)
	succeededAsk.Reason, succeededAsk.ExternalID = repositoryMonitorAskReplyReason, "777"
	f.seedMutation(t, succeededAsk)
	failedAsk := abandonedMutation("ghmut-ask-failed", repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseFailed, item)
	failedAsk.Reason = repositoryMonitorAskReplyReason
	f.seedMutation(t, failedAsk)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 1 || f.github.patches != 0 || f.github.lookups != 0 {
		t.Fatalf("posts = %d, patches = %d, lookups = %d, want a separate status comment created and no ask reply patched or looked up", f.github.posts, f.github.patches, f.github.lookups)
	}
	if got := f.mutation(t, "ghmut-ask-failed"); got.Status != repositoryMonitorRunPhaseFailed {
		t.Fatalf("ask reply row status = %q, want it left failed", got.Status)
	}
	if got := f.mutation(t, "ghmut-ask-succeeded"); got.ExternalID != "777" {
		t.Fatalf("ask reply row ExternalID = %q, want 777 unchanged", got.ExternalID)
	}
}

type endlessHistoryStore struct {
	store.RepositoryMonitorStore
	calls     int
	firstPage *store.GitHubMutationRecord
}

func (s *endlessHistoryStore) ListGitHubMutationRecords(_ context.Context, filter store.GitHubMutationRecordFilter) ([]store.GitHubMutationRecord, string, error) {
	s.calls++
	ask := store.GitHubMutationRecord{ID: "ghmut-ask-" + strconv.Itoa(s.calls), Operation: repositoryMonitorIssueStatusCreateOperation, Reason: repositoryMonitorAskReplyReason, Status: repositoryMonitorRunPhaseSucceeded, ExternalID: "777"}
	if s.calls == 1 && s.firstPage != nil {
		return []store.GitHubMutationRecord{*s.firstPage, ask}, "more", nil
	}
	return []store.GitHubMutationRecord{ask}, "more", nil
}

func TestRepositoryMonitorStatusCommentFindsCreateBehindAFullPageOfAskReplies(t *testing.T) {
	f := newMutationRecoveryFixture(t, "behind-ask-replies")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	status := abandonedMutation("ghmut-status-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
	status.ExternalID, status.GitHubURL = "5005", "https://github.com/orka-agents/orka/issues/44#issuecomment-5005"
	status.CreatedAt = time.Now().Add(-48 * time.Hour)
	f.seedMutation(t, status)
	for i := range repositoryMonitorMutationHistoryLimit + 1 {
		ask := abandonedMutation("ghmut-ask-"+strconv.Itoa(i), repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseSucceeded, item)
		ask.Reason, ask.ExternalID = repositoryMonitorAskReplyReason, strconv.Itoa(1000+i)
		ask.CreatedAt = time.Now().Add(-time.Duration(i) * time.Minute)
		f.seedMutation(t, ask)
	}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 0 || len(f.github.patchPaths) != 1 || !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/5005") {
		t.Fatalf("posts = %d, patched %v, want the status comment 5005 patched and nothing posted", f.github.posts, f.github.patchPaths)
	}
}

func TestRepositoryMonitorStatusCommentFailsClosedWhenHistoryIsTooLong(t *testing.T) {
	f := newMutationRecoveryFixture(t, "history-too-long")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	endless := &endlessHistoryStore{RepositoryMonitorStore: f.db}
	f.reconciler.Store = endless

	err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
	if !errors.Is(err, errRepositoryMonitorMutationHistoryTruncated) {
		t.Fatalf("upsert error = %v, want a truncated history error", err)
	}
	if f.github.posts != 0 || endless.calls != repositoryMonitorMutationHistoryMaxPages+1 {
		t.Fatalf("posts = %d, history reads = %d, want 0 and %d", f.github.posts, endless.calls, repositoryMonitorMutationHistoryMaxPages+1)
	}
}

func TestRepositoryMonitorStatusCommentRecoveredDeletedCommentIsRecreatedOnce(t *testing.T) {
	f := newMutationRecoveryFixture(t, "recovered-deleted")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	prior := abandonedMutation("ghmut-succeeded-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
	prior.ExternalID, prior.GitHubURL = "5005", "https://github.com/orka-agents/orka/issues/44#issuecomment-5005"
	f.seedMutation(t, prior)
	f.github.patchStatus = http.StatusNotFound

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.patches != 1 || f.github.posts != 1 || item.StatusCommentID != "7001" {
		t.Fatalf("patches = %d, posts = %d, comment ID = %q, want one failed update then one replacement 7001", f.github.patches, f.github.posts, item.StatusCommentID)
	}
}

func TestRepositoryMonitorStatusCommentRecoversNewestSucceededCreate(t *testing.T) {
	f := newMutationRecoveryFixture(t, "newest-succeeded")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	older := abandonedMutation("ghmut-older-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
	older.ExternalID, older.GitHubURL = "111", "https://github.com/orka-agents/orka/issues/44#issuecomment-111"
	older.CreatedAt = time.Now().Add(-2 * time.Hour)
	f.seedMutation(t, older)
	newer := abandonedMutation("ghmut-newer-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
	newer.ExternalID, newer.GitHubURL = "222", "https://github.com/orka-agents/orka/issues/44#issuecomment-222"
	newer.CreatedAt = time.Now().Add(-time.Hour)
	f.seedMutation(t, newer)

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if len(f.github.patchPaths) != 1 || !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/222") {
		t.Fatalf("patched %v, want the newest succeeded create's comment 222", f.github.patchPaths)
	}
}

func TestRepositoryMonitorGraphQLTypeOverridesMessageForRateLimitClassification(t *testing.T) {
	typed := &repositoryMonitorGraphQLError{Type: "NOT_FOUND", Message: "Could not resolve to a Repository with the name 'acme/abuse-reports'."}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(typed)); got != repositoryMonitorRunFailurePermanent {
		t.Fatalf("failure state = %q, want permanent for a typed NOT_FOUND naming abuse-reports", got)
	}
	untyped := &repositoryMonitorGraphQLError{Message: "API rate limit exceeded"}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(untyped)); got != "github_rate_limited" {
		t.Fatalf("failure state = %q, want github_rate_limited for an untyped rate-limit message", got)
	}
}

func TestRepositoryMonitorLookupTransportErrorsOnlyRetryWhenTransient(t *testing.T) {
	cert := &url.Error{Op: "Post", URL: "https://api.github.com/graphql", Err: x509.UnknownAuthorityError{}}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(cert)); got != repositoryMonitorRunFailurePermanent {
		t.Fatalf("failure state for a certificate failure = %q, want permanent", got)
	}
	dns := &url.Error{Op: "Post", URL: "https://api.github.com/graphql", Err: &net.DNSError{Err: "server misbehaving", IsTemporary: true}}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(dns)); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("failure state for a temporary DNS failure = %q, want retry_scheduled", got)
	}
	timeout := &url.Error{Op: "Post", URL: "https://api.github.com/graphql", Err: context.DeadlineExceeded}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(timeout)); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("failure state for a timeout = %q, want retry_scheduled", got)
	}
}

func TestRepositoryMonitorExternalThreadHandlerResolvesAndAcknowledgesOnlyAfterTheReplyLands(t *testing.T) {
	job := externalReplyRecoveryJob()
	thread := repositoryMonitorExternalReviewThread{ThreadID: "PRRT_1", Revision: "rev-1", IsBot: true}
	cases := []struct {
		name         string
		seed         func(*mutationRecoveryFixture, string)
		configure    func(*mutationRecoveryGitHub)
		wantResolves int
		wantAck      bool
	}{
		{name: "reply posted", wantResolves: 1, wantAck: true},
		{name: "reply deferred while in flight", seed: func(f *mutationRecoveryFixture, id string) {
			now := time.Now()
			f.seedMutation(t, &store.GitHubMutationRecord{ID: id, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: repositoryMonitorAutomergeStateStarted, PendingAt: &now, CreatedAt: now})
		}, wantResolves: 0, wantAck: false},
		{name: "reply lookup fails", seed: func(f *mutationRecoveryFixture, id string) {
			longAgo := time.Now().Add(-time.Hour)
			f.seedMutation(t, &store.GitHubMutationRecord{ID: id, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: repositoryMonitorAutomergeStateStarted, PendingAt: &longAgo, CreatedAt: longAgo})
		}, configure: func(g *mutationRecoveryGitHub) { g.lookupStatus = http.StatusBadGateway }, wantResolves: 0, wantAck: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "handler-"+strings.ReplaceAll(tc.name, " ", "-"))
			if tc.seed != nil {
				tc.seed(f, repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA))
			}
			if tc.configure != nil {
				tc.configure(f.github)
			}
			handler := repositoryMonitorExternalThreadHandler{
				reconciler:   f.reconciler,
				monitor:      f.monitor,
				job:          job,
				token:        "test-token",
				spec:         corev1alpha1.RepositoryMonitorRepairExternalCommentsSpec{ResolveBots: true},
				replyOnFix:   true,
				shortPushed:  "bbbbbbb",
				marker:       repositoryMonitorExternalReplyMarker(f.monitor, job),
				headMatches:  true,
				allowed:      map[string]repositoryMonitorExternalReviewThread{"PRRT_1": thread},
				seenThreadID: map[string]bool{},
			}
			_ = handler.handle(t.Context(), repositoryMonitorAddressedThread{ThreadID: "PRRT_1", Status: repositoryMonitorExternalThreadStatusFixed})

			if f.github.resolves != tc.wantResolves {
				t.Fatalf("thread resolutions = %d, want %d", f.github.resolves, tc.wantResolves)
			}
			ackID := repositoryMonitorExternalAckMutationID(f.monitor, job.PRNumber, "PRRT_1", "rev-1")
			_, err := f.db.GetGitHubMutationRecord(t.Context(), f.monitor.Namespace, ackID)
			if acked := err == nil; acked != tc.wantAck {
				t.Fatalf("acknowledged = %v, want %v", acked, tc.wantAck)
			}
		})
	}
}

func TestRepositoryMonitorStatusCommentUpdateRedoesWithoutLookup(t *testing.T) {
	f := newMutationRecoveryFixture(t, "update-redo")
	item, record, mutationID := issueStatusRecoveryInputs(f, "update_comment")
	item.StatusCommentID = "9001"
	f.seedMutation(t, abandonedMutation(mutationID, "update_comment", repositoryMonitorAutomergeStateStarted, item))

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.patches != 1 || f.github.lookups != 0 || f.github.posts != 0 {
		t.Fatalf("patches = %d, lookups = %d, posts = %d, want 1, 0, 0", f.github.patches, f.github.lookups, f.github.posts)
	}
}

func TestRepositoryMonitorStatusCommentDecodeFailureSettlesMutationAndRetryAdopts(t *testing.T) {
	f := newMutationRecoveryFixture(t, "decode-failure")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.github.postBody = "not json"

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite an undecodable response")
	}
	if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseFailed || got.Error == "" {
		t.Fatalf("mutation = (%q, %q), want failed with the decode error", got.Status, got.Error)
	}
	f.github.postBody = ""
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("recovery upsert error = %v", err)
	}
	if f.github.posts != 1 || f.github.patches != 1 {
		t.Fatalf("posts = %d, patches = %d, want the retry to adopt and patch the existing comment", f.github.posts, f.github.patches)
	}
}

func TestRepositoryMonitorLaterActionRecordAdoptsCommentFromInterruptedCreate(t *testing.T) {
	f := newMutationRecoveryFixture(t, "later-record")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
	record.ID = "implementation-44"

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 0 {
		t.Fatalf("posted %d status comments for a later action record, want the existing comment patched", f.github.posts)
	}
	if got := f.mutation(t, "ghmut-prior-attempt"); got.Status != repositoryMonitorRunPhaseFailed || got.ExternalID != "" {
		t.Fatalf("original create row = (%q, %q), want it left failed without an attributed comment", got.Status, got.ExternalID)
	}
}

func TestRepositoryMonitorStatusCommentRecreatesAgainWhenRecreatedCommentIsAlsoDeleted(t *testing.T) {
	f := newMutationRecoveryFixture(t, "deleted-twice")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	item.StatusCommentID = "111"
	f.github.patchStatus = http.StatusNotFound

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("first upsert error = %v", err)
	}
	if item.StatusCommentID != "7001" || f.github.posts != 1 {
		t.Fatalf("after first deletion: comment ID = %q, posts = %d, want 7001 and 1", item.StatusCommentID, f.github.posts)
	}
	item.StatusCommentID = "7001"
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("second upsert error = %v", err)
	}
	if f.github.posts != 2 {
		t.Fatalf("posts = %d, want the comment recreated again after a second deletion", f.github.posts)
	}
}

func TestRepositoryMonitorStatusCommentAdoptionLeavesUnattributedCreatesUnsettled(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-in-flight-sibling")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	now := time.Now()
	inFlight := abandonedMutation("ghmut-live-attempt", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item)
	inFlight.PendingAt = &now
	f.seedMutation(t, inFlight)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if got := f.mutation(t, "ghmut-live-attempt"); got.Status != repositoryMonitorAutomergeStateStarted {
		t.Fatalf("in-flight create row status = %q, want it left started", got.Status)
	}
	if got := f.mutation(t, "ghmut-prior-attempt"); got.Status != repositoryMonitorRunPhaseFailed || got.Error != "rejected" {
		t.Fatalf("earlier create row = (%q, %q), want it left failed with its error", got.Status, got.Error)
	}
	if item.StatusCommentID != "5005" || f.github.posts != 0 {
		t.Fatalf("comment ID = %q, posts = %d, want the owned comment adopted and nothing posted", item.StatusCommentID, f.github.posts)
	}
}

func TestRepositoryMonitorStatusCommentAdoptionPersistsIDWhenUpdateFails(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-update-fails")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
	f.github.patchStatus = http.StatusInternalServerError

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a failed update")
	}
	f.github.patchStatus = 0
	retryItem := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, retryItem, record); err != nil {
		t.Fatalf("retry upsert error = %v", err)
	}
	if f.github.posts != 0 {
		t.Fatalf("posted %d status comments after a failed update of an adopted comment, want 0", f.github.posts)
	}
}

func TestRepositoryMonitorStatusCommentAdoptedCommentGoneStopsAfterOneRecreate(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopted-gone")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.seedUnsettledCreate(t, item)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
	f.github.patchStatus = http.StatusNotFound

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.lookups != 1 || f.github.patches != 1 || f.github.posts != 1 {
		t.Fatalf("lookups = %d, patches = %d, posts = %d, want 1, 1, 1", f.github.lookups, f.github.patches, f.github.posts)
	}
	if item.StatusCommentID != "7001" {
		t.Fatalf("status comment ID = %q, want the recreated comment 7001 and not the adopted deleted one", item.StatusCommentID)
	}
	if got := f.mutation(t, "ghmut-prior-attempt"); got.ExternalID != "" || got.Status != repositoryMonitorRunPhaseFailed {
		t.Fatalf("earlier create row = (%q, %q), want it left failed without an attributed comment", got.Status, got.ExternalID)
	}
}

func TestRepositoryMonitorSafeLookupErrorKeepsTransientClassification(t *testing.T) {
	for name, cause := range map[string]error{
		"eof":              io.EOF,
		"unexpected eof":   io.ErrUnexpectedEOF,
		"connection reset": errors.New("read tcp: connection reset by peer " + mutationRecoverySentinel),
	} {
		t.Run(name, func(t *testing.T) {
			safe := repositoryMonitorSafeLookupError(fmt.Errorf("GitHub GraphQL request failed: %w", cause))
			if got := repositoryMonitorRunFailureState(safe); got != repositoryMonitorRunRetryScheduled {
				t.Fatalf("failure state = %q, want %q", got, repositoryMonitorRunRetryScheduled)
			}
			if strings.Contains(safe.Error(), mutationRecoverySentinel) {
				t.Fatalf("error leaks upstream detail: %v", safe)
			}
		})
	}
	if got := repositoryMonitorRunFailureState(repositoryMonitorSafeLookupError(errors.New("GitHub GraphQL error: " + mutationRecoverySentinel))); got != repositoryMonitorRunFailurePermanent {
		t.Fatalf("failure state for a non-transient lookup error = %q, want permanent", got)
	}
}

func TestRepositoryMonitorStatusCommentSkipsLookupWithoutUnsettledCreate(t *testing.T) {
	f := newMutationRecoveryFixture(t, "fresh-create")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.lookups != 0 || f.github.posts != 1 {
		t.Fatalf("lookups = %d, posts = %d, want 0 and 1 for a first create", f.github.lookups, f.github.posts)
	}
}

func TestRepositoryMonitorInFlightStartedMutationStillDefers(t *testing.T) {
	f := newMutationRecoveryFixture(t, "in-flight")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	mutation := abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item)
	now := time.Now()
	mutation.PendingAt = &now
	f.seedMutation(t, mutation)

	err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("upsert error = %v, want conflict", err)
	}
	if f.github.posts != 0 || f.github.patches != 0 {
		t.Fatalf("wrote to GitHub for an in-flight mutation: posts = %d, patches = %d", f.github.posts, f.github.patches)
	}
	if got := repositoryMonitorRunFailureState(err); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("run failure state for an in-flight mutation = %q, want %q", got, repositoryMonitorRunRetryScheduled)
	}
}

func externalReplyRecoveryJob() *store.RepairJob {
	return &store.RepairJob{PRNumber: 12, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PushedSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
}

func TestRepositoryMonitorAbandonedExternalReplyReconcilesBeforeSending(t *testing.T) {
	job := externalReplyRecoveryJob()
	cases := []struct {
		name        string
		status      string
		marker      func(*corev1alpha1.RepositoryMonitor) string
		viewer      bool
		wantReplies int
	}{
		{name: "owned marker adopted after crash", status: repositoryMonitorAutomergeStateStarted, marker: func(m *corev1alpha1.RepositoryMonitor) string { return repositoryMonitorExternalReplyMarker(m, job) }, viewer: true, wantReplies: 0},
		{name: "owned marker adopted after timeout", status: repositoryMonitorRunPhaseFailed, marker: func(m *corev1alpha1.RepositoryMonitor) string { return repositoryMonitorExternalReplyMarker(m, job) }, viewer: true, wantReplies: 0},
		{name: "forged marker does not suppress the reply", status: repositoryMonitorAutomergeStateStarted, marker: func(m *corev1alpha1.RepositoryMonitor) string { return repositoryMonitorExternalReplyMarker(m, job) }, viewer: false, wantReplies: 1},
		{name: "another monitor's marker does not suppress the reply", status: repositoryMonitorAutomergeStateStarted, marker: func(*corev1alpha1.RepositoryMonitor) string {
			return repositoryMonitorExternalReplyMarker(&corev1alpha1.RepositoryMonitor{}, job)
		}, viewer: true, wantReplies: 1},
		{name: "no marker sends once", status: repositoryMonitorAutomergeStateStarted, wantReplies: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "ext-reply")
			mutationID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
			longAgo := time.Now().Add(-time.Hour)
			f.seedMutation(t, &store.GitHubMutationRecord{ID: mutationID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: tc.status, PendingAt: &longAgo, CreatedAt: longAgo})
			if tc.marker != nil {
				f.github.comments = []map[string]any{ownedMarkerComment(1, "x "+tc.marker(f.monitor), tc.viewer)}
			}

			if err := f.reconciler.postRepositoryMonitorExternalThreadReply(t.Context(), f.monitor, job, "PRRT_1", "body "+repositoryMonitorExternalReplyMarker(f.monitor, job), "test-token"); err != nil {
				t.Fatalf("reply error = %v", err)
			}
			if f.github.replies != tc.wantReplies {
				t.Fatalf("replies sent = %d, want %d", f.github.replies, tc.wantReplies)
			}
			if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseSucceeded {
				t.Fatalf("mutation status = %q, want succeeded", got.Status)
			}
		})
	}
}

func TestRepositoryMonitorAbandonedExternalReplyFailsClosedOnTruncatedLookup(t *testing.T) {
	f := newMutationRecoveryFixture(t, "ext-reply-truncated")
	job := externalReplyRecoveryJob()
	mutationID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
	longAgo := time.Now().Add(-time.Hour)
	f.seedMutation(t, &store.GitHubMutationRecord{ID: mutationID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: repositoryMonitorAutomergeStateStarted, PendingAt: &longAgo, CreatedAt: longAgo})
	f.github.hasPrevious = true

	err := f.reconciler.postRepositoryMonitorExternalThreadReply(t.Context(), f.monitor, job, "PRRT_1", "body", "test-token")
	if !errors.Is(err, errRepositoryMonitorMarkerLookupTruncated) {
		t.Fatalf("reply error = %v, want truncated lookup", err)
	}
	if f.github.replies != 0 {
		t.Fatalf("sent %d replies after a truncated lookup, want 0", f.github.replies)
	}
}

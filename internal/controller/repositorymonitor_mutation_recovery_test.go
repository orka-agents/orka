package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

type mutationRecoveryGitHub struct {
	mu            sync.Mutex
	comments      []map[string]any
	hasPrevious   bool
	lookupStatus  int
	posts         int
	patches       int
	replies       int
	lookups       int
	postBody      string
	postStatus    int
	lookupBefores []string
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
			if strings.Contains(body.Query, "addPullRequestReviewThreadReply") {
				g.replies++
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"addPullRequestReviewThreadReply": map[string]any{"comment": map[string]any{"id": "PRRC_new"}}}})
				return
			}
			g.lookups++
			before, _ := body.Variables["before"].(string)
			g.lookupBefores = append(g.lookupBefores, before)
			if g.lookupStatus != 0 {
				w.WriteHeader(g.lookupStatus)
				return
			}
			page := map[string]any{"nodes": g.comments, "pageInfo": map[string]any{"hasPreviousPage": g.hasPrevious, "startCursor": "cursor"}}
			comments := map[string]any{"comments": page}
			data := map[string]any{"node": comments}
			if strings.Contains(body.Query, "issue(number") {
				data = map[string]any{"repository": map[string]any{"issue": comments}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case req.Method == http.MethodPost:
			g.posts++
			status := g.postStatus
			if status == 0 {
				status = http.StatusCreated
			}
			w.WriteHeader(status)
			if g.postBody != "" {
				_, _ = w.Write([]byte(g.postBody))
				return
			}
			_, _ = w.Write([]byte(`{"id":7001,"html_url":"https://github.com/orka-agents/orka/issues/44#issuecomment-7001"}`))
		case req.Method == http.MethodPatch:
			g.patches++
			_, _ = w.Write([]byte(`{"id":9001,"html_url":"https://github.com/orka-agents/orka/issues/44#issuecomment-9001"}`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
	})
}

type mutationRecoveryFixture struct {
	reconciler *RepositoryMonitorReconciler
	monitor    *corev1alpha1.RepositoryMonitor
	db         store.RepositoryMonitorStore
	github     *mutationRecoveryGitHub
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
		monitor: monitor,
		db:      db,
		github:  github,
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

func (f *mutationRecoveryFixture) mutation(t *testing.T, id string) *store.GitHubMutationRecord {
	t.Helper()
	got, err := f.db.GetGitHubMutationRecord(t.Context(), f.monitor.Namespace, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func issueStatusRecoveryInputs(f *mutationRecoveryFixture, operation string) (*store.MonitorItem, *store.ActionRecord, string) {
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	record := &store.ActionRecord{ID: "plan-44", CommandEventID: "cmd-plan", ActionKind: repositoryMonitorIssueActionPlan}
	return item, record, "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+operation)
}

func abandonedMutation(id, operation, status string, item *store.MonitorItem) *store.GitHubMutationRecord {
	longAgo := time.Now().Add(-time.Hour)
	return &store.GitHubMutationRecord{
		ID: id, Operation: operation, TargetKind: item.Kind, TargetNumber: item.Number,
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

func TestRepositoryMonitorAbandonedStatusCommentAdoptsOwnedMarkerWithoutPosting(t *testing.T) {
	for _, status := range []string{repositoryMonitorAutomergeStateStarted, repositoryMonitorRunPhaseFailed} {
		t.Run(status, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "adopt-"+status)
			item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
			f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, status, item))
			f.github.comments = []map[string]any{ownedMarkerComment(5005, repositoryMonitorIssueStatusMarker(f.monitor.Name, 44)+"\n\nbody", true)}

			if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
				t.Fatalf("upsert error = %v", err)
			}
			if f.github.posts != 0 {
				t.Fatalf("posted %d status comments, want 0", f.github.posts)
			}
			current, err := f.db.GetMonitorItem(t.Context(), f.monitor.Namespace, f.monitor.Name, item.Kind, item.ItemKey)
			if err != nil {
				t.Fatal(err)
			}
			if current.StatusCommentID != "5005" {
				t.Fatalf("status comment ID = %q, want adopted 5005", current.StatusCommentID)
			}
			if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseSucceeded || got.ExternalID != "5005" {
				t.Fatalf("mutation = (%q, %q), want succeeded with adopted ID", got.Status, got.ExternalID)
			}
		})
	}
}

func TestRepositoryMonitorAbandonedStatusCommentIgnoresForgedMarker(t *testing.T) {
	f := newMutationRecoveryFixture(t, "forged-marker")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.github.comments = []map[string]any{ownedMarkerComment(5005, repositoryMonitorIssueStatusMarker(f.monitor.Name, 44), false)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if f.github.posts != 1 {
		t.Fatalf("posted %d status comments, want exactly 1", f.github.posts)
	}
	if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseSucceeded || got.ExternalID != "7001" {
		t.Fatalf("mutation = (%q, %q), want succeeded with new comment 7001", got.Status, got.ExternalID)
	}
}

func TestRepositoryMonitorAbandonedStatusCommentAdoptsIDBeyondInt32(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-large-id")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.github.comments = []map[string]any{ownedMarkerComment(4294967301, repositoryMonitorIssueStatusMarker(f.monitor.Name, 44), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if got := f.mutation(t, mutationID); got.ExternalID != "4294967301" {
		t.Fatalf("adopted comment ID = %q, want 4294967301", got.ExternalID)
	}
}

func TestRepositoryMonitorAbandonedStatusCommentRefusesAdoptionWithoutUsableID(t *testing.T) {
	f := newMutationRecoveryFixture(t, "adopt-no-id")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.github.comments = []map[string]any{ownedMarkerComment(0, repositoryMonitorIssueStatusMarker(f.monitor.Name, 44), true)}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded without a usable comment ID")
	}
	if f.github.posts != 0 {
		t.Fatalf("posted %d status comments, want 0", f.github.posts)
	}
	if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseFailed || got.ExternalID == "0" {
		t.Fatalf("mutation = (%q, %q), want failed without ID 0", got.Status, got.ExternalID)
	}
}

func TestRepositoryMonitorAbandonedStatusCommentPostsOnceWhenMarkerAbsent(t *testing.T) {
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

func TestRepositoryMonitorAbandonedStatusCommentFailsClosedWhenLookupIsTruncated(t *testing.T) {
	f := newMutationRecoveryFixture(t, "lookup-truncated")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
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
	if got := f.mutation(t, mutationID); got.Status != repositoryMonitorRunPhaseFailed {
		t.Fatalf("mutation status = %q, want failed so the next pass reconciles again", got.Status)
	}
}

func TestRepositoryMonitorAbandonedStatusCommentFailsClosedWhenLookupErrors(t *testing.T) {
	f := newMutationRecoveryFixture(t, "lookup-error")
	item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.github.lookupStatus = http.StatusBadGateway

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a failed GitHub lookup")
	}
	if f.github.posts != 0 {
		t.Fatalf("posted %d status comments after a failed lookup, want 0", f.github.posts)
	}
}

func TestRepositoryMonitorAbandonedStatusCommentUpdateRedoesWithoutLookup(t *testing.T) {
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

func TestRepositoryMonitorStatusCommentDecodeFailureSettlesMutation(t *testing.T) {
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
	f.github.comments = []map[string]any{ownedMarkerComment(5005, repositoryMonitorIssueStatusMarker(f.monitor.Name, 44), true)}
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("recovery upsert error = %v", err)
	}
	if f.github.posts != 1 {
		t.Fatalf("posts = %d, want the retry to adopt the existing comment", f.github.posts)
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
	if f.github.posts != 0 || f.github.lookups != 0 {
		t.Fatalf("contacted GitHub for an in-flight mutation: posts = %d, lookups = %d", f.github.posts, f.github.lookups)
	}
	if got := repositoryMonitorRunFailureState(err); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("run failure state for an in-flight mutation = %q, want %q", got, repositoryMonitorRunRetryScheduled)
	}
}

func externalReplyRecoveryJob() *store.RepairJob {
	return &store.RepairJob{PRNumber: 12, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PushedSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
}

func TestRepositoryMonitorAbandonedExternalReplyReconcilesBeforeSending(t *testing.T) {
	cases := []struct {
		name        string
		status      string
		comments    []map[string]any
		wantReplies int
	}{
		{name: "owned marker adopted after crash", status: repositoryMonitorAutomergeStateStarted, comments: []map[string]any{ownedMarkerComment(1, "x "+repositoryMonitorExternalReplyMarker(externalReplyRecoveryJob()), true)}, wantReplies: 0},
		{name: "owned marker adopted after timeout", status: repositoryMonitorRunPhaseFailed, comments: []map[string]any{ownedMarkerComment(1, repositoryMonitorExternalReplyMarker(externalReplyRecoveryJob()), true)}, wantReplies: 0},
		{name: "forged marker does not suppress the reply", status: repositoryMonitorAutomergeStateStarted, comments: []map[string]any{ownedMarkerComment(1, repositoryMonitorExternalReplyMarker(externalReplyRecoveryJob()), false)}, wantReplies: 1},
		{name: "no marker sends once", status: repositoryMonitorAutomergeStateStarted, wantReplies: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "ext-reply")
			job := externalReplyRecoveryJob()
			mutationID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
			longAgo := time.Now().Add(-time.Hour)
			f.seedMutation(t, &store.GitHubMutationRecord{ID: mutationID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, Status: tc.status, PendingAt: &longAgo, CreatedAt: longAgo})
			f.github.comments = tc.comments

			if err := f.reconciler.postRepositoryMonitorExternalThreadReply(t.Context(), f.monitor, job, "PRRT_1", "body "+repositoryMonitorExternalReplyMarker(job), "test-token"); err != nil {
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

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type repositoryMonitorFindingThreadsGitHub struct {
	t           *testing.T
	mu          sync.Mutex
	currentHead string
	patched     []string
	resolved    []string
	failPatches int
}

func (g *repositoryMonitorFindingThreadsGitHub) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(req.Body)
	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1":
		_, _ = w.Write([]byte(`{"number":1,"state":"open","draft":false,"base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"` + g.currentHead + `","repo":{"full_name":"orka-agents/orka"}},"labels":[]}`))
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1/reviews/123/comments":
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 501, "body": "**P1: Bug**\n\n<!-- orka:repo-monitor-inline review=r1 finding=f-aaaa -->"},
			{"id": 502, "body": "**P1: Other**\n\n<!-- orka:repo-monitor-inline review=r1 finding=f-bbbb -->"},
			{"id": 503, "body": "A human reply"},
		})
	case req.Method == http.MethodPost && req.URL.Path == "/graphql" && strings.Contains(string(body), "reviewThreads"):
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
			{"id":"T501","isResolved":false,"comments":{"nodes":[{"databaseId":501}]}},
			{"id":"T502","isResolved":false,"comments":{"nodes":[{"databaseId":502}]}}
		],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`))
	case req.Method == http.MethodPost && req.URL.Path == "/graphql" && strings.Contains(string(body), "resolveReviewThread"):
		var request struct {
			Variables map[string]string `json:"variables"`
		}
		_ = json.Unmarshal(body, &request)
		g.resolved = append(g.resolved, request.Variables["thread"])
		_, _ = w.Write([]byte(`{"data":{"resolveReviewThread":{"thread":{"id":"x","isResolved":true}}}}`))
	case req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/repos/orka-agents/orka/pulls/comments/") && g.failPatches > 0:
		g.failPatches--
		http.Error(w, "unavailable", http.StatusBadGateway)
	case req.Method == http.MethodPatch && strings.HasPrefix(req.URL.Path, "/repos/orka-agents/orka/pulls/comments/"):
		var update map[string]string
		_ = json.Unmarshal(body, &update)
		g.patched = append(g.patched, strings.TrimPrefix(req.URL.Path, "/repos/orka-agents/orka/pulls/comments/")+":"+update["body"])
		_, _ = w.Write([]byte(`{}`))
	default:
		g.t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		http.NotFound(w, req)
	}
}

func TestRepositoryMonitorMarksFixedFindingThreads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	github := &repositoryMonitorFindingThreadsGitHub{t: t, currentHead: "moved99"}
	server := httptest.NewServer(github)
	defer server.Close()

	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("threads")
	monitor.Spec.Review.Publish.Enabled = true
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}
	if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{ID: "pub-old", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 1, HeadSHA: "old", Phase: repositoryMonitorPublishPhaseSucceeded, GitHubReviewID: "123", InlineCommentCount: 2}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{ID: "pub-summary", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 1, HeadSHA: "older", Phase: repositoryMonitorPublishPhaseSucceeded, GitHubReviewID: "124"}); err != nil {
		t.Fatal(err)
	}
	findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{
		{ID: "f-aaaa", Title: "Bug", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "newhead1"},
		{ID: "f-bbbb", Title: "Other", Status: repositoryMonitorFindingStatusOpen},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ReviewRecord{ID: "review-new", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "newhead1", Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: findingsJSON}
	item := &store.MonitorItem{Number: 1}
	if err := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, record); err != nil {
		t.Fatal(err)
	}
	if len(github.patched) != 0 || len(github.resolved) != 0 {
		t.Fatalf("marked threads for a head that moved: patched=%q resolved=%q", github.patched, github.resolved)
	}
	github.currentHead = "newhead1"
	skipped := *record
	skipped.ID, skipped.Verdict = "review-skipped", repositoryMonitorVerdictSkipped
	if err := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, &skipped); err != nil {
		t.Fatal(err)
	}
	if len(github.patched) != 0 || len(github.resolved) != 0 {
		t.Fatalf("marked threads for a skipped review: patched=%q resolved=%q", github.patched, github.resolved)
	}
	for range 2 {
		if err := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, record); err != nil {
			t.Fatal(err)
		}
	}
	if len(github.patched) != 1 || !strings.HasPrefix(github.patched[0], "501:**Fixed** in `newhead1`.\n\n**P1: Bug**") {
		t.Fatalf("patched comments = %q, want only the fixed finding's comment, once", github.patched)
	}
	if len(github.resolved) != 1 || github.resolved[0] != "T501" {
		t.Fatalf("resolved threads = %q, want T501 once", github.resolved)
	}
	rereview := *record
	rereview.ID = "review-rereview"
	if err := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, &rereview); err != nil {
		t.Fatal(err)
	}
	if len(github.patched) != 1 || len(github.resolved) != 1 {
		t.Fatalf("a same-head re-review marked again: patched=%q resolved=%q", github.patched, github.resolved)
	}

	restrictedJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{
		{ID: "f-aaaa", Title: "Bug", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "newhead1", SecuritySensitive: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, restricted := range []*store.ReviewRecord{
		{ID: "review-sensitive", HeadSHA: "newhead1", SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive, FindingsJSON: findingsJSON},
		{ID: "review-restricted", HeadSHA: "newhead1", Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: restrictedJSON},
	} {
		if err := r.markRepositoryMonitorFixedFindingThreads(ctx, monitor, item, restricted); err != nil {
			t.Fatal(err)
		}
	}
	if len(github.patched) != 1 || len(github.resolved) != 1 {
		t.Fatalf("marked a restricted finding: patched=%q resolved=%q", github.patched, github.resolved)
	}
}

func TestRepositoryMonitorRetriesFailedFindingThreadMarking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	github := &repositoryMonitorFindingThreadsGitHub{t: t, currentHead: "newhead1", failPatches: 1}
	server := httptest.NewServer(github)
	defer server.Close()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("threads-retry")
	monitor.Spec.Review.Publish.Enabled = true
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}
	if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{ID: "pub-old", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 1, HeadSHA: "old", Phase: repositoryMonitorPublishPhaseSucceeded, GitHubReviewID: "123", InlineCommentCount: 2}); err != nil {
		t.Fatal(err)
	}
	findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{{ID: "f-aaaa", Title: "Bug", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "newhead1"}})
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ReviewRecord{ID: "review-new", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "newhead1", Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: findingsJSON}
	if err := db.CreateReviewRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{Number: 1, HeadSHA: "newhead1", LastReviewID: record.ID}
	r.markRepositoryMonitorFixedFindingThreadsBestEffort(ctx, monitor, item, record)
	if len(github.patched) != 0 {
		t.Fatalf("patched = %q, want the failed update not recorded as done", github.patched)
	}
	attemptID := repositoryMonitorFindingThreadMarkingID(record)
	attempt, err := db.GetGitHubMutationRecord(ctx, monitor.Namespace, attemptID)
	if err != nil || attempt.Status != repositoryMonitorRunPhaseFailed {
		t.Fatalf("marking attempt = %+v err=%v, want a failed attempt recorded", attempt, err)
	}
	if err := r.retryRepositoryMonitorFindingThreadMarking(ctx, monitor, item); err != nil {
		t.Fatal(err)
	}
	if len(github.patched) != 0 {
		t.Fatalf("retried within the interval: patched = %q", github.patched)
	}
	earlier := time.Now().Add(-repositoryMonitorFindingThreadRetryInterval - time.Second)
	attempt.PendingAt = &earlier
	if err := db.UpdateGitHubMutationRecord(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if err := r.retryRepositoryMonitorFindingThreadMarking(ctx, monitor, item); err != nil {
		t.Fatal(err)
	}
	if len(github.patched) != 1 || len(github.resolved) != 1 || github.resolved[0] != "T501" {
		t.Fatalf("after retry: patched=%q resolved=%q, want the thread marked", github.patched, github.resolved)
	}
	if attempt, err = db.GetGitHubMutationRecord(ctx, monitor.Namespace, attemptID); err != nil || attempt.Status != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("marking attempt = %+v err=%v, want it settled", attempt, err)
	}
	if err := r.retryRepositoryMonitorFindingThreadMarking(ctx, monitor, item); err != nil || len(github.patched) != 1 {
		t.Fatalf("retried a settled attempt: patched=%q err=%v", github.patched, err)
	}
}

func TestRepositoryMonitorDeduplicateInlineFindings(t *testing.T) {
	t.Parallel()

	rawThreads := []repositoryMonitorRawExternalThread{
		{
			ID:         "T-orka-exact",
			IsResolved: false,
			IsOutdated: false,
			Path:       "internal/api/handler.go",
			Line:       42,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c1",
				Author:     "orka-bot",
				AuthorType: "Bot",
				Body:       "**P1: Unchecked error return from db.Close**\n\nAlways handle the error returned by `db.Close()`.\n\n<!-- orka:repo-monitor-inline review=rev-1 finding=f-111111 -->",
			}},
		},
		{
			ID:         "T-orka-drift",
			IsResolved: false,
			IsOutdated: false,
			Path:       "internal/controller/reconciler.go",
			Line:       100,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c2",
				Author:     "orka-bot",
				AuthorType: "Bot",
				Body:       "**P1: Nil pointer dereference on task status**\n\nCheck `task.Status` before dereferencing `task.Status.StartedAt`.\n\n<!-- orka:repo-monitor-inline review=rev-1 finding=f-222222 -->",
			}},
		},
		{
			ID:         "T-copilot",
			IsResolved: false,
			IsOutdated: false,
			Path:       "pkg/auth/token.go",
			Line:       88,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c3",
				Author:     "copilot-pull-request-reviewer",
				AuthorType: "Bot",
				Body:       "Potential SQL injection vulnerability when formatting `queryString` with unsanitized user input. Use parameterized queries instead.",
			}},
		},
		{
			ID:         "T-coderabbit-rule",
			IsResolved: false,
			IsOutdated: false,
			Path:       "pkg/exec/runner.go",
			Line:       55,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c4",
				Author:     "coderabbitai[bot]",
				AuthorType: "Bot",
				Body:       "Security finding (G204): subprocess launched with variable command arguments.",
			}},
		},
		{
			ID:         "T-resolved",
			IsResolved: true,
			IsOutdated: false,
			Path:       "internal/store/sqlite.go",
			Line:       30,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c5",
				Author:     "orka-bot",
				AuthorType: "Bot",
				Body:       "**P1: Missing transaction rollback**\n\nRollback the transaction on error.\n\n<!-- orka:repo-monitor-inline review=rev-0 finding=f-333333 -->",
			}},
		},
		{
			ID:         "T-outdated",
			IsResolved: false,
			IsOutdated: true,
			Path:       "internal/store/sqlite.go",
			Line:       60,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c6",
				Author:     "copilot-pull-request-reviewer",
				AuthorType: "Bot",
				Body:       "Context cancellation is not checked inside the retry loop.",
			}},
		},
	}

	candidates := []repositoryMonitorReviewFinding{
		{
			ID:       "f-new-1",
			Priority: "P1",
			File:     "internal/api/handler.go",
			Line:     42,
			Title:    "Unchecked error return from db.Close",
			Body:     "Handle the error returned by db.Close().",
		},
		{
			ID:       "f-new-2",
			Priority: "P1",
			File:     "internal/controller/reconciler.go",
			Line:     108,
			Title:    "Nil pointer dereference on task status",
			Body:     "Guard against nil task.Status.StartedAt.",
		},
		{
			ID:       "f-new-3",
			Priority: "P0",
			File:     "pkg/auth/token.go",
			Line:     91,
			Title:    "SQL injection via unsanitized queryString",
			Body:     "User input is interpolated directly into `queryString` without parameterized queries.",
		},
		{
			ID:       "f-new-4",
			Priority: "P1",
			File:     "pkg/exec/runner.go",
			Line:     58,
			Title:    "Command injection risk (G204)",
			Body:     "Avoid passing variable args to exec.Command.",
		},
		{
			ID:       "f-distinct-1",
			Priority: "P1",
			File:     "pkg/auth/token.go",
			Line:     90,
			Title:    "Goroutine leak on context timeout",
			Body:     "The background refresh goroutine never exits when ctx is canceled.",
		},
		{
			ID:       "f-reappeared-resolved",
			Priority: "P1",
			File:     "internal/store/sqlite.go",
			Line:     30,
			Title:    "Missing transaction rollback",
			Body:     "Rollback the transaction on error.",
		},
		{
			ID:       "f-reappeared-outdated",
			Priority: "P2",
			File:     "internal/store/sqlite.go",
			Line:     60,
			Title:    "Context cancellation ignored in retry loop",
			Body:     "Context cancellation is not checked inside the retry loop.",
		},
	}

	kept, dups := repositoryMonitorDeduplicateInlineFindings(candidates, rawThreads)

	if len(dups) != 1 || dups[0].FindingID != "f-new-1" || dups[0].ExistingThreadID != "T-orka-exact" {
		t.Fatalf("duplicates = %+v, want only f-new-1 against T-orka-exact", dups)
	}
	if len(kept) != len(candidates)-1 {
		t.Fatalf("kept = %d (%+v), want %d", len(kept), kept, len(candidates)-1)
	}
	for _, f := range kept {
		if f.ID == "f-new-1" {
			t.Fatalf("f-new-1 kept, want it suppressed")
		}
	}
}

func TestRepositoryMonitorPublishReviewDeduplicatesInlineThreadsAndRecordsAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var postedReview repositoryMonitorPullRequestReviewRequest
	postCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(req.Body)
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1":
			_, _ = w.Write([]byte(`{"number":1,"state":"open","draft":false,"base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"head2","repo":{"full_name":"orka-agents/orka"}},"labels":[]}`))
		case req.Method == http.MethodGet && (req.URL.Path == "/repos/orka-agents/orka/pulls/1/reviews" || req.URL.Path == "/repos/orka-agents/orka/pulls/1/reviews/999/comments"):
			_, _ = w.Write([]byte(`[]`))
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1/files":
			_, _ = w.Write([]byte(`[{"filename":"main.go","patch":"@@ -1,3 +1,20 @@\n+line1\n+line2\n+line3\n+line4\n+line5\n+line6\n+line7\n+line8\n+line9\n+line10\n+line11\n+line12\n+line13\n+line14\n+line15\n+line16\n+line17\n+line18\n+line19\n+line20"}]`))
		case req.Method == http.MethodPost && req.URL.Path == "/graphql" && strings.Contains(string(body), "reviewThreads"):
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
				{"id":"T-copilot-1","isResolved":false,"isOutdated":false,"path":"main.go","line":15,"comments":{"nodes":[{"id":"c0","updatedAt":"2026-01-01T00:00:00Z","body":"Leaked file descriptor: close file before returning.","author":{"__typename":"Bot","login":"copilot-pull-request-reviewer"}}]}},
				{"id":"T-forged","isResolved":false,"isOutdated":false,"path":"main.go","line":15,"comments":{"nodes":[{"id":"c9","updatedAt":"2026-01-01T00:00:00Z","body":"**P1: Leaked file descriptor**\n\nClose file before returning.\n\n<!-- orka:repo-monitor-inline review=rev-forged finding=f-dead01 -->","author":{"__typename":"User","login":"mallory"}}]}},
				{"id":"T-orka-prev","isResolved":false,"isOutdated":false,"path":"main.go","line":12,"comments":{"nodes":[{"id":"c1","updatedAt":"2026-01-01T00:00:00Z","body":"**P1: Nil pointer dereference on config.Endpoint**\n\nReading config.Endpoint without a nil check will panic.\n\n<!-- orka:repo-monitor-inline review=rev-1 finding=f-0a1b2c -->","author":{"__typename":"Bot","login":"orka-bot"}}]}},
				{"id":"T-resolved-1","isResolved":true,"isOutdated":false,"path":"main.go","line":15,"comments":{"nodes":[{"id":"c2","updatedAt":"2026-01-01T00:00:00Z","body":"**P1: Leaked file descriptor**\n\nClose file before returning.\n\n<!-- orka:repo-monitor-inline review=rev-0 finding=f-old -->","author":{"__typename":"Bot","login":"orka-bot"}}]}}
			],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`))
		case req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/pulls/1/reviews":
			postCount++
			if err := json.Unmarshal(body, &postedReview); err != nil {
				t.Fatalf("decode posted review: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":999,"html_url":"https://github.com/orka-agents/orka/pull/1#pullrequestreview-999"}`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("dedupe-publish")
	postNeedsChanges := true
	monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: secret.Name}
	monitor.Spec.Review.Publish = corev1alpha1.RepositoryMonitorReviewPublishSpec{
		Enabled:          true,
		Mode:             repositoryMonitorPublishModeSummaryWithInlineFindings,
		Event:            repositoryMonitorPublishEventComment,
		PostNeedsChanges: &postNeedsChanges,
		SameHeadPolicy:   repositoryMonitorPublishSameHeadPolicySkip,
		Inline: corev1alpha1.RepositoryMonitorReviewPublishInlineSpec{
			Enabled:     true,
			MinPriority: "P2",
		},
	}
	task := repositoryMonitorReviewIngestTestTask("dedupe-task", monitor.Name, 1, "head2")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret, task)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}

	findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{
		{
			ID: "f-dup-orka", Priority: "P1", File: "main.go", Line: 12,
			Title:  "Nil pointer dereference on config.Endpoint",
			Body:   "Reading config.Endpoint without a nil check will panic.",
			Status: repositoryMonitorFindingStatusOpen, FirstHead: "head2", FirstReview: "rev-2",
		},
		{
			ID: "f-distinct", Priority: "P1", File: "main.go", Line: 15,
			Title:  "Leaked file descriptor",
			Body:   "Close file before returning.",
			Status: repositoryMonitorFindingStatusOpen, FirstHead: "head2", FirstReview: "rev-2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	previousFindingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{{
		ID: "f-0a1b2c", Priority: "P1", File: "main.go", Line: 12, Title: "Nil pointer dereference on config.Endpoint",
		Status: repositoryMonitorFindingStatusOpen, FirstHead: "head1", FirstReview: "rev-1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{
		ID: "rev-1", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "head1",
		Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: previousFindingsJSON,
	}); err != nil {
		t.Fatal(err)
	}
	record := &store.ReviewRecord{
		ID: "rev-2", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "head2",
		TaskName: task.Name, TaskNamespace: task.Namespace,
		Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: findingsJSON,
	}
	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1,
		State: repositoryMonitorItemStateOpen, HeadSHA: "head2", BaseBranch: "main",
	}

	if err := r.publishRepositoryMonitorReview(ctx, monitor, item, task, record); err != nil {
		t.Fatalf("publishRepositoryMonitorReview() error = %v", err)
	}
	if postCount != 1 {
		t.Fatalf("postCount = %d, want 1", postCount)
	}
	if len(postedReview.Comments) != 1 || postedReview.Comments[0].Line != 15 {
		t.Fatalf("posted comments = %+v, want only line 15 (line 12 already carries the same Orka finding)", postedReview.Comments)
	}

	events, _, err := db.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name,
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 1,
		EventType: repositoryMonitorFindingDedupeEventType, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMonitorEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("dedupe events = %d, want 1", len(events))
	}
	if !strings.Contains(events[0].Summary, "T-orka-prev") {
		t.Fatalf("dedupe event summary = %q, want reference to T-orka-prev", events[0].Summary)
	}
}

func BenchmarkRepositoryMonitorDeduplicateInlineFindings(b *testing.B) {
	rawThreads := make([]repositoryMonitorRawExternalThread, 0, 50)
	for i := range 50 {
		rawThreads = append(rawThreads, repositoryMonitorRawExternalThread{
			ID:   "T-" + string(rune('a'+(i%26))),
			Path: "internal/controller/reconciler.go",
			Line: 10 + i*20,
			Comments: []repositoryMonitorRawExternalComment{{
				ID:         "c",
				Author:     "copilot-pull-request-reviewer",
				AuthorType: "Bot",
				Body:       "Potential nil pointer dereference when accessing status fields without checking for nil.",
			}},
		})
	}
	candidates := []repositoryMonitorReviewFinding{
		{ID: "f-1", Priority: "P1", File: "internal/controller/reconciler.go", Line: 32, Title: "Nil pointer dereference on status fields", Body: "Check status for nil before accessing fields."},
		{ID: "f-2", Priority: "P1", File: "internal/controller/reconciler.go", Line: 34, Title: "Unbounded retry loop on transient error", Body: "Add exponential backoff and max attempts."},
		{ID: "f-3", Priority: "P2", File: "internal/controller/other.go", Line: 12, Title: "Missing context timeout", Body: "Pass a deadline-bounded context."},
	}
	b.ResetTimer()
	for b.Loop() {
		_, _ = repositoryMonitorDeduplicateInlineFindings(candidates, rawThreads)
	}
}

type repositoryMonitorSameHeadReview struct {
	id       int64
	login    string
	userType string
	verdict  string
	state    string
	own      bool
	noNodeID bool
}

func repositoryMonitorSameHeadOwnReview(id int64, verdict string) repositoryMonitorSameHeadReview {
	return repositoryMonitorSameHeadReview{id: id, login: "orka[bot]", userType: "Bot", verdict: verdict, own: true}
}

func repositoryMonitorSameHeadOtherBotReview(id int64, verdict string) repositoryMonitorSameHeadReview {
	return repositoryMonitorSameHeadReview{id: id, login: "other-app[bot]", userType: "Bot", verdict: verdict}
}

func repositoryMonitorSameHeadReviewNodeID(id int64) string {
	return "PRR_" + strconv.FormatInt(id, 10)
}

type repositoryMonitorSameHeadGitHub struct {
	t       *testing.T
	marker  string
	reviews []repositoryMonitorSameHeadReview
	lookup  string
	auth    string
	mu      sync.Mutex
	lookups int
}

func (g *repositoryMonitorSameHeadGitHub) lookupCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lookups
}

func (g *repositoryMonitorSameHeadGitHub) route(w http.ResponseWriter, req *http.Request) bool {
	if req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1/reviews" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.reviewsPayload())
		return true
	}
	if req.Method != http.MethodPost || req.URL.Path != "/graphql" {
		return false
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		g.t.Errorf("read GraphQL request: %v", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	if !strings.Contains(string(body), "nodes(ids:") {
		return false
	}
	if got := req.Header.Get("Authorization"); got != g.auth {
		g.t.Errorf("authorship lookup Authorization = %q, want %q", got, g.auth)
	}
	g.serveLookup(w, body)
	return true
}

func (g *repositoryMonitorSameHeadGitHub) reviewsPayload() []map[string]any {
	payload := make([]map[string]any, 0, len(g.reviews))
	for _, review := range g.reviews {
		entry := map[string]any{
			"id":       review.id,
			"html_url": "https://github.com/orka-agents/orka/pull/1#pullrequestreview-" + strconv.FormatInt(review.id, 10),
			"user":     map[string]string{"login": review.login, "type": review.userType},
			"body":     "## Orka review\n\n**Verdict:** " + review.verdict + "  \n\n" + g.marker,
			"state":    firstNonEmptyString(review.state, "COMMENTED"),
		}
		if !review.noNodeID {
			entry["node_id"] = repositoryMonitorSameHeadReviewNodeID(review.id)
		}
		payload = append(payload, entry)
	}
	return payload
}

func (g *repositoryMonitorSameHeadGitHub) serveLookup(w http.ResponseWriter, body []byte) {
	g.mu.Lock()
	g.lookups++
	g.mu.Unlock()
	var request struct {
		Variables struct {
			IDs []string `json:"ids"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		g.t.Errorf("decode GraphQL request: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	switch g.lookup {
	case "status":
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"message":"Bad Gateway"}`))
		return
	case "error":
		nodes := make([]map[string]any, 0, len(request.Variables.IDs))
		for _, id := range request.Variables.IDs {
			nodes = append(nodes, map[string]any{"id": id, "viewerDidAuthor": true})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"nodes": nodes}, "errors": []map[string]string{{"type": "INTERNAL", "message": "Something went wrong"}}})
		return
	}
	own := map[string]bool{}
	for _, review := range g.reviews {
		own[repositoryMonitorSameHeadReviewNodeID(review.id)] = review.own
	}
	nodes := make([]any, 0, len(request.Variables.IDs))
	for i, id := range request.Variables.IDs {
		switch {
		case g.lookup == "null" && i == 0:
			nodes = append(nodes, nil)
		case g.lookup == "mismatch" && i == 0:
			nodes = append(nodes, map[string]any{"id": "PRR_other", "viewerDidAuthor": true})
		case g.lookup == "short" && i == len(request.Variables.IDs)-1:
			continue
		default:
			nodes = append(nodes, map[string]any{"id": id, "viewerDidAuthor": own[id]})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"nodes": nodes}})
}

func TestRepositoryMonitorSameHeadCheckFromGitHubBeforeTaskCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	headSHA := "abc12345def67890"
	monitor, secret := repositoryMonitorInventoryTestObjects("same-head-gh")
	monitor.Spec.Review.Publish.Enabled = true
	monitor.Spec.Review.Publish.SameHeadPolicy = repositoryMonitorPublishSameHeadPolicySkip
	marker := repositoryMonitorReviewMarker(monitor, 1, headSHA, "run-old", "rev-old", "pub-old")
	dismissed := repositoryMonitorSameHeadOwnReview(740, repositoryMonitorReviewVerdictNeedsChanges)
	dismissed.state = "DISMISSED"
	pendingPassed := repositoryMonitorSameHeadOwnReview(771, repositoryMonitorReviewVerdictPassed)
	pendingPassed.state = "PENDING"
	pendingBlocking := repositoryMonitorSameHeadOwnReview(772, repositoryMonitorReviewVerdictNeedsChanges)
	pendingBlocking.state = "PENDING"
	withoutNodeID := repositoryMonitorSameHeadOwnReview(760, repositoryMonitorReviewVerdictNeedsChanges)
	withoutNodeID.noNodeID = true

	cases := []struct {
		name        string
		reviews     []repositoryMonitorSameHeadReview
		lookup      string
		wantReview  int64
		wantVerdict string
		wantLookups int
	}{
		{
			name:        "own needs_changes review suppresses new task and restores blocking verdict",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(701, repositoryMonitorReviewVerdictNeedsChanges)},
			wantReview:  701,
			wantVerdict: repositoryMonitorReviewVerdictNeedsChanges,
			wantLookups: 1,
		},
		{
			name:        "own needs_human review suppresses new task and restores blocking verdict",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(702, repositoryMonitorReviewVerdictNeedsHuman)},
			wantReview:  702,
			wantVerdict: repositoryMonitorReviewVerdictNeedsHuman,
			wantLookups: 1,
		},
		{
			name:    "user-authored review with the marker is ignored",
			reviews: []repositoryMonitorSameHeadReview{{id: 703, login: "maintainer", userType: "User", verdict: repositoryMonitorReviewVerdictNeedsChanges}},
		},
		{
			name: "newest own review wins over an older blocking verdict on the same head",
			reviews: []repositoryMonitorSameHeadReview{
				repositoryMonitorSameHeadOwnReview(705, repositoryMonitorReviewVerdictNeedsChanges),
				repositoryMonitorSameHeadOwnReview(706, repositoryMonitorReviewVerdictPassed),
			},
			wantLookups: 1,
		},
		{
			name:        "own passed review NEVER suppresses new review so readiness cannot pass from readback",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(704, repositoryMonitorReviewVerdictPassed)},
			wantLookups: 1,
		},
		{
			name:        "another Bot's needs_changes review is not a prior review of this head",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOtherBotReview(710, repositoryMonitorReviewVerdictNeedsChanges)},
			wantLookups: 1,
		},
		{
			name:        "another Bot's security_sensitive review is not a prior review of this head",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOtherBotReview(711, repositoryMonitorReviewVerdictSecuritySensitive)},
			wantLookups: 1,
		},
		{
			name: "another Bot's newer review does not replace an older own passed review",
			reviews: []repositoryMonitorSameHeadReview{
				repositoryMonitorSameHeadOwnReview(720, repositoryMonitorReviewVerdictPassed),
				repositoryMonitorSameHeadOtherBotReview(721, repositoryMonitorReviewVerdictNeedsChanges),
			},
			wantLookups: 1,
		},
		{
			name: "own review is imported when another Bot reviewed the head after it",
			reviews: []repositoryMonitorSameHeadReview{
				repositoryMonitorSameHeadOwnReview(730, repositoryMonitorReviewVerdictNeedsChanges),
				repositoryMonitorSameHeadOtherBotReview(731, repositoryMonitorReviewVerdictNeedsHuman),
			},
			wantReview:  730,
			wantVerdict: repositoryMonitorReviewVerdictNeedsChanges,
			wantLookups: 1,
		},
		{
			name:    "dismissed own review is ignored",
			reviews: []repositoryMonitorSameHeadReview{dismissed},
		},
		{
			name:    "pending own review does not count as a published review of this head",
			reviews: []repositoryMonitorSameHeadReview{pendingBlocking},
		},
		{
			name:        "newer pending own review does not override an older submitted own review",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(770, repositoryMonitorReviewVerdictNeedsChanges), pendingPassed},
			wantReview:  770,
			wantVerdict: repositoryMonitorReviewVerdictNeedsChanges,
			wantLookups: 1,
		},
		{
			name:        "authorship lookup error falls back to a fresh review",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(750, repositoryMonitorReviewVerdictNeedsChanges)},
			lookup:      "error",
			wantLookups: 1,
		},
		{
			name:        "authorship lookup HTTP failure falls back to a fresh review",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(751, repositoryMonitorReviewVerdictNeedsChanges)},
			lookup:      "status",
			wantLookups: 1,
		},
		{
			name:        "unresolved review node falls back to a fresh review",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(752, repositoryMonitorReviewVerdictNeedsChanges)},
			lookup:      "null",
			wantLookups: 1,
		},
		{
			name:        "node for a different review falls back to a fresh review",
			reviews:     []repositoryMonitorSameHeadReview{repositoryMonitorSameHeadOwnReview(753, repositoryMonitorReviewVerdictNeedsChanges)},
			lookup:      "mismatch",
			wantLookups: 1,
		},
		{
			name: "missing review node falls back to a fresh review",
			reviews: []repositoryMonitorSameHeadReview{
				repositoryMonitorSameHeadOwnReview(754, repositoryMonitorReviewVerdictNeedsChanges),
				repositoryMonitorSameHeadOwnReview(755, repositoryMonitorReviewVerdictNeedsChanges),
			},
			lookup:      "short",
			wantLookups: 1,
		},
		{
			name:    "review without a node ID falls back to a fresh review",
			reviews: []repositoryMonitorSameHeadReview{withoutNodeID},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := &repositoryMonitorSameHeadGitHub{t: t, marker: marker, reviews: tc.reviews, lookup: tc.lookup, auth: "Bearer tok"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if gh.route(w, req) {
					return
				}
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				http.NotFound(w, req)
			}))
			defer server.Close()

			db := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			_ = corev1alpha1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			monCopy := monitor.DeepCopy()
			monCopy.Spec.Validation.Image = "ghcr.io/orka-agents/validate@sha256:0000000000000000000000000000000000000000000000000000000000000000"
			secCopy := secret.DeepCopy()
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monCopy, secCopy)...).Build()
			r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}

			pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: headSHA, BaseBranch: "main", State: repositoryMonitorItemStateOpen}
			item := &store.MonitorItem{
				MonitorNamespace: monCopy.Namespace, MonitorName: monCopy.Name,
				Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1,
				State: repositoryMonitorItemStateOpen, HeadSHA: headSHA, BaseBranch: "main",
			}
			imported, err := r.checkRepositoryMonitorPublishedSameHeadOnGitHub(ctx, monCopy, &store.MonitorRun{ID: "run-1"}, "orka-agents", "orka", "tok", pr, item)
			if err != nil {
				t.Fatalf("checkRepositoryMonitorPublishedSameHeadOnGitHub() error = %v", err)
			}
			if got := gh.lookupCount(); got != tc.wantLookups {
				t.Fatalf("authorship lookups = %d, want %d", got, tc.wantLookups)
			}
			if imported != (tc.wantReview != 0) {
				t.Fatalf("imported = %t, want %t", imported, tc.wantReview != 0)
			}
			if tc.wantReview == 0 {
				records, _, err := db.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monCopy.Namespace, MonitorName: monCopy.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: headSHA, Limit: 1})
				if err != nil || len(records) != 0 || item.LastReviewID != "" || item.SkipReason != "" {
					t.Fatalf("review records = %+v err=%v item=%+v, want no stored review for the head", records, err, item)
				}
				return
			}
			if item.LastVerdict != tc.wantVerdict {
				t.Fatalf("item.LastVerdict = %q, want %q", item.LastVerdict, tc.wantVerdict)
			}
			if item.LastPublishPhase != repositoryMonitorPublishPhaseSucceeded || item.SkipReason != repositoryMonitorSkipReasonPublishedOnGitHub {
				t.Fatalf("item publish phase = %q skip = %q, want succeeded and %q", item.LastPublishPhase, item.SkipReason, repositoryMonitorSkipReasonPublishedOnGitHub)
			}
			record, err := db.GetReviewRecord(context.Background(), monCopy.Namespace, item.LastReviewID)
			if err != nil || record.Verdict != tc.wantVerdict || record.HeadSHA != headSHA || record.Repairable || !repositoryMonitorReviewRecordMatchesValidationPolicy(monCopy, record) {
				t.Fatalf("imported review record = %+v err=%v, want a non-repairable %s record for the head", record, err, tc.wantVerdict)
			}
			if want := strconv.FormatInt(tc.wantReview, 10); record.GitHubReviewID != want {
				t.Fatalf("imported GitHub review ID = %q, want %q", record.GitHubReviewID, want)
			}
			if repairable, err := r.repositoryMonitorReviewFindingsRepairable(context.Background(), monCopy, pr, item, true); err != nil || repairable {
				t.Fatalf("repositoryMonitorReviewFindingsRepairable() = %t, %v, want false without an error", repairable, err)
			}
			if plan, err := r.planRepositoryMonitorReview(context.Background(), monCopy, "orka-agents", "orka", "", pr, nil); err != nil || plan.Mode != repositoryMonitorReviewModeFull {
				t.Fatalf("planRepositoryMonitorReview() after import = %+v, %v, want a full review", plan, err)
			}
		})
	}
}

func TestRepositoryMonitorInventoryReviewsHeadUnlessTheMonitorAlreadyReviewedIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	headSHA := "feedface00000000000000000000000000000001"

	cases := []struct {
		name          string
		review        repositoryMonitorSameHeadReview
		wantTasks     int
		wantSkip      string
		wantReadiness string
	}{
		{
			name:          "another Bot's review of the head still creates a review task",
			review:        repositoryMonitorSameHeadOtherBotReview(901, repositoryMonitorReviewVerdictNeedsChanges),
			wantTasks:     1,
			wantReadiness: repositoryMonitorStatusPending,
		},
		{
			name:          "the monitor's own review of the head is imported without a task",
			review:        repositoryMonitorSameHeadOwnReview(902, repositoryMonitorReviewVerdictNeedsChanges),
			wantSkip:      repositoryMonitorSkipReasonPublishedOnGitHub,
			wantReadiness: repositoryMonitorStatusFailure,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			monitor, secret := repositoryMonitorInventoryTestObjects("same-head-inventory")
			monitor.Spec.Review.Publish.Enabled = true
			prList := `[{"number":1,"title":"Feature","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"alice"},"base":{"ref":"main","sha":"base1","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":"` + headSHA + `","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}]`
			gh := &repositoryMonitorSameHeadGitHub{t: t, marker: repositoryMonitorReviewMarkerPrefix(monitor, 1, headSHA) + "-->", reviews: []repositoryMonitorSameHeadReview{tc.review}, auth: repositoryMonitorTestBearerHeader()}
			var statusMu sync.Mutex
			readiness := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if gh.route(w, req) || repositoryMonitorInventoryServerRoutesReviewContext(t, w, req, prList) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
					_, _ = w.Write([]byte(prList))
					return
				case req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/statuses/"+headSHA:
					var status repositoryMonitorCommitStatus
					if err := json.NewDecoder(req.Body).Decode(&status); err != nil {
						t.Errorf("decode readiness status: %v", err)
					}
					statusMu.Lock()
					readiness = status.State
					statusMu.Unlock()
					status.ID = 1
					_ = json.NewEncoder(w).Encode(status)
					return
				}
				t.Errorf("unexpected request %s %s", req.Method, req.URL.String())
				http.NotFound(w, req)
			}))
			defer server.Close()

			db := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			_ = corev1alpha1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}
			run := &store.MonitorRun{ID: "same-head-inventory-run", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind}
			selected, created, skipped, err := r.processPullRequestInventory(ctx, monitor, run, "orka-agents", "orka")
			if err != nil {
				t.Fatalf("processPullRequestInventory() error = %v", err)
			}
			var tasks corev1alpha1.TaskList
			if err := cl.List(ctx, &tasks); err != nil {
				t.Fatal(err)
			}
			if len(tasks.Items) != tc.wantTasks || created != tc.wantTasks || selected != tc.wantTasks || skipped != 1-tc.wantTasks {
				t.Fatalf("selected=%d created=%d skipped=%d tasks=%d, want %d review tasks", selected, created, skipped, len(tasks.Items), tc.wantTasks)
			}
			if gh.lookupCount() != 1 {
				t.Fatalf("authorship lookups = %d, want 1", gh.lookupCount())
			}
			item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "1")
			if err != nil {
				t.Fatalf("GetMonitorItem() error = %v", err)
			}
			if item.SkipReason != tc.wantSkip {
				t.Fatalf("item.SkipReason = %q, want %q", item.SkipReason, tc.wantSkip)
			}
			next := &store.MonitorRun{ID: "same-head-inventory-run-2", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind}
			if _, created, _, err := r.processPullRequestInventory(ctx, monitor, next, "orka-agents", "orka"); err != nil || created != 0 {
				t.Fatalf("second processPullRequestInventory() created=%d err=%v, want no new task", created, err)
			}
			statusMu.Lock()
			defer statusMu.Unlock()
			if readiness != tc.wantReadiness {
				t.Fatalf("readiness status = %q, want %q", readiness, tc.wantReadiness)
			}
		})
	}
}

func TestRepositoryMonitorAlreadyRaisedValidationAndRendering(t *testing.T) {
	t.Parallel()

	review := &repositoryMonitorReviewResult{
		Findings: []repositoryMonitorReviewFinding{
			{
				ID: "f-valid", Priority: "P1", File: "a.go", Line: 10,
				Title: "Nil dereference", Body: "Check pointer before use.",
				Status:        repositoryMonitorFindingStatusOpen,
				FirstHead:     "head1",
				AlreadyRaised: "PRRT_valid",
			},
			{
				ID: "f-forged", Priority: "P1", File: "a.go", Line: 20,
				Title: "SQL injection", Body: "Use parameterized query.",
				Status:        repositoryMonitorFindingStatusOpen,
				FirstHead:     "head1",
				AlreadyRaised: "PRRT_not_in_input",
			},
		},
	}

	allowed := map[string]string{
		"PRRT_valid": "https://github.com/orka-agents/orka/pull/1#discussion_r123",
	}
	repositoryMonitorValidateAlreadyRaisedFindings(review, allowed)

	if review.Findings[0].AlreadyRaised != "PRRT_valid" || review.Findings[0].AlreadyRaisedURL != allowed["PRRT_valid"] {
		t.Fatalf("valid alreadyRaised not preserved: %+v", review.Findings[0])
	}
	if review.Findings[1].AlreadyRaised != "" || review.Findings[1].AlreadyRaisedURL != "" {
		t.Fatalf("unknown alreadyRaised ID was not dropped: %+v", review.Findings[1])
	}

	spec := corev1alpha1.RepositoryMonitorSpec{}
	if got := repositoryMonitorDerivedReviewVerdict(spec, repositoryMonitorReviewVerdictPassed, review.Findings); got != repositoryMonitorReviewVerdictNeedsChanges {
		t.Fatalf("derived verdict = %q, want needs_changes", got)
	}

	record := &store.ReviewRecord{ID: "rev-1", HeadSHA: "head1", Verdict: repositoryMonitorReviewVerdictNeedsChanges}
	inline := repositoryMonitorNewInlineFindings(record, review.Findings)
	if len(inline) != 1 || inline[0].ID != "f-forged" {
		t.Fatalf("inline findings = %+v, want only f-forged", inline)
	}

	monitor, _ := repositoryMonitorInventoryTestObjects("already-raised")
	body := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, &store.MonitorItem{Number: 1}, nil, record, "pub-1", review.Findings)
	wantLink := "[existing thread](https://github.com/orka-agents/orka/pull/1#discussion_r123)"
	if !strings.Contains(body, wantLink) {
		t.Fatalf("rendered review body missing thread link %q:\n%s", wantLink, body)
	}
	images := renderRepositoryMonitorReviewBody(newRepositoryMonitorCommentArt("https://orka.example.orka.ai/bot"), monitor, &store.MonitorItem{Number: 1}, nil, record, "pub-1", review.Findings)
	wantButton := ` — already raised <a href="https://github.com/orka-agents/orka/pull/1#discussion_r123"><picture><source media="(prefers-color-scheme: dark)" srcset="https://orka.example.orka.ai/bot/button-thread-dark.svg"><img alt="View thread" height="24" align="absmiddle" src="https://orka.example.orka.ai/bot/button-thread-light.svg"></picture></a>`
	if !strings.Contains(images, wantButton) || strings.Contains(images, "](https://") {
		t.Fatalf("rendered review body with images missing thread button %q:\n%s", wantButton, images)
	}
}

func TestRepositoryMonitorFetchReviewContextThreadsAuthorFilterAndCaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	longBody := strings.Repeat("x", 800)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
				{"id":"T-writer","isResolved":false,"isOutdated":false,"path":" main.go","line":10,"comments":{"nodes":[{"id":"c1","updatedAt":"2026-01-01T00:00:00Z","url":"https://github.com/orka-agents/orka/pull/1#discussion_r1","body":"` + longBody + `","author":{"__typename":"User","login":"maintainer"}}]}},
				{"id":"T-read","isResolved":false,"isOutdated":false,"path":"a.go","line":12,"comments":{"nodes":[{"id":"c2","updatedAt":"2026-01-01T00:00:00Z","url":"https://github.com/orka-agents/orka/pull/1#discussion_r2","body":"Untrusted drive-by comment","author":{"__typename":"User","login":"outsider"}}]}},
				{"id":"T-bot","isResolved":false,"isOutdated":false,"path":"main.go","line":15,"comments":{"nodes":[{"id":"c3","updatedAt":"2026-01-01T00:00:00Z","url":"https://github.com/orka-agents/orka/pull/1#discussion_r3","body":"Copilot finding","author":{"__typename":"Bot","login":"copilot-pull-request-reviewer"}}]}},
				{"id":"T-resolved","isResolved":true,"isOutdated":false,"path":"a.go","line":20,"comments":{"nodes":[{"id":"c4","updatedAt":"2026-01-01T00:00:00Z","url":"https://github.com/orka-agents/orka/pull/1#discussion_r4","body":"Resolved thread","author":{"__typename":"User","login":"maintainer"}}]}}
			],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`))
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/collaborators/maintainer/permission":
			_, _ = w.Write([]byte(`{"permission":"write"}`))
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/collaborators/outsider/permission":
			_, _ = w.Write([]byte(`{"permission":"read"}`))
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/collaborators/copilot-pull-request-reviewer/permission":
			_, _ = w.Write([]byte(`{"permission":"none"}`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	r := &RepositoryMonitorReconciler{GitHubAPIBaseURL: server.URL}

	monitorOff, _ := repositoryMonitorInventoryTestObjects("threads-off")
	threadsOff, err := r.fetchRepositoryMonitorReviewContextThreads(ctx, monitorOff, "orka-agents", "orka", "tok", 1)
	if err != nil {
		t.Fatalf("fetchRepositoryMonitorReviewContextThreads(off) error = %v", err)
	}
	if len(threadsOff) != 1 || threadsOff[0].ThreadID != "T-writer" {
		t.Fatalf("threadsOff = %+v, want only T-writer", threadsOff)
	}
	if len([]rune(threadsOff[0].Body)) > repositoryMonitorReviewContextMaxThreadCommentRunes+1 {
		t.Fatalf("thread body length = %d runes, want <= %d", len([]rune(threadsOff[0].Body)), repositoryMonitorReviewContextMaxThreadCommentRunes+1)
	}

	monitorOn, _ := repositoryMonitorInventoryTestObjects("threads-on")
	monitorOn.Spec.Repair.Enabled = true
	monitorOn.Spec.Repair.ExternalComments.Enabled = true
	monitorOn.Spec.Repair.ExternalComments.AllowedBots = []string{"copilot-pull-request-reviewer[bot]"}
	threadsOn, err := r.fetchRepositoryMonitorReviewContextThreads(ctx, monitorOn, "orka-agents", "orka", "tok", 1)
	if err != nil {
		t.Fatalf("fetchRepositoryMonitorReviewContextThreads(on) error = %v", err)
	}
	if len(threadsOn) != 2 || threadsOn[0].ThreadID != "T-writer" || threadsOn[1].ThreadID != "T-bot" {
		t.Fatalf("threadsOn = %+v, want T-writer and T-bot", threadsOn)
	}
	source := repositoryMonitorReviewSource{threads: threadsOn}
	prompt := renderRepositoryMonitorReviewContext(source.render("orka-agents", "orka", repositoryMonitorPullRequest{Number: 1}, false))
	parsed, ok := repositoryMonitorReviewPromptContext("\n" + prompt + "\n")
	if !ok || len(parsed.ExistingThreads) != 2 || parsed.ExistingThreads[0].Path != " main.go" || parsed.ExistingThreads[1].Path != "main.go" {
		t.Fatal("review prompt did not preserve distinct thread filenames")
	}
}

func TestRepositoryMonitorReviewPromptKeepsAlreadyRaisedDefectsReported(t *testing.T) {
	t.Parallel()
	monitor, _ := repositoryMonitorInventoryTestObjects("prompt-already-raised")
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", repositoryMonitorPullRequest{Number: 1, HeadSHA: "head"}, repositoryMonitorReviewContext{}, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull})
	if !strings.Contains(prompt, "Still report every defect you find, including one an unresolved thread already raises.") {
		t.Fatal("review prompt must tell the reviewer to keep reporting already raised defects")
	}
	if strings.Contains(prompt, "Do not repeat defects already raised") {
		t.Fatal("review prompt must not tell the reviewer to omit already raised defects")
	}
}

func TestRepositoryMonitorDeduplicateInlineFindingsIDMatchNeedsSameLine(t *testing.T) {
	t.Parallel()
	rawThreads := []repositoryMonitorRawExternalThread{{
		ID: "T-orka", Path: "a.go", Line: 10,
		Comments: []repositoryMonitorRawExternalComment{{ID: "c1", Author: "orka-bot", AuthorType: "Bot", Body: "**P1: Error ignored**\n\nHandle it.\n\n<!-- orka:repo-monitor-inline review=rev-1 finding=f-1a2b3c -->"}},
	}}
	moved := repositoryMonitorReviewFinding{ID: "f-1a2b3c", Priority: "P1", File: "a.go", Line: 40, Title: "Different wording now"}
	kept, dups := repositoryMonitorDeduplicateInlineFindings([]repositoryMonitorReviewFinding{moved}, rawThreads)
	if len(dups) != 0 || len(kept) != 1 {
		t.Fatalf("kept=%+v dups=%+v, want the moved finding kept", kept, dups)
	}
}

func TestRepositoryMonitorDeduplicateInlineFindingsTitleWithAsterisk(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "rev-1", HeadSHA: "head"}
	previous := repositoryMonitorReviewFinding{ID: "f-1a2b3c", Priority: "P1", File: "a.go", Line: 10, Title: "Pointer *Config is copied", Status: repositoryMonitorFindingStatusOpen, FirstHead: "head"}
	again := repositoryMonitorReviewFinding{ID: "f-4d5e6f", Priority: "P1", File: "a.go", Line: 10, Title: "Pointer *Config is copied"}
	for _, art := range []repositoryMonitorCommentArt{{}, newRepositoryMonitorCommentArt("https://orka.example.orka.ai/bot")} {
		for _, note := range []string{"", "✅ Addressed in `abc12345`.\n\n", art.badge(repositoryMonitorBadgeFixed) + " in `abc12345`.\n\n"} {
			rawThreads := []repositoryMonitorRawExternalThread{{
				ID: "T-orka", Path: "a.go", Line: 10,
				Comments: []repositoryMonitorRawExternalComment{{ID: "c1", Author: "orka-bot", AuthorType: "Bot", Body: note + renderRepositoryMonitorInlineFinding(art, record, previous)}},
			}}
			kept, dups := repositoryMonitorDeduplicateInlineFindings([]repositoryMonitorReviewFinding{again}, rawThreads)
			if len(dups) != 1 || len(kept) != 0 {
				t.Fatalf("kept=%+v dups=%+v, want the same titled finding suppressed after %q", kept, dups, note)
			}
		}
	}
}

func TestRepositoryMonitorInlinePathsPreserveSpaces(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review"}
	publish := corev1alpha1.RepositoryMonitorReviewPublishSpec{}
	for _, path := range []string{" main.go", "main.go "} {
		finding := repositoryMonitorReviewFinding{ID: "f-123abc", File: "./" + path, Line: 10, Priority: "P1", Title: "Missing check"}
		other := finding
		other.File, other.ID = "main.go", "f-456def"
		lines := map[string]map[int64]struct{}{path: {10: {}}, other.File: {10: {}}}
		eligible := repositoryMonitorEligibleInlineFindings([]repositoryMonitorReviewFinding{finding, other}, lines, publish)
		comments := repositoryMonitorInlineCommentsForFindings(repositoryMonitorCommentArt{}, record, eligible, lines, publish)
		if len(comments) != 2 || comments[0].Path != path || comments[1].Path != other.File {
			t.Fatalf("comments for %q = %+v", path, comments)
		}
		thread := repositoryMonitorRawExternalThread{ID: "thread", Path: path, Line: 10, Comments: []repositoryMonitorRawExternalComment{{Body: comments[0].Body}}}
		kept, duplicates := repositoryMonitorDeduplicateInlineFindings(eligible, []repositoryMonitorRawExternalThread{thread})
		if len(kept) != 1 || kept[0].ID != other.ID || len(duplicates) != 1 || duplicates[0].FindingID != finding.ID {
			t.Fatalf("thread on %q: kept %+v, duplicates %+v", path, kept, duplicates)
		}
	}
}

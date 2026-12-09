//nolint:goconst
package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorConditionalHTTPETagAnd304(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	var notModified atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Has("labels") {
			t.Errorf("issue inventory query = %q, want no labels filter", r.URL.RawQuery)
		}
		const etag = `"v1-issues"`
		if r.Header.Get("If-None-Match") == etag {
			notModified.Add(1)
			w.Header().Set("ETag", etag)
			w.Header().Set("X-RateLimit-Remaining", "4999")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("X-RateLimit-Remaining", "4998")
		_ = json.NewEncoder(w).Encode([]repositoryMonitorIssueResponse{
			{
				Number:    42,
				Title:     "Cached issue",
				State:     "open",
				UpdatedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			},
		})
	}))
	t.Cleanup(server.Close)

	reconciler := &RepositoryMonitorReconciler{
		HTTPClient:       server.Client(),
		GitHubAPIBaseURL: server.URL,
	}

	first, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	if err != nil {
		t.Fatalf("first fetch error = %v", err)
	}
	if len(first) != 1 || first[0].Number != 42 {
		t.Fatalf("first fetch = %#v, want issue #42", first)
	}

	second, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	if err != nil {
		t.Fatalf("second fetch error = %v", err)
	}
	if len(second) != 1 || second[0].Number != 42 {
		t.Fatalf("second fetch = %#v, want cached issue #42 on 304", second)
	}
	if requests.Load() != 2 || notModified.Load() != 1 {
		t.Fatalf("requests=%d notModified=%d, want 2 and 1", requests.Load(), notModified.Load())
	}
}

func TestRepositoryMonitorGitHubReadErrorsKeepMessages(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{not json`))
	}))
	t.Cleanup(server.Close)
	reconciler := &RepositoryMonitorReconciler{HTTPClient: server.Client(), GitHubAPIBaseURL: server.URL}

	_, err := reconciler.fetchRepositoryMonitorPullRequest(ctx, "orka-agents", "orka", "tok", 7)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to parse GitHub pull request response: ") {
		t.Fatalf("pull request parse error = %v", err)
	}
	_, err = reconciler.fetchRepositoryMonitorPullRequestPage(ctx, "orka-agents", "orka", "tok", "main", 1)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to parse GitHub pull request inventory response: ") {
		t.Fatalf("pull request inventory parse error = %v", err)
	}
	_, err = reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to parse GitHub issue inventory response: ") {
		t.Fatalf("issue inventory parse error = %v", err)
	}
	_, err = reconciler.fetchRepositoryMonitorIssue(ctx, "orka-agents", "orka", "tok", 7)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to parse GitHub issue request response: ") {
		t.Fatalf("issue parse error = %v", err)
	}

	server.Close()
	_, err = reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	if err == nil || !strings.HasPrefix(err.Error(), "GitHub issue inventory failed: ") {
		t.Fatalf("issue inventory transport error = %v", err)
	}
	_, err = reconciler.fetchRepositoryMonitorPullRequestPage(ctx, "orka-agents", "orka", "tok", "main", 1)
	if err == nil || !strings.HasPrefix(err.Error(), "GitHub pull request inventory request failed: ") {
		t.Fatalf("pull request inventory transport error = %v", err)
	}
	_, err = reconciler.fetchRepositoryMonitorPullRequest(ctx, "orka-agents", "orka", "tok", 7)
	if err == nil || !strings.HasPrefix(err.Error(), "GitHub pull request request failed: ") {
		t.Fatalf("pull request transport error = %v", err)
	}
}

func TestRepositoryMonitorRateLimitBudgetBackoff(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "120")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limit exceeded"}`))
	}))
	t.Cleanup(server.Close)

	reconciler := &RepositoryMonitorReconciler{
		HTTPClient:       server.Client(),
		GitHubAPIBaseURL: server.URL,
	}

	_, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	if err == nil {
		t.Fatalf("first fetch error = nil, want rate-limit error")
	}
	var ghErr *repositoryMonitorGitHubAPIError
	if !errors.As(err, &ghErr) {
		t.Fatalf("error = %T, want *repositoryMonitorGitHubAPIError", err)
	}
	if ghErr.RetryAfter != 120*time.Second || !ghErr.RateLimited {
		t.Fatalf("RetryAfter = %v RateLimited = %v, want 120s and true", ghErr.RetryAfter, ghErr.RateLimited)
	}

	_, err = reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "other-repo", "tok", 1)
	if !errors.As(err, &ghErr) || ghErr.StatusCode != http.StatusTooManyRequests || ghErr.RetryAfter <= 0 {
		t.Fatalf("same-token fetch error = %v, want local backoff error", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("HTTP requests = %d, want 1 (same token short-circuits locally across repositories)", requests.Load())
	}
}

func TestRepositoryMonitorRateLimitBackoffIsScopedToTokenAndHost(t *testing.T) {
	ctx := context.Background()
	newServer := func(exhaustedToken string, requests *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Header.Get("Authorization") == "Bearer "+exhaustedToken {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", "0")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-RateLimit-Remaining", "4000")
			_, _ = w.Write([]byte(`[]`))
		}))
	}
	var primaryRequests, enterpriseRequests atomic.Int32
	primary := newServer("exhausted-token", &primaryRequests)
	t.Cleanup(primary.Close)
	enterprise := newServer("", &enterpriseRequests)
	t.Cleanup(enterprise.Close)

	reconciler := &RepositoryMonitorReconciler{HTTPClient: primary.Client(), GitHubAPIBaseURL: primary.URL}
	_, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "exhausted-token", 1)
	var ghErr *repositoryMonitorGitHubAPIError
	if !errors.As(err, &ghErr) || !ghErr.RateLimited || ghErr.RetryAfter != repositoryMonitorDefaultRateLimitBackoff {
		t.Fatalf("exhausted token error = %v, want rate limited with default backoff", err)
	}

	if _, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "healthy-token", 1); err != nil {
		t.Fatalf("another token on the same host was blocked: %v", err)
	}
	if _, err := reconciler.fetchRepositoryMonitorPullRequestPage(ctx, "other-org", "other-repo", "healthy-token", "main", 1); err != nil {
		t.Fatalf("another token on another repository was blocked: %v", err)
	}
	if primaryRequests.Load() != 3 {
		t.Fatalf("primary host requests = %d, want 3", primaryRequests.Load())
	}

	reconciler.GitHubAPIBaseURL = enterprise.URL
	if _, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "exhausted-token", 1); err != nil {
		t.Fatalf("the same token on another API host was blocked: %v", err)
	}
	if enterpriseRequests.Load() != 1 {
		t.Fatalf("enterprise host requests = %d, want 1", enterpriseRequests.Load())
	}

	reconciler.GitHubAPIBaseURL = primary.URL
	if _, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "exhausted-token", 1); !errors.As(err, &ghErr) || !strings.Contains(ghErr.Body, "request not sent") {
		t.Fatalf("exhausted token retry error = %v, want local backoff", err)
	}
	if primaryRequests.Load() != 3 {
		t.Fatalf("primary host requests = %d, want the exhausted token held locally", primaryRequests.Load())
	}
}

func TestRepositoryMonitorRateLimitStateExpires(t *testing.T) {
	state := newRepositoryMonitorPollState()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	headers := http.Header{}
	headers.Set("Retry-After", "30")
	if got := state.recordRateLimit("api.github.com|a", headers, http.StatusTooManyRequests, now); got != 30*time.Second {
		t.Fatalf("backoff = %v, want 30s", got)
	}
	if got := state.activeBackoff("api.github.com|a", now.Add(10*time.Second)); got != 20*time.Second {
		t.Fatalf("active backoff = %v, want 20s", got)
	}
	if got := state.activeBackoff("api.github.com|b", now); got != 0 {
		t.Fatalf("unrelated key backoff = %v, want 0", got)
	}
	state.recordRateLimit("api.github.com|b", http.Header{}, http.StatusOK, now.Add(time.Minute))
	if _, ok := state.rateLimitedUntil["api.github.com|a"]; ok || len(state.rateLimitedUntil) != 0 {
		t.Fatalf("expired rate-limit state kept: %#v", state.rateLimitedUntil)
	}
}

func TestRepositoryMonitorPollCacheBoundsBytesAndIdleEntries(t *testing.T) {
	state := newRepositoryMonitorPollState()
	state.httpCacheMaxBytes = 10
	state.httpCacheMaxCount = 3
	state.httpCacheEntryIdle = time.Hour
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	state.storeCachedResponse("a", `"a"`, []byte("aaaa"), now)
	state.storeCachedResponse("b", `"b"`, []byte("bbbb"), now.Add(time.Second))
	if _, _, ok := state.cachedResponse("a", now.Add(2*time.Second)); !ok {
		t.Fatal("entry a missing before eviction")
	}
	state.storeCachedResponse("c", `"c"`, []byte("cccc"), now.Add(3*time.Second))
	if _, _, ok := state.cachedResponse("b", now.Add(4*time.Second)); ok {
		t.Fatal("least recently used entry b survived the byte budget")
	}
	if state.httpCacheBytes != 8 || len(state.httpCache) != 2 {
		t.Fatalf("cache bytes=%d entries=%d, want 8 and 2", state.httpCacheBytes, len(state.httpCache))
	}

	state.storeCachedResponse("huge", `"huge"`, bytes.Repeat([]byte("x"), 11), now.Add(5*time.Second))
	if _, ok := state.httpCache["huge"]; ok || state.httpCacheBytes != 8 {
		t.Fatalf("payload over the byte budget was cached: bytes=%d", state.httpCacheBytes)
	}

	state.storeCachedResponse("a", "", []byte("aaaa"), now.Add(6*time.Second))
	if _, ok := state.httpCache["a"]; ok || state.httpCacheBytes != 4 {
		t.Fatalf("response without an ETag kept the stale entry: bytes=%d", state.httpCacheBytes)
	}

	later := now.Add(3*time.Second + time.Hour)
	if _, _, ok := state.cachedResponse("c", later); ok {
		t.Fatal("idle entry c was served after its TTL")
	}
	if state.httpCacheBytes != 0 || len(state.httpCache) != 0 {
		t.Fatalf("expired entry kept: bytes=%d entries=%d", state.httpCacheBytes, len(state.httpCache))
	}

	state.httpCacheMaxBytes = 1 << 20
	for _, key := range []string{"old-token-1", "old-token-2", "old-token-3"} {
		state.storeCachedResponse(key, `"x"`, []byte("x"), now)
	}
	state.storeCachedResponse("new-token", `"y"`, []byte("y"), now.Add(2*time.Hour))
	if len(state.httpCache) != 1 || state.httpCacheBytes != 1 {
		t.Fatalf("entries from rotated tokens were not swept: entries=%d bytes=%d", len(state.httpCache), state.httpCacheBytes)
	}
	for _, key := range []string{"a", "b", "c", "d"} {
		state.storeCachedResponse(key, `"z"`, []byte("z"), now.Add(2*time.Hour))
	}
	if len(state.httpCache) != state.httpCacheMaxCount {
		t.Fatalf("entries = %d, want the %d entry cap", len(state.httpCache), state.httpCacheMaxCount)
	}
}

func TestRepositoryMonitorRetryAfterOnServerErrorDoesNotHoldCredential(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(server.Close)
	reconciler := &RepositoryMonitorReconciler{HTTPClient: server.Client(), GitHubAPIBaseURL: server.URL}

	_, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1)
	var ghErr *repositoryMonitorGitHubAPIError
	if !errors.As(err, &ghErr) || ghErr.StatusCode != http.StatusServiceUnavailable || ghErr.RateLimited || ghErr.RetryAfter != 0 {
		t.Fatalf("server error = %v, want an unthrottled 503", err)
	}
	if _, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", 1); err != nil {
		t.Fatalf("retry after a server error was held locally: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2", requests.Load())
	}
}

func TestRepositoryMonitorScheduledRunWaitsForGitHubRetryAfter(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"secondary rate limit"}`))
	}))
	t.Cleanup(server.Close)
	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("retry-after-run")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	reconciler := newRepositoryMonitorPollTestReconciler(t, monitor, secret, monitorStore, server)
	if err := monitorStore.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: "run-throttled", MonitorNamespace: "default", MonitorName: monitor.Name,
		Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatal(err)
	}
	run, err := monitorStore.GetMonitorRun(ctx, "default", "run-throttled")
	if err != nil {
		t.Fatal(err)
	}
	if run.Phase != repositoryMonitorRunPhaseQueued || run.StartedAt.Before(before.Add(5*time.Minute-time.Second)) {
		t.Fatalf("throttled run = phase %q startedAt %v, want queued for GitHub's 5m Retry-After", run.Phase, run.StartedAt)
	}
}

func TestRepositoryMonitorItemWrittenDuringPassIsPersisted(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	existing := &store.MonitorItem{Kind: repositoryMonitorIssueKind, ItemKey: "5", Number: 5, State: repositoryMonitorItemStateOpen, LastVerdict: "", UpdatedAt: now, LastSeenAt: now}
	unchanged := *existing
	unchanged.UpdatedAt, unchanged.LastSeenAt = time.Time{}, time.Time{}
	if monitorItemNeedsUpsert(existing, &unchanged, now.Add(time.Minute)) || monitorItemMeaningfullyChanged(existing, &unchanged) {
		t.Fatal("an unchanged item inside the heartbeat window was treated as changed")
	}
	if !monitorItemNeedsUpsert(existing, &unchanged, now.Add(repositoryMonitorLastSeenHeartbeatInterval)) {
		t.Fatal("an unchanged item past the heartbeat interval was not refreshed")
	}
	rewritten := unchanged
	rewritten.UpdatedAt = now.Add(time.Second)
	if !monitorItemNeedsUpsert(existing, &rewritten, now.Add(time.Minute)) || !monitorItemMeaningfullyChanged(existing, &rewritten) {
		t.Fatal("an item already written earlier in this pass skipped its final write")
	}
}

func TestRepositoryMonitorPollCacheIsScopedToCredential(t *testing.T) {
	if repositoryMonitorHTTPCacheKey("https://api.github.com/x", "one") == repositoryMonitorHTTPCacheKey("https://api.github.com/x", "two") {
		t.Fatal("distinct credentials share a cache key")
	}
	if strings.Contains(repositoryMonitorHTTPCacheKey("https://api.github.com/x", "secret-token"), "secret-token") {
		t.Fatal("cache key contains the raw credential")
	}
	if repositoryMonitorRateLimitKey("https://api.github.com/repos/a/b/issues", "one") != repositoryMonitorRateLimitKey("https://API.github.com/repos/c/d/pulls", "one") {
		t.Fatal("one credential on one host has two rate-limit budgets")
	}
	if repositoryMonitorRateLimitKey("https://api.github.com/x", "one") == repositoryMonitorRateLimitKey("https://ghe.example.com/api/v3/x", "one") {
		t.Fatal("different API hosts share a rate-limit budget")
	}
}

func TestRepositoryMonitorSkipsNoOpLastSeenAtWrites(t *testing.T) {
	baseStore := setupControllerSQLiteStore(t)
	countedStore := &countingMonitorStore{RepositoryMonitorStore: baseStore}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(`[{"number":5,"title":"Steady issue","body":"desc","state":"open","updated_at":"2026-06-01T00:00:00Z","html_url":"https://github.com/orka-agents/orka/issues/5","user":{"login":"alice"},"labels":[{"name":"orka:triage"}]}]`))
	}))
	t.Cleanup(server.Close)

	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("noop-write-test")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.IncludeLabels = []string{"orka:triage"}
	reconciler := newRepositoryMonitorPollTestReconciler(t, monitor, secret, countedStore, server)

	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-1")
	if countedStore.upsertItemCalls.Load() != 1 {
		t.Fatalf("first run upsertItemCalls = %d, want 1", countedStore.upsertItemCalls.Load())
	}

	countedStore.resetCounts()
	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-2")
	if countedStore.getItemCalls.Load() != 0 {
		t.Fatalf("second run getItemCalls = %d, want 0 (batched read)", countedStore.getItemCalls.Load())
	}
	if countedStore.upsertItemCalls.Load() != 0 {
		t.Fatalf("second run upsertItemCalls = %d, want 0 (no-op lastSeenAt write skipped)", countedStore.upsertItemCalls.Load())
	}
}

func TestRepositoryMonitorIssueLosingIncludeLabelStaysOpen(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	fixture := &repositoryMonitorPollFixture{t: t}
	fixture.setIssues(repositoryMonitorPollIssue(5, "Labelled issue", "desc", "orka:triage"))
	server := fixture.server()
	t.Cleanup(server.Close)

	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("include-label-removed")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.IncludeLabels = []string{"orka:triage"}
	reconciler := newRepositoryMonitorPollTestReconciler(t, monitor, secret, monitorStore, server)

	reconcileRepositoryMonitorPollRun(t, reconciler, monitorStore, monitor, "run-labelled")
	item, err := monitorStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorIssueKind, "5")
	if err != nil || item.State != repositoryMonitorItemStateOpen || item.SkipReason != "" {
		t.Fatalf("labelled issue = %#v err=%v, want open and selected", item, err)
	}

	fixture.setIssues(repositoryMonitorPollIssue(5, "Labelled issue", "desc"))
	reconcileRepositoryMonitorPollRun(t, reconciler, monitorStore, monitor, "run-unlabelled")
	item, err = monitorStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorIssueKind, "5")
	if err != nil || item.State != repositoryMonitorItemStateOpen || item.SkipReason != repositoryMonitorSkipReasonMissingLabel {
		t.Fatalf("unlabelled issue = %#v err=%v, want open with %s", item, err, repositoryMonitorSkipReasonMissingLabel)
	}
	if events := repositoryMonitorPollRunEvents(t, monitorStore, monitor, "run-unlabelled", 5, "item_retired"); len(events) != 0 {
		t.Fatalf("item_retired events = %#v, want none for an open issue", events)
	}
	if events := repositoryMonitorPollRunEvents(t, monitorStore, monitor, "run-unlabelled", 5, "item_skipped"); len(events) != 1 {
		t.Fatalf("item_skipped events = %d, want 1", len(events))
	}
	if fixture.labelFilteredRequests.Load() != 0 {
		t.Fatalf("issue inventory used a GitHub labels filter %d times", fixture.labelFilteredRequests.Load())
	}
}

func TestRepositoryMonitorWritesAndLogsChangesAfterNotModifiedPoll(t *testing.T) {
	ctx := context.Background()
	baseStore := setupControllerSQLiteStore(t)
	countedStore := &countingMonitorStore{RepositoryMonitorStore: baseStore}
	fixture := &repositoryMonitorPollFixture{t: t}
	fixture.setIssues(repositoryMonitorPollIssue(5, "Steady issue", "original body", "bug"))
	fixture.setPulls(repositoryMonitorPollDraftPullRequest(7, "sha-a"))
	server := fixture.server()
	t.Cleanup(server.Close)

	monitor, secret := repositoryMonitorInventoryTestObjects("changes-after-304")
	monitor.Spec.Targets.Issues.Enabled = true
	reconciler := newRepositoryMonitorPollTestReconciler(t, monitor, secret, countedStore, server)

	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-initial")
	countedStore.resetCounts()
	notModifiedBefore := fixture.notModified.Load()
	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-unchanged")
	if got := fixture.notModified.Load() - notModifiedBefore; got != 2 {
		t.Fatalf("304 responses = %d, want 2 (issues and pulls)", got)
	}
	if countedStore.upsertItemCalls.Load() != 0 {
		t.Fatalf("unchanged poll upserts = %d, want 0", countedStore.upsertItemCalls.Load())
	}
	for _, number := range []int64{5, 7} {
		if events := repositoryMonitorPollRunEvents(t, countedStore, monitor, "run-unchanged", number, ""); len(events) != 0 {
			t.Fatalf("unchanged poll logged %d events for #%d", len(events), number)
		}
	}

	issueSteps := []struct {
		name   string
		issue  map[string]any
		verify func(*store.MonitorItem) bool
	}{
		{"body-edit", repositoryMonitorPollIssue(5, "Steady issue", "edited body", "bug"), func(item *store.MonitorItem) bool { return item.Body == "edited body" }},
		{"label-added", repositoryMonitorPollIssue(5, "Steady issue", "edited body", "bug", "enhancement"), func(item *store.MonitorItem) bool {
			return repositoryMonitorPollItemLabels(t, item).has("enhancement")
		}},
		{"label-removed", repositoryMonitorPollIssue(5, "Steady issue", "edited body", "enhancement"), func(item *store.MonitorItem) bool {
			return !repositoryMonitorPollItemLabels(t, item).has("bug")
		}},
		{"pause-added", repositoryMonitorPollIssue(5, "Steady issue", "edited body", "enhancement", "orka:pause"), func(item *store.MonitorItem) bool {
			return repositoryMonitorPollItemLabels(t, item).has("orka:pause")
		}},
		{"pause-removed", repositoryMonitorPollIssue(5, "Steady issue", "edited body", "enhancement"), func(item *store.MonitorItem) bool {
			return !repositoryMonitorPollItemLabels(t, item).has("orka:pause")
		}},
	}
	for _, step := range issueSteps {
		fixture.setIssues(step.issue)
		runID := "run-" + step.name
		reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, runID)
		item, err := countedStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorIssueKind, "5")
		if err != nil || !step.verify(item) {
			t.Fatalf("%s: stored issue = %#v err=%v", step.name, item, err)
		}
		if events := repositoryMonitorPollRunEvents(t, countedStore, monitor, runID, 5, ""); len(events) == 0 {
			t.Fatalf("%s: no event logged for the changed issue", step.name)
		}
	}

	fixture.setPulls(repositoryMonitorPollDraftPullRequest(7, "sha-b"))
	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-new-head")
	pull, err := countedStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || pull.HeadSHA != "sha-b" {
		t.Fatalf("stored pull request = %#v err=%v, want head sha-b", pull, err)
	}
	headEvents := repositoryMonitorPollRunEvents(t, countedStore, monitor, "run-new-head", 7, "item_skipped")
	if len(headEvents) != 1 || headEvents[0].ItemSHA != "sha-b" {
		t.Fatalf("new head events = %#v, want one item_skipped for sha-b", headEvents)
	}

	fixture.setIssues()
	fixture.setPulls()
	reconcileRepositoryMonitorPollRun(t, reconciler, countedStore, monitor, "run-closed")
	for _, closed := range []struct {
		kind   string
		number int64
	}{{repositoryMonitorIssueKind, 5}, {repositoryMonitorPullRequestKind, 7}} {
		item, err := countedStore.GetMonitorItem(ctx, "default", monitor.Name, closed.kind, strconv.FormatInt(closed.number, 10))
		if err != nil || item.State != repositoryMonitorItemStateOutOfScope {
			t.Fatalf("closed %s #%d = %#v err=%v, want out of scope", closed.kind, closed.number, item, err)
		}
		if events := repositoryMonitorPollRunEvents(t, countedStore, monitor, "run-closed", closed.number, "item_retired"); len(events) != 1 {
			t.Fatalf("closed %s #%d retired events = %d, want 1", closed.kind, closed.number, len(events))
		}
	}
}

func TestRepositoryMonitorIssueRetirementKeepsPauseLabelPersistedMidRun(t *testing.T) {
	ctx := context.Background()
	baseStore := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("retire-fresh-state")
	prEnabled := false
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	if err := baseStore.UpsertMonitorItem(ctx, &store.MonitorItem{
		MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "9", Number: 9,
		State: repositoryMonitorItemStateOpen, LabelsJSON: `["bug"]`, WorkflowPhase: repositoryMonitorIssuePhaseDiscovered,
	}); err != nil {
		t.Fatal(err)
	}
	midRunStore := &pauseLabelMidRunStore{RepositoryMonitorStore: baseStore, monitor: monitor.Name, itemKey: "9"}
	fixture := &repositoryMonitorPollFixture{t: t}
	fixture.setIssues(repositoryMonitorPollIssue(6, "Open issue", "body"))
	server := fixture.server()
	t.Cleanup(server.Close)
	reconciler := newRepositoryMonitorPollTestReconciler(t, monitor, secret, midRunStore, server)

	reconcileRepositoryMonitorPollRun(t, reconciler, baseStore, monitor, "run-retire")
	item, err := baseStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorIssueKind, "9")
	if err != nil {
		t.Fatal(err)
	}
	if !midRunStore.persisted.Load() {
		t.Fatal("pause label was never persisted during the run")
	}
	if item.State != repositoryMonitorItemStateOutOfScope || !repositoryMonitorPollItemLabels(t, item).has("orka:pause") {
		t.Fatalf("retired item = %#v, want out of scope with the pause label persisted mid-run", item)
	}
}

type pauseLabelMidRunStore struct {
	store.RepositoryMonitorStore
	monitor   string
	itemKey   string
	persisted atomic.Bool
}

func (s *pauseLabelMidRunStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if item.ItemKey != s.itemKey && s.persisted.CompareAndSwap(false, true) {
		paused, err := s.GetMonitorItem(ctx, "default", s.monitor, repositoryMonitorIssueKind, s.itemKey)
		if err != nil {
			return err
		}
		paused.LabelsJSON = `["bug","orka:pause"]`
		if err := s.RepositoryMonitorStore.UpsertMonitorItem(ctx, paused); err != nil {
			return err
		}
	}
	return s.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func TestRepositoryMonitorOwnedTaskPredicate(t *testing.T) {
	pred := repositoryMonitorOwnedTaskPredicate()
	running := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "t1", Generation: 1}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
	update := func(mutate func(*corev1alpha1.Task), from *corev1alpha1.Task) bool {
		next := from.DeepCopy()
		mutate(next)
		return pred.Update(event.UpdateEvent{ObjectOld: from, ObjectNew: next})
	}

	if update(func(task *corev1alpha1.Task) { task.Status.Message = "heartbeat" }, running) {
		t.Fatal("a status heartbeat on a running Task woke the monitor")
	}
	if !update(func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseSucceeded }, running) {
		t.Fatal("a phase transition did not wake the monitor")
	}
	if !update(func(task *corev1alpha1.Task) { task.Generation = 2 }, running) {
		t.Fatal("a spec change did not wake the monitor")
	}
	if !update(func(task *corev1alpha1.Task) { task.Annotations = map[string]string{"orka.ai/x": "y"} }, running) {
		t.Fatal("an annotation change did not wake the monitor")
	}
	if !update(func(task *corev1alpha1.Task) { task.Labels = map[string]string{"orka.ai/x": "y"} }, running) {
		t.Fatal("a label change did not wake the monitor")
	}

	deleting := running.DeepCopy()
	deletedAt := metav1.NewTime(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	deleting.DeletionTimestamp = &deletedAt
	if !update(func(task *corev1alpha1.Task) { task.DeletionTimestamp = deleting.DeletionTimestamp.DeepCopy() }, running) {
		t.Fatal("a deletion timestamp did not wake the monitor")
	}
	if update(func(task *corev1alpha1.Task) {
		task.DeletionTimestamp = deleting.DeletionTimestamp.DeepCopy()
		task.Status.Message = "heartbeat"
	}, deleting) {
		t.Fatal("an equal deletion timestamp in a new pointer woke the monitor")
	}

	succeeded := running.DeepCopy()
	succeeded.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	succeeded.Status.ResultRef = &corev1alpha1.ResultReference{Available: false}
	if !update(func(task *corev1alpha1.Task) { task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true} }, succeeded) {
		t.Fatal("a restored result reference on a terminal Task did not wake the monitor")
	}
	if !update(func(task *corev1alpha1.Task) {
		task.Status.Delivery = &corev1alpha1.TaskDeliveryStatus{State: corev1alpha1.TaskDeliveryStateVerifiedExact}
	}, succeeded) {
		t.Fatal("a delivery receipt on a terminal Task did not wake the monitor")
	}
}

type repositoryMonitorPollFixture struct {
	t                     *testing.T
	mu                    sync.Mutex
	issues                []map[string]any
	pulls                 []map[string]any
	notModified           atomic.Int32
	labelFilteredRequests atomic.Int32
}

func (f *repositoryMonitorPollFixture) setIssues(issues ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues = append([]map[string]any{}, issues...)
}

func (f *repositoryMonitorPollFixture) setPulls(pulls ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append([]map[string]any{}, pulls...)
}

func (f *repositoryMonitorPollFixture) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if repositoryMonitorTestServesNoHeldWorkflowRuns(w, r) {
			return
		}
		if r.URL.Query().Has("labels") {
			f.labelFilteredRequests.Add(1)
		}
		f.mu.Lock()
		var payload []map[string]any
		switch r.URL.Path {
		case "/repos/orka-agents/orka/issues":
			payload = f.issues
		case "/repos/orka-agents/orka/pulls":
			payload = f.pulls
		default:
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if wanted := r.URL.Query().Get("labels"); wanted != "" {
			payload = repositoryMonitorPollIssuesWithLabels(payload, strings.Split(wanted, ","))
		}
		body, err := json.Marshal(payload)
		f.mu.Unlock()
		if err != nil {
			f.t.Errorf("marshal fixture payload: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("X-RateLimit-Remaining", "4999")
		if r.Header.Get("If-None-Match") == etag {
			f.notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
}

func repositoryMonitorPollIssuesWithLabels(issues []map[string]any, wanted []string) []map[string]any {
	matched := []map[string]any{}
	for _, issue := range issues {
		issueLabels, _ := issue["labels"].([]map[string]string)
		names := make([]string, 0, len(issueLabels))
		for _, label := range issueLabels {
			names = append(names, label["name"])
		}
		if !slices.ContainsFunc(wanted, func(name string) bool { return !slices.Contains(names, name) }) {
			matched = append(matched, issue)
		}
	}
	return matched
}

func repositoryMonitorPollIssue(number int64, title, body string, labelNames ...string) map[string]any {
	issueLabels := make([]map[string]string, 0, len(labelNames))
	for _, name := range labelNames {
		issueLabels = append(issueLabels, map[string]string{"name": name})
	}
	return map[string]any{
		"number": number, "title": title, "body": body, "state": "open",
		"updated_at": "2026-06-01T00:00:00Z",
		"html_url":   "https://github.com/orka-agents/orka/issues/" + strconv.FormatInt(number, 10),
		"user":       map[string]string{"login": "alice"},
		"labels":     issueLabels,
	}
}

func repositoryMonitorPollDraftPullRequest(number int64, headSHA string) map[string]any {
	repo := map[string]string{"full_name": "orka-agents/orka", "clone_url": "https://github.com/orka-agents/orka.git"}
	return map[string]any{
		"number": number, "title": "Draft change", "state": "open", "draft": true, "mergeable_state": "unknown",
		"user":   map[string]string{"login": "bob"},
		"base":   map[string]any{"ref": "main", "sha": "base-sha", "repo": repo},
		"head":   map[string]any{"ref": "feature", "sha": headSHA, "repo": repo},
		"labels": []map[string]string{},
	}
}

type repositoryMonitorPollLabels []string

func (l repositoryMonitorPollLabels) has(name string) bool {
	return slices.Contains(l, name)
}

func repositoryMonitorPollItemLabels(t *testing.T, item *store.MonitorItem) repositoryMonitorPollLabels {
	t.Helper()
	var itemLabels []string
	if err := json.Unmarshal([]byte(item.LabelsJSON), &itemLabels); err != nil {
		t.Fatalf("item labels %q: %v", item.LabelsJSON, err)
	}
	return itemLabels
}

func newRepositoryMonitorPollTestReconciler(t *testing.T, monitor *corev1alpha1.RepositoryMonitor, secret *corev1.Secret, monitorStore store.RepositoryMonitorStore, server *httptest.Server) *RepositoryMonitorReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	return &RepositoryMonitorReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            monitorStore,
		HTTPClient:       server.Client(),
		GitHubAPIBaseURL: server.URL,
	}
}

func reconcileRepositoryMonitorPollRun(t *testing.T, reconciler *RepositoryMonitorReconciler, monitorStore store.RepositoryMonitorStore, monitor *corev1alpha1.RepositoryMonitor, runID string) {
	t.Helper()
	ctx := context.Background()
	if err := monitorStore.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: runID, MonitorNamespace: "default", MonitorName: monitor.Name,
		Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateMonitorRun(%s) error = %v", runID, err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatalf("Reconcile(%s) error = %v", runID, err)
	}
	run, err := monitorStore.GetMonitorRun(ctx, "default", runID)
	if err != nil || run.Phase != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("run %s = %#v err=%v, want succeeded", runID, run, err)
	}
}

func repositoryMonitorPollRunEvents(t *testing.T, monitorStore store.RepositoryMonitorStore, monitor *corev1alpha1.RepositoryMonitor, runID string, number int64, eventType string) []store.MonitorEvent {
	t.Helper()
	events, _, err := monitorStore.ListMonitorEvents(context.Background(), store.MonitorEventFilter{
		Namespace: "default", MonitorName: monitor.Name, RunID: runID, ItemNumber: number, EventType: eventType, Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListMonitorEvents(%s) error = %v", runID, err)
	}
	return events
}

//nolint:goconst
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	first, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", "orka:triage", 1)
	if err != nil {
		t.Fatalf("first fetch error = %v", err)
	}
	if len(first) != 1 || first[0].Number != 42 {
		t.Fatalf("first fetch = %#v, want issue #42", first)
	}

	second, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", "orka:triage", 1)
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

	_, err := reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", "", 1)
	if err == nil {
		t.Fatalf("first fetch error = nil, want rate-limit error")
	}
	var ghErr *repositoryMonitorGitHubAPIError
	if !errors.As(err, &ghErr) {
		t.Fatalf("error = %T, want *repositoryMonitorGitHubAPIError", err)
	}
	if ghErr.RetryAfter != 120*time.Second {
		t.Fatalf("RetryAfter = %v, want 120s", ghErr.RetryAfter)
	}

	// Second call within backoff window must short-circuit locally without hitting GitHub.
	_, err = reconciler.fetchRepositoryMonitorIssuePage(ctx, "orka-agents", "orka", "tok", "", 1)
	if err == nil {
		t.Fatalf("second fetch error = nil, want local backoff error")
	}
	if requests.Load() != 1 {
		t.Fatalf("HTTP requests = %d, want 1 (local budget short-circuit)", requests.Load())
	}
}

func TestRepositoryMonitorIssueLabelScopedQuery(t *testing.T) {
	ctx := context.Background()
	var seenQueries []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.Query().Get("labels"))
		w.Header().Set("Content-Type", "application/json")
		label := r.URL.Query().Get("labels")
		if label == "orka:triage" {
			_, _ = w.Write([]byte(`[{"number":10,"title":"Triage me","state":"open","updated_at":"2026-06-01T00:00:00Z","labels":[{"name":"orka:triage"}]}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"number":10,"title":"Triage me","state":"open","updated_at":"2026-06-01T00:00:00Z","labels":[{"name":"orka:triage"},{"name":"orka:plan"}]},{"number":11,"title":"Plan me","state":"open","updated_at":"2026-06-01T00:00:00Z","labels":[{"name":"orka:plan"}]}]`))
	}))
	t.Cleanup(server.Close)

	reconciler := &RepositoryMonitorReconciler{
		HTTPClient:       server.Client(),
		GitHubAPIBaseURL: server.URL,
	}
	monitor := &corev1alpha1.RepositoryMonitor{
		Spec: corev1alpha1.RepositoryMonitorSpec{
			Targets: corev1alpha1.RepositoryMonitorTargets{
				Issues: corev1alpha1.RepositoryMonitorIssueTarget{
					Enabled:       true,
					IncludeLabels: []string{"orka:triage", "orka:plan"},
				},
			},
		},
	}

	issues, err := reconciler.listRepositoryMonitorIssues(ctx, monitor, "orka-agents", "orka", "tok")
	if err != nil {
		t.Fatalf("listRepositoryMonitorIssues() error = %v", err)
	}
	if len(seenQueries) != 2 || seenQueries[0] != "orka:triage" || seenQueries[1] != "orka:plan" {
		t.Fatalf("seenQueries = %#v, want [orka:triage orka:plan]", seenQueries)
	}
	if len(issues) != 2 {
		t.Fatalf("len(issues) = %d, want 2 deduplicated issues", len(issues))
	}
}

func TestRepositoryMonitorSkipsNoOpLastSeenAtWrites(t *testing.T) {
	ctx := context.Background()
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

	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}

	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("noop-write-test")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.IncludeLabels = []string{"orka:triage"}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	reconciler := &RepositoryMonitorReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            countedStore,
		HTTPClient:       server.Client(),
		GitHubAPIBaseURL: server.URL,
	}

	// Run 1: initial sync writes item.
	if err := countedStore.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: "run-1", MonitorNamespace: "default", MonitorName: monitor.Name,
		Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateMonitorRun(1) error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatalf("Reconcile(1) error = %v", err)
	}
	if countedStore.upsertItemCalls.Load() != 1 {
		t.Fatalf("first run upsertItemCalls = %d, want 1", countedStore.upsertItemCalls.Load())
	}

	// Run 2: identical inventory within heartbeat interval must skip UpsertMonitorItem and GetMonitorItem.
	countedStore.resetCounts()
	if err := countedStore.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: "run-2", MonitorNamespace: "default", MonitorName: monitor.Name,
		Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatalf("CreateMonitorRun(2) error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatalf("Reconcile(2) error = %v", err)
	}
	if countedStore.getItemCalls.Load() != 0 {
		t.Fatalf("second run getItemCalls = %d, want 0 (batched read)", countedStore.getItemCalls.Load())
	}
	if countedStore.upsertItemCalls.Load() != 0 {
		t.Fatalf("second run upsertItemCalls = %d, want 0 (no-op lastSeenAt write skipped)", countedStore.upsertItemCalls.Load())
	}
}

func TestRepositoryMonitorOwnedTaskPredicate(t *testing.T) {
	pred := repositoryMonitorOwnedTaskPredicate()

	t1 := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "t1", Generation: 1}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
	t2SamePhase := t1.DeepCopy()
	t2SamePhase.Status.Message = "heartbeat"
	if pred.Update(event.UpdateEvent{ObjectOld: t1, ObjectNew: t2SamePhase}) {
		t.Fatalf("Update() with identical phase and generation returned true, want false")
	}

	t2NewPhase := t1.DeepCopy()
	t2NewPhase.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if !pred.Update(event.UpdateEvent{ObjectOld: t1, ObjectNew: t2NewPhase}) {
		t.Fatalf("Update() with phase transition returned false, want true")
	}
}

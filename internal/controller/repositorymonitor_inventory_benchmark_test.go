//nolint:goconst
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type countingMonitorStore struct {
	store.RepositoryMonitorStore
	getItemCalls       atomic.Int64
	upsertItemCalls    atomic.Int64
	listItemsCalls     atomic.Int64
	createEventCalls   atomic.Int64
	upsertMonitorCalls atomic.Int64
}

func (s *countingMonitorStore) UpsertRepositoryMonitor(ctx context.Context, monitor *store.RepositoryMonitorRecord) error {
	s.upsertMonitorCalls.Add(1)
	return s.RepositoryMonitorStore.UpsertRepositoryMonitor(ctx, monitor)
}

func (s *countingMonitorStore) GetMonitorItem(ctx context.Context, namespace, monitorName, kind, itemKey string) (*store.MonitorItem, error) {
	s.getItemCalls.Add(1)
	return s.RepositoryMonitorStore.GetMonitorItem(ctx, namespace, monitorName, kind, itemKey)
}

func (s *countingMonitorStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	s.upsertItemCalls.Add(1)
	return s.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func (s *countingMonitorStore) ListMonitorItems(ctx context.Context, filter store.MonitorItemFilter) ([]store.MonitorItem, string, error) {
	s.listItemsCalls.Add(1)
	return s.RepositoryMonitorStore.ListMonitorItems(ctx, filter)
}

func (s *countingMonitorStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	s.createEventCalls.Add(1)
	return s.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

func (s *countingMonitorStore) resetCounts() {
	s.getItemCalls.Store(0)
	s.upsertItemCalls.Store(0)
	s.listItemsCalls.Store(0)
	s.createEventCalls.Store(0)
	s.upsertMonitorCalls.Store(0)
}

// build441ItemInventoryServer serves 441 items (400 open issues + 41 open PRs)
// with realistic GitHub pagination, ETag / If-None-Match support, labels filtering,
// and since filtering so both cold and steady-state polls are measured accurately.
func build441ItemInventoryServer(b *testing.B, issueCount, prCount int) (*httptest.Server, *atomic.Int64, *atomic.Int64) {
	b.Helper()

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	issues := make([]repositoryMonitorIssueResponse, 0, issueCount)
	for i := 1; i <= issueCount; i++ {
		lbls := []struct {
			Name string `json:"name"`
		}{}
		switch {
		case i%20 == 0:
			lbls = append(lbls, struct {
				Name string `json:"name"`
			}{Name: "orka:triage"}, struct {
				Name string `json:"name"`
			}{Name: "bug"})
		case i%10 == 0:
			lbls = append(lbls, struct {
				Name string `json:"name"`
			}{Name: "do-not-touch"})
		default:
			lbls = append(lbls, struct {
				Name string `json:"name"`
			}{Name: "enhancement"})
		}
		var resp repositoryMonitorIssueResponse
		resp.Number = int64(i)
		resp.Title = fmt.Sprintf("Issue #%d: realistic inventory item title", i)
		resp.Body = fmt.Sprintf("Detailed issue description for item #%d with acceptance criteria and context.", i)
		resp.State = "open"
		resp.HTMLURL = fmt.Sprintf("https://github.com/orka-agents/orka/issues/%d", i)
		resp.UpdatedAt = baseTime.Add(time.Duration(i) * time.Second)
		resp.User.Login = "alice"
		resp.Labels = lbls
		issues = append(issues, resp)
	}

	prs := make([]repositoryMonitorPullRequestResponse, 0, prCount)
	for i := 1; i <= prCount; i++ {
		var pr repositoryMonitorPullRequestResponse
		pr.Number = int64(1000 + i)
		pr.Title = fmt.Sprintf("PR #%d: realistic pull request", 1000+i)
		pr.State = "open"
		pr.User.Login = "bob"
		pr.Base.Ref = "main"
		pr.Base.SHA = "base-sha-0001"
		pr.Base.Repo.FullName = "orka-agents/orka"
		pr.Base.Repo.CloneURL = "https://github.com/orka-agents/orka.git"
		pr.Head.Ref = fmt.Sprintf("feat/pr-%d", i)
		pr.Head.SHA = fmt.Sprintf("head-sha-%04d", i)
		pr.Head.Repo.FullName = "orka-agents/orka"
		pr.Head.Repo.CloneURL = "https://github.com/orka-agents/orka.git"
		if i%5 == 0 {
			pr.Draft = true
		}
		prs = append(prs, pr)
	}

	var httpCalls atomic.Int64
	var notModifiedCalls atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		etag := fmt.Sprintf(`"etag-%s-%s"`, r.URL.Path, r.URL.RawQuery)
		if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
			notModifiedCalls.Add(1)
			w.Header().Set("ETag", etag)
			w.Header().Set("X-RateLimit-Remaining", "4999")
			w.WriteHeader(http.StatusNotModified)
			return
		}

		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page <= 0 {
			page = 1
		}
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if perPage <= 0 {
			perPage = 50
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("X-RateLimit-Remaining", "4999")

		switch r.URL.Path {
		case "/repos/orka-agents/orka/issues":
			filtered := issues
			if labelsParam := r.URL.Query().Get("labels"); labelsParam != "" {
				var matched []repositoryMonitorIssueResponse
				for _, iss := range filtered {
					for _, l := range iss.Labels {
						if l.Name == labelsParam {
							matched = append(matched, iss)
							break
						}
					}
				}
				filtered = matched
			}
			if sinceParam := r.URL.Query().Get("since"); sinceParam != "" {
				if sinceTime, err := time.Parse(time.RFC3339, sinceParam); err == nil {
					var matched []repositoryMonitorIssueResponse
					for _, iss := range filtered {
						if !iss.UpdatedAt.Before(sinceTime) {
							matched = append(matched, iss)
						}
					}
					filtered = matched
				}
			}
			start := (page - 1) * perPage
			if start >= len(filtered) {
				_, _ = w.Write([]byte("[]"))
				return
			}
			end := min(start+perPage, len(filtered))
			_ = json.NewEncoder(w).Encode(filtered[start:end])
		case "/repos/orka-agents/orka/pulls":
			start := (page - 1) * perPage
			if start >= len(prs) {
				_, _ = w.Write([]byte("[]"))
				return
			}
			end := min(start+perPage, len(prs))
			_ = json.NewEncoder(w).Encode(prs[start:end])
		default:
			http.NotFound(w, r)
		}
	}))
	b.Cleanup(server.Close)
	return server, &httpCalls, &notModifiedCalls
}

func setup441InventoryBenchmark(b *testing.B) (*RepositoryMonitorReconciler, *corev1alpha1.RepositoryMonitor, *countingMonitorStore, *atomic.Int64, *atomic.Int64) {
	b.Helper()
	ctx := context.Background()

	dbPath := filepath.Join(b.TempDir(), "bench.db")
	db, err := sqlite.NewDB(dbPath)
	if err != nil {
		b.Fatalf("NewDB() error = %v", err)
	}
	b.Cleanup(func() { _ = db.Close() })
	sqlStore := sqlite.NewStore(db, dbPath)
	countedStore := &countingMonitorStore{RepositoryMonitorStore: sqlStore}

	server, httpCalls, notModifiedCalls := build441ItemInventoryServer(b, 400, 41)

	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		b.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		b.Fatalf("corev1 AddToScheme() error = %v", err)
	}

	prEnabled := true
	maxIssues := int32(10)
	maxPRs := int32(5)
	monitor, secret := repositoryMonitorInventoryTestObjects("bench-441")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.PullRequests.MaxPerRun = &maxPRs
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.MaxPerRun = &maxIssues
	monitor.Spec.Targets.Issues.IncludeLabels = []string{"orka:triage"}
	monitor.Spec.Policy.PauseLabels = []string{"do-not-touch"}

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

	// Prime the store with one initial full inventory run (cold sync).
	initialRun := &store.MonitorRun{
		ID:               "run-prime",
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Trigger:          "manual",
		Phase:            repositoryMonitorRunPhaseQueued,
		StartedAt:        time.Now().Add(-time.Minute),
	}
	if err := countedStore.CreateMonitorRun(ctx, initialRun); err != nil {
		b.Fatalf("CreateMonitorRun(prime) error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}); err != nil {
		b.Fatalf("Reconcile(prime) error = %v", err)
	}

	return reconciler, monitor, countedStore, httpCalls, notModifiedCalls
}

// BenchmarkRepositoryMonitor441InventorySteadyStatePoll measures steady-state
// polling and inventory sync on a 441-item repository (400 issues + 41 PRs)
// where nothing changed between polls.
func BenchmarkRepositoryMonitor441InventorySteadyStatePoll(b *testing.B) {
	ctx := context.Background()
	reconciler, monitor, countedStore, httpCalls, notModifiedCalls := setup441InventoryBenchmark(b)

	// Mark all existing PRs as already reviewed (with ReviewRecords so
	// repositoryMonitorReviewedHeadFresh returns true) so steady-state polls
	// measure unchanged inventory sync rather than task creation.
	prItems, err := reconciler.listRepositoryMonitorPullRequestItems(ctx, monitor)
	if err != nil {
		b.Fatalf("listRepositoryMonitorPullRequestItems() error = %v", err)
	}
	for i := range prItems {
		prItems[i].LastReviewedHeadSHA = prItems[i].HeadSHA
		prItems[i].LastVerdict = repositoryMonitorReviewVerdictPassed
		prItems[i].SkipReason = ""
		if err := countedStore.UpsertMonitorItem(ctx, &prItems[i]); err != nil {
			b.Fatalf("UpsertMonitorItem() error = %v", err)
		}
		if err := countedStore.CreateReviewRecord(ctx, &store.ReviewRecord{
			ID:               fmt.Sprintf("rev-prime-%d", prItems[i].Number),
			MonitorNamespace: monitor.Namespace,
			MonitorName:      monitor.Name,
			Kind:             repositoryMonitorPullRequestKind,
			Number:           prItems[i].Number,
			HeadSHA:          prItems[i].HeadSHA,
			Verdict:          repositoryMonitorReviewVerdictPassed,
			CreatedAt:        time.Now().Add(-time.Minute),
		}); err != nil {
			b.Fatalf("CreateReviewRecord() error = %v", err)
		}
	}

	// Run one warm-up reconcile so the steady-state measurement starts from a
	// settled inventory (no one-time transitions from the prime run).
	warmupRun := &store.MonitorRun{
		ID:               "run-warmup",
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Trigger:          "schedule",
		Phase:            repositoryMonitorRunPhaseQueued,
		StartedAt:        time.Now().Add(-time.Second),
	}
	if err := countedStore.CreateMonitorRun(ctx, warmupRun); err != nil {
		b.Fatalf("CreateMonitorRun(warmup) error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}); err != nil {
		b.Fatalf("Reconcile(warmup) error = %v", err)
	}

	countedStore.resetCounts()
	httpCalls.Store(0)
	notModifiedCalls.Store(0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		run := &store.MonitorRun{
			ID:               fmt.Sprintf("run-steady-%d", i),
			MonitorNamespace: monitor.Namespace,
			MonitorName:      monitor.Name,
			Trigger:          "schedule",
			Phase:            repositoryMonitorRunPhaseQueued,
			StartedAt:        time.Now().Add(-time.Second),
		}
		if err := countedStore.CreateMonitorRun(ctx, run); err != nil {
			b.Fatalf("CreateMonitorRun() error = %v", err)
		}
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}); err != nil {
			b.Fatalf("Reconcile() error = %v", err)
		}
	}
	b.StopTimer()

	n := float64(b.N)
	b.ReportMetric(float64(httpCalls.Load())/n, "http_reqs/op")
	b.ReportMetric(float64(notModifiedCalls.Load())/n, "http_304/op")
	b.ReportMetric(float64(countedStore.getItemCalls.Load())/n, "store_get_item/op")
	b.ReportMetric(float64(countedStore.upsertItemCalls.Load())/n, "store_upsert_item/op")
	b.ReportMetric(float64(countedStore.listItemsCalls.Load())/n, "store_list_items/op")
	b.ReportMetric(float64(countedStore.createEventCalls.Load())/n, "store_create_event/op")
}

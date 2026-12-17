package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/usage"
)

type usageCountingStore struct {
	*storageclient.Client
	data         store.UsageData
	sessionTasks []store.UsageTask
	latency      time.Duration
	release      chan struct{}
	failures     atomic.Int64
	loads        atomic.Int64
	sessionLoads atomic.Int64
}

func (s *usageCountingStore) LoadUsage(context.Context, store.UsageFilter) (store.UsageData, error) {
	s.loads.Add(1)
	if s.release != nil {
		<-s.release
	}
	time.Sleep(s.latency)
	if s.failures.Add(-1) >= 0 {
		return store.UsageData{}, errors.New("storage unavailable")
	}
	data := s.data
	data.Works, data.Tasks, data.Observations = slices.Clone(data.Works), slices.Clone(data.Tasks), slices.Clone(data.Observations)
	data.Links, data.PullRequests = slices.Clone(data.Links), slices.Clone(data.PullRequests)
	return data, nil
}

func (s *usageCountingStore) ListUsageTasksInSessions(context.Context, string, string, []string, time.Time, int) ([]store.UsageTask, error) {
	s.sessionLoads.Add(1)
	return slices.Clone(s.sessionTasks), nil
}

type usageLoadHarness struct {
	handlers *Handlers
	app      *fiber.App
	backend  *usageCountingStore
}

const usageHarnessOperator = "system:serviceaccount:default:operator"

func newUsageLoadHarness(backend *usageCountingStore) *usageLoadHarness {
	handlers, app := setupTestHandlersWithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "namespace-uid"}},
		&gatewayv1alpha1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "private", Namespace: "default", UID: "gateway-uid"}})
	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		review.Status.Allowed = review.Spec.User == usageHarnessOperator
		return true, review, nil
	})
	handlers.clientset, handlers.executionEventStore = clientset, backend
	app.Use(func(c fiber.Ctx) error {
		caller := strings.Clone(c.Get("X-Caller"))
		user := &UserInfo{AuthType: AuthTypeTokenReview, Username: caller, Namespace: "default"}
		if subject, person := strings.CutPrefix(caller, "person:"); person {
			user = &UserInfo{AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: subject, Namespace: "default"}
		}
		c.Locals(UserInfoContextKey, user)
		return c.Next()
	})
	app.Get("/usage", handlers.GetUsageReport)
	app.Get("/usage/work/:id", handlers.GetUsageWork)
	app.Get("/usage/other/:category", handlers.GetUsageOther)
	return &usageLoadHarness{handlers: handlers, app: app, backend: backend}
}

func (h *usageLoadHarness) request(tb testing.TB, caller, path string) (int, string) {
	tb.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("X-Caller", caller)
	response, err := h.app.Test(request, fiber.TestConfig{Timeout: time.Minute, FailOnTimeout: true})
	require.NoError(tb, err)
	defer response.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(response.Body)
	require.NoError(tb, err)
	return response.StatusCode, string(body)
}

func (h *usageLoadHarness) get(tb testing.TB, caller, path string) string {
	tb.Helper()
	status, body := h.request(tb, caller, path)
	require.Equal(tb, http.StatusOK, status, body)
	return body
}

func expireUsageReports(h *Handlers) {
	cache := h.usageReports
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := cache.now
	cache.now = func() time.Time { return now().Add(2 * usageReportTTL) }
}

func usageLoadData(works int) store.UsageData {
	at := time.Now().UTC().Add(-time.Hour)
	var data store.UsageData
	observe := func(task, id string, at time.Time, tokens int64) {
		data.Observations = append(data.Observations, store.UsageObservation{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: task,
			ID: id, CounterID: id, Scope: store.UsageScopeCall, Source: store.UsageSourceProvider, Model: "model",
			InputTokens: &tokens, OutputTokens: new(int64(0)), Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at})
	}
	for i := range works {
		id := fmt.Sprintf("work-%05d", i)
		started := at.Add(time.Duration(i) * time.Millisecond)
		data.Works = append(data.Works, store.UsageWorkRequest{ID: id, Namespace: "default", NamespaceUID: "namespace-uid", MonitorName: "monitor",
			MonitorUID: "monitor", Repository: "org/repo", Kind: "issue", Number: int64(i + 1), StartedAt: started})
		for j := range 3 {
			uid := fmt.Sprintf("task-%05d-%d", i, j)
			data.Tasks = append(data.Tasks, store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: uid, TaskName: uid,
				WorkID: id, Phase: "Succeeded", StartedAt: started})
			for k := range 2 {
				observe(uid, fmt.Sprintf("%s-%d", uid, k), started.Add(time.Duration(k)*time.Second), 100)
			}
		}
		for k := range 2 {
			observe("", fmt.Sprintf("chat-%05d-%d", i, k), started, 10)
		}
		if i%4 == 0 {
			data.Links = append(data.Links, store.UsagePRLink{Namespace: "default", NamespaceUID: "namespace-uid", WorkID: id, Repository: "org/repo",
				Number: int64(100000 + i), Origin: store.UsagePRCreated, EvidenceID: "publication", LinkedAt: started})
			data.PullRequests = append(data.PullRequests, store.UsagePullRequest{Namespace: "default", NamespaceUID: "namespace-uid", Repository: "org/repo",
				Number: int64(100000 + i), URL: "https://github.com/org/repo/pull/1", State: "merged", MergedAt: &started, ObservedAt: started})
		}
	}
	return data
}

func TestUsageAPIServesPagesAndPollsFromOneLoad(t *testing.T) {
	t.Parallel()
	f := newExternalAuthorizationFixture(t)
	backend := &usageCountingStore{Client: f.store, data: usageLoadData(1600)}
	require.Equal(t, usageMaxRecords, usageDataRecords(backend.data))
	f.server.handlers.executionEventStore = backend
	get := func(route, path string) (usage.Report, string) {
		t.Helper()
		f.allowRoute(t, route)
		status, body := f.request(t, http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, status, body)
		var report usage.Report
		if route == "GET /api/v1/usage" {
			require.NoError(t, json.Unmarshal([]byte(body), &report))
		}
		return report, body
	}
	first, _ := get("GET /api/v1/usage", "/api/v1/usage?from=2000-01-01")
	require.Equal(t, &usage.Page{Limit: 25, Total: 1600}, first.Page)
	require.EqualValues(t, 1, backend.loads.Load())
	pinned := "&asOf=" + first.Selection.AsOf.Format(time.RFC3339Nano)
	tenth, tenthBody := get("GET /api/v1/usage", "/api/v1/usage?from=2000-01-01&offset=225"+pinned)
	require.Equal(t, &usage.Page{Limit: 25, Offset: 225, Total: 1600}, tenth.Page)
	require.Len(t, tenth.Works, 25)
	require.Equal(t, "work-00225", tenth.Works[0].ID)
	require.Equal(t, first.Summary, tenth.Summary)
	_, otherBody := get("GET /api/v1/usage/other/:category", "/api/v1/usage/other/unassociated?from=2000-01-01&offset=50"+pinned)
	require.Contains(t, otherBody, `"taskUID":"call-chat-00025-0"`)
	poll, _ := get("GET /api/v1/usage", "/api/v1/usage?from=2000-01-01")
	require.Equal(t, first.Selection, poll.Selection)
	require.EqualValues(t, 1, backend.loads.Load(), "pages, other usage and a poll inside the reuse window share one load")

	cache := f.server.handlers.usageReports
	f.server.handlers.usageReports = nil
	_, uncachedTenth := get("GET /api/v1/usage", "/api/v1/usage?from=2000-01-01&offset=225"+pinned)
	_, uncachedOther := get("GET /api/v1/usage/other/:category", "/api/v1/usage/other/unassociated?from=2000-01-01&offset=50"+pinned)
	require.Equal(t, uncachedTenth, tenthBody)
	require.Equal(t, uncachedOther, otherBody)
	require.EqualValues(t, 3, backend.loads.Load())
	f.server.handlers.usageReports = cache

	expireUsageReports(f.server.handlers)
	later, _ := get("GET /api/v1/usage", "/api/v1/usage?from=2000-01-01")
	require.True(t, later.Selection.AsOf.After(first.Selection.AsOf))
	require.EqualValues(t, 4, backend.loads.Load())
}

func TestUsageAPIDoesNotReuseAFailedLoad(t *testing.T) {
	t.Parallel()
	f := newExternalAuthorizationFixture(t)
	backend := &usageCountingStore{Client: f.store, data: usageLoadData(10)}
	backend.failures.Store(1)
	f.server.handlers.executionEventStore = backend
	f.allowRoute(t, "GET /api/v1/usage")
	status, body := f.request(t, http.MethodGet, "/api/v1/usage?from=2000-01-01", "")
	require.Equal(t, http.StatusInternalServerError, status, body)
	status, body = f.request(t, http.MethodGet, "/api/v1/usage?from=2000-01-01", "")
	require.Equal(t, http.StatusOK, status, body)
	require.EqualValues(t, 2, backend.loads.Load())
}

func TestUsageAPIAuthorizesEachRequestAgainstACachedSnapshot(t *testing.T) {
	t.Parallel()
	f := newExternalAuthorizationFixture(t)
	require.NoError(t, f.kube.Create(t.Context(), &gatewayv1alpha1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "private", Namespace: "default", UID: "gateway-uid"}}))
	backend := &usageCountingStore{Client: f.store, data: usageLoadData(40)}
	at := backend.data.Works[0].StartedAt
	backend.data.Tasks = append(backend.data.Tasks, store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: "private-task",
		TaskName: "private-task", WorkID: backend.data.Works[0].ID, Phase: "Succeeded", StartedAt: at,
		GatewayOwner: &store.UsageGatewayOwner{Namespace: "default", NamespaceUID: "namespace-uid", Name: "private", UID: "gateway-uid"}})
	backend.data.Observations = append(backend.data.Observations, store.UsageObservation{Namespace: "default", NamespaceUID: "namespace-uid",
		TaskUID: "private-task", ID: "private-call", CounterID: "private-call", Scope: store.UsageScopeCall, Source: store.UsageSourceProvider,
		InputTokens: new(int64(7654)), OutputTokens: new(int64(0)), Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at})
	f.server.handlers.executionEventStore = backend
	gateway := authorizationv1.ResourceAttributes{Namespace: "default", Group: gatewayv1alpha1.GroupVersion.Group, Resource: "gateways", Verb: "get", Name: "private"}
	path := "/api/v1/usage?from=2000-01-01&limit=100"
	for round, allowed := range []bool{false, true, false, true} {
		if allowed {
			f.allowRoute(t, "GET /api/v1/usage", gateway)
		} else {
			f.allowRoute(t, "GET /api/v1/usage")
		}
		status, body := f.request(t, http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, status, body)
		var report usage.Report
		require.NoError(t, json.Unmarshal([]byte(body), &report))
		path = "/api/v1/usage?from=2000-01-01&limit=100&asOf=" + report.Selection.AsOf.Format(time.RFC3339Nano)
		require.Equal(t, allowed, slices.ContainsFunc(report.Works, func(work usage.Work) bool { return work.ID == backend.data.Works[0].ID }), "round %d", round)
		require.Equal(t, map[bool]int{false: 39, true: 40}[allowed], report.Page.Total, "round %d", round)
		require.Equal(t, map[bool]int64{false: 39 * 600, true: 40*600 + 7654}[allowed], report.Summary.TotalTokens, "round %d", round)
		require.Equal(t, map[bool]int64{false: 600, true: 0}[allowed], report.OtherWork[1].Totals.TotalTokens, "round %d", round)
	}
	require.EqualValues(t, 1, backend.loads.Load())
	require.Len(t, backend.data.Works, 40)
}

func usageMixedAccessData() (store.UsageData, []store.UsageTask) {
	data := usageLoadData(60)
	at := data.Works[0].StartedAt
	data.Tasks = append(data.Tasks, store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: "private-task",
		TaskName: "private-task", WorkID: data.Works[0].ID, Phase: "Succeeded", StartedAt: at,
		GatewayOwner: &store.UsageGatewayOwner{Namespace: "default", NamespaceUID: "namespace-uid", Name: "private", UID: "gateway-uid"}})
	observe := func(task, session, id, scope string, tokens int64) {
		data.Observations = append(data.Observations, store.UsageObservation{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: task,
			SessionName: session, ID: id, CounterID: id, Scope: scope, Source: store.UsageSourceProvider, InputTokens: &tokens,
			OutputTokens: new(int64(0)), Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at})
	}
	observe("private-task", "", "private-call", store.UsageScopeCall, 7654)
	requester := func(subject string) *store.UsageRequester {
		return &store.UsageRequester{Issuer: "https://issuer.example", Subject: subject}
	}
	for i, person := range []string{"alice", "bob"} {
		data.Tasks = append(data.Tasks, store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: person + "-turn",
			TaskName: "ahp-" + person + "-turn", SessionName: "ahp-" + person, Phase: "Succeeded", StartedAt: at, Requester: requester(person), AHPTurn: true})
		observe(person+"-turn", "ahp-"+person, person+"-session", store.UsageScopeSession, int64(1000*(i+1)))
		observe(person+"-turn", "ahp-"+person, person+"-call", store.UsageScopeCall, int64(300*(i+1)))
		observe("", "ahp-"+person, person+"-chat", store.UsageScopeCall, int64(40*(i+1)))
	}
	return data, []store.UsageTask{{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: "bob-earlier-turn", TaskName: "ahp-bob-earlier",
		SessionName: "ahp-alice", Phase: "Succeeded", StartedAt: at.Add(-time.Hour), Requester: requester("bob"), AHPTurn: true}}
}

func TestUsageAPICachedReportsMatchUncachedForEveryCaller(t *testing.T) {
	t.Parallel()
	data, sessionTasks := usageMixedAccessData()
	pinned := "from=2000-01-01&limit=10&asOf=" + time.Now().UTC().Format(time.RFC3339Nano)
	callers := []string{usageHarnessOperator, "system:serviceaccount:default:viewer", "person:alice", "person:bob", "person:carol"}
	paths := []string{
		"/usage?" + pinned, "/usage?offset=20&" + pinned, "/usage?offset=50&teams=default&" + pinned,
		"/usage/other/unassociated?" + pinned, "/usage/other/unassociated?offset=10&" + pinned,
		"/usage/other/other_requests?" + pinned, "/usage/other/review_only?" + pinned,
		"/usage/work/" + data.Works[0].ID + "?" + pinned, "/usage/work/" + data.Works[1].ID + "?" + pinned,
	}
	type response struct {
		status int
		body   string
	}
	uncached := newUsageLoadHarness(&usageCountingStore{data: data, sessionTasks: sessionTasks})
	uncached.handlers.usageReports = nil
	want := map[string]response{}
	for _, caller := range callers {
		for _, path := range paths {
			status, body := uncached.request(t, caller, path)
			want[caller+path] = response{status, body}
		}
	}
	require.EqualValues(t, len(callers)*len(paths), uncached.backend.loads.Load())
	require.EqualValues(t, 3*len(paths), uncached.backend.sessionLoads.Load())
	summary := func(caller string) usage.Report {
		var report usage.Report
		require.Equal(t, http.StatusOK, want[caller+paths[0]].status)
		require.NoError(t, json.Unmarshal([]byte(want[caller+paths[0]].body), &report))
		return report
	}
	require.Equal(t, 60, summary(usageHarnessOperator).Page.Total)
	require.Equal(t, 59, summary(callers[1]).Page.Total)
	require.Equal(t, http.StatusNotFound, want[callers[1]+paths[7]].status)
	visible := map[int64]bool{}
	for _, caller := range callers {
		visible[summary(caller).OtherWork[2].Totals.TotalTokens] = true
	}
	require.Len(t, visible, 4, "the operator and the reader see the same other usage, and each person a different part of it")

	cached := newUsageLoadHarness(&usageCountingStore{data: data, sessionTasks: sessionTasks})
	var requests sync.WaitGroup
	for range 3 {
		for _, caller := range callers {
			for _, path := range paths {
				requests.Go(func() {
					status, body := cached.request(t, caller, path)
					require.Equal(t, want[caller+path], response{status, body}, "%s %s", caller, path)
				})
			}
		}
	}
	requests.Wait()
	require.EqualValues(t, 3, cached.backend.loads.Load(), "one load for the summaries and one for each work request")
	require.LessOrEqual(t, cached.backend.sessionLoads.Load(), int64(3))
	for _, caller := range callers {
		for _, path := range paths {
			status, body := cached.request(t, caller, path)
			require.Equal(t, want[caller+path], response{status, body}, "%s %s", caller, path)
		}
	}
	require.EqualValues(t, 3, cached.backend.loads.Load())
	cache := cached.handlers.usageReports
	views, records := 0, 0
	for _, entry := range cache.entries {
		records += entry.records
		if snapshot, ok := entry.value.(*usageSnapshot); ok {
			require.LessOrEqual(t, len(snapshot.views), usageReportMaxViews)
			require.Equal(t, (1+len(snapshot.views))*usageDataRecords(snapshot.data), entry.records)
			require.Equal(t, usageDataRecords(data), usageDataRecords(snapshot.data))
			views += len(snapshot.views)
		}
	}
	require.Equal(t, 3*usageReportMaxViews, views, "five callers see five different reports, and each snapshot keeps four")
	require.Equal(t, records, cache.records)
}

func TestUsageReportCacheSharesConcurrentLoads(t *testing.T) {
	t.Parallel()
	backend := &usageCountingStore{data: usageLoadData(10), release: make(chan struct{})}
	cache := newUsageReportCache()
	filter := store.UsageFilter{Namespaces: []string{"default"}, NamespaceUIDs: map[string]string{"default": "namespace-uid"},
		AsOf: time.Now().UTC(), MaxRecords: usageMaxRecords}
	snapshots := make([]*usageSnapshot, 10)
	var requests sync.WaitGroup
	for i := range snapshots {
		requests.Go(func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			snapshots[i], err = cache.snapshot(ctx, backend, filter)
			require.NoError(t, err)
		})
	}
	require.Eventually(t, func() bool { return backend.loads.Load() == 1 }, time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	close(backend.release)
	requests.Wait()
	require.EqualValues(t, 1, backend.loads.Load())
	for _, snapshot := range snapshots {
		require.Same(t, snapshots[0], snapshot)
	}
	other := filter
	other.NamespaceUIDs = map[string]string{"default": "replacement-uid"}
	replaced, err := cache.snapshot(t.Context(), backend, other)
	require.NoError(t, err)
	require.NotSame(t, snapshots[0], replaced)
	require.EqualValues(t, 2, backend.loads.Load())
}

func TestUsageReportCacheBoundsWhatItKeeps(t *testing.T) {
	t.Parallel()
	cache := newUsageReportCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	load := func(key, records int) {
		_, err := cache.do(t.Context(), usageSessionTasksKey{limit: key}, func(context.Context) (any, int, error) { return key, records, nil })
		require.NoError(t, err)
	}
	for key := range 2 * usageReportMaxEntries {
		load(key, 1)
	}
	require.Len(t, cache.entries, usageReportMaxEntries)
	require.Len(t, cache.order, usageReportMaxEntries)
	require.Equal(t, usageReportMaxEntries, cache.records)
	_, kept := cache.cached(usageSessionTasksKey{limit: 2*usageReportMaxEntries - 1})
	require.True(t, kept)
	_, kept = cache.cached(usageSessionTasksKey{limit: 0})
	require.False(t, kept)
	for key := range 7 {
		load(1000+key, usageMaxRecords)
	}
	require.Len(t, cache.entries, usageReportMaxRecords/usageMaxRecords)
	require.Equal(t, usageReportMaxRecords, cache.records)
	load(2000, usageReportMaxRecords+1)
	require.Empty(t, cache.entries)
	require.Zero(t, cache.records)
	load(3000, 1)
	now = now.Add(usageReportTTL)
	_, kept = cache.cached(usageSessionTasksKey{limit: 3000})
	require.False(t, kept)
	cache.sweep()
	require.Empty(t, cache.entries)
	for key := range 2 * usageReportMaxLive {
		require.Equal(t, now, cache.liveSnapshot(usageLiveKey{model: fmt.Sprint(key)}, now))
	}
	require.Len(t, cache.live, usageReportMaxLive)
	require.Equal(t, now, cache.liveSnapshot(usageLiveKey{model: "0"}, now.Add(time.Second)))
	now = now.Add(usageReportTTL)
	require.Equal(t, now, cache.liveSnapshot(usageLiveKey{model: "0"}, now))
	require.Len(t, cache.live, 1)
}

func usagePeopleData(works, people int) store.UsageData {
	data := usageLoadData(works)
	at := data.Works[0].StartedAt
	for i := range people {
		person := fmt.Sprint("p", i)
		tokens := int64(100 * (i + 1))
		data.Tasks = append(data.Tasks, store.UsageTask{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: person + "-turn",
			TaskName: "ahp-" + person + "-turn", SessionName: "ahp-" + person, Phase: "Succeeded", StartedAt: at, AHPTurn: true,
			Requester: &store.UsageRequester{Issuer: "https://issuer.example", Subject: person}})
		data.Observations = append(data.Observations, store.UsageObservation{Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: person + "-turn",
			SessionName: "ahp-" + person, ID: person + "-call", CounterID: person + "-call", Scope: store.UsageScopeCall, Source: store.UsageSourceProvider,
			InputTokens: &tokens, OutputTokens: new(int64(0)), Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at})
	}
	return data
}

func BenchmarkUsageAPIReport(b *testing.B) {
	for _, latency := range []time.Duration{0, 110 * time.Millisecond} {
		for _, cached := range []bool{false, true} {
			name := fmt.Sprintf("storage=%s/cached=%t", latency, cached)
			h := newUsageLoadHarness(&usageCountingStore{data: usagePeopleData(1595, 10), latency: latency})
			if !cached {
				h.handlers.usageReports = nil
			}
			var first usage.Report
			require.NoError(b, json.Unmarshal([]byte(h.get(b, usageHarnessOperator, "/usage?from=2000-01-01")), &first))
			pinned := "&asOf=" + first.Selection.AsOf.Format(time.RFC3339Nano)
			for _, request := range []struct{ name, path string }{
				{"page1", "/usage?from=2000-01-01"},
				{"page10", "/usage?from=2000-01-01&offset=225" + pinned},
				{"other", "/usage/other/unassociated?from=2000-01-01&offset=25" + pinned},
			} {
				b.Run(name+"/"+request.name, func(b *testing.B) {
					loads := h.backend.loads.Load()
					for b.Loop() {
						h.get(b, usageHarnessOperator, request.path)
					}
					b.ReportMetric(float64(h.backend.loads.Load()-loads)/float64(b.N), "loads/op")
				})
			}
			for _, people := range []bool{false, true} {
				b.Run(fmt.Sprintf("%s/10concurrent/people=%t", name, people), func(b *testing.B) {
					loads := h.backend.loads.Load()
					for b.Loop() {
						if cached {
							expireUsageReports(h.handlers)
						}
						var requests sync.WaitGroup
						for i := range 10 {
							caller := usageHarnessOperator
							if people {
								caller = fmt.Sprint("person:p", i)
							}
							requests.Go(func() { h.get(b, caller, "/usage?from=2000-01-01") })
						}
						requests.Wait()
					}
					b.ReportMetric(float64(h.backend.loads.Load()-loads)/float64(b.N), "loads/op")
				})
			}
		}
	}
}

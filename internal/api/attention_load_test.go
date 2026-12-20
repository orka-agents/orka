/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/storetest"
)

const (
	attentionLoadTasks       = 5000
	attentionLoadSlots       = 25
	attentionLoadCandidates  = attentionLoadTasks / attentionLoadSlots
	attentionLoadFailedSlots = 9
	attentionLoadListDelay   = 20 * time.Millisecond
	attentionLoadStoreDelay  = 2 * time.Millisecond
)

type attentionLoadTaskSource struct {
	sorted      []corev1alpha1.Task
	liveLists   atomic.Int64
	cachedLists atomic.Int64
	copiedLists atomic.Int64
	listDelay   atomic.Int64
}

func newAttentionLoadTaskSource(tasks []corev1alpha1.Task) *attentionLoadTaskSource {
	source := &attentionLoadTaskSource{sorted: slices.Clone(tasks)}
	slices.SortFunc(source.sorted, func(a, b corev1alpha1.Task) int { return strings.Compare(a.Name, b.Name) })
	return source
}

func attentionLoadCopies(tasks []corev1alpha1.Task) []corev1alpha1.Task {
	out := make([]corev1alpha1.Task, len(tasks))
	for i := range tasks {
		tasks[i].DeepCopyInto(&out[i])
	}
	return out
}

func (s *attentionLoadTaskSource) shuffled(seed uint64, shared bool) []corev1alpha1.Task {
	order := rand.New(rand.NewPCG(seed, seed)).Perm(len(s.sorted))
	out := make([]corev1alpha1.Task, len(s.sorted))
	for i, index := range order {
		if shared {
			out[i] = s.sorted[index]
			continue
		}
		s.sorted[index].DeepCopyInto(&out[i])
	}
	return out
}

type attentionLoadLiveReader struct {
	client.Reader
	source *attentionLoadTaskSource
}

func (r attentionLoadLiveReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	tasks, ok := list.(*corev1alpha1.TaskList)
	if !ok {
		return r.Reader.List(ctx, list, opts...)
	}
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	r.source.liveLists.Add(1)
	time.Sleep(time.Duration(r.source.listDelay.Load()))
	start := 0
	if options.Continue != "" {
		offset, err := strconv.Atoi(options.Continue)
		if err != nil {
			return err
		}
		start = offset
	}
	end := len(r.source.sorted)
	if options.Limit > 0 {
		end = min(start+int(options.Limit), end)
	}
	tasks.Items = attentionLoadCopies(r.source.sorted[start:end])
	tasks.Continue = ""
	if end < len(r.source.sorted) {
		tasks.Continue = strconv.Itoa(end)
	}
	return nil
}

type attentionLoadCachedClient struct {
	client.Client
	source *attentionLoadTaskSource
}

func (c attentionLoadCachedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	tasks, ok := list.(*corev1alpha1.TaskList)
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	if options.Continue != "" {
		return errors.New("continue list option is not supported by the cache")
	}
	shared := options.UnsafeDisableDeepCopy != nil && *options.UnsafeDisableDeepCopy
	if !shared {
		c.source.copiedLists.Add(1)
	}
	tasks.Items = c.source.shuffled(uint64(c.source.cachedLists.Add(1)), shared)
	tasks.Continue = cacheContinueUnsupported
	return nil
}

type attentionLoadGatewayEvents struct {
	memoryGatewayEvents
	delay atomic.Int64
}

func (s *attentionLoadGatewayEvents) ListGatewayEventsForTasks(ctx context.Context, keys []store.GatewayTaskKey) ([]store.GatewayEvent, error) {
	time.Sleep(time.Duration(s.delay.Load()))
	return s.memoryGatewayEvents.ListGatewayEventsForTasks(ctx, keys)
}

type attentionLoadEventStore struct {
	*storetest.FakeExecutionEventStore
	reads atomic.Int64
	delay atomic.Int64
}

func (s *attentionLoadEventStore) ListExecutionEvents(ctx context.Context, filter store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	s.reads.Add(1)
	time.Sleep(time.Duration(s.delay.Load()))
	return s.FakeExecutionEventStore.ListExecutionEvents(ctx, filter)
}

type attentionLoadFixture struct {
	tb      testing.TB
	h       *Handlers
	app     *fiber.App
	source  *attentionLoadTaskSource
	gateway *attentionLoadGatewayEvents
	events  *attentionLoadEventStore
	user    *UserInfo
	elapsed atomic.Int64
}

type attentionLoadCounts struct {
	liveLists, cachedLists, gatewayBatches, streamReads int64
}

func attentionLoadTask(index, failedSlots int, now time.Time) corev1alpha1.Task {
	name := fmt.Sprintf("task-%05d", index)
	switch slot := index % attentionLoadSlots; {
	case slot == 0:
		return *attentionWaitingTask(name)
	case slot <= failedSlots:
		task := attentionTask(name, string(corev1alpha1.TaskPhaseFailed))
		task.Status.CompletionTime = &metav1.Time{Time: now.Add(-time.Duration(index) * time.Second)}
		return *task
	default:
		return *attentionTask(name, string(corev1alpha1.TaskPhaseSucceeded))
	}
}

func newAttentionLoadFixture(tb testing.TB, failedSlots int) *attentionLoadFixture {
	tb.Helper()
	now := time.Now().UTC()
	tasks := make([]corev1alpha1.Task, 0, attentionLoadTasks)
	for i := range attentionLoadTasks {
		task := attentionLoadTask(i, failedSlots, now)
		task.ResourceVersion = strconv.Itoa(i + 1)
		task.Labels = map[string]string{"orka.ai/team": "load"}
		task.Spec.Prompt = "summarize the open incidents and propose the next action"
		task.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "orka", Operation: metav1.ManagedFieldsOperationUpdate}}
		tasks = append(tasks, task)
	}
	f := &attentionLoadFixture{
		tb:      tb,
		source:  newAttentionLoadTaskSource(tasks),
		gateway: &attentionLoadGatewayEvents{},
		events:  &attentionLoadEventStore{FakeExecutionEventStore: storetest.NewFakeExecutionEventStore()},
		user:    &UserInfo{Username: "alice", AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: "alice"},
	}
	for i := range tasks {
		if !attentionApprovalCandidate(&tasks[i]) {
			continue
		}
		content, err := json.Marshal(map[string]any{"approvalID": "approval-" + tasks[i].Name, "action": "write"})
		require.NoError(tb, err)
		_, err = f.events.AppendExecutionEvent(context.Background(), &store.ExecutionEvent{
			Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: tasks[i].Name, TaskName: tasks[i].Name,
			Type: events.ExecutionEventTypeApprovalRequested, Content: content,
		})
		require.NoError(tb, err)
	}
	scheme := runtime.NewScheme()
	require.NoError(tb, corev1alpha1.AddToScheme(scheme))
	require.NoError(tb, gatewayv1alpha1.AddToScheme(scheme))
	require.NoError(tb, corev1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	f.h = NewHandlers(HandlersConfig{
		Client:              attentionLoadCachedClient{Client: kube, source: f.source},
		APIReader:           attentionLoadLiveReader{Reader: kube, source: f.source},
		KubeClient:          kubefake.NewClientset(),
		ExecutionEventStore: f.events,
		GatewayEventStore:   f.gateway,
	})
	started := time.Now()
	f.h.attentionApprovalReads.now = func() time.Time { return started.Add(time.Duration(f.elapsed.Load())) }
	f.app = fiber.New()
	f.app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	f.app.Get("/api/v1/attention", f.h.ListAttention)
	f.app.Get("/api/v1/approvals", f.h.ListPendingApprovals)
	return f
}

func (f *attentionLoadFixture) expireApprovalReads() {
	f.elapsed.Add(int64(attentionApprovalReadTTL))
}

func (f *attentionLoadFixture) setLatency(list, storage time.Duration) {
	f.source.listDelay.Store(int64(list))
	f.gateway.delay.Store(int64(storage))
	f.events.delay.Store(int64(storage))
}

func (f *attentionLoadFixture) counts() attentionLoadCounts {
	return attentionLoadCounts{
		liveLists:      f.source.liveLists.Load(),
		cachedLists:    f.source.cachedLists.Load(),
		gatewayBatches: int64(f.gateway.batches.Load()),
		streamReads:    f.events.reads.Load(),
	}
}

func (c attentionLoadCounts) minus(other attentionLoadCounts) attentionLoadCounts {
	return attentionLoadCounts{
		liveLists:      c.liveLists - other.liveLists,
		cachedLists:    c.cachedLists - other.cachedLists,
		gatewayBatches: c.gatewayBatches - other.gatewayBatches,
		streamReads:    c.streamReads - other.streamReads,
	}
}

func (f *attentionLoadFixture) list(path string) AttentionResponse {
	f.tb.Helper()
	resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, path, nil), fiber.TestConfig{Timeout: time.Minute, FailOnTimeout: true})
	require.NoError(f.tb, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(f.tb, err)
	require.Equal(f.tb, http.StatusOK, resp.StatusCode, string(body))
	var response AttentionResponse
	require.NoError(f.tb, json.Unmarshal(body, &response))
	return response
}

func (f *attentionLoadFixture) walk() []AttentionItem {
	f.tb.Helper()
	var items []AttentionItem
	path := "/api/v1/attention?namespace=default&limit=200"
	for range 10 {
		page := f.list(path)
		items = append(items, page.Items...)
		if page.Metadata.Continue == "" {
			break
		}
		path = "/api/v1/attention?namespace=default&limit=200&continue=" + url.QueryEscape(page.Metadata.Continue)
	}
	return items
}

func (f *attentionLoadFixture) board() []AttentionItem {
	f.tb.Helper()
	return f.list("/api/v1/attention?namespace=default&board=true").Items
}

func reportAttentionLoad(b *testing.B, counts attentionLoadCounts) {
	b.Helper()
	b.ReportMetric(float64(counts.liveLists)/float64(b.N), "apiserver-lists/op")
	b.ReportMetric(float64(counts.cachedLists)/float64(b.N), "cache-lists/op")
	b.ReportMetric(float64(counts.gatewayBatches)/float64(b.N), "gateway-reads/op")
	b.ReportMetric(float64(counts.streamReads)/float64(b.N), "stream-reads/op")
}

func benchmarkAttentionLoad(b *testing.B, latency bool, refresh func(f *attentionLoadFixture) int) {
	f := newAttentionLoadFixture(b, attentionLoadFailedSlots)
	require.Equal(b, attentionLoadCandidates*(1+attentionLoadFailedSlots), refresh(f))
	if latency {
		f.setLatency(attentionLoadListDelay, attentionLoadStoreDelay)
	}
	before := f.counts()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		refresh(f)
	}
	b.StopTimer()
	reportAttentionLoad(b, f.counts().minus(before))
}

func BenchmarkAttentionBoardRefresh(b *testing.B) {
	refreshes := []struct {
		name    string
		refresh func(f *attentionLoadFixture) int
	}{
		{"walk", func(f *attentionLoadFixture) int {
			f.expireApprovalReads()
			return len(f.walk())
		}},
		{"board", func(f *attentionLoadFixture) int {
			f.expireApprovalReads()
			return len(f.board())
		}},
		{"board-within-ttl", func(f *attentionLoadFixture) int { return len(f.board()) }},
	}
	for _, latency := range []bool{false, true} {
		suffix := "/fakes"
		if latency {
			suffix = "/modelled-latency"
		}
		for _, refresh := range refreshes {
			b.Run(refresh.name+suffix, func(b *testing.B) { benchmarkAttentionLoad(b, latency, refresh.refresh) })
		}
	}
}

func TestAttentionBoardIsOneScanOfTheCachedTasks(t *testing.T) {
	t.Parallel()
	f := newAttentionLoadFixture(t, attentionLoadFailedSlots)
	measure := func(refresh func()) attentionLoadCounts {
		before := f.counts()
		refresh()
		return f.counts().minus(before)
	}
	var walked, board []AttentionItem

	walk := measure(func() { walked = f.walk() })
	require.Len(t, walked, attentionLoadCandidates*(1+attentionLoadFailedSlots))
	require.Equal(t, attentionLoadCounts{cachedLists: 10, gatewayBatches: 100, streamReads: attentionLoadCandidates}, walk,
		"a page walk lists from the cache and reads each approval stream once")

	f.expireApprovalReads()
	cold := measure(func() { board = f.board() })
	require.Equal(t, walked, board, "the board is the walk in one response")
	require.Equal(t, attentionLoadCounts{cachedLists: 1, gatewayBatches: 10, streamReads: attentionLoadCandidates}, cold)

	warm := measure(func() { board = f.board() })
	require.Equal(t, walked, board)
	require.Equal(t, attentionLoadCounts{cachedLists: 1, gatewayBatches: 10}, warm, "a refresh inside the window reads no approval stream")

	inbox := measure(func() {
		require.Len(t, f.list("/api/v1/approvals?namespace=default&limit=100").Items, 100)
	})
	require.Zero(t, inbox.streamReads, "the inbox shares the board's approval reads")
}

func TestAttentionBoardStopsAtItsLimit(t *testing.T) {
	t.Parallel()
	f := newAttentionLoadFixture(t, attentionLoadFailedSlots+1)
	total := attentionLoadCandidates * (2 + attentionLoadFailedSlots)
	board := f.list("/api/v1/attention?namespace=default&board=true")
	require.Len(t, board.Items, attentionBoardLimit)
	require.Equal(t, total, board.Total)
	require.NotEmpty(t, board.Metadata.Continue, "a board past its limit says more items exist")

	rest := f.list("/api/v1/attention?namespace=default&board=true&continue=" + url.QueryEscape(board.Metadata.Continue))
	require.Len(t, rest.Items, total-attentionBoardLimit)
	require.Empty(t, rest.Metadata.Continue)
	seen := map[string]bool{}
	for _, item := range append(board.Items, rest.Items...) {
		require.False(t, seen[item.ID], "%s is returned once", item.ID)
		seen[item.ID] = true
	}

	require.Len(t, f.list("/api/v1/attention?namespace=default&board=false").Items, attentionDefaultLimit)
	for _, path := range []string{
		"/api/v1/attention?namespace=default&board=yes",
		"/api/v1/attention?namespace=default&board=true&limit=10",
		"/api/v1/approvals?namespace=default&board=true",
	} {
		resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, path)
		require.NoError(t, resp.Body.Close())
	}
}

func TestAttentionScanOrderIgnoresTheCachedListOrder(t *testing.T) {
	t.Parallel()
	f := newAttentionLoadFixture(t, attentionLoadFailedSlots)
	f.h.attentionBounds = attentionBounds{TaskScan: 1000, ApprovalCandidates: 10}
	first := f.list("/api/v1/attention?namespace=default&board=true")
	require.Equal(t, []string{attentionIncompleteApprovalCandidateLimit, attentionIncompleteTaskScanLimit}, first.IncompleteReasons)
	require.Len(t, first.Items, 10+1000/attentionLoadSlots*attentionLoadFailedSlots)
	for i, item := range first.Items {
		require.Less(t, item.Task.Name, "task-01000", "only the first Tasks by name are scanned")
		if item.Kind == AttentionKindApproval {
			require.Equal(t, fmt.Sprintf("task-%05d", i*attentionLoadSlots), item.Task.Name, "the first candidates by name are read")
		}
	}
	for range 3 {
		require.Equal(t, first.Items, f.list("/api/v1/attention?namespace=default&board=true").Items,
			"a differently ordered cache read returns the same items")
	}
	require.Zero(t, f.source.liveLists.Load(), "the scan does not list Tasks from the apiserver")

	f.h.attentionBounds = attentionBounds{TaskScan: attentionLoadTasks}
	require.False(t, f.list("/api/v1/attention?namespace=default&board=true").Incomplete, "a namespace exactly at the scan limit is complete")
	f.h.attentionBounds = attentionBounds{TaskScan: attentionLoadTasks - 1}
	require.Equal(t, []string{attentionIncompleteTaskScanLimit}, f.list("/api/v1/attention?namespace=default&board=true").IncompleteReasons)
}

func TestAttentionLeavesTheCachedTasksUntouched(t *testing.T) {
	t.Parallel()
	f := newAttentionLoadFixture(t, attentionLoadFailedSlots)
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	f.h.contextTokenAuthorization = authz
	f.h.attentionBounds = attentionBounds{TaskScan: attentionLoadTasks / 2}
	pristine := attentionLoadCopies(f.source.sorted)
	users := []*UserInfo{
		f.user,
		{AuthType: AuthTypeContextToken, Issuer: "https://tts.example", Subject: "agent", ContextToken: &ContextToken{
			Scopes:             []string{ContextTokenScopeTaskList, ContextTokenScopeTaskGet, defaultTaskUpdateScope},
			TransactionContext: map[string]any{"namespace": "default"},
		}},
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		user, _ := strconv.Atoi(c.Get("X-Test-User"))
		c.Locals(UserInfoContextKey, users[user])
		return c.Next()
	})
	app.Get("/api/v1/attention", f.h.ListAttention)
	app.Get("/api/v1/approvals", f.h.ListPendingApprovals)
	scanned := attentionLoadTasks / 2 / attentionLoadSlots
	ask := func(user int, path string, want int) error {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Test-User", strconv.Itoa(user))
		resp, err := app.Test(request, fiber.TestConfig{Timeout: time.Minute, FailOnTimeout: true})
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		var response AttentionResponse
		if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK || len(response.Items) != want {
			return fmt.Errorf("%s as user %d: status %d with %d items, want %d", path, user, resp.StatusCode, len(response.Items), want)
		}
		return nil
	}
	require.NoError(t, ask(0, "/api/v1/attention?namespace=default&board=true", scanned*(1+attentionLoadFailedSlots)))

	failures := make(chan error, 2*len(users)*4)
	var wg sync.WaitGroup
	for range 4 {
		for user := range users {
			wg.Go(func() {
				failures <- ask(user, "/api/v1/attention?namespace=default&board=true", scanned*(1+attentionLoadFailedSlots))
				failures <- ask(user, "/api/v1/approvals?namespace=default&limit=200", scanned)
			})
		}
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		require.NoError(t, failure)
	}
	require.Zero(t, f.source.copiedLists.Load(), "the scan copies only the Tasks it keeps")
	require.Equal(t, pristine, f.source.sorted, "Tasks shared by the cache are never changed")
}

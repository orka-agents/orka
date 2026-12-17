/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	klabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	kubestore "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const (
	pickupLoadTasksEnv      = "ORKA_PICKUP_LOAD_TASKS"
	pickupLoadLatencyEnv    = "ORKA_PICKUP_LOAD_API_LATENCY"
	pickupLoadReportEnv     = "ORKA_PICKUP_LOAD_REPORT_ONLY"
	pickupLoadDefaultQueued = 200
	pickupLoadBusyPool      = "busy-pool"
	pickupLoadBusyPoolUID   = "busy-pool-uid"
)

type pickupLoadCounts struct {
	liveTaskGets      atomic.Int64
	liveNamespaceGets atomic.Int64
	liveOtherGets     atomic.Int64
	liveLists         atomic.Int64
	cachedGets        atomic.Int64
	cachedLists       atomic.Int64
	writes            atomic.Int64
	promptAttemptGets atomic.Int64
	snapshotGets      atomic.Int64
	eventLists        atomic.Int64
	apiLatency        time.Duration
}

func newPickupLoadCounts(t *testing.T) *pickupLoadCounts {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(pickupLoadLatencyEnv))
	if value == "" {
		return &pickupLoadCounts{}
	}
	latency, err := time.ParseDuration(value)
	if err != nil || latency < 0 {
		t.Fatalf("%s=%q, want a duration", pickupLoadLatencyEnv, value)
	}
	return &pickupLoadCounts{apiLatency: latency}
}

func (c *pickupLoadCounts) count(calls *atomic.Int64) {
	calls.Add(1)
	if c.apiLatency > 0 {
		time.Sleep(c.apiLatency)
	}
}

func pickupLoadReportOnly() bool {
	report, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(pickupLoadReportEnv)))
	return err == nil && report
}

func TestPickupLoadReportOnly(t *testing.T) {
	for _, tc := range []struct {
		value   string
		enabled bool
	}{
		{"", false}, {"false", false}, {"0", false}, {"invalid", false}, {"true", true}, {"1", true},
	} {
		t.Setenv(pickupLoadReportEnv, tc.value)
		if got := pickupLoadReportOnly(); got != tc.enabled {
			t.Fatalf("report only for %q = %t, want %t", tc.value, got, tc.enabled)
		}
	}
}

type pickupLoadSnapshot struct {
	liveTaskGets      int64
	liveNamespaceGets int64
	liveOtherGets     int64
	liveLists         int64
	cachedGets        int64
	cachedLists       int64
	writes            int64
	promptAttemptGets int64
	snapshotGets      int64
	eventLists        int64
}

func (c *pickupLoadCounts) snapshot() pickupLoadSnapshot {
	return pickupLoadSnapshot{
		liveTaskGets: c.liveTaskGets.Load(), liveNamespaceGets: c.liveNamespaceGets.Load(),
		liveOtherGets: c.liveOtherGets.Load(), liveLists: c.liveLists.Load(),
		cachedGets: c.cachedGets.Load(), cachedLists: c.cachedLists.Load(), writes: c.writes.Load(),
		promptAttemptGets: c.promptAttemptGets.Load(), snapshotGets: c.snapshotGets.Load(), eventLists: c.eventLists.Load(),
	}
}

func (s pickupLoadSnapshot) since(before pickupLoadSnapshot) pickupLoadSnapshot {
	return pickupLoadSnapshot{
		liveTaskGets: s.liveTaskGets - before.liveTaskGets, liveNamespaceGets: s.liveNamespaceGets - before.liveNamespaceGets,
		liveOtherGets: s.liveOtherGets - before.liveOtherGets, liveLists: s.liveLists - before.liveLists,
		cachedGets: s.cachedGets - before.cachedGets, cachedLists: s.cachedLists - before.cachedLists, writes: s.writes - before.writes,
		promptAttemptGets: s.promptAttemptGets - before.promptAttemptGets, snapshotGets: s.snapshotGets - before.snapshotGets,
		eventLists: s.eventLists - before.eventLists,
	}
}

func (s pickupLoadSnapshot) liveReads() int64 {
	return s.liveTaskGets + s.liveNamespaceGets + s.liveOtherGets + s.liveLists
}

func (s pickupLoadSnapshot) String() string {
	return fmt.Sprintf(
		"liveReads=%d (taskGets=%d namespaceGets=%d otherGets=%d lists=%d) writes=%d promptAttemptGets=%d snapshotGets=%d eventLists=%d cachedGets=%d cachedLists=%d",
		s.liveReads(), s.liveTaskGets, s.liveNamespaceGets, s.liveOtherGets, s.liveLists, s.writes,
		s.promptAttemptGets, s.snapshotGets, s.eventLists, s.cachedGets, s.cachedLists,
	)
}

type pickupLiveReader struct {
	client.Reader
	counts *pickupLoadCounts
}

func (r *pickupLiveReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	switch object.(type) {
	case *corev1alpha1.Task:
		r.counts.count(&r.counts.liveTaskGets)
	case *corev1.Namespace:
		r.counts.count(&r.counts.liveNamespaceGets)
	default:
		r.counts.count(&r.counts.liveOtherGets)
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func (r *pickupLiveReader) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	r.counts.count(&r.counts.liveLists)
	return r.Reader.List(ctx, list, options...)
}

type pickupCachedClient struct {
	client.Client
	counts     *pickupLoadCounts
	onReserved func(*corev1alpha1.Task)
	shared     *pickupSharedLists
}

type pickupSharedLists struct {
	mu     sync.Mutex
	handed []pickupSharedList
}

type pickupSharedList struct {
	informer *corev1alpha1.TaskList
	pristine *corev1alpha1.TaskList
}

func (s *pickupSharedLists) list(ctx context.Context, reader client.Reader, out client.ObjectList, options ...client.ListOption) error {
	applied := (&client.ListOptions{}).ApplyOptions(options)
	if applied.UnsafeDisableDeepCopy == nil || !*applied.UnsafeDisableDeepCopy {
		return reader.List(ctx, out, options...)
	}
	tasks, ok := out.(*corev1alpha1.TaskList)
	if !ok {
		return fmt.Errorf("%T was listed without copies; only the dispatch scan's Task list may be", out)
	}
	informer := &corev1alpha1.TaskList{}
	if err := reader.List(ctx, informer, options...); err != nil {
		return err
	}
	s.mu.Lock()
	s.handed = append(s.handed, pickupSharedList{informer: informer, pristine: informer.DeepCopy()})
	s.mu.Unlock()
	tasks.ListMeta = informer.ListMeta
	tasks.Items = append(tasks.Items[:0], informer.Items...)
	return nil
}

func (s *pickupSharedLists) requireUntouched(t *testing.T) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, handed := range s.handed {
		if !apiequality.Semantic.DeepEqual(handed.informer, handed.pristine) {
			t.Fatal("dispatch scan changed Tasks it shares with the informer cache")
		}
	}
	return len(s.handed)
}

func (c *pickupCachedClient) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	c.counts.cachedGets.Add(1)
	return c.Client.Get(ctx, key, object, options...)
}

func (c *pickupCachedClient) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	c.counts.cachedLists.Add(1)
	if c.shared != nil {
		return c.shared.list(ctx, c.Client, list, options...)
	}
	return c.Client.List(ctx, list, options...)
}

func (c *pickupCachedClient) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	c.counts.count(&c.counts.writes)
	return c.Client.Create(ctx, object, options...)
}

func (c *pickupCachedClient) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	c.counts.count(&c.counts.writes)
	return c.Client.Update(ctx, object, options...)
}

func (c *pickupCachedClient) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.PatchOption) error {
	c.counts.count(&c.counts.writes)
	return c.Client.Patch(ctx, object, patch, options...)
}

func (c *pickupCachedClient) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	c.counts.count(&c.counts.writes)
	return c.Client.Delete(ctx, object, options...)
}

func (c *pickupCachedClient) Status() client.SubResourceWriter {
	return &pickupStatusWriter{SubResourceWriter: c.Client.Status(), parent: c}
}

type pickupStatusWriter struct {
	client.SubResourceWriter
	parent *pickupCachedClient
}

func (w *pickupStatusWriter) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	w.parent.counts.count(&w.parent.counts.writes)
	return w.SubResourceWriter.Update(ctx, object, options...)
}

func (w *pickupStatusWriter) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
	w.parent.counts.count(&w.parent.counts.writes)
	err := w.SubResourceWriter.Patch(ctx, object, patch, options...)
	if task, ok := object.(*corev1alpha1.Task); ok && err == nil && w.parent.onReserved != nil &&
		task.Status.Execution != nil && task.Status.Execution.State == corev1alpha1.TaskExecutionStateReserved {
		w.parent.onReserved(task)
	}
	return err
}

type pickupCountingStore struct {
	*sealedControlTestStore
	counts *pickupLoadCounts
}

func (s *pickupCountingStore) GetPromptAttempt(ctx context.Context, id string) (*store.PromptAttempt, error) {
	s.counts.count(&s.counts.promptAttemptGets)
	return s.sealedControlTestStore.GetPromptAttempt(ctx, id)
}

func (s *pickupCountingStore) GetAgentExecutionSnapshot(ctx context.Context, key store.AgentExecutionSnapshotKey) (*store.AgentExecutionSnapshot, error) {
	s.counts.count(&s.counts.snapshotGets)
	return s.sealedControlTestStore.GetAgentExecutionSnapshot(ctx, key)
}

func (s *pickupCountingStore) ListExecutionEvents(ctx context.Context, filter store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	s.counts.count(&s.counts.eventLists)
	return s.sealedControlTestStore.ListExecutionEvents(ctx, filter)
}

func pickupLoadQueuedTasks(t *testing.T) int {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(pickupLoadTasksEnv))
	if value == "" {
		return pickupLoadDefaultQueued
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 {
		t.Fatalf("%s=%q, want a positive integer", pickupLoadTasksEnv, value)
	}
	return parsed
}

type pickupLoadFixture struct {
	dispatcher *ACPDispatcher
	cached     *pickupCachedClient
	kube       client.Client
	counts     *pickupLoadCounts
	newTask    *corev1alpha1.Task
	newPool    types.NamespacedName
	queued     int
	running    int
	freeSlots  int

	reservedOnce sync.Once
	reservedAt   time.Time
	reservedAtN  pickupLoadSnapshot
}

func pickupLoadBulkTask(name string, state corev1alpha1.TaskExecutionState, phase corev1alpha1.TaskPhase, queuedAt time.Time) *corev1alpha1.Task {
	uid := name + "-uid"
	task := runtimePoolReservationTestTask(name, uid, pickupLoadBusyPoolUID)
	task.Labels = map[string]string{acpRuntimeTaskPoolLabel: pickupLoadBusyPool}
	task.Annotations = map[string]string{acpRuntimeQueuedAtAnnotation: queuedAt.Format(time.RFC3339Nano)}
	task.CreationTimestamp = metav1.NewTime(queuedAt)
	task.Status.Phase = phase
	task.Status.Attempts = 1
	task.Status.AgentExecutionBinding = testACPExecuteBindingForDispatcher()
	task.Status.Execution.State = state
	task.Status.Execution.RuntimePoolName = pickupLoadBusyPool
	return task
}

//nolint:gocyclo // The fixture builds one coherent loaded control plane.
func newPickupLoadFixture(t *testing.T, ctx context.Context, queued, running, freeSlots int) *pickupLoadFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	const newTaskName = "new-task"
	newTaskUID := types.UID("99999999-9999-9999-9999-999999999999")
	promptID := "prompt-" + string(newTaskUID) + "-1"
	newTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: newTaskName, UID: newTaskUID, CreationTimestamp: metav1.NewTime(now),
			Labels:      map[string]string{acpRuntimeTaskPoolLabel: "pool"},
			Annotations: map[string]string{acpRuntimeQueuedAtAnnotation: now.Format(time.RFC3339Nano)},
		},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "review the slice", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			AgentRef: &corev1alpha1.AgentReference{Name: "agent"},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
			RequestDigest: testControlDigestForDispatcher(newTaskName + "-request"), ControllerEpoch: 1,
		}},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("agent-uid"), Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
	image := "docker.io/example/acp@sha256:" + strings.Repeat("a", 64)
	images := ACPRuntimeImages{Codex: image, Claude: image}
	plan := frozenACPDispatcherPlanForTest(t, newTask, agent, images)
	newTask.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
	newTask.Status.Execution.RuntimePoolName = plan.PoolName
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	newPool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: plan.PoolName, UID: types.UID("pool-uid"), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			RuntimeNamespace: "orka-runtimes", Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Image: plan.Image, Profile: RuntimePoolProfileFromPlan(plan),
			}, DesiredReplicas: 1,
			Capacity: &corev1alpha1.RuntimePoolCapacitySpec{MaxResidentSessions: 1, MaxRunningPrompts: 1},
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle: corev1alpha1.RuntimePoolLifecycleServing,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				PodNamespace: "orka-runtimes", PodName: "runtime-pod", PodAddress: parsed.Host,
				PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1,
				ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(plan.Digest),
				ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
			},
		},
	}
	pickupLoadSetPoolLoad(newPool, 1)
	busyPool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: pickupLoadBusyPool, UID: types.UID(pickupLoadBusyPoolUID), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			DesiredReplicas: 1, Capacity: &corev1alpha1.RuntimePoolCapacitySpec{MaxResidentSessions: 1, MaxRunningPrompts: 1},
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "busy-pod.boot-id", ControllerEpoch: 1},
		},
	}
	pickupLoadSetPoolLoad(busyPool, 1)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "pool-auth-e1", Labels: map[string]string{
			runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(newPool.UID),
		}},
		Data: map[string][]byte{runtimePoolControllerTokenKey: []byte(strings.Repeat("t", 32)), runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32))},
	}
	objects := make([]client.Object, 0, 6+queued+running)
	objects = append(objects,
		newTask, newPool, busyPool, secret, agent,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "default-namespace-uid"}},
	)
	bulk := make([]*corev1alpha1.Task, 0, queued+running)
	for i := range queued {
		bulk = append(bulk, pickupLoadBulkTask(
			fmt.Sprintf("queued-%05d", i), corev1alpha1.TaskExecutionStateQueued, corev1alpha1.TaskPhasePending,
			now.Add(-time.Minute).Add(time.Duration(i)*time.Millisecond),
		))
	}
	for i := range running {
		bulk = append(bulk, pickupLoadBulkTask(
			fmt.Sprintf("running-%05d", i), corev1alpha1.TaskExecutionStateRunning, corev1alpha1.TaskPhaseRunning,
			now.Add(-2*time.Minute),
		))
	}
	for _, task := range bulk {
		objects = append(objects, task)
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "pickup-load.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	reader := pickupControlReader{Reader: controlStore.kube, cluster: controlStore.controlTestCluster}
	if err := kubestore.WithAPIReader(reader)(controlStore.kubeControlStore); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(objects...).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-pickup-load")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	t.Cleanup(func() {
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Error(err)
		}
	})
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newTask = prepareBoundACPDispatcherTaskForTest(t, ctx, kube, scheme, controlStore, newTask, agent, images)
	createAttempt := func(task *corev1alpha1.Task) {
		key := store.PromptAttemptKey{
			Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
		}
		attemptID, err := key.CanonicalID()
		if err != nil {
			t.Fatal(err)
		}
		attempt := &store.PromptAttempt{
			ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
			ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
		}
		if binding := task.Status.AgentExecutionBinding; binding != nil {
			attempt.BindingDigest, attempt.SnapshotDigest = binding.BindingDigest, binding.Snapshot.Digest
		}
		if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(attempt), fence); err != nil {
			t.Fatal(err)
		}
	}
	createAttempt(newTask)
	for _, task := range bulk {
		createAttempt(task)
	}
	counts := newPickupLoadCounts(t)
	counting := &pickupCountingStore{sealedControlTestStore: controlStore, counts: counts}
	fixture := &pickupLoadFixture{
		kube: kube, counts: counts, newTask: newTask, queued: queued, running: running, freeSlots: freeSlots,
		newPool: types.NamespacedName{Namespace: newPool.Namespace, Name: newPool.Name},
	}
	cached := &pickupCachedClient{Client: kube, counts: counts, onReserved: func(task *corev1alpha1.Task) {
		if task.UID != newTaskUID {
			return
		}
		fixture.reservedOnce.Do(func() {
			fixture.reservedAt = time.Now()
			fixture.reservedAtN = counts.snapshot()
		})
	}}
	dispatcher := &ACPDispatcher{
		Client: cached, APIReader: &pickupLiveReader{Reader: kube, counts: counts},
		Store: counting, ResultStore: counting, Snapshots: counting, Epochs: epochs,
		ReservationTTL: time.Minute, IdlePoolTTL: time.Hour,
		active: make(map[types.UID]struct{}), sem: make(chan struct{}, running+freeSlots),
	}
	for _, task := range bulk {
		if task.Status.Execution.State == corev1alpha1.TaskExecutionStateRunning {
			dispatcher.active[task.UID] = struct{}{}
			dispatcher.sem <- struct{}{}
		}
	}
	fixture.dispatcher, fixture.cached = dispatcher, cached
	return fixture
}

func (f *pickupLoadFixture) scan(t *testing.T, ctx context.Context) (pickupLoadSnapshot, time.Duration) {
	t.Helper()
	before := f.counts.snapshot()
	started := time.Now()
	if err := f.dispatcher.dispatchScan(ctx, false); err != nil {
		t.Fatal(err)
	}
	return f.counts.snapshot().since(before), time.Since(started)
}

func (f *pickupLoadFixture) settle(t *testing.T, ctx context.Context) {
	t.Helper()
	for range f.queued + 3 {
		cost, elapsed := f.scan(t, ctx)
		t.Logf("WARMUP queued=%d reads=%d attempts=%d elapsed=%v", f.queued, cost.liveReads(), cost.promptAttemptGets, elapsed)
		quiet := cost.liveReads() == 0 && cost.writes == 0 && cost.promptAttemptGets == 0
		if quiet || (pickupLoadReportOnly() && cost.liveReads() >= int64(f.queued)) {
			return
		}
	}
	t.Fatal("dispatch scans never settled")
}

func pickupLoadSetPoolLoad(pool *corev1alpha1.RuntimePool, running int32) {
	pool.Status.Capacity.MaxResidentSessions, pool.Status.Capacity.MaxRunningPrompts = 1, 1
	pool.Status.Capacity.ResidentSessions, pool.Status.Capacity.RunningPrompts = running, running
	condition := metav1.Condition{
		Type: corev1alpha1.RuntimePoolConditionAdmissionReady, Status: metav1.ConditionTrue, Reason: "Serving",
		LastTransitionTime: metav1.Now(),
	}
	pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAccepting
	if runtimePoolAtCapacity(pool.Status.Capacity) {
		pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
		condition.Status, condition.Reason = metav1.ConditionFalse, corev1alpha1.RuntimePoolReasonAtCapacity
	}
	pool.Status.Conditions = []metav1.Condition{condition}
}

func (f *pickupLoadFixture) freeNewPool(t *testing.T, ctx context.Context) {
	t.Helper()
	pool := &corev1alpha1.RuntimePool{}
	if err := f.kube.Get(ctx, f.newPool, pool); err != nil {
		t.Fatal(err)
	}
	pickupLoadSetPoolLoad(pool, 0)
	if err := f.kube.Status().Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

func (f *pickupLoadFixture) newTaskState(t *testing.T, ctx context.Context) corev1alpha1.TaskExecutionState {
	t.Helper()
	current := &corev1alpha1.Task{}
	if err := f.kube.Get(ctx, client.ObjectKeyFromObject(f.newTask), current); err != nil {
		t.Fatal(err)
	}
	return current.Status.Execution.State
}

func (f *pickupLoadFixture) waitForIdleWorkers(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for len(f.dispatcher.sem) > f.running {
		if time.Now().After(deadline) {
			t.Fatalf("dispatch workers still hold %d slots, want %d", len(f.dispatcher.sem), f.running)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestACPPickupLoadDispatchScan(t *testing.T) {
	queued := pickupLoadQueuedTasks(t)
	running := queued / 4
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	t.Run("worker slots saturated", func(t *testing.T) {
		fixture := newPickupLoadFixture(t, ctx, queued, running, 0)
		fixture.settle(t, ctx)
		steady, elapsed := fixture.scan(t, ctx)
		t.Logf("PICKUP dispatchScan saturated queued=%d running=%d: %s wall=%s", queued, running, steady, elapsed)
		if state := fixture.newTaskState(t, ctx); state != corev1alpha1.TaskExecutionStateQueued {
			t.Fatalf("new task state = %s, want Queued while every worker slot is held", state)
		}
		if !pickupLoadReportOnly() && (steady.liveReads() != 0 || steady.writes != 0 || steady.promptAttemptGets != 0) {
			t.Fatalf("scan with no free worker slot did per-Task API work: %s", steady)
		}
	})

	t.Run("pool backpressure then pickup", func(t *testing.T) {
		fixture := newPickupLoadFixture(t, ctx, queued, running, 4)
		fixture.settle(t, ctx)
		steady, elapsed := fixture.scan(t, ctx)
		t.Logf("PICKUP dispatchScan poolBackpressure queued=%d running=%d freeSlots=4: %s wall=%s", queued, running, steady, elapsed)
		if state := fixture.newTaskState(t, ctx); state != corev1alpha1.TaskExecutionStateQueued {
			t.Fatalf("new task state = %s, want Queued while its RuntimePool is full", state)
		}
		if !pickupLoadReportOnly() && (steady.liveReads() != 0 || steady.writes != 0 || steady.promptAttemptGets != 0 || steady.cachedGets > 8) {
			t.Fatalf("scan over Tasks waiting on full RuntimePools did per-Task API work: %s", steady)
		}

		fixture.freeNewPool(t, ctx)
		scanCtx, cancelScan := context.WithCancel(ctx)
		before := fixture.counts.snapshot()
		started := time.Now()
		if err := fixture.dispatcher.dispatchScan(scanCtx, false); err != nil {
			cancelScan()
			t.Fatal(err)
		}
		cancelScan()
		fixture.waitForIdleWorkers(t)
		if fixture.reservedAt.IsZero() {
			t.Fatalf("new task was not reserved by the scan after its RuntimePool freed a slot; state=%s", fixture.newTaskState(t, ctx))
		}
		pickup := fixture.reservedAtN.since(before)
		t.Logf("PICKUP newTaskReservation queued=%d running=%d freeSlots=4: %s wall=%s",
			queued, running, pickup, fixture.reservedAt.Sub(started))
		if !pickupLoadReportOnly() && (pickup.liveReads() > 8 || pickup.writes > 4 || pickup.promptAttemptGets > 4) {
			t.Fatalf("reserving one Task behind %d waiting Tasks scaled with the queue: %s", queued, pickup)
		}
	})

	t.Run("informer objects stay untouched", func(t *testing.T) {
		fixture := newPickupLoadFixture(t, ctx, 8, 2, 4)
		fixture.cached.shared = &pickupSharedLists{}
		cancelled := &corev1alpha1.Task{}
		cancelledKey := types.NamespacedName{Namespace: "default", Name: "queued-00003"}
		if err := fixture.kube.Get(ctx, cancelledKey, cancelled); err != nil {
			t.Fatal(err)
		}
		cancelled.Annotations[labels.AnnotationCancelRequested] = "stop"
		if err := fixture.kube.Update(ctx, cancelled); err != nil {
			t.Fatal(err)
		}
		fixture.scan(t, ctx)
		fixture.scan(t, ctx)
		fixture.freeNewPool(t, ctx)
		scanCtx, cancelScan := context.WithCancel(ctx)
		err := fixture.dispatcher.dispatchScan(scanCtx, true)
		cancelScan()
		if err != nil {
			t.Fatal(err)
		}
		fixture.waitForIdleWorkers(t)
		if taskLists := fixture.cached.shared.requireUntouched(t); taskLists != 3 {
			t.Fatalf("dispatch scans read %d shared Task lists, want one per scan", taskLists)
		}
		if err := fixture.kube.Get(ctx, cancelledKey, cancelled); err != nil {
			t.Fatal(err)
		}
		if cancelled.Status.Execution.State != corev1alpha1.TaskExecutionStateCancelled {
			t.Fatalf("cancel-requested queued Task state = %s, want Cancelled", cancelled.Status.Execution.State)
		}
		if fixture.reservedAt.IsZero() {
			t.Fatalf("new task was not reserved from shared informer objects; state=%s", fixture.newTaskState(t, ctx))
		}
	})
}

func TestACPPickupLoadTaskReconcilePasses(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task", UID: types.UID("11111111-1111-1111-1111-111111111111"), Generation: 2},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "implement", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			Workspace: &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead, GitRepo: "https://github.com/orka-agents/orka.git"},
		},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("22222222-2222-2222-2222-222222222222"), Generation: 3},
		Spec: corev1alpha1.AgentSpec{Model: &corev1alpha1.ModelConfig{Name: acpTestModel}, Runtime: &corev1alpha1.AgentCLIRuntime{
			Type:            corev1alpha1.AgentRuntimeCodex,
			ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
		}},
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	counts := newPickupLoadCounts(t)
	controlStore := &pickupCountingStore{sealedControlTestStore: sealedControlStore(t, sqlite.NewStore(db, "test")), counts: counts}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).WithObjects(task).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	defer func() {
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := epochs.CurrentFence(ctx); err != nil {
		t.Fatal(err)
	}
	reconciler := &TaskReconciler{
		Client: &pickupCachedClient{Client: kube, counts: counts}, APIReader: &pickupLiveReader{Reader: kube, counts: counts},
		Scheme: scheme, Recorder: record.NewFakeRecorder(64),
		DurableControlStore: controlStore, AgentExecutionSnapshots: controlStore, ExecutionEventStore: controlStore,
		ControllerEpochManager: epochs, ACPRuntimeNamespace: acpTestRuntimeNamespace,
		ACPRuntimeImages: ACPRuntimeImages{Codex: "docker.io/example/codex@sha256:" + strings.Repeat("a", 64)},
	}
	bound := bindACPQueueTaskForTest(t, ctx, reconciler, task, agent)
	firstPass := withValidatedAgentExecutionSnapshotPass(ctx)
	if err := reconciler.verifyBoundExecution(firstPass, bound, bound.Status.AgentExecutionBinding); err != nil {
		t.Fatal(err)
	}
	verified := counts.snapshot()
	if _, err := reconciler.queueACPRuntimeTask(firstPass, bound, agent); err != nil {
		t.Fatal(err)
	}
	if queueing := counts.snapshot().since(verified); queueing.liveTaskGets < 1 || queueing.liveNamespaceGets < 1 {
		t.Fatalf("queueing pass: %s, want the execution verified live again before its attempt is created", queueing)
	}
	current := func() *corev1alpha1.Task {
		latest := &corev1alpha1.Task{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(task), latest); err != nil {
			t.Fatal(err)
		}
		return latest
	}
	queued := current()
	if queued.Status.Execution == nil || queued.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued {
		t.Fatalf("task execution = %#v, want Queued", queued.Status.Execution)
	}
	pool := &corev1alpha1.RuntimePool{}
	poolKey := types.NamespacedName{Namespace: queued.Namespace, Name: queued.Status.Execution.RuntimePoolName}
	if err := kube.Get(ctx, poolKey, pool); err != nil {
		t.Fatal(err)
	}
	pool.Generation = 1
	if err := kube.Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)}
	steadyPass := func(label string, recheck time.Duration) pickupLoadSnapshot {
		if _, err := reconciler.Reconcile(ctx, request); err != nil {
			t.Fatal(err)
		}
		before := counts.snapshot()
		result, err := reconciler.Reconcile(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		pass := counts.snapshot().since(before)
		t.Logf("PICKUP %s requeueAfter=%s: %s", label, result.RequeueAfter, pass)
		if !pickupLoadReportOnly() && (result.RequeueAfter != recheck || result.Priority == nil || *result.Priority != handler.LowPriority) {
			t.Fatalf("%s result = %#v, want a low priority recheck after %s", label, result, recheck)
		}
		return pass
	}
	queuedPass := steadyPass("queuedTaskReconcilePass", 30*time.Second)
	if state := current().Status.Execution.State; state != corev1alpha1.TaskExecutionStateQueued {
		t.Fatalf("task execution state after queued passes = %s, want Queued", state)
	}
	if !pickupLoadReportOnly() && (queuedPass.liveTaskGets != 2 || queuedPass.liveNamespaceGets != 2 ||
		queuedPass.promptAttemptGets != 1 || queuedPass.snapshotGets != 1) {
		t.Fatalf("queued pass: %s, want usage and one bound execution verification to read the Task and Namespace live", queuedPass)
	}

	running := current()
	running.Status.Phase = corev1alpha1.TaskPhaseRunning
	running.Status.Execution.State = corev1alpha1.TaskExecutionStateRunning
	if err := kube.Status().Update(ctx, running); err != nil {
		t.Fatal(err)
	}
	if runningPass := steadyPass("runningTaskReconcilePass", time.Second); runningPass.writes != 0 {
		t.Fatalf("steady running pass wrote to the API: %s", runningPass)
	}
}

func TestACPPickupLoadCancellationWatch(t *testing.T) {
	if testing.Short() {
		t.Skip("observes the cancellation watch for several seconds")
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	newWatch := func(t *testing.T) (*ACPDispatcher, client.Client, *corev1alpha1.Task, *pickupLoadCounts) {
		t.Helper()
		task := pickupLoadBulkTask("watched", corev1alpha1.TaskExecutionStateRunning, corev1alpha1.TaskPhaseRunning, time.Now().UTC())
		kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
		db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		counts := newPickupLoadCounts(t)
		dispatcher := &ACPDispatcher{
			Client: &pickupCachedClient{Client: kube, counts: counts}, APIReader: &pickupLiveReader{Reader: kube, counts: counts},
			Store: sealedControlStore(t, sqlite.NewStore(db, "test")),
		}
		return dispatcher, kube, task, counts
	}

	t.Run("steady running Task", func(t *testing.T) {
		dispatcher, _, task, counts := newWatch(t)
		const observed = 3200 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), observed)
		defer cancel()
		watchCtx, cancelWatch := context.WithCancelCause(ctx)
		defer cancelWatch(nil)
		dispatcher.watchTaskCancellation(watchCtx, cancelWatch, client.ObjectKeyFromObject(task))
		seen := counts.snapshot()
		t.Logf("PICKUP cancellationWatch perRunningTask over %s: %s", observed, seen)
		if !pickupLoadReportOnly() && (seen.liveReads() != 0 || seen.cachedGets < 1) {
			t.Fatalf("steady cancellation watch: %s, want cached reads only", seen)
		}
	})

	t.Run("cancel request seen in the cache is confirmed live", func(t *testing.T) {
		dispatcher, kube, task, counts := newWatch(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		current := &corev1alpha1.Task{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(task), current); err != nil {
			t.Fatal(err)
		}
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[labels.AnnotationCancelRequested] = "stop"
		if err := kube.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		watchCtx, cancelWatch := context.WithCancelCause(ctx)
		defer cancelWatch(nil)
		dispatcher.watchTaskCancellation(watchCtx, cancelWatch, client.ObjectKeyFromObject(task))
		if cause := context.Cause(watchCtx); !errors.Is(cause, errACPTaskCancelRequested) {
			t.Fatalf("watch cause = %v, want %v", cause, errACPTaskCancelRequested)
		}
		if seen := counts.snapshot(); seen.liveTaskGets != 1 {
			t.Fatalf("cancellation watch: %s, want one live Task read confirming the cancel", seen)
		}
	})

	t.Run("cache that misses a cancel falls back to a live read", func(t *testing.T) {
		dispatcher, kube, task, counts := newWatch(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*acpTaskCancellationLiveReadEvery*time.Second)
		defer cancel()
		current := &corev1alpha1.Task{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(task), current); err != nil {
			t.Fatal(err)
		}
		live := current.DeepCopy()
		if live.Annotations == nil {
			live.Annotations = map[string]string{}
		}
		live.Annotations[labels.AnnotationCancelRequested] = "stop"
		liveKube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(live).Build()
		dispatcher.APIReader = &pickupLiveReader{Reader: liveKube, counts: counts}
		watchCtx, cancelWatch := context.WithCancelCause(ctx)
		defer cancelWatch(nil)
		dispatcher.watchTaskCancellation(watchCtx, cancelWatch, client.ObjectKeyFromObject(task))
		if cause := context.Cause(watchCtx); !errors.Is(cause, errACPTaskCancelRequested) {
			t.Fatalf("watch cause = %v, want %v", cause, errACPTaskCancelRequested)
		}
	})
}

type pickupControlReader struct {
	client.Reader
	cluster controlTestCluster
}

func (r pickupControlReader) List(ctx context.Context, dst client.ObjectList, opts ...client.ListOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	options := (&client.ListOptions{}).ApplyOptions(opts)
	if options.FieldSelector != nil || options.Limit != 0 || options.Continue != "" || options.Raw != nil || options.UnsafeDisableDeepCopy != nil {
		return r.Reader.List(ctx, dst, opts...)
	}
	gv := corev1alpha1.GroupVersion
	switch result := dst.(type) {
	case *corev1alpha1.TaskList:
		if options.LabelSelector != nil {
			return r.Reader.List(ctx, dst, opts...)
		}
		items, err := r.cluster.objects.List(gv.WithResource("tasks"), gv.WithKind("Task"), options.Namespace)
		if err != nil {
			return err
		}
		result.Items = items.(*corev1alpha1.TaskList).Items
	case *corev1alpha1.PromptAttemptList:
		items, err := r.cluster.objects.List(gv.WithResource("promptattempts"), gv.WithKind("PromptAttempt"), options.Namespace)
		if err != nil {
			return err
		}
		result.Items = nil
		for _, item := range items.(*corev1alpha1.PromptAttemptList).Items {
			if options.LabelSelector == nil || options.LabelSelector.Matches(klabels.Set(item.Labels)) {
				result.Items = append(result.Items, item)
			}
		}
	default:
		return r.Reader.List(ctx, dst, opts...)
	}
	return ctx.Err()
}

func TestPickupControlReader(t *testing.T) {
	ctx := t.Context()
	cluster := newControlTestCluster(t)
	reader := pickupControlReader{Reader: cluster.kube, cluster: cluster}
	for i, label := range []string{"match", "match", "other", "match"} {
		namespace := "test"
		if i == 3 {
			namespace = "elsewhere"
		}
		name := fmt.Sprintf("item-%d", i)
		obj := metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(name), Labels: map[string]string{"group": label}}
		for _, item := range []client.Object{
			&corev1alpha1.Task{ObjectMeta: *obj.DeepCopy()},
			&corev1alpha1.PromptAttempt{ObjectMeta: *obj.DeepCopy()},
		} {
			if err := cluster.kube.Create(ctx, item); err != nil {
				t.Fatal(err)
			}
		}
	}
	ns := client.InNamespace("test")
	wantTasks, gotTasks := &corev1alpha1.TaskList{}, &corev1alpha1.TaskList{}
	if err := cluster.kube.List(ctx, wantTasks, ns); err != nil {
		t.Fatal(err)
	}
	if err := reader.List(ctx, gotTasks, ns); err != nil {
		t.Fatal(err)
	}
	if len(gotTasks.Items) != 3 || !apiequality.Semantic.DeepEqual(wantTasks.Items, gotTasks.Items) {
		t.Fatal("typed task list differs from fake client")
	}
	want, got := &corev1alpha1.PromptAttemptList{}, &corev1alpha1.PromptAttemptList{}
	selector := client.MatchingLabels{"group": "match"}
	if err := cluster.kube.List(ctx, want, ns, selector); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := reader.List(ctx, got, ns, selector); err != nil {
			t.Fatal(err)
		}
		if len(got.Items) != 2 || !apiequality.Semantic.DeepEqual(want.Items, got.Items) {
			t.Fatal("typed attempt list must preserve both matches and isolate returned objects")
		}
		got.Items[0].Labels["group"] = "changed"
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := reader.List(cancelled, got, ns); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled list error = %v", err)
	}
}

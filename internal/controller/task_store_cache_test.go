package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func signalStorageChange(m *ControllerEpochManager) {
	m.storageMu.Lock()
	m.notifyStorageLocked()
	m.storageMu.Unlock()
}

func settledTaskForStoreCache() *corev1alpha1.Task {
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "settled", Namespace: "default", UID: "settled-uid", CreationTimestamp: metav1.NewTime(start)},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Message: "done",
			StartTime: new(metav1.NewTime(start)), CompletionTime: new(metav1.NewTime(start.Add(time.Minute)))},
	}
}

func TestTaskStoreCachesRewriteAfterStorageChange(t *testing.T) {
	t.Parallel()
	task := settledTaskForStoreCache()
	r := newUnitReconciler(newTestScheme(), task, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "namespace-uid"}})
	epochs := &ControllerEpochManager{}
	r.ControllerEpochManager = epochs
	first := setupControllerSQLiteStore(t)
	r.ExecutionEventStore = first

	require.NoError(t, r.retainUsageTask(t.Context(), task))
	require.True(t, r.recordTerminalTaskLifecycleEventIfMissing(t.Context(), task))

	second := setupControllerSQLiteStore(t)
	r.ExecutionEventStore = second
	require.NoError(t, r.retainUsageTask(t.Context(), task))
	require.True(t, r.recordTerminalTaskLifecycleEventIfMissing(t.Context(), task))
	requireStoreCacheWrites(t, second, task, 0)

	signalStorageChange(epochs)
	require.NoError(t, r.retainUsageTask(t.Context(), task))
	require.True(t, r.recordTerminalTaskLifecycleEventIfMissing(t.Context(), task))
	requireStoreCacheWrites(t, second, task, 1)
}

func requireStoreCacheWrites(t *testing.T, backend interface {
	store.ExecutionEventStore
	store.UsageStore
}, task *corev1alpha1.Task, want int) {
	t.Helper()
	events, err := backend.ListExecutionEvents(t.Context(), store.ExecutionEventFilter{
		Namespace: task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: task.Name,
		EventTypes: []string{executionEventTypeForTaskPhase(task.Status.Phase)},
	})
	require.NoError(t, err)
	require.Len(t, events, want)
	filter := store.UsageFilter{Namespaces: []string{task.Namespace}, From: task.CreationTimestamp.Add(-time.Minute),
		Until: time.Now().Add(time.Hour), AsOf: time.Now().UTC()}
	data, err := backend.LoadUsage(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, data.Tasks, want)
}

func TestTaskStoreCacheDropsWritesThatRacedAStorageChange(t *testing.T) {
	t.Parallel()
	epochs := &ControllerEpochManager{}
	var cache taskStoreCache[types.UID, int]
	observed := epochs.StorageChanged()
	signalStorageChange(epochs)
	cache.store(epochs, observed, "uid", 1)
	require.False(t, cache.contains(epochs, epochs.StorageChanged(), "uid", 1))

	cache.store(epochs, epochs.StorageChanged(), "uid", 1)
	require.True(t, cache.contains(epochs, epochs.StorageChanged(), "uid", 1))
	require.False(t, cache.contains(epochs, epochs.StorageChanged(), "uid", 2))
	signalStorageChange(epochs)
	require.False(t, cache.contains(epochs, epochs.StorageChanged(), "uid", 1))
}

func TestTaskStoreCacheMissesWhenStorageChangesAfterTheCallerSampled(t *testing.T) {
	t.Parallel()
	epochs := &ControllerEpochManager{}
	var cache taskStoreCache[types.UID, int]
	observed := epochs.StorageChanged()
	cache.store(epochs, observed, "uid", 1)
	require.True(t, cache.contains(epochs, observed, "uid", 1))
	signalStorageChange(epochs)
	require.False(t, cache.contains(epochs, observed, "uid", 1))
	require.Empty(t, cache.entries)
}

func TestTaskStoreCacheStaysBounded(t *testing.T) {
	t.Parallel()
	var cache taskStoreCache[types.UID, struct{}]
	for i := range maxTaskStoreCacheEntries + 10 {
		cache.store(nil, nil, types.UID(fmt.Sprintf("uid-%d", i)), struct{}{})
		require.LessOrEqual(t, len(cache.entries), maxTaskStoreCacheEntries)
	}
	cache.store(nil, nil, "uid-last", struct{}{})
	cache.store(nil, nil, "uid-last", struct{}{})
	require.True(t, cache.contains(nil, nil, "uid-last", struct{}{}))
}

func TestDelegatedTaskUsageIsRegisteredOnEveryReconcile(t *testing.T) {
	t.Parallel()
	task := settledTaskForStoreCache()
	task.OwnerReferences = []metav1.OwnerReference{{APIVersion: corev1alpha1.GroupVersion.String(), Kind: taskResourceKind,
		Name: "parent", UID: "parent-uid", Controller: new(true)}}
	r := newUnitReconciler(newTestScheme(), task, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "namespace-uid"}})
	first := setupControllerSQLiteStore(t)
	r.ExecutionEventStore = first
	require.NoError(t, r.retainUsageTask(t.Context(), task))
	second := setupControllerSQLiteStore(t)
	r.ExecutionEventStore = second
	require.NoError(t, r.retainUsageTask(t.Context(), task))
	data, err := second.LoadUsage(t.Context(), store.UsageFilter{Namespaces: []string{task.Namespace},
		From: task.CreationTimestamp.Add(-time.Minute), Until: time.Now().Add(time.Hour), AsOf: time.Now().UTC()})
	require.NoError(t, err)
	require.Len(t, data.Tasks, 1)
}

func TestCachedUsageTaskStillVerifiesLiveIdentity(t *testing.T) {
	t.Parallel()
	task := settledTaskForStoreCache()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "namespace-uid"}}
	r := newUnitReconciler(newTestScheme(), task, namespace)
	r.ExecutionEventStore = setupControllerSQLiteStore(t)
	require.NoError(t, r.retainUsageTask(t.Context(), task))
	require.NoError(t, r.retainUsageTask(t.Context(), task))

	replacement := task.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.UID = "replacement-uid"
	r.APIReader = fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(namespace.DeepCopy(), replacement).Build()
	require.ErrorContains(t, r.retainUsageTask(t.Context(), task), "usage source identity changed")
}

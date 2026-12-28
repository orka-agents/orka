package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	toolscachetesting "k8s.io/client-go/tools/cache/testing"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

func newTaskInformerCache(tb testing.TB, tasks ...*corev1alpha1.Task) cache.Cache {
	tb.Helper()
	source := toolscachetesting.NewFakeControllerSource()
	for _, task := range tasks {
		source.Add(task.DeepCopy())
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1alpha1.GroupVersion.WithKind("Task"), meta.RESTScopeNamespace)
	informers, err := cache.New(&rest.Config{}, cache.Options{
		Scheme: newTestScheme(), Mapper: mapper,
		NewInformer: func(_ toolscache.ListerWatcher, object runtime.Object, resync time.Duration, indexers toolscache.Indexers) toolscache.SharedIndexInformer {
			return toolscache.NewSharedIndexInformer(source, object, resync, indexers)
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- informers.Start(ctx) }()
	tb.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			tb.Errorf("Task informer cache: %v", err)
		}
		source.Shutdown()
	})
	syncCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if _, err := informers.GetInformer(syncCtx, &corev1alpha1.Task{}); err != nil {
		tb.Fatal(err)
	}
	if !informers.WaitForCacheSync(syncCtx) {
		tb.Fatal("Task informer cache never synced")
	}
	return informers
}

type taskInformerClient struct {
	client.Client
	informers cache.Cache
	listed    []corev1alpha1.TaskList
}

func (c *taskInformerClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	tasks, ok := list.(*corev1alpha1.TaskList)
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	if err := c.informers.List(ctx, tasks, opts...); err != nil {
		return err
	}
	c.listed = append(c.listed, *tasks)
	return nil
}

func TestRuntimePoolBootRetirementSharesCachedTasksReadOnly(t *testing.T) {
	t.Parallel()
	f := newNativePoolBootFixture(t, false)
	f.serve(t)
	tasks := []*corev1alpha1.Task{f.task(t, "shared-turn-1"), f.task(t, "shared-turn-2")}
	f.terminate(t, false)

	informers := newTaskInformerCache(t, tasks...)
	pristine, shared := &corev1alpha1.TaskList{}, &corev1alpha1.TaskList{}
	if err := informers.List(t.Context(), pristine); err != nil {
		t.Fatal(err)
	}
	if err := informers.List(t.Context(), shared, client.UnsafeDisableDeepCopy); err != nil {
		t.Fatal(err)
	}
	cached := make(map[types.UID]*corev1alpha1.TaskExecutionStatus, len(tasks))
	for i := range shared.Items {
		cached[shared.Items[i].UID] = shared.Items[i].Status.Execution
	}
	if len(cached) != len(tasks) {
		t.Fatalf("informer cache holds %d Tasks, want %d", len(cached), len(tasks))
	}

	reader := &taskInformerClient{Client: f.r.Client, informers: informers}
	f.r.Client = reader
	if err := f.r.reconcileNativeRuntimePoolRetirement(t.Context(), f.pool); err != nil {
		t.Fatal(err)
	}

	if len(reader.listed) != 1 {
		t.Fatalf("retirement pass listed Tasks %d times, want 1", len(reader.listed))
	}
	copied := 0
	for i := range reader.listed[0].Items {
		task := &reader.listed[0].Items[i]
		if task.Status.Execution != cached[task.UID] {
			copied++
		}
	}
	if copied != 0 {
		t.Errorf("retirement pass deep-copied %d of %d cached Tasks", copied, len(tasks))
	}
	after := &corev1alpha1.TaskList{}
	if err := informers.List(t.Context(), after); err != nil {
		t.Fatal(err)
	}
	pristineByUID := make(map[types.UID]*corev1alpha1.Task, len(pristine.Items))
	for i := range pristine.Items {
		pristineByUID[pristine.Items[i].UID] = &pristine.Items[i]
	}
	for i := range after.Items {
		if !apiequality.Semantic.DeepEqual(&after.Items[i], pristineByUID[after.Items[i].UID]) {
			t.Errorf("retirement pass changed cached Task %s", after.Items[i].Name)
		}
	}
	for _, task := range tasks {
		live := &corev1alpha1.Task{}
		if err := f.r.APIReader.Get(t.Context(), client.ObjectKeyFromObject(task), live); err != nil {
			t.Fatal(err)
		}
		if !runtimeSessionCleanupCompleteForUID(live, live.UID) {
			t.Errorf("retired boot did not receipt live Task %s", task.Name)
		}
	}
}

func BenchmarkRuntimePoolBootRetirementTaskScan(b *testing.B) {
	const namespace, poolUID, instanceID = "tenant-a", "pool-uid", "retired-instance"
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprintf("tasks_%d", count), func(b *testing.B) {
			tasks := make([]*corev1alpha1.Task, count)
			for i := range tasks {
				name := fmt.Sprintf("receipted-%04d", i)
				digest, err := taskScopedRuntimeSessionCleanupDigest(types.UID(name), 1, instanceID, name, 1)
				if err != nil {
					b.Fatal(err)
				}
				tasks[i] = &corev1alpha1.Task{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(name)},
					Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: strings.Repeat("p", 85<<10)},
					Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Execution: &corev1alpha1.TaskExecutionStatus{
						Attempt: 1, RuntimePoolUID: poolUID, RuntimeInstanceID: instanceID,
						RuntimeSessionUID: name, RuntimeSessionGeneration: 1, RuntimeSessionCleanupDigest: digest,
					}},
				}
			}
			r := &RuntimePoolReconciler{Client: &benchmarkTaskInformerClient{informers: newTaskInformerCache(b, tasks...)}}
			retired := []runtimePoolBootWitness{{
				PoolNamespace: namespace, PoolUID: poolUID, Fence: harnessv2.Fence{RuntimeInstanceID: instanceID},
			}}
			b.ReportAllocs()
			for b.Loop() {
				if err := r.recordRetiredRuntimePoolTasks(b.Context(), retired, store.ControllerEpochFence{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type benchmarkTaskInformerClient struct {
	client.Client
	informers cache.Cache
}

func (c *benchmarkTaskInformerClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.informers.List(ctx, list, opts...)
}

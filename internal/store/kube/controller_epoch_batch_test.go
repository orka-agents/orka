package kube

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func waitForMutationBatch(t *testing.T, s *Store, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.mutationBatches.mu.Lock()
		defer s.mutationBatches.mu.Unlock()
		g := s.mutationBatches.pending
		return g != nil && g.remaining.Load() == int32(n)
	}, 5*time.Second, time.Millisecond)
}

func TestIndependentPromptMutationsFenceTakeoverAndStorageHold(t *testing.T) {
	t.Parallel()
	for _, barrier := range []string{"takeover", "hold"} {
		t.Run(barrier, func(t *testing.T) {
			_, c := newTestStore(t)
			raw := c.(client.WithWatch)
			assertMutationBarrier(t, raw, raw, testControlNamespace, barrier)
		})
	}
}

func TestMutationBatchInterlockEnvtest(t *testing.T) {
	cfg, scheme := startControlStoreTestServer(t)
	for _, barrier := range []string{"takeover", "hold"} {
		t.Run(barrier, func(t *testing.T) {
			first, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
			require.NoError(t, err)
			second, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
			require.NoError(t, err)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "interlock-"}}
			require.NoError(t, first.Create(t.Context(), ns))
			assertMutationBarrier(t, first, second, ns.Name, barrier)
		})
	}
}

func assertMutationBarrier(t *testing.T, raw, other client.WithWatch, namespace, barrier string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	s, err := New(raw, namespace, WithAPIReader(raw), WithWatchNamespace(namespace))
	require.NoError(t, err)
	successor, err := New(other, namespace, WithAPIReader(other), WithWatchNamespace(namespace))
	require.NoError(t, err)
	epoch, err := s.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{NewEpoch: 1, HolderID: "controller-a", RequestDigest: testDigest("epoch")})
	require.NoError(t, err)
	fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
	var attempts [2]*store.PromptAttempt
	for i := range attempts {
		uid := fmt.Sprintf("agent-%d", i)
		task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: uid, UID: types.UID(uid)}, Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "interlock"}}
		require.NoError(t, raw.Create(ctx, task))
		attempts[i], err = s.CreatePromptAttempt(ctx, boundPromptAttemptForKubeTest(&store.PromptAttempt{
			OwnerTaskName: task.Name, Key: store.PromptAttemptKey{Namespace: namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: "prompt"}, RequestDigest: testDigest(uid),
		}), fence)
		require.NoError(t, err)
	}
	entered := make(chan string, 2)
	release := map[string]chan struct{}{attempts[0].ID: make(chan struct{}), attempts[1].ID: make(chan struct{})}
	var leases atomic.Int32
	s.client = interceptor.NewClient(raw, interceptor.Funcs{
		Update: func(ctx context.Context, delegate client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if lease, ok := obj.(*coordinationv1.Lease); ok && lease.Annotations[annotationMutationToken] != "" {
				leases.Add(1)
			}
			return delegate.Update(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, delegate client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if a, ok := obj.(*corev1alpha1.PromptAttempt); ok {
				entered <- a.Spec.ID
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release[a.Spec.ID]:
				}
			}
			return delegate.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	require.NoError(t, s.epochMutations.Acquire(ctx, 1))
	unlock := sync.OnceFunc(func() { s.epochMutations.Release(1) })
	defer unlock()
	completed := make(chan error, 2)
	reserve := func(a *store.PromptAttempt) error {
		_, err := s.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: a.ID, Fence: fence, ExpectedVersion: 1, ExpectedState: store.PromptExecutionQueued, NewState: store.PromptExecutionReserved,
			OperationID: "reserve", OperationDigest: testDigest("reserve"),
		})
		return err
	}
	for _, attempt := range attempts {
		go func() { completed <- reserve(attempt) }()
	}
	waitForMutationBatch(t, s, 2)
	unlock()
	for range attempts {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("independent writes did not overlap")
		}
	}
	require.Equal(t, int32(1), leases.Load())
	close(release[attempts[0].ID])
	require.NoError(t, <-completed)
	change := store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "successor", RequestDigest: testDigest("next")}
	_, err = successor.CompareAndSwapControllerEpoch(ctx, change)
	require.ErrorIs(t, err, store.ErrConflict)
	held := make(chan error, 1)
	if barrier == "hold" {
		observed := make(chan struct{})
		signal := sync.OnceFunc(func() { close(observed) })
		successor.reader = interceptor.NewClient(other, interceptor.Funcs{
			Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := delegate.Get(ctx, key, obj, opts...)
				if l, ok := obj.(*coordinationv1.Lease); ok && l.Annotations[annotationMutationToken] != "" {
					signal()
				}
				return err
			},
		})
		go func() { _, err := successor.HoldStorage(ctx, fence, testStorageHold("batch")); held <- err }()
		select {
		case <-observed:
		case <-ctx.Done():
			t.Fatal("hold did not observe the active lease")
		}
		require.Nil(t, requireStorageRecord(t, s).Hold)
	}
	close(release[attempts[1].ID])
	require.NoError(t, <-completed)
	if barrier == "hold" {
		require.NoError(t, <-held)
		require.ErrorIs(t, reserve(attempts[0]), store.ErrStorageRecoveryRequired)
	} else {
		_, err := successor.CompareAndSwapControllerEpoch(ctx, change)
		require.NoError(t, err)
		require.ErrorIs(t, reserve(attempts[0]), store.ErrConflict)
	}
	require.Equal(t, int32(1), leases.Load())
	for _, a := range attempts {
		got, err := s.GetPromptAttempt(ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, store.PromptExecutionReserved, got.ExecutionState)
		require.Equal(t, int64(2), got.Version)
	}
}

func TestMutationBatchCancellation(t *testing.T) {
	t.Parallel()
	for _, cancelIndex := range []int{0, 1} {
		t.Run(fmt.Sprintf("member-%d", cancelIndex), func(t *testing.T) {
			s, _, fence := newTestStoreWithEpoch(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, s.epochMutations.Acquire(ctx, 1))
			unlock := sync.OnceFunc(func() { s.epochMutations.Release(1) })
			defer unlock()
			var abort [2]context.CancelFunc
			done := [2]chan error{make(chan error, 1), make(chan error, 1)}
			for i := range done {
				member, stop := context.WithCancel(ctx)
				abort[i] = stop
				defer stop()
				go func() {
					_, snapshot, err := s.requireRecordMutation(member, fence, mutationRecord{promptAttemptNamePrefix, fmt.Sprint(i)})
					if err == nil {
						s.releaseControllerEpochMutation(snapshot)
					}
					done[i] <- err
				}()
				waitForMutationBatch(t, s, i+1)
			}
			abort[cancelIndex]()
			require.ErrorIs(t, <-done[cancelIndex], context.Canceled)
			unlock()
			require.NoError(t, <-done[1-cancelIndex])
			require.NoError(t, s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { return nil }))
		})
	}
}

func TestMutationBatchMembership(t *testing.T) {
	t.Parallel()
	var batches epochMutationBatches
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "controller"}
	first, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, "one"})
	require.True(t, leader)
	second, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, "one"})
	require.True(t, leader)
	require.NotSame(t, first, second)
	fence.Epoch++
	third, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, "two"})
	require.True(t, leader)
	require.NotSame(t, second, third)
	for i := 1; i < maxEpochMutationBatch; i++ {
		member, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, fmt.Sprint(i)})
		require.False(t, leader)
		require.Same(t, third, member)
	}
	fourth, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, "overflow"})
	require.True(t, leader)
	require.NotSame(t, third, fourth)
	batches.seal(fourth)
	fifth, leader := batches.join(fence, mutationRecord{promptAttemptNamePrefix, "late"})
	require.True(t, leader)
	require.NotSame(t, fourth, fifth)
}

func TestMutationBatchPermitsAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, fence := newTestStoreWithEpoch(t)
		ctx := t.Context()
		require.NoError(t, s.epochMutations.Acquire(ctx, 1))
		const n = maxConcurrentMutations + 2
		admitted := make(chan int, n)
		results := make(chan error, n)
		stops := map[int]context.CancelFunc{}
		for i := range n {
			member, cancel := context.WithCancel(ctx)
			defer cancel()
			stops[i] = cancel
			go func() {
				active, snapshot, err := s.requireRecordMutation(member, fence, mutationRecord{promptAttemptNamePrefix, fmt.Sprint(i)})
				if err == nil {
					admitted <- i
					<-active.Done()
					err = active.Err()
					s.releaseControllerEpochMutation(snapshot)
				}
				results <- err
			}()
		}
		synctest.Wait()
		s.epochMutations.Release(1)
		synctest.Wait()
		require.Len(t, admitted, maxConcurrentMutations)
		for range maxConcurrentMutations {
			delete(stops, <-admitted)
		}
		for _, cancel := range stops {
			cancel()
			break
		}
		synctest.Wait()
		require.Len(t, results, 1)
		require.ErrorIs(t, <-results, context.Canceled)
		time.Sleep(epochMutationWorkTimeout)
		synctest.Wait()
		require.Empty(t, admitted)
		require.Len(t, results, n-1)
		for range n - 1 {
			require.ErrorIs(t, <-results, context.DeadlineExceeded)
		}
		require.NoError(t, s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { return nil }))
	})
}

func TestTurnBatchesExcludeSharedSessionsAndProjections(t *testing.T) {
	t.Parallel()
	s, _, fence := newTestStoreWithEpoch(t)
	session := func(id string) mutationRecord { return mutationRecord{runtimeSessionNamePrefix, id} }
	outbox := func(id string) mutationRecord { return mutationRecord{"outbox", id} }
	group, _ := s.turnBatches.join(fence, session("one"), outbox("a"))
	joined, leader := s.turnBatches.join(fence, session("two"), outbox("b"))
	require.False(t, leader)
	require.Same(t, group, joined)
	_, leader = s.turnBatches.join(fence, session("one"), outbox("c"))
	require.True(t, leader)
	_, leader = s.turnBatches.join(fence, session("three"), outbox("c"))
	require.True(t, leader)
	for _, request := range []store.FinalizeSessionTurnRequest{
		{Fence: fence, PublicationID: "publish", Projection: store.OutboxProjection{ID: "a"}},
		{Fence: fence, NativeSession: &store.NativeSessionRecord{}, Projection: store.OutboxProjection{ID: "a"}},
		{Fence: fence},
	} {
		_, snapshot, err := s.requireTurnFinalization(t.Context(), request)
		require.NoError(t, err)
		require.Nil(t, snapshot.batch)
		s.releaseControllerEpochMutation(snapshot)
	}
}

func TestConcurrentPromptTransitionReplay(t *testing.T) {
	t.Parallel()
	s, c, fence := newTestStoreWithEpoch(t)
	ctx := t.Context()
	task := ensureActiveAgentTask(t, ctx, c, "tenant-a", "task", "uid")
	a, err := s.CreatePromptAttempt(ctx, boundPromptAttemptForKubeTest(&store.PromptAttempt{
		Key:           store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: "prompt"},
		OwnerTaskName: task.Name, RequestDigest: testDigest("request"),
	}), fence)
	require.NoError(t, err)
	step := store.PromptAttemptExecutionStep{ID: a.ID, Fence: fence, From: a.ExecutionState, To: store.PromptExecutionReserved, Operation: "reserve"}
	const callers = 8
	results := make(chan error, callers)
	for range callers {
		go func() { results <- step.Apply(ctx, s) }()
	}
	for range callers {
		require.NoError(t, <-results)
	}
	got, err := s.GetPromptAttempt(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), got.Version)
	require.Equal(t, step.To, got.ExecutionState)
	require.Equal(t, "reserve-1", got.LastOperationID)
	prepared, err := step.Transition(*a)
	require.NoError(t, err)
	require.Equal(t, prepared.OperationDigest, got.LastOperationDigest)
	prepared.OperationDigest = testDigest("conflicting")
	_, err = s.TransitionPromptAttemptExecution(ctx, *prepared)
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestMutationBatchSessionCreationConflicts(t *testing.T) {
	t.Parallel()
	for _, collision := range []string{"none", "uid", "name"} {
		t.Run(collision, func(t *testing.T) {
			s, raw, fence := newTestStoreWithEpoch(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			controls := []store.SessionControl{
				{Namespace: "tenant-a", SessionName: "one", SessionUID: "uid-1", RequestDigest: testDigest("one")},
				{Namespace: "tenant-a", SessionName: "two", SessionUID: "uid-2", RequestDigest: testDigest("two")},
			}
			switch collision {
			case "uid":
				controls[1].SessionUID = controls[0].SessionUID
			case "name":
				controls[1].SessionName = controls[0].SessionName
			}
			var scans atomic.Int32
			s.reader = interceptor.NewClient(raw.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1alpha1.RuntimeSessionControlList); ok {
						scans.Add(1)
					}
					return c.List(ctx, list, opts...)
				},
			})
			require.NoError(t, s.epochMutations.Acquire(ctx, 1))
			unlock := sync.OnceFunc(func() { s.epochMutations.Release(1) })
			defer unlock()
			done := make(chan error, 2)
			var first *epochMutationBatch
			for i := range controls {
				go func() { _, err := s.CreateSessionControl(ctx, &controls[i], fence); done <- err }()
				if i == 0 {
					waitForMutationBatch(t, s, 1)
					s.mutationBatches.mu.Lock()
					first = s.mutationBatches.pending
					s.mutationBatches.mu.Unlock()
				}
			}
			if collision == "none" {
				waitForMutationBatch(t, s, 2)
			} else {
				require.Eventually(t, func() bool {
					s.mutationBatches.mu.Lock()
					defer s.mutationBatches.mu.Unlock()
					return s.mutationBatches.pending != nil && s.mutationBatches.pending != first
				}, 5*time.Second, time.Millisecond)
			}
			unlock()
			conflicts := 0
			for range controls {
				if err := <-done; err != nil {
					require.ErrorIs(t, err, store.ErrConflict)
					conflicts++
				}
			}
			stored := &corev1alpha1.RuntimeSessionControlList{}
			require.NoError(t, raw.List(ctx, stored))
			if collision == "none" {
				require.Zero(t, conflicts)
				require.Len(t, stored.Items, 2)
				require.Equal(t, int32(1), scans.Load())
			} else {
				require.Equal(t, 1, conflicts)
				require.Len(t, stored.Items, 1)
			}
		})
	}
}

func TestPromptStartRequestBudget(t *testing.T) {
	promptStartRequestBudget(t, false)
}

func TestHeldPromptStartRequestBudget(t *testing.T) {
	promptStartRequestBudget(t, true)
}

func promptStartRequestBudget(t *testing.T, held bool) {
	synctest.Test(t, func(t *testing.T) {
		const n = 4
		s, c, fence := newTestStoreWithEpoch(t)
		require.NoError(t, WithControllerEpochInterlockHold(held)(s))
		tasks := make([]*corev1alpha1.Task, n)
		for i := range tasks {
			name := fmt.Sprintf("agent-%d", i)
			tasks[i] = ensureActiveAgentTask(t, t.Context(), c, "tenant-a", name, name)
		}
		var api, fences, taskLists atomic.Int64
		wait := func(o any) {
			api.Add(1)
			switch o.(type) {
			case *coordinationv1.Lease, *corev1alpha1.ControllerEpoch:
				fences.Add(1)
			case *corev1alpha1.TaskList:
				taskLists.Add(1)
			}
			time.Sleep(5 * time.Millisecond)
		}
		rt := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
				wait(o)
				return c.Get(ctx, k, o, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, o client.ObjectList, opts ...client.ListOption) error {
				wait(o)
				return c.List(ctx, o, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				wait(o)
				return c.Create(ctx, o, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
				wait(o)
				return c.Update(ctx, o, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
				wait(o)
				return c.SubResource(sub).Update(ctx, o, opts...)
			},
		})
		s.client, s.reader = rt, rt

		var group sync.WaitGroup
		gate := make(chan struct{})
		results := make([][len(promptStartStates)]mutationTiming, n)
		start := time.Now()
		for i, task := range tasks {
			group.Go(func() {
				<-gate
				measurePromptStart(t.Context(), s, fence, task, 1, results[i][:])
			})
		}
		close(gate)
		group.Wait()
		for _, attempt := range results {
			for _, sample := range attempt {
				require.NoError(t, sample.err)
				require.Positive(t, sample.elapsed)
			}
		}
		require.Zero(t, taskLists.Load())
		if held {
			require.NoError(t, s.ReleaseHeldControllerEpochInterlock(t.Context()))
			require.Equal(t, int64(2*len(promptStartStates)+2), fences.Load())
			require.LessOrEqual(t, api.Load(), int64(70))
			require.LessOrEqual(t, time.Since(start), 170*time.Millisecond)
			return
		}
		require.Equal(t, int64(4*len(promptStartStates)), fences.Load())
		require.LessOrEqual(t, api.Load(), int64(82))
		require.LessOrEqual(t, time.Since(start), 230*time.Millisecond)
	})
}

func TestMutationBatchHandoffWindow(t *testing.T) {
	for _, scenario := range []string{"takeover", "cancellation", "idle", "exclusive"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, raw, fence := newTestStoreWithEpoch(t)
				successor, err := New(raw, testControlNamespace, WithAPIReader(raw))
				require.NoError(t, err)
				ctx := t.Context()
				key := mutationRecord{promptAttemptNamePrefix, "attempt"}
				_, held, err := s.requireRecordMutation(ctx, fence, key)
				require.NoError(t, err)
				time.Sleep(epochMutationBurst)
				s.releaseControllerEpochMutation(held)
				if scenario == "idle" {
					time.Sleep(epochHandoffWindow)
				}
				start := time.Now()
				if scenario == "exclusive" {
					require.NoError(t, s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { return nil }))
					require.Equal(t, start, time.Now())
					_, err := s.HoldStorage(ctx, fence, testStorageHold("owner"))
					require.NoError(t, err)
					require.Equal(t, start, time.Now())
					return
				}
				member, stop := context.WithCancel(ctx)
				defer stop()
				done := make(chan error, 1)
				go func() {
					_, group, acquireErr := s.requireRecordMutation(member, fence, key)
					if acquireErr == nil {
						s.releaseControllerEpochMutation(group)
					}
					done <- acquireErr
				}()
				synctest.Wait()
				if scenario == "idle" {
					require.Len(t, done, 1)
					require.NoError(t, <-done)
					require.Equal(t, start, time.Now())
					return
				}
				require.Empty(t, done)
				if scenario == "cancellation" {
					stop()
					require.ErrorIs(t, <-done, context.Canceled)
					require.NoError(t, s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { return nil }))
					require.Equal(t, start, time.Now())
					return
				}
				time.Sleep(epochHandoffWindow - time.Millisecond)
				require.Empty(t, done)
				_, err = successor.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "successor", RequestDigest: testDigest("next")})
				require.NoError(t, err)
				require.ErrorIs(t, <-done, store.ErrConflict)
				require.Equal(t, epochHandoffWindow, time.Since(start))
			})
		})
	}
}

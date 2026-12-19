package kube

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const handoffBudget = 15 * time.Second

func handoffClients(b testing.TB) (client.WithWatch, client.WithWatch) {
	b.Helper()
	cfg, scheme := startControlStoreTestServer(b)
	raw, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(b, err)
	other, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(b, err)
	return raw, other
}

func TestACPControllerHandoffUnderLoad(t *testing.T) {
	testControllerHandoff(t, false)
}

func TestACPControllerHandoffWithReuse(t *testing.T) {
	testControllerHandoff(t, true)
}

func testControllerHandoff(t *testing.T, held bool) {
	raw, other := handoffClients(t)
	for _, n := range []int{4, 64} {
		for _, mode := range []string{"epoch", "hold"} {
			t.Run(fmt.Sprintf("%s/tasks=%d", mode, n), func(t *testing.T) {
				blocked, tries := runHandoffUnderLoad(t, raw, other, mode, n, WithControllerEpochInterlockHold(held))
				t.Logf("fenced %d writers in %s after %d calls", n, blocked, tries)
			})
		}
	}
}

func BenchmarkACPControllerHandoff(parent *testing.B) {
	benchmarkControllerHandoff(parent, false)
}

func BenchmarkACPControllerHandoffWithReuse(parent *testing.B) {
	benchmarkControllerHandoff(parent, true)
}

func benchmarkControllerHandoff(parent *testing.B, held bool) {
	raw, other := handoffClients(parent)
	for _, n := range []int{4, 64} {
		for _, mode := range []string{"epoch", "hold"} {
			if !parent.Run(fmt.Sprintf("%s/tasks=%d", mode, n), func(b *testing.B) {
				b.Cleanup(func() {
					if b.Failed() {
						parent.Fail()
					}
				})
				b.StopTimer()
				var elapsed time.Duration
				var attempts int
				for range b.N {
					blocked, tries := runHandoffUnderLoad(b, raw, other, mode, n, WithControllerEpochInterlockHold(held))
					elapsed += blocked
					attempts += tries
				}
				b.ReportMetric(float64(elapsed)/float64(time.Millisecond)/float64(b.N), "ms/handoff")
				b.ReportMetric(float64(attempts)/float64(b.N), "calls/handoff")
				b.ReportMetric(float64(n), "writers-fenced")
			}) {
				parent.FailNow()
			}
		}
	}
}

func runHandoffUnderLoad(b testing.TB, raw, other client.WithWatch, mode string, n int, options ...Option) (time.Duration, int) {
	b.Helper()
	ctx, cancel := context.WithTimeout(b.Context(), 25*time.Second)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "handoff-"}}
	require.NoError(b, raw.Create(ctx, ns))
	tasks := make([]corev1alpha1.Task, n)
	for i := range tasks {
		tasks[i] = corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("agent-%d", i), Namespace: ns.Name}, Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "benchmark"}}
		require.NoError(b, raw.Create(ctx, &tasks[i]))
	}
	options = append(options, WithAPIReader(raw), WithWatchNamespace(ns.Name))
	s, err := New(raw, ns.Name, options...)
	require.NoError(b, err)
	successor, err := New(other, ns.Name, WithAPIReader(other), WithWatchNamespace(ns.Name))
	require.NoError(b, err)
	epoch, err := s.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{NewEpoch: 1, HolderID: "leader", RequestDigest: testDigest("epoch")})
	require.NoError(b, err)
	fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
	var inFlight, after, issued atomic.Int64
	var switched atomic.Bool
	started := make(chan struct{})
	signal := sync.OnceFunc(func() { close(started) })
	track := func(o client.Object, submit func() error) error {
		if _, ok := o.(*corev1alpha1.PromptAttempt); !ok {
			return submit()
		}
		inFlight.Add(1)
		defer inFlight.Add(-1)
		if switched.Load() {
			after.Add(1)
		}
		if issued.Add(1) > int64(n*2) {
			signal()
		}
		return submit()
	}
	s.client = interceptor.NewClient(raw, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			return track(o, func() error { return c.Create(ctx, o, opts...) })
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			return track(o, func() error { return c.SubResource(sub).Update(ctx, o, opts...) })
		},
	})
	var wg sync.WaitGroup
	start := make(chan struct{})
	failures := make([]error, n)
	for i := range tasks {
		wg.Go(func() {
			<-start
			failures[i] = writeUntilFenced(ctx, s, fence, &tasks[i])
		})
	}
	defer func() { cancel(); wg.Wait() }()
	close(start)
	select {
	case <-started:
	case <-ctx.Done():
		b.Fatal(ctx.Err())
	}
	bench, _ := b.(*testing.B)
	if bench != nil {
		bench.StartTimer()
	}
	begin := time.Now()
	tries := waitForEpochHandoff(b, ctx, successor, epoch, mode, begin)
	switched.Store(true)
	blocked := time.Since(begin)
	if bench != nil {
		bench.StopTimer()
	}
	require.Zero(b, inFlight.Load())
	snapshot := func() map[string]string {
		list := &corev1alpha1.PromptAttemptList{}
		require.NoError(b, other.List(ctx, list, client.InNamespace(ns.Name)))
		versions := map[string]string{}
		for i := range list.Items {
			versions[list.Items[i].Name] = list.Items[i].ResourceVersion
		}
		return versions
	}
	before := snapshot()
	wg.Wait()
	require.Equal(b, before, snapshot())
	require.Zero(b, after.Load())
	want := store.ErrConflict
	if mode == "hold" {
		want = store.ErrStorageRecoveryRequired
	}
	require.ErrorIs(b, s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { return nil }), want)
	for i, err := range failures {
		if mode == "epoch" && err != nil && strings.Contains(err.Error(), "conflicts with authoritative Lease epoch/version") {
			continue
		}
		require.ErrorIs(b, err, want, "worker %d", i)
	}
	require.LessOrEqual(b, blocked, handoffBudget)
	return blocked, tries
}

func waitForEpochHandoff(b testing.TB, ctx context.Context, successor *Store, epoch *store.ControllerEpoch, mode string, begin time.Time) int {
	b.Helper()
	fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
	var err error
	change := store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "successor", RequestDigest: testDigest("switch")}
	tries := 0
	for {
		tries++
		if mode == "epoch" {
			_, err = successor.CompareAndSwapControllerEpoch(ctx, change)
		} else {
			_, err = successor.HoldStorage(ctx, fence, testStorageHold("load"))
		}
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrControllerEpochMutationContention) {
			b.Fatalf("handoff: %v", err)
		}
		if time.Since(begin) > handoffBudget {
			b.Fatalf("no handoff in %s: %v", handoffBudget, err)
		}
		for attempt := 1; ; attempt++ {
			require.Less(b, time.Since(begin), handoffBudget)
			observed, readErr := successor.GetControllerEpoch(ctx, fence.Name)
			if !errors.Is(readErr, store.ErrControllerEpochMutationContention) {
				require.NoError(b, readErr)
				require.Equal(b, epoch, observed)
				break
			}
			require.NoError(b, ctx.Err())
			time.Sleep(store.ControllerEpochCASRetryDelay(attempt, true))
		}
		contention := mode == "epoch" && errors.Is(err, store.ErrControllerEpochMutationContention)
		time.Sleep(store.ControllerEpochCASRetryDelay(tries, contention))
	}
	return tries
}

func writeUntilFenced(ctx context.Context, s *Store, fence store.ControllerEpochFence, task *corev1alpha1.Task) error {
	for seq := int64(1); ; seq++ {
		samples := make([]mutationTiming, len(promptStartStates))
		measurePromptStart(ctx, s, fence, task, seq, samples)
		for _, sample := range samples {
			if sample.err != nil {
				return sample.err
			}
		}
	}
}

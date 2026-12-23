package kube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

type mutationTimingKey struct{}

type mutationTiming struct {
	start       time.Time
	firstRecord time.Duration
	elapsed     time.Duration
	err         error
}

type controlStoreTransport struct {
	http.RoundTripper
	*controlStoreCounts
}

type controlStoreCounts struct {
	calls        atomic.Int64
	fenceCalls   atomic.Int64
	delay        time.Duration
	fenceTime    atomic.Int64
	recordTime   atomic.Int64
	taskLists    atomic.Int64
	sessionLists atomic.Int64
	promptListNS atomic.Int64
	taskListNS   atomic.Int64
	promptLists  atomic.Int64
}

func (t *controlStoreTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	if strings.HasSuffix(r.URL.Path, "/runtimesessioncontrols") && r.Method == http.MethodGet {
		t.sessionLists.Add(1)
	}
	start := time.Now()
	latency := &t.recordTime
	if strings.HasSuffix(r.URL.Path, "/tasks") && r.Method == http.MethodGet {
		t.taskLists.Add(1)
	}
	if strings.Contains(r.URL.Path, "/leases/"+controllerEpochLeasePrefix) ||
		strings.Contains(r.URL.Path, "/leases/"+epochRequestPrefix) || strings.Contains(r.URL.Path, "/controllerepochs/") {
		t.fenceCalls.Add(1)
		latency = &t.fenceTime
	} else if sample, ok := r.Context().Value(mutationTimingKey{}).(*mutationTiming); ok && sample.firstRecord == 0 {
		sample.firstRecord = time.Since(sample.start)
	}
	if t.delay > 0 {
		select {
		case <-time.After(t.delay):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	resp, err := t.RoundTripper.RoundTrip(r)
	elapsed := int64(time.Since(start))
	latency.Add(elapsed)
	if strings.HasSuffix(r.URL.Path, "/promptattempts") && r.Method == http.MethodGet {
		t.promptLists.Add(1)
		t.promptListNS.Add(elapsed)
	}
	if strings.HasSuffix(r.URL.Path, "/tasks") && r.Method == http.MethodGet {
		t.taskListNS.Add(elapsed)
	}
	return resp, err
}

func startControlStoreTestServer(b testing.TB) (*rest.Config, *runtime.Scheme) {
	b.Helper()
	if _, benchmarking := b.(*testing.B); benchmarking {
		logf.SetLogger(logr.Discard())
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		b.Skip("set KUBEBUILDER_ASSETS to a local envtest installation")
	}
	environment := &envtest.Environment{UseExistingCluster: new(bool), ErrorIfCRDPathMissing: true}
	for _, name := range []string{"tasks", "controllerepochs", "promptattempts", "runtimesessioncontrols"} {
		environment.CRDDirectoryPaths = append(environment.CRDDirectoryPaths, filepath.Join("..", "..", "..", "config", "crd", "bases", "core.orka.ai_"+name+".yaml"))
	}
	cfg, err := environment.Start()
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, environment.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(b, corev1.AddToScheme(scheme))
	require.NoError(b, coordinationv1.AddToScheme(scheme))
	require.NoError(b, corev1alpha1.AddToScheme(scheme))
	cfg.QPS = -1
	return cfg, scheme
}

func BenchmarkACPControlStore(b *testing.B) {
	cfg, scheme := startControlStoreTestServer(b)
	for _, mode := range []string{"guarded", "reference"} {
		for _, delay := range []time.Duration{0, 5 * time.Millisecond} {
			for _, workers := range []int{1, 4, 64, 256} {
				b.Run(fmt.Sprintf("%s/delay=%s/tasks=%d", mode, delay, workers), func(b *testing.B) {
					benchmarkPromptStarts(b, cfg, scheme, mode, delay, workers)
				})
			}
		}
	}
}

const benchmarkStarts = 256

var promptStartStates = [...]store.PromptExecutionState{
	store.PromptExecutionQueued, store.PromptExecutionReserved, store.PromptExecutionSessionStarting,
	store.PromptExecutionPlanned, store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning,
}

type recordRequestsOnly struct {
	client.Client
	lease coordinationv1.Lease
	epoch corev1alpha1.ControllerEpoch
}

func benchmarkRecordRequestsOnly(b *testing.B, s *Store, fence store.ControllerEpochFence) {
	fixture := &recordRequestsOnly{Client: s.client}
	require.NoError(b, s.readClient().Get(b.Context(), client.ObjectKey{Namespace: s.controlNamespace, Name: controllerEpochLeaseName(fence.Name)}, &fixture.lease))
	require.NoError(b, s.readClient().Get(b.Context(), client.ObjectKey{Namespace: s.controlNamespace, Name: controllerEpochObjectName(fence.Name)}, &fixture.epoch))
	s.client, s.reader = fixture, fixture
}

func (f *recordRequestsOnly) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch v := obj.(type) {
	case *coordinationv1.Lease:
		f.lease.DeepCopyInto(v)
	case *corev1alpha1.ControllerEpoch:
		f.epoch.DeepCopyInto(v)
	default:
		return f.Client.Get(ctx, key, obj, opts...)
	}
	return nil
}

func (f *recordRequestsOnly) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*coordinationv1.Lease); ok {
		return nil
	}
	return f.Client.Update(ctx, obj, opts...)
}

func benchmarkPromptStarts(b *testing.B, cfg *rest.Config, scheme *runtime.Scheme, mode string, delay time.Duration, workers int) {
	setup, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(b, err)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bench-"}}
	require.NoError(b, setup.Create(b.Context(), ns))
	tasks := make([]corev1alpha1.Task, workers)
	for i := range tasks {
		tasks[i] = corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: fmt.Sprintf("agent-%d", i)}, Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "benchmark"}}
		require.NoError(b, setup.Create(b.Context(), &tasks[i]))
	}
	counter := &controlStoreCounts{delay: delay}
	measured := *cfg
	measured.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &controlStoreTransport{rt, counter}
	})
	c, err := client.New(&measured, client.Options{Scheme: scheme})
	require.NoError(b, err)
	s, err := New(c, ns.Name, WithAPIReader(c), WithWatchNamespace(ns.Name))
	require.NoError(b, err)
	epoch, err := s.CompareAndSwapControllerEpoch(b.Context(), store.ControllerEpochCAS{NewEpoch: 1, HolderID: "benchmark", RequestDigest: testDigest("benchmark")})
	require.NoError(b, err)
	fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
	if mode == "reference" {
		benchmarkRecordRequestsOnly(b, s, fence)
	}
	warm := make([]mutationTiming, len(promptStartStates))
	measurePromptStart(b.Context(), s, fence, &tasks[0], 1, warm)
	for _, sample := range warm {
		require.NoError(b, sample.err)
	}
	samples := make([]mutationTiming, len(promptStartStates)*benchmarkStarts*b.N)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range tasks {
		worker := s
		if mode == "reference" {
			worker, err = New(s.client, ns.Name, WithAPIReader(s.reader), WithWatchNamespace(ns.Name))
			require.NoError(b, err)
		}
		wg.Go(func() {
			<-start
			for run := 0; run < b.N*benchmarkStarts/workers; run++ {
				offset := (run*workers + i) * len(promptStartStates)
				measurePromptStart(b.Context(), worker, fence, &tasks[i], int64(run)+2, samples[offset:offset+len(promptStartStates)])
			}
		})
	}
	counter.calls.Store(0)
	counter.fenceCalls.Store(0)
	counter.recordTime.Store(0)
	counter.fenceTime.Store(0)
	counter.taskLists.Store(0)
	counter.promptLists.Store(0)
	counter.promptListNS.Store(0)
	counter.taskListNS.Store(0)
	b.ResetTimer()
	close(start)
	wg.Wait()
	b.StopTimer()
	reportControlMutations(b, counter, samples)
}

func measurePromptStart(ctx context.Context, s *Store, fence store.ControllerEpochFence, task *corev1alpha1.Task, sequence int64, samples []mutationTiming) {
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: sequence, PromptID: fmt.Sprintf("prompt-%s-%d", task.UID, sequence)}
	attempt := boundPromptAttemptForKubeTest(&store.PromptAttempt{Key: key, OwnerTaskName: task.Name, RequestDigest: testDigest(key.PromptID)})
	for i, state := range promptStartStates {
		sample := &samples[i]
		measured := context.WithValue(ctx, mutationTimingKey{}, sample)
		sample.start = time.Now()
		if i == 0 {
			attempt, sample.err = s.CreatePromptAttempt(measured, attempt, fence)
		} else {
			attempt, sample.err = s.TransitionPromptAttemptExecution(measured, store.PromptAttemptExecutionTransition{
				ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState, NewState: state, OperationID: string(state), OperationDigest: testDigest(string(state)),
			})
		}
		sample.elapsed = time.Since(sample.start)
		if sample.err != nil {
			return
		}
		if attempt.ExecutionState != state || attempt.Version != int64(i+1) {
			sample.err = fmt.Errorf("unexpected state or version after %s", state)
			return
		}
	}
}

func reportControlMutations(b *testing.B, counter *controlStoreCounts, samples []mutationTiming) {
	var latencies, firstRecords, creates, transitions, starts []time.Duration
	var first error
	var failures, contention int
	for i, sample := range samples {
		if sample.start.IsZero() {
			continue
		}
		if sample.err != nil {
			failures++
			if errors.Is(sample.err, store.ErrControllerEpochMutationContention) {
				contention++
			}
			if first == nil {
				first = sample.err
			}
			continue
		}
		latencies = append(latencies, sample.elapsed)
		firstRecords = append(firstRecords, sample.firstRecord)
		if i%len(promptStartStates) == 0 {
			creates = append(creates, sample.elapsed)
		} else {
			transitions = append(transitions, sample.elapsed)
			if (i+1)%len(promptStartStates) == 0 {
				firstSample := samples[i+1-len(promptStartStates)]
				starts = append(starts, sample.start.Add(sample.elapsed).Sub(firstSample.start))
			}
		}
	}
	p := func(values []time.Duration, quantile int) float64 {
		if len(values) == 0 {
			return 0
		}
		slices.Sort(values)
		return float64(values[(len(values)*quantile+99)/100-1]) / float64(time.Millisecond)
	}
	count := float64(len(latencies))
	if count == 0 {
		b.Fatalf("no successful mutations, first error %v", first)
	}
	b.ReportMetric(float64(counter.fenceTime.Load())/count/float64(time.Millisecond), "fence-ms/mutation")
	b.ReportMetric(float64(counter.recordTime.Load())/count/float64(time.Millisecond), "record-ms/mutation")
	b.ReportMetric(float64(counter.taskLists.Load()), "task-lists")
	b.ReportMetric(float64(counter.promptLists.Load()), "prompt-lists")
	b.ReportMetric(float64(counter.promptListNS.Load())/float64(max(1, counter.promptLists.Load()))/float64(time.Millisecond), "ms/prompt-list")
	b.ReportMetric(float64(counter.taskListNS.Load())/float64(max(1, counter.taskLists.Load()))/float64(time.Millisecond), "ms/task-list")
	b.ReportMetric(count/b.Elapsed().Seconds(), "mutations/s")
	b.ReportMetric(float64(len(starts))/b.Elapsed().Seconds(), "starts/s")
	b.ReportMetric(p(starts, 95), "start-p95-ms")
	b.ReportMetric(float64(counter.calls.Load())/count, "api/mutation")
	b.ReportMetric(float64(counter.fenceCalls.Load())/count, "fence/mutation")
	b.ReportMetric(p(latencies, 50), "p50-ms")
	b.ReportMetric(p(latencies, 95), "p95-ms")
	b.ReportMetric(p(latencies, 99), "p99-ms")
	b.ReportMetric(p(firstRecords, 95), "first-record-p95-ms")
	b.ReportMetric(p(creates, 95), "create-p95-ms")
	b.ReportMetric(p(transitions, 95), "transition-p95-ms")
	b.ReportMetric(float64(contention), "contention")
	b.ReportMetric(float64(failures), "errors")
	if failures > 0 || len(latencies) != len(samples) {
		b.Fatalf("%d/%d successful, %.1f mutations/s, %.1f ms p95, %d contention errors, %d failures, first error %v", len(latencies), len(samples), count/b.Elapsed().Seconds(), p(latencies, 95), contention, failures, first)
	}
}

func TestHandoffProbeCountsAsFence(t *testing.T) {
	sample := &mutationTiming{start: time.Now().Add(-time.Second)}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), mutationTimingKey{}, sample))
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/leases/"+epochRequestPrefix+"test", nil)
	require.NoError(t, err)
	counter := &controlStoreCounts{delay: time.Hour}
	transport := controlStoreTransport{controlStoreCounts: counter}
	response, err := transport.RoundTrip(req)
	if response != nil {
		require.NoError(t, response.Body.Close())
	}
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(1), counter.fenceCalls.Load())
	require.Zero(t, sample.firstRecord)
}

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/storageclient/storagefault"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func newWiretestSQLiteState(t testing.TB) (*sqlite.Store, storagev1.StateProvider, *storagefault.Injector) {
	t.Helper()
	db, err := sqlite.NewDB(":memory:")
	if err != nil {
		t.Fatalf("sqlite.NewDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	backend := sqlite.NewStore(db, ":memory:")
	wireState := wiretest.State(t, backend)
	injector := storagefault.New()
	wrapped := injector.WrapState(wireState)
	return backend, wrapped, injector
}

func methodCounts(injector *storagefault.Injector) map[string]int {
	out := map[string]int{}
	for method := range storagev1.Methods() {
		c := injector.Counts(storagefault.Match{Contract: storagev1.StateContract, Methods: []string{method}})
		if c.Calls > 0 {
			out[method] = c.Calls
		}
	}
	return out
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	total := 0
	for k, v := range counts {
		keys = append(keys, k)
		total += v
	}
	sort.Strings(keys)
	out := fmt.Sprintf("total=%d", total)
	for _, k := range keys {
		out += fmt.Sprintf(" %s=%d", k, counts[k])
	}
	return out
}

func percentileDuration(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func newThroughputTestScheme() *runtime.Scheme {
	s := newTestScheme()
	_ = networkingv1.AddToScheme(s)
	return s
}

func seedThroughputTasks(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	wireState storagev1.StateProvider,
	ns string,
	totalTerminal, totalRunning int,
) {
	t.Helper()
	now := metav1.Now()
	for i := range totalTerminal {
		name := fmt.Sprintf("term-task-%04d", i)
		task := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  ns,
				Name:       name,
				Finalizers: []string{labels.TaskFinalizer},
			},
			Spec: corev1alpha1.TaskSpec{
				Type:    corev1alpha1.TaskTypeContainer,
				Image:   "alpine:latest",
				Command: []string{"echo", "ok"},
			},
		}
		if err := c.Create(ctx, task); err != nil {
			t.Fatalf("create terminal task %s: %v", name, err)
		}
		task.Status = corev1alpha1.TaskStatus{
			Phase:          corev1alpha1.TaskPhaseSucceeded,
			Message:        "task completed successfully",
			StartTime:      &now,
			CompletionTime: &now,
			JobName:        fmt.Sprintf("orka-%s", name),
		}
		if err := c.Status().Update(ctx, task); err != nil {
			t.Fatalf("status terminal task %s: %v", name, err)
		}
		if _, err := wireState.AppendExecutionEvent(ctx, &store.ExecutionEvent{
			Namespace:  ns,
			StreamType: store.ExecutionEventStreamTypeTask,
			StreamID:   name,
			TaskName:   name,
			Type:       events.ExecutionEventTypeTaskSucceeded,
			Severity:   events.ExecutionEventSeverityInfo,
			Summary:    "task completed successfully",
		}); err != nil {
			t.Fatalf("append terminal event %s: %v", name, err)
		}
	}

	for i := range totalRunning {
		name := fmt.Sprintf("run-task-%04d", i)
		jobName := fmt.Sprintf("orka-%s", name)
		task := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  ns,
				Name:       name,
				Finalizers: []string{labels.TaskFinalizer},
			},
			Spec: corev1alpha1.TaskSpec{
				Type:    corev1alpha1.TaskTypeContainer,
				Image:   "alpine:latest",
				Command: []string{"sleep", "60"},
			},
		}
		if err := c.Create(ctx, task); err != nil {
			t.Fatalf("create running task %s: %v", name, err)
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      jobName,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: corev1alpha1.GroupVersion.String(),
					Kind:       "Task",
					Name:       task.Name,
					UID:        task.UID,
				}},
			},
			Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						RestartPolicy: corev1.RestartPolicyNever,
						Containers:    []corev1.Container{{Name: "w", Image: "alpine:latest"}},
					},
				},
			},
		}
		if err := c.Create(ctx, job); err != nil {
			t.Fatalf("create running job %s: %v", jobName, err)
		}
		task.Status = corev1alpha1.TaskStatus{
			Phase:     corev1alpha1.TaskPhaseRunning,
			StartTime: &now,
			JobName:   jobName,
			JobUID:    string(job.UID),
		}
		if err := c.Status().Update(ctx, task); err != nil {
			t.Fatalf("status running task %s: %v", name, err)
		}
	}
}

func waitForFirstTaskPhase(t *testing.T, ctx context.Context, c client.Client, key client.ObjectKey, createdAt time.Time) time.Duration {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		got := &corev1alpha1.Task{}
		if err := c.Get(ctx, key, got); err == nil && got.Status.Phase != "" {
			return time.Since(createdAt)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %s never got a phase within 30s", key)
	return 0
}

func TestTaskInitialListPredicate(t *testing.T) {
	t.Parallel()
	now := metav1.Now()
	r := &TaskReconciler{WebhookNotifier: NewWebhookNotifier()}
	pred := r.taskInitialListPredicate()

	settled := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "default",
			Name:       "settled",
			Finalizers: []string{labels.TaskFinalizer},
		},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer},
		Status: corev1alpha1.TaskStatus{
			Phase:          corev1alpha1.TaskPhaseSucceeded,
			CompletionTime: &now,
		},
	}
	if pred.Create(event.CreateEvent{Object: settled, IsInInitialList: true}) {
		t.Fatal("settled terminal Task should be skipped during initial list")
	}
	if !pred.Create(event.CreateEvent{Object: settled, IsInInitialList: false}) {
		t.Fatal("live CreateEvent must never be skipped")
	}

	deleting := settled.DeepCopy()
	deleting.DeletionTimestamp = &now
	if !pred.Create(event.CreateEvent{Object: deleting, IsInInitialList: true}) {
		t.Fatal("deleting terminal Task must not be skipped")
	}

	running := settled.DeepCopy()
	running.Status.Phase = corev1alpha1.TaskPhaseRunning
	running.Status.CompletionTime = nil
	if !pred.Create(event.CreateEvent{Object: running, IsInInitialList: true}) {
		t.Fatal("running Task must not be skipped")
	}

	webhookPending := settled.DeepCopy()
	webhookPending.Spec.WebhookURL = "https://example.invalid/hook"
	if !pred.Create(event.CreateEvent{Object: webhookPending, IsInInitialList: true}) {
		t.Fatal("terminal Task with pending webhook must not be skipped")
	}

	cancelled := settled.DeepCopy()
	cancelled.Status.Phase = corev1alpha1.TaskPhaseCancelled
	if !pred.Create(event.CreateEvent{Object: cancelled, IsInInitialList: true}) {
		t.Fatal("cancelled Task must not be skipped in case child cancellation cascade is pending")
	}

	scheduledChild := settled.DeepCopy()
	scheduledChild.Labels = map[string]string{labels.LabelScheduledRun: scheduledRunLabelValue}
	if !pred.Create(event.CreateEvent{Object: scheduledChild, IsInInitialList: true}) {
		t.Fatal("scheduled run child Task must not be skipped")
	}
}

func measureSingleReconcileThroughput(
	t *testing.T,
	ctx context.Context,
	reconciler *TaskReconciler,
	injector *storagefault.Injector,
	ns string,
) {
	t.Helper()
	const sampleIters = 20
	termDurs := make([]time.Duration, 0, sampleIters)
	runDurs := make([]time.Duration, 0, sampleIters)
	termReq := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "term-task-0000"}}
	runReq := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "run-task-0000"}}

	injector.ResetCounts()
	resTerm1, err := reconciler.Reconcile(ctx, termReq)
	if err != nil {
		t.Fatalf("single terminal reconcile 1: %v", err)
	}
	termCounts1 := methodCounts(injector)

	injector.ResetCounts()
	for i := range sampleIters {
		t0 := time.Now()
		res, err := reconciler.Reconcile(ctx, termReq)
		termDurs = append(termDurs, time.Since(t0))
		if err != nil {
			t.Fatalf("single terminal reconcile repeat %d: %v", i, err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("unexpected terminal requeue: %s", res.RequeueAfter)
		}
	}
	termCountsRepeat := methodCounts(injector)
	if len(termCountsRepeat) != 0 {
		t.Fatalf("expected 0 storage RPCs on repeated terminal reconciles, got %v", termCountsRepeat)
	}

	injector.ResetCounts()
	resRun1, err := reconciler.Reconcile(ctx, runReq)
	if err != nil {
		t.Fatalf("single running reconcile 1: %v", err)
	}
	runCounts1 := methodCounts(injector)

	injector.ResetCounts()
	for i := range sampleIters {
		t0 := time.Now()
		if _, err := reconciler.Reconcile(ctx, runReq); err != nil {
			t.Fatalf("single running reconcile repeat %d: %v", i, err)
		}
		runDurs = append(runDurs, time.Since(t0))
	}
	runCountsRepeat := methodCounts(injector)
	if len(runCountsRepeat) != 0 {
		t.Fatalf("expected 0 storage RPCs on repeated running reconciles, got %v", runCountsRepeat)
	}

	t.Logf("SINGLE_TERMINAL_1 requeue=%s rpc=[%s]", resTerm1.RequeueAfter, formatCounts(termCounts1))
	t.Logf("SINGLE_TERMINAL_REPEAT(%dx) p50=%s p99=%s rpc=[%s]", sampleIters,
		percentileDuration(termDurs, 0.50), percentileDuration(termDurs, 0.99), formatCounts(termCountsRepeat))
	t.Logf("SINGLE_RUNNING_1  requeue=%s rpc=[%s]", resRun1.RequeueAfter, formatCounts(runCounts1))
	t.Logf("SINGLE_RUNNING_REPEAT(%dx)  p50=%s p99=%s rpc=[%s]", sampleIters,
		percentileDuration(runDurs, 0.50), percentileDuration(runDurs, 0.99), formatCounts(runCountsRepeat))
}

func TestTaskControllerThroughputWiretest(t *testing.T) {
	logf.SetLogger(zap.New(zap.UseDevMode(false)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	cfg.QPS = 200
	cfg.Burst = 400
	t.Cleanup(func() {
		cancel()
		if err := environment.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	directClient, err := client.New(cfg, client.Options{Scheme: newThroughputTestScheme()})
	if err != nil {
		t.Fatalf("new direct client: %v", err)
	}

	const ns = "perf-tasks"
	if err := directClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	_, wireState, injector := newWiretestSQLiteState(t)
	seedThroughputTasks(t, ctx, directClient, wireState, ns, 460, 40)

	singleReconciler := &TaskReconciler{
		Client:              directClient,
		APIReader:           directClient,
		Scheme:              directClient.Scheme(),
		JobBuilder:          NewJobBuilder(directClient),
		SessionManager:      NewSessionManager(wireState),
		WebhookNotifier:     NewWebhookNotifier(),
		Recorder:            record.NewFakeRecorder(1000),
		ResultStore:         wireState,
		PlanStore:           wireState,
		ExecutionEventStore: wireState,
		ControllerNamespace: ns,
	}
	measureSingleReconcileThroughput(t, ctx, singleReconciler, injector, ns)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 newThroughputTestScheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	taskRec := &TaskReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Scheme:              mgr.GetScheme(),
		JobBuilder:          NewJobBuilder(mgr.GetClient()),
		SessionManager:      NewSessionManager(wireState),
		WebhookNotifier:     NewWebhookNotifier(),
		Recorder:            record.NewFakeRecorder(1000),
		ResultStore:         wireState,
		PlanStore:           wireState,
		ExecutionEventStore: wireState,
		ControllerNamespace: ns,
	}

	injector.ResetCounts()
	if err := taskRec.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	mgrDone := make(chan error, 1)
	startTime := time.Now()
	go func() { mgrDone <- mgr.Start(mgrCtx) }()
	t.Cleanup(func() {
		mgrCancel()
		if err := <-mgrDone; err != nil {
			t.Errorf("manager error: %v", err)
		}
	})

	if !mgr.GetCache().WaitForCacheSync(mgrCtx) {
		t.Fatal("cache sync failed")
	}

	startupNewTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "brand-new-startup"},
		Spec: corev1alpha1.TaskSpec{
			Type:    corev1alpha1.TaskTypeContainer,
			Image:   "alpine:latest",
			Command: []string{"echo", "hi"},
		},
	}
	startupCreated := time.Now()
	if err := directClient.Create(ctx, startupNewTask); err != nil {
		t.Fatalf("create startup task: %v", err)
	}
	startupLatency := waitForFirstTaskPhase(t, ctx, directClient, client.ObjectKeyFromObject(startupNewTask), startupCreated)

	time.Sleep(2 * time.Second)
	startupCounts := methodCounts(injector)
	if startupCounts["ListExecutionEvents"] > 0 {
		t.Fatalf("expected settled terminal Tasks to be skipped on startup, got ListExecutionEvents=%d", startupCounts["ListExecutionEvents"])
	}
	t.Logf("STARTUP_500 elapsed=%s new_task_first_phase=%s rpc=[%s]", time.Since(startTime), startupLatency, formatCounts(startupCounts))

	injector.ResetCounts()
	steadyNewTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "brand-new-steady"},
		Spec: corev1alpha1.TaskSpec{
			Type:    corev1alpha1.TaskTypeContainer,
			Image:   "alpine:latest",
			Command: []string{"echo", "steady"},
		},
	}
	steadyCreated := time.Now()
	if err := directClient.Create(ctx, steadyNewTask); err != nil {
		t.Fatalf("create steady task: %v", err)
	}
	steadyLatency := waitForFirstTaskPhase(t, ctx, directClient, client.ObjectKeyFromObject(steadyNewTask), steadyCreated)
	steadyCounts := methodCounts(injector)
	t.Logf("STEADY_500 new_task_first_phase=%s rpc=[%s]", steadyLatency, formatCounts(steadyCounts))
}

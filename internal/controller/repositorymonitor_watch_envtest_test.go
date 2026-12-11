package controller

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestRepositoryMonitorWatchWakesOnRunRequestAnnotationAndTaskOutcome(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := environment.Stop(); err != nil {
			t.Errorf("stop monitor watch API server: %v", err)
		}
	})
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: newTestScheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan reconcile.Request, 64)
	if err := repositoryMonitorControllerBuilder(mgr).Complete(reconcile.Func(func(_ context.Context, request reconcile.Request) (reconcile.Result, error) {
		requests <- request
		return reconcile.Result{}, nil
	})); err != nil {
		t.Fatal(err)
	}
	managerDone := make(chan error, 1)
	go func() { managerDone <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-managerDone; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache never synced")
	}

	c := mgr.GetClient()
	const namespace = "monitor-wake"
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	monitor, _ := repositoryMonitorInventoryTestObjects("wake")
	monitor.Namespace = namespace
	monitor.UID = ""
	if err := c.Create(ctx, monitor); err != nil {
		t.Fatal(err)
	}
	want := types.NamespacedName{Namespace: namespace, Name: monitor.Name}
	expectWake := func(step string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case request := <-requests:
				if request.NamespacedName == want {
					return
				}
			case <-deadline:
				t.Fatalf("%s: the monitor was not reconciled", step)
			}
		}
	}
	expectQuiet := func(step string) {
		t.Helper()
		select {
		case request := <-requests:
			t.Fatalf("%s: unexpected wakeup for %s", step, request.NamespacedName)
		case <-time.After(750 * time.Millisecond):
		}
	}
	drain := func() {
		for {
			select {
			case <-requests:
			case <-time.After(750 * time.Millisecond):
				return
			}
		}
	}
	expectWake("monitor created")
	drain()

	current := &corev1alpha1.RepositoryMonitor{}
	if err := c.Get(ctx, want, current); err != nil {
		t.Fatal(err)
	}
	base := current.DeepCopy()
	current.Annotations = map[string]string{"orka.ai/repository-monitor-run-requested-at": "run-1"}
	if err := c.Patch(ctx, current, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	expectWake("run requested by annotation")
	drain()

	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "review"},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "review", AgentRef: &corev1alpha1.AgentReference{Name: "reviewer"},
		},
	}
	if err := controllerutil.SetControllerReference(current, task, mgr.GetScheme()); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	expectWake("owned Task created")
	drain()

	updateTaskStatus := func(mutate func(*corev1alpha1.Task)) {
		t.Helper()
		latest := &corev1alpha1.Task{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(task), latest); err != nil {
			t.Fatal(err)
		}
		mutate(latest)
		if err := c.Status().Update(ctx, latest); err != nil {
			t.Fatal(err)
		}
	}
	updateTaskStatus(func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseRunning })
	expectWake("Task running")
	drain()
	updateTaskStatus(func(task *corev1alpha1.Task) { task.Status.Message = "still running" })
	expectQuiet("running Task heartbeat")
	updateTaskStatus(func(task *corev1alpha1.Task) {
		task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
		task.Status.ResultRef = &corev1alpha1.ResultReference{Available: false}
	})
	expectWake("Task succeeded")
	drain()
	updateTaskStatus(func(task *corev1alpha1.Task) {
		task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	})
	expectWake("terminal Task result restored")
}

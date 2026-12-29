package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestToolHealthChecksLeaveNoOpenConnections(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	server.Config.ConnState = func(connection net.Conn, state http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if state == http.StateClosed {
			delete(open, connection)
		} else {
			open[connection] = true
		}
	}
	server.Start()
	defer server.Close()
	r := &ToolReconciler{SkipSSRFValidation: true}
	tool := &corev1alpha1.Tool{Spec: corev1alpha1.ToolSpec{HTTP: &corev1alpha1.HTTPExecution{URL: server.URL}}}
	for range 5 {
		if err := r.healthCheck(context.Background(), tool); err != nil {
			t.Fatal(err)
		}
	}
	remaining := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(open)
	}
	for deadline := time.Now().Add(5 * time.Second); remaining() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections stayed open after 5 health checks", remaining())
		}
	}
}

func TestToolStatusOnlyUpdatePredicate(t *testing.T) {
	t.Parallel()
	base := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "tool", UID: "first", Generation: 1, ResourceVersion: "1"},
		Spec:       corev1alpha1.ToolSpec{HTTP: &corev1alpha1.HTTPExecution{URL: "https://tool.example"}},
	}
	mcp := base.DeepCopy()
	mcp.Spec = corev1alpha1.ToolSpec{MCP: &corev1alpha1.MCPToolServer{SubstrateActor: &corev1alpha1.SubstrateMCPActor{}}}
	checked := func(tool *corev1alpha1.Tool) {
		tool.Status.LastCheck, tool.Status.Available = new(metav1.Now()), true
	}
	predicate := toolStatusOnlyUpdatePredicate()
	for name, test := range map[string]struct {
		old    *corev1alpha1.Tool
		mutate func(*corev1alpha1.Tool)
		want   bool
	}{
		"status":            {base, checked, false},
		"status of MCP":     {mcp, checked, true},
		"spec":              {base, func(tool *corev1alpha1.Tool) { tool.Generation++ }, true},
		"recreated":         {base, func(tool *corev1alpha1.Tool) { tool.UID = "second" }, true},
		"deletion":          {base, func(tool *corev1alpha1.Tool) { tool.DeletionTimestamp = new(metav1.Now()) }, true},
		"finalizer removed": {base, func(tool *corev1alpha1.Tool) { tool.Finalizers = []string{substrateMCPToolActorFinalizer} }, true},
		"annotation":        {base, func(tool *corev1alpha1.Tool) { tool.Annotations = map[string]string{"check": "now"} }, true},
		"label":             {base, func(tool *corev1alpha1.Tool) { tool.Labels = map[string]string{"team": "a"} }, true},
	} {
		changed := test.old.DeepCopy()
		changed.ResourceVersion = "2"
		test.mutate(changed)
		if got := predicate.Update(event.UpdateEvent{ObjectOld: test.old, ObjectNew: changed}); got != test.want {
			t.Errorf("%s: Update() = %t, want %t", name, got, test.want)
		}
	}
	if !predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: base}) {
		t.Error("a periodic resync must reconcile the Tool")
	}
	if !predicate.Create(event.CreateEvent{Object: base}) || !predicate.Delete(event.DeleteEvent{Object: base}) {
		t.Error("creating or deleting a Tool must reconcile it")
	}
}

var _ = Describe("Tool health check schedule", func() {
	It("checks a slow endpoint once per interval and again after a spec change", func() {
		ctx := context.Background()
		var checks atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			checks.Add(1)
			time.Sleep(1100 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(server.Close)
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "tool-schedule-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: scheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace.Name: {}}},
			Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&ToolReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), SkipSSRFValidation: true}).SetupWithManager(mgr)).To(Succeed())
		managerCtx, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(managerCtx) }()
		DeferCleanup(func() {
			stop()
			Eventually(stopped, "30s").Should(Receive(BeNil()))
		})

		tool := &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "slow"},
			Spec:       corev1alpha1.ToolSpec{Description: "slow tool", HTTP: &corev1alpha1.HTTPExecution{URL: server.URL, Method: "POST"}},
		}
		Expect(k8sClient.Create(ctx, tool)).To(Succeed())
		expectAvailable := func(generation int64) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tool), tool)).To(Succeed())
				g.Expect(tool.Status.Available).To(BeTrue())
				g.Expect(tool.Status.Conditions).NotTo(BeEmpty())
				g.Expect(tool.Status.Conditions[0].ObservedGeneration).To(Equal(generation))
			}, "10s", "50ms").Should(Succeed())
		}
		expectAvailable(1)
		Consistently(checks.Load, "3s", "100ms").Should(Equal(int32(1)))

		tool.Spec.Description = "slow tool, edited"
		Expect(k8sClient.Update(ctx, tool)).To(Succeed())
		expectAvailable(2)
		Consistently(checks.Load, "3s", "100ms").Should(Equal(int32(2)))
	})
})

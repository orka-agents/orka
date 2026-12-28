package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workspace"
)

const poolWakeTemplateUID = "pool-wake-template-uid"

type toolReadCounter struct {
	client.Client
	mu    sync.Mutex
	reads map[client.ObjectKey]int
}

func (c *toolReadCounter) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*corev1alpha1.Tool); ok {
		c.mu.Lock()
		c.reads[key]++
		c.mu.Unlock()
	}
	return c.Client.Get(ctx, key, object, options...)
}

func (c *toolReadCounter) readsOf(tools []*corev1alpha1.Tool) []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := make([]int, len(tools))
	for i, tool := range tools {
		counts[i] = c.reads[client.ObjectKeyFromObject(tool)]
	}
	return counts
}

func startPoolWakeAPIServer(t *testing.T) *rest.Config {
	t.Helper()
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Errorf("stop API server: %v", err)
		}
	})
	return config
}

func startPoolWakeManager(t *testing.T, config *rest.Config) (*toolReadCounter, func()) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	skipNameValidation := true
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: newTestScheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatal(err)
	}
	counter := &toolReadCounter{Client: mgr.GetClient(), reads: map[client.ObjectKey]int{}}
	reconciler := &ToolReconciler{
		Client: counter, Scheme: mgr.GetScheme(),
		HTTPClient: server.Client(), SubstrateRouterHTTPClient: server.Client(),
		SubstrateMCPToolsEnabled:     true,
		SubstrateConfig:              SubstrateConfig{RouterURL: server.URL, ClaimTimeout: 5 * time.Second},
		SubstrateEgressPolicyApplier: allowSubstrateEgressForTest,
		SubstrateTemplateValidator: func(_ context.Context, request *ExecutionWorkspaceRequest) error {
			request.TemplateUID = poolWakeTemplateUID
			return nil
		},
		SubstrateExecutorFactory: func(SubstrateConfig) (workspace.WorkspaceExecutor, error) {
			return &recordingToolWorkspaceExecutor{}, nil
		},
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
		server.Close()
	})
	t.Cleanup(stop)
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache never synced")
	}
	return counter, stop
}

func poolWakePool(namespace, name string, targetActors int) *corev1alpha1.SubstrateActorPool {
	return &corev1alpha1.SubstrateActorPool{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1alpha1.SubstrateActorPoolSpec{
			TemplateRef:  corev1alpha1.WorkspaceTemplateReference{Namespace: namespace, Name: "mcp-template"},
			TargetActors: int32(targetActors),
		},
	}
}

func createPoolWakeTools(t *testing.T, c client.Client, pool *corev1alpha1.SubstrateActorPool, namespace string, count int) []*corev1alpha1.Tool {
	t.Helper()
	tools := make([]*corev1alpha1.Tool, count)
	for i := range tools {
		tools[i] = &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("%s-tool-%d", pool.Name, i)},
			Spec: corev1alpha1.ToolSpec{
				Description: "pooled MCP tool",
				MCP: &corev1alpha1.MCPToolServer{Path: testMCPPath, SubstrateActor: &corev1alpha1.SubstrateMCPActor{
					TemplateRef: pool.Spec.TemplateRef,
					PoolRef:     &corev1alpha1.SubstrateActorPoolReference{Namespace: pool.Namespace, Name: pool.Name},
				}},
			},
		}
		if err := c.Create(context.Background(), tools[i]); err != nil {
			t.Fatal(err)
		}
	}
	return tools
}

func updatePoolWakeStatus(t *testing.T, c client.Client, pool *corev1alpha1.SubstrateActorPool, mutate func(*corev1alpha1.SubstrateActorPoolStatus)) {
	t.Helper()
	before := pool.DeepCopy()
	mutate(&pool.Status)
	if err := c.Status().Patch(context.Background(), pool, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
}

func makePoolWakeUsable(status *corev1alpha1.SubstrateActorPoolStatus) {
	status.Phase = corev1alpha1.SubstrateActorPoolPhaseReady
	status.TemplateUID = poolWakeTemplateUID
}

func waitForPoolWakeTools(t *testing.T, c client.Client, tools []*corev1alpha1.Tool, step string, want func(*corev1alpha1.Tool) bool) {
	t.Helper()
	pending := tools
	if err := wait.PollUntilContextTimeout(context.Background(), 50*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		var remaining []*corev1alpha1.Tool
		for _, tool := range pending {
			current := &corev1alpha1.Tool{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(tool), current); err != nil {
				return false, err
			}
			if !want(current) {
				remaining = append(remaining, tool)
			}
		}
		pending = remaining
		return len(pending) == 0, nil
	}); err != nil {
		t.Fatalf("%s: %d of %d Tools did not follow the pool: %v", step, len(pending), len(tools), err)
	}
}

func poolWakeToolAvailable(tool *corev1alpha1.Tool) bool { return tool.Status.Available }

func poolWakeToolRejected(tool *corev1alpha1.Tool) bool {
	return !tool.Status.Available && tool.Status.Error != ""
}

func waitForPoolWakeQuiet(t *testing.T, counter *toolReadCounter, tools []*corev1alpha1.Tool) []int {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	last, since := counter.readsOf(tools), time.Now()
	for time.Since(since) < 2500*time.Millisecond {
		if time.Now().After(deadline) {
			t.Fatal("Tools never settled")
		}
		time.Sleep(50 * time.Millisecond)
		if current := counter.readsOf(tools); fmt.Sprint(current) != fmt.Sprint(last) {
			last, since = current, time.Now()
		}
	}
	return last
}

func TestSubstrateActorPoolChangesWakeOnlyTheToolsThatNameIt(t *testing.T) {
	config := startPoolWakeAPIServer(t)
	counter, _ := startPoolWakeManager(t, config)
	c, err := client.New(config, client.Options{Scheme: newTestScheme()})
	if err != nil {
		t.Fatal(err)
	}
	const poolNamespace, otherNamespace = "pool-wake", "pool-wake-other"
	for _, name := range []string{poolNamespace, otherNamespace} {
		if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, size := range []int{1, 40} {
		t.Run(fmt.Sprintf("%d_tools", size), func(t *testing.T) {
			pool := poolWakePool(poolNamespace, fmt.Sprintf("pool-%d", size), size+1)
			tools := createPoolWakeTools(t, c, pool, poolNamespace, size)
			tools = append(tools, createPoolWakeTools(t, c, pool, otherNamespace, 1)...)
			waitForPoolWakeTools(t, c, tools, "pool not found", poolWakeToolRejected)

			if err := c.Create(context.Background(), pool); err != nil {
				t.Fatal(err)
			}
			waitForPoolWakeTools(t, c, tools, "pool created", func(tool *corev1alpha1.Tool) bool {
				return poolWakeToolRejected(tool) && tool.Status.Error ==
					fmt.Sprintf("substrate actor poolRef %q in namespace %q has not pinned its native ActorTemplate UID", pool.Name, pool.Namespace)
			})
			updatePoolWakeStatus(t, c, pool, makePoolWakeUsable)
			waitForPoolWakeTools(t, c, tools, "pool usable", poolWakeToolAvailable)

			sentinelPool := poolWakePool(poolNamespace, fmt.Sprintf("sentinel-%d", size), 1)
			if err := c.Create(context.Background(), sentinelPool); err != nil {
				t.Fatal(err)
			}
			sentinel := createPoolWakeTools(t, c, sentinelPool, poolNamespace, 1)
			waitForPoolWakeTools(t, c, sentinel, "sentinel pool unpinned", poolWakeToolRejected)
			settled := waitForPoolWakeQuiet(t, counter, tools)
			for refresh := range 100 {
				updatePoolWakeStatus(t, c, pool, func(status *corev1alpha1.SubstrateActorPoolStatus) {
					status.ActorCount = int32(refresh + 1)
					status.Message = fmt.Sprintf("refresh %d", refresh)
				})
			}
			updatePoolWakeStatus(t, c, pool, func(status *corev1alpha1.SubstrateActorPoolStatus) {
				status.Phase = corev1alpha1.SubstrateActorPoolPhaseFailed
			})
			updatePoolWakeStatus(t, c, sentinelPool, makePoolWakeUsable)
			waitForPoolWakeTools(t, c, sentinel, "sentinel pool usable", poolWakeToolAvailable)
			if after := counter.readsOf(tools); fmt.Sprint(after) != fmt.Sprint(settled) {
				t.Fatalf("100 routine refreshes and a failed refresh reconciled Tools: reads %v, want %v", after, settled)
			}

			if err := c.Delete(context.Background(), pool); err != nil {
				t.Fatal(err)
			}
			waitForPoolWakeTools(t, c, tools, "pool deleting", poolWakeToolRejected)
		})
	}
}

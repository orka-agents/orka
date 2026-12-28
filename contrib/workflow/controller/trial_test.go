package main

import (
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authn "k8s.io/api/authentication/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
	orka "github.com/orka-agents/orka/internal/api"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const testNamespace = "default"

type trial struct {
	workflowController
	config       *rest.Config
	authorConfig *rest.Config
	author       client.Client
	tasks        *controller.TaskReconciler
	posts        atomic.Int32
	lastPost     atomic.Pointer[time.Time]
	creates      atomic.Int32
	operator     string
}

func principal(
	t *testing.T, cfg *rest.Config, cs kubernetes.Interface, name string, rules ...rbac.PolicyRule,
) *rest.Config {
	t.Helper()
	ctx := t.Context()
	accounts := cs.CoreV1().ServiceAccounts(testNamespace)
	obj := meta.ObjectMeta{Name: name}
	_, err := accounts.Create(ctx, &core.ServiceAccount{ObjectMeta: obj}, meta.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.RbacV1().Roles(testNamespace).Create(ctx, &rbac.Role{ObjectMeta: obj, Rules: rules}, meta.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.RbacV1().RoleBindings(testNamespace).Create(ctx, &rbac.RoleBinding{
		ObjectMeta: obj, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: name},
		Subjects: []rbac.Subject{{Kind: "ServiceAccount", Namespace: testNamespace, Name: name}},
	}, meta.CreateOptions{})
	require.NoError(t, err)
	issued, err := accounts.CreateToken(ctx, name, &authn.TokenRequest{}, meta.CreateOptions{})
	require.NoError(t, err)
	out := rest.AnonymousClientConfig(cfg)
	out.BearerToken = issued.Status.Token
	return out
}

func newTrial(t *testing.T, extra ...rbac.PolicyRule) *trial {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS for the diskless workflow trial")
	}
	ctrl.SetLogger(logr.Discard())
	e := &envtest.Environment{UseExistingCluster: new(false),
		CRDDirectoryPaths:     []string{"crd.yaml", "../../../config/crd/bases/core.orka.ai_tasks.yaml"},
		ErrorIfCRDPathMissing: true}
	cfg, err := e.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	sc := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sc))
	require.NoError(t, v1.AddToScheme(sc))
	registerWorkflows(sc)
	admin, err := client.NewWithWatch(cfg, client.Options{Scheme: sc})
	require.NoError(t, err)
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	author := principal(t, cfg, cs, "author",
		rbac.PolicyRule{APIGroups: []string{workflowKind.Group}, Resources: []string{"workflows"},
			Verbs: []string{"create", "get"}},
		rbac.PolicyRule{APIGroups: []string{v1.GroupVersion.Group}, Resources: []string{"tasks"},
			Verbs: []string{"create", "get"}},
		rbac.PolicyRule{APIGroups: []string{v1.GroupVersion.Group}, Resources: []string{"agents"},
			ResourceNames: []string{"allowed"},
			Verbs:         []string{"use"}},
	)
	observerRules := append(extra,
		rbac.PolicyRule{APIGroups: []string{workflowKind.Group}, Resources: []string{"workflows"},
			Verbs: []string{"get", "list", "watch"}},
		rbac.PolicyRule{APIGroups: []string{workflowKind.Group}, Resources: []string{"workflows/status"},
			Verbs: []string{"update"}},
	)
	observer := principal(t, cfg, cs, "observer", observerRules...)
	f := &trial{config: observer, authorConfig: author}
	f.templates = catalog{}
	f.client, err = client.New(observer, client.Options{})
	require.NoError(t, err)
	self := &authn.SelfSubjectReview{}
	require.NoError(t, f.client.Create(t.Context(), self))
	f.operator = self.Status.UserInfo.Username
	f.author, err = client.New(author, client.Options{})
	require.NoError(t, err)
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	results := sqlite.NewStore(db, ":memory:")
	f.tasks = &controller.TaskReconciler{Client: admin, Scheme: sc, JobBuilder: controller.NewJobBuilder(admin),
		SessionManager: controller.NewSessionManager(results), WebhookNotifier: controller.NewWebhookNotifier(),
		Recorder: record.NewFakeRecorder(256), ResultStore: results, PlanStore: results, ControllerNamespace: testNamespace}
	f.api = runner.Client{Namespace: testNamespace, Token: author.BearerToken, Server: f.serve(t, cs)}
	return f
}

func (f *trial) serve(t *testing.T, cs kubernetes.Interface) string {
	t.Helper()
	admin := f.tasks.Client
	orka.NewServer(admin, nil, orka.ServerConfig{AgentUseAuthorization: true})
	h := orka.NewHandlers(orka.HandlersConfig{
		Client: admin, APIReader: admin, KubeClient: cs, WatchNamespace: testNamespace,
		EnforceNamespaceIsolation: true, ResultStore: f.tasks.ResultStore})
	app := fiber.New()
	app.Use(orka.NewAuthMiddleware(admin))
	app.Post("/api/v1/tasks", func(c fiber.Ctx) error {
		started := time.Now()
		f.posts.Add(1)
		err := h.CreateTask(c)
		if err == nil {
			f.lastPost.Store(&started)
			f.creates.Add(1)
		}
		return err
	})
	app.Get("/api/v1/tasks/:id", h.GetTask)
	app.Get("/api/v1/tasks/:id/result", h.GetTaskResult)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { require.NoError(t, app.Shutdown()); require.NoError(t, <-done) })
	return "http://" + ln.Addr().String()
}

func (f *trial) create(t *testing.T, name, definition string) ctrl.Request {
	t.Helper()
	ref, err := f.register(name, []byte(definition))
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: testNamespace, Name: name}
	require.NoError(t, submit(t.Context(), f.author, key, ref))
	return ctrl.Request{NamespacedName: key}
}

func (f *trial) read(t *testing.T, req ctrl.Request) *workflow {
	t.Helper()
	o := &workflow{}
	require.NoError(t, f.client.Get(t.Context(), req.NamespacedName, o))
	return o
}

func (f *trial) state(t *testing.T, req ctrl.Request) runner.Checkpoint {
	t.Helper()
	if state := f.read(t, req).Status; state != nil {
		return *state
	}
	return runner.Checkpoint{}
}

func (f *trial) step(t *testing.T, req ctrl.Request, name, phase string, attempt ...int64) *runner.Progress {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		p := f.state(t, req).Steps[name]
		if p != nil && p.Phase == phase && (phase != "Running" || p.Task.UID != "") &&
			(len(attempt) == 0 || p.Attempt == attempt[0]) {
			return p
		}
	}
	t.Fatalf("waiting for %s to reach %s; last state: %+v", name, phase, f.state(t, req).Steps[name])
	return nil
}

func (f *trial) finish(t *testing.T, p *runner.Progress, result string) {
	t.Helper()
	ctx := t.Context()
	r := f.tasks
	req := ctrl.Request{NamespacedName: client.ObjectKey{Name: p.Task.Name, Namespace: testNamespace}}
	var task v1.Task
	for range 6 {
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, req.NamespacedName, &task))
		if task.Status.Phase == v1.TaskPhaseRunning {
			break
		}
	}
	require.Equal(t, v1.TaskPhaseRunning, task.Status.Phase, task.Status.Message)
	require.Equal(t, p.Task.UID, string(task.UID))
	var job batch.Job
	require.NoError(t, r.Get(ctx, client.ObjectKey{Name: task.Status.JobName, Namespace: testNamespace}, &job))
	require.True(t, meta.IsControlledBy(&job, &task))
	require.NoError(t, r.ResultStore.SaveResult(ctx, testNamespace, task.Name, []byte(result)))
	task.Status.ResultRef = &v1.ResultReference{Available: true}
	require.NoError(t, r.Status().Update(ctx, &task))
	job.Status.Succeeded = 1
	require.NoError(t, r.Status().Update(ctx, &job))
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, req.NamespacedName, &task))
	require.Equal(t, v1.TaskPhaseSucceeded, task.Status.Phase)
}

func TestDisklessWorkflow(t *testing.T) {
	f := newTrial(t)
	t.Run("agent-use", f.testAgentUse)
	t.Run("missed-task-event", f.testFallback)
	t.Run("two-managers", f.testManagers)
	t.Run("rollback-and-stale-reader", f.testReplay)
	t.Run("crash-at-each-submission", f.testCrash)
}

func (f *trial) testAgentUse(t *testing.T) {
	definition := func(agent string) string {
		return "steps: [{name: review, task: {type: ai, agentRef: {name: " + agent + "}, prompt: review}}]"
	}
	before := f.creates.Load()
	req := f.create(t, "denied", definition("denied"))
	_, err := f.Reconcile(t.Context(), req)
	require.ErrorContains(t, err, "HTTP 403")
	require.Equal(t, before, f.creates.Load())
	req = f.create(t, "allowed", definition("allowed"))
	_, err = f.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, before+1, f.creates.Load())
}

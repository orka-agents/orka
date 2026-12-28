package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

func (f *trial) reconcile(t *testing.T, req ctrl.Request) {
	t.Helper()
	_, err := f.Reconcile(t.Context(), req)
	require.NoError(t, err)
}

func (f *trial) decision(t *testing.T, req ctrl.Request, name string, accept bool) {
	t.Helper()
	version := f.read(t, req).GetResourceVersion()
	require.NoError(t, f.decide(t.Context(), req.NamespacedName, name, version, f.operator, accept))
}

func (f *trial) testReplay(t *testing.T) {
	ctx := t.Context()
	req := f.create(t, "replay", `steps:
  - name: plan
    approval: Ready?
  - name: inspect
    needs: [plan]
    task: {type: container, image: fixture}`)
	f.reconcile(t, req)
	before := f.read(t, req)
	require.True(t, apierrors.IsForbidden(f.author.Status().Update(ctx, before.DeepCopy())))
	staleDecision, err := f.open(before.DeepCopy())
	require.NoError(t, err)
	f.decision(t, req, "plan", true)
	require.True(t, apierrors.IsConflict(staleDecision.Decide(ctx, "plan", false, "other")))
	stale, err := f.open(f.read(t, req))
	require.NoError(t, err)
	start := f.creates.Load()
	f.reconcile(t, req)
	original := f.state(t, req).Steps["inspect"].Task
	require.NotEmpty(t, original.UID)
	posts := f.posts.Load()
	require.True(t, apierrors.IsConflict(stale.Advance(ctx)))
	require.Equal(t, posts, f.posts.Load(), "a stale snapshot must stop before POST")
	current := f.read(t, req)
	current.Status = before.Status
	require.NoError(t, f.client.Status().Update(ctx, current))
	f.decision(t, req, "plan", true)
	f.reconcile(t, req)
	require.Equal(t, original, f.state(t, req).Steps["inspect"].Task)
	require.Equal(t, start+1, f.creates.Load())
	require.Equal(t, posts+1, f.posts.Load())

	decline := f.create(t, "decline", "steps: [{name: plan, approval: Confirm}]")
	f.reconcile(t, decline)
	f.decision(t, decline, "plan", false)
	f.reconcile(t, decline)
	p := f.state(t, decline).Steps["plan"]
	require.Equal(t, "Declined", p.Phase)
	require.Equal(t, f.operator, p.DecidedBy)
	require.NotZero(t, p.DecidedAt)
}

const (
	crashCode  = 37
	beforePost = "before-post"
	beforeBind = "before-uid"
	afterBind  = "after-uid"
)

type crashPoint struct {
	Step     string
	Attempt  int64
	Boundary string
}

type crashStore struct {
	runner.Store
	crashPoint
}

func (s crashStore) Save(ctx context.Context, state runner.Checkpoint) error {
	p := state.Steps[s.Step]
	if p.Phase != "Running" || p.Attempt != s.Attempt {
		return s.Store.Save(ctx, state)
	}
	if s.Boundary == beforeBind && p.Task.UID != "" {
		os.Exit(crashCode)
	}
	if err := s.Store.Save(ctx, state); err != nil {
		return err
	}
	if (s.Boundary == beforePost && p.Task.UID == "") || (s.Boundary == afterBind && p.Task.UID != "") {
		os.Exit(crashCode)
	}
	return nil
}

type crashInput struct {
	Host, Server     string
	CA               []byte
	Observer, Author string
	Request          ctrl.Request
	Point            crashPoint
}

func TestCrashProcess(t *testing.T) {
	if os.Getenv("ORKA_WORKFLOW_CRASH_CHILD") != "1" {
		t.Skip("subprocess for TestDisklessWorkflow")
	}
	var in crashInput
	require.NoError(t, json.NewDecoder(os.Stdin).Decode(&in))
	cfg := &rest.Config{Host: in.Host, BearerToken: in.Observer, TLSClientConfig: rest.TLSClientConfig{CAData: in.CA}}
	kube, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	a := runner.Client{Namespace: testNamespace, Server: in.Server, Token: in.Author}
	obj := &workflow{}
	require.NoError(t, kube.Get(t.Context(), in.Request.NamespacedName, obj))
	store := crashStore{statusStore{client: kube, object: obj}, in.Point}
	tpl, err := a.Compile([]byte(example(t, "msrc")))
	require.NoError(t, err)
	r, err := tpl.Open(store)
	require.NoError(t, err)
	require.NoError(t, r.Advance(t.Context()))
	t.Fatal("crash point not reached")
}

func (f *trial) interrupt(t *testing.T, req ctrl.Request, name string, attempt int64) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	before := f.creates.Load()
	for _, boundary := range []string{beforePost, beforeBind, afterBind} {
		in := crashInput{Host: f.config.Host, CA: f.config.CAData, Observer: f.config.BearerToken, Server: f.api.Server,
			Author: f.api.Token, Request: req, Point: crashPoint{name, attempt, boundary}}
		data, err := json.Marshal(in)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCrashProcess$")
		cmd.Env = []string{"ORKA_WORKFLOW_CRASH_CHILD=1"}
		cmd.Stdin = bytes.NewReader(data)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, crashCode, exit.ExitCode(), "%s attempt %d %s: %s", name, attempt, boundary, out)
		p := f.state(t, req).Steps[name]
		require.Equal(t, attempt, p.Attempt)
		require.NotEmpty(t, p.Task.Name)
		require.Equal(t, boundary == afterBind, p.Task.UID != "", "only the final crash should leave the UID committed")
		if boundary == beforeBind {
			before++
		}
		require.Equal(t, before, f.creates.Load())
	}
}

func example(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../examples/" + name + ".yaml")
	require.NoError(t, err)
	return strings.Replace(string(data), "interval: 30m", "interval: 100ms", 1)
}

func (f *trial) testCrash(t *testing.T) {
	req := f.create(t, "crash", example(t, "msrc"))
	initial := f.creates.Load()
	f.interrupt(t, req, "triage", 1)
	f.reconcile(t, req)
	f.finish(t, f.state(t, req).Steps["triage"], "ok")
	f.reconcile(t, req)
	f.decision(t, req, "accept-plan", true)
	f.interrupt(t, req, "upstream-release", 1)
	f.interrupt(t, req, "downstream-handoff", 1)
	f.reconcile(t, req)
	for _, step := range []string{"upstream-release", "downstream-handoff"} {
		f.finish(t, f.state(t, req).Steps[step], "ok")
	}
	for i, verdict := range []string{"Pending", "Complete"} {
		f.interrupt(t, req, "global-rollout", int64(i+1))
		f.reconcile(t, req)
		p := f.state(t, req).Steps["global-rollout"]
		f.finish(t, p, fmt.Sprintf(`{"subject":"demo-v2","verdict":%q}`, verdict))
		f.reconcile(t, req)
		state := f.state(t, req)
		if verdict == "Pending" {
			require.Equal(t, "Pending", state.Steps["closeout"].Phase)
			require.Equal(t, "Waiting", state.Steps["global-rollout"].Phase)
			time.Sleep(time.Until(state.Steps["global-rollout"].Next))
		}
	}
	f.decision(t, req, "closeout", true)
	require.Equal(t, "Approved", f.state(t, req).Steps["closeout"].Phase)
	require.Equal(t, initial+5, f.creates.Load(), "fifteen process interruptions must still create only five Tasks")
	t.Log("five submissions recovered in fresh processes at three interruption boundaries each")
}

func TestStatusResponseKeepsRunnerProgress(t *testing.T) {
	obj := &workflow{}
	obj.UID = "run"
	obj.ResourceVersion = "1"
	kube := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(_ context.Context, _ client.Client, sub string, body client.Object,
			_ ...client.SubResourceUpdateOption) error {
			require.Equal(t, "status", sub)
			body.SetResourceVersion("2")
			response, err := json.Marshal(body)
			require.NoError(t, err)
			return json.Unmarshal(response, body)
		},
	}).Build()
	step := &runner.Progress{Phase: "Running"}
	state := runner.Checkpoint{ID: "run", Steps: map[string]*runner.Progress{"check": step}}
	store := statusStore{client: kube, object: obj}
	require.NoError(t, store.Save(t.Context(), state))
	step.Task.UID = "accepted"
	require.Equal(t, "accepted", state.Steps["check"].Task.UID)
	require.Equal(t, "2", obj.ResourceVersion)
}

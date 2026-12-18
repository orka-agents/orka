package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	rbac "k8s.io/api/rbac/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

func TestTaskHandoff(t *testing.T) {
	b := buildController(t, newTrial(t, rbac.PolicyRule{APIGroups: []string{v1.GroupVersion.Group},
		Resources: []string{"tasks"}, Verbs: []string{"list", "watch"}}))
	var terminal time.Time
	b.tasks.Client = interceptor.NewClient(b.tasks.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object,
			opts ...client.SubResourceUpdateOption) error {
			err := c.SubResource(sub).Update(ctx, o, opts...)
			if task, ok := o.(*v1.Task); ok && err == nil && terminal.IsZero() && task.Status.Phase.IsTerminal() {
				terminal = time.Now()
			}
			return err
		},
	})
	file := filepath.Join(t.TempDir(), "chain.yaml")
	require.NoError(t, os.WriteFile(file, []byte(`steps:
  - {name: one, task: &task {type: container, image: fixture}}
  - {name: two, needs: [one], task: *task}
  - {name: three, needs: [two], task: *task}
  - {name: four, needs: [three], task: *task}
`), 0600))
	for _, mode := range []string{"poll", "watch"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{file}
			if mode == "watch" {
				args = []string{"--watch-tasks", file}
			}
			stop := b.start(t, args...)
			req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: testNamespace, Name: mode}}
			before := b.creates.Load()
			out, err := b.command(t, b.authorConfig, "submit", file, mode).CombinedOutput()
			require.NoError(t, err, string(out))
			p := b.step(t, req, "one", "Running")
			id := string(b.read(t, req).UID)
			for _, next := range []string{"two", "three", "four"} {
				var task v1.Task
				key := client.ObjectKey{Namespace: testNamespace, Name: p.Task.Name}
				require.NoError(t, b.tasks.Get(t.Context(), key, &task))
				require.Equal(t, id, task.Labels[runner.RunLabel])
				terminal = time.Time{}
				b.finish(t, p, "ok")
				require.NotZero(t, terminal)
				p = b.step(t, req, next, "Running")
				elapsed := b.lastPost.Load().Sub(terminal)
				t.Logf("%s: terminal status acknowledged -> %s POST: %s", mode, next, elapsed)
			}
			b.finish(t, p, "ok")
			b.step(t, req, "four", "Succeeded")
			stop()
			require.Equal(t, before+4, b.creates.Load())
		})
	}
}

func TestOnlyCurrentTaskWakesWorkflow(t *testing.T) {
	step := &runner.Progress{Phase: "Running"}
	step.Task.Name, step.Task.UID, step.Task.Submission = "check", "current", "intent"
	w := &workflow{Status: &runner.Checkpoint{ID: "run", Steps: map[string]*runner.Progress{"check": step}}}
	w.Name, w.Namespace, w.UID = "response", testNamespace, "run"
	task := &meta.PartialObjectMetadata{ObjectMeta: meta.ObjectMeta{
		Name: "check", UID: "current", Namespace: testNamespace,
		Labels: map[string]string{runner.RunLabel: "run"}, Annotations: map[string]string{runner.SubmissionKey: "intent"},
	}}
	route := func(o *meta.PartialObjectMetadata) []ctrl.Request {
		kube := fake.NewClientBuilder().WithIndex(&workflow{}, runner.RunLabel, runID).WithObjects(w).Build()
		return (workflowController{client: kube, api: runner.Client{Namespace: testNamespace}}).taskRequests(t.Context(), o)
	}
	require.Equal(t, []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(w)}}, route(task))
	for _, change := range []func(*meta.PartialObjectMetadata){
		func(o *meta.PartialObjectMetadata) { o.UID = "old" },
		func(o *meta.PartialObjectMetadata) { o.Name = "other" },
		func(o *meta.PartialObjectMetadata) { o.Namespace = "other" },
		func(o *meta.PartialObjectMetadata) { o.Labels[runner.RunLabel] = "another-run" },
		func(o *meta.PartialObjectMetadata) { o.Annotations[runner.SubmissionKey] = "other" },
	} {
		stale := task.DeepCopy()
		change(stale)
		require.Empty(t, route(stale))
	}
	step.Phase = "Waiting"
	require.Empty(t, route(task), "an earlier probe cannot wake a delayed step")
}

func (f *trial) testFallback(t *testing.T) {
	req := f.create(t, "fallback", example(t, "dependabot"))
	c := f.workflowController
	synced := false
	c.taskWatchSynced = func() bool { return synced }
	poll := func() time.Duration {
		result, err := c.Reconcile(t.Context(), req)
		require.NoError(t, err)
		return result.RequeueAfter
	}
	require.InDelta(t, 2, poll().Seconds(), 0.5)
	synced = true
	require.InDelta(t, 30, poll().Seconds(), 0.5)
	p := f.state(t, req).Steps["inspect-update"]
	f.finish(t, p, "ok")
	poll()
	require.NotEmpty(t, f.state(t, req).Steps["required-checks"].Task.UID)
}

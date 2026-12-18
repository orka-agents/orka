package main

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type firstReadBarrier struct {
	client.Client
	joined *atomic.Int32
	ready  chan struct{}
}

func (b firstReadBarrier) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	if err := b.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key.Name == "race-response" {
		if b.joined.Add(1) == 2 {
			close(b.ready)
		}
		select {
		case <-b.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *trial) startManagers(t *testing.T, id string) *atomic.Int32 {
	t.Helper()
	var conflicts, joined atomic.Int32
	ready := make(chan struct{})
	for i := range 2 {
		mgr, err := ctrl.NewManager(f.config, ctrl.Options{
			Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{testNamespace: {}}},
			Metrics: metrics.Options{BindAddress: "0"}, HealthProbeBindAddress: "0", LeaderElection: false,
		})
		require.NoError(t, err)
		reader, err := client.New(f.config, client.Options{})
		require.NoError(t, err)
		c := workflowController{api: f.api, client: firstReadBarrier{reader, &joined, ready}}
		selected := predicate.NewPredicateFuncs(func(o client.Object) bool { return strings.HasPrefix(o.GetName(), "race-") })
		worker := reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
			result, err := c.Reconcile(ctx, req)
			if apierrors.IsConflict(err) {
				conflicts.Add(1)
			}
			return result, err
		})
		err = ctrl.NewControllerManagedBy(mgr).For(workflowObject()).Named(fmt.Sprintf("trial-%s-%d", id, i)).
			WithEventFilter(selected).Complete(worker)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- mgr.Start(ctx) }()
		t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	}
	return &conflicts
}

func (f *trial) testManagers(t *testing.T) {
	before := f.creates.Load()
	req := f.create(t, "race-response", example(t, "msrc"))
	initial, err := f.open(t.Context(), f.read(t, req))
	require.NoError(t, err)
	conflicts := f.startManagers(t, initial.ID)
	f.finish(t, f.step(t, req, "triage", running), "ok")
	f.step(t, req, "accept-plan", approval)
	require.Positive(t, conflicts.Load(), "both managers must compete for the initial intent")
	f.decision(t, req, "accept-plan", true)
	release := f.step(t, req, "upstream-release", running)
	handoff := f.step(t, req, "downstream-handoff", running)
	require.NotEqual(t, release.Task.UID, handoff.Task.UID)
	f.finish(t, handoff, "ok")
	f.step(t, req, "downstream-handoff", succeeded)
	require.Equal(t, pending, f.state(t, req).Steps["global-rollout"].Phase)
	f.finish(t, release, "ok")
	probe := f.step(t, req, "global-rollout", running)
	f.finish(t, probe, `{"subject":"demo-v2","verdict":"Pending"}`)
	next := f.awaitStep(t, req, "global-rollout", func(p *progress) bool {
		return p.Attempt == 2 && p.Task.UID != ""
	})
	require.NotEqual(t, probe.Task.UID, next.Task.UID)
	require.Equal(t, pending, f.state(t, req).Steps["closeout"].Phase)
	f.finish(t, next, `{"subject":"demo-v2","verdict":"Complete"}`)
	f.step(t, req, "closeout", approval)
	f.decision(t, req, "closeout", true)
	require.Equal(t, before+5, f.creates.Load())

	update := f.create(t, "race-update", example(t, "dependabot"))
	f.finish(t, f.step(t, update, "inspect-update", running), "ok")
	f.finish(t, f.step(t, update, "required-checks", running), `{"subject":"demo-revision-2","verdict":"Complete"}`)
	f.step(t, update, "review", approval)
	f.decision(t, update, "review", true)
	for _, key := range []ctrl.Request{req, update} {
		r, err := f.open(t.Context(), f.read(t, key))
		require.NoError(t, err)
		phase, _ := r.status()
		require.Equal(t, succeeded, phase)
	}
	require.Equal(t, before+7, f.creates.Load())
	t.Logf("two active managers, %d status conflicts, 5 response and 2 dependency Tasks", conflicts.Load())
}

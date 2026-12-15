package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrl "sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func deferredClaimHandoffRun(t *testing.T, reconciler *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor) *store.MonitorRun {
	t.Helper()
	run := &store.MonitorRun{
		ID: "repair-wait", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Phase: repositoryMonitorRunPhaseRunning, StartedAt: time.Now(),
		Trigger: repositoryMonitorTriggerLabelCommand, CommandEventID: "fix-31",
		TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 31, TargetSHA: "head31",
	}
	require.NoError(t, reconciler.Store.CreateMonitorRun(t.Context(), run))
	_, deferred, err := reconciler.deferRepositoryMonitorClaimHandoff(t.Context(), monitor, run, errRepositoryMonitorBranchClaimHandoffPending)
	require.NoError(t, err)
	require.True(t, deferred)
	return run
}

func TestRepositoryMonitorSuspendedReconcileRequeuesForClaimHandoffWakeup(t *testing.T) {
	ctx := t.Context()
	monitor, secret := repositoryMonitorInventoryTestObjects("handoff-suspended")
	monitor.Spec.Suspend = new(true)
	cl := fake.NewClientBuilder().WithScheme(newTestScheme()).WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: newTestScheme(), Store: setupControllerSQLiteStore(t), claimHandoffRetryDelay: time.Hour}
	deferredClaimHandoffRun(t, reconciler, monitor)

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.LessOrEqual(t, result.RequeueAfter, time.Hour)
}

func TestRepositoryMonitorWakeupRequeueSuspendedIgnoresSettleRuns(t *testing.T) {
	ctx := t.Context()
	monitor, _ := repositoryMonitorInventoryTestObjects("settle-suspended")
	reconciler := &RepositoryMonitorReconciler{Store: setupControllerSQLiteStore(t)}
	require.NoError(t, reconciler.Store.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: "settle-wait", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(time.Hour), Trigger: repositoryMonitorRunTriggerSettle,
	}))

	next, _, err := reconciler.repositoryMonitorWakeupRequeue(ctx, monitor, true)
	require.NoError(t, err)
	require.Zero(t, next)
	next, due, err := reconciler.repositoryMonitorWakeupRequeue(ctx, monitor, false)
	require.NoError(t, err)
	require.Positive(t, next)
	require.False(t, due)
}

func TestRepositoryMonitorWakeupRequeueKeepsHandoffThatBecameDue(t *testing.T) {
	ctx := t.Context()
	monitor, _ := repositoryMonitorInventoryTestObjects("handoff-due")
	reconciler := &RepositoryMonitorReconciler{Store: setupControllerSQLiteStore(t), claimHandoffRetryDelay: 20 * time.Millisecond}
	run := deferredClaimHandoffRun(t, reconciler, monitor)
	waiting, err := reconciler.Store.GetMonitorRun(ctx, monitor.Namespace, run.ID)
	require.NoError(t, err)
	dormant, err := store.MonitorRunIsDormantWakeup(ctx, reconciler.Store, *waiting, waiting.StartedAt.Add(-time.Millisecond))
	require.NoError(t, err)
	require.True(t, dormant)

	require.Eventually(t, func() bool { return !waiting.StartedAt.After(time.Now()) }, time.Second, time.Millisecond)
	dormant, err = store.MonitorRunIsDormantWakeup(ctx, reconciler.Store, *waiting, time.Now())
	require.NoError(t, err)
	require.False(t, dormant)

	next, due, err := reconciler.repositoryMonitorWakeupRequeue(ctx, monitor, false)
	require.NoError(t, err)
	require.Equal(t, time.Second, next)
	require.True(t, due)
}

func TestRepositoryMonitorClaimHandoffDeferralWritesMatchingMarker(t *testing.T) {
	ctx := t.Context()
	monitor, _ := repositoryMonitorInventoryTestObjects("handoff-marker-first")
	reconciler := &RepositoryMonitorReconciler{Store: setupControllerSQLiteStore(t), claimHandoffRetryDelay: time.Hour}
	run := deferredClaimHandoffRun(t, reconciler, monitor)
	events, _, err := reconciler.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorClaimHandoffEvent,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	waiting, err := reconciler.Store.GetMonitorRun(ctx, monitor.Namespace, run.ID)
	require.NoError(t, err)
	wakeup, err := store.MonitorRunIsWakeup(ctx, reconciler.Store, *waiting)
	require.NoError(t, err)
	require.True(t, wakeup)

	stale := *waiting
	stale.StartedAt = stale.StartedAt.Add(time.Minute)
	wakeup, err = store.MonitorRunIsWakeup(ctx, reconciler.Store, stale)
	require.NoError(t, err)
	require.False(t, wakeup)
}

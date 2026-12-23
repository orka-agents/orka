package controller

import (
	"errors"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func recoveredSessionCleanupPool(t *testing.T, d *ACPDispatcher, task *corev1alpha1.Task) *corev1alpha1.RuntimePool {
	t.Helper()
	controller, err := d.Epochs.CurrentFence(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	execution := task.Status.Execution
	return &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: execution.RuntimePoolName, UID: "recovery-pool-uid"},
		Spec: corev1alpha1.RuntimePoolSpec{
			ExecutionWorkspace: &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{Provider: corev1alpha1.WorkspaceProviderAgentSandbox},
			Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Profile: corev1alpha1.RuntimePoolProfileSpec{Digest: execution.RuntimeSessionProfileDigest},
			},
		},
		Status: corev1alpha1.RuntimePoolStatus{ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
			RuntimeInstanceID: execution.RuntimeInstanceID, BootID: execution.RuntimeSessionSupervisorBootID,
			ControllerEpoch: controller.Epoch, ProfileDigest: execution.RuntimeSessionProfileDigest,
		}},
	}
}

func TestSessionDeletionRefusesUnprovenRuntimeCleanup(t *testing.T) {
	t.Parallel()
	pool := func(mutate func(*corev1alpha1.RuntimePool)) func(*testing.T, *ACPDispatcher, *corev1alpha1.Task) client.Object {
		return func(t *testing.T, d *ACPDispatcher, task *corev1alpha1.Task) client.Object {
			pool := recoveredSessionCleanupPool(t, d, task)
			mutate(pool)
			return pool
		}
	}
	for _, test := range []struct {
		name    string
		runtime func(*testing.T, *ACPDispatcher, *corev1alpha1.Task) client.Object
	}{
		{name: "missing pool"},
		{name: "no recorded runtime", runtime: func(t *testing.T, d *ACPDispatcher, task *corev1alpha1.Task) client.Object {
			unrelated := recoveredSessionCleanupPool(t, d, task)
			task.Status.Execution.RuntimePoolName, task.Status.Execution.RuntimePoolUID = "", ""
			return unrelated
		}},
		{name: "replaced instance", runtime: pool(func(p *corev1alpha1.RuntimePool) { p.Status.ActiveInstance.RuntimeInstanceID = "replacement.boot" })},
		{name: "replaced pool", runtime: pool(func(p *corev1alpha1.RuntimePool) { p.UID = "replacement-pool-uid" })},
		{name: "restarted supervisor", runtime: pool(func(p *corev1alpha1.RuntimePool) { p.Status.ActiveInstance.BootID = "replacement-boot" })},
		{name: "changed profile", runtime: pool(func(p *corev1alpha1.RuntimePool) {
			p.Status.ActiveInstance.ProfileDigest = testControlDigestForDispatcher("other")
		})},
		{name: "replaced AgentRuntime", runtime: func(_ *testing.T, _ *ACPDispatcher, task *corev1alpha1.Task) client.Object {
			execution := task.Status.Execution
			execution.RuntimePoolName, execution.RuntimePoolUID = "", ""
			execution.AgentRuntimeName, execution.AgentRuntimeUID = "external-runtime", "original-runtime-uid"
			return &corev1alpha1.AgentRuntime{ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: "external-runtime", UID: "replacement-runtime-uid"}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			d, task, _, fence := validationRecoveryFixture(t, false)
			if test.runtime != nil {
				if err := d.Client.Create(t.Context(), test.runtime(t, d, task)); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.Client.Status().Update(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			controller, err := d.Epochs.CurrentFence(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ready, err := d.reconcileRecoveredRuntimeSession(t.Context(), task, task.UID, true,
				&sessionRuntimeCleanupFence{controller: controller, runtimeEpoch: fence.ControllerEpoch})
			if ready || !errors.Is(err, store.ErrConflict) {
				t.Errorf("Session cleanup = %v, %v, want a conflict", ready, err)
			}
			if err := d.Client.Get(t.Context(), client.ObjectKeyFromObject(task), task); err != nil {
				t.Fatal(err)
			}
			if runtimeSessionCleanupCompleteForUID(task, task.UID) {
				t.Error("unproven cleanup was recorded as complete")
			}
		})
	}
}

func TestSettledTaskCleanupCompletesWhenItsRuntimeInstanceIsGone(t *testing.T) {
	t.Parallel()
	for _, settled := range []bool{false, true} {
		t.Run(map[bool]string{false: "before settlement", true: "after settlement"}[settled], func(t *testing.T) {
			t.Parallel()
			d, task, _, _ := validationRecoveryFixture(t, false)
			if err := d.Client.Status().Update(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			pool := recoveredSessionCleanupPool(t, d, task)
			pool.Status.ActiveInstance.RuntimeInstanceID = "replacement.boot"
			if err := d.Client.Create(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
			if ready, err := d.reconcileRecoveredRuntimeSession(t.Context(), task, task.UID, settled, nil); err != nil || !ready {
				t.Fatalf("Task cleanup = %v, %v", ready, err)
			}
			if err := d.Client.Get(t.Context(), client.ObjectKeyFromObject(task), task); err != nil {
				t.Fatal(err)
			}
			if recorded := runtimeSessionCleanupCompleteForUID(task, task.UID); recorded != settled {
				t.Errorf("cleanup recorded = %v, want %v", recorded, settled)
			}
		})
	}
}

func TestExternalRuntimeCleanupRefusesInstanceOutsideItsSnapshot(t *testing.T) {
	f := newSessionCleanupAuthorityClientFixture(t, false, nil)
	runtime := &corev1alpha1.AgentRuntime{}
	if err := f.base.client.Get(f.base.ctx, client.ObjectKeyFromObject(f.base.runtime), runtime); err != nil {
		t.Fatal(err)
	}
	f.task.Status.Execution.RuntimeInstanceID = "replacement.boot"
	runtime.Status.ObservedCapabilities.RuntimeInstanceID = "replacement.boot"
	runtime.Status.ObservedCapabilities.ControllerEpoch = f.owner.Epoch
	if err := f.base.client.Status().Update(f.base.ctx, runtime); err != nil {
		t.Fatal(err)
	}
	if ready, err := f.base.dispatcher.reconcileRecoveredRuntimeSession(f.base.ctx, f.task, f.task.UID, false, nil); ready || err == nil {
		t.Fatalf("cleanup = %v, %v, want a refusal", ready, err)
	}
}

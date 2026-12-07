/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func reservedWriteTestTask(poolName, poolUID string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "reserving", UID: "reserving-uid"},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: "prompt-1", RequestDigest: "sha256:request",
			RuntimePoolName: poolName, RuntimePoolUID: poolUID,
		}},
	}
}

func TestPatchReservedExecutionForPoolChecksTheBindingItWritesOn(t *testing.T) {
	t.Parallel()
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: "pool-uid"}}
	reserve := func(status *corev1alpha1.TaskExecutionStatus) { status.State = corev1alpha1.TaskExecutionStateReserved }

	stored := reservedWriteTestTask(pool.Name, string(pool.UID))
	r := newUnitReconciler(newTestScheme(), stored)
	dispatcher := &ACPDispatcher{Client: r.Client, APIReader: r.Client}
	inHand := stored.DeepCopy()
	bound, err := dispatcher.patchReservedExecutionForPool(context.Background(), inHand, pool, reserve)
	if err != nil || !bound || inHand.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved {
		t.Fatalf("bound=%t err=%v state=%s, want the Reserved write", bound, err, inHand.Status.Execution.State)
	}

	rebound := reservedWriteTestTask("replacement", "replacement-uid")
	r = newUnitReconciler(newTestScheme(), rebound)
	dispatcher = &ACPDispatcher{Client: r.Client, APIReader: r.Client}
	inHand = reservedWriteTestTask(pool.Name, string(pool.UID))
	bound, err = dispatcher.patchReservedExecutionForPool(context.Background(), inHand, pool, reserve)
	if err != nil || bound {
		t.Fatalf("bound=%t err=%v, want no write for a Task rebound to another pool", bound, err)
	}
	current := &corev1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(rebound), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued {
		t.Fatalf("rebound Task state = %s, want it untouched", current.Status.Execution.State)
	}
}

func TestDispatcherWakeRecordsTheFirstPendingWakeup(t *testing.T) {
	t.Parallel()
	d := &ACPDispatcher{}
	d.Wake()
	first := d.wokenAt.Load()
	time.Sleep(time.Millisecond)
	d.Wake()
	if first == 0 || d.wokenAt.Load() != first {
		t.Fatalf("wokenAt = %d after a second wakeup, want the first (%d) kept", d.wokenAt.Load(), first)
	}
	if woken := d.wokenAt.Swap(0); woken != first {
		t.Fatalf("scan consumed %d, want %d", woken, first)
	}
}

func TestMarkACPStepUsesTheContextTimer(t *testing.T) {
	t.Parallel()
	markACPStep(context.Background(), "ignored")
	steps := newACPDispatchScanTimer(time.Now, false)
	ctx := withACPSteps(context.Background(), steps)
	markACPStep(ctx, "sessionLease")
	if len(steps.values) != 2 || steps.values[0] != "sessionLeaseMs" {
		t.Fatalf("steps = %v, want the marked step", steps.values)
	}
}

func TestRuntimeAdmissionTimingsRecordOnlyRealAdmissions(t *testing.T) {
	t.Parallel()
	clock := &steppingClock{now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	timings := &acpRuntimeAdmissionTimings{now: clock.Now, records: map[acpRuntimeAdmissionKey]*acpRuntimeAdmissionRecord{}}
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: "pool-uid"}}
	pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	r := newUnitReconciler(newTestScheme(), pool)

	timings.startupObserved(pool, 2)
	clock.Advance(300 * time.Millisecond)
	timings.credentialsSeeded(pool, 2)
	clock.Advance(200 * time.Millisecond)
	timings.served(context.Background(), r.Client, pool, 2)
	if len(timings.records) != 1 {
		t.Fatalf("records = %d, want the admission still open while the pool starts", len(timings.records))
	}
	setRuntimePoolAdmitting(t, r.Client, pool)
	timings.served(context.Background(), r.Client, pool, 2)
	if len(timings.records) != 0 {
		t.Fatal("serving did not report and close the admission")
	}
	timings.startupObserved(pool, 2)
	if len(timings.records) != 0 {
		t.Fatal("a pool already serving and accepting opened an admission record")
	}
}

func setRuntimePoolAdmitting(t *testing.T, c client.Client, pool *corev1alpha1.RuntimePool) {
	t.Helper()
	stored := &corev1alpha1.RuntimePool{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(pool), stored); err != nil {
		t.Fatal(err)
	}
	stored.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleServing
	stored.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAccepting
	if err := c.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	pool.Status.Lifecycle = stored.Status.Lifecycle
	pool.Status.AdmissionState = stored.Status.AdmissionState
}

func TestRuntimeAdmissionTimingsWaitForThePersistedStatus(t *testing.T) {
	t.Parallel()
	clock := &steppingClock{now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	timings := &acpRuntimeAdmissionTimings{now: clock.Now, records: map[acpRuntimeAdmissionKey]*acpRuntimeAdmissionRecord{}}
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: "pool-uid"}}
	pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	r := newUnitReconciler(newTestScheme(), pool)
	timings.startupObserved(pool, 3)

	local := pool.DeepCopy()
	local.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleServing
	local.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAccepting
	timings.served(context.Background(), r.Client, local, 3)
	if len(timings.records) != 1 {
		t.Fatal("a status write that never landed closed the admission")
	}

	clock.Advance(time.Second)
	setRuntimePoolAdmitting(t, r.Client, pool)
	timings.served(context.Background(), r.Client, pool, 3)
	if len(timings.records) != 0 {
		t.Fatal("the pass that landed the status did not report the admission")
	}
	timings.served(context.Background(), r.Client, pool, 3)
	if len(timings.records) != 0 {
		t.Fatal("a later pass reopened the admission")
	}
}

func TestRuntimeAdmissionTimingsMarkReadmissions(t *testing.T) {
	t.Parallel()
	timings := &acpRuntimeAdmissionTimings{now: time.Now, records: map[acpRuntimeAdmissionKey]*acpRuntimeAdmissionRecord{}}
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: "pool-uid"}}
	pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	timings.startupObserved(pool, 1)
	first := timings.records[acpRuntimeAdmissionKey{pool: pool.UID, sequence: 1}]
	if first == nil || first.readmission {
		t.Fatalf("first start record = %+v, want an admission that is not a readmission", first)
	}

	reopened := pool.DeepCopy()
	reopened.Status.ActiveInstance = &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "workspace:actor.boot"}
	reopened.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleDegraded
	timings.startupObserved(reopened, 2)
	again := timings.records[acpRuntimeAdmissionKey{pool: pool.UID, sequence: 2}]
	if again == nil || !again.readmission || again.reopenedFrom != corev1alpha1.RuntimePoolLifecycleDegraded {
		t.Fatalf("reopen record = %+v, want a readmission from Degraded", again)
	}
}

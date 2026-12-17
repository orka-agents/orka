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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func TestACPDispatcherQueuedTaskSettlementPredicate(t *testing.T) {
	now := time.Now().UTC()
	deleted := metav1.NewTime(now)
	tests := []struct {
		name          string
		entraIdentity string
		mutate        func(*corev1alpha1.Task)
		want          bool
	}{
		{name: "plain queued task", mutate: func(*corev1alpha1.Task) {}},
		{name: "deadline still ahead", mutate: func(task *corev1alpha1.Task) {
			task.Spec.Timeout = &metav1.Duration{Duration: time.Hour}
		}},
		{name: "deleting", want: true, mutate: func(task *corev1alpha1.Task) {
			task.DeletionTimestamp = &deleted
		}},
		{name: "cancelled phase", want: true, mutate: func(task *corev1alpha1.Task) {
			task.Status.Phase = corev1alpha1.TaskPhaseCancelled
		}},
		{name: "cancel requested", want: true, mutate: func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{labels.AnnotationCancelRequested: ""}
		}},
		{name: "deadline passed", want: true, mutate: func(task *corev1alpha1.Task) {
			task.Spec.Timeout = &metav1.Duration{Duration: time.Second}
		}},
		{name: "runtime refused by provider proxy", entraIdentity: "client-id", want: true, mutate: func(task *corev1alpha1.Task) {
			task.Status.AgentExecutionBinding.RuntimeType = corev1alpha1.AgentRuntimeClaude
		}},
		{name: "runtime served by provider proxy", entraIdentity: "client-id", mutate: func(task *corev1alpha1.Task) {
			task.Status.AgentExecutionBinding.RuntimeType = corev1alpha1.AgentRuntimeCodex
		}},
		{name: "bound external identity", want: true, mutate: func(task *corev1alpha1.Task) {
			task.Status.AgentExecutionBinding.Agent = &corev1alpha1.AgentExecutionAgentRef{
				Identity: &corev1alpha1.AgentExecutionIdentityRef{Issuer: "entra", ID: "identity", Instance: "tenant"},
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := runtimePoolReservationTestTask("queued", "queued-uid", "pool-uid")
			task.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
			task.Status.AgentExecutionBinding = testACPExecuteBindingForDispatcher()
			test.mutate(task)
			dispatcher := &ACPDispatcher{ACPProviderProxyEntraIdentity: test.entraIdentity}
			if got := dispatcher.queuedTaskMayNeedSettlementBeforeAdmission(task, now); got != test.want {
				t.Fatalf("queuedTaskMayNeedSettlementBeforeAdmission() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestACPDispatcherFullRuntimePoolScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	fixture := newPickupLoadFixture(t, ctx, 1, 0, 1)
	fixture.scan(t, ctx)
	waiting := &corev1alpha1.Task{}
	if err := fixture.kube.Get(ctx, types.NamespacedName{Namespace: "default", Name: "queued-00000"}, waiting); err != nil {
		t.Fatal(err)
	}
	if waiting.Status.Execution.Reason != corev1alpha1.TaskExecutionReasonWaitingForCapacity || waiting.Status.Execution.Message == "" {
		t.Fatalf("queued Task execution = %#v, want a recorded capacity wait", waiting.Status.Execution)
	}
	busy := &corev1alpha1.RuntimePool{}
	if err := fixture.kube.Get(ctx, types.NamespacedName{Namespace: "default", Name: pickupLoadBusyPool}, busy); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reservation := func(taskUID types.UID, expiresAt time.Time) corev1alpha1.RuntimePoolCapacityReservationStatus {
		return corev1alpha1.RuntimePoolCapacityReservationStatus{
			PoolUID: string(busy.UID), TaskUID: string(taskUID), Attempt: 1, ControllerEpoch: 1,
			RuntimeInstanceID: busy.Status.ActiveInstance.RuntimeInstanceID, ResidentSlots: 1, PromptSlots: 1,
			ReservedAt: metav1.NewTime(now.Add(-time.Minute)), ExpiresAt: metav1.NewTime(expiresAt),
		}
	}
	tests := []struct {
		name       string
		mutateTask func(*corev1alpha1.Task)
		mutatePool func(*corev1alpha1.RuntimePool)
		noPool     bool
		want       bool
	}{
		{name: "pool still full", want: true},
		{name: "pool freed a slot", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.ResidentSessions, pool.Status.Capacity.RunningPrompts = 0, 0
		}},
		{name: "pool raised its limits", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.MaxResidentSessions, pool.Status.Capacity.MaxRunningPrompts = 2, 2
		}},
		{name: "pool stopped admitting", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionDraining
		}},
		{name: "pool replaced", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.UID = "replacement-pool-uid"
		}},
		{name: "pool holds an expired reservation", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.Reservations = append(pool.Status.Capacity.Reservations, reservation("other-uid", now.Add(-time.Second)))
		}},
		{name: "pool already holds this Task's reservation", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.Reservations = append(pool.Status.Capacity.Reservations, reservation(waiting.UID, now.Add(time.Minute)))
		}},
		{name: "pool missing", noPool: true},
		{name: "wait not recorded", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.Reason, task.Status.Execution.Message = "", ""
		}},
		{name: "recorded wait differs", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.Message = errACPRuntimePoolNotAdmitting.Error()
		}},
		{name: "reserved task", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
		}},
		{name: "older controller epoch", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.ControllerEpoch = 0
		}},
		{name: "pool identity not frozen", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.RuntimePoolUID = ""
		}},
		{name: "external runtime target", mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.AgentRuntimeName = "external"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task, pool := waiting.DeepCopy(), busy.DeepCopy()
			pool.ResourceVersion = ""
			if test.mutateTask != nil {
				test.mutateTask(task)
			}
			if test.mutatePool != nil {
				test.mutatePool(pool)
			}
			objects := []client.Object{pool}
			if test.noPool {
				objects = nil
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			dispatcher := &ACPDispatcher{Client: kube, Epochs: fixture.dispatcher.Epochs}
			scan := newACPFullRuntimePoolScan(dispatcher, now)
			if got := scan.stillFullFor(ctx, task); got != test.want {
				t.Fatalf("stillFullFor() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestACPDispatcherReserveTaskLeavesRecordedCapacityWaitUnwritten(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	fixture := newPickupLoadFixture(t, ctx, 0, 0, 1)
	reserve := func() pickupLoadSnapshot {
		t.Helper()
		before := fixture.counts.snapshot()
		reserved, _, err := fixture.dispatcher.reserveTask(ctx, fixture.newTask)
		if err != nil {
			t.Fatal(err)
		}
		if reserved != nil {
			t.Fatalf("reserveTask() reserved %s on a full RuntimePool", reserved.Name)
		}
		return fixture.counts.snapshot().since(before)
	}
	if first := reserve(); first.writes != 1 {
		t.Fatalf("first refusal: %s, want one write recording the capacity wait", first)
	}
	current := &corev1alpha1.Task{}
	if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.Execution.Reason != corev1alpha1.TaskExecutionReasonWaitingForCapacity {
		t.Fatalf("execution reason = %q, want %q", current.Status.Execution.Reason, corev1alpha1.TaskExecutionReasonWaitingForCapacity)
	}
	if repeated := reserve(); repeated.writes != 0 || repeated.liveTaskGets != 1 {
		t.Fatalf("repeated refusal: %s, want one live Task read and no write", repeated)
	}
}

func TestACPDispatcherScanDropsTasksAwaitingEpochRecovery(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*corev1alpha1.Task)
	}{
		{name: "newer controller epoch", mutate: func(task *corev1alpha1.Task) {
			task.Status.Execution.ControllerEpoch = 2
		}},
		{name: "unvalidated source identity", mutate: func(task *corev1alpha1.Task) {
			task.Status.AgentExecutionBinding.Task.UID = "original-task-uid"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			fixture := newPickupLoadFixture(t, ctx, 0, 0, 1)
			fixture.setNewPoolLoad(t, ctx, 0, 0)
			held := &corev1alpha1.Task{}
			if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), held); err != nil {
				t.Fatal(err)
			}
			test.mutate(held)
			if err := fixture.kube.Status().Update(ctx, held); err != nil {
				t.Fatal(err)
			}
			fixture.dispatcher.staleRecoveryMu.Lock()
			defer fixture.dispatcher.staleRecoveryMu.Unlock()
			cost, _ := fixture.scan(t, ctx)
			if cost.liveReads() != 0 {
				t.Fatalf("scan cost %s, want no live read for a Task held for recovery", cost)
			}
			after := &corev1alpha1.Task{}
			if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(held), after); err != nil {
				t.Fatal(err)
			}
			if after.ResourceVersion != held.ResourceVersion {
				t.Fatalf("held Task changed from %#v to %#v", held.Status.Execution, after.Status.Execution)
			}
		})
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"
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

func TestACPDispatcherSelectsQueuedAndReservedTargets(t *testing.T) {
	now := time.Now().UTC()
	items := make([]corev1alpha1.Task, 7)
	for i := range items {
		items[i] = *pickupLoadBulkTask(fmt.Sprintf("task-%d", i), corev1alpha1.TaskExecutionStateQueued, "", now)
	}
	items[0].Status.Execution = nil
	items[1].Status.AgentExecutionBinding = nil
	items[2].Status.Execution.State = corev1alpha1.TaskExecutionStateRunning
	items[3].Status.Execution.AgentRuntimeName = "  "
	items[4].Status.Execution.RuntimePoolName = " "
	items[5].Status.Execution.AgentRuntimeName = "also-external"
	items[6].Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	items[6].Status.Execution.RuntimePoolName = ""
	items[6].Status.Execution.AgentRuntimeName = "external"
	got := selectACPDispatchCandidates(items)
	if len(got) != 2 || got[0] != &items[3] || got[1] != &items[6] {
		t.Fatal("expected the original queued pool task and reserved external task in scan order")
	}
}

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
		{name: "bound external identity this controller no longer authorizes", want: true, mutate: func(task *corev1alpha1.Task) {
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
			if got := dispatcher.queuedTaskMayNeedSettlementBeforeAdmission(context.Background(), task, now); got != test.want {
				t.Fatalf("queuedTaskMayNeedSettlementBeforeAdmission() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestACPDispatcherRuntimePoolRefusalScan(t *testing.T) {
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
		unrecorded bool
	}{
		{name: "pool still full", want: true},
		{name: "full pool reopened before its counters dropped", want: true, mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState, pool.Status.Conditions = corev1alpha1.RuntimePoolAdmissionAccepting, nil
		}},
		{name: "session Task on a full pool", want: true, mutateTask: func(task *corev1alpha1.Task) {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"}
		}},
		{name: "pool freed a slot", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pickupLoadSetPoolLoad(pool, 0)
		}},
		{name: "pool raised its limits", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.MaxResidentSessions, pool.Status.Capacity.MaxRunningPrompts = 2, 2
			pool.Status.AdmissionState, pool.Status.Conditions = corev1alpha1.RuntimePoolAdmissionAccepting, nil
		}},
		{name: "pool stopped admitting", want: true, mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionDraining
		}},
		{name: "pool stopped admitting after a slot wait", want: true, unrecorded: true, mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.Message = errACPRuntimePoolSlotsClaimed.Error()
		}, mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionDraining
		}},
		{name: "pool cannot bind a toolbox", mutatePool: func(pool *corev1alpha1.RuntimePool) {
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
			pool.Status.Conditions = []metav1.Condition{{
				Type: corev1alpha1.RuntimePoolConditionRolloutReady, Status: metav1.ConditionFalse,
				Reason: corev1alpha1.RuntimePoolReasonToolboxUnavailable, Message: "toolbox missing",
			}}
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
		{name: "wait not recorded", want: true, unrecorded: true, mutateTask: func(task *corev1alpha1.Task) {
			task.Status.Execution.Reason, task.Status.Execution.Message = "", ""
		}},
		{name: "recorded wait differs", want: true, unrecorded: true, mutateTask: func(task *corev1alpha1.Task) {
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
			scan := newACPRuntimePoolRefusalScan(dispatcher, 1, now)
			refused, recorded := scan.refuses(ctx, task)
			if refused != test.want || recorded != (test.want && !test.unrecorded) {
				t.Fatalf("refuses() = %t, %t, want %t, %t", refused, recorded, test.want, test.want && !test.unrecorded)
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
			fixture.freeNewPool(t, ctx)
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

func TestACPDispatcherReservesAQueuedTaskOnceItsOldEpochIsRecovered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	fixture := newPickupLoadFixture(t, ctx, 0, 0, 1)
	fixture.freeNewPool(t, ctx)
	fence, err := fixture.dispatcher.Epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued := &corev1alpha1.Task{}
	if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), queued); err != nil {
		t.Fatal(err)
	}
	queued.Status.Execution.ControllerEpoch = fence.Epoch - 1
	if err := fixture.kube.Status().Update(ctx, queued); err != nil {
		t.Fatal(err)
	}
	scanCtx, cancelScans := context.WithCancel(ctx)
	defer cancelScans()
	for range 200 {
		if err := fixture.dispatcher.dispatchScan(scanCtx, false); err != nil {
			t.Fatal(err)
		}
		fixture.dispatcher.staleRecoveryMu.Lock()
		recovering := &corev1alpha1.Task{}
		err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), recovering)
		fixture.dispatcher.staleRecoveryMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if recovering.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelScans()
	fixture.waitForIdleWorkers(t)
	if fixture.reservedAt.IsZero() {
		t.Fatalf("the recovered Task was never reserved; state=%s", fixture.newTaskState(t, ctx))
	}
}

func TestACPDispatcherScanSkipsTasksBehindAPoolItJustFilled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const waiting = 20
	fixture := newPickupLoadFixture(t, ctx, waiting, 0, 4)
	fixture.settle(t, ctx)
	for i := range waiting {
		task := &corev1alpha1.Task{}
		key := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("queued-%05d", i)}
		if err := fixture.kube.Get(ctx, key, task); err != nil {
			t.Fatal(err)
		}
		task.Status.Execution.RuntimePoolName = fixture.newPool.Name
		task.Status.Execution.RuntimePoolUID = fixture.newTask.Status.Execution.RuntimePoolUID
		task.Annotations[acpRuntimeQueuedAtAnnotation] = time.Now().UTC().Add(time.Duration(i+1) * time.Millisecond).Format(time.RFC3339Nano)
		status := *task.Status.DeepCopy()
		if err := fixture.kube.Update(ctx, task); err != nil {
			t.Fatal(err)
		}
		task.Status = status
		if err := fixture.kube.Status().Update(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	fixture.freeNewPool(t, ctx)
	scanCtx, cancelScan := context.WithCancel(ctx)
	before := fixture.counts.snapshot()
	err := fixture.dispatcher.dispatchScan(scanCtx, false)
	cancelScan()
	if err != nil {
		t.Fatal(err)
	}
	fixture.waitForIdleWorkers(t)
	if fixture.reservedAt.IsZero() {
		t.Fatalf("the oldest Task was not reserved; state=%s", fixture.newTaskState(t, ctx))
	}
	if cost := fixture.counts.snapshot().since(before); cost.liveTaskGets > 10 {
		t.Fatalf("scan cost %s, want the %d Tasks behind the filled RuntimePool left unread", cost, waiting)
	}
	for i := range waiting {
		task := &corev1alpha1.Task{}
		key := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("queued-%05d", i)}
		if err := fixture.kube.Get(ctx, key, task); err != nil {
			t.Fatal(err)
		}
		if task.Status.Execution.State != corev1alpha1.TaskExecutionStateQueued {
			t.Fatalf("%s overtook the older Task: state = %s", task.Name, task.Status.Execution.State)
		}
	}
}

func TestACPDispatcherScanBoundsNewCapacityWaitRecords(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const queued = 2*acpCapacityWaitRecordsPerScan + 5
	fixture := newPickupLoadFixture(t, ctx, queued, 0, 1)
	for _, want := range []int{acpCapacityWaitRecordsPerScan, 2 * acpCapacityWaitRecordsPerScan, queued + 1, queued + 1} {
		cost, _ := fixture.scan(t, ctx)
		if cost.liveTaskGets > 3*acpCapacityWaitRecordsPerScan {
			t.Fatalf("scan cost %s, want at most %d Tasks recorded", cost, acpCapacityWaitRecordsPerScan)
		}
		tasks := &corev1alpha1.TaskList{}
		if err := fixture.kube.List(ctx, tasks); err != nil {
			t.Fatal(err)
		}
		recorded := 0
		for i := range tasks.Items {
			if tasks.Items[i].Status.Execution.Reason == corev1alpha1.TaskExecutionReasonWaitingForCapacity {
				recorded++
			}
		}
		if recorded != want {
			t.Fatalf("recorded capacity waits = %d, want %d", recorded, want)
		}
	}
}

func TestACPDispatcherRechecksQueuedAttempts(t *testing.T) {
	newFixture := func(t *testing.T, queued int) (context.Context, *pickupLoadFixture) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		t.Cleanup(cancel)
		fixture := newPickupLoadFixture(t, ctx, queued, 0, 0)
		if first, _ := fixture.scan(t, ctx); first.promptAttemptGets != int64(queued+1) {
			t.Fatalf("first scan: %s, want every queued attempt read once", first)
		}
		if steady, _ := fixture.scan(t, ctx); steady.promptAttemptGets != 0 {
			t.Fatalf("steady scan: %s, want no attempt read", steady)
		}
		return ctx, fixture
	}
	age := func(fixture *pickupLoadFixture) {
		fixture.dispatcher.mu.Lock()
		defer fixture.dispatcher.mu.Unlock()
		for uid, check := range fixture.dispatcher.queuedAttemptChecks {
			check.checkedAt = check.checkedAt.Add(-acpQueuedAttemptRecheckInterval)
			fixture.dispatcher.queuedAttemptChecks[uid] = check
		}
	}
	failAttempt := func(t *testing.T, ctx context.Context, fixture *pickupLoadFixture) {
		t.Helper()
		attemptID, err := promptAttemptIDFromTask(fixture.newTask)
		if err != nil {
			t.Fatal(err)
		}
		fence, err := fixture.dispatcher.Epochs.CurrentFence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.dispatcher.transitionAttemptToFailed(
			ctx, attemptID, fence, "test-failure", acpInvalidRuntimeProfileReason, "failed outside the Task",
		); err != nil {
			t.Fatal(err)
		}
	}
	recovered := func(t *testing.T, ctx context.Context, fixture *pickupLoadFixture) bool {
		t.Helper()
		fixture.dispatcher.sem = make(chan struct{}, 1)
		fixture.scan(t, ctx)
		fixture.waitForIdleWorkers(t)
		current := &corev1alpha1.Task{}
		if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), current); err != nil {
			t.Fatal(err)
		}
		return current.Status.Execution.Reason == acpInvalidRuntimeProfileReason
	}

	t.Run("changed Task", func(t *testing.T) {
		ctx, fixture := newFixture(t, 5)
		current := &corev1alpha1.Task{}
		if err := fixture.kube.Get(ctx, client.ObjectKeyFromObject(fixture.newTask), current); err != nil {
			t.Fatal(err)
		}
		current.Annotations["orka.ai/unrelated"] = "changed"
		if err := fixture.kube.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		if cost, _ := fixture.scan(t, ctx); cost.promptAttemptGets != 1 {
			t.Fatalf("scan after one Task changed: %s, want one attempt read", cost)
		}
	})

	t.Run("aged checks are spread over scans", func(t *testing.T) {
		const queued = acpQueuedAttemptRechecksPerScan + 10
		ctx, fixture := newFixture(t, queued)
		age(fixture)
		for _, want := range []int64{acpQueuedAttemptRechecksPerScan, queued + 1 - acpQueuedAttemptRechecksPerScan, 0} {
			if cost, _ := fixture.scan(t, ctx); cost.promptAttemptGets != want {
				t.Fatalf("scan: %s, want %d attempt reads", cost, want)
			}
		}
	})

	t.Run("warmup finishes after scheduled rechecks", func(t *testing.T) {
		ctx, fixture := newFixture(t, acpQueuedAttemptRechecksPerScan+10)
		age(fixture)
		fixture.settle(t, ctx)
		if steady, _ := fixture.scan(t, ctx); steady.promptAttemptGets != 0 {
			t.Fatalf("warmup left scheduled attempt reads in the steady scan: %s", steady)
		}
	})

	t.Run("attempt failed without a Task write", func(t *testing.T) {
		ctx, fixture := newFixture(t, 0)
		failAttempt(t, ctx, fixture)
		age(fixture)
		if !recovered(t, ctx, fixture) {
			t.Fatal("an aged check did not project the failed attempt onto the Task")
		}
	})

	t.Run("attempt failed while this dispatcher held the Task", func(t *testing.T) {
		ctx, fixture := newFixture(t, 0)
		if !fixture.dispatcher.markActive(fixture.newTask.UID) {
			t.Fatal("Task was already active")
		}
		failAttempt(t, ctx, fixture)
		fixture.dispatcher.unmarkActive(fixture.newTask.UID)
		if !recovered(t, ctx, fixture) {
			t.Fatal("the next scan did not project the failed attempt onto the Task")
		}
	})

	t.Run("removed Task", func(t *testing.T) {
		ctx, fixture := newFixture(t, 1)
		removed := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "queued-00000"}}
		if err := fixture.kube.Delete(ctx, removed); err != nil {
			t.Fatal(err)
		}
		fixture.scan(t, ctx)
		if _, kept := fixture.dispatcher.queuedAttemptChecks[fixture.newTask.UID]; !kept || len(fixture.dispatcher.queuedAttemptChecks) != 1 {
			t.Fatalf("remembered checks = %v, want only the remaining Task", fixture.dispatcher.queuedAttemptChecks)
		}
	})
}

func TestACPDispatcherScanChecksWaitingIdentitiesInTheCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const queued = 6
	fixture := newPickupLoadFixture(t, ctx, queued, 0, 0)
	fixture.dispatcher.Identity = testIdentityConfig()
	var agent *corev1alpha1.Agent
	for i := range queued {
		task := &corev1alpha1.Task{}
		key := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("queued-%05d", i)}
		if err := fixture.kube.Get(ctx, key, task); err != nil {
			t.Fatal(err)
		}
		if agent == nil {
			agent = grantedIdentityAgentForTest(task)
			if err := fixture.kube.Create(ctx, agent); err != nil {
				t.Fatal(err)
			}
		}
		task.Status.AgentExecutionBinding.Agent = &corev1alpha1.AgentExecutionAgentRef{
			Namespace: agent.Namespace, Name: agent.Name, UID: agent.UID, Generation: agent.Generation,
			Identity: &corev1alpha1.AgentExecutionIdentityRef{Issuer: "entra", ID: testAgentIdentityID, Instance: testIdentityInstance},
		}
		if err := fixture.kube.Status().Update(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	fixture.scan(t, ctx)
	if steady, _ := fixture.scan(t, ctx); steady.liveReads() != 0 {
		t.Fatalf("scan cost %s, want no live read while every identity is granted", steady)
	}
	agent.Status.IdentityClaim.Releasing = true
	if err := fixture.kube.Update(ctx, agent); err != nil {
		t.Fatal(err)
	}
	fixture.scan(t, ctx)
	for i := range queued {
		task := &corev1alpha1.Task{}
		key := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("queued-%05d", i)}
		if err := fixture.kube.Get(ctx, key, task); err != nil {
			t.Fatal(err)
		}
		if task.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
			task.Status.Execution.Reason != taskExecutionReasonIdentityUnavailable {
			t.Fatalf("%s = %s/%s, want it failed with no worker slot free", key.Name, task.Status.Execution.State, task.Status.Execution.Reason)
		}
	}
}

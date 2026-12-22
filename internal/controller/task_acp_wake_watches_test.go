/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func wakeTestTask(namespace, name string, mutate ...func(*corev1alpha1.Task)) *corev1alpha1.Task {
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(name + "-uid")},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "p"},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	for _, m := range mutate {
		m(task)
	}
	return task
}

func wakeTestSession(name string) func(*corev1alpha1.Task) {
	return func(task *corev1alpha1.Task) { task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: name} }
}

func wakeTestLabel(key, value string) func(*corev1alpha1.Task) {
	return func(task *corev1alpha1.Task) {
		if task.Labels == nil {
			task.Labels = map[string]string{}
		}
		task.Labels[key] = value
	}
}

func wakeTestSettled(task *corev1alpha1.Task) {
	task.Annotations = map[string]string{acpTaskWorkspaceSettledAnnotation: booleanTrueValue}
}

func wakeTestPhase(phase corev1alpha1.TaskPhase) func(*corev1alpha1.Task) {
	return func(task *corev1alpha1.Task) { task.Status.Phase = phase }
}

func wakeTestReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testACPWorkspaceScheme(t)).
		WithIndex(&corev1alpha1.Task{}, acpTaskSessionNameField, acpTaskSessionNameIndex).
		WithObjects(objects...).Build()
}

func wakeRequestNames(requests []reconcile.Request) []string {
	names := make([]string, 0, len(requests))
	for _, request := range requests {
		names = append(names, request.Namespace+"/"+request.Name)
	}
	return names
}

func wakeTestWorkspace() *workspacev1alpha1.ExecutionWorkspace {
	return &workspacev1alpha1.ExecutionWorkspace{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "team", Name: "acp-ws-session", UID: "ws-uid", Generation: 3,
			Labels: map[string]string{workspacev1alpha1.ProviderControllerLabel: "sandbox.provider.example.com"},
			Annotations: map[string]string{
				acpExecutionWorkspacePoolAnnotation:   "acp-ws-pool",
				acpWorkspaceResumeRequestedAnnotation: "2026-11-18T00:00:00Z resumer resumer-uid",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1alpha1.GroupVersion.String(), Kind: "Task", Name: "owner", UID: "owner-uid",
			}},
		},
		Spec: workspacev1alpha1.ExecutionWorkspaceSpec{
			SessionRef: &workspacev1alpha1.ObjectIdentityReference{Name: "conversation", UID: "session-uid"},
			Attachment: &workspacev1alpha1.ExecutionWorkspaceAttachment{
				TaskRef: workspacev1alpha1.ObjectIdentityReference{Name: "attached", UID: "attached-uid"},
				Epoch:   2,
			},
		},
	}
}

func TestACPWorkspaceTaskWakeRequestsTargetGatedTasks(t *testing.T) {
	t.Parallel()
	workspace := wakeTestWorkspace()
	reader := wakeTestReader(t,
		wakeTestTask("team", "linked", wakeTestLabel(acpExecutionWorkspaceLinkLabel, workspace.Name)),
		wakeTestTask("team", "settling", wakeTestLabel(acpExecutionWorkspaceLinkLabel, workspace.Name),
			wakeTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		wakeTestTask("team", "settled", wakeTestLabel(acpExecutionWorkspaceLinkLabel, workspace.Name), wakeTestSettled,
			wakeTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		wakeTestTask("team", "waiting", wakeTestSession("conversation")),
		wakeTestTask("team", "history", wakeTestSession("conversation"), wakeTestPhase(corev1alpha1.TaskPhaseFailed)),
		wakeTestTask("team", "other-session", wakeTestSession("elsewhere")),
		wakeTestTask("team", "other-workspace", wakeTestLabel(acpExecutionWorkspaceLinkLabel, "acp-ws-other")),
		wakeTestTask("other", "linked", wakeTestLabel(acpExecutionWorkspaceLinkLabel, workspace.Name)),
		wakeTestTask("other", "waiting", wakeTestSession("conversation")),
	)
	got := wakeRequestNames(acpWorkspaceTaskWakeRequests(reader)(context.Background(), workspace))
	want := []string{"team/attached", "team/linked", "team/owner", "team/resumer", "team/settling", "team/waiting"}
	if !slices.Equal(got, want) {
		t.Fatalf("workspace wake requests = %v, want %v", got, want)
	}
}

func TestACPWorkspaceTaskWakeRequestsIgnoreForeignWorkspaces(t *testing.T) {
	t.Parallel()
	workspace := wakeTestWorkspace()
	delete(workspace.Annotations, acpExecutionWorkspacePoolAnnotation)
	reader := wakeTestReader(t, wakeTestTask("team", "linked", wakeTestLabel(acpExecutionWorkspaceLinkLabel, workspace.Name)))
	if got := acpWorkspaceTaskWakeRequests(reader)(context.Background(), workspace); len(got) != 0 {
		t.Fatalf("foreign workspace woke Tasks: %v", wakeRequestNames(got))
	}
	if got := acpWorkspaceTaskWakeRequests(reader)(context.Background(), &corev1alpha1.Task{}); len(got) != 0 {
		t.Fatalf("non-workspace object woke Tasks: %v", wakeRequestNames(got))
	}
}

func TestACPRuntimePoolTaskWakeRequestsTargetQueuedAndLinkedTasks(t *testing.T) {
	t.Parallel()
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "acp-ws-pool",
		Labels: map[string]string{acpExecutionWorkspaceLinkLabel: "acp-ws-session"},
	}}
	reader := wakeTestReader(t,
		wakeTestTask("team", "queued", wakeTestLabel(acpRuntimeTaskPoolLabel, pool.Name)),
		wakeTestTask("team", "done", wakeTestLabel(acpRuntimeTaskPoolLabel, pool.Name), wakeTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		wakeTestTask("team", "attaching", wakeTestLabel(acpExecutionWorkspaceLinkLabel, "acp-ws-session")),
		wakeTestTask("team", "other-pool", wakeTestLabel(acpRuntimeTaskPoolLabel, "acp-other")),
		wakeTestTask("other", "queued", wakeTestLabel(acpRuntimeTaskPoolLabel, pool.Name)),
	)
	got := wakeRequestNames(acpRuntimePoolTaskWakeRequests(reader)(context.Background(), pool))
	if want := []string{"team/attaching", "team/queued"}; !slices.Equal(got, want) {
		t.Fatalf("pool wake requests = %v, want %v", got, want)
	}
}

func TestACPWorkspaceTaskWakePredicate(t *testing.T) {
	t.Parallel()
	base := wakeTestWorkspace()
	base.Status = workspacev1alpha1.ExecutionWorkspaceStatus{
		ObservedGeneration: 3, State: workspacev1alpha1.ExecutionWorkspaceStateReady,
		Conditions: []metav1.Condition{{
			Type: string(workspacev1alpha1.ConditionWorkspaceAdmitted), Status: metav1.ConditionTrue,
			Reason: "Admitted", Message: "admitted", ObservedGeneration: 3, LastTransitionTime: metav1.Now(),
		}},
	}
	predicate := acpWorkspaceTaskWakePredicate()
	for _, tc := range []struct {
		name   string
		mutate func(*workspacev1alpha1.ExecutionWorkspace)
		want   bool
	}{
		{name: "resourceVersion only", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.ResourceVersion = "99" }},
		{name: "condition message and time", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.Conditions[0].Message = "still admitted"
			w.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(time.Minute))
		}},
		{name: "endpoint refresh", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.Endpoints = []workspacev1alpha1.ExecutionWorkspaceEndpoint{{Name: "api"}}
		}},
		{name: "attachment acknowledged", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.Status.AttachedEpoch = 2 }},
		{name: "provider observed generation", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.Status.ObservedGeneration = 4 }},
		{name: "state", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.State = workspacev1alpha1.ExecutionWorkspaceStateAttached
		}},
		{name: "condition reason", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.Status.Conditions[0].Reason = "Readmitting" }},
		{name: "condition generation", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.Conditions[0].ObservedGeneration = 4
		}},
		{name: "condition added", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Status.Conditions = append(w.Status.Conditions, metav1.Condition{Type: "Attached", Status: metav1.ConditionTrue})
		}},
		{name: "spec generation", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) { w.Generation = 4 }},
		{name: "resume demand rewritten by another waiting Task", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceResumeRequestedAnnotation] = "2026-11-18T00:00:01Z other other-uid"
		}},
		{name: "detach action rewritten", mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceDetachActionAnnotation] = "Delete"
		}},
		{name: "demand rewritten with another annotation change", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceResumeRequestedAnnotation] = "2026-11-18T00:00:01Z other other-uid"
			w.Annotations[acpWorkspaceLastSettledTaskAnnotation] = "attached-uid 2"
		}},
		{name: "revocation stamp", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Annotations[acpWorkspaceRevocationStartedAnnotation] = "2 2026-11-18T00:00:00Z"
		}},
		{name: "deleting", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			now := metav1.Now()
			w.DeletionTimestamp = &now
		}},
		{name: "finalizer released", want: true, mutate: func(w *workspacev1alpha1.ExecutionWorkspace) {
			w.Finalizers = []string{"provider.example.com/cleanup"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := base.DeepCopy()
			tc.mutate(updated)
			if got := predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: updated}); got != tc.want {
				t.Fatalf("Update = %v, want %v", got, tc.want)
			}
		})
	}
	if !predicate.Create(event.CreateEvent{Object: base}) || !predicate.Delete(event.DeleteEvent{Object: base}) {
		t.Fatal("workspace creates and deletes must wake gated Tasks")
	}
	if predicate.Generic(event.GenericEvent{Object: base}) {
		t.Fatal("generic workspace events must not wake Tasks")
	}
}

func TestACPRuntimePoolTaskWakePredicate(t *testing.T) {
	t.Parallel()
	observed := metav1.Now()
	base := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "pool", Generation: 2},
		Status: corev1alpha1.RuntimePoolStatus{
			ObservedGeneration: 2, Lifecycle: corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				PodName: "runtime-0", PodUID: "pod-uid", BootID: "boot-1", LastObservedTime: &observed,
			},
		},
	}
	predicate := acpRuntimePoolTaskWakePredicate()
	for _, tc := range []struct {
		name   string
		mutate func(*corev1alpha1.RuntimePool)
		want   bool
	}{
		{name: "capacity accounting", mutate: func(p *corev1alpha1.RuntimePool) {
			p.Status.Capacity.RunningPrompts = 1
			p.Status.Capacity.Reservations = []corev1alpha1.RuntimePoolCapacityReservationStatus{{TaskUID: "t"}}
		}},
		{name: "message", mutate: func(p *corev1alpha1.RuntimePool) { p.Status.Message = "serving" }},
		{name: "lifecycle", want: true, mutate: func(p *corev1alpha1.RuntimePool) {
			p.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
		}},
		{name: "admission", want: true, mutate: func(p *corev1alpha1.RuntimePool) {
			p.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
		}},
		{name: "observed generation", want: true, mutate: func(p *corev1alpha1.RuntimePool) { p.Status.ObservedGeneration = 3 }},
		{name: "health probe refreshed the observation time", mutate: func(p *corev1alpha1.RuntimePool) {
			later := metav1.NewTime(observed.Add(time.Minute))
			p.Status.ActiveInstance.LastObservedTime = &later
		}},
		{name: "active instance rebooted", want: true, mutate: func(p *corev1alpha1.RuntimePool) {
			p.Status.ActiveInstance.BootID = "boot-2"
		}},
		{name: "active instance retired", want: true, mutate: func(p *corev1alpha1.RuntimePool) {
			p.Status.ActiveInstance = nil
		}},
		{name: "replaced", want: true, mutate: func(p *corev1alpha1.RuntimePool) { p.UID = "replacement" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := base.DeepCopy()
			tc.mutate(updated)
			if got := predicate.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: updated}); got != tc.want {
				t.Fatalf("Update = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestACPRuntimePoolCapacityFlipWakesOnlyTheDispatcher(t *testing.T) {
	t.Parallel()
	accepting := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "pool", UID: "pool-uid", Generation: 2},
		Status: corev1alpha1.RuntimePoolStatus{
			ObservedGeneration: 2, Lifecycle: corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "instance-1", ControllerEpoch: 1},
			Capacity:       corev1alpha1.RuntimePoolCapacityStatus{MaxResidentSessions: 10, MaxRunningPrompts: 4, RunningPrompts: 3},
		},
	}
	closeFor := func(pool *corev1alpha1.RuntimePool, reason string) {
		pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
		pool.Status.Conditions = []metav1.Condition{{
			Type: corev1alpha1.RuntimePoolConditionAdmissionReady, Status: metav1.ConditionFalse, Reason: reason,
		}}
	}
	full := accepting.DeepCopy()
	full.Status.Capacity.RunningPrompts = 4
	closeFor(full, corev1alpha1.RuntimePoolReasonAtCapacity)

	queued := make([]client.Object, 0, 25)
	for i := range 25 {
		queued = append(queued, wakeTestTask("team", fmt.Sprintf("queued-%02d", i), wakeTestLabel(acpRuntimeTaskPoolLabel, "pool")))
	}
	reconciles := func(oldPool, newPool *corev1alpha1.RuntimePool) int {
		if !acpRuntimePoolTaskWakePredicate().Update(event.UpdateEvent{ObjectOld: oldPool, ObjectNew: newPool}) {
			return 0
		}
		return len(acpRuntimePoolTaskWakeRequests(wakeTestReader(t, queued...))(context.Background(), newPool))
	}

	if got := reconciles(full, accepting); got != 0 {
		t.Errorf("a freed slot enqueued %d queued Tasks, want none", got)
	}
	if !acpRuntimePoolOpenedForDispatch(full, accepting) {
		t.Error("a freed slot must still wake the dispatcher")
	}
	if got := reconciles(accepting, full); got != 0 {
		t.Errorf("a filled pool enqueued %d queued Tasks, want none", got)
	}

	for _, tc := range []struct {
		name   string
		mutate func(oldPool, newPool *corev1alpha1.RuntimePool)
	}{
		{name: "draining", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionDraining
		}},
		{name: "ambiguous", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAmbiguous
		}},
		{name: "closed with free capacity", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.Capacity.RunningPrompts = 3
		}},
		{name: "full but closed for another reason", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			closeFor(pool, corev1alpha1.RuntimePoolReasonAdmissionClosed)
		}},
		{name: "full and closed without a recorded reason", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.Conditions = nil
		}},
		{name: "full while starting", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
		}},
		{name: "full on a replacement instance", mutate: func(_, pool *corev1alpha1.RuntimePool) {
			pool.Status.ActiveInstance.RuntimeInstanceID = "instance-2"
		}},
		{name: "workspace pool", mutate: func(oldPool, newPool *corev1alpha1.RuntimePool) {
			oldPool.Spec.ExecutionWorkspace = &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{}
			newPool.Spec.ExecutionWorkspace = &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{}
		}},
		{name: "workspace-linked pool", mutate: func(oldPool, newPool *corev1alpha1.RuntimePool) {
			oldPool.Labels = map[string]string{acpExecutionWorkspaceLinkLabel: "workspace"}
			newPool.Labels = map[string]string{acpExecutionWorkspaceLinkLabel: "workspace"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldPool, newPool := accepting.DeepCopy(), full.DeepCopy()
			tc.mutate(oldPool, newPool)
			if got := reconciles(oldPool, newPool); got != len(queued) {
				t.Errorf("closing admission enqueued %d Tasks, want all %d", got, len(queued))
			}
			if got := reconciles(newPool, oldPool); got != len(queued) {
				t.Errorf("reopening admission enqueued %d Tasks, want all %d", got, len(queued))
			}
		})
	}

	refreshed := accepting.DeepCopy()
	refreshed.Annotations = map[string]string{acpRuntimeLastDemandAnnotation: "2026-01-01T00:00:00Z"}
	if got := reconciles(accepting, refreshed); got != 0 {
		t.Errorf("a demand refresh enqueued %d queued Tasks, want none", got)
	}
	refreshed.Annotations["orka.ai/unrelated"] = "changed"
	if got := reconciles(accepting, refreshed); got != len(queued) {
		t.Errorf("another annotation enqueued %d Tasks, want all %d", got, len(queued))
	}
}

func TestExecutionBindingLeavesTaskReadyForOptimisticWorkspaceLink(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := bindingTestTask()
	agent := bindingTestAgent()
	reconciler, _ := newBindingTestReconciler(t, task, bindingTestNamespace(), agent.DeepCopy())
	cached := &corev1alpha1.Task{}
	if err := reconciler.Get(ctx, client.ObjectKeyFromObject(task), cached); err != nil {
		t.Fatal(err)
	}

	first := cached.DeepCopy()
	if _, err, handled := reconciler.ensureAgentExecutionBinding(ctx, first, agent); err != nil || handled {
		t.Fatalf("binding = handled=%v err=%v", handled, err)
	}
	if first.Status.AgentExecutionBinding == nil || first.ResourceVersion == cached.ResourceVersion {
		t.Fatalf("binding left the stale Task copy (rv %s, binding %v)", first.ResourceVersion, first.Status.AgentExecutionBinding)
	}
	workspace := &workspacev1alpha1.ExecutionWorkspace{ObjectMeta: metav1.ObjectMeta{
		Namespace: task.Namespace, Name: "acp-ws-first-pass", UID: "ws-uid",
	}}
	if err := reconciler.linkTaskToACPWorkspace(ctx, first, workspace); err != nil {
		t.Fatalf("first-pass workspace link: %v", err)
	}

	lagging := cached.DeepCopy()
	if _, err, handled := reconciler.ensureAgentExecutionBinding(ctx, lagging, agent); err != nil || handled {
		t.Fatalf("lagging binding pass = handled=%v err=%v", handled, err)
	}
	if lagging.Status.AgentExecutionBinding == nil || lagging.ResourceVersion != first.ResourceVersion ||
		lagging.Labels[acpExecutionWorkspaceLinkLabel] != workspace.Name {
		t.Fatalf("lagging pass did not adopt the bound Task (rv %s want %s, labels %v)",
			lagging.ResourceVersion, first.ResourceVersion, lagging.Labels)
	}
}

func TestExecutionBindingRefusesToAdoptAnAdvancedTask(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := bindingTestTask()
	task.Status.Phase = corev1alpha1.TaskPhasePending
	agent := bindingTestAgent()
	reconciler, _ := newBindingTestReconciler(t, task, bindingTestNamespace(), agent.DeepCopy())
	cached := &corev1alpha1.Task{}
	if err := reconciler.Get(ctx, client.ObjectKeyFromObject(task), cached); err != nil {
		t.Fatal(err)
	}
	if _, err, handled := reconciler.ensureAgentExecutionBinding(ctx, cached.DeepCopy(), agent); err != nil || handled {
		t.Fatalf("binding = handled=%v err=%v", handled, err)
	}
	advanced := &corev1alpha1.Task{}
	if err := reconciler.Get(ctx, client.ObjectKeyFromObject(task), advanced); err != nil {
		t.Fatal(err)
	}
	advanced.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if err := reconciler.Status().Update(ctx, advanced); err != nil {
		t.Fatal(err)
	}

	lagging := cached.DeepCopy()
	result, err, handled := reconciler.ensureAgentExecutionBinding(ctx, lagging, agent)
	if err != nil || !handled || result.RequeueAfter <= 0 {
		t.Fatalf("lagging pass on an advanced Task = result=%+v handled=%v err=%v, want a requeue", result, handled, err)
	}
	if lagging.Status.AgentExecutionBinding != nil || lagging.Status.Phase != corev1alpha1.TaskPhasePending {
		t.Fatalf("the pending pass adopted the advanced Task: phase %q binding %v", lagging.Status.Phase, lagging.Status.AgentExecutionBinding)
	}
}

func TestACPWaitingTaskRecheckInterval(t *testing.T) {
	t.Parallel()
	queued, reserved := corev1alpha1.TaskExecutionStateQueued, corev1alpha1.TaskExecutionStateReserved
	for _, tc := range []struct {
		name     string
		state    corev1alpha1.TaskExecutionState
		plan     ACPRuntimePlan
		external bool
		labels   map[string]string
		want     time.Duration
	}{
		{name: "queued on a shared pool", state: queued, want: 30 * time.Second},
		{name: "queued with a workspace", state: queued, plan: ACPRuntimePlan{Workspace: &ACPRuntimeWorkspaceBinding{}}, want: 5 * time.Second},
		{name: "queued for an external runtime", state: queued, external: true, want: time.Second},
		{name: "reserved for an external runtime", state: reserved, external: true, want: time.Second},
		{name: "queued by a parent Task", state: queued, labels: map[string]string{labels.LabelParentTask: "parent"}, want: 5 * time.Second},
		{name: "reserved", state: reserved, want: 5 * time.Second},
		{name: "submitting", state: corev1alpha1.TaskExecutionStateSubmitting, want: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Labels: tc.labels},
				Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{State: tc.state}},
			}
			if got := acpWaitingTaskRecheckInterval(task, tc.plan, tc.external); got != tc.want {
				t.Fatalf("recheck interval = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestACPRuntimePoolReplacementWakesQueuedTasks(t *testing.T) {
	t.Parallel()
	wakes := acpRuntimePoolTaskWakePredicate()
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Name: "pool", UID: "old", Generation: 1}}
	deleting, scaled := pool.DeepCopy(), pool.DeepCopy()
	deletedAt := metav1.Now()
	deleting.DeletionTimestamp = &deletedAt
	scaled.Generation = 2
	if !wakes.Delete(event.DeleteEvent{Object: pool}) || !wakes.Create(event.CreateEvent{Object: pool}) ||
		!wakes.Update(event.UpdateEvent{ObjectOld: pool, ObjectNew: deleting}) ||
		!wakes.Update(event.UpdateEvent{ObjectOld: pool, ObjectNew: scaled}) {
		t.Fatal("queued Tasks rely on RuntimePool events to rebind before their next recheck")
	}
}

func TestACPBackgroundRechecksYieldToNewTasks(t *testing.T) {
	t.Parallel()
	queue := priorityqueue.New[reconcile.Request]("acp-background-rechecks")
	defer queue.ShutDown()
	recheck := acpBackgroundRecheck(time.Millisecond)
	for i := range 200 {
		queue.AddWithOpts(
			priorityqueue.AddOpts{After: recheck.RequeueAfter, Priority: recheck.Priority},
			reconcile.Request{NamespacedName: types.NamespacedName{Name: fmt.Sprintf("queued-%03d", i)}},
		)
	}
	first, _, _ := queue.GetWithPriority()
	created := reconcile.Request{NamespacedName: types.NamespacedName{Name: "new"}}
	queue.Add(created)
	for queue.Len() < 200 {
		time.Sleep(time.Millisecond)
	}
	next, _, _ := queue.GetWithPriority()
	if first == created || next != created {
		t.Fatalf("reconciled %s then %s, want the new Task ahead of every overdue recheck", first.Name, next.Name)
	}
}

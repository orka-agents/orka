package controller

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestAISoulPendingSpecChangeRetriesWithoutTerminalizing(t *testing.T) {
	t.Parallel()
	for _, directPrepare := range []bool{false, true} {
		name := "Job preflight"
		if directPrepare {
			name = "binding CAS"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "default", UID: "task-uid", Generation: 1},
				Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "old prompt"},
				Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
			}
			current := task.DeepCopy()
			current.Generation = 2
			current.Spec.Prompt = "edited prompt"
			agent := &corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", UID: "agent-uid", Generation: 1},
				Spec:       corev1alpha1.AgentSpec{Soul: &corev1alpha1.SoulSource{Inline: "persona"}},
			}
			r := newUnitReconciler(newTestScheme(), current, agent)
			var err error
			if directPrepare {
				_, err = r.prepareAISoul(ctx, task, agent)
			} else {
				_, err = r.createTaskJob(ctx, task, agent, nil)
			}
			if !apierrors.IsConflict(err) || isPermanentAISoulConfigurationError(err) {
				t.Fatalf("concurrent edit was not a retryable conflict: %v", err)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			if current.Status.Phase != corev1alpha1.TaskPhasePending || current.Status.SoulBinding != nil || current.Status.Attempts != 0 || current.Spec.Prompt != "edited prompt" {
				t.Fatal("stale preparation consumed or overwrote the edited Task")
			}
			var jobs batchv1.JobList
			if err := r.List(ctx, &jobs); err != nil || len(jobs.Items) != 0 {
				t.Fatal("stale preparation launched a Job")
			}
			prepared, err := r.prepareAISoul(ctx, current, agent)
			if err != nil || prepared.UserPrompt != "edited prompt" || prepared.Binding.TaskGeneration != 2 {
				t.Fatalf("fresh retry did not prepare the edited Task: %v", err)
			}
		})
	}
}

func TestAISoulJobPreparationUsesFreshBindingStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "default", UID: "task-uid", Generation: 1},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "prompt"},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	stale := task.DeepCopy()
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", UID: "agent-uid", Generation: 1},
		Spec:       corev1alpha1.AgentSpec{Soul: &corev1alpha1.SoulSource{Inline: "persona"}},
	}
	r := newUnitReconciler(newTestScheme(), task, agent)
	if _, err := r.prepareAISoul(ctx, task, agent); err != nil {
		t.Fatal(err)
	}
	agent.Spec.Soul = nil
	if _, err := r.createTaskJob(ctx, stale, agent, nil); err != nil {
		t.Fatal(err)
	}
	current := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.Phase != corev1alpha1.TaskPhaseFailed || current.Status.SoulBinding == nil {
		t.Fatal("fresh binding was ignored after soul removal")
	}
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatal("a Job started after a previously bound soul was removed")
	}
}

func TestAISoulJobPreparationUsesFreshAttemptStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "default", UID: "task-uid", Generation: 1},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "prompt"},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", UID: "agent-uid", Generation: 1},
		Spec:       corev1alpha1.AgentSpec{Soul: &corev1alpha1.SoulSource{Inline: "persona"}},
	}
	r := newUnitReconciler(newTestScheme(), task, agent)
	if _, err := r.prepareAISoul(ctx, task, agent); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
		t.Fatal(err)
	}
	stale := task.DeepCopy()
	task.Status.Attempts = 2
	if err := r.Status().Update(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := r.createTaskJob(ctx, stale, agent, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
		t.Fatal(err)
	}
	if task.Status.Phase != corev1alpha1.TaskPhaseRunning || task.Status.Attempts != 3 || task.Status.SoulBinding == nil {
		t.Fatalf("Job launch did not preserve fresh binding and attempt status: phase=%s attempts=%d", task.Status.Phase, task.Status.Attempts)
	}
}

func TestAISoulPendingAgentRefChangeDoesNotUsePreviousAgent(t *testing.T) {
	t.Parallel()
	oldAgent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "default", UID: "old-uid", Generation: 1}}
	newAgent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "default", UID: "new-uid", Generation: 1}, Spec: corev1alpha1.AgentSpec{Soul: &corev1alpha1.SoulSource{Inline: "persona"}}}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "default", UID: "task-uid", Generation: 1}, Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: oldAgent.Name}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending}}
	latest := task.DeepCopy()
	latest.Generation++
	latest.Spec.AgentRef.Name = newAgent.Name
	r := newUnitReconciler(newTestScheme(), latest, oldAgent, newAgent)
	_, err := r.createTaskJob(t.Context(), task, oldAgent, nil)
	if !apierrors.IsConflict(err) {
		t.Fatalf("stale Agent resolution must defer dispatch: %v", err)
	}
	var jobs batchv1.JobList
	if err := r.List(t.Context(), &jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatal("an edited Agent reference launched a Job using the previous Agent")
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(latest), latest); err != nil {
		t.Fatal(err)
	}
	if latest.Status.Phase != corev1alpha1.TaskPhasePending || latest.Status.SoulBinding != nil || latest.Status.Attempts != 0 {
		t.Fatal("stale resolution consumed the edited Task")
	}
}

func TestAISoulFirstBindingRechecksCachedAgentRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	stored := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", UID: "agent-uid", Generation: 2},
		Spec:       corev1alpha1.AgentSpec{Soul: &corev1alpha1.SoulSource{Inline: "new persona"}},
	}
	cached := stored.DeepCopy()
	cached.Generation = 1
	cached.Spec.Soul = nil
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: "default", UID: "task-uid", Generation: 1},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "prompt", AgentRef: &corev1alpha1.AgentReference{Name: stored.Name}},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	r := newUnitReconciler(newTestScheme(), task, stored)
	result, err := r.createTaskJob(ctx, task, cached, nil)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("stale Agent revision did not defer dispatch: result=%v err=%v", result, err)
	}
	current := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.SoulBinding != nil || current.Status.Attempts != 0 {
		t.Fatal("a stale Agent revision was bound or consumed an attempt")
	}
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatal("a stale Agent revision launched a Job")
	}
	if _, err := r.createTaskJob(ctx, current, stored, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.SoulBinding == nil || current.Status.SoulBinding.AgentGeneration != stored.Generation {
		t.Fatal("the current Agent revision was not bound")
	}
}

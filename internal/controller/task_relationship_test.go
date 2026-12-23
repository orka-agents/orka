package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func TestAutonomousModeRequiresCoordination(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "coordinator", Namespace: "default"},
			Spec: corev1alpha1.AgentSpec{Coordination: &corev1alpha1.CoordinationConfig{Enabled: enabled, Autonomous: true}}}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "default"}, Status: batchv1.JobStatus{Succeeded: 1}}
		task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "goal", Namespace: "default"},
			Spec:   corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: agent.Name}},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, JobName: job.Name}}
		_, err := newUnitReconciler(newTestScheme(), task, agent, job).handleRunning(t.Context(), task)
		require.NoError(t, err)
		want := corev1alpha1.TaskPhaseSucceeded
		if enabled {
			want = corev1alpha1.TaskPhasePending
		}
		require.Equal(t, want, task.Status.Phase, "coordination.enabled = %v", enabled)
	}
}

func TestAutonomousTaskSurvivesAgentLookupFailure(t *testing.T) {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "default"}, Status: batchv1.JobStatus{Succeeded: 1}}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "goal", Namespace: "default"},
		Spec:   corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: "coordinator"}},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, JobName: job.Name}}
	r := newUnitReconciler(newTestScheme(), task, job)
	unavailable := errors.New("api server unavailable")
	base, ok := r.Client.(client.WithWatch)
	require.True(t, ok)
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, agent := object.(*corev1alpha1.Agent); agent {
				return unavailable
			}
			return c.Get(ctx, key, object, options...)
		},
	})
	_, err := r.handleRunning(t.Context(), task)
	require.ErrorIs(t, err, unavailable)
	require.Equal(t, corev1alpha1.TaskPhaseRunning, task.Status.Phase)
}

func TestAgentTTLWaitsForItsTasksInEveryNamespace(t *testing.T) {
	waiting := &corev1alpha1.TaskWaitStatus{State: corev1alpha1.TaskWaitStateWaiting}
	for _, tt := range []struct {
		name      string
		namespace string
		agentNS   string
		status    corev1alpha1.TaskStatus
		deleted   bool
	}{
		{name: "running in another namespace", namespace: "team", agentNS: "shared", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}},
		{name: "parked turn", namespace: "shared", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Wait: waiting}},
		{name: "finished", namespace: "team", agentNS: "shared", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded}, deleted: true},
		{name: "same-named agent of another namespace", namespace: "shared", agentNS: "team", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}, deleted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := baseAgent("reviewer")
			agent.Namespace = "shared"
			agent.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			agent.Spec.TTLAfterLastTask = &metav1.Duration{Duration: time.Minute}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: tt.namespace},
				Spec:   corev1alpha1.TaskSpec{AgentRef: &corev1alpha1.AgentReference{Name: agent.Name, Namespace: tt.agentNS}},
				Status: tt.status}
			r := setupAgentReconciler(agent, task)
			active, err := r.countActiveTasks(t.Context(), agent)
			require.NoError(t, err)
			_, deleted := r.checkTTLExpiry(t.Context(), agent, active)
			require.Equal(t, tt.deleted, deleted)
		})
	}
}

func TestAgentIsKeptWhenItsTasksCannotBeCounted(t *testing.T) {
	agent := baseAgent("reviewer")
	agent.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	agent.Spec.TTLAfterLastTask = &metav1.Duration{Duration: time.Minute}
	r := setupAgentReconciler(agent)
	base, ok := r.Client.(client.WithWatch)
	require.True(t, ok)
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if _, tasks := list.(*corev1alpha1.TaskList); tasks {
				return errors.New("cache unavailable")
			}
			return c.List(ctx, list, options...)
		},
	})
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(agent)})
	require.Error(t, err)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(agent), &corev1alpha1.Agent{}))
}

func TestCompletedTaskUpdatesItsAgentInAnotherNamespace(t *testing.T) {
	shared := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: "shared"}}
	local := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: "team"}}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: "team"},
		Spec:   corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: "reviewer", Namespace: "shared"}},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
	r := newUnitReconciler(newTestScheme(), shared, local, task)
	_, err := r.completeTask(t.Context(), task, corev1alpha1.TaskPhaseSucceeded, "done")
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(shared), shared))
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(local), local))
	require.NotNil(t, shared.Status.LastUsed)
	require.Nil(t, local.Status.LastUsed)
}

func TestForksOfAScheduledTaskAreNotItsRuns(t *testing.T) {
	scheduled := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default", UID: "nightly"},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Schedule: "0 0 * * *", SuccessfulRunsHistoryLimit: new(int32(1))}}
	child := func(name string, age time.Duration, annotations map[string]string) *corev1alpha1.Task {
		return &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			Labels:            map[string]string{labels.LabelParentTask: "nightly"}, Annotations: annotations},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded}}
	}
	fork := child("fork", 72*time.Hour, map[string]string{labels.AnnotationForkSourceTask: "nightly"})
	oldRun, newRun := child("old-run", 48*time.Hour, nil), child("new-run", time.Hour, nil)
	r := newUnitReconciler(newTestScheme(), scheduled, fork, oldRun, newRun)
	require.NoError(t, r.enforceHistoryLimits(t.Context(), scheduled))
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(fork), fork))
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(newRun), newRun))
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(oldRun), oldRun)))
}

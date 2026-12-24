package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/labels"
)

func interruptedTask(age time.Duration) *corev1alpha1.Task {
	task := taskJobIdentityFixture()
	started := metav1.NewTime(time.Now().Add(-age))
	task.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, JobName: "running-job", StartTime: &started, Attempts: 1}
	return task
}

func interruptedAutonomousTask(age time.Duration) (*corev1alpha1.Task, *corev1alpha1.Agent) {
	task := interruptedTask(age)
	task.Spec = corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "test", AgentRef: &corev1alpha1.AgentReference{Name: "autonomous"}}
	return task, &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "autonomous", Namespace: task.Namespace, UID: "autonomous-uid"},
		Spec:       corev1alpha1.AgentSpec{Coordination: &corev1alpha1.CoordinationConfig{Enabled: true, Autonomous: true}},
	}
}

func interruptedTaskJob(task *corev1alpha1.Task, status batchv1.JobStatus) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: task.Status.JobName, Namespace: task.Namespace, UID: "running-job-uid"}, Status: status}
}

func interruptedTaskStatus(t *testing.T, r *TaskReconciler, task *corev1alpha1.Task) corev1alpha1.TaskStatus {
	t.Helper()
	current := &corev1alpha1.Task{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(task), current))
	return current.Status
}

func TestPendingApprovalKeepsInterruptedTaskWaiting(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		state      string
		unreadable bool
	}{
		{state: "timed out"},
		{state: "Job missing"},
		{state: "Job failed"},
		{state: "timed out", unreadable: true},
		{state: "Job missing", unreadable: true},
		{state: "Job failed", unreadable: true},
	} {
		name := test.state
		if test.unreadable {
			name += " while approvals are unreadable"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, agent := interruptedAutonomousTask(time.Hour)
			objects := []client.Object{task, agent}
			switch test.state {
			case "timed out":
				task.Spec.Timeout = &metav1.Duration{Duration: time.Minute}
			case "Job failed":
				objects = append(objects, interruptedTaskJob(task, batchv1.JobStatus{Failed: 1}))
			}
			r := newUnitReconciler(newTestScheme(), objects...)
			appendApprovalTestEvent(t, r, task, events.ExecutionEventTypeApprovalRequested, map[string]any{
				"approvalID": "approval-1", "taskUID": string(task.UID), "targetTool": "merge_pull_request",
			})
			if test.unreadable {
				r.ExecutionEventStore = failingExecutionEventStore{err: errors.New("event store unavailable")}
			}
			result, err := r.handleRunning(t.Context(), task.DeepCopy())
			status := interruptedTaskStatus(t, r, task)
			require.Equal(t, corev1alpha1.TaskPhaseRunning, status.Phase)
			if test.unreadable {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Contains(t, status.Message, "approval-1")
		})
	}
}

func TestMissingJobDoesNotFailTaskOnStaleOrFreshState(t *testing.T) {
	t.Parallel()
	t.Run("Job was just created", func(t *testing.T) {
		t.Parallel()
		task := interruptedTask(0)
		r := newUnitReconciler(newTestScheme(), task)
		result, err := r.handleRunning(t.Context(), task.DeepCopy())
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.Equal(t, corev1alpha1.TaskPhaseRunning, interruptedTaskStatus(t, r, task).Phase)
	})
	t.Run("autonomous Task already moved to its next Job", func(t *testing.T) {
		t.Parallel()
		task, agent := interruptedAutonomousTask(time.Hour)
		r := newUnitReconciler(newTestScheme(), task, agent)
		stale := task.DeepCopy()
		stale.Status.JobName = "previous-job"
		result, err := r.handleRunning(t.Context(), stale)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		status := interruptedTaskStatus(t, r, task)
		require.Equal(t, corev1alpha1.TaskPhaseRunning, status.Phase)
		require.Equal(t, "running-job", status.JobName)
	})
}

func TestPodThatCannotStartFailsTaskWithReason(t *testing.T) {
	t.Parallel()
	waiting := func(reason, message string) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: workerContainerName, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
		}}}
	}
	for _, test := range []struct {
		name   string
		age    time.Duration
		status corev1.PodStatus
		want   string
	}{
		{name: "bad container config", status: waiting("CreateContainerConfigError", "secret missing"), want: "secret missing"},
		{name: "unschedulable", status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "no nodes available"},
		}}, want: "no nodes available"},
		{name: "stuck creating", age: time.Hour, status: waiting("ContainerCreating", ""), want: "ContainerCreating"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			task := interruptedTask(test.age)
			job := interruptedTaskJob(task, batchv1.JobStatus{Active: 1})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pending-pod", Namespace: task.Namespace,
					Labels:          map[string]string{labels.LabelTask: labels.SelectorValue(task.Name), batchv1.JobNameLabel: job.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
				},
				Status: test.status,
			}
			r := newUnitReconciler(newTestScheme(), task, job, pod)
			_, err := r.handleRunning(t.Context(), task.DeepCopy())
			require.NoError(t, err)
			status := interruptedTaskStatus(t, r, task)
			require.Equal(t, corev1alpha1.TaskPhaseFailed, status.Phase)
			require.Contains(t, status.Message, test.want)
		})
	}
}

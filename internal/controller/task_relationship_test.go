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
	"k8s.io/apimachinery/pkg/runtime"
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
	for _, step := range []func(context.Context, *corev1alpha1.Task) (ctrl.Result, error){r.handleRunning, r.handleAutonomousIteration} {
		_, err := step(t.Context(), task)
		require.ErrorIs(t, err, unavailable)
		require.Equal(t, corev1alpha1.TaskPhaseRunning, task.Status.Phase)
	}
}

func TestAgentTTLWaitsForItsUnsettledTasks(t *testing.T) {
	waiting := &corev1alpha1.TaskWaitStatus{State: corev1alpha1.TaskWaitStateWaiting}
	for _, tt := range []struct {
		name    string
		agentNS string
		status  corev1alpha1.TaskStatus
		deleted bool
	}{
		{name: "running", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}},
		{name: "running with an explicit namespace", agentNS: "team", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}},
		{name: "parked turn", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Wait: waiting}},
		{name: "finished", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded}, deleted: true},
		{name: "same-named agent of another namespace", agentNS: "other", status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}, deleted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := baseAgent("reviewer")
			agent.Namespace = "team"
			agent.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			agent.Spec.TTLAfterLastTask = &metav1.Duration{Duration: time.Minute}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: "team"},
				Spec:   corev1alpha1.TaskSpec{AgentRef: &corev1alpha1.AgentReference{Name: agent.Name, Namespace: tt.agentNS}},
				Status: tt.status}
			r := setupAgentReconciler(agent, task)
			active, err := r.countActiveTasks(t.Context(), r.Client, agent)
			require.NoError(t, err)
			deleted, err := r.checkTTLExpiry(t.Context(), agent, active)
			require.NoError(t, err)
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

func TestCompletedTaskMarksOnlyItsOwnAgentUsed(t *testing.T) {
	for _, agentNS := range []string{"", "team", "other"} {
		agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: "team"}}
		task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: "team"},
			Spec:   corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: "reviewer", Namespace: agentNS}},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
		r := newUnitReconciler(newTestScheme(), agent, task)
		_, err := r.completeTask(t.Context(), task, corev1alpha1.TaskPhaseSucceeded, "done")
		require.NoError(t, err)
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(agent), agent))
		require.Equal(t, agentNS != "other", agent.Status.LastUsed != nil, "agentRef.namespace = %q", agentNS)
	}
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

func TestAutonomousIterationRechecksThatItsAgentStillCoordinates(t *testing.T) {
	for _, coordination := range []*corev1alpha1.CoordinationConfig{nil, {Autonomous: true}} {
		agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "coordinator", Namespace: "default"},
			Spec: corev1alpha1.AgentSpec{Coordination: coordination}}
		task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "goal", Namespace: "default"},
			Spec:   corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: agent.Name}},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, Iteration: 1}}
		result, err := newUnitReconciler(newTestScheme(), task, agent).handleAutonomousIteration(t.Context(), task)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.Equal(t, corev1alpha1.TaskPhaseRunning, task.Status.Phase)
		require.EqualValues(t, 1, task.Status.Iteration)
	}
}

func TestExpiredAgentIsRecheckedBeforeDeletion(t *testing.T) {
	expired := baseAgent("reviewer")
	expired.UID = "agent-uid"
	expired.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	expired.Spec.TTLAfterLastTask = &metav1.Duration{Duration: time.Minute}
	for _, tt := range []struct {
		name string
		live func(*corev1alpha1.Agent) []runtime.Object
		kept bool
	}{
		{name: "unchanged", live: func(*corev1alpha1.Agent) []runtime.Object { return nil }},
		{name: "running Task missing from the cache", kept: true, live: func(agent *corev1alpha1.Agent) []runtime.Object {
			return []runtime.Object{&corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "work", Namespace: agent.Namespace},
				Spec:   corev1alpha1.TaskSpec{AgentRef: &corev1alpha1.AgentReference{Name: agent.Name}},
				Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}}
		}},
		{name: "replaced", kept: true, live: func(agent *corev1alpha1.Agent) []runtime.Object {
			agent.UID, agent.Spec.TTLAfterLastTask = "replacement-uid", nil
			return nil
		}},
		{name: "used since", kept: true, live: func(agent *corev1alpha1.Agent) []runtime.Object {
			agent.Status.LastUsed = new(metav1.Now())
			return nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live := expired.DeepCopy()
			r := setupAgentReconciler(append(tt.live(live), live)...)
			r.APIReader = r.Client
			r.Client = &staleAgentTaskClient{Client: r.Client}
			deleted, err := r.checkTTLExpiry(t.Context(), expired.DeepCopy(), 0)
			require.NoError(t, err)
			require.Equal(t, tt.kept, !deleted)
			getErr := r.APIReader.Get(t.Context(), client.ObjectKeyFromObject(expired), &corev1alpha1.Agent{})
			require.Equal(t, tt.kept, getErr == nil)
		})
	}
}

type staleAgentTaskClient struct{ client.Client }

func (*staleAgentTaskClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

func TestAForksContinuationDoesNotHoldItsScheduledSource(t *testing.T) {
	due := time.Now().UTC().Truncate(time.Minute)
	for _, scheduledRun := range []bool{false, true} {
		scheduled := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default", UID: "nightly"},
			Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer, Image: "busybox", Schedule: "* * * * *",
				StartingDeadlineSeconds: new(int64(600))},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseScheduled, LastScheduleTime: new(metav1.NewTime(due.Add(-time.Minute)))}}
		parked := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: "default", UID: "child",
			Labels: map[string]string{labels.LabelParentTask: "nightly"}},
			Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Wait: &corev1alpha1.TaskWaitStatus{State: corev1alpha1.TaskWaitStateResumed}}}
		if scheduledRun {
			parked.Labels[labels.LabelScheduledRun] = scheduledRunLabelValue
		} else {
			parked.Annotations = map[string]string{labels.AnnotationForkSourceTask: "nightly"}
		}
		continuation := buildTaskContinuation(parked, "child-continued", time.Hour, time.Now().Add(time.Hour))
		continuation.UID, continuation.Status.Phase = "continued", corev1alpha1.TaskPhaseRunning
		r := newUnitReconciler(newTestScheme(), scheduled, continuation)
		_, err := r.handleScheduled(t.Context(), scheduled)
		require.NoError(t, err)
		tasks := &corev1alpha1.TaskList{}
		require.NoError(t, r.List(t.Context(), tasks))
		want := 3
		if scheduledRun {
			want = 2
		}
		require.Len(t, tasks.Items, want, "scheduled run = %v", scheduledRun)
	}
}

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/workerenv"
)

func taskJobStartState(t *testing.T, r *TaskReconciler, task *corev1alpha1.Task) (corev1alpha1.TaskStatus, []batchv1.Job) {
	t.Helper()
	current := &corev1alpha1.Task{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(task), current))
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(t.Context(), jobs))
	return current.Status, jobs.Items
}

func TestPublicationCheckStartsNoJobWithoutItsGateAndOwner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		gate      bool
		gateOwned bool
		wantPhase corev1alpha1.TaskPhase
	}{
		{name: "gate not created yet", wantPhase: corev1alpha1.TaskPhasePending},
		{name: "gate belongs to someone else", gate: true, wantPhase: corev1alpha1.TaskPhaseFailed},
		{name: "owning Task is gone", gate: true, gateOwned: true, wantPhase: corev1alpha1.TaskPhaseFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			task := taskJobIdentityFixture()
			task.Labels = map[string]string{labels.LabelSecurityStage: publicationCheckStage}
			task.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(
				&corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "parent", UID: "parent-uid"}}, corev1alpha1.GroupVersion.WithKind("Task"))}
			objects := []client.Object{task}
			if test.gate {
				gate := repositoryMonitorValidationGateConfigMap(task)
				if !test.gateOwned {
					gate.OwnerReferences = nil
				}
				objects = append(objects, gate)
			}
			r := newUnitReconciler(newTestScheme(), objects...)
			result, err := r.createTaskJob(t.Context(), task, nil, nil)
			require.NoError(t, err)
			status, jobs := taskJobStartState(t, r, task)
			require.Empty(t, jobs)
			require.Equal(t, test.wantPhase, status.Phase)
			if test.wantPhase == corev1alpha1.TaskPhasePending {
				require.Positive(t, result.RequeueAfter)
			}
		})
	}
}

func TestPublicationCheckRunsTheStoredCommandNotAStaleCopy(t *testing.T) {
	t.Parallel()
	parent, delta := publicationCheckFixture()
	check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, delta.VerifiedBaseline.Artifact)
	require.NoError(t, err)
	child := check.child.DeepCopy()
	child.UID = "child"
	signingKey := []byte(strings.Repeat("k", artifactcap.MinSecretBytes))
	grants, err := check.grants(t.Context(), &ACPDispatcher{
		ArtifactCapabilitySecret: signingKey, ArtifactReservations: &stubArtifactReservationRecorder{},
	}, time.Now().UTC())
	require.NoError(t, err)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: parent.Namespace, Name: child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret],
			UID: "authorization", OwnerReferences: child.OwnerReferences,
		},
		Type: corev1.SecretTypeOpaque, Data: grants,
	}
	r := newUnitReconciler(newTestScheme(), parent, child, secret, repositoryMonitorValidationGateConfigMap(child))
	r.ArtifactCapabilitySecret = signingKey
	r.JobBuilder.ControllerURL = testControllerURL
	stale := child.DeepCopy()
	stale.Spec.Command = []string{"stale-command"}
	_, err = r.createTaskJob(t.Context(), stale, nil, nil)
	require.NoError(t, err)
	status, jobs := taskJobStartState(t, r, child)
	require.Equal(t, corev1alpha1.TaskPhaseRunning, status.Phase, status.Message)
	require.Len(t, jobs, 1)
	for _, container := range jobs[0].Spec.Template.Spec.Containers {
		require.NotContains(t, container.Command, "stale-command")
		require.NotContains(t, container.Args, "stale-command")
	}
}

func TestValidationTaskWithoutProvenanceStartsNoJob(t *testing.T) {
	t.Parallel()
	task := repositoryMonitorValidationRuntimeTask()
	task.Status.Phase = corev1alpha1.TaskPhasePending
	r := newUnitReconciler(newTestScheme(), task)
	r.RepositoryValidationBindings = setupControllerSQLiteStore(t)
	_, err := r.createTaskJob(t.Context(), task, nil, nil)
	require.NoError(t, err)
	status, jobs := taskJobStartState(t, r, task)
	require.Equal(t, corev1alpha1.TaskPhaseFailed, status.Phase)
	require.Contains(t, status.Message, "provenance")
	require.Empty(t, jobs)
}

func TestRecoveredJobWithUnreadableConnectionBindingsFailsTask(t *testing.T) {
	t.Parallel()
	task := taskJobIdentityFixture()
	r := newUnitReconciler(newTestScheme(), task)
	job, err := r.JobBuilder.Build(t.Context(), task, nil, nil)
	require.NoError(t, err)
	job.UID = "recorded-job-uid"
	require.NoError(t, controllerutil.SetControllerReference(task, job, r.Scheme))
	for i := range job.Spec.Template.Spec.Containers {
		container := &job.Spec.Template.Spec.Containers[i]
		if container.Name == workerContainerName {
			container.Env = setControllerEnvValue(container.Env, workerenv.ConnectionBindings, "{")
		}
	}
	require.NoError(t, r.Create(t.Context(), job))
	task.Status.JobName, task.Status.JobUID = job.Name, string(job.UID)
	require.NoError(t, r.Status().Update(t.Context(), task))
	_, err = r.createTaskJob(t.Context(), task, nil, nil)
	require.NoError(t, err)
	status, _ := taskJobStartState(t, r, task)
	require.Equal(t, corev1alpha1.TaskPhaseFailed, status.Phase)
	require.Contains(t, status.Message, "connection bindings")
}

func TestJobBuildOutageDoesNotFailTask(t *testing.T) {
	t.Parallel()
	aiTask, agent := aiTaskWithAgentSecret(nil)
	secretTask := taskJobIdentityFixture()
	secretTask.Spec.SecretRef = &corev1alpha1.SecretReference{Name: "task-secret"}
	for _, test := range []struct {
		name  string
		task  *corev1alpha1.Task
		agent *corev1alpha1.Agent
	}{
		{name: "container Secret policy cannot be confirmed", task: secretTask},
		{name: "Agent Secret cannot be read", task: aiTask, agent: agent},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			objects := []client.Object{test.task}
			if test.agent != nil {
				objects = append(objects, test.agent)
			}
			r := newUnitReconciler(newTestScheme(), objects...)
			r.JobBuilder.ContainerTaskSecretUse.Enabled = true
			r.JobBuilder.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, ok := object.(*corev1.Secret); ok {
						return errors.New("API server unavailable")
					}
					return c.Get(ctx, key, object, opts...)
				},
			})
			_, err := r.createTaskJob(t.Context(), test.task, test.agent, nil)
			require.Error(t, err)
			status, jobs := taskJobStartState(t, r, test.task)
			require.NotEqual(t, corev1alpha1.TaskPhaseFailed, status.Phase)
			require.Empty(t, jobs)
		})
	}
}

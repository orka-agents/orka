package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
)

type interruptedRepairUsageStore struct {
	*storageclient.Client
	omit   bool
	writes int
}

func (s *interruptedRepairUsageStore) RegisterUsageTask(ctx context.Context, task store.UsageTask) error {
	s.writes++
	if s.omit {
		return errors.New("repair usage unavailable")
	}
	return s.Client.RegisterUsageTask(ctx, task)
}

func TestRepositoryMonitorRepairUsageRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := setupControllerSQLiteStore(t)
	monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "usage-recovery")
	require.NoError(t, corev1.AddToScheme(scheme))
	task := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
	task.CreationTimestamp = metav1.Now()
	task.Annotations[labels.AnnotationRepositoryMonitorName] = monitor.Name
	task.Annotations[labels.AnnotationMonitorItemKind] = repositoryMonitorPullRequestKind
	task.Annotations[labels.AnnotationMonitorItemNumber] = "1"
	task.Annotations[labels.AnnotationMonitorHeadSHA] = pr.HeadSHA
	task.Annotations[labels.AnnotationGitHubRepository] = pr.HeadRepo
	require.NoError(t, controllerutil.SetControllerReference(monitor, task, scheme))
	job, mutation := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseQueued, repositoryMonitorRepairTaskDigest(task))
	job.Repo = pr.HeadRepo
	require.NoError(t, db.UpdateRepairJob(ctx, job))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, task)...).Build()
	state := &interruptedRepairUsageStore{Client: db, omit: true}
	r := &RepositoryMonitorReconciler{Client: kube, Store: state}
	work, err := r.prepareMonitorUsageWork(ctx, monitor, job.Repo, repositoryMonitorPullRequestKind, job.PRNumber)
	require.NoError(t, err)
	worker := &TaskReconciler{Client: kube, ExecutionEventStore: db}
	require.NoError(t, worker.retainUsageTask(ctx, task))
	obs := store.UsageObservation{
		Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID), ID: "repair-attempt", CounterID: "repair-attempt",
		Source: store.UsageSourceProvider, Scope: store.UsageScopeCall, Provider: "scripted", Model: "fixture",
		Status: store.UsageStatusCompleted, Complete: true, InputTokens: new(int64(100)), OutputTokens: new(int64(1)), ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, db.RecordUsage(ctx, obs))
	launched := &store.WorkAction{TaskName: task.Name, Status: repositoryMonitorWorkActionStatusRunning, Phase: repositoryMonitorRepairPhaseQueued}
	require.NoError(t, r.recoverRepositoryMonitorRepairUsage(ctx, monitor, job, mutation, task, launched))
	for _, change := range []struct {
		name string
		edit func(*corev1alpha1.Task, *store.GitHubMutationRecord)
	}{
		{"replacement", func(v *corev1alpha1.Task, _ *store.GitHubMutationRecord) { v.UID = "other" }},
		{"recreated monitor", func(v *corev1alpha1.Task, _ *store.GitHubMutationRecord) { v.OwnerReferences[0].UID = "previous" }},
		{"other PR", func(v *corev1alpha1.Task, _ *store.GitHubMutationRecord) {
			v.Annotations[labels.AnnotationMonitorItemNumber] = "2"
		}},
		{"other repository", func(v *corev1alpha1.Task, _ *store.GitHubMutationRecord) {
			v.Annotations[labels.AnnotationGitHubRepository] = "other/repo"
		}},
		{"other head", func(_ *corev1alpha1.Task, v *store.GitHubMutationRecord) { v.TargetSHA = "other" }},
		{"other command", func(_ *corev1alpha1.Task, v *store.GitHubMutationRecord) { v.CommandEventID = "other" }},
		{"no verified UID", func(_ *corev1alpha1.Task, v *store.GitHubMutationRecord) { v.RequestDigest = "" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			candidate, push := task.DeepCopy(), *mutation
			change.edit(candidate, &push)
			require.NoError(t, r.recoverRepositoryMonitorRepairUsage(ctx, monitor, job, &push, candidate, nil))
		})
	}
	require.Zero(t, state.writes)
	for range 2 {
		done, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
		require.ErrorContains(t, err, "repair usage unavailable")
		require.False(t, done)
		active, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
		require.NoError(t, err)
		require.Equal(t, repositoryMonitorRepairPhaseQueued, active.Phase)
	}
	state.omit = false
	done, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
	require.NoError(t, err)
	require.True(t, done)
	done, err = r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 3, state.writes)
	require.NoError(t, worker.retainUsageTask(ctx, task))
	data, err := db.LoadUsage(ctx, store.UsageFilter{Namespaces: []string{monitor.Namespace}, AsOf: time.Now().UTC()})
	require.NoError(t, err)
	require.Len(t, data.Tasks, 1)
	require.Equal(t, string(task.UID), data.Tasks[0].TaskUID)
	require.Equal(t, work, data.Tasks[0].WorkID)
	require.Equal(t, "repair", data.Tasks[0].Role)
	require.Equal(t, job.PRNumber, data.Tasks[0].PRNumber)
	require.Len(t, data.Observations, 1)
	require.Equal(t, obs.InputTokens, data.Observations[0].InputTokens)
	require.Equal(t, obs.OutputTokens, data.Observations[0].OutputTokens)
}

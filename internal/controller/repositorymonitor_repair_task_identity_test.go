package controller

import (
	"context"
	"errors"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type failingMutationUpdateStore struct {
	store.RepositoryMonitorStore
	failures int
}

func (s *failingMutationUpdateStore) UpdateGitHubMutationRecord(ctx context.Context, record *store.GitHubMutationRecord) error {
	if s.failures > 0 {
		s.failures--
		return errors.New("injected mutation update failure")
	}
	return s.RepositoryMonitorStore.UpdateGitHubMutationRecord(ctx, record)
}

func repositoryMonitorRepairIdentityFixture(t *testing.T, name string) (*corev1alpha1.RepositoryMonitor, *runtime.Scheme, repositoryMonitorPullRequest) {
	t.Helper()
	monitor, _ := repositoryMonitorInventoryTestObjects(name)
	monitor.UID = "monitor-uid"
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	limit := int32(1)
	monitor.Spec.Repair.MaxRepairsPerPR, monitor.Spec.Repair.MaxRepairsPerHead = &limit, &limit
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	return monitor, scheme, repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
}

func repositoryMonitorRepairIdentityJob(t *testing.T, ctx context.Context, db store.RepositoryMonitorStore, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, phase string, digest string) (*store.RepairJob, *store.GitHubMutationRecord) {
	t.Helper()
	command := &store.CommandEvent{
		ID: "policy-command", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: pr.Number, HeadSHA: pr.HeadSHA, Source: repositoryMonitorControllerPolicySource, Intent: repositoryMonitorCommandIntentFixCI, Status: repositoryMonitorCommandProcessed,
	}
	require.NoError(t, db.CreateCommandEvent(ctx, command))
	job := &store.RepairJob{
		ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: command.Intent, Source: command.Source, Phase: phase, TaskName: "refused-repair",
	}
	require.NoError(t, db.CreateRepairJob(ctx, job))
	mutation := &store.GitHubMutationRecord{
		ID: repositoryMonitorRepairPushMutationID(job.ID), CommandEventID: command.ID, MonitorNamespace: monitor.Namespace,
		MonitorName: monitor.Name, Operation: pushBranchAction, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: pr.Number,
		TargetSHA: pr.HeadSHA, Status: repositoryMonitorRunPhaseQueued, RequestDigest: digest,
	}
	require.NoError(t, db.CreateGitHubMutationRecord(ctx, mutation))
	return job, mutation
}

func assertRepositoryMonitorRepairCharged(t *testing.T, ctx context.Context, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, want int) {
	t.Helper()
	_, countPR, countHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, pr.HeadRepo, pr, "api-fix-job", repositoryMonitorCommandIntentFix)
	require.NoError(t, err)
	require.Equal(t, want, countPR)
	require.Equal(t, want, countHead)
}

func TestRepositoryMonitorUnverifiedRefusedRepairStaysCharged(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{repositoryMonitorRepairPhaseQueued, repositoryMonitorRepairPhaseFailed} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "unverified-refused")
			job, _ := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, phase, "")
			task := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build(), Store: db}
			r.APIReader = r.Client
			if phase == repositoryMonitorRepairPhaseFailed {
				job.LastError = "task ended in phase Failed"
				require.NoError(t, db.UpdateRepairJob(ctx, job))
			}
			assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 1)
			if phase == repositoryMonitorRepairPhaseQueued {
				_, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
				require.NoError(t, err)
			}
			persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.NotEqual(t, repairbudget.PreStartFailureReason, persisted.LastError)
			require.NoError(t, r.Delete(ctx, task))
			assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 1)
		})
	}
}

func TestRepositoryMonitorLegacyRepairTaskFromAnotherCommandIsCharged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "legacy-foreign")
	repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseFailed, "")
	task := repositoryMonitorRefusedRepairTask(monitor.Namespace, "another-command")
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build(), Store: db}
	assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 1)
}

func TestRepositoryMonitorRepairTaskIdentityRecoversAcrossReconciles(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"create", "digest_write"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "identity-"+failure)
			job, mutation := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseQueued, "")
			task := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
			task.Status = corev1alpha1.TaskStatus{}
			require.NoError(t, controllerutil.SetControllerReference(monitor, task, scheme))
			failCreate := failure == "create"
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).Build()
			kube := interceptor.NewClient(base, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if failCreate {
					failCreate = false
					return errors.New("injected create failure")
				}
				return c.Create(ctx, obj, opts...)
			}})
			faulty := &failingMutationUpdateStore{RepositoryMonitorStore: db}
			if failure == "digest_write" {
				faulty.failures = 1
			}
			r := &RepositoryMonitorReconciler{Client: kube, Store: faulty}
			_, err := r.createOrRecoverRepositoryMonitorRepairTask(ctx, monitor, job, mutation, task.DeepCopy())
			require.Error(t, err)
			stored, err := db.GetGitHubMutationRecord(ctx, monitor.Namespace, mutation.ID)
			require.NoError(t, err)
			require.Empty(t, stored.RequestDigest)
			_, err = r.createOrRecoverRepositoryMonitorRepairTask(ctx, monitor, job, stored, task.DeepCopy())
			require.NoError(t, err)
			stored, err = db.GetGitHubMutationRecord(ctx, monitor.Namespace, mutation.ID)
			require.NoError(t, err)
			created := &corev1alpha1.Task{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(task), created))
			refused := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
			created.Status = refused.Status
			require.NoError(t, base.Status().Update(ctx, created))
			if failure == "digest_write" {
				require.Empty(t, stored.RequestDigest)
				assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 1)
				return
			}
			require.Equal(t, repositoryMonitorRepairTaskDigest(created), stored.RequestDigest)
			assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 0)
		})
	}
}

func TestRepositoryMonitorLostRepairTaskSettlesAsCharged(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"deleted", "replaced"} {
		t.Run(cause, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "lost-"+cause)
			original := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
			job, _ := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseQueued, repositoryMonitorRepairTaskDigest(original))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if cause == "replaced" {
				replacement := original.DeepCopy()
				replacement.UID = "replacement-task"
				builder = builder.WithObjects(replacement)
			}
			r := &RepositoryMonitorReconciler{Client: builder.Build(), Store: db}
			r.APIReader = r.Client
			state, err := r.repositoryMonitorRepairStateForHead(ctx, monitor, pr.Number, pr.HeadSHA)
			require.NoError(t, err)
			require.NotEqual(t, repositoryMonitorRepairPhaseQueued, state)
			ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
			require.NoError(t, err)
			require.True(t, ingested)
			persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, persisted.Phase)
			require.Equal(t, repositoryMonitorRepairTaskLostError, persisted.LastError)
			require.NotNil(t, persisted.CompletedAt)
			events := repositoryMonitorTestEventsOfType(t, db, monitor, repositoryMonitorEventRepairFailed)
			require.Len(t, events, 1)
			metadata := repositoryMonitorTestEventMetadata(t, events[0])
			require.Equal(t, repositoryMonitorRepairTaskLostError, metadata[eventReasonField])
			require.Equal(t, job.TaskName, metadata[eventTaskNameField])
			require.Equal(t, repositoryMonitorRepairPushMutationID(job.ID), metadata[repositoryMonitorEventMutationIDField])
			require.NotContains(t, metadata, "taskPhase")
			state, err = r.repositoryMonitorRepairStateForHead(ctx, monitor, pr.Number, pr.HeadSHA)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, state)
			assertRepositoryMonitorRepairCharged(t, ctx, r, monitor, pr, 1)
		})
	}
}

func TestRepositoryMonitorLostRepairTaskNeedsUncachedConfirmation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "lost-cache")
	original := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
	job, _ := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseQueued, repositoryMonitorRepairTaskDigest(original))
	r := &RepositoryMonitorReconciler{
		Client:    fake.NewClientBuilder().WithScheme(scheme).Build(),
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(original).Build(),
		Store:     db,
	}
	ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
	require.NoError(t, err)
	require.False(t, ingested)
	persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRepairPhaseQueued, persisted.Phase)
}

func TestRepositoryMonitorQueuedRepairWithoutTaskEvidenceStaysUncharged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "queued-no-task")
	job, _ := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseQueued, "")
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Store: db}
	r.APIReader = r.Client
	ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
	require.NoError(t, err)
	require.False(t, ingested)
	persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRepairPhaseQueued, persisted.Phase)
	require.Empty(t, persisted.LastError)
}

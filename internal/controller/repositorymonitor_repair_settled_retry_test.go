package controller

import (
	"context"
	"testing"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryMonitorRetriedCommandForSettledRepairDoesNotRecreateTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, scheme, pr := repositoryMonitorRepairIdentityFixture(t, "retried-settled")
	original := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
	job, _ := repositoryMonitorRepairIdentityJob(t, ctx, db, monitor, pr, repositoryMonitorRepairPhaseFailed, repositoryMonitorRepairTaskDigest(original))
	job.LastError = repositoryMonitorRepairTaskLostError
	require.NoError(t, db.UpdateRepairJob(ctx, job))
	command, err := db.GetCommandEvent(ctx, monitor.Namespace, "policy-command")
	require.NoError(t, err)
	command.Source = "api"
	command.Status = repositoryMonitorCommandAccepted
	require.NoError(t, db.UpdateCommandEvent(ctx, command))
	run := &store.MonitorRun{
		ID: repositoryMonitorCommandRunIDFromCommand(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		TargetKind: command.Kind, TargetNumber: command.Number, TargetSHA: command.HeadSHA, CommandEventID: command.ID,
		Phase: repositoryMonitorRunPhaseQueued,
	}
	require.NoError(t, db.CreateMonitorRun(ctx, run))
	item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
	require.NoError(t, db.UpsertMonitorItem(ctx, item))
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Store: db}
	handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
	require.NoError(t, err)
	require.True(t, handled)
	require.Zero(t, created)
	action, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(command.Intent)))
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorWorkActionStatusFailed, action.Status)
}

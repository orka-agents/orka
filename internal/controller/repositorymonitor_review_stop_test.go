package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func repositoryMonitorColdTaskCache(cl client.WithWatch, cache client.Reader) client.Client {
	return interceptor.NewClient(cl, interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return cache.List(ctx, list, opts...)
		},
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return cache.Get(ctx, key, obj, opts...)
		},
	})
}

func TestRepositoryMonitorReviewStopSurvivesCancellation(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"head7", "after-stop"} {
		t.Run(head, func(t *testing.T) {
			ctx := t.Context()
			db := setupControllerSQLiteStore(t)
			scheme := repositoryMonitorValidationTestScheme(t)
			monitor, secret := repositoryMonitorInventoryTestObjects("stopped-review")
			cl := withRepositoryMonitorTaskUIDs(fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&corev1alpha1.Task{}).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build())
			controller := func(commit string) *RepositoryMonitorReconciler {
				server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, strings.ReplaceAll(repositoryMonitorBackoffPullRequests, "head7", commit))
				t.Cleanup(server.Close)
				return &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
			}
			r := controller("head7")
			read := func() *store.MonitorItem {
				row, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
				require.NoError(t, err)
				return row
			}
			poll := func(id, intent string, want int) {
				t.Helper()
				run := &store.MonitorRun{ID: id, Trigger: repositoryMonitorRunTriggerSchedule}
				if intent != "" {
					item := read()
					now := time.Now()
					cmd := &store.CommandEvent{
						ID: "request-" + id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
						Repo: "orka-agents/orka", Kind: item.Kind, Number: item.Number, HeadSHA: item.HeadSHA,
						Intent: intent, Command: intent, CommentID: id, Source: "issue_comment", Status: "accepted", CreatedAt: now, ProcessedAt: &now,
					}
					require.NoError(t, db.CreateCommandEvent(ctx, cmd))
					run.Trigger, run.CommandEventID = repositoryMonitorTriggerLabelCommand, cmd.ID
					run.TargetKind, run.TargetNumber, run.TargetSHA = cmd.Kind, cmd.Number, cmd.HeadSHA
				}
				_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
				require.NoError(t, err)
				require.Equal(t, want, created)
				if intent != "" {
					action, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(run.CommandEventID, intent))
					require.NoError(t, err)
					require.Equal(t, repositoryMonitorWorkActionStatusSucceeded, action.Status)
				}
			}
			poll("start", "", 1)
			first := read().LastReviewID
			if head == "after-stop" {
				cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
				r.APIReader = cl
				r.Client = repositoryMonitorColdTaskCache(cl, cache)
			}
			poll("halt", "stop", 0)
			pendingStop := read()
			task := &corev1alpha1.Task{}
			require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: first}, task))
			require.Equal(t, corev1alpha1.TaskPhaseCancelled, task.Status.Phase)

			r = controller(head)
			r.Store = failMonitorItemUpsertStore{RepositoryMonitorStore: db}
			_, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
			require.ErrorContains(t, err, "database is locked")
			require.Equal(t, pendingStop, read())

			r = controller(head)
			stale := task.DeepCopy()
			stale.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}
			r.APIReader = cl
			r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
			handled, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
			r.Client = cl
			require.NoError(t, err)
			require.True(t, handled)
			stopped := read()
			require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, stopped.SkipReason)
			require.Equal(t, repositoryMonitorVerdictSkipped, stopped.LastVerdict)
			require.Equal(t, first, stopped.LastReviewID)
			poll("held", "", 0)
			require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, read().SkipReason)
			records, _, err := db.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Number: 7})
			require.NoError(t, err)
			require.Empty(t, records)

			poll("release", "resume", 0)
			poll("next", "", 1)
			replacement := read()
			require.Equal(t, repositoryMonitorRunPhaseQueued, replacement.LastVerdict)
			require.NotEqual(t, first, replacement.LastReviewID)
			require.Equal(t, head, replacement.HeadSHA)
			handled, err = r.settleStoppedRepositoryMonitorReview(ctx, monitor, pendingStop)
			require.NoError(t, err)
			require.False(t, handled)
			require.Equal(t, replacement, read())
			poll("again", "", 0)
		})
	}
}

func TestRepositoryMonitorStoppedReviewCleansValidationWithoutApplyingResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := setupControllerSQLiteStore(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("stop-validation")
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	task := repositoryMonitorReviewIngestTestTask("stop-validation-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(task)
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	child := repositoryMonitorValidationTaskForTest(monitor, task, corev1alpha1.TaskPhaseRunning, repositoryMonitorTestHeadSHA)
	seedRepositoryMonitorValidationBindingForTest(t, ctx, db, monitor, task, child, repositoryMonitorValidationTestCommand)
	command := repositoryMonitorValidationCommandSecretForTest(task, child, repositoryMonitorValidationTestCommand)
	scheme := repositoryMonitorValidationTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(monitor, task, child, command).Build()
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor).Build()
	r := &RepositoryMonitorReconciler{Client: repositoryMonitorColdTaskCache(cl, cache), APIReader: cl, Scheme: scheme, Store: db, ResultStore: db}
	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1,
		State: repositoryMonitorItemStateOpen, HeadSHA: repositoryMonitorTestHeadSHA, LastReviewID: task.Name,
		LastVerdict: repositoryMonitorRunPhaseQueued, SkipReason: repositoryMonitorIssueSkipStoppedByCommand,
	}
	require.NoError(t, db.UpsertMonitorItem(ctx, item))
	handled, pending, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	require.NoError(t, err)
	require.False(t, handled)
	require.True(t, pending)
	now := time.Now()
	cmd := &store.CommandEvent{
		ID: "resume", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Repo: "orka-agents/orka",
		Kind: item.Kind, Number: item.Number, HeadSHA: item.HeadSHA, Intent: "resume", Command: "resume",
		CommentID: "resume", Source: "issue_comment", Status: "accepted", CreatedAt: now, ProcessedAt: &now,
	}
	require.NoError(t, db.CreateCommandEvent(ctx, cmd))
	run := &store.MonitorRun{ID: "release", Trigger: repositoryMonitorTriggerLabelCommand, CommandEventID: cmd.ID, TargetKind: item.Kind, TargetNumber: item.Number, TargetSHA: item.HeadSHA}
	pr := repositoryMonitorPullRequest{Number: item.Number, HeadSHA: item.HeadSHA, State: item.State}
	_, _, err = r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
	require.ErrorIs(t, err, errRepositoryMonitorStoppedReviewPending)
	require.Equal(t, repositoryMonitorRunRetryScheduled, repositoryMonitorRunFailureState(err))
	require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, item.SkipReason)

	handled, pending, err = r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, pending)
	require.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(child), &corev1alpha1.Task{})))
	require.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(command), &corev1.Secret{})))
	current, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, item.Kind, item.ItemKey)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, current.SkipReason)
	require.Equal(t, repositoryMonitorVerdictSkipped, current.LastVerdict)
	require.Empty(t, current.LastReviewedHeadSHA)
	records, _, err := db.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Number: item.Number})
	require.NoError(t, err)
	require.Empty(t, records)
	handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, current)
	require.NoError(t, err)
	require.True(t, handled)
	require.Zero(t, created)
	require.Empty(t, current.SkipReason)
	require.Equal(t, repositoryMonitorVerdictSkipped, current.LastVerdict)
}

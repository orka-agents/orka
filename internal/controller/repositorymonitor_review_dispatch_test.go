package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRepositoryMonitorReviewDispatchSurvivesQueuedItemWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		initialTarget, retryTarget string
		finish                     bool
	}{
		{name: "poll then targeted", retryTarget: "head7"},
		{name: "targeted then poll", initialTarget: "head7"},
		{name: "finished before retry", finish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "dispatch")
			r.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: db, failures: 1}
			first := &store.MonitorRun{ID: "first", TargetSHA: tc.initialTarget}
			_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, first, "orka-agents", "orka")
			if err == nil || created != 1 {
				t.Fatalf("first poll created %d tasks, err=%v, want one task and a failed item write", created, err)
			}
			var tasks corev1alpha1.TaskList
			if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 {
				t.Fatalf("initial task count=%d err=%v", len(tasks.Items), err)
			}
			original := tasks.Items[0].DeepCopy()
			if tc.finish {
				original.Status.Phase = corev1alpha1.TaskPhaseSucceeded
				original.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
				if err := db.SaveResult(ctx, original.Namespace, original.Name, repositoryMonitorReviewResultEnvelope(t, 7, "head7", repositoryMonitorReviewVerdictPassed)); err != nil {
					t.Fatal(err)
				}
				if err := r.Update(ctx, original); err != nil {
					t.Fatal(err)
				}
			}
			r.Store = db
			retry := &store.MonitorRun{ID: "retry", TargetSHA: tc.retryTarget}
			selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, retry, "orka-agents", "orka")
			if err != nil || selected != 1 || created != 0 {
				t.Fatalf("retry selected=%d created=%d err=%v, want the original task recovered", selected, created, err)
			}
			if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 {
				t.Fatalf("task count=%d err=%v, want one task", len(tasks.Items), err)
			}
			item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil || item.LastReviewID != original.Name || item.LastVerdict != repositoryMonitorRunPhaseQueued || item.SkipReason != "" {
				t.Fatalf("recovered item=%+v err=%v", item, err)
			}
			for _, kind := range []string{"item_selected", "review_task_created"} {
				events, _, err := db.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: kind, Limit: 5})
				if err != nil || len(events) != 1 || events[0].RunID != first.ID {
					t.Fatalf("%s events=%+v err=%v, want one event for the original run", kind, events, err)
				}
			}
			if !tc.finish {
				return
			}
			if _, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil {
				t.Fatal(err)
			}
			item, err = db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil || item.LastReviewID != repositoryMonitorReviewRecordID(original) || item.LastVerdict != repositoryMonitorReviewVerdictPassed {
				t.Fatalf("ingested item=%+v err=%v", item, err)
			}
			monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Nanosecond}
			_, created, _, err = r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "expired"}, "orka-agents", "orka")
			if err != nil || created != 1 {
				t.Fatalf("expired review created=%d err=%v, want a fresh task", created, err)
			}
		})
	}
}

func TestRepositoryMonitorReviewDispatchBindsTheComparison(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, old, replacement string
	}{
		{"base advanced", `"sha":"base"`, `"sha":"newbase"`},
		{"source branch changed", "feature", "other"},
		{"source repository changed", "orka-agents/orka", "someone/orka"},
		{"different author", `"number":7`, `"number":7,"user":{"login":"bob"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "comparison")
			r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
			r.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: db, failures: 2}
			poll := func(id string, want int, failure string) {
				t.Helper()
				run := &store.MonitorRun{ID: id, Trigger: repositoryMonitorRunTriggerSchedule}
				_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
				if failure == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, failure)
				}
				require.Equal(t, want, created)
			}
			poll("first", 1, "injected item write failure")
			var tasks corev1alpha1.TaskList
			require.NoError(t, r.List(ctx, &tasks))
			require.Len(t, tasks.Items, 1)
			first := tasks.Items[0].Name
			body := strings.Replace(repositoryMonitorBackoffPullRequests, tc.old, tc.replacement, 1)
			server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, body)
			defer server.Close()
			r.GitHubAPIBaseURL = server.URL
			poll("first", 0, "changed during review run")
			poll("second", 1, "injected item write failure")
			poll("retry", 0, "")
			poll("steady", 0, "")
			require.NoError(t, r.List(ctx, &tasks))
			require.Len(t, tasks.Items, 2)
			item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			require.NoError(t, err)
			require.NotEqual(t, first, item.LastReviewID)
			second := &corev1alpha1.Task{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: item.LastReviewID}, second))
			comparison, ok := repositoryMonitorReviewPromptContext(second.Spec.Prompt)
			require.True(t, ok)
			require.Equal(t, item.BaseSHA, comparison.BaseSHA)
			require.Equal(t, item.HeadSHA, comparison.HeadSHA)
			require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
		})
	}
}

func TestRepositoryMonitorReviewDispatchNeedsComparisonEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "early")
	const repo = "orka-agents/orka"
	run := &store.MonitorRun{ID: "legacy"}
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: "head7", HeadRepo: repo, HeadBranch: "feature", BaseSHA: "old", BaseBranch: "main"}
	id := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewSelectedEvent, "review", string(monitor.UID), repo, "")
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID,
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, ItemSHA: pr.HeadSHA,
		EventType: repositoryMonitorReviewSelectedEvent, Actor: controllerNameValue, Summary: "Legacy review selection",
		Metadata: map[string]any{eventTaskNameField: repositoryMonitorReviewTaskName(monitor, run, pr)},
	})
	require.NoError(t, err)
	require.NoError(t, db.CreateMonitorEvent(ctx, event))
	selectRun := func(id string) (*store.MonitorRun, bool, error) {
		return r.selectRepositoryMonitorReviewRun(ctx, monitor, &store.MonitorRun{ID: id}, repo, pr, nil)
	}
	_, _, err = selectRun("legacy")
	require.ErrorContains(t, err, "changed during review run")
	for _, base := range []string{"old", "next", "last"} {
		pr.BaseSHA = base
		fresh, retry, err := selectRun(base)
		require.NoError(t, err)
		require.False(t, retry)
		require.Equal(t, base, fresh.ID)
		recovered, retry, err := selectRun("another")
		require.NoError(t, err)
		require.True(t, retry)
		require.Equal(t, base, recovered.ID)
	}
}

func TestRepositoryMonitorReviewDispatchRespectsHeadAndOwnership(t *testing.T) {
	for _, changedHead := range []bool{true, false} {
		ctx := t.Context()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "dispatch-scope")
		r.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: db, failures: 1}
		_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "first"}, "orka-agents", "orka")
		if err == nil || created != 1 {
			t.Fatalf("first poll created=%d err=%v", created, err)
		}
		r.Store = db
		var tasks corev1alpha1.TaskList
		if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 {
			t.Fatalf("initial task count=%d err=%v", len(tasks.Items), err)
		}
		original := &tasks.Items[0]
		original.OwnerReferences = nil
		if err := r.Update(ctx, original); err != nil {
			t.Fatal(err)
		}
		if changedHead {
			server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, strings.ReplaceAll(repositoryMonitorBackoffPullRequests, "head7", "head8"))
			t.Cleanup(server.Close)
			r.GitHubAPIBaseURL = server.URL
		}
		_, created, _, err = r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "retry"}, "orka-agents", "orka")
		if changedHead {
			if err != nil || created != 1 {
				t.Fatalf("new head created=%d err=%v, want a fresh task", created, err)
			}
		} else if err == nil || created != 0 {
			t.Fatalf("wrong owner created=%d err=%v, want an error without a new task", created, err)
		}
	}
}

func changeRepositoryMonitorRecordedReview(t *testing.T, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, mode string) {
	t.Helper()
	ctx := t.Context()
	switch mode {
	case "title edited":
		server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, strings.Replace(repositoryMonitorBackoffPullRequests, `"number":7`, `"number":7,"title":"Updated title"`, 1))
		t.Cleanup(server.Close)
		r.GitHubAPIBaseURL = server.URL
	case "different UID":
		if err := r.Delete(ctx, task); err != nil {
			t.Fatal(err)
		}
		task.UID, task.ResourceVersion = "other-uid", ""
		if err := r.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	case "deleted":
		if err := r.Delete(ctx, task); err != nil {
			t.Fatal(err)
		}
	case "reviewer changed":
		monitor.Spec.Agents.Reviewer.Name = "another-reviewer"
	default:
		switch mode {
		case "workspace changed":
			task.Spec.Workspace.Ref = "other"
		case "prompt edited":
			task.Spec.Prompt += "changed"
		case "wrong owner":
			task.OwnerReferences = nil
		}
		if err := r.Update(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRepositoryMonitorReviewDispatchRecoversOnlyTheRecordedTask(t *testing.T) {
	for _, mode := range []string{"title edited", "different UID", "prompt edited", "wrong owner", "reviewer changed", "workspace changed", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "recorded")
			r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
			r.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: db, failures: 1}
			poll := func(id string) (int, error) {
				_, count, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: id}, "orka-agents", "orka")
				return count, err
			}
			if count, err := poll("first"); err == nil || count != 1 {
				t.Fatalf("first poll created=%d err=%v", count, err)
			}
			var tasks corev1alpha1.TaskList
			if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 || tasks.Items[0].UID == "" {
				t.Fatalf("initial task count=%d err=%v, want one task with a UID", len(tasks.Items), err)
			}
			task := &tasks.Items[0]
			changeRepositoryMonitorRecordedReview(t, r, monitor, task, mode)
			r.Store = db
			count, err := poll("retry")
			switch mode {
			case "title edited":
				item, getErr := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
				if err != nil || count != 0 || getErr != nil || item.LastReviewID != task.Name || item.Title != "Updated title" {
					t.Fatalf("retry created=%d err=%v item=%+v getErr=%v", count, err, item, getErr)
				}
			case "deleted":
				if err != nil {
					t.Fatal(err)
				}
				next, err := poll("next")
				if err != nil || count+next != 1 {
					t.Fatalf("deleted task replacement count=%d err=%v", count+next, err)
				}
				if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 || tasks.Items[0].Name == task.Name {
					t.Fatalf("replacement task count=%d err=%v, want a distinct task", len(tasks.Items), err)
				}
			default:
				if count != 0 || err == nil {
					t.Fatalf("retry created=%d err=%v, want a conflict without a replacement", count, err)
				}
			}
		})
	}
}

type repositoryMonitorSelectionFailingStore struct {
	store.RepositoryMonitorStore
	err       error
	eventType string
}

func (s *repositoryMonitorSelectionFailingStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	if event.EventType == s.eventType {
		return s.err
	}
	return s.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

func TestRepositoryMonitorReviewDispatchRequiresDurableSelection(t *testing.T) {
	for _, failure := range []error{errors.New("unavailable"), store.ErrConflict, store.FencedErrorf("stale"), store.ErrPreconditionFailed} {
		ctx := t.Context()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "selection")
		r.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: db, err: failure, eventType: "item_selected"}
		_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "first"}, "orka-agents", "orka")
		if err == nil || created != 0 {
			t.Fatalf("selection failure %v created=%d err=%v", failure, created, err)
		}
		var tasks corev1alpha1.TaskList
		if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 0 {
			t.Fatalf("task count=%d err=%v, want no task without a persisted selection", len(tasks.Items), err)
		}
	}
}

func TestRepositoryMonitorReviewDispatchRetriesWithoutCreationReceipt(t *testing.T) {
	for _, changeTitle := range []bool{false, true} {
		ctx := t.Context()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "no-receipt")
		r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
		failure := errors.New("lost creation event")
		r.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: db, err: failure, eventType: repositoryMonitorReviewCreatedEvent}
		_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "first", TargetSHA: "head7"}, "orka-agents", "orka")
		if !errors.Is(err, failure) || created != 1 {
			t.Fatalf("first poll created=%d err=%v", created, err)
		}
		if changeTitle {
			changeRepositoryMonitorRecordedReview(t, r, monitor, nil, "title edited")
		}
		r.Store = db
		_, created, _, err = r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "retry"}, "orka-agents", "orka")
		if created != 0 || changeTitle != (err != nil) {
			t.Fatalf("title changed=%v retry created=%d err=%v, want strict prompt matching", changeTitle, created, err)
		}
		var tasks corev1alpha1.TaskList
		if err := r.List(ctx, &tasks); err != nil || len(tasks.Items) != 1 {
			t.Fatalf("task count=%d err=%v", len(tasks.Items), err)
		}
	}
}

package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
		finish, receipt            bool
	}{
		{name: "poll then targeted", retryTarget: "head7", receipt: true},
		{name: "targeted then poll", initialTarget: "head7"},
		{name: "finished before retry", finish: true, receipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "dispatch")
			if tc.receipt {
				r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
			}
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
				original.Annotations[acpExternalRuntimeTaskAnnotation] = "external"
				original.Status.Phase = corev1alpha1.TaskPhaseSucceeded
				original.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
				if err := db.SaveResult(ctx, original.Namespace, original.Name, repositoryMonitorReviewResultEnvelope(t, 7, "head7", repositoryMonitorReviewVerdictPassed)); err != nil {
					t.Fatal(err)
				}
			} else {
				original.Labels[acpRuntimeTaskPoolLabel] = "review-pool"
			}
			original.Annotations[acpRuntimeQueuedAtAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
			require.NoError(t, r.Update(ctx, original))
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

func TestRepositoryMonitorCIBlockedReviewKeepsOnlyTheVerifiedTask(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"queued", "succeeded", "cancelled", "deleted", "different UID", "reviewer changed",
		"prompt edited", "wrong owner", "workspace changed", "new head", "new base", "renamed branch",
		"other repository", "other author", "concurrent stop", "concurrent result", "concurrent replacement",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "ci-blocked")
			r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
			run := &store.MonitorRun{ID: "first", Trigger: repositoryMonitorRunTriggerSchedule}
			_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
			require.NoError(t, err)
			require.Equal(t, 1, created)
			read := func() *store.MonitorItem {
				row, readErr := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
				require.NoError(t, readErr)
				return row
			}
			original := read()
			task := &corev1alpha1.Task{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: original.LastReviewID}, task))
			pr := repositoryMonitorPullRequest{
				Number: original.Number, HeadBranch: original.HeadBranch, HeadSHA: original.HeadSHA,
				BaseBranch: original.BaseBranch, BaseSHA: original.BaseSHA, HeadRepo: "orka-agents/orka",
				Author: original.Author, State: original.State,
			}
			switch mode {
			case "new head":
				pr.HeadSHA = "new-tip"
			case "new base":
				pr.BaseSHA = "new-base"
			case "renamed branch":
				pr.HeadBranch = "new-branch"
			case "other repository":
				pr.HeadRepo = "contributor/orka"
			case "other author":
				pr.Author = "someone-else"
			case "different UID", "deleted", "reviewer changed", "prompt edited", "wrong owner", "workspace changed":
				changeRepositoryMonitorRecordedReview(t, r, monitor, task, mode)
			case "succeeded", "cancelled":
				task.Status.Phase = map[string]corev1alpha1.TaskPhase{
					"succeeded": corev1alpha1.TaskPhaseSucceeded,
					"cancelled": corev1alpha1.TaskPhaseCancelled,
				}[mode]
				require.NoError(t, r.Update(ctx, task))
			}
			item := repositoryMonitorItemFromPullRequest(monitor, pr, original)
			item.CIState = repositoryMonitorCINotGreen
			switch mode {
			case "concurrent stop":
				original.SkipReason = repositoryMonitorIssueSkipStoppedByCommand
			case "concurrent result":
				original.LastReviewID, original.LastVerdict = "accepted", repositoryMonitorReviewVerdictPassed
			case "concurrent replacement":
				original.LastReviewID = "new-task"
			}
			if strings.HasPrefix(mode, "concurrent") {
				require.NoError(t, db.UpsertMonitorItem(ctx, original))
			}
			before := read()
			require.NoError(t, r.saveRepositoryMonitorCIBlockedReview(ctx, monitor, "orka-agents", "orka", pr, item))
			after := read()
			switch mode {
			case "queued", "succeeded":
				require.Equal(t, repositoryMonitorRunPhaseQueued, after.LastVerdict)
				require.Equal(t, task.Name, after.LastReviewID)
				require.Equal(t, repositoryMonitorCINotGreen, after.CIState)
			case "concurrent stop", "concurrent replacement", "concurrent result":
				require.Equal(t, before, after)
			default:
				require.Equal(t, repositoryMonitorVerdictSkipped, after.LastVerdict)
				require.Equal(t, repositoryMonitorCINotGreen, after.SkipReason)
			}
		})
	}
}

func TestRepositoryMonitorGreenCommandStartsFreshReview(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "ci-green")
	r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
	_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "first", Trigger: repositoryMonitorRunTriggerSchedule}, "orka-agents", "orka")
	require.NoError(t, err)
	require.Equal(t, 1, created)
	original, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseQueued, original.LastVerdict)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if repositoryMonitorInventoryServerRoutesReviewContext(t, w, req, repositoryMonitorBackoffPullRequests) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/repos/orka-agents/orka/commits/head7/check-runs":
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"name":"tests","status":"completed","conclusion":"success"}]}`))
		case "/repos/orka-agents/orka/commits/head7/status":
			_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	r.GitHubAPIBaseURL = server.URL
	monitor.Spec.Review.RequireGreenCI = true
	now := time.Now()
	command := &store.CommandEvent{
		ID: "review-again", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, MonitorGeneration: monitor.Generation,
		Repo: "orka-agents/orka", Kind: original.Kind, Number: original.Number, HeadSHA: original.HeadSHA,
		Intent: "review", Command: "review", CommentID: "comment", Source: "issue_comment", Status: "accepted", CreatedAt: now, ProcessedAt: &now,
	}
	require.NoError(t, db.CreateCommandEvent(ctx, command))
	run := &store.MonitorRun{
		ID: "fresh", Trigger: repositoryMonitorTriggerLabelCommand, CommandEventID: command.ID,
		TargetKind: original.Kind, TargetNumber: original.Number, TargetSHA: original.HeadSHA,
	}
	_, created, _, err = r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
	require.NoError(t, err)
	require.Equal(t, 1, created)
	action, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, "review"))
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorWorkActionStatusRunning, action.Status)
	require.NotEmpty(t, action.TaskName)
	require.NotEqual(t, original.LastReviewID, action.TaskName)
	current, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, original.Kind, original.ItemKey)
	require.NoError(t, err)
	require.Equal(t, action.TaskName, current.LastReviewID)
	require.Equal(t, repositoryMonitorCIStatePassed, current.CIState)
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
			case "reviewer changed":
				require.NoError(t, err)
				require.Equal(t, 1, count)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(task), task))
				require.True(t, repositoryMonitorReviewRetired(task.Annotations))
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

func (f *repositoryMonitorReviewContextAdoptionFixture) dispatch(t *testing.T, id string) (string, bool, error) {
	t.Helper()
	name, created, _, err := f.reconciler.dispatchRepositoryMonitorReview(t.Context(), f.monitor, &store.MonitorRun{ID: id}, "orka-agents", "orka", "tok", f.pr, nil, "", 0, true)
	return name, created, err
}

func (f *repositoryMonitorReviewContextAdoptionFixture) loseCreationReceipt(t *testing.T) string {
	t.Helper()
	db := f.reconciler.Store
	lost := errors.New("lost creation receipt")
	f.reconciler.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: db, err: lost, eventType: repositoryMonitorReviewCreatedEvent}
	name, created, err := f.dispatch(t, "first")
	require.ErrorIs(t, err, lost)
	require.True(t, created)
	f.reconciler.Store = db
	return name
}

func TestRepositoryMonitorReviewDispatchRecoversTrimmedPathsWithoutReceipt(t *testing.T) {
	t.Parallel()
	filePath := strings.Repeat("f", repositoryMonitorReviewContextMaxPathBytes)
	threadPath := strings.Repeat("t", 256)
	for _, variant := range []string{"current envelope", "no merge base", "diff unavailable", "diff unavailable with exact paths"} {
		t.Run(variant, func(t *testing.T) {
			f := newReviewAdoptionFixtureWithEvidence(t,
				`[{"filename":" `+filePath+`","previous_filename":"old.go ","status":"renamed","additions":1,"deletions":1,"patch":"@@ -1 +1 @@\n-a\n+b"}]`,
				`[{"id":"thread","path":" `+threadPath+`","line":1,"comments":{"nodes":[{"id":"c1","body":"original comment","author":{"__typename":"User","login":"maintainer"}}]}}]`)
			unavailable := strings.HasPrefix(variant, "diff unavailable")
			if unavailable {
				f.filesStatus.Store(http.StatusBadGateway)
			}
			name := f.loseCreationReceipt(t)
			f.filesStatus.Store(http.StatusOK)
			var originalPrompt string
			f.rewritePrompt(t, name, func(prompt string) string {
				current, ok := repositoryMonitorReviewPromptContext(prompt)
				require.True(t, ok)
				require.Len(t, current.ExistingThreads, 1)
				require.Equal(t, " "+threadPath[:255]+"…", current.ExistingThreads[0].Path)
				original := renderRepositoryMonitorReviewContext(current)
				if unavailable {
					require.Equal(t, "github_api_status_502", current.ContextUnavailable)
				} else {
					require.Len(t, current.Files, 1)
					require.Equal(t, (" " + filePath)[:len(filePath)], current.Files[0].Path)
					require.Equal(t, "old.go ", current.Files[0].PreviousPath)
					if variant == "no merge base" {
						current.MergeBaseSHA = ""
					}
					current.Files[0].Path, current.Files[0].PreviousPath = filePath, "old.go"
					current.Truncated.Files = true
				}
				if variant != "diff unavailable with exact paths" {
					current.ExistingThreads[0].Path = threadPath
					prompt = strings.Replace(prompt, original, renderRepositoryMonitorReviewContext(current), 1)
				}
				originalPrompt = prompt
				return strings.Replace(originalPrompt, "original comment", "edited comment", 1)
			})
			_, _, err := f.dispatch(t, "edited")
			require.ErrorContains(t, err, "controller-rendered")
			f.rewritePrompt(t, name, func(string) string { return originalPrompt })
			got, created, err := f.dispatch(t, "retry")
			require.NoError(t, err)
			require.False(t, created)
			require.Equal(t, name, got)
		})
	}
}

func TestRepositoryMonitorReviewDispatchRecoversTrimmedIncrementalPlan(t *testing.T) {
	t.Parallel()
	f := newReviewAdoptionFixtureWithEvidence(t, `[{"filename":" new.bin","status":"added"}]`, `[]`)
	ctx := t.Context()
	old := f.pr
	old.HeadSHA = "old"
	prior := repositoryMonitorReviewIngestTestTask("prior", f.monitor.Name, old.Number, old.HeadSHA)
	base := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", old, []repositoryMonitorPullRequestFileResponse{{Filename: "main.go", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-p\n+a"}})
	base.MergeBaseSHA = "ancestor"
	prior.Spec.Prompt = "review\n" + renderRepositoryMonitorReviewContext(base) + "\n"
	require.NoError(t, f.reconciler.Create(ctx, prior))
	db := f.reconciler.Store
	record := &store.ReviewRecord{ID: prior.Name, TaskName: prior.Name, MonitorName: f.monitor.Name, MonitorNamespace: f.monitor.Namespace, Kind: repositoryMonitorPullRequestKind, Number: old.Number, HeadSHA: old.HeadSHA, Verdict: repositoryMonitorReviewVerdictPassed}
	require.NoError(t, db.CreateReviewRecord(ctx, record))
	name := f.loseCreationReceipt(t)
	var task corev1alpha1.Task
	require.NoError(t, f.reconciler.Get(ctx, client.ObjectKey{Namespace: f.monitor.Namespace, Name: name}, &task))
	require.Equal(t, repositoryMonitorReviewModeFull, task.Annotations[repositoryMonitorAnnotationReviewMode])
	current, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
	require.True(t, ok)
	require.Len(t, current.Files, 1)
	current.Files[0].Path = "new.bin"
	current.Truncated.Files = true
	legacy := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: record, Delta: []repositoryMonitorPullRequestFileResponse{{Filename: " new.bin", Status: "added"}}}
	task.Spec.Prompt, _ = renderRepositoryMonitorPlannedReview(f.monitor, "orka-agents", "orka", f.pr, current, legacy, true)
	delta, ok := repositoryMonitorReviewPromptDelta(task.Spec.Prompt)
	require.True(t, ok && delta.Truncated.Files)
	require.Len(t, delta.Files, 1)
	require.Equal(t, "new.bin", delta.Files[0].Path)
	require.NoError(t, f.reconciler.Update(ctx, &task))
	_, _, err := f.dispatch(t, "wrong-mode")
	require.ErrorContains(t, err, "annotations do not match")
	task.Annotations[repositoryMonitorAnnotationReviewMode] = repositoryMonitorReviewModeIncremental
	task.Annotations[repositoryMonitorAnnotationReviewBase] = "different"
	require.NoError(t, f.reconciler.Update(ctx, &task))
	_, _, err = f.dispatch(t, "wrong-base")
	require.ErrorContains(t, err, "annotations do not match")
	task.Annotations[repositoryMonitorAnnotationReviewBase] = record.ID
	require.NoError(t, f.reconciler.Update(ctx, &task))
	got, created, err := f.dispatch(t, "retry")
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, name, got)
}

func TestRepositoryMonitorDispatchRecoversAcrossCarryForward(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		image                    string
		initialFull, lostReceipt bool
	}{
		{name: "carry only"},
		{name: "validate carried findings", image: carryTestImage},
		{name: "validate without receipt", image: carryTestImage, lostReceipt: true},
		{name: "full review already queued", initialFull: true},
		{name: "full review without receipt", initialFull: true, lostReceipt: true},
		{name: "full review with validation without receipt", initialFull: true, lostReceipt: true, image: carryTestImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCarryTestFixture(t, "retry-carry", func(monitor *corev1alpha1.RepositoryMonitor) {
				monitor.Spec.Validation.Image = tc.image
			})
			f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
				if tc.image != "" {
					record.ValidationImage = tc.image
					record.ValidationStatus = repositoryMonitorValidationStatusPassed
				}
			})
			if tc.initialFull {
				f.github.set(carryTestMergedHead, carryTestReviewedFiles(), "diverged")
			}
			poll := func(id string) (int, error) {
				_, created, _, err := f.r.processPullRequestInventoryRun(f.ctx, f.monitor, &store.MonitorRun{ID: id, TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
				return created, err
			}
			f.r.Store = failMonitorItemUpsertStore{RepositoryMonitorStore: f.db}
			if tc.lostReceipt {
				f.r.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: f.db, err: errors.New("lost creation event"), eventType: repositoryMonitorReviewCreatedEvent}
			}
			want := 0
			if tc.image != "" || tc.initialFull {
				want = 1
			}
			created, err := poll("first")
			require.Error(t, err)
			require.Equal(t, want, created)
			f.github.set(carryTestMergedHead, carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead)
			f.r.Store = f.db
			for _, pollID := range []string{"retry", "settled"} {
				created, err = poll(pollID)
				require.NoError(t, err)
				require.Zero(t, created)
			}
			var tasks corev1alpha1.TaskList
			require.NoError(t, f.r.List(f.ctx, &tasks))
			require.Len(t, tasks.Items, 1+want)
			events, _, err := f.db.ListMonitorEvents(f.ctx, store.MonitorEventFilter{Namespace: f.monitor.Namespace, MonitorName: f.monitor.Name, EventType: repositoryMonitorReviewCreatedEvent, Limit: 5})
			require.NoError(t, err)
			require.Len(t, events, want)
			item, err := f.db.GetMonitorItem(f.ctx, f.monitor.Namespace, f.monitor.Name, repositoryMonitorPullRequestKind, "7")
			require.NoError(t, err)
			if want == 0 {
				require.Equal(t, repositoryMonitorReviewVerdictPassed, item.LastVerdict)
				require.Equal(t, carryTestMergedHead, item.LastReviewedHeadSHA)
				return
			}
			require.Equal(t, "first", events[0].RunID)
			require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
			review := f.task(item.LastReviewID)
			require.NotEqual(t, carryTestSourceTask, review.Name)
			require.Equal(t, tc.image != "" && !tc.initialFull, repositoryMonitorReviewTaskCarriesForward(review))
		})
	}
}

func TestRepositoryMonitorDispatchRejectsUnverifiedTaskBeforeCarry(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"wrong owner", "reviewer changed", "prompt edited", "workspace changed"} {
		t.Run(change, func(t *testing.T) {
			f := newCarryTestFixture(t, "verify-carry", nil)
			f.seedSource(carryTestReviewedFiles(), nil)
			f.github.set(carryTestMergedHead, carryTestReviewedFiles(), "diverged")
			lost := errors.New("lost creation event")
			f.r.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: f.db, err: lost, eventType: repositoryMonitorReviewCreatedEvent}
			first := &store.MonitorRun{ID: "first", TargetKind: repositoryMonitorPullRequestKind}
			_, created, _, err := f.r.processPullRequestInventoryRun(f.ctx, f.monitor, first, "orka-agents", "orka")
			require.ErrorIs(t, err, lost)
			require.Equal(t, 1, created)
			pr := f.pr(carryTestMergedHead)
			task := f.task(repositoryMonitorReviewTaskName(f.monitor, first, pr))
			changeRepositoryMonitorRecordedReview(t, f.r, f.monitor, task, change)
			f.github.set(carryTestMergedHead, carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead)
			f.r.Store = f.db
			retry := &store.MonitorRun{ID: "retry", TargetKind: repositoryMonitorPullRequestKind}
			_, created, _, err = f.r.processPullRequestInventoryRun(f.ctx, f.monitor, retry, "orka-agents", "orka")
			require.Error(t, err)
			require.Zero(t, created)
			_, err = f.db.GetReviewRecord(f.ctx, f.monitor.Namespace, repositoryMonitorCarriedReviewRecordID(f.monitor, pr))
			require.ErrorIs(t, err, store.ErrNotFound)
			var tasks corev1alpha1.TaskList
			require.NoError(t, f.r.List(f.ctx, &tasks))
			require.Len(t, tasks.Items, 2)
		})
	}
}

func TestRepositoryMonitorReviewDigestKeepsReviewMetadata(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		UID: "original", Labels: map[string]string{"review": "one"}, Annotations: map[string]string{"policy": "one"},
	}}
	before, err := repositoryMonitorReviewTaskDigest(task)
	require.NoError(t, err)
	task.Labels[acpExecutionWorkspaceLinkLabel] = "workspace"
	task.Annotations[acpExecutionWorkspaceUIDAnnotation] = "uid"
	task.Annotations[acpTaskAttachmentEpochAnnotation] = "1"
	task.Annotations[acpTaskWorkspaceSettledAnnotation] = "true"
	saved := task.DeepCopy()
	after, err := repositoryMonitorReviewTaskDigest(task)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, saved, task)
	for _, edit := range []func(*corev1alpha1.Task){
		func(v *corev1alpha1.Task) { v.Labels["review"] = "two" },
		func(v *corev1alpha1.Task) { v.Annotations["policy"] = "two" },
		func(v *corev1alpha1.Task) { v.UID = "replacement" },
		func(v *corev1alpha1.Task) { v.Spec.Prompt = "changed" },
	} {
		changed := task.DeepCopy()
		edit(changed)
		digest, err := repositoryMonitorReviewTaskDigest(changed)
		require.NoError(t, err)
		require.NotEqual(t, before, digest)
	}
}

func TestRepositoryMonitorReviewDispatchReplacesStaleValidationSettings(t *testing.T) {
	ctx := t.Context()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "changed-settings")
	r.Client = withRepositoryMonitorTaskUIDs(r.Client.(client.WithWatch))
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	r.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: db, failures: 1}
	poll := func(id string) (int, error) {
		_, count, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: id}, "orka-agents", "orka")
		return count, err
	}
	count, err := poll("first")
	require.Error(t, err)
	require.Equal(t, 1, count)
	var tasks corev1alpha1.TaskList
	require.NoError(t, r.List(ctx, &tasks))
	require.Len(t, tasks.Items, 1)
	old := tasks.Items[0].DeepCopy()
	monitor.Spec.Validation.Timeout = &metav1.Duration{Duration: 7 * time.Minute}
	r.Store = db
	count, err = poll("retry")
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(old), old))
	require.True(t, repositoryMonitorReviewRetired(old.Annotations))
	require.Equal(t, string(monitor.UID), old.Labels[repositoryMonitorSupersessionPendingLabel])
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	require.NoError(t, err)
	require.NotEmpty(t, item.LastReviewID)
	require.NotEqual(t, old.Name, item.LastReviewID)
	count, err = poll("again")
	require.NoError(t, err)
	require.Zero(t, count)
}

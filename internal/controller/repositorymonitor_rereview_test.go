package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const repositoryMonitorRereviewHead = "head7"

func withRepositoryMonitorGreenCI(t *testing.T, r *RepositoryMonitorReconciler) *RepositoryMonitorReconciler {
	t.Helper()
	server := httptest.NewServer(repositoryMonitorTestWithoutHeldWorkflowRuns(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(req.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"name":"test","status":"completed","conclusion":"success"}]}`))
		case strings.HasSuffix(req.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
		default:
			t.Errorf("unexpected GitHub request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	r.GitHubAPIBaseURL = server.URL
	return r
}

func seedRepositoryMonitorStandingReview(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor, at time.Time, item store.MonitorItem) {
	t.Helper()
	ctx := context.Background()
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "published-review", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictPassed, Confidence: repositoryMonitorReviewConfidenceHigh, FindingsJSON: "[]", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{ID: "standing-publication", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 7, HeadSHA: repositoryMonitorRereviewHead, ReviewRecordID: "published-review", Phase: repositoryMonitorPublishPhaseSucceeded, CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	item.MonitorNamespace = monitor.Namespace
	item.MonitorName = monitor.Name
	item.Kind = repositoryMonitorPullRequestKind
	item.ItemKey = "7"
	item.Number = 7
	item.State = repositoryMonitorItemStateOpen
	item.HeadSHA = repositoryMonitorRereviewHead
	item.BaseBranch = "main"
	item.LastReviewedHeadSHA = repositoryMonitorRereviewHead
	if err := db.UpsertMonitorItem(ctx, &item); err != nil {
		t.Fatal(err)
	}
}

func createRepositoryMonitorRereviewTask(t *testing.T, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, name, commandID string, phase corev1alpha1.TaskPhase) *corev1alpha1.Task {
	t.Helper()
	task := repositoryMonitorReviewIngestTestTask(name, monitor.Name, 7, repositoryMonitorRereviewHead)
	task.Annotations[labels.AnnotationAgentReadOnly] = booleanTrueValue
	task.Labels = map[string]string{
		labels.LabelRepositoryMonitor: labels.SelectorValue(monitor.Name),
		labels.LabelGitHubTarget:      repositoryMonitorPullRequestKind,
		labels.LabelGitHubNumber:      "7",
		labels.LabelCreatedBy:         repositoryMonitorTaskCreatedBy,
	}
	if commandID != "" {
		task.Annotations[repositoryMonitorIssueAnnotationCommandID] = commandID
	}
	task.Status = corev1alpha1.TaskStatus{Phase: phase, Message: "PromptFailed: prompt failed"}
	if err := r.Create(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	return task
}

func startRepositoryMonitorReviewCommandAction(t *testing.T, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, commandID, taskName string) {
	t.Helper()
	if err := r.recordRepositoryMonitorWorkActionState(context.Background(), monitor, nil, &store.CommandEvent{ID: commandID, Intent: repositoryMonitorCommandIntentReview}, repositoryMonitorPullRequestKind, 7, repositoryMonitorRereviewHead, "", repositoryMonitorReviewActionKind, repositoryMonitorWorkActionStatusRunning, "review_queued", taskName, ""); err != nil {
		t.Fatal(err)
	}
}

func repositoryMonitorReviewCommandAction(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor, commandID string) *store.WorkAction {
	t.Helper()
	action, err := db.GetWorkAction(context.Background(), monitor.Namespace, store.RepositoryMonitorWorkActionID(commandID, repositoryMonitorReviewDesiredAction))
	if err != nil {
		t.Fatal(err)
	}
	return action
}

func assertRepositoryMonitorStandingReviewKept(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor) *store.MonitorItem {
	t.Helper()
	item, err := db.GetMonitorItem(context.Background(), monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	if item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.LastReviewedHeadSHA != repositoryMonitorRereviewHead || item.LastReviewID != "published-review" {
		t.Fatalf("item = verdict %q reviewed %q review %q skip %q, want the published review kept", item.LastVerdict, item.LastReviewedHeadSHA, item.LastReviewID, item.SkipReason)
	}
	return item
}

func TestRepositoryMonitorDetachedFailedRereviewSettlesCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-detached")
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-10*time.Minute), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-failed", "cmd-rereview", corev1alpha1.TaskPhaseFailed)
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-rereview", task.Name)

	ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	if err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v, want the detached re-review ingested", ingested, err)
	}
	action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-rereview")
	if action.Status != repositoryMonitorWorkActionStatusFailed || action.Error != repositoryMonitorReviewSkipReasonTaskFailed {
		t.Fatalf("work action = %s/%q, want failed with %s", action.Status, action.Error, repositoryMonitorReviewSkipReasonTaskFailed)
	}
	item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if _, err := db.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorReviewRecordID(task)); err != nil {
		t.Fatalf("failed re-review record: %v", err)
	}

	status, description, err := withRepositoryMonitorGreenCI(t, r).repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead, State: repositoryMonitorItemStateOpen}, item)
	if err != nil {
		t.Fatal(err)
	}
	if status != repositoryMonitorStatusSuccess {
		t.Fatalf("readiness status = %q (%q), want success from the published review", status, description)
	}
	if !strings.Contains(description, "Re-review failed ("+repositoryMonitorReviewSkipReasonTaskFailed+")") {
		t.Fatalf("readiness description = %q, want the failed re-review reason", description)
	}
	if len(description) > repositoryMonitorReadinessDescriptionLimit {
		t.Fatalf("readiness description has %d characters, want at most %d", len(description), repositoryMonitorReadinessDescriptionLimit)
	}

	again, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	if err != nil || again {
		t.Fatalf("second ingest = %v err=%v, want nothing left to settle", again, err)
	}
}

func TestRepositoryMonitorReviewerFailedVerdictKeepsPublishedReview(t *testing.T) {
	t.Parallel()
	for _, tracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("tracked=%v", tracked), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, fmt.Sprintf("rereview-verdict-failed-%v", tracked))
			task := repositoryMonitorReviewIngestTestTask("rereview-verdict-failed", monitor.Name, 7, repositoryMonitorRereviewHead)
			task.Annotations[repositoryMonitorIssueAnnotationCommandID] = "cmd-verdict-failed"
			if err := r.Create(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveResult(ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelope(t, 7, repositoryMonitorRereviewHead, repositoryMonitorReviewVerdictFailed)); err != nil {
				t.Fatal(err)
			}
			seeded := store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed}
			if tracked {
				seeded = store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued}
			}
			seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), seeded)
			startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-verdict-failed", task.Name)

			if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
				t.Fatalf("ingest = %v err=%v", ingested, err)
			}
			assertRepositoryMonitorStandingReviewKept(t, db, monitor)
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-verdict-failed"); action.Status != repositoryMonitorWorkActionStatusFailed || action.Error != repositoryMonitorReviewSkipReasonMalformed {
				t.Fatalf("work action = %s/%q, want failed with %s", action.Status, action.Error, repositoryMonitorReviewSkipReasonMalformed)
			}
		})
	}
}

func TestRepositoryMonitorTrackedFailedRereviewKeepsPublishedReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-tracked")
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-tracked-failed", "cmd-tracked", corev1alpha1.TaskPhaseFailed)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-10*time.Minute), store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-tracked", task.Name)

	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-tracked"); action.Status != repositoryMonitorWorkActionStatusFailed {
		t.Fatalf("work action status = %s, want failed", action.Status)
	}
}

func TestRepositoryMonitorFailedRereviewRetriesUnderBackoffWithoutDowngrade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	poll := func(r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, id string) (int, int) {
		t.Helper()
		selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: id, TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
		if err != nil {
			t.Fatal(err)
		}
		return selected, created
	}
	seedFailures := func(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor, count int, last time.Time) {
		t.Helper()
		for i := range count {
			if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "rereview-failure-" + string(rune('a'+i)), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: last.Add(time.Duration(i-count+1) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("backing off", func(t *testing.T) {
		t.Parallel()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-backoff")
		seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "missing-rereview", LastVerdict: repositoryMonitorRunPhaseQueued})
		seedFailures(t, db, monitor, 1, time.Now().Add(-10*time.Second))
		if selected, created := poll(r, monitor, "poll-backoff"); selected != 0 || created != 0 {
			t.Fatalf("selected=%d created=%d, want no review during backoff", selected, created)
		}
		item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
		if item.SkipReason != repositoryMonitorSkipReasonReviewBackoff {
			t.Fatalf("skip reason = %q, want %q", item.SkipReason, repositoryMonitorSkipReasonReviewBackoff)
		}
	})

	t.Run("backoff elapsed", func(t *testing.T) {
		t.Parallel()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-retry")
		seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
		seedFailures(t, db, monitor, 1, time.Now().Add(-2*time.Minute))
		if selected, created := poll(r, monitor, "poll-retry"); selected != 1 || created != 1 {
			t.Fatalf("selected=%d created=%d, want one retried review", selected, created)
		}
	})

	t.Run("exhausted", func(t *testing.T) {
		t.Parallel()
		r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-exhausted")
		seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-72*time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
		seedFailures(t, db, monitor, 3, time.Now().Add(-48*time.Hour))
		if selected, created := poll(r, monitor, "poll-exhausted"); selected != 0 || created != 0 {
			t.Fatalf("selected=%d created=%d, want no review after the attempts are used", selected, created)
		}
		item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
		if item.SkipReason != repositoryMonitorSkipReasonReviewed {
			t.Fatalf("skip reason = %q, want %q", item.SkipReason, repositoryMonitorSkipReasonReviewed)
		}
		if n := repositoryMonitorBackoffEvents(t, db, monitor, repositoryMonitorReviewFailedRepeatedlyEvent); n != 0 {
			t.Fatalf("%s events = %d, want none while the published review stands", repositoryMonitorReviewFailedRepeatedlyEvent, n)
		}
	})
}

func TestRepositoryMonitorRereviewFailureNoteOnFakeClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-note")
	failedAt := time.Date(2026, 12, 6, 10, 5, 0, 0, time.UTC)
	seedRepositoryMonitorStandingReview(t, db, monitor, failedAt.Add(-time.Minute), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "rereview-note-failure", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: failedAt}); err != nil {
		t.Fatal(err)
	}
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	state, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, 7, repositoryMonitorRereviewHead)
	if err != nil || state.Failures != 1 {
		t.Fatalf("failure state = %+v err=%v", state, err)
	}
	during, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, pr, item, state.NextAttemptAt.Add(-time.Second))
	if err != nil || !strings.Contains(during, "retrying after "+state.NextAttemptAt.UTC().Format("15:04 UTC")) {
		t.Fatalf("note during backoff = %q err=%v", during, err)
	}
	after, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, pr, item, state.NextAttemptAt)
	if err != nil || !strings.Contains(after, "retry is due") {
		t.Fatalf("note at the next attempt = %q err=%v", after, err)
	}
	queued := *item
	queued.LastVerdict = repositoryMonitorRunPhaseQueued
	if note, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, pr, &queued, state.NextAttemptAt); err != nil || note != "" {
		t.Fatalf("note while a retry runs = %q err=%v, want none", note, err)
	}
	if got := repositoryMonitorReadinessDescriptionWithNote(repositoryMonitorStatusSuccess, repositoryMonitorReadinessSuccess, during); got != during {
		t.Fatalf("success description = %q, want the note within the status limit", got)
	}
	olderReason := repositoryMonitorReviewSkipReasonTaskFailed
	if err := db.CreateWorkAction(ctx, &store.WorkAction{
		ID: "failed-action", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		TargetKind: repositoryMonitorPullRequestKind, TargetNumber: pr.Number, TargetSHA: pr.HeadSHA,
		DesiredAction: repositoryMonitorReviewDesiredAction, Status: repositoryMonitorWorkActionStatusFailed, Error: olderReason,
	}); err != nil {
		t.Fatal(err)
	}
	failure := &store.ReviewRecord{ID: "rereview-note-failure", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: pr.HeadSHA}
	if err := r.recordRepositoryMonitorReviewAttemptEvent(ctx, failure, repositoryMonitorReviewFailureReasonEvent, "malformed retry", map[string]any{eventReasonField: repositoryMonitorReviewSkipReasonMalformed}); err != nil {
		t.Fatal(err)
	}
	note, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, pr, item, state.NextAttemptAt.Add(-time.Second))
	if err != nil || !strings.Contains(note, repositoryMonitorReviewSkipReasonMalformed) || strings.Contains(note, olderReason) {
		t.Fatalf("note = %q err=%v, want the automatic retry's reason", note, err)
	}
}

func TestRepositoryMonitorReadinessDescriptionWithNote(t *testing.T) {
	t.Parallel()
	description := "Review passed."
	unicodeNote := strings.Repeat("界", repositoryMonitorReadinessDescriptionLimit-utf8.RuneCountInString(description)-1)
	for _, test := range []struct {
		name, status, note, want string
	}{
		{"combined fits in runes", repositoryMonitorStatusSuccess, "\n\x00" + unicodeNote, description + " " + unicodeNote},
		{"success keeps bounded note", repositoryMonitorStatusSuccess, "Review\n\x00failed " + strings.Repeat("界", 140), "Review failed " + strings.Repeat("界", 125) + "…"},
		{"failure keeps description", repositoryMonitorStatusFailure, unicodeNote + "界", description},
		{"invalid bytes are replaced", repositoryMonitorStatusSuccess, "Reason: \xff", description + " Reason: �"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := repositoryMonitorReadinessDescriptionWithNote(test.status, description, test.note); got != test.want {
				t.Fatalf("description = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRepositoryMonitorReviewCommandAttachesToRunningReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-attach")
	running := createRepositoryMonitorRereviewTask(t, r, monitor, "review-in-flight", "cmd-first", corev1alpha1.TaskPhaseRunning)
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-first", running.Name)
	command := &store.CommandEvent{ID: "cmd-attach", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 7, Intent: repositoryMonitorCommandIntentReview, HeadSHA: repositoryMonitorRereviewHead, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := db.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	run := &store.MonitorRun{ID: repositoryMonitorCommandRunIDFromCommand(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7, TargetSHA: repositoryMonitorRereviewHead, CommandEventID: command.ID, Phase: repositoryMonitorRunPhaseRunning, StartedAt: time.Now()}
	if err := db.CreateMonitorRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	pr := repositoryMonitorPullRequest{Number: 7, State: repositoryMonitorItemStateOpen, BaseBranch: "main", BaseSHA: "base", HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadSHA: repositoryMonitorRereviewHead}
	item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
	if err != nil || !handled || created != 0 {
		t.Fatalf("command run = handled %v created %d err %v, want attached without a new Task", handled, created, err)
	}
	var tasks corev1alpha1.TaskList
	if err := r.List(ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	if len(tasks.Items) != 1 {
		t.Fatalf("review Tasks = %d, want the running one only", len(tasks.Items))
	}
	action := repositoryMonitorReviewCommandAction(t, db, monitor, command.ID)
	if action.Status != repositoryMonitorWorkActionStatusRunning || action.TaskName != running.Name {
		t.Fatalf("work action = %s task %q, want running on %s", action.Status, action.TaskName, running.Name)
	}
	if n := repositoryMonitorBackoffEvents(t, db, monitor, repositoryMonitorReviewTaskAttachedEvent); n != 1 {
		t.Fatalf("%s events = %d, want 1", repositoryMonitorReviewTaskAttachedEvent, n)
	}

	running.Status.Phase = corev1alpha1.TaskPhaseFailed
	if err := r.Update(ctx, running); err != nil {
		t.Fatal(err)
	}
	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, command.ID); action.Status != repositoryMonitorWorkActionStatusFailed {
		t.Fatalf("attached work action status = %s, want failed", action.Status)
	}
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-first"); action.Status != repositoryMonitorWorkActionStatusFailed {
		t.Fatalf("first work action status = %s, want failed", action.Status)
	}
	if terminal, _, err := r.ensureNoExistingCommandRunBlocksQueue(ctx, monitor, *command, run.ID); err != nil || !terminal {
		t.Fatalf("attached command terminal = %v err=%v, want settled", terminal, err)
	}
	for _, status := range store.RepositoryMonitorWorkActionActiveStatuses() {
		active, _, err := db.ListWorkActions(ctx, store.WorkActionFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7, TargetSHA: repositoryMonitorRereviewHead, Status: status, Limit: 5})
		if err != nil || len(active) != 0 {
			t.Fatalf("%s work actions on the head = %d err=%v, want none", status, len(active), err)
		}
	}
}

func TestRepositoryMonitorFailedRetryTaskIsIngestedBeforeAnotherRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-uningested")
	monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: 30 * time.Minute}
	retry := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-retry-failed", "", corev1alpha1.TaskPhaseFailed)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: retry.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "rereview-earlier-failure", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: time.Now().Add(-10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}

	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-uningested", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 0 || created != 0 {
		t.Fatalf("selected=%d created=%d err=%v, want no new review before the failed one is ingested", selected, created, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || item.LastReviewID != retry.Name || item.LastVerdict != repositoryMonitorRunPhaseQueued {
		t.Fatalf("item = review %q verdict %q err=%v, want the failed retry still tracked", item.LastReviewID, item.LastVerdict, err)
	}
	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	state, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, 7, repositoryMonitorRereviewHead)
	if err != nil || state.Failures != 2 {
		t.Fatalf("failure state = %+v err=%v, want both failures counted", state, err)
	}
	if !state.backingOff(time.Now()) {
		t.Fatalf("failure state = %+v, want backoff after the expired review's retry failed", state)
	}
}

func TestRepositoryMonitorDetachedReviewSettlesAllActiveActionStates(t *testing.T) {
	t.Parallel()
	for _, status := range store.RepositoryMonitorWorkActionActiveStatuses() {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-active-state")
			seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
			task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-failed", "", corev1alpha1.TaskPhaseFailed)
			command := &store.CommandEvent{ID: "cmd-active", Intent: repositoryMonitorCommandIntentReview}
			if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, command, repositoryMonitorPullRequestKind, 7, repositoryMonitorRereviewHead, "", repositoryMonitorReviewActionKind, status, "review_queued", task.Name, ""); err != nil {
				t.Fatal(err)
			}
			if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
				t.Fatalf("ingest = %v err=%v, want the detached review ingested", ingested, err)
			}
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, command.ID); action.Status != repositoryMonitorWorkActionStatusFailed {
				t.Fatalf("work action status = %s, want failed", action.Status)
			}
			assertRepositoryMonitorStandingReviewKept(t, db, monitor)
		})
	}
}

func TestRepositoryMonitorDetachedReviewIngestPagesThroughRunningActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-pages")
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "gone-0", LastVerdict: repositoryMonitorRunPhaseQueued})
	total := repositoryMonitorDetachedReviewActionLookup*20 + 1
	for i := range total {
		commandID := "cmd-page-" + strconv.Itoa(i)
		if err := db.CreateWorkAction(ctx, &store.WorkAction{ID: store.RepositoryMonitorWorkActionID(commandID, repositoryMonitorReviewDesiredAction), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: commandID, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7, TargetSHA: repositoryMonitorRereviewHead, Intent: repositoryMonitorCommandIntentReview, DesiredAction: repositoryMonitorReviewDesiredAction, Status: repositoryMonitorWorkActionStatusRunning, TaskName: "gone-" + strconv.Itoa(i), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	running, _, err := db.ListWorkActions(ctx, store.WorkActionFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Status: repositoryMonitorWorkActionStatusRunning, Limit: total})
	if err != nil || len(running) != 0 {
		t.Fatalf("running actions = %d err=%v, want every action with a missing Task settled", len(running), err)
	}
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-page-0"); action.Error != repositoryMonitorReviewTaskMissingReason {
		t.Fatalf("action error = %q, want %q", action.Error, repositoryMonitorReviewTaskMissingReason)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
}

func TestRepositoryMonitorMissingReviewTaskAndItemSettlesAction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-missing-item")
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-orphaned", "missing-task")
	if handled, err := r.ingestDetachedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !handled {
		t.Fatalf("ingest = %v err=%v, want the orphaned review command settled", handled, err)
	}
	action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-orphaned")
	if action.Status != repositoryMonitorWorkActionStatusFailed || action.Error != repositoryMonitorReviewTaskMissingReason {
		t.Fatalf("work action = %s/%q, want failed with %s", action.Status, action.Error, repositoryMonitorReviewTaskMissingReason)
	}
}

func TestRepositoryMonitorReviewCommandIgnoresRunningReviewOfOtherHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, _ := repositoryMonitorBackoffInventoryHarness(t, "rereview-other-head")
	running := createRepositoryMonitorRereviewTask(t, r, monitor, "review-old-head", "", corev1alpha1.TaskPhaseRunning)
	running.Annotations[labels.AnnotationMonitorHeadSHA] = "old-head"
	if err := r.Update(ctx, running); err != nil {
		t.Fatal(err)
	}
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}
	item := &store.MonitorItem{Number: 7, HeadSHA: repositoryMonitorRereviewHead, LastReviewID: running.Name, LastVerdict: repositoryMonitorRunPhaseQueued}
	if name, err := r.repositoryMonitorInFlightReviewTask(ctx, monitor, item, pr); err != nil || name != "" {
		t.Fatalf("in-flight review = %q err=%v, want none for another head", name, err)
	}
}

func TestRepositoryMonitorCancelledRereviewRestoresPublishedReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-cancelled")
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-cancelled", "cmd-cancelled", corev1alpha1.TaskPhaseCancelled)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, &store.CommandEvent{ID: "cmd-cancelled", Intent: repositoryMonitorCommandIntentReview}, repositoryMonitorPullRequestKind, 7, repositoryMonitorRereviewHead, "", repositoryMonitorReviewActionKind, repositoryMonitorWorkActionStatusCancelled, repositoryMonitorWorkActionStatusCancelled, task.Name, repositoryMonitorIssueSkipStoppedByCommand); err != nil {
		t.Fatal(err)
	}

	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || ingested {
		t.Fatalf("ingest = %v err=%v, want the cancelled command left alone", ingested, err)
	}
	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-cancelled", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 0 || created != 0 {
		t.Fatalf("selected=%d created=%d err=%v, want no review", selected, created, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	if item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.SkipReason != repositoryMonitorSkipReasonReviewed || item.LastReviewID == task.Name {
		t.Fatalf("item = verdict %q skip %q review %q, want the published review restored", item.LastVerdict, item.SkipReason, item.LastReviewID)
	}
}

func TestRepositoryMonitorReviewTaskWithHaltedOriginalCommand(t *testing.T) {
	t.Parallel()
	for _, tracked := range []bool{true, false} {
		t.Run(fmt.Sprintf("tracked=%t", tracked), func(t *testing.T) {
			ctx := t.Context()
			db := setupControllerSQLiteStore(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("rereview-halted")
			task := repositoryMonitorReviewIngestTestTask("rereview-halted", monitor.Name, 7, repositoryMonitorRereviewHead)
			original := &store.CommandEvent{ID: "cmd-original", Intent: repositoryMonitorCommandIntentReview}
			task.Annotations[repositoryMonitorIssueAnnotationCommandID] = original.ID
			task.Status.Phase = corev1alpha1.TaskPhaseRunning
			kube := fake.NewClientBuilder().WithScheme(repositoryMonitorValidationTestScheme(t)).WithStatusSubresource(task).WithObjects(task).Build()
			reconciler := &RepositoryMonitorReconciler{Client: kube, APIReader: kube, Store: db, ResultStore: db}
			if err := reconciler.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, original, repositoryMonitorPullRequestKind, 7, repositoryMonitorRereviewHead, "", repositoryMonitorReviewActionKind, repositoryMonitorWorkActionStatusCancelled, repositoryMonitorWorkActionStatusCancelled, task.Name, repositoryMonitorIssueSkipStoppedByCommand); err != nil {
				t.Fatal(err)
			}
			item := store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued}
			pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}
			if name, err := reconciler.repositoryMonitorInFlightReviewTask(ctx, monitor, &item, pr); err != nil || name != "" {
				t.Fatalf("attach candidate = %q, err = %v, want none for halted command", name, err)
			}
			if !tracked {
				item.LastReviewID, item.LastVerdict = "published-review", repositoryMonitorReviewVerdictPassed
			}
			seedRepositoryMonitorStandingReview(t, db, monitor, time.Now(), item)
			startRepositoryMonitorReviewCommandAction(t, reconciler, monitor, "cmd-attached", task.Name)
			if err := kube.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
				t.Fatal(err)
			}
			task.Status.Phase = corev1alpha1.TaskPhaseCancelled
			if err := kube.Status().Update(ctx, task); err != nil {
				t.Fatal(err)
			}
			if ingested, _, err := reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
				t.Fatalf("ingest = %v err = %v, want the attached action settled", ingested, err)
			}
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-attached"); action.Status != repositoryMonitorWorkActionStatusCancelled {
				t.Fatalf("attached action status = %s, want cancelled", action.Status)
			}
			if _, err := db.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorReviewRecordID(task)); !errorsIsStoreNotFound(err) {
				t.Fatalf("stopped task review record lookup err = %v, want not found", err)
			}
		})
	}
}

func TestRepositoryMonitorFailedRereviewFindsPublishedReviewPastManyFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-many-failures")
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-many-failed", "", corev1alpha1.TaskPhaseFailed)
	publishedAt := time.Now().Add(-time.Hour)
	seedRepositoryMonitorStandingReview(t, db, monitor, publishedAt, store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
	for i := range 501 {
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "older-rereview-failure-" + strconv.Itoa(i), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: publishedAt.Add(time.Duration(i+1) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}

	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-many-failures", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || selected != 0 || created != 0 {
		t.Fatalf("selected=%d created=%d err=%v, want the published review kept", selected, created, err)
	}
	item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead, State: repositoryMonitorItemStateOpen}
	status, description, err := withRepositoryMonitorGreenCI(t, r).repositoryMonitorReadyOutcome(ctx, monitor, pr, item)
	if err != nil || status != repositoryMonitorStatusSuccess || !strings.Contains(description, "the earlier review stands") {
		t.Fatalf("readiness = %q %q err=%v, want success with the failed re-review note", status, description, err)
	}
}

func TestRepositoryMonitorDetachedReviewDoesNotReplaceStandingReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-detached-older")
	task := repositoryMonitorReviewIngestTestTask("rereview-detached-older", monitor.Name, 7, repositoryMonitorRereviewHead)
	task.Annotations[repositoryMonitorIssueAnnotationCommandID] = "cmd-detached-older"
	if err := r.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveResult(ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelope(t, 7, repositoryMonitorRereviewHead, repositoryMonitorReviewVerdictNeedsChanges)); err != nil {
		t.Fatal(err)
	}
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Minute), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-detached-older", task.Name)

	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-detached-older"); action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != repositoryMonitorReviewSupersededReason {
		t.Fatalf("work action = %s/%q, want blocked with %s", action.Status, action.BlockedReason, repositoryMonitorReviewSupersededReason)
	}
	if _, err := db.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorReviewRecordID(task)); !errorsIsStoreNotFound(err) {
		t.Fatalf("superseded review record lookup err=%v, want not found so it can never stand in for the published review", err)
	}
	if _, _, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-after-detached", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil {
		t.Fatal(err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
}

func TestRepositoryMonitorDetachedReviewReplaysSavedVerdict(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name       string
		recordAge  time.Duration
		ttl        time.Duration
		wantStatus string
	}{
		{name: "replace_expired", recordAge: time.Minute, ttl: time.Hour, wantStatus: repositoryMonitorWorkActionStatusSucceeded},
		{name: "keep_newer", recordAge: 3 * time.Hour, ttl: time.Hour, wantStatus: repositoryMonitorWorkActionStatusBlocked},
		{name: "reject_expired_replacement", recordAge: 90 * time.Minute, ttl: time.Hour, wantStatus: repositoryMonitorWorkActionStatusBlocked},
		{name: "keep_current", recordAge: time.Minute, ttl: 3 * time.Hour, wantStatus: repositoryMonitorWorkActionStatusBlocked},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("rereview-saved")
			monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: scenario.ttl}
			reconciler := &RepositoryMonitorReconciler{Store: db}
			task := repositoryMonitorReviewIngestTestTask("rereview-saved", monitor.Name, 7, repositoryMonitorRereviewHead)
			commandID := "cmd-rereview-saved"
			task.Annotations[repositoryMonitorIssueAnnotationCommandID] = commandID
			now := time.Now()
			seedRepositoryMonitorStandingReview(t, db, monitor, now.Add(-2*time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
			startRepositoryMonitorReviewCommandAction(t, reconciler, monitor, commandID, task.Name)
			record := &store.ReviewRecord{
				ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead,
				TaskName: task.Name, TaskNamespace: task.Namespace, Verdict: repositoryMonitorReviewVerdictNeedsChanges,
				FindingsJSON: "[]", CreatedAt: now.Add(-scenario.recordAge),
			}
			if err := db.CreateReviewRecord(ctx, record); err != nil {
				t.Fatal(err)
			}
			item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
			if ingested, err := reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !ingested {
				t.Fatalf("ingest = %v err=%v, want the saved result handled", ingested, err)
			}
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, commandID); action.Status != scenario.wantStatus {
				t.Fatalf("work action status = %s, want %s", action.Status, scenario.wantStatus)
			}
			if scenario.wantStatus == repositoryMonitorWorkActionStatusBlocked {
				accepted, err := reconciler.latestRepositoryMonitorAcceptedReview(ctx, monitor, item.Number)
				if err != nil || accepted == nil || accepted.ID != "published-review" {
					t.Fatalf("accepted review = %+v err=%v, want superseded record excluded", accepted, err)
				}
				standing := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
				if scenario.name == "keep_current" {
					if fresh, err := reconciler.repositoryMonitorReviewedHeadFresh(ctx, monitor, standing, standing.HeadSHA); err != nil || !fresh {
						t.Fatalf("fresh = %v err = %v, want the unexpired standing review to be fresh", fresh, err)
					}
					monitor.Spec.Review.StaleReviewTTL.Duration = time.Hour
				}
				if fresh, err := reconciler.repositoryMonitorReviewedHeadFresh(ctx, monitor, standing, standing.HeadSHA); err != nil || fresh {
					t.Fatalf("fresh = %v err = %v, want the expired standing review to be stale", fresh, err)
				}
				return
			}
			updated, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil {
				t.Fatal(err)
			}
			if updated.LastReviewID != record.ID || updated.LastVerdict != record.Verdict || updated.LastReviewedHeadSHA != record.HeadSHA {
				t.Fatalf("item = review %q verdict %q reviewed %q, want the saved review applied", updated.LastReviewID, updated.LastVerdict, updated.LastReviewedHeadSHA)
			}
			if fresh, err := reconciler.repositoryMonitorReviewedHeadFresh(ctx, monitor, updated, record.HeadSHA); err != nil || !fresh {
				t.Fatalf("fresh = %v err = %v, want the applied review to be fresh", fresh, err)
			}
		})
	}
}

func TestRepositoryMonitorDetachedReviewRejectsOutdatedValidationImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("rereview-validation-changed")
	monitor.Spec.Validation.Image = "validation:v2"
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Store: db, ResultStore: db}
	task := repositoryMonitorReviewIngestTestTask("rereview-validation-changed", monitor.Name, 7, repositoryMonitorRereviewHead)
	task.Annotations[labels.AnnotationRepositoryValidationImage] = "validation:v1"
	commandID := "cmd-rereview-validation-changed"
	task.Annotations[repositoryMonitorIssueAnnotationCommandID] = commandID
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Minute), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	startRepositoryMonitorReviewCommandAction(t, reconciler, monitor, commandID, task.Name)
	if err := db.SaveResult(ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelope(t, 7, repositoryMonitorRereviewHead, repositoryMonitorReviewVerdictNeedsChanges)); err != nil {
		t.Fatal(err)
	}
	item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if ingested, err := reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v, want the outdated result handled", ingested, err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if action := repositoryMonitorReviewCommandAction(t, db, monitor, commandID); action.Status != repositoryMonitorWorkActionStatusBlocked {
		t.Fatalf("work action status = %s, want blocked", action.Status)
	}
	if _, err := db.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorReviewRecordID(task)); !errorsIsStoreNotFound(err) {
		t.Fatalf("outdated review record lookup err=%v, want not found", err)
	}
}

func TestRepositoryMonitorTrackedReviewReplaysSavedVerdictAndSettlesActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-tracked-replay")
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-saved", "cmd-original", corev1alpha1.TaskPhaseSucceeded)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
	startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-original", task.Name)
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}
	attached := &store.CommandEvent{ID: "cmd-attached", Intent: repositoryMonitorCommandIntentReview}
	if err := r.recordRepositoryMonitorAttachedReviewAction(ctx, monitor, nil, attached, pr, task.Name); err != nil {
		t.Fatal(err)
	}
	record := &store.ReviewRecord{ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, TaskName: task.Name, TaskNamespace: task.Namespace, Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: "[]"}
	if err := db.CreateReviewRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if handled, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !handled {
		t.Fatalf("ingest = %v err=%v, want saved result replayed", handled, err)
	}
	for _, command := range []string{"cmd-original", attached.ID} {
		if action := repositoryMonitorReviewCommandAction(t, db, monitor, command); action.Status != repositoryMonitorWorkActionStatusSucceeded {
			t.Fatalf("action %s = %q, want succeeded", command, action.Status)
		}
	}
}

func TestRepositoryMonitorReviewIngestionRecoversMissingEvent(t *testing.T) {
	t.Parallel()
	for _, projected := range []bool{false, true} {
		t.Run(fmt.Sprintf("projected=%t", projected), func(t *testing.T) {
			ctx := t.Context()
			r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "review-ingestion-event-recovery")
			monitor.Spec.Review.Publish.Enabled = false
			task := createRepositoryMonitorRereviewTask(t, r, monitor, "event-recovery-review", "cmd-event-recovery", corev1alpha1.TaskPhaseSucceeded)
			record := &store.ReviewRecord{
				ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead,
				TaskName: task.Name, TaskNamespace: task.Namespace, Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: "[]",
			}
			if err := db.CreateReviewRecord(ctx, record); err != nil {
				t.Fatal(err)
			}
			item := &store.MonitorItem{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: record.Kind, ItemKey: "7",
				Number: record.Number, HeadSHA: record.HeadSHA, LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued,
			}
			if projected {
				item.LastReviewID, item.LastVerdict, item.LastReviewedHeadSHA = record.ID, record.Verdict, record.HeadSHA
			}
			if err := db.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			startRepositoryMonitorReviewCommandAction(t, r, monitor, "cmd-event-recovery", task.Name)
			r.Store = failingMonitorEventStore{RepositoryMonitorStore: db, failEventType: repositoryMonitorReviewIngestedEvent}
			if _, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err == nil {
				t.Fatal("ingestion succeeded with an unavailable ingestion event store")
			}
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-event-recovery"); action.Status != repositoryMonitorWorkActionStatusRunning {
				t.Fatalf("action = %q, want running until the ingestion event is durable", action.Status)
			}
			r.Store = db
			if handled, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !handled {
				t.Fatalf("replay = %v err=%v, want completed ingestion", handled, err)
			}
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-event-recovery"); action.Status != repositoryMonitorWorkActionStatusSucceeded {
				t.Fatalf("action = %q, want succeeded", action.Status)
			}
			item.LastReviewedHeadSHA, item.LastReviewID, item.LastVerdict = record.HeadSHA, "next-task", repositoryMonitorRunPhaseQueued
			standing, err := r.repositoryMonitorCurrentStandingReview(ctx, monitor, item, record.HeadSHA, time.Now())
			if err != nil || standing == nil || standing.ID != record.ID {
				t.Fatalf("standing review = %+v err=%v, want recovered review %q", standing, err, record.ID)
			}
		})
	}
}

func TestRepositoryMonitorDetachedReviewOnlyFencedByCurrentStandingReview(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name          string
		reviewAge     time.Duration
		image         string
		wantSupersede bool
	}{
		{name: "current", reviewAge: time.Minute, wantSupersede: true},
		{name: "expired", reviewAge: 2 * time.Hour},
		{name: "validation_image_changed", reviewAge: time.Minute, image: "validation:v2"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("rereview-standing")
			monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Hour}
			monitor.Spec.Validation.Image = scenario.image
			reconciler := &RepositoryMonitorReconciler{Store: db}
			seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-scenario.reviewAge), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
			item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil {
				t.Fatal(err)
			}
			task := repositoryMonitorReviewIngestTestTask("rereview-detached", monitor.Name, 7, repositoryMonitorRereviewHead)
			record := &store.ReviewRecord{HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictPassed, ValidationImage: scenario.image}
			if superseded, err := reconciler.repositoryMonitorDetachedReviewSuperseded(ctx, monitor, item, task, record); err != nil || superseded != scenario.wantSupersede {
				t.Fatalf("superseded = %v, err = %v, want %v", superseded, err, scenario.wantSupersede)
			}
		})
	}
}

func TestRepositoryMonitorDetachedReviewChecksChangedValidationSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("rereview-validation-settings")
	monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("", "3Gi", tools.RepositoryValidationTimeout)
	reconciler := &RepositoryMonitorReconciler{Store: db}
	item := &store.MonitorItem{Number: 7, HeadSHA: repositoryMonitorRereviewHead, LastReviewedHeadSHA: repositoryMonitorRereviewHead, LastReviewID: "standing"}
	standing := &store.ReviewRecord{ID: item.LastReviewID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: item.Number, HeadSHA: item.HeadSHA, Verdict: repositoryMonitorReviewVerdictNeedsHuman, ValidationImage: monitor.Spec.Validation.Image, ValidationStatus: repositoryMonitorValidationStatusEnvFailed, FindingsJSON: "[]"}
	item.LastVerdict = standing.Verdict
	if err := db.CreateReviewRecord(ctx, standing); err != nil {
		t.Fatal(err)
	}
	task := repositoryMonitorReviewIngestTestTask("replacement", monitor.Name, item.Number, item.HeadSHA)
	record := &store.ReviewRecord{Number: item.Number, HeadSHA: item.HeadSHA, Verdict: repositoryMonitorReviewVerdictPassed, ValidationImage: standing.ValidationImage, ValidationStatus: repositoryMonitorValidationStatusPassed}
	if superseded, err := reconciler.repositoryMonitorDetachedReviewSuperseded(ctx, monitor, item, task, record); err != nil || superseded {
		t.Fatalf("replacement superseded = %v err=%v, want the outdated standing review replaced", superseded, err)
	}
	record.Verdict, record.ValidationStatus = standing.Verdict, standing.ValidationStatus
	if superseded, err := reconciler.repositoryMonitorDetachedReviewSuperseded(ctx, monitor, item, task, record); err != nil || !superseded {
		t.Fatalf("outdated result superseded = %v err=%v, want the outdated detached result rejected", superseded, err)
	}
}

func TestRepositoryMonitorPreservesUpdatedPublishedVerdict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-updated-publication")
	monitor.Spec.Review.Publish.Enabled = true
	server := httptest.NewServer(repositoryMonitorTestWithoutHeldWorkflowRuns(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
			_, _ = w.Write([]byte(repositoryMonitorBackoffPullRequests))
		case req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/statuses/"+repositoryMonitorRereviewHead:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected GitHub request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	r.GitHubAPIBaseURL = server.URL
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	updated := &store.ReviewRecord{ID: "updated-review", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: "[]"}
	if err := db.CreateReviewRecord(ctx, updated); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{ID: "updated-publication", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: updated.Number, HeadSHA: updated.HeadSHA, ReviewRecordID: updated.ID, Phase: repositoryMonitorPublishPhaseSkipped, SkipReason: repositoryMonitorPublishSkipUpdatedPublishedReview}); err != nil {
		t.Fatal(err)
	}
	if selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-updated", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || selected != 0 || created != 0 {
		t.Fatalf("selected=%d created=%d err=%v, want the updated review reused", selected, created, err)
	}
	assertUpdated := func() *store.MonitorItem {
		t.Helper()
		item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
		if err != nil {
			t.Fatal(err)
		}
		if item.LastReviewID != updated.ID || item.LastVerdict != updated.Verdict {
			t.Fatalf("review=%q verdict=%q, want %q/%q", item.LastReviewID, item.LastVerdict, updated.ID, updated.Verdict)
		}
		return item
	}
	item := assertUpdated()
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "failed-review", "", corev1alpha1.TaskPhaseFailed)
	item.LastReviewID, item.LastVerdict = task.Name, repositoryMonitorRunPhaseQueued
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if handled, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !handled {
		t.Fatalf("ingest = %v err=%v, want the failed re-review handled", handled, err)
	}
	assertUpdated()
}

func TestRepositoryMonitorHeldRereviewRetryKeepsPublishedVerdict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "rereview-red-ci", repositoryMonitorBackoffPullRequests, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.RequireGreenCI = true
	})
	server := httptest.NewServer(repositoryMonitorTestWithoutHeldWorkflowRuns(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/repos/orka-agents/orka/pulls":
			_, _ = w.Write([]byte(repositoryMonitorBackoffPullRequests))
		case strings.HasSuffix(req.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"name":"test","status":"completed","conclusion":"failure"}]}`))
		case strings.HasSuffix(req.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"state":"failure","statuses":[]}`))
		default:
			t.Errorf("unexpected GitHub request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	r.GitHubAPIBaseURL = server.URL
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "missing-rereview", LastVerdict: repositoryMonitorRunPhaseQueued})
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "red-ci-rereview-failure", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: time.Now().Add(-10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}

	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-red-ci", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 0 || created != 0 {
		t.Fatalf("selected=%d created=%d err=%v, want the retry held on red CI", selected, created, err)
	}
	item := assertRepositoryMonitorStandingReviewKept(t, db, monitor)
	if item.SkipReason == "" || item.SkipReason == repositoryMonitorSkipReasonReviewed {
		t.Fatalf("skip reason = %q, want the CI hold visible", item.SkipReason)
	}
}

func TestRepositoryMonitorRefusedReviewRequestKeepsPublishedReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-refused-request")
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "rereview-in-flight", LastVerdict: repositoryMonitorRunPhaseQueued})
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "refused-rereview-failure", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	existing, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	item := *existing
	item.LastReviewID = ""
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead, State: repositoryMonitorItemStateOpen}
	if err := r.refuseRepositoryMonitorReviewRequest(ctx, monitor, &store.MonitorRun{ID: "poll-refused"}, pr, existing, &item, repositoryMonitorReviewRequestDecision{gated: true}); err != nil {
		t.Fatal(err)
	}
	assertRepositoryMonitorStandingReviewKept(t, db, monitor)
}

func TestRepositoryMonitorInFlightReviewTaskReadsPastTheCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, _ := repositoryMonitorBackoffInventoryHarness(t, "rereview-uncached")
	running := repositoryMonitorReviewIngestTestTask("review-just-created", monitor.Name, 7, repositoryMonitorRereviewHead)
	running.Annotations[labels.AnnotationAgentReadOnly] = booleanTrueValue
	running.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}
	r.APIReader = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(running).Build()
	item := &store.MonitorItem{Number: 7, HeadSHA: repositoryMonitorRereviewHead, LastReviewID: running.Name, LastVerdict: repositoryMonitorRunPhaseQueued}
	name, err := r.repositoryMonitorInFlightReviewTask(ctx, monitor, item, repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead})
	if err != nil || name != running.Name {
		t.Fatalf("in-flight review = %q err=%v, want %s from the API reader", name, err, running.Name)
	}
}

func TestRepositoryMonitorReviewCommandIgnoresIncompatibleTasks(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"repair_task", "validation_image_changed", "validation_settings_changed"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, monitor, _ := repositoryMonitorBackoffInventoryHarness(t, "rereview-incompatible-task")
			task := createRepositoryMonitorRereviewTask(t, r, monitor, "running-task", "", corev1alpha1.TaskPhaseRunning)
			switch name {
			case "repair_task":
				delete(task.Annotations, labels.AnnotationAgentReadOnly)
			case "validation_image_changed":
				task.Annotations[labels.AnnotationRepositoryValidationImage] = "validation:v1"
				monitor.Spec.Validation.Image = "validation:v2"
			case "validation_settings_changed":
				monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("", "3Gi", tools.RepositoryValidationTimeout)
				task.Annotations[labels.AnnotationRepositoryValidationImage] = monitor.Spec.Validation.Image
			}
			if err := r.Update(ctx, task); err != nil {
				t.Fatal(err)
			}
			pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}
			item := &store.MonitorItem{Number: pr.Number, HeadSHA: pr.HeadSHA}
			if selected, err := r.repositoryMonitorInFlightReviewTask(ctx, monitor, item, pr); err != nil || selected != "" {
				t.Fatalf("discovered task = %q err=%v, want no attachment", selected, err)
			}
			item.LastReviewID, item.LastVerdict = task.Name, repositoryMonitorRunPhaseQueued
			if selected, err := r.repositoryMonitorInFlightReviewTask(ctx, monitor, item, pr); err != nil || selected != "" {
				t.Fatalf("tracked task = %q err=%v, want no attachment", selected, err)
			}
		})
	}
}

func TestRepositoryMonitorExpiredStandingReviewUsesFailedReviewReadiness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "rereview-expired-readiness", repositoryMonitorBackoffPullRequests, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Hour}
	})
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-2*time.Hour), store.MonitorItem{LastReviewID: "published-review", LastVerdict: repositoryMonitorReviewVerdictPassed})
	lastFailureAt := time.Now().Add(-10 * time.Second)
	addFailure := func(index int) {
		t.Helper()
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "expired-rereview-failure-" + strconv.Itoa(index), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: lastFailureAt.Add(-time.Duration(index) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	addFailure(0)
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead, State: repositoryMonitorItemStateOpen}
	if note, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, pr, item, time.Now()); err != nil || note != "" {
		t.Fatalf("note = %q err=%v, want none once the review has expired", note, err)
	}
	status, description, err := r.repositoryMonitorReadyOutcome(ctx, monitor, pr, item)
	if err != nil || status != repositoryMonitorStatusPending || !strings.Contains(description, "retrying after") {
		t.Fatalf("readiness = %q %q err=%v, want pending with the backoff description", status, description, err)
	}
	addFailure(1)
	addFailure(2)
	status, description, err = r.repositoryMonitorReadyOutcome(ctx, monitor, pr, item)
	if err != nil || status != repositoryMonitorStatusFailure || !strings.Contains(description, "Review failed 3 times") {
		t.Fatalf("readiness = %q %q err=%v, want failure after retry exhaustion", status, description, err)
	}
}

func TestRepositoryMonitorFailedRereviewAfterStaleReviewTTLIsNotKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "rereview-ttl", repositoryMonitorBackoffPullRequests, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Hour}
	})
	task := createRepositoryMonitorRereviewTask(t, r, monitor, "rereview-ttl-failed", "", corev1alpha1.TaskPhaseFailed)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-2*time.Hour), store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})

	if ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v", ingested, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	if item.LastVerdict != repositoryMonitorReviewVerdictFailed || item.LastReviewedHeadSHA != "" {
		t.Fatalf("item = verdict %q reviewed %q, want the expired review no longer kept", item.LastVerdict, item.LastReviewedHeadSHA)
	}
	if note, err := r.repositoryMonitorRereviewFailureNote(ctx, monitor, repositoryMonitorPullRequest{Number: 7, HeadSHA: repositoryMonitorRereviewHead}, item, time.Now()); err != nil || note != "" {
		t.Fatalf("note = %q err=%v, want none once the review has expired", note, err)
	}
}

func TestRepositoryMonitorSkippedRereviewKeepsPublishedReview(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("rereview-skipped")
			reconciler := &RepositoryMonitorReconciler{Store: db}
			task := repositoryMonitorReviewIngestTestTask("skipped-task", monitor.Name, 7, repositoryMonitorRereviewHead)
			task.Annotations[repositoryMonitorIssueAnnotationCommandID] = "cmd-skipped"
			seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued})
			newer := &store.ReviewRecord{ID: "unpublished", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorReviewVerdictNeedsChanges}
			if err := db.CreateReviewRecord(ctx, newer); err != nil {
				t.Fatal(err)
			}
			startRepositoryMonitorReviewCommandAction(t, reconciler, monitor, "cmd-skipped", task.Name)
			item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil {
				t.Fatal(err)
			}
			record := &store.ReviewRecord{ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: repositoryMonitorRereviewHead, Verdict: repositoryMonitorVerdictSkipped}
			var handled bool
			if replay {
				if err := db.CreateReviewRecord(ctx, record); err != nil {
					t.Fatal(err)
				}
				handled, err = reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task)
			} else {
				handled, err = reconciler.finishRepositoryMonitorReviewIngestion(ctx, monitor, item, task, record)
			}
			if err != nil || !handled {
				t.Fatalf("ingest = %v err=%v, want skipped result handled", handled, err)
			}
			assertRepositoryMonitorStandingReviewKept(t, db, monitor)
			if action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-skipped"); action.Status != repositoryMonitorWorkActionStatusBlocked {
				t.Fatalf("work action status = %q, want blocked", action.Status)
			}
		})
	}
}

func TestRepositoryMonitorSupersededFailureDoesNotCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reconciler, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-superseded-failure")
	task := createRepositoryMonitorRereviewTask(t, reconciler, monitor, "old-review", "cmd-old-review", corev1alpha1.TaskPhaseFailed)
	seedRepositoryMonitorStandingReview(t, db, monitor, time.Now().Add(-time.Hour), store.MonitorItem{LastReviewID: "other-task", LastVerdict: repositoryMonitorRunPhaseQueued})
	startRepositoryMonitorReviewCommandAction(t, reconciler, monitor, "cmd-old-review", task.Name)
	if handled, err := reconciler.ingestDetachedRepositoryMonitorReviewTasks(ctx, monitor); err != nil || !handled {
		t.Fatalf("ingest = %v err=%v, want superseded failure handled", handled, err)
	}
	state, err := reconciler.repositoryMonitorReviewFailureStateFor(ctx, monitor, 7, repositoryMonitorRereviewHead)
	if err != nil || state.Failures != 0 {
		t.Fatalf("failure state = %+v err=%v, want superseded failure excluded", state, err)
	}
	action := repositoryMonitorReviewCommandAction(t, db, monitor, "cmd-old-review")
	if action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != repositoryMonitorReviewSupersededReason {
		t.Fatalf("action status = %q, reason = %q", action.Status, action.BlockedReason)
	}
}

func TestRepositoryMonitorReviewFailureCapCountsThroughSupersededRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "rereview-failure-cap")
	limit := repositoryMonitorReviewMaxFailedAttempts(monitor.Spec)
	seedRepositoryMonitorFailedReviews(t, db, monitor, limit+1, time.Now().Add(-time.Minute))
	superseded, err := db.GetReviewRecord(ctx, monitor.Namespace, fmt.Sprintf("failed-review-%d", limit-1))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.recordRepositoryMonitorReviewAttemptEvent(ctx, superseded, repositoryMonitorReviewSupersededEvent, "superseded", nil); err != nil {
		t.Fatal(err)
	}
	state, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, 7, repositoryMonitorRereviewHead)
	if err != nil || !state.exhausted() || state.Failures != limit {
		t.Fatalf("failure state = %+v err=%v, want %d accepted failures and an exhausted retry budget", state, err, limit)
	}
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
)

type resetAttemptsFixture struct {
	t          *testing.T
	store      *storageclient.Client
	reconciler *RepositoryMonitorReconciler
	monitor    *corev1alpha1.RepositoryMonitor
}

func newResetAttemptsFixture(t *testing.T) *resetAttemptsFixture {
	t.Helper()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("reset-attempts")
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	maxAttempts := int32(1)
	monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = &maxAttempts
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	return &resetAttemptsFixture{
		t: t, store: monitorStore, monitor: monitor,
		reconciler: &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore},
	}
}

func (f *resetAttemptsFixture) addIssue(number int64, phase, skipReason string) *store.MonitorItem {
	f.t.Helper()
	item := &store.MonitorItem{
		MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: fmt.Sprint(number), Number: number,
		State: repositoryMonitorItemStateOpen, SnapshotDigest: "sha256:test", WorkflowPhase: phase, SkipReason: skipReason,
	}
	if err := f.store.UpsertMonitorItem(f.t.Context(), item); err != nil {
		f.t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	return item
}

func (f *resetAttemptsFixture) addJob(id string, issue int64, createdAt time.Time) {
	f.t.Helper()
	done := createdAt
	job := &store.ImplementationJob{
		ID: id, MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, IssueNumber: issue,
		Phase: repositoryMonitorIssuePhaseBlocked, Error: repositoryMonitorReviewVerdictFailed, CompletedAt: &done, CreatedAt: createdAt,
	}
	if err := f.store.CreateImplementationJob(f.t.Context(), job); err != nil {
		f.t.Fatalf("CreateImplementationJob(%s) error = %v", id, err)
	}
}

func (f *resetAttemptsFixture) reset(item *store.MonitorItem, id string) {
	f.t.Helper()
	command := &store.CommandEvent{
		ID: id, CommentID: id, MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number,
		Intent: repositoryMonitorCommandIntentResetAttempts, Status: "accepted", CreatedAt: time.Now(),
	}
	if err := f.store.CreateCommandEvent(f.t.Context(), command); err != nil {
		f.t.Fatalf("CreateCommandEvent() error = %v", err)
	}
	run := &store.MonitorRun{ID: "run-" + id, MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, CommandEventID: id, TargetKind: repositoryMonitorIssueKind, TargetNumber: item.Number}
	if _, err := f.reconciler.processIssueCommandRun(f.t.Context(), f.monitor, run, item, "orka-agents", "orka"); err != nil {
		f.t.Fatalf("processIssueCommandRun() error = %v", err)
	}
}

func (f *resetAttemptsFixture) budget(issue int64) string {
	f.t.Helper()
	reason, err := f.reconciler.issueImplementationBudgetBlockReason(f.t.Context(), f.monitor, &store.MonitorItem{Number: issue}, "")
	if err != nil {
		f.t.Fatalf("issueImplementationBudgetBlockReason() error = %v", err)
	}
	return reason
}

func TestRepositoryMonitorResetAttemptsClearsOnlyThatIssueAndKeepsHistory(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	past := time.Now().Add(-time.Hour)
	target := f.addIssue(90, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addIssue(91, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addJob("impl-90-old", 90, past)
	f.addJob("impl-91-old", 91, past)
	for _, issue := range []int64{90, 91} {
		if reason := f.budget(issue); reason != repositoryMonitorImplementationAttemptBudget {
			t.Fatalf("issue %d budget before reset = %q, want exhausted", issue, reason)
		}
	}

	f.reset(target, "cmd-reset-90")

	if reason := f.budget(90); reason != "" {
		t.Fatalf("issue 90 budget after reset = %q, want admitted", reason)
	}
	if reason := f.budget(91); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("issue 91 budget after resetting 90 = %q, want still exhausted", reason)
	}
	jobs, _, err := f.store.ListImplementationJobs(t.Context(), store.ImplementationJobFilter{Namespace: defaultNS, MonitorName: f.monitor.Name, IssueNumber: 90, Limit: 10})
	if err != nil || len(jobs) != 1 || jobs[0].Phase != repositoryMonitorIssuePhaseBlocked || jobs[0].Error != repositoryMonitorReviewVerdictFailed {
		t.Fatalf("issue 90 jobs = %#v err = %v, want the earlier attempt kept untouched", jobs, err)
	}
	stored, err := f.store.GetMonitorItem(t.Context(), defaultNS, f.monitor.Name, repositoryMonitorIssueKind, "90")
	if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || stored.SkipReason != "" {
		t.Fatalf("issue 90 item = %#v err = %v, want the budget block cleared", stored, err)
	}
	action, err := f.store.GetWorkAction(t.Context(), defaultNS, store.RepositoryMonitorWorkActionID("cmd-reset-90", repositoryMonitorCommandIntentResetAttempts))
	if err != nil || action.Status != repositoryMonitorWorkActionStatusSucceeded || action.CompletedAt == nil {
		t.Fatalf("reset action = %#v err = %v, want a succeeded audit record", action, err)
	}

	f.addJob("impl-90-new", 90, time.Now().Add(time.Minute))
	if reason := f.budget(90); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("issue 90 budget after a post-reset attempt = %q, want exhausted again", reason)
	}
}

func TestRepositoryMonitorResetAttemptsIgnoresCommandsThatDidNotSucceed(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	past := time.Now().Add(-time.Hour)
	f.addJob("impl-92-old", 92, past)

	for _, status := range []string{
		repositoryMonitorWorkActionStatusQueued,
		repositoryMonitorWorkActionStatusRunning,
		repositoryMonitorWorkActionStatusFailed,
		repositoryMonitorWorkActionStatusBlocked,
		repositoryMonitorWorkActionStatusCancelled,
	} {
		now := time.Now()
		if err := f.store.CreateWorkAction(t.Context(), &store.WorkAction{
			ID: "wa-reset-" + status, MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, TargetKind: repositoryMonitorIssueKind, TargetNumber: 92,
			Intent: repositoryMonitorCommandIntentResetAttempts, DesiredAction: repositoryMonitorCommandIntentResetAttempts, Status: status, CreatedAt: now, CompletedAt: &now,
		}); err != nil {
			t.Fatalf("CreateWorkAction(%s) error = %v", status, err)
		}
	}
	if reason := f.budget(92); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget with only unsuccessful reset commands = %q, want exhausted", reason)
	}
}

func TestRepositoryMonitorResetAttemptsBlockedByStoppedIssueChangesNothing(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(93, repositoryMonitorIssuePhaseBlocked, repositoryMonitorIssueSkipStoppedByCommand)
	f.addJob("impl-93-old", 93, time.Now().Add(-time.Hour))

	f.reset(item, "cmd-reset-93")

	if reason := f.budget(93); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget after a refused reset = %q, want exhausted", reason)
	}
	action, err := f.store.GetWorkAction(t.Context(), defaultNS, store.RepositoryMonitorWorkActionID("cmd-reset-93", repositoryMonitorCommandIntentResetAttempts))
	if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked {
		t.Fatalf("reset action = %#v err = %v, want blocked", action, err)
	}
}

func TestRepositoryMonitorResetAttemptsReplayKeepsTheOriginalResetTime(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(94, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addJob("impl-94-old", 94, time.Now().Add(-time.Hour))
	f.reset(item, "cmd-reset-94")
	first, err := f.store.GetWorkAction(t.Context(), defaultNS, store.RepositoryMonitorWorkActionID("cmd-reset-94", repositoryMonitorCommandIntentResetAttempts))
	if err != nil || first.CompletedAt == nil {
		t.Fatalf("reset action = %#v err = %v", first, err)
	}

	f.addJob("impl-94-new", 94, first.CompletedAt.Add(time.Second))
	command, err := f.store.GetCommandEvent(t.Context(), defaultNS, "cmd-reset-94")
	if err != nil {
		t.Fatalf("GetCommandEvent() error = %v", err)
	}
	if err := f.reconciler.resetRepositoryMonitorIssueImplementationAttempts(t.Context(), f.monitor, nil, command, item); err != nil {
		t.Fatalf("replayed reset error = %v", err)
	}

	replayed, err := f.store.GetWorkAction(t.Context(), defaultNS, first.ID)
	if err != nil || replayed.CompletedAt == nil || !replayed.CompletedAt.Equal(*first.CompletedAt) {
		t.Fatalf("replayed reset action = %#v err = %v, want the original completion time %v", replayed, err, first.CompletedAt)
	}
	if reason := f.budget(94); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget after replay = %q, want the post-reset attempt counted", reason)
	}
}

func TestRepositoryMonitorResetAttemptsKeepsCountingAttemptsInFlightAtTheReset(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(95, repositoryMonitorIssuePhaseImplementing, "")
	f.addJob("impl-95-old", 95, time.Now().Add(-2*time.Hour))
	inFlight := &store.ImplementationJob{
		ID: "impl-95-running", MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, IssueNumber: 95,
		Phase: repositoryMonitorIssuePhaseImplementing, CreatedAt: time.Now().Add(-time.Hour),
	}
	if err := f.store.CreateImplementationJob(t.Context(), inFlight); err != nil {
		t.Fatalf("CreateImplementationJob() error = %v", err)
	}

	f.reset(item, "cmd-reset-95")

	if reason := f.budget(95); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget with an attempt in flight at the reset = %q, want it still counted", reason)
	}
	done := time.Now()
	inFlight.Phase = repositoryMonitorIssuePhaseBlocked
	inFlight.CompletedAt = &done
	inFlight.Error = repositoryMonitorReviewVerdictFailed
	if err := f.store.UpdateImplementationJob(t.Context(), inFlight); err != nil {
		t.Fatalf("UpdateImplementationJob() error = %v", err)
	}
	if reason := f.budget(95); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget once the in-flight attempt finished after the reset = %q, want it counted", reason)
	}
	f.reset(item, "cmd-reset-95-again")
	if reason := f.budget(95); reason != "" {
		t.Fatalf("budget after a second reset = %q, want the completed attempt cleared", reason)
	}
}

func TestRepositoryMonitorResetAttemptsDoesNotReplayPausedResults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind    string
		edited  bool
		running bool
	}{
		{kind: repositoryMonitorIssueActionPlan},
		{kind: repositoryMonitorIssueActionImplementation},
		{kind: repositoryMonitorIssueActionImplementation, edited: true},
		{kind: repositoryMonitorIssueActionImplementation, edited: true, running: true},
	} {
		t.Run(fmt.Sprintf("%s/edited=%t/running=%t", tc.kind, tc.edited, tc.running), func(t *testing.T) {
			t.Parallel()
			reconciler, monitor, issue := repositoryMonitorPauseTestReconciler(t, false)
			oldIssue := issue
			oldIssue.Labels = []string{"bug", "orka:pause"}
			if tc.edited {
				oldIssue.Title, oldIssue.Body = "Old title", "Old requirements"
			}
			item := repositoryMonitorItemFromIssue(monitor, oldIssue, nil)
			item.WorkflowPhase = repositoryMonitorIssuePhasePaused
			if tc.running {
				item.WorkflowPhase = repositoryMonitorIssuePhaseImplementing
			}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "existing-task", Namespace: monitor.Namespace, Annotations: map[string]string{repositoryMonitorIssueAnnotationSnapshotDigest: item.SnapshotDigest}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded}}
			item.LastActionKind, item.LastActionTaskName = tc.kind, task.Name
			if !tc.running {
				record := &store.ActionRecord{ID: repositoryMonitorIssueActionRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: item.Kind, Number: issue.Number, ActionKind: tc.kind, TaskName: task.Name, SnapshotDigest: item.SnapshotDigest, Verdict: repositoryMonitorIssueVerdictReady, PayloadJSON: "{}"}
				item.LastActionID = record.ID
				if err := reconciler.Store.CreateActionRecord(t.Context(), record); err != nil {
					t.Fatal(err)
				}
			}
			if err := reconciler.Create(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			if err := reconciler.Store.UpsertMonitorItem(t.Context(), item); err != nil {
				t.Fatal(err)
			}
			run := createResetAttemptsInventoryCommand(t, reconciler.Store, monitor, issue, repositoryMonitorCommandIntentResetAttempts)
			if _, created, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, run, "orka-agents", "orka"); err != nil || created != 0 {
				t.Fatalf("reset inventory: created=%d, err=%v", created, err)
			}
			fresh := repositoryMonitorItemFromIssue(monitor, issue, nil)
			after := getResetAttemptsInventoryItem(t, reconciler.Store, monitor, issue)
			if after.SnapshotDigest != fresh.SnapshotDigest || after.Title != fresh.Title || after.Body != fresh.Body || after.LabelsJSON != fresh.LabelsJSON {
				t.Fatal("reset did not retain the expected snapshot and live labels")
			}
			if !tc.edited || tc.running {
				if after.WorkflowPhase != item.WorkflowPhase || after.LastActionTaskName != task.Name {
					t.Fatalf("reset replayed or lost tracked work: %#v", after)
				}
			}
			if tc.edited && !tc.running && (after.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || after.LastActionID != "" || after.LastActionTaskName != "" || after.LinkedPRNumber != 0) {
				t.Fatalf("superseded work remained tracked or advanced: %#v", after)
			}
			if !tc.edited {
				assertResetAttemptsKeepsResultPaused(t, reconciler, monitor, issue, after.LastActionID)
			}
			var tasks corev1alpha1.TaskList
			if err := reconciler.List(t.Context(), &tasks); err != nil || len(tasks.Items) != 1 {
				t.Fatalf("reset should leave only the existing task: count=%d, err=%v", len(tasks.Items), err)
			}
		})
	}
}

func assertResetAttemptsKeepsResultPaused(t *testing.T, reconciler *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, issue repositoryMonitorIssue, actionID string) {
	t.Helper()
	if ingested, err := reconciler.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), monitor); err != nil || ingested {
		t.Fatalf("next completion pass: ingested=%v, err=%v", ingested, err)
	}
	inventory := &store.MonitorRun{ID: "next-inventory", TargetKind: repositoryMonitorIssueKind, TargetNumber: issue.Number}
	if _, created, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, inventory, "orka-agents", "orka"); err != nil || created != 0 {
		t.Fatalf("next inventory: created=%d, err=%v", created, err)
	}
	retained := getResetAttemptsInventoryItem(t, reconciler.Store, monitor, issue)
	if retained.WorkflowPhase != repositoryMonitorIssuePhasePaused || retained.LastActionID != actionID || retained.LinkedPRNumber != 0 {
		t.Fatalf("next reconciliation replayed the paused result: %#v", retained)
	}
}

func TestRepositoryMonitorResetSupersedesEditedImplementationPlan(t *testing.T) {
	t.Parallel()
	reconciler, monitor, issue := repositoryMonitorPauseTestReconciler(t, false)
	implement := createResetAttemptsInventoryCommand(t, reconciler.Store, monitor, issue, repositoryMonitorCommandIntentImplement)
	oldIssue := issue
	oldIssue.Body = "Old requirements"
	item := repositoryMonitorItemFromIssue(monitor, oldIssue, nil)
	item.WorkflowPhase = repositoryMonitorIssuePhasePlanning
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "implementation-planner", Namespace: monitor.Namespace, Annotations: map[string]string{
		repositoryMonitorIssueAnnotationSnapshotDigest: item.SnapshotDigest,
		repositoryMonitorIssueAnnotationActionKind:     repositoryMonitorIssueActionPlan,
		repositoryMonitorIssueAnnotationCommandID:      implement.CommandEventID,
	}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
	item.LastActionKind, item.LastActionTaskName = repositoryMonitorIssueActionPlan, task.Name
	if err := reconciler.Create(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Store.UpsertMonitorItem(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	reset := createResetAttemptsInventoryCommand(t, reconciler.Store, monitor, issue, repositoryMonitorCommandIntentResetAttempts)
	state := reconciler.Store
	reconciler.Store = resetAttemptsWriteFailureStore{RepositoryMonitorStore: state, failItemPhase: repositoryMonitorIssuePhasePlanning}
	if _, _, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, reset, "orka-agents", "orka"); err == nil || !strings.Contains(err.Error(), "injected reset write error") {
		t.Fatalf("reset with failed snapshot write: %v", err)
	}
	if resetAt, err := reconciler.implementationAttemptsResetAt(t.Context(), monitor, issue.Number); err != nil || !resetAt.IsZero() {
		t.Fatalf("reset became effective before the refreshed snapshot was saved: resetAt=%v, err=%v", resetAt, err)
	}
	reconciler.Store = state
	if _, created, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, reset, "orka-agents", "orka"); err != nil || created != 0 {
		t.Fatalf("reset inventory: created=%d, err=%v", created, err)
	}
	inventory := &store.MonitorRun{ID: "next-inventory", TargetKind: reset.TargetKind, TargetNumber: reset.TargetNumber}
	if _, _, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, inventory, "orka-agents", "orka"); err != nil {
		t.Fatal(err)
	}
	after := getResetAttemptsInventoryItem(t, reconciler.Store, monitor, issue)
	if after.SnapshotDigest != repositoryMonitorItemFromIssue(monitor, issue, nil).SnapshotDigest || after.Body != issue.Body || after.WorkflowPhase != item.WorkflowPhase || after.LastActionTaskName != task.Name {
		t.Fatal("reset did not refresh the requirements while retaining the planner")
	}
	record := &store.ActionRecord{ID: repositoryMonitorIssueActionRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: item.Kind, Number: item.Number, ActionKind: item.LastActionKind, TaskName: task.Name, SnapshotDigest: item.SnapshotDigest, CommandEventID: implement.CommandEventID, Verdict: repositoryMonitorIssueVerdictReady, PayloadJSON: "{}"}
	if err := reconciler.Store.CreateActionRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if handled, err := reconciler.ingestCompletedRepositoryMonitorIssueTask(t.Context(), monitor, after, task); err != nil || !handled {
		t.Fatalf("ingest superseded planner: handled=%v, err=%v", handled, err)
	}
	after = getResetAttemptsInventoryItem(t, reconciler.Store, monitor, issue)
	if after.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || after.LastActionTaskName != "" {
		t.Fatalf("superseded planner advanced the workflow: phase=%q, task=%q", after.WorkflowPhase, after.LastActionTaskName)
	}
	var tasks corev1alpha1.TaskList
	if err := reconciler.List(t.Context(), &tasks); err != nil || len(tasks.Items) != 1 {
		t.Fatalf("superseded planner queued work: count=%d, err=%v", len(tasks.Items), err)
	}
}

func createResetAttemptsInventoryCommand(t *testing.T, state store.RepositoryMonitorStore, monitor *corev1alpha1.RepositoryMonitor, issue repositoryMonitorIssue, intent string) *store.MonitorRun {
	t.Helper()
	commandID := "command-" + intent
	command := &store.CommandEvent{ID: commandID, CommentID: commandID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: issue.Number, Intent: intent, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := state.CreateCommandEvent(t.Context(), command); err != nil {
		t.Fatal(err)
	}
	return &store.MonitorRun{ID: repositoryMonitorCommandRunIDFromCommand(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: command.Kind, TargetNumber: issue.Number}
}

func getResetAttemptsInventoryItem(t *testing.T, state store.RepositoryMonitorStore, monitor *corev1alpha1.RepositoryMonitor, issue repositoryMonitorIssue) *store.MonitorItem {
	t.Helper()
	item, err := state.GetMonitorItem(t.Context(), monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, fmt.Sprint(issue.Number))
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func TestRepositoryMonitorResetAttemptsRecoversAcrossStorageWrites(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"marker", "item", "none"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			reconciler, monitor, issue := repositoryMonitorPauseTestReconciler(t, false)
			state := reconciler.Store
			monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = new(int32(1))
			item := repositoryMonitorItemFromIssue(monitor, issue, nil)
			item.WorkflowPhase, item.SkipReason = repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget
			item.StatusCommentID = "4201"
			if err := state.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			past := time.Now().Add(-time.Hour)
			job := &store.ImplementationJob{ID: "old-attempt", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, IssueNumber: issue.Number, Phase: repositoryMonitorIssuePhaseBlocked, CreatedAt: past, CompletedAt: &past}
			if err := state.CreateImplementationJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			run := createResetAttemptsInventoryCommand(t, state, monitor, issue, repositoryMonitorCommandIntentResetAttempts)
			if err := state.CreateMonitorRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			failureStore := resetAttemptsWriteFailureStore{RepositoryMonitorStore: state, failMarker: failure == "marker"}
			if failure == "item" {
				failureStore.failItemPhase = repositoryMonitorIssuePhaseDiscovered
			}
			reconciler.Store = failureStore
			completed, _, err := reconciler.executeClaimedMonitorRun(ctx, monitor, *run, "orka-agents", "orka")
			if err != nil || completed == nil {
				t.Fatalf("reset run = %#v, err=%v", completed, err)
			}
			if failure != "none" {
				if completed.Phase != repositoryMonitorRunPhaseFailed || !strings.Contains(completed.Error, "injected reset write error") {
					t.Fatalf("reset run = %#v, want a failed run", completed)
				}
				if stored := getResetAttemptsInventoryItem(t, state, monitor, issue); stored.SkipReason != repositoryMonitorImplementationAttemptBudget {
					t.Fatalf("failed write cleared the block: %#v", stored)
				}
			} else if completed.Phase != repositoryMonitorRunPhaseSucceeded {
				t.Fatalf("reset run = %#v, want a successful run", completed)
			}
			mutationID := "ghmut-" + repositoryMonitorShortHash("implementation-budget-reset-"+run.CommandEventID+"|"+repositoryMonitorIssueStatusUpdateOperation)
			if failure != "none" {
				if _, err := state.GetGitHubMutationRecord(ctx, monitor.Namespace, mutationID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("status updated before block clearance was saved: %v", err)
				}
			}
			if _, err := reconciler.enqueueAcceptedRepositoryMonitorCommands(ctx, monitor); err != nil {
				t.Fatal(err)
			}
			reconciler.Store = state
			inventory := &store.MonitorRun{ID: "next-inventory", TargetKind: run.TargetKind, TargetNumber: run.TargetNumber}
			if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, inventory, "orka-agents", "orka"); err != nil {
				t.Fatal(err)
			}
			stored := getResetAttemptsInventoryItem(t, state, monitor, issue)
			count, err := reconciler.countIssueImplementationAttempts(ctx, monitor, issue.Number)
			if err != nil || (failure == "marker" && (count != 1 || stored.SkipReason != repositoryMonitorImplementationAttemptBudget)) || (failure != "marker" && (count != 0 || stored.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || stored.SkipReason != "")) {
				t.Fatalf("inventory recovery: issue=%#v, attempts=%d, err=%v", stored, count, err)
			}
			mutation, err := state.GetGitHubMutationRecord(ctx, monitor.Namespace, mutationID)
			if failure == "marker" {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("failed reset unexpectedly updated the status: mutation=%#v, err=%v", mutation, err)
				}
			} else if err != nil || mutation.Status != repositoryMonitorRunPhaseSucceeded {
				t.Fatalf("reset did not refresh the existing status: mutation=%#v, err=%v", mutation, err)
			}
		})
	}
}

type resetAttemptsWriteFailureStore struct {
	store.RepositoryMonitorStore
	failMarker    bool
	failItemPhase string
}

func (state resetAttemptsWriteFailureStore) CreateWorkAction(ctx context.Context, action *store.WorkAction) error {
	if state.failMarker && repositoryMonitorAttemptResetRecorded(action, action.TargetNumber) {
		return errors.New("injected reset write error")
	}
	return state.RepositoryMonitorStore.CreateWorkAction(ctx, action)
}

func (state resetAttemptsWriteFailureStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if item.WorkflowPhase == state.failItemPhase {
		return errors.New("injected reset write error")
	}
	return state.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func TestRepositoryMonitorRetriesEditedIssueAfterPrepublicationRejection(t *testing.T) {
	t.Parallel()
	reconciler, monitor, issue := repositoryMonitorPauseTestReconciler(t, false)
	configureRepositoryMonitorTestWriteCredentials(monitor)
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = new(false)
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	item := repositoryMonitorItemFromIssue(monitor, issue, nil)
	item.SnapshotDigest = "sha256:old"
	item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
	item.SkipReason = repositoryMonitorImplementationRejectedBeforePublication
	item.LastActionKind, item.LastActionTaskName = repositoryMonitorIssueActionImplementation, "old-implementation"
	if err := reconciler.Store.UpsertMonitorItem(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	inventory := &store.MonitorRun{ID: "observe-edit", TargetKind: item.Kind, TargetNumber: item.Number}
	if _, _, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, inventory, "orka-agents", "orka"); err != nil {
		t.Fatal(err)
	}
	updated := getResetAttemptsInventoryItem(t, reconciler.Store, monitor, issue)
	if updated.SnapshotDigest == item.SnapshotDigest || updated.LastActionTaskName != "" {
		t.Fatalf("inventory did not replace the snapshot and discard old task tracking: %#v", updated)
	}
	run := createResetAttemptsInventoryCommand(t, reconciler.Store, monitor, issue, repositoryMonitorCommandIntentImplement)
	if _, created, _, err := reconciler.processIssueInventoryRun(t.Context(), monitor, run, "orka-agents", "orka"); err != nil || created != 1 {
		t.Fatalf("implement after edit: created=%d, err=%v", created, err)
	}
}

func TestRepositoryMonitorResetAttemptsRecoversWhenTheActionWasNotRecorded(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(98, repositoryMonitorIssuePhaseDiscovered, "")
	f.addJob("impl-98-old", 98, time.Now().Add(-time.Hour))
	if reason := f.budget(98); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget before reset = %q, want exhausted", reason)
	}

	f.reset(item, "cmd-reset-98")

	if reason := f.budget(98); reason != "" {
		t.Fatalf("budget after the retried reset = %q, want admitted", reason)
	}
}

func TestRepositoryMonitorResetAttemptsLeavesTheItemAloneWhenTheActionIsTerminal(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(99, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addJob("impl-99-old", 99, time.Now().Add(-time.Hour))
	now := time.Now()
	if err := f.store.CreateWorkAction(t.Context(), &store.WorkAction{
		ID: store.RepositoryMonitorWorkActionID("cmd-reset-99", repositoryMonitorCommandIntentResetAttempts), MonitorNamespace: defaultNS, MonitorName: f.monitor.Name,
		CommandEventID: "cmd-reset-99", TargetKind: repositoryMonitorIssueKind, TargetNumber: 99, Intent: repositoryMonitorCommandIntentResetAttempts,
		DesiredAction: repositoryMonitorCommandIntentResetAttempts, Status: repositoryMonitorWorkActionStatusCancelled, CreatedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatalf("CreateWorkAction() error = %v", err)
	}

	f.reset(item, "cmd-reset-99")

	stored, err := f.store.GetMonitorItem(t.Context(), defaultNS, f.monitor.Name, repositoryMonitorIssueKind, "99")
	if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || stored.SkipReason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("item = %#v err = %v, want the budget block kept", stored, err)
	}
	if reason := f.budget(99); reason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("budget after a cancelled reset = %q, want exhausted", reason)
	}
}

func TestRepositoryMonitorResetAttemptsRecordedRequiresAnExactSucceededAction(t *testing.T) {
	t.Parallel()
	now := time.Now()
	valid := func() *store.WorkAction {
		return &store.WorkAction{
			Intent: repositoryMonitorCommandIntentResetAttempts, DesiredAction: repositoryMonitorCommandIntentResetAttempts,
			Status: repositoryMonitorWorkActionStatusSucceeded, TargetKind: repositoryMonitorIssueKind, TargetNumber: 7, CompletedAt: &now,
		}
	}
	if !repositoryMonitorAttemptResetRecorded(valid(), 7) {
		t.Fatal("a succeeded reset action for the issue must be recognised")
	}
	for name, mutate := range map[string]func(*store.WorkAction){
		"other intent":  func(a *store.WorkAction) { a.Intent = repositoryMonitorCommandIntentImplement },
		"other desired": func(a *store.WorkAction) { a.DesiredAction = repositoryMonitorCommandIntentImplement },
		"queued":        func(a *store.WorkAction) { a.Status = repositoryMonitorWorkActionStatusQueued },
		"failed":        func(a *store.WorkAction) { a.Status = repositoryMonitorWorkActionStatusFailed },
		"pull request":  func(a *store.WorkAction) { a.TargetKind = repositoryMonitorPullRequestKind },
		"other issue":   func(a *store.WorkAction) { a.TargetNumber = 8 },
		"not completed": func(a *store.WorkAction) { a.CompletedAt = nil },
	} {
		action := valid()
		mutate(action)
		if repositoryMonitorAttemptResetRecorded(action, 7) {
			t.Errorf("%s action must not act as a reset", name)
		}
	}
	if repositoryMonitorAttemptResetRecorded(nil, 7) {
		t.Error("nil action must not act as a reset")
	}
}

func TestRepositoryMonitorResetAttemptsSucceedsForAStaleCommandSnapshotWithoutQueueingWork(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(96, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addJob("impl-96-old", 96, time.Now().Add(-time.Hour))
	command := &store.CommandEvent{
		ID: "cmd-reset-96", MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, Number: 96,
		Intent: repositoryMonitorCommandIntentResetAttempts, IssueSnapshotDigest: "sha256:older", Status: "accepted", CreatedAt: time.Now(),
	}
	if err := f.store.CreateCommandEvent(t.Context(), command); err != nil {
		t.Fatalf("CreateCommandEvent() error = %v", err)
	}
	run := &store.MonitorRun{ID: "run-reset-96", MonitorNamespace: defaultNS, MonitorName: f.monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 96}
	if created, err := f.reconciler.processIssueCommandRun(t.Context(), f.monitor, run, item, "orka-agents", "orka"); err != nil || created != 0 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want no task", created, err)
	}
	if reason := f.budget(96); reason != "" {
		t.Fatalf("budget after a stale-snapshot reset = %q, want admitted", reason)
	}
	var tasks corev1alpha1.TaskList
	if err := f.reconciler.List(t.Context(), &tasks); err != nil || len(tasks.Items) != 0 {
		t.Fatalf("tasks = %d err = %v, want none queued by a reset", len(tasks.Items), err)
	}
}

func TestValidateRepositoryMonitorCommentTriggersRejectsResetAttempts(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{ForgeCredentialRef: &corev1.LocalObjectReference{Name: "forge"}}
	spec.Triggers.GitHub.Comments = corev1alpha1.RepositoryMonitorGitHubCommentTriggers{
		Enabled: true, Prefix: "/orka",
		Commands: []corev1alpha1.RepositoryMonitorGitHubCommentCommand{{Name: "reset", Intent: repositoryMonitorCommandIntentResetAttempts}},
	}
	if err := ValidateRepositoryMonitorCommentTriggers(spec); err == nil {
		t.Fatal("reset_attempts must not be configurable as a GitHub comment command")
	}
}

func TestRepositoryMonitorResetAttemptsReplayDoesNotClearANewBudgetBlock(t *testing.T) {
	t.Parallel()
	f := newResetAttemptsFixture(t)
	item := f.addIssue(100, repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget)
	f.addJob("impl-100-old", 100, time.Now().Add(-time.Hour))
	f.reset(item, "cmd-reset-100")
	f.addJob("impl-100-new", 100, time.Now().Add(time.Minute))
	blocked, err := f.store.GetMonitorItem(t.Context(), defaultNS, f.monitor.Name, repositoryMonitorIssueKind, "100")
	if err != nil {
		t.Fatalf("GetMonitorItem() error = %v", err)
	}
	blocked.WorkflowPhase, blocked.SkipReason = repositoryMonitorIssuePhaseBlocked, repositoryMonitorImplementationAttemptBudget
	if err := f.store.UpsertMonitorItem(t.Context(), blocked); err != nil {
		t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	command, err := f.store.GetCommandEvent(t.Context(), defaultNS, "cmd-reset-100")
	if err != nil {
		t.Fatalf("GetCommandEvent() error = %v", err)
	}

	if err := f.reconciler.resetRepositoryMonitorIssueImplementationAttempts(t.Context(), f.monitor, nil, command, blocked); err != nil {
		t.Fatalf("replayed reset error = %v", err)
	}

	after, err := f.store.GetMonitorItem(t.Context(), defaultNS, f.monitor.Name, repositoryMonitorIssueKind, "100")
	if err != nil || after.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || after.SkipReason != repositoryMonitorImplementationAttemptBudget {
		t.Fatalf("item after replay = %#v err = %v, want the new budget block kept", after, err)
	}
}

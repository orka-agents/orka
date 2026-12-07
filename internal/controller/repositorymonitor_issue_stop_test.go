package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorIssueStopCancelsWorkOnTargetsInventorySkips(t *testing.T) {
	cases := []struct {
		name  string
		issue string
	}{
		{name: "closed issue", issue: `{"number":77,"title":"Done","state":"closed","labels":[]}`},
		{name: "excluded issue", issue: `{"number":77,"title":"Parked","state":"open","labels":[{"name":"wontfix"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme() error = %v", err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatalf("corev1 AddToScheme() error = %v", err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.issue))
			}))
			t.Cleanup(server.Close)
			monitor, secret := repositoryMonitorInventoryTestObjects("issue-stop")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Targets.Issues.ExcludeLabels = []string{"wontfix"}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "active-implementation", Namespace: defaultNS, Labels: map[string]string{
				labels.LabelRepositoryMonitor: labels.SelectorValue(monitor.Name),
				labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorIssueKind),
				labels.LabelGitHubNumber:      labels.SelectorValue("77"),
			}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(append(repositoryMonitorControllerObjects(monitor, secret), task)...).Build()
			reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}
			if err := monitorStore.UpsertMonitorItem(ctx, &store.MonitorItem{MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "77", Number: 77, State: repositoryMonitorItemStateOpen, WorkflowPhase: repositoryMonitorIssuePhaseImplementationQueued}); err != nil {
				t.Fatalf("UpsertMonitorItem() error = %v", err)
			}
			activeActionID := "wa-active-implementation"
			if err := monitorStore.CreateWorkAction(ctx, &store.WorkAction{ID: activeActionID, MonitorNamespace: defaultNS, MonitorName: monitor.Name, TargetKind: repositoryMonitorIssueKind, TargetNumber: 77,
				DesiredAction: repositoryMonitorIssueActionImplementation, DedupeKey: "active-implementation", Status: repositoryMonitorWorkActionStatusRunning, CreatedAt: time.Now()}); err != nil {
				t.Fatalf("CreateWorkAction() error = %v", err)
			}
			command := &store.CommandEvent{ID: "cmd-stop-issue", MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 77, Intent: repositoryMonitorCommandIntentStop, Status: "accepted", CreatedAt: time.Now()}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				t.Fatalf("CreateCommandEvent() error = %v", err)
			}
			run := &store.MonitorRun{ID: "run-stop-issue", MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 77}
			if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, run, "orka-agents", "orka"); err != nil {
				t.Fatalf("processIssueInventoryRun() error = %v", err)
			}

			var currentTask corev1alpha1.Task
			if err := cl.Get(ctx, types.NamespacedName{Namespace: defaultNS, Name: task.Name}, &currentTask); err != nil {
				t.Fatalf("Get task error = %v", err)
			}
			if currentTask.Status.Phase != corev1alpha1.TaskPhaseCancelled {
				t.Fatalf("task phase = %q, want the stop to cancel it", currentTask.Status.Phase)
			}
			active, err := monitorStore.GetWorkAction(ctx, defaultNS, activeActionID)
			if err != nil || store.IsRepositoryMonitorWorkActionActive(active.Status) {
				t.Fatalf("active action = %#v err = %v, want it cancelled", active, err)
			}
			stop, err := monitorStore.GetWorkAction(ctx, defaultNS, store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorCommandIntentStop))
			if err != nil || stop.Status != repositoryMonitorWorkActionStatusSucceeded {
				t.Fatalf("stop action = %#v err = %v, want succeeded", stop, err)
			}
			item, err := monitorStore.GetMonitorItem(ctx, defaultNS, monitor.Name, repositoryMonitorIssueKind, "77")
			if err != nil || item.SkipReason != repositoryMonitorIssueSkipStoppedByCommand {
				t.Fatalf("item = %#v err = %v, want it stopped by the command", item, err)
			}
		})
	}
}

func TestRepositoryMonitorIssueStopBeforeFirstInventoryBlocksLaterWork(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	openIssue := `{"number":78,"title":"New","state":"open","labels":[]}`
	cases := []struct {
		name        string
		issueAtStop string
	}{
		{name: "open issue", issueAtStop: openIssue},
		{name: "closed issue later reopened", issueAtStop: `{"number":78,"title":"New","state":"closed","labels":[]}`},
		{name: "excluded issue later unlabelled", issueAtStop: `{"number":78,"title":"New","state":"open","labels":[{"name":"wontfix"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue := tc.issueAtStop
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/issues") {
					if strings.Contains(issue, `"state":"open"`) {
						_, _ = w.Write([]byte("[" + issue + "]"))
						return
					}
					_, _ = w.Write([]byte("[]"))
					return
				}
				_, _ = w.Write([]byte(issue))
			}))
			t.Cleanup(server.Close)
			monitorStore := setupControllerSQLiteStore(t)
			monitor, secret := repositoryMonitorInventoryTestObjects("issue-stop-first")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Targets.Issues.ExcludeLabels = []string{"wontfix"}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}
			runCommand := func(id, intent string) {
				t.Helper()
				command := &store.CommandEvent{ID: id, MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 78, CommentID: id, Command: intent, Intent: intent, Status: "accepted", CreatedAt: time.Now()}
				if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
					t.Fatalf("CreateCommandEvent() error = %v", err)
				}
				run := &store.MonitorRun{ID: "run-" + id, MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 78}
				if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, run, "orka-agents", "orka"); err != nil {
					t.Fatalf("processIssueInventoryRun(%s) error = %v", intent, err)
				}
			}

			runCommand("cmd-stop-first", repositoryMonitorCommandIntentStop)
			item, err := monitorStore.GetMonitorItem(ctx, defaultNS, monitor.Name, repositoryMonitorIssueKind, "78")
			if err != nil || item.SkipReason != repositoryMonitorIssueSkipStoppedByCommand {
				t.Fatalf("item = %#v err = %v, want the stop persisted before any work", item, err)
			}
			scheduled := &store.MonitorRun{ID: "run-scheduled", MonitorNamespace: defaultNS, MonitorName: monitor.Name}
			if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, scheduled, "orka-agents", "orka"); err != nil {
				t.Fatalf("scheduled processIssueInventoryRun() error = %v", err)
			}

			issue = openIssue
			runCommand("cmd-plan-after-stop", repositoryMonitorCommandIntentPlan)
			plan, err := monitorStore.GetWorkAction(ctx, defaultNS, store.RepositoryMonitorWorkActionID("cmd-plan-after-stop", repositoryMonitorCommandActionKind(repositoryMonitorCommandIntentPlan)))
			if err != nil || plan.Status != repositoryMonitorWorkActionStatusBlocked || plan.BlockedReason != repositoryMonitorIssueSkipStoppedByCommand {
				t.Fatalf("plan action = %#v err = %v, want it blocked until a resume", plan, err)
			}
		})
	}
}

type failMonitorItemUpsertStore struct {
	store.RepositoryMonitorStore
}

func (failMonitorItemUpsertStore) UpsertMonitorItem(context.Context, *store.MonitorItem) error {
	return errors.New("database is locked")
}

func TestRepositoryMonitorIssueStopIsNotRecordedBeforeTheItemIsStopped(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("issue-stop-order")
	monitor.Spec.Targets.Issues.Enabled = true
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: failMonitorItemUpsertStore{RepositoryMonitorStore: monitorStore}}
	if err := monitorStore.UpsertMonitorItem(ctx, &store.MonitorItem{MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "79", Number: 79, State: repositoryMonitorItemStateOpen}); err != nil {
		t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	command := &store.CommandEvent{ID: "cmd-stop-order", MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 79, Intent: repositoryMonitorCommandIntentStop, Status: "accepted", CreatedAt: time.Now()}
	if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
		t.Fatalf("CreateCommandEvent() error = %v", err)
	}
	run := &store.MonitorRun{ID: "run-stop-order", MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 79}
	if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, run, "orka-agents", "orka"); err == nil {
		t.Fatal("processIssueInventoryRun() error = nil, want the failed item write reported")
	}
	stop, err := monitorStore.GetWorkAction(ctx, defaultNS, store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorCommandIntentStop))
	if err == nil && stop.Status == repositoryMonitorWorkActionStatusSucceeded {
		t.Fatalf("stop action = %#v, want it not recorded as succeeded while the issue is not stopped", stop)
	}
}

func TestRepositoryMonitorIssueStopKeepsStickyBlockReasons(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	var excluded, closed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		labels := `[]`
		if excluded.Load() {
			labels = `[{"name":"wontfix"}]`
		}
		issue := `{"number":90,"title":"Sticky","state":"open","labels":` + labels + `}`
		if strings.HasSuffix(r.URL.Path, "/issues") {
			if closed.Load() {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_, _ = w.Write([]byte("[" + issue + "]"))
			return
		}
		_, _ = w.Write([]byte(issue))
	}))
	t.Cleanup(server.Close)
	monitorStore := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("issue-sticky-block")
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.ExcludeLabels = []string{"wontfix"}
	monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}
	scheduled := func(id string) {
		t.Helper()
		if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, &store.MonitorRun{ID: id, MonitorNamespace: defaultNS, MonitorName: monitor.Name}, "orka-agents", "orka"); err != nil {
			t.Fatalf("scheduled inventory %s error = %v", id, err)
		}
	}
	scheduled("run-scheduled")
	item, err := monitorStore.GetMonitorItem(ctx, defaultNS, monitor.Name, repositoryMonitorIssueKind, "90")
	if err != nil {
		t.Fatalf("GetMonitorItem() error = %v", err)
	}
	item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
	item.SkipReason = repositoryMonitorReviewVerdictSecuritySensitive
	item.LastVerdict = repositoryMonitorReviewVerdictSecuritySensitive
	if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	runCommand := func(id, intent, snapshotDigest string) {
		t.Helper()
		command := &store.CommandEvent{ID: id, MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 90, CommentID: id, Command: intent, Intent: intent, IssueSnapshotDigest: snapshotDigest, Status: "accepted", CreatedAt: time.Now()}
		if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
			t.Fatalf("CreateCommandEvent() error = %v", err)
		}
		run := &store.MonitorRun{ID: "run-" + id, MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 90}
		if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, run, "orka-agents", "orka"); err != nil {
			t.Fatalf("processIssueInventoryRun(%s) error = %v", intent, err)
		}
	}
	runCommand("cmd-sticky-stop", repositoryMonitorCommandIntentStop, "")
	excluded.Store(true)
	scheduled("run-labelled")
	excluded.Store(false)
	scheduled("run-unlabelled")
	closed.Store(true)
	scheduled("run-closed")
	scheduled("run-still-closed")
	closed.Store(false)
	scheduled("run-reopened")
	runCommand("cmd-sticky-resume", repositoryMonitorCommandIntentResume, "")
	runCommand("cmd-sticky-stale-plan", repositoryMonitorCommandIntentPlan, "sha256:edited-since")
	runCommand("cmd-sticky-plan", repositoryMonitorCommandIntentPlan, "")
	stored, err := monitorStore.GetMonitorItem(ctx, defaultNS, monitor.Name, repositoryMonitorIssueKind, "90")
	if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || stored.SkipReason != repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("item = %#v err = %v, want the sticky block kept through stop and resume", stored, err)
	}
	var tasks corev1alpha1.TaskList
	if err := cl.List(ctx, &tasks); err != nil || len(tasks.Items) != 0 {
		t.Fatalf("tasks = %d err = %v, want no task while the issue stays blocked", len(tasks.Items), err)
	}
	events, _, err := monitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: defaultNS, MonitorName: monitor.Name, Limit: 200})
	if err != nil {
		t.Fatalf("ListMonitorEvents() error = %v", err)
	}
	retired := 0
	for _, event := range events {
		if event.EventType == "item_retired" {
			retired++
		}
	}
	if retired != 1 {
		t.Fatalf("item_retired events = %d, want one while the issue stays closed", retired)
	}
}

func TestRepositoryMonitorIssueCommandDoesNotReplaceAnActiveTaskInTheSamePhase(t *testing.T) {
	for _, intent := range []string{repositoryMonitorCommandIntentPlan, repositoryMonitorCommandIntentImplement} {
		t.Run(intent, func(t *testing.T) {
			ctx := context.Background()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatalf("AddToScheme() error = %v", err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatalf("corev1 AddToScheme() error = %v", err)
			}
			monitor, secret := repositoryMonitorInventoryTestObjects("issue-active-plan")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore}
			item := &store.MonitorItem{MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "81", Number: 81, State: repositoryMonitorItemStateOpen,
				WorkflowPhase: repositoryMonitorIssuePhasePlanQueued, LastActionKind: repositoryMonitorIssueActionPlan, LastActionTaskName: "monissue-first-plan"}
			if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatalf("UpsertMonitorItem() error = %v", err)
			}
			command := &store.CommandEvent{ID: "cmd-second-" + intent, MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 81, Intent: intent, Status: "accepted", CreatedAt: time.Now()}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				t.Fatalf("CreateCommandEvent() error = %v", err)
			}
			run := &store.MonitorRun{ID: "run-second-" + intent, MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 81}
			if _, err := reconciler.processIssueCommandRun(ctx, monitor, run, item, "orka-agents", "orka"); err != nil {
				t.Fatalf("processIssueCommandRun() error = %v", err)
			}
			stored, err := monitorStore.GetMonitorItem(ctx, defaultNS, monitor.Name, repositoryMonitorIssueKind, "81")
			if err != nil || stored.LastActionTaskName != "monissue-first-plan" {
				t.Fatalf("item = %#v err = %v, want the active plan task kept for result ingestion", stored, err)
			}
			for _, desired := range []string{store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionPlan), store.RepositoryMonitorDesiredActionForIntent(intent)} {
				action, err := monitorStore.GetWorkAction(ctx, defaultNS, store.RepositoryMonitorWorkActionID(command.ID, desired))
				if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked || !strings.HasPrefix(action.BlockedReason, "issue_action_already_active:") {
					t.Fatalf("%s action = %#v err = %v, want it blocked while the first plan is active", desired, action, err)
				}
			}
			var tasks corev1alpha1.TaskList
			if err := cl.List(ctx, &tasks); err != nil || len(tasks.Items) != 0 {
				t.Fatalf("tasks = %d err = %v, want no second plan task", len(tasks.Items), err)
			}
			blocked := repositoryMonitorTestEventsOfType(t, monitorStore, monitor, repositoryMonitorEventIssueActionBlocked)
			if len(blocked) != 1 || !strings.Contains(blocked[0].MetadataJSON, `"reason":"issue_action_already_active"`) || !strings.Contains(blocked[0].MetadataJSON, command.ID) {
				t.Fatalf("issue_action_blocked events = %+v, want one naming the reason and the command", blocked)
			}
		})
	}
}

func TestRepositoryMonitorIssueImplementBlockedByPlanPhaseSettlesTheImplementAction(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("issue-plan-ready-implement")
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore}
	item := &store.MonitorItem{MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "82", Number: 82, State: repositoryMonitorItemStateOpen,
		WorkflowPhase: repositoryMonitorIssuePhasePlanReady, LastActionKind: repositoryMonitorIssueActionPlan, LastActionTaskName: "monissue-plan-ready"}
	if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	command := &store.CommandEvent{ID: "cmd-implement-plan-ready", MonitorNamespace: defaultNS, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 82, Intent: repositoryMonitorCommandIntentImplement, Status: "accepted", CreatedAt: time.Now()}
	if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
		t.Fatalf("CreateCommandEvent() error = %v", err)
	}
	run := &store.MonitorRun{ID: "run-implement-plan-ready", MonitorNamespace: defaultNS, MonitorName: monitor.Name, CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 82}
	if _, err := reconciler.processIssueCommandRun(ctx, monitor, run, item, "orka-agents", "orka"); err != nil {
		t.Fatalf("processIssueCommandRun() error = %v", err)
	}
	action, err := monitorStore.GetWorkAction(ctx, defaultNS, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(command.Intent)))
	if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked || !strings.HasPrefix(action.BlockedReason, "phase_transition_not_allowed:") {
		t.Fatalf("implement action = %#v err = %v, want it blocked with the plan step", action, err)
	}
}

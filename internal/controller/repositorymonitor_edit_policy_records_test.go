package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryMonitorImplementationEditPolicyUsesCurrentSnapshotRecords(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	record := func(id, actionKind, snapshot, payload string, at time.Duration) store.ActionRecord {
		return store.ActionRecord{ID: id, Kind: repositoryMonitorIssueKind, Number: 42, SnapshotDigest: snapshot, ActionKind: actionKind, Verdict: "ready", PayloadJSON: payload, CreatedAt: start.Add(at)}
	}
	tests := []struct {
		name         string
		body         string
		records      []store.ActionRecord
		wantEditable []string
		wantReadOnly []string
	}{
		{
			name: "records from an earlier snapshot",
			body: "The installer retries forever on timeouts.",
			records: []store.ActionRecord{
				record("plan-old", repositoryMonitorIssueActionPlan, "sha256:previous", `{"allowedFiles":[".github/ISSUE_TEMPLATE/bug_report.yml"]}`, 0),
				record("research-old", repositoryMonitorIssueActionResearch, "sha256:previous", `{"affectedFiles":["website/docs/contributing.md"]}`, time.Minute),
			},
		},
		{
			name: "selected plan behind newer history",
			body: "Update `website/docs/contributing.md` to match the new process.",
			records: func() []store.ActionRecord {
				records := make([]store.ActionRecord, 0, 44)
				records = append(records,
					record("research-current", repositoryMonitorIssueActionResearch, "sha256:current", `{"affectedFiles":["docs/notes.md"]}`, 0),
					record("plan-current", repositoryMonitorIssueActionPlan, "sha256:current", `{"allowedFiles":["README.md"]}`, time.Minute),
				)
				for i := range 30 {
					records = append(records, record(fmt.Sprintf("research-stale-%02d", i), repositoryMonitorIssueActionResearch, "sha256:previous", `{"affectedFiles":[".github/CODEOWNERS"]}`, 2*time.Minute+time.Duration(i)*time.Second))
				}
				for i := range 12 {
					records = append(records, record(fmt.Sprintf("triage-%02d", i), repositoryMonitorIssueActionTriage, "sha256:current", `{}`, time.Duration(3+i)*time.Minute))
				}
				return records
			}(),
			wantEditable: []string{"README.md"},
			wantReadOnly: []string{"website/docs/contributing.md", "docs/notes.md"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/repos/orka-agents/orka/issues/42/comments",
					r.Method == http.MethodPatch && r.URL.Path == "/repos/orka-agents/orka/issues/comments/4242":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":4242,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-4242"}`))
				default:
					t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)

			monitor, secret := repositoryMonitorInventoryTestObjects("edit-policy-records")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
			monitor.Spec.IssueWorkflow.Implementation.RequirePlan = new(false)
			monitor.Spec.IssueWorkflow.Implementation.AllowedPaths = []string{"README.md"}
			configureRepositoryMonitorTestWriteCredentials(monitor)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore, ArtifactStore: monitorStore, GitHubAPIBaseURL: server.URL}

			item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "42", Number: 42, State: "open",
				Title: "Installer follow-up", Body: tt.body, SnapshotDigest: "sha256:current", WorkflowPhase: repositoryMonitorIssuePhaseDiscovered}
			if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			for _, action := range tt.records {
				action.MonitorNamespace, action.MonitorName = monitor.Namespace, monitor.Name
				if err := monitorStore.CreateActionRecord(ctx, &action); err != nil {
					t.Fatal(err)
				}
			}
			command := &store.CommandEvent{ID: "cmd-edit-policy-records", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 42, Source: "label", Intent: repositoryMonitorCommandIntentImplement, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				t.Fatal(err)
			}
			run := &store.MonitorRun{ID: "run-edit-policy-records", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 42, StartedAt: time.Now()}

			if created, err := reconciler.processIssueCommandRun(ctx, monitor, run, item, "orka-agents", "orka"); err != nil || created != 1 {
				t.Fatalf("processIssueCommandRun() created=%d err=%v skip=%q, want one implementation Task", created, err, item.SkipReason)
			}
			if refused := repositoryMonitorTestEventsOfType(t, monitorStore, monitor, repositoryMonitorIssueActionRefused); len(refused) != 0 {
				t.Fatalf("issue_action_refused events = %#v, want none", refused)
			}
			var task corev1alpha1.Task
			if err := cl.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastActionTaskName}, &task); err != nil {
				t.Fatal(err)
			}
			policy := repositoryMonitorPromptEditPolicy(t, repositoryMonitorIssuePromptInput(t, task.Spec.Prompt))
			if !slices.Equal(policy.EditableFiles, tt.wantEditable) || !slices.Equal(policy.ReadOnlyFiles, tt.wantReadOnly) {
				t.Fatalf("prompt edit policy = %+v, want editable %q and read-only %q", policy, tt.wantEditable, tt.wantReadOnly)
			}
		})
	}
}

type repositoryMonitorFailingImplementActionStore struct {
	store.RepositoryMonitorStore
	failures int
}

func (s *repositoryMonitorFailingImplementActionStore) failImplement(action *store.WorkAction) error {
	if s.failures > 0 && action.DesiredAction == store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionImplementation) {
		s.failures--
		return errors.New("work action store unavailable")
	}
	return nil
}

func (s *repositoryMonitorFailingImplementActionStore) CreateWorkAction(ctx context.Context, action *store.WorkAction) error {
	if err := s.failImplement(action); err != nil {
		return err
	}
	return s.RepositoryMonitorStore.CreateWorkAction(ctx, action)
}

func (s *repositoryMonitorFailingImplementActionStore) UpdateWorkAction(ctx context.Context, action *store.WorkAction) error {
	if err := s.failImplement(action); err != nil {
		return err
	}
	return s.RepositoryMonitorStore.UpdateWorkAction(ctx, action)
}

func TestRepositoryMonitorPlanIngestionRetriesAFailedImplementationRefusal(t *testing.T) {
	ctx := context.Background()
	monitorStore := &repositoryMonitorFailingImplementActionStore{RepositoryMonitorStore: setupControllerSQLiteStore(t)}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/orka-agents/orka/issues/42/comments":
			posts++
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/orka-agents/orka/issues/comments/4242":
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":4242,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-4242"}`))
	}))
	t.Cleanup(server.Close)

	monitor, secret := repositoryMonitorInventoryTestObjects("plan-refusal-retry")
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	monitor.Spec.IssueWorkflow.Implementation.AllowedPaths = []string{"README.md"}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}

	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "42", Number: 42, State: "open",
		Title: "Contributing guide is out of date", Body: "Update `website/docs/contributing.md` to match the new process.", SnapshotDigest: "sha256:plan-refusal",
		WorkflowPhase: repositoryMonitorIssuePhasePlanQueued, LastActionKind: repositoryMonitorIssueActionPlan, LastActionTaskName: "plan-task-42"}
	if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	command := &store.CommandEvent{ID: "cmd-plan-refusal-retry", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 42, Source: "label", Intent: repositoryMonitorCommandIntentImplement, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, command, repositoryMonitorIssueKind, 42, "", item.SnapshotDigest, repositoryMonitorIssueActionImplementation, repositoryMonitorWorkActionStatusRunning, repositoryMonitorIssuePhasePlanQueued, "", ""); err != nil {
		t.Fatal(err)
	}
	plan := &store.ActionRecord{ID: "plan-42", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 42, SnapshotDigest: item.SnapshotDigest,
		ActionKind: repositoryMonitorIssueActionPlan, Verdict: "ready", CommandEventID: command.ID, TaskName: "plan-task-42", PayloadJSON: `{"allowedFiles":[".github/ISSUE_TEMPLATE/bug_report.yml"]}`, CreatedAt: time.Now()}
	if err := monitorStore.CreateActionRecord(ctx, plan); err != nil {
		t.Fatal(err)
	}
	apply := func() error {
		current, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "42")
		if err != nil {
			t.Fatal(err)
		}
		_, err = reconciler.applyIssueActionRecord(ctx, monitor, current, plan, nil)
		return err
	}

	monitorStore.failures = 1
	if err := apply(); err == nil {
		t.Fatal("applyIssueActionRecord() succeeded with a failing implement work action write")
	}
	if err := apply(); err != nil {
		t.Fatalf("retry applyIssueActionRecord() error = %v", err)
	}
	action, err := monitorStore.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionImplementation)))
	if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != repositoryMonitorNoEditableTargetReason {
		t.Fatalf("implement work action = %#v err=%v, want blocked with %s after the retry", action, err, repositoryMonitorNoEditableTargetReason)
	}
	stored, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "42")
	if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || stored.SkipReason != repositoryMonitorNoEditableTargetReason {
		t.Fatalf("stored item = %#v err=%v, want blocked with %s", stored, err, repositoryMonitorNoEditableTargetReason)
	}
	if refused := repositoryMonitorTestEventsOfType(t, monitorStore, monitor, repositoryMonitorIssueActionRefused); len(refused) != 1 {
		t.Fatalf("issue_action_refused events = %#v, want one across the retry", refused)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 1 {
		t.Fatalf("status comment posts = %d, want one across the retry", posts)
	}
}

func TestRepositoryMonitorIssueStatusCommentSavesOnlyItsReceipt(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id string
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/orka-agents/orka/issues/42/comments":
			id = "4242"
		case r.Method == http.MethodPost && r.URL.Path == "/repos/orka-agents/orka/issues/43/comments":
			id = "4343"
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":` + id + `,"html_url":"https://github.com/orka-agents/orka/issues/1#issuecomment-` + id + `"}`))
	}))
	t.Cleanup(server.Close)
	monitor := repositoryMonitorReviewIngestTestMonitor("status-comment-receipt")
	monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: repositoryMonitorTestForgeCredential}
	forgeSecret := repositoryMonitorControllerTestSecret(repositoryMonitorTestForgeCredential, map[string][]byte{repositoryMonitorTokenKey: []byte("forge-token")})
	reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(forgeSecret).Build(), Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}
	record := func(id string) *store.ActionRecord {
		return &store.ActionRecord{ID: id, ActionKind: repositoryMonitorIssueActionImplementation, Summary: "Implementation was not started."}
	}

	saved := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "42", Number: 42, State: "open",
		WorkflowPhase: repositoryMonitorIssuePhasePlanned, LastActionID: "plan-1"}
	if err := monitorStore.UpsertMonitorItem(ctx, saved); err != nil {
		t.Fatal(err)
	}
	rendered := *saved
	rendered.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
	rendered.LastActionID = "plan-2"
	if err := reconciler.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, &rendered, record("receipt-saved")); err != nil || rendered.StatusCommentID != "4242" {
		t.Fatalf("upsert status comment err=%v id=%q, want the posted comment", err, rendered.StatusCommentID)
	}
	got, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "42")
	if err != nil || got.WorkflowPhase != repositoryMonitorIssuePhasePlanned || got.LastActionID != "plan-1" || got.StatusCommentID != "4242" {
		t.Fatalf("stored item = %#v err=%v, want only the comment receipt saved", got, err)
	}

	unsaved := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "43", Number: 43, State: "open", WorkflowPhase: repositoryMonitorIssuePhaseBlocked}
	if err := reconciler.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, unsaved, record("receipt-unsaved")); err != nil || unsaved.StatusCommentID != "4343" {
		t.Fatalf("upsert status comment for an unsaved item err=%v id=%q, want the receipt kept on the item", err, unsaved.StatusCommentID)
	}
	if _, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "43"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unsaved item lookup err = %v, want it left for the caller to save", err)
	}
}

func TestRepositoryMonitorImplementationRefusalRetriesAFailedStatusComment(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	requests, posts := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/graphql" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"repository":{"issue":{"comments":{"nodes":[],"pageInfo":{"hasPreviousPage":false,"startCursor":""}}}}}}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/repos/orka-agents/orka/issues/42/comments" {
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"unavailable"}`))
			return
		}
		posts++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":4242,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-4242"}`))
	}))
	t.Cleanup(server.Close)

	monitor := repositoryMonitorReviewIngestTestMonitor("refusal-comment-retry")
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = new(false)
	monitor.Spec.IssueWorkflow.Implementation.AllowedPaths = []string{"README.md"}
	monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: repositoryMonitorTestForgeCredential}
	forgeSecret := repositoryMonitorControllerTestSecret(repositoryMonitorTestForgeCredential, map[string][]byte{repositoryMonitorTokenKey: []byte("forge-token")})
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(forgeSecret).Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL}
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "42", Number: 42, State: "open",
		Title: "Contributing guide is out of date", Body: "Update `website/docs/contributing.md` to match the new process.", SnapshotDigest: "sha256:comment-retry", WorkflowPhase: repositoryMonitorIssuePhaseDiscovered}
	if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	command := &store.CommandEvent{ID: "cmd-refusal-comment-retry", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 42, Source: "label", Intent: repositoryMonitorCommandIntentImplement, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	loadItem := func() *store.MonitorItem {
		current, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "42")
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	attempt := func(runID string) error {
		run := &store.MonitorRun{ID: runID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 42, StartedAt: time.Now()}
		_, err := reconciler.processIssueCommandRun(ctx, monitor, run, loadItem(), "orka-agents", "orka")
		return err
	}

	if err := attempt("run-first"); err == nil {
		t.Fatal("processIssueCommandRun() succeeded with a failing status comment request")
	}
	if terminal, err := reconciler.repositoryMonitorCommandWorkActionTerminal(ctx, monitor, *command); err != nil || terminal {
		t.Fatalf("command terminal = %v err=%v after a failed status comment, want the command left to retry", terminal, err)
	}
	if stored := loadItem(); stored.WorkflowPhase == repositoryMonitorIssuePhaseBlocked {
		t.Fatalf("stored item = %#v, want it unblocked until the refusal completes", stored)
	}
	if err := attempt("run-retry"); err != nil {
		t.Fatalf("retry processIssueCommandRun() error = %v", err)
	}
	action, err := monitorStore.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionImplementation)))
	if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != repositoryMonitorNoEditableTargetReason {
		t.Fatalf("implement work action = %#v err=%v, want blocked with %s after the retry", action, err, repositoryMonitorNoEditableTargetReason)
	}
	if stored := loadItem(); stored.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || stored.SkipReason != repositoryMonitorNoEditableTargetReason || stored.StatusCommentID != "4242" {
		t.Fatalf("stored item = %#v, want blocked with %s and the status comment", stored, repositoryMonitorNoEditableTargetReason)
	}
	if refused := repositoryMonitorTestEventsOfType(t, monitorStore, monitor, repositoryMonitorIssueActionRefused); len(refused) != 1 {
		t.Fatalf("issue_action_refused events = %#v, want one across the retry", refused)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 1 {
		t.Fatalf("status comment posts = %d (requests %d), want one after the failed request", posts, requests)
	}
}

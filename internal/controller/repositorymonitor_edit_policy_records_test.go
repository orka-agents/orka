package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/storagefault"
	"github.com/orka-agents/orka/internal/store"
	sqlitestore "github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type conflictReportingState struct {
	storagev1.StateProvider
}

func (conflictReportingState) CreateWorkAction(context.Context, *storagev1.WorkAction) error {
	return fmt.Errorf("%w: the work action conflicts with a stored one", storagev1.ErrConflict)
}

func newConflictContractSQLiteBackend(t *testing.T) *sqlitestore.Store {
	t.Helper()
	db, err := sqlitestore.NewDB(":memory:")
	if err != nil {
		t.Fatalf("sqlite.NewDB(:memory:) error = %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return sqlitestore.NewStore(db, ":memory:")
}

func repositoryMonitorWireConflict(t *testing.T) error {
	t.Helper()
	remote := wiretest.State(t, conflictReportingState{StateProvider: newConflictContractSQLiteBackend(t)})
	err := remote.CreateWorkAction(t.Context(), &storagev1.WorkAction{ID: "wa-dup", MonitorNamespace: "default", MonitorName: "monitor", Status: "queued"})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("CreateWorkAction() over the storage wire error = %v, want a conflict outcome", err)
	}
	if err == store.ErrConflict {
		t.Fatal("storage wire returned the bare sentinel; the test no longer covers the decoded remote error")
	}
	if strings.Contains(strings.ToLower(err.Error()), "constraint") {
		t.Fatalf("wire conflict %q carries SQLite wording; the test no longer covers other backends", err)
	}
	return err
}

type createErrorCase struct {
	name    string
	err     error
	wantErr bool
}

func repositoryMonitorCreateErrorCases(t *testing.T) []createErrorCase {
	t.Helper()
	return []createErrorCase{
		{name: "typed conflict from the storage wire", err: repositoryMonitorWireConflict(t)},
		{name: "constraint wording without the conflict type", err: errors.New("CHECK constraint failed: record"), wantErr: true},
		{name: "fenced write", err: store.FencedErrorf("controller epoch fence does not match"), wantErr: true},
	}
}

func newRepositoryMonitorFaultStore(t *testing.T) (*storageclient.Client, *storagefault.Injector) {
	t.Helper()
	client, injector, err := storagefault.NewEmbeddedClient(newConflictContractSQLiteBackend(t))
	if err != nil {
		t.Fatal(err)
	}
	return client, injector
}

func failStateMethod(injector *storagefault.Injector, method string, err error) *storagefault.Rule {
	return injector.Inject(storagefault.Fault{Match: storagefault.Match{Contract: storagev1.StateContract, Methods: []string{method}}, Action: storagefault.Fail(err)})
}

func TestIsPublishRecordUniqueConflictUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "typed conflict from the storage wire", err: repositoryMonitorWireConflict(t), want: true},
		{name: "unique wording without the conflict type", err: errors.New("unique index rebuild failed")},
		{name: "fenced write", err: store.FencedErrorf("controller epoch fence does not match")},
		{name: "nil", err: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPublishRecordUniqueConflict(tc.err); got != tc.want {
				t.Fatalf("isPublishRecordUniqueConflict(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func repositoryMonitorConflictTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func TestRepositoryMonitorWorkActionCreateUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range repositoryMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			db, injector := newRepositoryMonitorFaultStore(t)
			monitor, _ := repositoryMonitorInventoryTestObjects("work-action-conflict")
			r := &RepositoryMonitorReconciler{Store: db}
			rule := failStateMethod(injector, "CreateWorkAction", tc.err)
			command := &store.CommandEvent{ID: "cmd-conflict", Intent: repositoryMonitorCommandIntentFix}
			err := r.recordRepositoryMonitorWorkActionState(t.Context(), monitor, nil, command, repositoryMonitorPullRequestKind, 7, "head7", "", "", "", "", "", "")
			if rule.Hits() == 0 {
				t.Fatal("the work action was never created")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("recordRepositoryMonitorWorkActionState() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestRepositoryMonitorRepairJobCreateUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range repositoryMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, injector := newRepositoryMonitorFaultStore(t)
			scheme := repositoryMonitorConflictTestScheme(t)
			monitor, secret := repositoryMonitorInventoryTestObjects("repair-conflict")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			configureRepositoryMonitorTestWriteCredentials(monitor)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db}
			command := &store.CommandEvent{ID: "cmd-repair-conflict", Intent: repositoryMonitorCommandIntentFix, Source: "api"}
			pr := repositoryMonitorPullRequest{Number: 34, HeadSHA: "head34", HeadBranch: "feature-fix", HeadRepo: "orka-agents/orka", BaseBranch: "main"}
			item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "34", Number: 34, HeadSHA: pr.HeadSHA}
			handoff := func() (int, error) {
				created, _, err := r.createRepositoryMonitorRepairTaskWithEvidence(ctx, monitor, &store.MonitorRun{ID: "run-repair-conflict"}, command, "orka-agents", "orka", pr, item, 1, 1)
				return created, err
			}
			if created, err := handoff(); err != nil || created != 1 {
				t.Fatalf("first handoff = (%d, %v)", created, err)
			}
			rule := failStateMethod(injector, "CreateRepairJob", tc.err)
			created, err := handoff()
			if rule.Hits() == 0 {
				t.Fatal("the retried handoff never created the repair job")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("retried handoff error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && created != 0 {
				t.Fatalf("retried handoff created %d Tasks, want the stored repair job recovered", created)
			}
		})
	}
}

func TestRepositoryMonitorIssueActionRecordCreateUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range repositoryMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, monitor, issue := repositoryMonitorPauseTestReconciler(t, true)
			db, injector := newRepositoryMonitorFaultStore(t)
			r.Store, r.ResultStore = db, db
			item := repositoryMonitorItemFromIssue(monitor, issue, nil)
			item.WorkflowPhase = repositoryMonitorIssuePhasePaused
			item.LabelsJSON = `["bug","orka:pause"]`
			item.LastActionKind = repositoryMonitorIssueActionTriage
			item.LastActionTaskName = "failed-triage"
			if err := db.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: item.LastActionTaskName, Namespace: monitor.Namespace, Annotations: map[string]string{
				repositoryMonitorIssueAnnotationActionKind: repositoryMonitorIssueActionTriage,
			}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed}}
			rule := failStateMethod(injector, "CreateActionRecord", tc.err)
			handled, err := r.ingestCompletedRepositoryMonitorIssueTask(ctx, monitor, item, task)
			if rule.Hits() == 0 {
				t.Fatal("the action record was never created")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("ingestCompletedRepositoryMonitorIssueTask() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !handled {
				t.Fatal("a duplicate action record left the completed Task unhandled")
			}
		})
	}
}

func TestRepositoryMonitorPullRequestOpenedRecordCreateUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range repositoryMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			db, injector := newRepositoryMonitorFaultStore(t)
			scheme := repositoryMonitorConflictTestScheme(t)
			monitor, secret := repositoryMonitorInventoryTestObjects("pr-opened-conflict")
			monitor.UID = "monitor-uid"
			monitor.Spec.RepoURL = "https://github.com/org/repo.git"
			monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: secret.Name}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode([]any{map[string]any{"number": 7, "html_url": "https://github.com/org/repo/pull/7"}})
			}))
			t.Cleanup(server.Close)
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: monitor.Namespace, UID: "namespace-uid"}}
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(namespace, monitor, secret).Build(),
				Store: db, GitHubAPIBaseURL: server.URL, HTTPClient: server.Client()}
			item := &store.MonitorItem{Number: 1, Title: "Implement issue", SnapshotDigest: "snapshot"}
			action := &store.ActionRecord{ID: "action", CommandEventID: "command", CreatedAt: time.Now()}
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "task", Namespace: monitor.Namespace, UID: "task-uid"},
				Spec: corev1alpha1.TaskSpec{Workspace: &corev1alpha1.WorkspaceConfig{PushBranch: "issue-1"}}}
			rule := failStateMethod(injector, "CreateActionRecord", tc.err)
			phase, number, _, err := r.finishIssueMutation(t.Context(), monitor, item, action, task, "")
			if rule.Hits() == 0 {
				t.Fatal("the pull request opened record was never created")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("finishIssueMutation() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && (phase != repositoryMonitorIssuePhasePROpened || number != 7) {
				t.Fatalf("finishIssueMutation() = (%q, %d), want the opened pull request", phase, number)
			}
		})
	}
}

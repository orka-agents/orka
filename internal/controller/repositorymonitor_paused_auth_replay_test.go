package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/workerenv"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type repositoryMonitorPausedAuthFixture struct {
	r            *RepositoryMonitorReconciler
	monitor      *corev1alpha1.RepositoryMonitor
	task         *corev1alpha1.Task
	paused       atomic.Bool
	guardLabel   atomic.Pointer[string]
	edited       atomic.Bool
	editedAgain  atomic.Bool
	scanError    atomic.Bool
	deleteError  atomic.Bool
	publications atomic.Int64
}

func newRepositoryMonitorPausedAuthFixture(t *testing.T) *repositoryMonitorPausedAuthFixture {
	t.Helper()
	return newRepositoryMonitorPausedAuthFixtureWithObserver(t, func(t *testing.T, fixture *repositoryMonitorPausedAuthFixture) {
		fixture.inventory(t, "pause-before-completion")
	})
}

func newRepositoryMonitorPausedAuthFixtureWithObserver(t *testing.T, observePause func(*testing.T, *repositoryMonitorPausedAuthFixture)) *repositoryMonitorPausedAuthFixture {
	t.Helper()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("paused-auth-replay")
	enabled, requirePlan := false, false
	monitor.Spec.Targets.PullRequests.Enabled = &enabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = &requirePlan
	configureRepositoryMonitorTestWriteCredentials(monitor)
	f := &repositoryMonitorPausedAuthFixture{monitor: monitor}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/issues/42":
			issueLabels := []map[string]string{{"name": "bug"}}
			if f.paused.Load() {
				issueLabels = append(issueLabels, map[string]string{"name": f.observedGuardLabel()})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "title": f.issueTitle(), "body": "Keep scope small", "state": "open", "labels": issueLabels})
		case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
			_, _ = w.Write([]byte(`[]`))
		case req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/pulls":
			if f.paused.Load() {
				t.Error("paused result attempted PR publication")
			}
			f.publications.Add(1)
			_, _ = w.Write([]byte(`{"number":142,"html_url":"https://github.com/orka-agents/orka/pull/142"}`))
		case req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/issues/42/comments":
			_, _ = w.Write([]byte(`{"id":4201,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-4201"}`))
		case req.Method == http.MethodPatch && req.URL.Path == "/repos/orka-agents/orka/issues/comments/4201":
			_, _ = w.Write([]byte(`{"id":4201,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-4201"}`))
		case req.Method == http.MethodPost && req.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"nameWithOwner":"orka-agents/orka","pullRequest":{"id":"PR_142","number":142,"url":"https://github.com/orka-agents/orka/pull/142","state":"OPEN","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED","headRefOid":"head42"}}}}`))
		default:
			t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Name == "paused-runtime-auth" && f.scanError.Load() {
					return errors.New("runtime auth lookup unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error {
				if obj.GetName() == "paused-runtime-auth" && f.deleteError.Swap(false) {
					return errors.New("runtime auth deletion unavailable")
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	f.r = &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, ArtifactStore: db, GitHubAPIBaseURL: server.URL}
	command := &store.CommandEvent{ID: "paused-implement", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 42, Intent: repositoryMonitorCommandIntentImplement, Status: repositoryMonitorCommandAccepted}
	if err := db.CreateCommandEvent(t.Context(), command); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	item := f.item(t)
	if item.WorkflowPhase != repositoryMonitorIssuePhaseImplementationQueued {
		t.Fatalf("implementation was not queued: phase=%q", item.WorkflowPhase)
	}
	var task corev1alpha1.Task
	if err := cl.Get(t.Context(), types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastActionTaskName}, &task); err != nil {
		t.Fatal(err)
	}
	immutable := true
	snapshot := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "paused-runtime-auth", Namespace: monitor.Namespace, UID: "uid-paused-runtime-auth", Labels: map[string]string{labels.LabelCreatedBy: repositoryMonitorTaskCreatedBy, labels.LabelRepositoryMonitor: labels.SelectorValue(monitor.Name)}, Annotations: map[string]string{repositoryMonitorIssueAnnotationRuntimeAuthTask: task.Name}}, Immutable: &immutable, Data: map[string][]byte{workerenv.OpenAIAPIKey: []byte("runtime-test-placeholder")}}
	if err := controllerutil.SetControllerReference(monitor, snapshot, scheme); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	task.Spec.SecretRef = &corev1alpha1.SecretReference{Name: snapshot.Name}
	task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthUID] = string(snapshot.UID)
	task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthFields] = workerenv.OpenAIAPIKey
	task.Annotations[repositoryMonitorIssueAnnotationRuntimeAgentGeneration] = "0"
	if err := cl.Update(t.Context(), &task); err != nil {
		t.Fatal(err)
	}
	f.task = &task
	f.paused.Store(true)
	observePause(t, f)
	result := fmt.Appendf(nil, `{"schemaVersion":"orka.issueImplementation.v1","issueNumber":42,"snapshotDigest":%q,"status":"patch_ready","summary":"Implemented the requested change."}`, item.SnapshotDigest)
	if err := db.SaveResult(t.Context(), task.Namespace, task.Name, result); err != nil {
		t.Fatal(err)
	}
	markRepositoryMonitorTestTaskDelivered(t, t.Context(), cl, task.Name, task.Spec.Workspace.PushBranch, "head42")
	return f
}

func (f *repositoryMonitorPausedAuthFixture) issueTitle() string {
	if f.editedAgain.Load() {
		return "Edited issue again"
	}
	if f.edited.Load() {
		return "Edited issue"
	}
	return "Fix issue"
}

func (f *repositoryMonitorPausedAuthFixture) observedGuardLabel() string {
	if override := f.guardLabel.Load(); override != nil {
		return *override
	}
	return "orka:pause"
}

func (f *repositoryMonitorPausedAuthFixture) reconcile(t *testing.T) {
	t.Helper()
	if _, err := f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.monitor.Namespace, Name: f.monitor.Name}}); err != nil {
		t.Fatal(err)
	}
}

func (f *repositoryMonitorPausedAuthFixture) inventory(t *testing.T, id string) {
	t.Helper()
	if err := f.r.Store.CreateMonitorRun(t.Context(), &store.MonitorRun{ID: id, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, TargetKind: repositoryMonitorIssueKind, TargetNumber: 42, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
}

func (f *repositoryMonitorPausedAuthFixture) item(t *testing.T) *store.MonitorItem {
	t.Helper()
	item, err := f.r.Store.GetMonitorItem(t.Context(), f.monitor.Namespace, f.monitor.Name, repositoryMonitorIssueKind, "42")
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func (f *repositoryMonitorPausedAuthFixture) assertSnapshot(t *testing.T, present bool) {
	t.Helper()
	var snapshot corev1.Secret
	err := f.r.Get(t.Context(), types.NamespacedName{Namespace: f.monitor.Namespace, Name: f.task.Spec.SecretRef.Name}, &snapshot)
	if present && err != nil || !present && !apierrors.IsNotFound(err) {
		t.Fatalf("runtime auth snapshot present=%v, lookup error=%v", present, err)
	}
}

func TestRepositoryMonitorPausedImplementationRetainsAuthForReplay(t *testing.T) {
	t.Parallel()
	f := newRepositoryMonitorPausedAuthFixture(t)
	for range 2 {
		f.reconcile(t)
		item := f.item(t)
		if item.WorkflowPhase != repositoryMonitorIssuePhasePaused || item.LastVerdict != repositoryMonitorIssuePhasePatchReady || f.publications.Load() != 0 {
			t.Fatalf("paused implementation result changed: phase=%q verdict=%q publications=%d", item.WorkflowPhase, item.LastVerdict, f.publications.Load())
		}
		f.assertSnapshot(t, true)
	}
	f.scanError.Store(true)
	if _, err := f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.monitor.Namespace, Name: f.monitor.Name}}); err == nil {
		t.Fatal("credential lookup failure did not stop replay")
	}
	f.scanError.Store(false)
	f.assertSnapshot(t, true)
	f.paused.Store(false)
	originalStore := f.r.Store
	f.r.Store = pausedAuthItemWriteErrorStore{RepositoryMonitorStore: originalStore, phase: repositoryMonitorIssuePhasePROpened}
	f.inventory(t, "unpause-write-failed")
	f.assertSnapshot(t, true)
	if f.item(t).WorkflowPhase != repositoryMonitorIssuePhasePaused {
		t.Fatal("failed item persistence dropped the paused result")
	}
	f.r.Store = originalStore
	f.inventory(t, "unpause-publication")
	item := f.item(t)
	if item.WorkflowPhase != repositoryMonitorIssuePhasePROpened || item.LinkedPRNumber != 142 || f.publications.Load() != 1 {
		t.Fatalf("retained result did not publish on unpause: phase=%q linkedPR=%d publications=%d", item.WorkflowPhase, item.LinkedPRNumber, f.publications.Load())
	}
	f.assertSnapshot(t, false)
	f.reconcile(t)
	if f.publications.Load() != 1 {
		t.Fatal("settled implementation was published twice")
	}
}

func TestRepositoryMonitorPausedImplementationAuthCleanupAfterTerminalization(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"failed", "superseded", "superseded_retry"} {
		t.Run(outcome, func(t *testing.T) {
			f := newRepositoryMonitorPausedAuthFixture(t)
			if outcome == "failed" {
				var task corev1alpha1.Task
				if err := f.r.Get(t.Context(), types.NamespacedName{Namespace: f.task.Namespace, Name: f.task.Name}, &task); err != nil {
					t.Fatal(err)
				}
				task.Status.Phase = corev1alpha1.TaskPhaseFailed
				if err := f.r.Status().Update(t.Context(), &task); err != nil {
					t.Fatal(err)
				}
				f.reconcile(t)
			} else {
				f.reconcile(t)
				f.assertSnapshot(t, true)
				f.edited.Store(true)
				f.paused.Store(false)
				if outcome == "superseded_retry" {
					originalStore := f.r.Store
					f.r.Store = pausedAuthItemWriteErrorStore{RepositoryMonitorStore: originalStore, phase: repositoryMonitorIssuePhaseDiscovered}
					f.inventory(t, "supersede-failed")
					f.assertSnapshot(t, true)
					if f.item(t).WorkflowPhase != repositoryMonitorIssuePhasePaused {
						t.Fatal("failed supersession dropped the retained result")
					}
					f.r.Store = originalStore
				}
				f.inventory(t, "supersede-result")
				f.assertSnapshot(t, true)
				f.reconcile(t)
			}
			f.assertSnapshot(t, false)
			if f.publications.Load() != 0 || f.item(t).WorkflowPhase == repositoryMonitorIssuePhasePaused {
				t.Fatal("terminal implementation retained paused work or published a PR")
			}
		})
	}
}

func TestRepositoryMonitorSupersededAuthCleanupRetriesWithRetainedTask(t *testing.T) {
	t.Parallel()
	f := newRepositoryMonitorPausedAuthFixture(t)
	f.reconcile(t)
	f.edited.Store(true)
	f.paused.Store(false)
	f.deleteError.Store(true)
	f.inventory(t, "supersede-result")
	item := f.item(t)
	if item.WorkflowPhase == repositoryMonitorIssuePhasePaused || item.LastActionTaskName != "" || item.LastActionID != "" {
		t.Fatal("supersession did not durably retire the old Task identity")
	}
	f.assertSnapshot(t, true)
	if _, err := f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.monitor.Namespace, Name: f.monitor.Name}}); err == nil {
		t.Fatal("transient snapshot deletion failure did not request a retry")
	}
	f.assertSnapshot(t, true)
	f.reconcile(t)
	f.assertSnapshot(t, false)
	var task corev1alpha1.Task
	if err := f.r.Get(t.Context(), types.NamespacedName{Namespace: f.task.Namespace, Name: f.task.Name}, &task); err != nil {
		t.Fatalf("cleanup removed the retained Task: %v", err)
	}
	if f.publications.Load() != 0 {
		t.Fatal("superseded implementation was published")
	}
}

func TestRepositoryMonitorSanitizesSupersededImplementationResults(t *testing.T) {
	t.Parallel()
	for _, mismatch := range []string{"task annotation", "action record"} {
		t.Run(mismatch, func(t *testing.T) {
			t.Parallel()
			f := newRepositoryMonitorPausedAuthFixture(t)
			item := f.item(t)
			var task corev1alpha1.Task
			if err := f.r.Get(t.Context(), types.NamespacedName{Namespace: f.task.Namespace, Name: f.task.Name}, &task); err != nil {
				t.Fatal(err)
			}
			oldDigest := item.SnapshotDigest
			item.SnapshotDigest = "sha256:edited"
			if mismatch == "action record" {
				task.Annotations[repositoryMonitorIssueAnnotationSnapshotDigest] = item.SnapshotDigest
			}
			raw := []byte(`{"summary":"runtime-test-placeholder","status":"patch_ready"}`)
			if err := f.r.ResultStore.SaveResult(t.Context(), task.Namespace, task.Name, raw); err != nil {
				t.Fatal(err)
			}
			record := repositoryMonitorActionRecordFromTask(f.monitor, item, &task, repositoryMonitorIssueActionImplementation, raw)
			record.SnapshotDigest = oldDigest
			if err := f.r.Store.CreateActionRecord(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			f.scanError.Store(true)
			if handled, err := f.r.ingestCompletedRepositoryMonitorIssueTask(t.Context(), f.monitor, item, &task); err == nil || handled {
				t.Fatal("supersession proceeded despite credential lookup failure")
			}
			f.scanError.Store(false)
			f.assertSnapshot(t, true)
			if handled, err := f.r.ingestCompletedRepositoryMonitorIssueTask(t.Context(), f.monitor, item, &task); err != nil || !handled {
				t.Fatalf("ingest superseded task: handled=%v, err=%v", handled, err)
			}
			safe := string(repositoryMonitorSafeBlockedImplementationResult(item))
			result, err := f.r.ResultStore.GetResult(t.Context(), task.Namespace, task.Name)
			if err != nil || string(result) != safe {
				t.Fatalf("stored Task result was not sanitized: %v", err)
			}
			stored, err := f.r.Store.GetActionRecord(t.Context(), task.Namespace, record.ID)
			if err != nil || stored.PayloadJSON != safe || stored.Verdict != repositoryMonitorPatchSensitiveContentReason {
				t.Fatalf("stored action record was not sanitized: %v", err)
			}
			if item.LastActionTaskName != "" || item.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || f.publications.Load() != 0 {
				t.Fatal("superseded task remained tracked or advanced the workflow")
			}
			f.assertSnapshot(t, false)
		})
	}
}

func TestRepositoryMonitorGuardedResetRetainsTrackedImplementation(t *testing.T) {
	t.Parallel()
	for _, pausedResult := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused_result=%t", pausedResult), func(t *testing.T) {
			t.Parallel()
			f := newRepositoryMonitorPausedAuthFixture(t)
			if pausedResult {
				f.reconcile(t)
			}
			before := f.item(t)
			f.edited.Store(true)
			run := createResetAttemptsInventoryCommand(t, f.r.Store, f.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentResetAttempts)
			if _, created, skipped, err := f.r.processIssueInventoryRun(t.Context(), f.monitor, run, "orka-agents", "orka"); err != nil || created != 0 || skipped != 1 {
				t.Fatalf("guarded reset: created=%d, skipped=%d, err=%v", created, skipped, err)
			}
			after := f.item(t)
			if after.SnapshotDigest != before.SnapshotDigest || after.Title != before.Title || after.WorkflowPhase != before.WorkflowPhase || after.LastActionID != before.LastActionID || after.LastActionTaskName != before.LastActionTaskName {
				t.Fatal("guarded reset changed tracked work")
			}
			reset, err := f.r.Store.GetWorkAction(t.Context(), f.monitor.Namespace, store.RepositoryMonitorWorkActionID(run.CommandEventID, repositoryMonitorCommandIntentResetAttempts))
			if err != nil || reset.Status != repositoryMonitorWorkActionStatusBlocked || reset.BlockedReason != repositoryMonitorSkipReasonBlockedLabel {
				t.Fatalf("guarded reset was not recorded as blocked: %v", err)
			}
			f.assertSnapshot(t, true)
		})
	}
}

func TestRepositoryMonitorRefusedResetPersistsGuardsBeforeCompletion(t *testing.T) {
	t.Parallel()
	for _, guard := range []struct{ label, reason string }{
		{"orka:pause", repositoryMonitorSkipReasonBlockedLabel},
		{"protected", repositoryMonitorSkipReasonBlockedLabel},
		{"excluded", repositoryMonitorSkipReasonExcluded},
		{"unrelated", repositoryMonitorSkipReasonMissingLabel},
	} {
		t.Run(guard.label, func(t *testing.T) {
			t.Parallel()
			fixture := newRepositoryMonitorPausedAuthFixtureWithObserver(t, func(t *testing.T, fixture *repositoryMonitorPausedAuthFixture) {
				fixture.guardLabel.Store(&guard.label)
				switch guard.label {
				case "protected":
					fixture.monitor.Spec.Policy.ProtectedLabels = []string{guard.label}
				case "excluded":
					fixture.monitor.Spec.Targets.Issues.ExcludeLabels = []string{guard.label}
				case "unrelated":
					fixture.monitor.Spec.Targets.Issues.IncludeLabels = []string{"required"}
				}
				before := fixture.item(t)
				fixture.edited.Store(true)
				run := createResetAttemptsInventoryCommand(t, fixture.r.Store, fixture.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentResetAttempts)
				if selected, created, skipped, err := fixture.r.processIssueInventoryRun(t.Context(), fixture.monitor, run, "orka-agents", "orka"); err != nil || selected != 0 || created != 0 || skipped != 1 {
					t.Fatalf("refused reset inventory: selected=%d, created=%d, skipped=%d, err=%v", selected, created, skipped, err)
				}
				after := fixture.item(t)
				if after.WorkflowPhase != before.WorkflowPhase || after.SnapshotDigest != before.SnapshotDigest || after.Title != before.Title || after.LastActionTaskName != before.LastActionTaskName || after.LastActionID != before.LastActionID {
					t.Fatal("refused reset changed the tracked workflow or snapshot")
				}
			})
			if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || !handled {
				t.Fatalf("ingest completed implementation: handled=%v, err=%v", handled, err)
			}
			after := fixture.item(t)
			if after.WorkflowPhase != repositoryMonitorIssuePhasePaused || after.SkipReason != guard.reason || after.LastActionTaskName != fixture.task.Name || after.LastActionID == "" || after.LinkedPRNumber != 0 || fixture.publications.Load() != 0 {
				t.Fatalf("refused reset did not retain the result without publication: phase=%q, reason=%q, linked PR=%d", after.WorkflowPhase, after.SkipReason, after.LinkedPRNumber)
			}
			fixture.assertSnapshot(t, true)
		})
	}
}

func TestRepositoryMonitorResetPreservesVerifiedBranchHandoffAfterEdit(t *testing.T) {
	t.Parallel()
	f := newRepositoryMonitorPausedAuthFixture(t)
	before := f.item(t)
	f.paused.Store(false)
	f.edited.Store(true)
	run := createResetAttemptsInventoryCommand(t, f.r.Store, f.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentResetAttempts)
	if _, created, _, err := f.r.processIssueInventoryRun(t.Context(), f.monitor, run, "orka-agents", "orka"); err != nil || created != 0 {
		t.Fatalf("reset inventory: created=%d, err=%v", created, err)
	}
	if after := f.item(t); after.SnapshotDigest != before.SnapshotDigest || after.Title != before.Title || after.LastActionTaskName != before.LastActionTaskName {
		t.Fatal("reset replaced the snapshot belonging to the delivered Task")
	}
	if handled, err := f.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), f.monitor); err != nil || !handled {
		t.Fatalf("ingest verified delivery: handled=%v, err=%v", handled, err)
	}
	if after := f.item(t); after.WorkflowPhase != repositoryMonitorIssuePhasePROpened || after.LinkedPRNumber != 142 || f.publications.Load() != 1 {
		t.Fatalf("verified branch was not handed off: phase=%q, linked PR=%d", after.WorkflowPhase, after.LinkedPRNumber)
	}
}

func TestRepositoryMonitorRefusedResetRefreshesPausedResultGuard(t *testing.T) {
	t.Parallel()
	fixture := newRepositoryMonitorPausedAuthFixture(t)
	if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || !handled {
		t.Fatalf("initial ingestion: handled=%v, err=%v", handled, err)
	}
	before := fixture.item(t)
	if before.WorkflowPhase != repositoryMonitorIssuePhasePaused || before.SkipReason != repositoryMonitorSkipReasonBlockedLabel {
		t.Fatalf("expected paused result, got phase=%q, reason=%q", before.WorkflowPhase, before.SkipReason)
	}
	excluded := "excluded"
	fixture.monitor.Spec.Targets.Issues.ExcludeLabels = []string{excluded}
	fixture.guardLabel.Store(&excluded)
	run := createResetAttemptsInventoryCommand(t, fixture.r.Store, fixture.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentResetAttempts)
	if selected, created, skipped, err := fixture.r.processIssueInventoryRun(t.Context(), fixture.monitor, run, "orka-agents", "orka"); err != nil || selected != 0 || created != 0 || skipped != 1 {
		t.Fatalf("refused reset: selected=%d, created=%d, skipped=%d, err=%v", selected, created, skipped, err)
	}
	if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || !handled {
		t.Fatalf("replay with a changed guard: handled=%v, err=%v", handled, err)
	}
	after := fixture.item(t)
	if after.WorkflowPhase != repositoryMonitorIssuePhasePaused || after.SkipReason != repositoryMonitorSkipReasonExcluded || after.LastActionID != before.LastActionID || fixture.publications.Load() != 0 {
		t.Fatalf("expected same paused result under the new guard, got phase=%q, reason=%q, action=%q", after.WorkflowPhase, after.SkipReason, after.LastActionID)
	}
	if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || handled {
		t.Fatalf("replay with an unchanged guard: handled=%v, err=%v", handled, err)
	}
}

func TestRepositoryMonitorResetHandsOffLateDeliveryAfterEdit(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{repositoryMonitorIssueActionImplementation, repositoryMonitorIssueActionMutateToPR} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			var refreshedDigest string
			fixture := newRepositoryMonitorPausedAuthFixtureWithObserver(t, func(t *testing.T, fixture *repositoryMonitorPausedAuthFixture) {
				if kind == repositoryMonitorIssueActionImplementation {
					refreshedDigest = fixture.resetEditedIssue(t)
				}
			})
			if kind == repositoryMonitorIssueActionMutateToPR {
				task := fixture.currentTask(t)
				task.Annotations[repositoryMonitorIssueAnnotationActionKind] = kind
				if err := fixture.r.Update(t.Context(), task); err != nil {
					t.Fatal(err)
				}
				task.Status.Delivery = nil
				if err := fixture.r.Status().Update(t.Context(), task); err != nil {
					t.Fatal(err)
				}
				raw := fmt.Appendf(nil, `{"version":1,"pushBranch":%q,"headSHA":"head42"}`, task.Spec.Workspace.PushBranch)
				if err := fixture.r.ResultStore.SaveResult(t.Context(), task.Namespace, task.Name, raw); err != nil {
					t.Fatal(err)
				}
				item := fixture.item(t)
				item.LastActionKind = kind
				item.WorkflowPhase = repositoryMonitorIssuePhaseMutatingToPR
				if err := fixture.r.Store.UpsertMonitorItem(t.Context(), item); err != nil {
					t.Fatal(err)
				}
				refreshedDigest = fixture.resetEditedIssue(t)
				record := repositoryMonitorActionRecordFromTask(fixture.monitor, item, task, kind, raw)
				if err := fixture.r.Store.CreateActionRecord(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				delete(task.Annotations, repositoryMonitorIssueAnnotationSnapshotDigest)
				if err := fixture.r.Update(t.Context(), task); err != nil {
					t.Fatal(err)
				}
			}
			fixture.skipRedundantImplement(t)
			fixture.editedAgain.Store(true)
			item := fixture.item(t)
			inventory := &store.MonitorRun{ID: "refresh-after-skipped-implement", TargetKind: repositoryMonitorIssueKind, TargetNumber: item.Number}
			if _, _, _, err := fixture.r.processIssueInventoryRun(t.Context(), fixture.monitor, inventory, "orka-agents", "orka"); err != nil {
				t.Fatal(err)
			}
			refreshed := fixture.item(t)
			if refreshed.SnapshotDigest == refreshedDigest || refreshed.LastActionTaskName != fixture.task.Name {
				t.Fatal("inventory did not refresh the snapshot while retaining the tracked Task")
			}
			if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || !handled {
				t.Fatalf("ingest delivered task: handled=%v, err=%v", handled, err)
			}
			after := fixture.item(t)
			if after.WorkflowPhase != repositoryMonitorIssuePhasePROpened || after.LinkedPRNumber != 142 || fixture.publications.Load() != 1 || after.SnapshotDigest != refreshed.SnapshotDigest {
				t.Fatalf("delivery was not handed off without losing the refreshed snapshot: phase=%q, linked PR=%d", after.WorkflowPhase, after.LinkedPRNumber)
			}
		})
	}
}

func (f *repositoryMonitorPausedAuthFixture) skipRedundantImplement(t *testing.T) {
	t.Helper()
	before := f.item(t)
	run := createResetAttemptsInventoryCommand(t, f.r.Store, f.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentImplement)
	if selected, created, skipped, err := f.r.processIssueInventoryRun(t.Context(), f.monitor, run, "orka-agents", "orka"); err != nil || selected != 1 || created != 0 || skipped != 0 {
		t.Fatalf("redundant implement: selected=%d, created=%d, skipped=%d, err=%v", selected, created, skipped, err)
	}
	after := f.item(t)
	if after.LastCommandIntent != repositoryMonitorCommandIntentImplement || after.WorkflowPhase != before.WorkflowPhase || after.LastActionTaskName != before.LastActionTaskName {
		t.Fatal("redundant implement should update the latest command without replacing the tracked Task")
	}
}

func TestRepositoryMonitorResetSupersededImplementationAttemptAccounting(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name, jobError string
		storedMismatch bool
		wantCount      int
	}{
		{"task_annotation", repositoryMonitorImplementationRejectedBeforePublication, false, 0},
		{"stored_record", repositoryMonitorImplementationRejectedBeforePublication, true, 0},
		{"sensitive_result", repositoryMonitorPatchSensitiveContentReason, false, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			fixture := newRepositoryMonitorPausedAuthFixtureWithObserver(t, func(t *testing.T, fixture *repositoryMonitorPausedAuthFixture) {
				fixture.resetEditedIssue(t)
			})
			task := fixture.currentTask(t)
			item := fixture.item(t)
			if scenario.storedMismatch {
				record := repositoryMonitorActionRecordFromTask(fixture.monitor, item, task, repositoryMonitorIssueActionImplementation, []byte(`{"status":"failed"}`))
				record.SnapshotDigest = task.Annotations[repositoryMonitorIssueAnnotationSnapshotDigest]
				if err := fixture.r.Store.CreateActionRecord(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				task.Annotations[repositoryMonitorIssueAnnotationSnapshotDigest] = item.SnapshotDigest
				if err := fixture.r.Update(t.Context(), task); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.wantCount != 0 {
				if err := fixture.r.ResultStore.SaveResult(t.Context(), task.Namespace, task.Name, []byte(`{"summary":"runtime-test-placeholder"}`)); err != nil {
					t.Fatal(err)
				}
			}
			task.Status.Phase = corev1alpha1.TaskPhaseFailed
			task.Status.Delivery = &corev1alpha1.TaskDeliveryStatus{Reason: acpWorkspaceValidationFailedReason}
			if err := fixture.r.Status().Update(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			if handled, err := fixture.r.ingestCompletedRepositoryMonitorIssueTasks(t.Context(), fixture.monitor); err != nil || !handled {
				t.Fatalf("ingest superseded task: handled=%v, err=%v", handled, err)
			}
			job, err := fixture.r.Store.GetImplementationJob(t.Context(), task.Namespace, repositoryMonitorImplementationJobID(task.Name))
			if err != nil || job.Error != scenario.jobError || job.CompletedAt == nil {
				t.Fatalf("unexpected settled job: %+v, err=%v", job, err)
			}
			if count, err := fixture.r.countIssueImplementationAttempts(t.Context(), fixture.monitor, item.Number); err != nil || count != scenario.wantCount {
				t.Fatalf("attempt count=%d, want %d, err=%v", count, scenario.wantCount, err)
			}
			if after := fixture.item(t); after.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered || after.LastActionTaskName != "" || fixture.publications.Load() != 0 {
				t.Fatalf("superseded result advanced or remained tracked: phase=%q, task=%q", after.WorkflowPhase, after.LastActionTaskName)
			}
		})
	}
}

func (f *repositoryMonitorPausedAuthFixture) currentTask(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	var task corev1alpha1.Task
	if err := f.r.Get(t.Context(), types.NamespacedName{Namespace: f.task.Namespace, Name: f.task.Name}, &task); err != nil {
		t.Fatal(err)
	}
	return &task
}

func (f *repositoryMonitorPausedAuthFixture) resetEditedIssue(t *testing.T) string {
	t.Helper()
	before := f.item(t)
	f.paused.Store(false)
	f.edited.Store(true)
	run := createResetAttemptsInventoryCommand(t, f.r.Store, f.monitor, repositoryMonitorIssue{Number: before.Number}, repositoryMonitorCommandIntentResetAttempts)
	if selected, created, skipped, err := f.r.processIssueInventoryRun(t.Context(), f.monitor, run, "orka-agents", "orka"); err != nil || selected != 1 || created != 0 || skipped != 0 {
		t.Fatalf("reset inventory: selected=%d, created=%d, skipped=%d, err=%v", selected, created, skipped, err)
	}
	after := f.item(t)
	if after.SnapshotDigest == before.SnapshotDigest || after.LastActionTaskName != before.LastActionTaskName {
		t.Fatal("reset did not refresh the snapshot while retaining the tracked Task")
	}
	return after.SnapshotDigest
}

type pausedAuthItemWriteErrorStore struct {
	store.RepositoryMonitorStore
	phase string
}

func (s pausedAuthItemWriteErrorStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if item.WorkflowPhase == s.phase {
		return errors.New("item persistence unavailable")
	}
	return s.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

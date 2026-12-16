package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorImplementationAttemptBudgetExemptsRejectedBeforePublication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	monitorStore := setupControllerSQLiteStore(t)
	maxAttempts := int32(2)
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "attempts", Namespace: defaultNS}}
	monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = &maxAttempts
	item := &store.MonitorItem{Number: 50}
	reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
	done := time.Now()
	create := func(id string, issue int64, mutate func(*store.ImplementationJob)) {
		t.Helper()
		job := &store.ImplementationJob{
			ID: id, MonitorNamespace: defaultNS, MonitorName: monitor.Name, IssueNumber: issue,
			Phase: repositoryMonitorIssuePhaseBlocked, Error: repositoryMonitorImplementationRejectedBeforePublication,
			CompletedAt: &done, CreatedAt: time.Now(),
		}
		mutate(job)
		if err := monitorStore.CreateImplementationJob(ctx, job); err != nil {
			t.Fatalf("CreateImplementationJob(%s) error = %v", id, err)
		}
	}
	budget := func() string {
		t.Helper()
		reason, err := reconciler.issueImplementationBudgetBlockReason(ctx, monitor, item, "")
		if err != nil {
			t.Fatalf("issueImplementationBudgetBlockReason() error = %v", err)
		}
		return reason
	}

	for i := range 5 {
		create(fmt.Sprintf("impl-rejected-%d", i), item.Number, func(*store.ImplementationJob) {})
	}
	if reason := budget(); reason != "" {
		t.Fatalf("budget after pre-publication rejections = %q, want admitted", reason)
	}

	create("impl-other-issue", 51, func(job *store.ImplementationJob) { job.Error = "failed" })
	create("impl-unknown-error", item.Number, func(job *store.ImplementationJob) { job.Error = "failed" })
	if reason := budget(); reason != "" {
		t.Fatalf("budget with one counted attempt = %q, want admitted", reason)
	}
	create("impl-published", item.Number, func(job *store.ImplementationJob) {
		job.Phase = repositoryMonitorIssuePhasePROpened
		job.Error = ""
		job.PRNumber = 9
	})
	if reason := budget(); reason != "implementation_attempt_budget_exhausted" {
		t.Fatalf("budget with two counted attempts = %q, want implementation_attempt_budget_exhausted", reason)
	}
}

func TestRepositoryMonitorImplementationAttemptBudgetFailsClosed(t *testing.T) {
	t.Parallel()
	done := time.Now()
	exempt := func() *store.ImplementationJob {
		return &store.ImplementationJob{Phase: repositoryMonitorIssuePhaseBlocked, Error: repositoryMonitorImplementationRejectedBeforePublication, CompletedAt: &done}
	}
	if !repositoryMonitorImplementationJobRejectedBeforePublication(exempt()) {
		t.Fatal("finished blocked job with the pre-publication reason must be exempt")
	}
	cases := map[string]func(*store.ImplementationJob){
		"running":           func(job *store.ImplementationJob) { job.Phase = repositoryMonitorIssuePhaseImplementing },
		"unfinished":        func(job *store.ImplementationJob) { job.CompletedAt = nil },
		"unknown error":     func(job *store.ImplementationJob) { job.Error = "failed" },
		"empty error":       func(job *store.ImplementationJob) { job.Error = "" },
		"pull request":      func(job *store.ImplementationJob) { job.PRNumber = 3 },
		"patch artifact":    func(job *store.ImplementationJob) { job.PatchArtifactID = "patch" },
		"mutation task":     func(job *store.ImplementationJob) { job.MutationTaskName = "mutate" },
		"published phase":   func(job *store.ImplementationJob) { job.Phase = repositoryMonitorIssuePhasePROpened },
		"cancelled by stop": func(job *store.ImplementationJob) { job.Phase = repositoryMonitorWorkActionStatusCancelled },
	}
	for name, mutate := range cases {
		job := exempt()
		mutate(job)
		if repositoryMonitorImplementationJobRejectedBeforePublication(job) {
			t.Errorf("%s job must count against the attempt budget", name)
		}
	}
	if repositoryMonitorImplementationJobRejectedBeforePublication(nil) {
		t.Error("nil job must not be exempt")
	}
}

func TestRepositoryMonitorImplementationJobErrorClassifiesTaskOutcome(t *testing.T) {
	t.Parallel()
	failedWithDelivery := func(delivery *corev1alpha1.TaskDeliveryStatus) *corev1alpha1.Task {
		return &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Delivery: delivery}}
	}
	cases := []struct {
		name string
		task *corev1alpha1.Task
		want string
	}{
		{"workspace validation", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed),
		}), repositoryMonitorImplementationRejectedBeforePublication},
		{"preflight", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: acpPublicationPreflightFailedReason,
		}), repositoryMonitorImplementationRejectedBeforePublication},
		{"prepare", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: acpPublicationPrepareFailedReason,
		}), repositoryMonitorImplementationRejectedBeforePublication},
		{"unsafe delta rejection", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(acpPublicationUnsafeDeltaReasonPrefix + string(publisher.DeltaRejectionArtifactFormat)),
		}), repositoryMonitorImplementationRejectedBeforePublication},
		{"unknown unsafe delta stage", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(acpPublicationUnsafeDeltaReasonPrefix + "Invented"),
		}), "failed"},
		{"missing unsafe delta stage", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: acpPublicationUnsafeDeltaReasonPrefix,
		}), "failed"},
		{"credential blocked execution after a verified push", &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
			Phase:     corev1alpha1.TaskPhaseFailed,
			Execution: &corev1alpha1.TaskExecutionStatus{Reason: acpCredentialBlockedExecutionReason},
			Delivery:  &corev1alpha1.TaskDeliveryStatus{VerifiedRemoteSHA: "abc"},
		}}, "failed"},
		{"credential blocked delivery", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateCredentialBlocked, Outcome: corev1alpha1.TaskDeliveryOutcomeCredentialBlocked,
		}), repositoryMonitorImplementationRejectedBeforePublication},
		{"credential blocked execution", &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
			Phase:     corev1alpha1.TaskPhaseFailed,
			Execution: &corev1alpha1.TaskExecutionStatus{Reason: acpCredentialBlockedExecutionReason},
		}}, repositoryMonitorImplementationRejectedBeforePublication},
		{"outcome unknown", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, Outcome: corev1alpha1.TaskDeliveryOutcomePublicationOutcomeUnknown, Reason: "PublicationPrepareOutcomeUnknown",
		}), "failed"},
		{"branch moved", failedWithDelivery(&corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: "BranchMoved",
		}), "failed"},
		{"no delivery", failedWithDelivery(nil), "failed"},
		{"nil task", nil, "failed"},
		{"succeeded task", &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
			Phase:    corev1alpha1.TaskPhaseSucceeded,
			Delivery: &corev1alpha1.TaskDeliveryStatus{Reason: corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed)},
		}}, "failed"},
	}
	for _, tc := range cases {
		if got := repositoryMonitorImplementationJobError("failed", tc.task); got != tc.want {
			t.Errorf("%s: job error = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRepositoryMonitorSecretLikeGuidanceMatchesAttemptAccounting(t *testing.T) {
	t.Parallel()
	newTask := func(mutate func(*corev1alpha1.Task)) *corev1alpha1.Task {
		task := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Name: "impl-task"},
			Status: corev1alpha1.TaskStatus{
				Phase: corev1alpha1.TaskPhaseFailed,
				Delivery: &corev1alpha1.TaskDeliveryStatus{
					Reason:  corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed),
					Message: "workspace delta contains secret-like file content: docs/private-config.md",
				},
			},
		}
		mutate(task)
		return task
	}
	cases := []struct {
		name    string
		task    *corev1alpha1.Task
		counted bool
	}{
		{"rejected before publication", newTask(func(*corev1alpha1.Task) {}), false},
		{"retried execution", newTask(func(task *corev1alpha1.Task) {
			task.Status.Execution = &corev1alpha1.TaskExecutionStatus{Attempt: 2}
		}), true},
		{"verified remote branch", newTask(func(task *corev1alpha1.Task) { task.Status.Delivery.VerifiedRemoteSHA = "abc" }), true},
		{"pull request receipt", newTask(func(task *corev1alpha1.Task) {
			task.Status.Delivery.PRReceipt = &corev1alpha1.TaskPullRequestReceipt{}
		}), true},
	}
	for _, tc := range cases {
		summary := repositoryMonitorIssueFailedTaskSummary(repositoryMonitorIssueActionImplementation, tc.task)
		if tc.counted {
			if !strings.Contains(summary, "`resume` before `implement`") || !strings.Contains(summary, "`reset-attempts`") || strings.Contains(summary, "request implementation again") {
				t.Errorf("%s: summary = %q, want resume and reset guidance", tc.name, summary)
			}
		} else if !strings.Contains(summary, "request implementation again") {
			t.Errorf("%s: summary = %q, want direct retry guidance", tc.name, summary)
		}
		if got := strings.Contains(summary, "counts against the per-issue attempt limit") && !strings.Contains(summary, "does not count"); got != tc.counted {
			t.Errorf("%s: summary = %q, counted statement = %v, want %v", tc.name, summary, got, tc.counted)
		}
		if got := repositoryMonitorImplementationJobError("failed", tc.task) == repositoryMonitorImplementationRejectedBeforePublication; got == tc.counted {
			t.Errorf("%s: job marked exempt = %v, but guidance says counted = %v", tc.name, got, tc.counted)
		}
	}
}

func TestRepositoryMonitorBlockedImplementationRecordsRejectionBeforePublication(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		phase     corev1alpha1.TaskPhase
		verdict   string
		delivery  *corev1alpha1.TaskDeliveryStatus
		wantError string
		wantAdmit bool
	}{
		{
			name: "rejected before publication",
			delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed),
			},
			wantError: repositoryMonitorImplementationRejectedBeforePublication,
			wantAdmit: true,
		},
		{
			name: "publication outcome unknown",
			delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, Outcome: corev1alpha1.TaskDeliveryOutcomePublicationOutcomeUnknown, Reason: "PublicationPrepareOutcomeUnknown",
			},
			wantError: repositoryMonitorReviewVerdictFailed,
		},
		{
			name: "verified remote branch",
			delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: acpPublicationPreflightFailedReason, VerifiedRemoteSHA: "abc",
			},
			wantError: repositoryMonitorReviewVerdictFailed,
		},
		{
			name:    "agent claims the reason but the task published",
			verdict: repositoryMonitorImplementationRejectedBeforePublication,
			delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateVerifiedExact, Outcome: corev1alpha1.TaskDeliveryOutcomeVerifiedExact, VerifiedRemoteSHA: "abc",
				PRReceipt: &corev1alpha1.TaskPullRequestReceipt{},
			},
			wantError: repositoryMonitorReviewVerdictFailed,
		},
		{
			name:      "agent claims the reason on a succeeded task",
			phase:     corev1alpha1.TaskPhaseSucceeded,
			verdict:   repositoryMonitorImplementationRejectedBeforePublication,
			delivery:  &corev1alpha1.TaskDeliveryStatus{State: corev1alpha1.TaskDeliveryStateVerifiedExact, Outcome: corev1alpha1.TaskDeliveryOutcomeVerifiedExact},
			wantError: repositoryMonitorReviewVerdictFailed,
		},
		{
			name:      "agent claims the reason with no delivery",
			verdict:   " Implementation_Rejected_Before_Publication ",
			wantError: repositoryMonitorReviewVerdictFailed,
		},
		{
			name:    "agent claims the reason and the task was rejected before publication",
			verdict: repositoryMonitorImplementationRejectedBeforePublication,
			delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed),
			},
			wantError: repositoryMonitorImplementationRejectedBeforePublication,
			wantAdmit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			monitorStore := setupControllerSQLiteStore(t)
			maxAttempts := int32(1)
			monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "wiring", Namespace: defaultNS}}
			monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = &maxAttempts
			reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
			item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "60", Number: 60, State: repositoryMonitorItemStateOpen, SnapshotDigest: "sha256:test", WorkflowPhase: repositoryMonitorIssuePhaseImplementing}
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "impl-wiring", Namespace: monitor.Namespace},
				Status:     corev1alpha1.TaskStatus{Phase: firstNonEmptyTaskPhase(tc.phase, corev1alpha1.TaskPhaseFailed), Delivery: tc.delivery},
			}
			if err := monitorStore.CreateImplementationJob(ctx, &store.ImplementationJob{
				ID: repositoryMonitorImplementationJobID(task.Name), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				IssueNumber: item.Number, Phase: repositoryMonitorIssuePhaseImplementing, TaskName: task.Name, CreatedAt: time.Now(),
			}); err != nil {
				t.Fatalf("CreateImplementationJob() error = %v", err)
			}
			record := &store.ActionRecord{
				ID: "act-wiring", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number,
				ActionKind: repositoryMonitorIssueActionImplementation, SnapshotDigest: item.SnapshotDigest, TaskName: task.Name,
				Verdict: firstNonEmptyString(tc.verdict, repositoryMonitorReviewVerdictFailed), CreatedAt: time.Now(),
			}
			if err := monitorStore.CreateActionRecord(ctx, record); err != nil {
				t.Fatalf("CreateActionRecord() error = %v", err)
			}
			if _, err := reconciler.applyIssueActionRecord(ctx, monitor, item, record, task); err != nil {
				t.Fatalf("applyIssueActionRecord() error = %v", err)
			}
			job, err := monitorStore.GetImplementationJob(ctx, monitor.Namespace, repositoryMonitorImplementationJobID(task.Name))
			if err != nil {
				t.Fatalf("GetImplementationJob() error = %v", err)
			}
			if job.Phase != repositoryMonitorIssuePhaseBlocked || job.Error != tc.wantError || job.CompletedAt == nil {
				t.Fatalf("job = %#v, want blocked and completed with error %q", job, tc.wantError)
			}
			reason, err := reconciler.issueImplementationBudgetBlockReason(ctx, monitor, &store.MonitorItem{Number: item.Number}, "")
			if err != nil {
				t.Fatalf("issueImplementationBudgetBlockReason() error = %v", err)
			}
			if admitted := reason == ""; admitted != tc.wantAdmit {
				t.Fatalf("budget reason = %q, want admitted=%v", reason, tc.wantAdmit)
			}
		})
	}
}

func TestRepositoryMonitorImplementationAttemptCountPaginates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	monitorStore := setupControllerSQLiteStore(t)
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "paged", Namespace: defaultNS}}
	reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
	done := time.Now()
	for i := range 205 {
		job := &store.ImplementationJob{
			ID: fmt.Sprintf("impl-paged-%03d", i), MonitorNamespace: defaultNS, MonitorName: monitor.Name, IssueNumber: 70,
			Phase: repositoryMonitorIssuePhaseBlocked, Error: repositoryMonitorImplementationRejectedBeforePublication, CompletedAt: &done,
			CreatedAt: time.Now().Add(time.Duration(i) * time.Millisecond),
		}
		if i == 0 || i == 204 {
			job.Error = repositoryMonitorReviewVerdictFailed
		}
		if err := monitorStore.CreateImplementationJob(ctx, job); err != nil {
			t.Fatalf("CreateImplementationJob(%d) error = %v", i, err)
		}
	}
	count, err := reconciler.countIssueImplementationAttempts(ctx, monitor, 70)
	if err != nil || count != 2 {
		t.Fatalf("countIssueImplementationAttempts() = %d, %v, want 2 counted attempts across pages", count, err)
	}
}

func firstNonEmptyTaskPhase(phase, fallback corev1alpha1.TaskPhase) corev1alpha1.TaskPhase {
	if phase != "" {
		return phase
	}
	return fallback
}

type failingImplementationJobUpdateStore struct {
	store.RepositoryMonitorStore
	failures int
}

func (s *failingImplementationJobUpdateStore) UpdateImplementationJob(ctx context.Context, job *store.ImplementationJob) error {
	if s.failures > 0 {
		s.failures--
		return errors.New("implementation job store unavailable")
	}
	return s.RepositoryMonitorStore.UpdateImplementationJob(ctx, job)
}

func TestRepositoryMonitorRejectedImplementationRetriesWhenTheJobWriteFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := setupControllerSQLiteStore(t)
	flaky := &failingImplementationJobUpdateStore{RepositoryMonitorStore: base, failures: 1}
	maxAttempts := int32(1)
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "flaky", Namespace: defaultNS}}
	monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = &maxAttempts
	reconciler := &RepositoryMonitorReconciler{Store: flaky}
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "61", Number: 61, State: repositoryMonitorItemStateOpen, SnapshotDigest: "sha256:test", WorkflowPhase: repositoryMonitorIssuePhaseImplementing}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "impl-flaky", Namespace: monitor.Namespace},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Delivery: &corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Reason: corev1alpha1.TaskDeliveryReason(corev1alpha1.ExecutionWorkspaceReasonValidationFailed),
		}},
	}
	if err := base.CreateImplementationJob(ctx, &store.ImplementationJob{
		ID: repositoryMonitorImplementationJobID(task.Name), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		IssueNumber: item.Number, Phase: repositoryMonitorIssuePhaseImplementing, TaskName: task.Name, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateImplementationJob() error = %v", err)
	}
	record := &store.ActionRecord{
		ID: "act-flaky", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number,
		ActionKind: repositoryMonitorIssueActionImplementation, SnapshotDigest: item.SnapshotDigest, TaskName: task.Name,
		Verdict: repositoryMonitorReviewVerdictFailed, CreatedAt: time.Now(),
	}
	if err := base.CreateActionRecord(ctx, record); err != nil {
		t.Fatalf("CreateActionRecord() error = %v", err)
	}

	if _, err := reconciler.applyIssueActionRecord(ctx, monitor, item, record, task); err == nil {
		t.Fatal("applyIssueActionRecord() error = nil, want the job write failure surfaced so reconciliation retries")
	}
	stored, err := base.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "61")
	if err == nil && stored.WorkflowPhase == repositoryMonitorIssuePhaseBlocked {
		t.Fatalf("item persisted as blocked after the failed job write: %#v", stored)
	}
	retry := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "61", Number: 61, State: repositoryMonitorItemStateOpen, SnapshotDigest: "sha256:test", WorkflowPhase: repositoryMonitorIssuePhaseImplementing}
	if _, err := reconciler.applyIssueActionRecord(ctx, monitor, retry, record, task); err != nil {
		t.Fatalf("retried applyIssueActionRecord() error = %v", err)
	}
	job, err := base.GetImplementationJob(ctx, monitor.Namespace, repositoryMonitorImplementationJobID(task.Name))
	if err != nil || job.Error != repositoryMonitorImplementationRejectedBeforePublication {
		t.Fatalf("job = %#v err = %v, want the exemption recorded on retry", job, err)
	}
	if reason, err := reconciler.issueImplementationBudgetBlockReason(ctx, monitor, &store.MonitorItem{Number: 61}, ""); err != nil || reason != "" {
		t.Fatalf("budget after the retried rejection = %q err=%v, want admitted", reason, err)
	}
}

func TestRepositoryMonitorImplementCommandRetriesAfterARejectionBeforePublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		skipReason string
		lastAction string
		wantBlock  bool
	}{
		{"rejected before publication", repositoryMonitorImplementationRejectedBeforePublication, repositoryMonitorIssueActionImplementation, false},
		{"another failure", repositoryMonitorReviewVerdictFailed, repositoryMonitorIssueActionImplementation, true},
		{"reserved reason left by a plan", repositoryMonitorImplementationRejectedBeforePublication, repositoryMonitorIssueActionPlan, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			monitorStore := setupControllerSQLiteStore(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("retry-rejected")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
			monitor.Spec.IssueWorkflow.Implementation.RequirePlan = new(false)
			monitor.Spec.IssueWorkflow.Implementation.MaxAttemptsPerIssue = new(int32(0))
			reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
			item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "62", Number: 62, SnapshotDigest: "sha256:retry", WorkflowPhase: repositoryMonitorIssuePhaseBlocked, SkipReason: tc.skipReason, LastActionKind: tc.lastAction}
			command := &store.CommandEvent{ID: "cmd-retry-" + tc.name, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Number: 62, Source: "api", Intent: repositoryMonitorCommandIntentImplement, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				t.Fatal(err)
			}
			run := &store.MonitorRun{ID: "run-retry-" + tc.name, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: 62, StartedAt: time.Now()}
			if _, err := reconciler.processIssueCommandRun(ctx, monitor, run, item, "orka-agents", "orka"); err != nil {
				t.Fatalf("processIssueCommandRun() error = %v", err)
			}
			action, err := monitorStore.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorCommandIntentImplement))
			if err != nil {
				t.Fatalf("GetWorkAction() error = %v", err)
			}
			transitionBlocked := strings.HasPrefix(action.BlockedReason, "phase_transition_not_allowed:")
			if transitionBlocked != tc.wantBlock {
				t.Fatalf("work action = %#v, transition blocked = %v, want %v", action, transitionBlocked, tc.wantBlock)
			}
			if !tc.wantBlock && action.BlockedReason != "implementation_attempt_budget_exhausted" {
				t.Fatalf("work action = %#v, want the command to reach the attempt budget check", action)
			}
		})
	}
}

func TestRepositoryMonitorRecoveredPreparationFailureIsRejectedBeforePublication(t *testing.T) {
	t.Parallel()
	project := func(state store.PublicationState, terminalReason string) *corev1alpha1.Task {
		status := publicationTaskDeliveryStatus(&corev1alpha1.WorkspaceConfig{}, harnessv2.WorkspaceBaseline{}, harnessv2.WorkspaceDeltaDescriptor{Artifact: &harnessv2.ArtifactReference{}}, &store.Publication{State: state, TerminalReason: terminalReason}, "")
		return &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
			Phase:     corev1alpha1.TaskPhaseFailed,
			Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1},
			Delivery:  &status,
		}}
	}
	for _, test := range []struct {
		reason string
		want   string
	}{
		{"publication preparation failed", repositoryMonitorImplementationRejectedBeforePublication},
		{publicationPrepareFailureReason(unsafeDeltaClientError(string(publisher.DeltaRejectionArtifactFormat))), repositoryMonitorImplementationRejectedBeforePublication},
		{publicationPrepareFailureReason(unsafeDeltaClientError("")), "failed"},
	} {
		if got := repositoryMonitorImplementationJobError("failed", project(store.PublicationPreparationFailed, test.reason)); got != test.want {
			t.Errorf("recovered %q job error = %q, want %q", test.reason, got, test.want)
		}
	}
	for _, state := range []store.PublicationState{store.PublicationDeliveryConflict, store.PublicationOutcomeUnknown, store.PublicationPublishing, store.PublicationVerifiedExact} {
		if got := repositoryMonitorImplementationJobError("failed", project(state, "")); got != "failed" {
			t.Errorf("publication state %s job error = %q, want the attempt counted", state, got)
		}
	}
}

func TestRepositoryMonitorScanFailureTakesPrecedenceOverDeliveryRejection(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
		Phase:    corev1alpha1.TaskPhaseFailed,
		Delivery: &corev1alpha1.TaskDeliveryStatus{Reason: acpPublicationPrepareFailedReason},
	}}
	if got := repositoryMonitorImplementationJobError(repositoryMonitorPatchSensitiveContentReason, task); got != repositoryMonitorPatchSensitiveContentReason {
		t.Fatalf("job error = %q, want the scan failure", got)
	}
}

func TestRepositoryMonitorPlanVerdictCannotCarryTheReservedReason(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{repositoryMonitorImplementationRejectedBeforePublication, " Implementation_Rejected_Before_Publication "} {
		if got := repositoryMonitorAgentVerdictSkipReason(verdict); got != repositoryMonitorReviewVerdictFailed {
			t.Errorf("skip reason for agent verdict %q = %q, want %q", verdict, got, repositoryMonitorReviewVerdictFailed)
		}
	}
	if got := repositoryMonitorAgentVerdictSkipReason(" needs_human "); got != "needs_human" {
		t.Errorf("skip reason for an ordinary verdict = %q, want it kept", got)
	}
}

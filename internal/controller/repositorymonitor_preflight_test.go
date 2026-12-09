package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

func repositoryMonitorPreflightTestFixture(
	t *testing.T,
	name string,
	mutateMonitor func(*corev1alpha1.RepositoryMonitor),
	extraObjects ...runtime.Object,
) (*RepositoryMonitorReconciler, *corev1alpha1.RepositoryMonitor, store.RepositoryMonitorStore, *corev1alpha1.TaskList) {
	t.Helper()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1alpha1.AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme() error = %v", err)
	}
	monitor, _ := repositoryMonitorInventoryTestObjects(name)
	monitor.UID = "preflight-monitor-uid"
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	if mutateMonitor != nil {
		mutateMonitor(monitor)
	}

	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(
			monitor,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: monitor.Namespace, UID: "ns-uid"}},
		)
	if len(extraObjects) > 0 {
		builder = builder.WithRuntimeObjects(extraObjects...)
	}
	cl := builder.Build()
	reconciler := &RepositoryMonitorReconciler{
		Client: cl,
		Scheme: scheme,
		Store:  db,
	}
	return reconciler, monitor, db, &corev1alpha1.TaskList{}
}

func repositoryMonitorPreflightTestSecrets(namespace string, monitor *corev1alpha1.RepositoryMonitor) []runtime.Object {
	var objs []runtime.Object
	add := func(ref *corev1.LocalObjectReference) {
		if ref == nil || strings.TrimSpace(ref.Name) == "" {
			return
		}
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: namespace},
			Data:       map[string][]byte{"token": []byte("test-token-value")},
		})
	}
	add(monitor.Spec.ReadCredentialRef)
	add(monitor.Spec.PublicationReadCredentialRef)
	add(monitor.Spec.PublicationCredentialRef)
	add(monitor.Spec.ForgeCredentialRef)
	return objs
}

func TestRepositoryMonitorPreflightBranchClaimRejectsAtZeroTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		pr         repositoryMonitorPullRequest
		itemHead   string
		wantReason string
	}{
		{
			name:       "already merged PR",
			pr:         repositoryMonitorPullRequest{Number: 10, State: "open", Merged: true, HeadSHA: "abc", HeadBranch: "fix-1", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
			wantReason: "pr_already_merged",
		},
		{
			name:       "closed PR",
			pr:         repositoryMonitorPullRequest{Number: 11, State: "closed", HeadSHA: "abc", HeadBranch: "fix-1", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
			wantReason: "pr_not_open",
		},
		{
			name:       "missing head branch",
			pr:         repositoryMonitorPullRequest{Number: 12, State: "open", HeadSHA: "abc", HeadBranch: "", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
			wantReason: "missing_head_branch",
		},
		{
			name:       "stale head mismatch with item",
			pr:         repositoryMonitorPullRequest{Number: 13, State: "open", HeadSHA: "old-sha", HeadBranch: "fix-1", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
			itemHead:   "newer-sha",
			wantReason: "stale_head_sha",
		},
		{
			name:       "fork PR not writable",
			pr:         repositoryMonitorPullRequest{Number: 14, State: "open", HeadSHA: "abc", HeadBranch: "fix-1", BaseBranch: "main", HeadRepo: "outsider/orka"},
			wantReason: "fork_pr_repair_not_writable",
		},
		{
			name:       "head matches base branch",
			pr:         repositoryMonitorPullRequest{Number: 15, State: "open", HeadSHA: "abc", HeadBranch: "main", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
			wantReason: "head_matches_base_branch",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-branch")
			configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
			secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
			r, monitor, db, tasks := repositoryMonitorPreflightTestFixture(t, "preflight-branch", nil, secrets...)

			cmd := &store.CommandEvent{
				ID: "cmd-branch-" + tc.wantReason, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorPullRequestKind, Number: tc.pr.Number, HeadSHA: tc.pr.HeadSHA,
				Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted,
			}
			if err := db.CreateCommandEvent(ctx, cmd); err != nil {
				t.Fatalf("CreateCommandEvent() error = %v", err)
			}
			run := &store.MonitorRun{
				ID: "run-branch-" + tc.wantReason, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				CommandEventID: cmd.ID, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: tc.pr.Number,
				TargetSHA: tc.pr.HeadSHA, Phase: repositoryMonitorRunPhaseRunning,
			}
			itemHead := tc.pr.HeadSHA
			if tc.itemHead != "" {
				itemHead = tc.itemHead
			}
			item := &store.MonitorItem{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorPullRequestKind, ItemKey: "pr", Number: tc.pr.Number, HeadSHA: itemHead,
			}
			handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", tc.pr, item)
			if err != nil {
				t.Fatalf("tryProcessPullRequestCommandRun() error = %v", err)
			}
			if !handled || created != 0 {
				t.Fatalf("tryProcessPullRequestCommandRun() = (handled=%v, created=%d), want (true, 0)", handled, created)
			}
			if err := r.List(ctx, tasks); err != nil {
				t.Fatalf("List(Tasks) error = %v", err)
			}
			if len(tasks.Items) != 0 {
				t.Fatalf("expected 0 repair Tasks created, got %d", len(tasks.Items))
			}
			if item.RepairState != repositoryMonitorRepairPhaseFailed || item.SkipReason != tc.wantReason {
				t.Fatalf("item = (state=%q, skip=%q), want (failed, %q)", item.RepairState, item.SkipReason, tc.wantReason)
			}
			events, _, err := db.ListMonitorEvents(ctx, store.MonitorEventFilter{
				Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: "repair_blocked", Limit: 10,
			})
			if err != nil || len(events) == 0 {
				t.Fatalf("expected repair_blocked event, got len=%d err=%v", len(events), err)
			}
			if !strings.Contains(events[0].Summary, repairFailureClassPreflightBranchClaim) {
				t.Fatalf("event summary %q missing failure class %q", events[0].Summary, repairFailureClassPreflightBranchClaim)
			}
		})
	}
}

func TestRepositoryMonitorPreflightPathPolicyAndChangedFilesRejectAtZeroTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("changed files exceeds maxChangedFiles", func(t *testing.T) {
		tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-maxfiles")
		configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
		secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
		maxFiles := int32(5)
		r, monitor, db, tasks := repositoryMonitorPreflightTestFixture(t, "preflight-maxfiles", func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.IssueWorkflow.Implementation.MaxChangedFiles = &maxFiles
		}, secrets...)

		pr := repositoryMonitorPullRequest{Number: 21, State: "open", HeadSHA: "head21", HeadBranch: "feat/big", BaseBranch: "main", HeadRepo: "orka-agents/orka", ChangedFiles: 12}
		cmd := &store.CommandEvent{ID: "cmd-maxfiles", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted}
		if err := db.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		run := &store.MonitorRun{ID: "run-maxfiles", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: cmd.ID}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "21", Number: pr.Number, HeadSHA: pr.HeadSHA}

		handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
		if err != nil || !handled || created != 0 {
			t.Fatalf("got (handled=%v, created=%d, err=%v), want (true, 0, nil)", handled, created, err)
		}
		if err := r.List(ctx, tasks); err != nil || len(tasks.Items) != 0 {
			t.Fatalf("expected 0 Tasks created, got %d (err=%v)", len(tasks.Items), err)
		}
		if item.SkipReason != "repair_changed_file_limit_exceeded" {
			t.Fatalf("SkipReason = %q, want repair_changed_file_limit_exceeded", item.SkipReason)
		}
	})

	t.Run("all open review findings target disallowed or control paths", func(t *testing.T) {
		tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-paths")
		configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
		secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
		r, monitor, db, tasks := repositoryMonitorPreflightTestFixture(t, "preflight-paths", func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.IssueWorkflow.Implementation.AllowedPaths = []string{"internal/**"}
		}, secrets...)

		pr := repositoryMonitorPullRequest{Number: 22, State: "open", HeadSHA: "head22", HeadBranch: "feat/ci", BaseBranch: "main", HeadRepo: "orka-agents/orka"}
		findingsJSON, _ := json.Marshal([]repositoryMonitorReviewFinding{
			{ID: "f1", File: ".github/workflows/ci.yml", Line: 10, Title: "Workflow issue", Status: "open"},
		})
		review := &store.ReviewRecord{
			ID: "rev-22", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA,
			Verdict: repositoryMonitorReviewVerdictNeedsChanges, Repairable: true, FindingsJSON: string(findingsJSON),
		}
		if err := db.CreateReviewRecord(ctx, review); err != nil {
			t.Fatal(err)
		}
		cmd := &store.CommandEvent{ID: "cmd-paths", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted}
		if err := db.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		run := &store.MonitorRun{ID: "run-paths", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: cmd.ID}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "22", Number: pr.Number, HeadSHA: pr.HeadSHA, LastReviewID: review.ID}

		handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
		if err != nil || !handled || created != 0 {
			t.Fatalf("got (handled=%v, created=%d, err=%v), want (true, 0, nil)", handled, created, err)
		}
		if err := r.List(ctx, tasks); err != nil || len(tasks.Items) != 0 {
			t.Fatalf("expected 0 Tasks created, got %d (err=%v)", len(tasks.Items), err)
		}
		if item.SkipReason != repositoryMonitorPatchPathDenied {
			t.Fatalf("SkipReason = %q, want %q", item.SkipReason, repositoryMonitorPatchPathDenied)
		}
	})
}

func TestRepositoryMonitorPreflightCredentialsRejectAtZeroTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing publication Secret", func(t *testing.T) {
		r, monitor, db, tasks := repositoryMonitorPreflightTestFixture(t, "preflight-missing-cred", nil)
		pr := repositoryMonitorPullRequest{Number: 30, State: "open", HeadSHA: "head30", HeadBranch: "fix/cred", BaseBranch: "main", HeadRepo: "orka-agents/orka"}
		cmd := &store.CommandEvent{ID: "cmd-missing-cred", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted}
		if err := db.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		run := &store.MonitorRun{ID: "run-missing-cred", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: cmd.ID}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "30", Number: pr.Number, HeadSHA: pr.HeadSHA}

		handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
		if err != nil || !handled || created != 0 {
			t.Fatalf("got (handled=%v, created=%d, err=%v), want (true, 0, nil)", handled, created, err)
		}
		if err := r.List(ctx, tasks); err != nil || len(tasks.Items) != 0 {
			t.Fatalf("expected 0 Tasks created, got %d (err=%v)", len(tasks.Items), err)
		}
		if item.SkipReason != "credential_secret_not_found" {
			t.Fatalf("SkipReason = %q, want credential_secret_not_found", item.SkipReason)
		}
	})

	t.Run("empty token in Secret", func(t *testing.T) {
		tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-empty-cred")
		configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
		secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
		secrets[2] = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tmpMonitor.Spec.PublicationCredentialRef.Name, Namespace: tmpMonitor.Namespace},
			Data:       map[string][]byte{"token": []byte("   ")},
		}
		r, monitor, db, tasks := repositoryMonitorPreflightTestFixture(t, "preflight-empty-cred", nil, secrets...)
		pr := repositoryMonitorPullRequest{Number: 31, State: "open", HeadSHA: "head31", HeadBranch: "fix/cred", BaseBranch: "main", HeadRepo: "orka-agents/orka"}
		cmd := &store.CommandEvent{ID: "cmd-empty-cred", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted}
		if err := db.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		run := &store.MonitorRun{ID: "run-empty-cred", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: cmd.ID}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "31", Number: pr.Number, HeadSHA: pr.HeadSHA}

		handled, created, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item)
		if err != nil || !handled || created != 0 {
			t.Fatalf("got (handled=%v, created=%d, err=%v), want (true, 0, nil)", handled, created, err)
		}
		if err := r.List(ctx, tasks); err != nil || len(tasks.Items) != 0 {
			t.Fatalf("expected 0 Tasks created, got %d (err=%v)", len(tasks.Items), err)
		}
		if item.SkipReason != "credential_secret_invalid" {
			t.Fatalf("SkipReason = %q, want credential_secret_invalid", item.SkipReason)
		}
	})
}

func TestRepositoryMonitorRepairFailureClassificationAndBackoff(t *testing.T) {
	t.Parallel()

	t.Run("classifies task failures without opaque prompt failed", func(t *testing.T) {
		tests := []struct {
			name          string
			task          *corev1alpha1.Task
			wantClass     string
			wantRetryable bool
		}{
			{
				name: "opaque prompt failed becomes prompt_execution",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase:   corev1alpha1.TaskPhaseFailed,
					Message: "prompt failed",
					Execution: &corev1alpha1.TaskExecutionStatus{
						State:   corev1alpha1.TaskExecutionStateFailed,
						Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
						Reason:  "PromptFailed",
						Message: "prompt failed",
					},
				}},
				wantClass:     repairFailureClassPromptExecution,
				wantRetryable: true,
			},
			{
				name: "transient 429 provider error",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase:   corev1alpha1.TaskPhaseFailed,
					Message: "provider returned HTTP 429 too many requests",
				}},
				wantClass:     repairFailureClassTransientProvider,
				wantRetryable: true,
			},
			{
				name: "delivery branch conflict",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase: corev1alpha1.TaskPhaseFailed,
					Delivery: &corev1alpha1.TaskDeliveryStatus{
						State:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
						Reason:  "PushRejected",
						Message: "non-fast-forward: expected remote SHA mismatch",
					},
				}},
				wantClass:     repairFailureClassPreflightBranchClaim,
				wantRetryable: false,
			},
			{
				name: "delivery permission denied",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase: corev1alpha1.TaskPhaseFailed,
					Delivery: &corev1alpha1.TaskDeliveryStatus{
						State:   corev1alpha1.TaskDeliveryStateCredentialBlocked,
						Reason:  "PublicationFailed",
						Message: "git push failed: 403 forbidden permission denied",
					},
				}},
				wantClass:     repairFailureClassPreflightPermissionDenied,
				wantRetryable: false,
			},
			{
				name: "path policy rejection",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase: corev1alpha1.TaskPhaseFailed,
					Delivery: &corev1alpha1.TaskDeliveryStatus{
						State:   corev1alpha1.TaskDeliveryStateDeliveryConflict,
						Reason:  acpWorkspaceValidationFailedReason,
						Message: acpWorkspaceValidationFailureMessage(&harnessv2.ClientError{StatusCode: http.StatusConflict, Code: harnessv2.ErrorCodeSessionPoisoned, Message: harnessv2.WorkspaceDeltaDisallowedPathMessage}),
					},
				}},
				wantClass:     repairFailureClassPreflightPathPolicy,
				wantRetryable: false,
			},
			{
				name: "pre-start profile refusal",
				task: &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{
					Phase: corev1alpha1.TaskPhaseFailed,
					Execution: &corev1alpha1.TaskExecutionStatus{
						State:   corev1alpha1.TaskExecutionStateFailed,
						Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
						Reason:  "InvalidRuntimeProfile",
						Message: "codex ACP runtime cannot exactly enforce provider-native tool restrictions",
					},
				}},
				wantClass:     repairFailureClassDeterministicValidation,
				wantRetryable: false,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := classifyRepositoryMonitorRepairTaskFailure(tc.task, "task ended in phase Failed")
				if got.Class != tc.wantClass || got.Retryable != tc.wantRetryable {
					t.Fatalf("classify = (%q, retryable=%v), want (%q, retryable=%v)", got.Class, got.Retryable, tc.wantClass, tc.wantRetryable)
				}
				formatted := formatRepositoryMonitorRepairLastError(got)
				if formatted == "prompt failed" || parseRepositoryMonitorRepairFailureClass(formatted) != tc.wantClass {
					t.Fatalf("formatted=%q parsedClass=%q, want class %q", formatted, parseRepositoryMonitorRepairFailureClass(formatted), tc.wantClass)
				}
			})
		}
	})

	t.Run("exponential backoff, 3-strike park, new-head/command reset, and deterministic stop", func(t *testing.T) {
		ctx := context.Background()
		tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-backoff")
		configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
		secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
		maxHead := int32(10)
		maxPR := int32(20)
		r, monitor, db, _ := repositoryMonitorPreflightTestFixture(t, "preflight-backoff", func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Repair.MaxRepairsPerHead = &maxHead
			m.Spec.Repair.MaxRepairsPerPR = &maxPR
		}, secrets...)

		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		pr := repositoryMonitorPullRequest{Number: 40, State: "open", HeadSHA: "head40", HeadBranch: "fix/retry", BaseBranch: "main", HeadRepo: "orka-agents/orka"}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "40", Number: pr.Number, HeadSHA: pr.HeadSHA}
		policyCmd := &store.CommandEvent{ID: "cmd-policy-1", Source: repositoryMonitorControllerPolicySource, Intent: repositoryMonitorCommandIntentFix}

		failedAt := now.Add(-10 * time.Second)
		if err := db.CreateRepairJob(ctx, &store.RepairJob{
			ID: "repair-transient-1", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix,
			Phase: repositoryMonitorRepairPhaseFailed, LastError: repairFailureClassTransientProvider,
			CreatedAt: failedAt, UpdatedAt: failedAt, CompletedAt: &failedAt,
		}); err != nil {
			t.Fatal(err)
		}

		res, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", pr, item, policyCmd, "repair-next", repositoryMonitorCommandIntentFix, now)
		if err != nil {
			t.Fatalf("preflight error = %v", err)
		}
		if res.Allowed || res.FailureClass != repairFailureClassRepairBackoff || !res.Retryable || !res.NextRetryAt.After(now) {
			t.Fatalf("immediate retry preflight = %+v, want retryable repair_backoff with future NextRetryAt", res)
		}

		resAfter, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", pr, item, policyCmd, "repair-next", repositoryMonitorCommandIntentFix, now.Add(3*time.Minute))
		if err != nil {
			t.Fatalf("preflight after backoff error = %v", err)
		}
		if !resAfter.Allowed {
			t.Fatalf("preflight after backoff = %+v, want Allowed=true", resAfter)
		}

		for i, id := range []string{"repair-transient-2", "repair-transient-3"} {
			ts := now.Add(time.Duration(i+1) * time.Minute)
			if err := db.CreateRepairJob(ctx, &store.RepairJob{
				ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix,
				Phase: repositoryMonitorRepairPhaseFailed, LastError: repairFailureClassPromptExecution,
				CreatedAt: ts, UpdatedAt: ts, CompletedAt: &ts,
			}); err != nil {
				t.Fatal(err)
			}
		}
		resParked, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", pr, item, policyCmd, "repair-4", repositoryMonitorCommandIntentFix, now.Add(5*time.Hour))
		if err != nil {
			t.Fatalf("parked preflight error = %v", err)
		}
		if resParked.Allowed || resParked.Retryable || resParked.FailureClass != repairFailureClassRepairParked {
			t.Fatalf("3-strike parked preflight = %+v, want non-retryable %q", resParked, repairFailureClassRepairParked)
		}

		explicitCmd := &store.CommandEvent{ID: "cmd-api-retry", Source: "api", Intent: repositoryMonitorCommandIntentFix}
		resExplicit, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", pr, item, explicitCmd, "repair-explicit", repositoryMonitorCommandIntentFix, now.Add(5*time.Hour))
		if err != nil {
			t.Fatalf("explicit command preflight error = %v", err)
		}
		if !resExplicit.Allowed {
			t.Fatalf("explicit command preflight = %+v, want Allowed=true", resExplicit)
		}

		prNewHead := pr
		prNewHead.HeadSHA = "head40-v2"
		itemNewHead := *item
		itemNewHead.HeadSHA = prNewHead.HeadSHA
		resNewHead, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", prNewHead, &itemNewHead, policyCmd, "repair-newhead", repositoryMonitorCommandIntentFix, now.Add(5*time.Minute))
		if err != nil {
			t.Fatalf("new head preflight error = %v", err)
		}
		if !resNewHead.Allowed {
			t.Fatalf("new head preflight = %+v, want Allowed=true", resNewHead)
		}

		prDet := repositoryMonitorPullRequest{Number: 41, State: "open", HeadSHA: "head41", HeadBranch: "fix/det", BaseBranch: "main", HeadRepo: "orka-agents/orka"}
		itemDet := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "41", Number: prDet.Number, HeadSHA: prDet.HeadSHA}
		oldFailedAt := now.Add(-2 * time.Hour)
		if err := db.CreateRepairJob(ctx, &store.RepairJob{
			ID: "repair-det-1", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			PRNumber: prDet.Number, HeadSHA: prDet.HeadSHA, Intent: repositoryMonitorCommandIntentFix,
			Phase: repositoryMonitorRepairPhaseFailed, LastError: repairFailureClassDeterministicValidation + ":" + repairbudget.PreStartFailureReason,
			CreatedAt: oldFailedAt, UpdatedAt: oldFailedAt, CompletedAt: &oldFailedAt,
		}); err != nil {
			t.Fatal(err)
		}
		resDet, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", prDet, itemDet, policyCmd, "repair-det-2", repositoryMonitorCommandIntentFix, now)
		if err != nil {
			t.Fatalf("deterministic preflight error = %v", err)
		}
		if resDet.Allowed || resDet.Retryable || resDet.FailureClass != repairFailureClassDeterministicValidation {
			t.Fatalf("deterministic preflight = %+v, want immediate non-retryable deterministic_validation stop", resDet)
		}
	})
}

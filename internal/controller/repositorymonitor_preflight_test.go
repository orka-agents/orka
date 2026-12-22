package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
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

	t.Run("pull request size above the implementation limit does not block repair", func(t *testing.T) {
		tmpMonitor, _ := repositoryMonitorInventoryTestObjects("preflight-maxfiles")
		configureRepositoryMonitorTestWriteCredentials(tmpMonitor)
		secrets := repositoryMonitorPreflightTestSecrets(tmpMonitor.Namespace, tmpMonitor)
		maxFiles := int32(5)
		r, monitor, db, _ := repositoryMonitorPreflightTestFixture(t, "preflight-maxfiles", func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.IssueWorkflow.Implementation.MaxChangedFiles = &maxFiles
		}, secrets...)

		pr := repositoryMonitorPullRequest{Number: 21, State: "open", HeadSHA: "head21", HeadBranch: "feat/big", BaseBranch: "main", HeadRepo: "orka-agents/orka", ChangedFiles: 12}
		cmd := &store.CommandEvent{ID: "cmd-maxfiles", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Source: "api", Status: repositoryMonitorCommandAccepted}
		if err := db.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatal(err)
		}
		run := &store.MonitorRun{ID: "run-maxfiles", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, CommandEventID: cmd.ID}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "21", Number: pr.Number, HeadSHA: pr.HeadSHA}

		if _, _, err := r.tryProcessPullRequestCommandRun(ctx, monitor, run, "orka-agents", "orka", pr, item); err != nil {
			t.Fatalf("tryProcessPullRequestCommandRun() error = %v", err)
		}
		if item.SkipReason == "repair_changed_file_limit_exceeded" {
			t.Fatalf("SkipReason = %q, repair must not be refused for total pull request size", item.SkipReason)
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

		mixedJSON, _ := json.Marshal([]repositoryMonitorReviewFinding{
			{ID: "f1", File: ".github/workflows/ci.yml", Line: 10, Title: "Workflow issue", Status: "open"},
			{ID: "f2", Title: "General design problem", Status: "open"},
		})
		mixed := *review
		mixed.ID = "rev-22-mixed"
		mixed.FindingsJSON = string(mixedJSON)
		if err := db.CreateReviewRecord(ctx, &mixed); err != nil {
			t.Fatal(err)
		}
		mixedItem := *item
		mixedItem.LastReviewID = mixed.ID
		res, err := r.repositoryMonitorPreflightCheckPathScope(ctx, monitor, pr, &mixedItem, repositoryMonitorCommandIntentFix)
		if err != nil || !res.Allowed {
			t.Fatalf("path scope with a finding that has no path = %+v err=%v, want allowed", res, err)
		}
	})
}

func TestRepositoryMonitorRepairFailureBackoffAndPark(t *testing.T) {
	t.Parallel()

	t.Run("exponential backoff, 3-strike park, new-head and command reset", func(t *testing.T) {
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
			Phase: repositoryMonitorRepairPhaseFailed, LastError: "task ended in phase Failed",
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
				Phase: repositoryMonitorRepairPhaseFailed, LastError: "task ended in phase Failed",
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
			Phase: repositoryMonitorRepairPhaseFailed, LastError: "repair delivery push rejected: 403 forbidden",
			CreatedAt: oldFailedAt, UpdatedAt: oldFailedAt, CompletedAt: &oldFailedAt,
		}); err != nil {
			t.Fatal(err)
		}
		resDet, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", prDet, itemDet, policyCmd, "repair-det-2", repositoryMonitorCommandIntentFix, now)
		if err != nil {
			t.Fatalf("deterministic preflight error = %v", err)
		}
		if !resDet.Allowed {
			t.Fatalf("single old failure preflight = %+v, want allowed: one failure only backs off", resDet)
		}

		resetAt := now.Add(5*time.Hour + time.Minute)
		if err := db.CreateCommandEvent(ctx, &store.CommandEvent{
			ID: "cmd-api-reset", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
			Number: pr.Number, HeadSHA: pr.HeadSHA, Source: "api", Intent: repositoryMonitorCommandIntentFix,
			Status: repositoryMonitorCommandProcessed, CreatedAt: resetAt,
		}); err != nil {
			t.Fatal(err)
		}
		resAfterReset, _, _, err := r.repositoryMonitorRepairPreflight(ctx, monitor, "orka-agents/orka", pr, item, policyCmd, "repair-after-reset", repositoryMonitorCommandIntentFix, resetAt.Add(time.Minute))
		if err != nil || !resAfterReset.Allowed {
			t.Fatalf("policy preflight after an explicit command = %+v err=%v, want the park cleared", resAfterReset, err)
		}
	})
}

func TestRepositoryMonitorRepairFailureStateOrdersByCompletion(t *testing.T) {
	t.Parallel()
	failedAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	succeededAt := failedAt.Add(time.Hour)
	jobs := []store.RepairJob{
		{ID: "repair-old-failure", HeadSHA: "head", Phase: repositoryMonitorRepairPhaseFailed, LastError: "task ended in phase Failed", CompletedAt: &failedAt, UpdatedAt: succeededAt.Add(time.Hour)},
		{ID: "repair-success", HeadSHA: "head", Phase: repositoryMonitorRepairPhaseSucceeded, CompletedAt: &succeededAt, UpdatedAt: succeededAt},
	}
	state := repositoryMonitorRepairFailureStateFromJobs(corev1alpha1.RepositoryMonitorSpec{}, jobs, "head", "", time.Time{})
	if state.ConsecutiveFailures != 0 {
		t.Fatalf("ConsecutiveFailures = %d, want 0 after the later success", state.ConsecutiveFailures)
	}
}

func TestRepositoryMonitorRepairFailureResetAtFindsOlderExplicitCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db, _ := repositoryMonitorPreflightTestFixture(t, "preflight-reset-lookup", nil)
	explicitAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if err := db.CreateCommandEvent(ctx, &store.CommandEvent{
		ID: "cmd-explicit-fix", CommentID: "cmd-explicit-fix", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 50, HeadSHA: "head50", Source: "api", Intent: repositoryMonitorCommandIntentFix,
		Status: repositoryMonitorCommandProcessed, CreatedAt: explicitAt,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 15 {
		if err := db.CreateCommandEvent(ctx, &store.CommandEvent{
			ID: fmt.Sprintf("cmd-review-%d", i), CommentID: fmt.Sprintf("cmd-review-%d", i), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
			Number: 50, HeadSHA: "head50", Source: "api", Intent: "review",
			Status: repositoryMonitorCommandProcessed, CreatedAt: explicitAt.Add(time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	resetAt, err := r.repositoryMonitorRepairFailureResetAt(ctx, monitor, 50, "head50")
	if err != nil || !resetAt.Equal(explicitAt) {
		t.Fatalf("resetAt = %v err=%v, want %v", resetAt, err, explicitAt)
	}
}

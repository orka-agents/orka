package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

//nolint:gocyclo // Exercise retry identity and both configured bounds in one durable lifecycle.
func TestRepositoryMonitorAutomaticRepairRecoversExhaustedPreTaskCommands(t *testing.T) {
	t.Parallel()
	for _, bound := range []string{"head", "pull_request"} {
		t.Run(bound, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, secret := repositoryMonitorInventoryTestObjects("orphan-policy")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			small, large := int32(2), int32(10)
			monitor.Spec.Repair.MaxRepairsPerPR, monitor.Spec.Repair.MaxRepairsPerHead = &large, &small
			wantReason := "repair_head_budget_exhausted"
			if bound == "pull_request" {
				monitor.Spec.Repair.MaxRepairsPerPR, monitor.Spec.Repair.MaxRepairsPerHead = &small, &large
				wantReason = repositoryMonitorRepairPRBudgetReason
			}
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(), Store: db}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/status") {
					_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
					return
				}
				if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/check-runs") {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
					http.Error(w, "unexpected", http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":1,"name":"tests","status":"completed","conclusion":"failure"}]}`))
			}))
			defer server.Close()
			r.GitHubAPIBaseURL = server.URL
			pr := repositoryMonitorPullRequest{Number: 31, HeadSHA: "head", State: "open", HeadRepo: "orka-agents/orka"}
			item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
			var previousID string
			for attempt := range 2 {
				if handled, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item); err != nil || !handled {
					t.Fatalf("attempt %d not queued: handled=%v err=%v", attempt, handled, err)
				}
				commands, _, err := db.ListCommandEvents(ctx, store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Status: repositoryMonitorCommandAccepted})
				if err != nil || len(commands) != 1 || commands[0].ID == previousID {
					t.Fatalf("attempt %d reused terminal command: commands=%+v err=%v", attempt, commands, err)
				}
				command := commands[0]
				previousID = command.ID
				job := &store.RepairJob{ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: command.Intent, Source: command.Source, Phase: repositoryMonitorRepairPhaseQueued, TaskName: "missing-" + command.ID, LastError: repositoryMonitorRepairTaskCreateError}
				if err := db.CreateRepairJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				item.RepairState = ""
				if handled, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item); err != nil || !handled {
					t.Fatalf("accepted command recovery: handled=%v err=%v", handled, err)
				}
				all, _, err := db.ListCommandEvents(ctx, store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name})
				if err != nil || len(all) != attempt+1 {
					t.Fatalf("accepted command spawned another attempt: commands=%+v err=%v", all, err)
				}
				command.Status = "processed"
				now := time.Now()
				command.ProcessedAt, command.Error = &now, "retry_attempts_exhausted"
				if err := db.UpdateCommandEvent(ctx, &command); err != nil {
					t.Fatal(err)
				}
				action, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(command.Intent)))
				if err != nil {
					t.Fatal(err)
				}
				action.Status, action.Error, action.CompletedAt = repositoryMonitorWorkActionStatusFailed, command.Error, &now
				if err := db.UpdateWorkAction(ctx, action); err != nil {
					t.Fatal(err)
				}
				run, err := db.GetMonitorRun(ctx, monitor.Namespace, repositoryMonitorCommandRunIDFromCommand(command.ID))
				if err != nil {
					t.Fatal(err)
				}
				run.Phase, run.Error, run.CompletedAt = repositoryMonitorRunPhaseFailed, "[run_failed] retry_attempts_exhausted", &now
				if err := db.UpdateMonitorRun(ctx, run); err != nil {
					t.Fatal(err)
				}
				item.RepairState, err = r.repositoryMonitorRepairStateForHead(ctx, monitor, pr.Number, pr.HeadSHA)
				if err != nil || item.RepairState != repositoryMonitorRepairPhaseFailed {
					t.Fatalf("exhausted pre-Task failure was lost: state=%q err=%v", item.RepairState, err)
				}
			}
			if handled, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item); err != nil || handled || item.SkipReason != wantReason {
				t.Fatalf("attempt bound not enforced: handled=%v reason=%q err=%v", handled, item.SkipReason, err)
			}
			commands, _, err := db.ListCommandEvents(ctx, store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name})
			if err != nil || len(commands) != 2 {
				t.Fatalf("bounded recovery commands=%+v err=%v", commands, err)
			}
		})
	}
}

func TestRepositoryMonitorRepairPolicyCountsTerminalCommandsOnce(t *testing.T) {
	t.Parallel()
	for _, evidence := range []string{"none", "repair_job", "branch_update", "pending", "started", "unverified_refusal", "legacy_refusal"} {
		t.Run(evidence, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, _ := repositoryMonitorInventoryTestObjects("terminal-policy")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			command := &store.CommandEvent{ID: "policy-command", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "head", Source: "controller_policy", Intent: repositoryMonitorCommandIntentFixCI, Status: "processed"}
			if evidence == "branch_update" {
				command.Intent = repositoryMonitorCommandIntentUpdateBranch
			}
			if evidence == "pending" || evidence == "started" {
				command.Source = "api"
			}
			if err := db.CreateCommandEvent(ctx, command); err != nil {
				t.Fatal(err)
			}
			r := &RepositoryMonitorReconciler{Store: db}
			wantCount := 1
			switch evidence {
			case "repair_job":
				if err := db.CreateRepairJob(ctx, &store.RepairJob{ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: 1, HeadSHA: "head", Phase: repositoryMonitorRepairPhaseFailed}); err != nil {
					t.Fatal(err)
				}
			case "branch_update":
				if err := db.CreateGitHubMutationRecord(ctx, &store.GitHubMutationRecord{ID: repositoryMonitorUpdateBranchMutationID(command.ID), CommandEventID: command.ID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Operation: repositoryMonitorUpdateBranchOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, TargetSHA: "head", Status: repositoryMonitorRunPhaseFailed}); err != nil {
					t.Fatal(err)
				}
			case "pending", "started", "unverified_refusal", "legacy_refusal":
				task := repositoryMonitorRefusedRepairTask(monitor.Namespace, command.ID)
				phase := repositoryMonitorRepairPhaseFailed
				switch evidence {
				case "pending":
					phase = repositoryMonitorRepairPhaseQueued
					task.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending}
				case "started":
					now := metav1.Now()
					task.Status.StartTime = &now
				case "legacy_refusal":
					wantCount = 0
				}
				scheme := runtime.NewScheme()
				require.NoError(t, corev1alpha1.AddToScheme(scheme))
				r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build()
				job := &store.RepairJob{
					ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
					PRNumber: command.Number, HeadSHA: command.HeadSHA, Intent: command.Intent, Phase: phase, TaskName: task.Name,
				}
				require.NoError(t, db.CreateRepairJob(ctx, job))
				if evidence == "legacy_refusal" {
					require.NoError(t, db.CreateGitHubMutationRecord(ctx, &store.GitHubMutationRecord{
						ID: repositoryMonitorRepairPushMutationID(job.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
						Operation: pushBranchAction,
					}))
					pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
					_, _, _, err := r.repositoryMonitorRepairPolicy(ctx, monitor, pr.HeadRepo, pr, "", repositoryMonitorCommandIntentFixCI)
					require.NoError(t, err)
					persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
					require.NoError(t, err)
					require.Equal(t, repairbudget.PreStartFailureReason, persisted.LastError)
					require.NoError(t, r.Delete(ctx, task))
				}
			}
			pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
			reason, countPR, countHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, "orka-agents/orka", pr, "", repositoryMonitorCommandIntentFixCI)
			if err != nil || reason != "" || countPR != wantCount || countHead != wantCount {
				t.Fatalf("terminal command budget: reason=%q PR=%d head=%d err=%v", reason, countPR, countHead, err)
			}
		})
	}
}

func TestRepositoryMonitorAdmissionFailureDoesNotConsumeRepairBudget(t *testing.T) {
	for _, intent := range []string{repositoryMonitorCommandIntentFix, repositoryMonitorCommandIntentFixCI} {
		t.Run(intent, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, _ := repositoryMonitorInventoryTestObjects("admission-refusal")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			limit := int32(1)
			monitor.Spec.Repair.MaxRepairsPerPR, monitor.Spec.Repair.MaxRepairsPerHead = &limit, &limit
			pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
			command := &store.CommandEvent{
				ID: "policy-command", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
				Number: pr.Number, HeadSHA: pr.HeadSHA, Source: repositoryMonitorControllerPolicySource, Intent: intent, Status: repositoryMonitorCommandProcessed,
			}
			require.NoError(t, db.CreateCommandEvent(ctx, command))
			task := repositoryMonitorRefusedRepairTask(monitor.Namespace, command.ID)
			job := &store.RepairJob{
				ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: intent, Source: command.Source, Phase: repositoryMonitorRepairPhaseQueued, TaskName: task.Name,
			}
			require.NoError(t, db.CreateRepairJob(ctx, job))
			require.NoError(t, db.CreateGitHubMutationRecord(ctx, &store.GitHubMutationRecord{
				ID: repositoryMonitorRepairPushMutationID(job.ID), CommandEventID: command.ID, MonitorNamespace: monitor.Namespace,
				MonitorName: monitor.Name, Operation: pushBranchAction, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: pr.Number,
				TargetSHA: pr.HeadSHA, Status: repositoryMonitorRunPhaseQueued, RequestDigest: repositoryMonitorRepairTaskDigest(task),
			}))
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build(), Store: db}
			assertBudgetAvailable := func() {
				t.Helper()
				reason, countPR, countHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, pr.HeadRepo, pr, "api-fix-job", repositoryMonitorCommandIntentFix)
				require.NoError(t, err)
				require.Empty(t, reason)
				require.Zero(t, countPR)
				require.Zero(t, countHead)
			}
			assertBudgetAvailable()
			state, err := r.repositoryMonitorRepairStateForHead(ctx, monitor, pr.Number, pr.HeadSHA)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseQueued, state)
			ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
			require.NoError(t, err)
			require.True(t, ingested)
			persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, persisted.Phase)
			require.Equal(t, repairbudget.PreStartFailureReason, persisted.LastError)
			action, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(intent)))
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorWorkActionStatusFailed, action.Status)
			events, _, err := db.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: repairbudget.PreStartFailureReason})
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, "Repair Task "+task.Name+": codex ACP runtime cannot exactly enforce provider-native tool restrictions", events[0].Summary)
			require.NoError(t, r.Delete(ctx, task))
			assertBudgetAvailable()
		})
	}
}

func repositoryMonitorRefusedRepairTask(namespace, commandID string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "refused-repair", Namespace: namespace, UID: "original-task",
			Annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: commandID},
		},
		Status: corev1alpha1.TaskStatus{
			Phase:   corev1alpha1.TaskPhaseFailed,
			Message: "private details",
			Execution: &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
				Reason: "InvalidRuntimeProfile", Message: "codex ACP runtime cannot exactly enforce provider-native tool restrictions",
			},
			Delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
			},
		},
	}
}

func TestRepositoryMonitorReplacementTaskCannotRefundRepair(t *testing.T) {
	for _, phase := range []string{repositoryMonitorRepairPhaseFailed, repositoryMonitorRepairPhaseQueued} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, _ := repositoryMonitorInventoryTestObjects("replacement-repair")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
			job := &store.RepairJob{ID: "repair-job", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: repositoryMonitorCommandIntentFix, Phase: phase, TaskName: "refused-repair"}
			replacement := repositoryMonitorRefusedRepairTask(monitor.Namespace, "policy-command")
			original := replacement.DeepCopy()
			now := metav1.Now()
			original.Status.StartTime = &now
			require.NoError(t, db.CreateRepairJob(ctx, job))
			mutation := &store.GitHubMutationRecord{
				ID: repositoryMonitorRepairPushMutationID(job.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Operation: pushBranchAction,
			}
			require.NoError(t, db.CreateGitHubMutationRecord(ctx, mutation))
			scheme := runtime.NewScheme()
			require.NoError(t, corev1alpha1.AddToScheme(scheme))
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Store: db}
			created, err := r.createOrRecoverRepositoryMonitorRepairTask(ctx, monitor, job, mutation, original)
			require.NoError(t, err)
			require.Equal(t, 1, created)
			assertCharged := func() {
				t.Helper()
				_, countPR, countHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, pr.HeadRepo, pr, "", job.Intent)
				require.NoError(t, err)
				require.Equal(t, 1, countPR)
				require.Equal(t, 1, countHead)
			}
			assertCharged()
			require.NoError(t, r.Delete(ctx, original))
			assertCharged()
			replacement.UID = "replacement-task"
			require.NoError(t, r.Create(ctx, replacement))
			assertCharged()
			ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
			require.NoError(t, err)
			require.Equal(t, phase == repositoryMonitorRepairPhaseQueued, ingested)
			assertCharged()
			state, err := r.repositoryMonitorRepairStateForHead(ctx, monitor, pr.Number, pr.HeadSHA)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, state)
		})
	}
}

func TestRepositoryMonitorAutomaticRepairRetriesAfterRepairerCorrection(t *testing.T) {
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("retry-refused-repair")
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Repair.MaxRepairsPerHead = new(int32(1))
	agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "repairer", Namespace: monitor.Namespace, UID: "repairer-uid", Generation: 1}}
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: agent.Name}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, agent).Build(), Store: db}
	r.HTTPClient = &http.Client{Transport: controlReadinessHTTPTransport(func(req *http.Request) (*http.Response, error) {
		body := `{"total_count":0,"statuses":[]}`
		if strings.HasSuffix(req.URL.Path, "/check-runs") {
			body = `{"total_count":1,"check_runs":[{"id":1,"name":"tests","status":"completed","conclusion":"failure"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	pr := repositoryMonitorPullRequest{Number: 31, HeadSHA: "head", State: "open", HeadRepo: "orka-agents/orka"}
	item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
	tryRepair := func(want bool) {
		t.Helper()
		handled, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item)
		require.NoError(t, err)
		require.Equal(t, want, handled)
	}
	filter := store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Status: repositoryMonitorCommandAccepted}
	tryRepair(true)
	commands, _, err := db.ListCommandEvents(ctx, filter)
	require.NoError(t, err)
	require.Len(t, commands, 1)
	command := commands[0]
	command.Status = repositoryMonitorCommandProcessed
	require.NoError(t, db.UpdateCommandEvent(ctx, &command))
	job := &store.RepairJob{ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: command.Intent, Phase: repositoryMonitorRepairPhaseFailed,
		TaskName: "refused-repair", LastError: repairbudget.PreStartFailureReason}
	require.NoError(t, db.CreateRepairJob(ctx, job))
	require.NoError(t, db.CreateGitHubMutationRecord(ctx, &store.GitHubMutationRecord{
		ID: repositoryMonitorRepairPushMutationID(job.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Operation: pushBranchAction, RequestDigest: repositoryMonitorRepairTaskDigest(repositoryMonitorRefusedRepairTask(monitor.Namespace, command.ID)),
	}))
	item.RepairState = repositoryMonitorRepairPhaseFailed
	tryRepair(false)
	agent.Generation++
	agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex}
	require.NoError(t, r.Update(ctx, agent))
	tryRepair(true)
	commands, _, err = db.ListCommandEvents(ctx, filter)
	require.NoError(t, err)
	require.Len(t, commands, 1)
	require.NotEqual(t, command.ID, commands[0].ID)
}

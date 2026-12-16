package controller

import (
	"context"
	"io"
	"net/http"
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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type repairInfraFixture struct {
	t        *testing.T
	ctx      context.Context
	r        *RepositoryMonitorReconciler
	monitor  *corev1alpha1.RepositoryMonitor
	db       store.RepositoryMonitorStore
	pr       repositoryMonitorPullRequest
	policyOf *store.CommandEvent
}

func newRepairInfraFixture(t *testing.T, name string, tasks ...*corev1alpha1.Task) *repairInfraFixture {
	t.Helper()
	objects := make([]runtime.Object, 0, len(tasks))
	for _, task := range tasks {
		objects = append(objects, task)
	}
	r, monitor, db, _ := repositoryMonitorPreflightTestFixture(t, name, func(m *corev1alpha1.RepositoryMonitor) {
		limit := int32(2)
		m.Spec.Repair.MaxRepairsPerPR, m.Spec.Repair.MaxRepairsPerHead = &limit, &limit
	}, objects...)
	return &repairInfraFixture{
		t: t, ctx: context.Background(), r: r, monitor: monitor, db: db,
		pr:       repositoryMonitorPullRequest{Number: 7, State: "open", HeadSHA: "head7", HeadBranch: "fix/infra", BaseBranch: "main", HeadRepo: "orka-agents/orka"},
		policyOf: &store.CommandEvent{ID: "cmd-policy-next", Source: repositoryMonitorControllerPolicySource, Intent: repositoryMonitorCommandIntentFix},
	}
}

func repairInfraTask(namespace, name, commandID string, edit func(*corev1alpha1.TaskStatus)) *corev1alpha1.Task {
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: types.UID("uid-" + name),
			Annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: commandID},
		},
		Status: corev1alpha1.TaskStatus{
			Phase: corev1alpha1.TaskPhaseFailed, Attempts: 1,
			Execution: &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
				Attempt: 1, PromptID: "prompt-" + name, Reason: "PromptFailed", Message: "prompt failed",
			},
			Delivery: &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
			},
		},
	}
	if edit != nil {
		edit(&task.Status)
	}
	return task
}

func repairRuntimeLostBeforeAcceptance(status *corev1alpha1.TaskStatus) {
	status.Execution.Reason = corev1alpha1.TaskExecutionReasonRuntimeLost
	status.Execution.Message = "ACP adapter could not resume while idle; prompt was not accepted"
}

func repairAcceptedPromptOutcomeUnknown(status *corev1alpha1.TaskStatus) {
	status.Execution.State, status.Execution.Outcome = corev1alpha1.TaskExecutionStateOutcomeUnknown, corev1alpha1.TaskExecutionOutcomeOutcomeUnknown
	status.Execution.Reason = corev1alpha1.TaskExecutionReasonRuntimeLost
	status.Execution.Message = "accepted prompt outcome is unknown"
}

func (f *repairInfraFixture) seedQueuedRepair(index string, task *corev1alpha1.Task, completedAt time.Time) *store.RepairJob {
	f.t.Helper()
	command := &store.CommandEvent{
		ID: "policy-command-" + index, CommentID: "comment-" + index, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: f.pr.Number, HeadSHA: f.pr.HeadSHA, Source: repositoryMonitorControllerPolicySource,
		Intent: repositoryMonitorCommandIntentFix, Status: repositoryMonitorCommandProcessed, CreatedAt: completedAt.Add(-time.Minute),
	}
	require.NoError(f.t, f.db.CreateCommandEvent(f.ctx, command))
	return f.seedQueuedRepairForCommand(command, task)
}

func (f *repairInfraFixture) seedQueuedRepairForCommand(command *store.CommandEvent, task *corev1alpha1.Task) *store.RepairJob {
	f.t.Helper()
	job := &store.RepairJob{
		ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
		PRNumber: f.pr.Number, HeadSHA: f.pr.HeadSHA, Intent: command.Intent, Source: command.Source,
		Phase: repositoryMonitorRepairPhaseQueued, TaskName: task.Name, CreatedAt: command.CreatedAt,
	}
	require.NoError(f.t, f.db.CreateRepairJob(f.ctx, job))
	require.NoError(f.t, f.db.CreateGitHubMutationRecord(f.ctx, &store.GitHubMutationRecord{
		ID: repositoryMonitorRepairPushMutationID(job.ID), CommandEventID: command.ID, MonitorNamespace: f.monitor.Namespace,
		MonitorName: f.monitor.Name, Operation: pushBranchAction, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: f.pr.Number,
		TargetSHA: f.pr.HeadSHA, Status: repositoryMonitorRunPhaseQueued, RequestDigest: repositoryMonitorRepairTaskDigest(task),
	}))
	return job
}

func (f *repairInfraFixture) policy() (string, int, int) {
	f.t.Helper()
	reason, countPR, countHead, err := f.r.repositoryMonitorRepairPolicy(f.ctx, f.monitor, f.pr.HeadRepo, f.pr, "next-job", repositoryMonitorCommandIntentFix)
	require.NoError(f.t, err)
	return reason, countPR, countHead
}

func TestRepositoryMonitorRepairFailureClassesChargeBudgetPerClass(t *testing.T) {
	infra := func(reason string, state corev1alpha1.TaskExecutionState) func(*corev1alpha1.TaskStatus) {
		return func(status *corev1alpha1.TaskStatus) {
			status.Execution.State, status.Execution.Outcome = state, corev1alpha1.TaskExecutionOutcome(state)
			status.Execution.Reason = corev1alpha1.TaskExecutionReason(reason)
		}
	}
	deliveryBlocked := func(status *corev1alpha1.TaskStatus) {
		status.Execution.State, status.Execution.Outcome = corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskExecutionOutcomeSucceeded
		status.Execution.Reason = ""
		status.Delivery = &corev1alpha1.TaskDeliveryStatus{
			State: corev1alpha1.TaskDeliveryStateCredentialBlocked, Outcome: corev1alpha1.TaskDeliveryOutcomeCredentialBlocked,
		}
	}
	tests := []struct {
		name      string
		edit      func(*corev1alpha1.TaskStatus)
		wantClass string
	}{
		{name: "runtime lost before prompt acceptance", edit: repairRuntimeLostBeforeAcceptance, wantClass: repairbudget.InfrastructureClassRuntimeLost},
		{name: "workspace provisioning failed", edit: infra("WorkspaceFailed", corev1alpha1.TaskExecutionStateFailed), wantClass: repairbudget.InfrastructureClassWorkspaceFailed},
		{name: "credential blocked at execution", edit: infra("CredentialBlocked", corev1alpha1.TaskExecutionStateFailed), wantClass: repairbudget.InfrastructureClassCredentialBlocked},
		{name: "identity unavailable", edit: infra("IdentityUnavailable", corev1alpha1.TaskExecutionStateFailed), wantClass: repairbudget.InfrastructureClassIdentityUnavailable},
		{name: "credential broker refused publication", edit: deliveryBlocked, wantClass: repairbudget.InfrastructureClassCredentialBlocked},
		{name: "prompt failed without a failure class", edit: nil},
		{name: "unknown execution reason", edit: infra("SomethingNew", corev1alpha1.TaskExecutionStateFailed)},
		{name: "delivery conflict", edit: func(status *corev1alpha1.TaskStatus) {
			status.Delivery = &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
			}
		}},
		{name: "runtime lost after publication started", edit: func(status *corev1alpha1.TaskStatus) {
			repairRuntimeLostBeforeAcceptance(status)
			status.Delivery = &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, Outcome: corev1alpha1.TaskDeliveryOutcomePublicationOutcomeUnknown,
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC()
			task := repairInfraTask("default", "repair-task", "policy-command-1", test.edit)
			f := newRepairInfraFixture(t, "infra-class", task)
			task.Namespace = f.monitor.Namespace
			job := f.seedQueuedRepair("1", task, now)
			ingested, err := f.r.ingestCompletedRepositoryMonitorRepairTasks(f.ctx, f.monitor)
			require.NoError(t, err)
			require.True(t, ingested)

			persisted, err := f.db.GetRepairJob(f.ctx, f.monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, persisted.Phase)
			policyReason, countPR, countHead := f.policy()
			require.Empty(t, policyReason)
			events, _, err := f.db.ListMonitorEvents(f.ctx, store.MonitorEventFilter{Namespace: f.monitor.Namespace, MonitorName: f.monitor.Name, EventType: repositoryMonitorRepairInfrastructureFailureEvent})
			require.NoError(t, err)
			action, err := f.db.GetWorkAction(f.ctx, f.monitor.Namespace, store.RepositoryMonitorWorkActionID("policy-command-1", store.RepositoryMonitorDesiredActionForIntent(repositoryMonitorCommandIntentFix)))
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorWorkActionStatusFailed, action.Status)

			if test.wantClass == "" {
				require.Equal(t, 1, countPR, "an unclassified failure is charged")
				require.Equal(t, 1, countHead)
				require.Empty(t, events)
				require.NotContains(t, persisted.LastError, repairbudget.InfrastructureFailureReasonPrefix)
				return
			}
			require.Zero(t, countPR)
			require.Zero(t, countHead)
			require.Equal(t, repairbudget.InfrastructureFailureReason(test.wantClass), persisted.LastError)
			require.Equal(t, persisted.LastError, action.Error)
			require.Len(t, events, 1)
			require.JSONEq(t, `{"failureClass":"`+test.wantClass+`"}`, events[0].MetadataJSON)

			backoff, _, _, err := f.r.repositoryMonitorRepairPreflight(f.ctx, f.monitor, "orka-agents/orka", f.pr,
				&store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: f.pr.Number, HeadSHA: f.pr.HeadSHA},
				f.policyOf, "repair-next", repositoryMonitorCommandIntentFix, time.Now())
			require.NoError(t, err)
			require.False(t, backoff.Allowed)
			require.Equal(t, repairFailureClassRepairBackoff, backoff.FailureClass)
			require.True(t, backoff.Retryable)
		})
	}
}

func TestRepositoryMonitorRepairInfrastructureFailuresStopAtCap(t *testing.T) {
	spec := corev1alpha1.RepositoryMonitorSpec{}
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	infraJob := func(i int) store.RepairJob {
		at := base.Add(time.Duration(i) * time.Minute)
		return store.RepairJob{
			ID: "repair-infra-" + string(rune('a'+i)), HeadSHA: "head", Phase: repositoryMonitorRepairPhaseFailed,
			LastError: repairbudget.InfrastructureFailureReason(repairbudget.InfrastructureClassRuntimeLost), CompletedAt: &at,
		}
	}
	meritJob := func(i int) store.RepairJob {
		at := base.Add(time.Duration(i) * time.Minute)
		return store.RepairJob{ID: "repair-merit-" + string(rune('a'+i)), HeadSHA: "head", Phase: repositoryMonitorRepairPhaseFailed, LastError: "task ended in phase Failed", CompletedAt: &at}
	}
	tests := []struct {
		name            string
		jobs            []store.RepairJob
		wantInfra       int
		wantMerit       int
		wantParked      bool
		wantBackingOff  bool
		wantDelayAtMost time.Duration
	}{
		{name: "one infra failure backs off", jobs: []store.RepairJob{infraJob(0)}, wantInfra: 1, wantBackingOff: true},
		{name: "infra failures below the cap do not park", jobs: []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3), infraJob(4)}, wantInfra: 5, wantBackingOff: true},
		{name: "infra cap parks a persistent outage", jobs: []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3), infraJob(4), infraJob(5), infraJob(6)}, wantInfra: 6, wantParked: true},
		{name: "infra cap includes failures before a merit failure", jobs: []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3), infraJob(4), meritJob(5), infraJob(6)}, wantInfra: 6, wantMerit: 1, wantParked: true},
		{name: "infra failures do not count as merit failures", jobs: []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3)}, wantInfra: 4, wantBackingOff: true},
		{name: "merit failures still park at three", jobs: []store.RepairJob{meritJob(0), meritJob(1), meritJob(2)}, wantMerit: 3, wantParked: true},
		{name: "mixed failures keep separate counters", jobs: []store.RepairJob{meritJob(0), infraJob(1), meritJob(2), infraJob(3)}, wantInfra: 2, wantMerit: 2, wantBackingOff: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := repositoryMonitorRepairFailureStateFromJobs(spec, test.jobs, "head", "", time.Time{})
			require.Equal(t, test.wantInfra, state.InfrastructureFailures)
			require.Equal(t, test.wantMerit, state.ConsecutiveFailures)
			require.Equal(t, test.wantParked, state.parked())
			justAfter := state.LastFailureAt.Add(time.Second)
			require.Equal(t, test.wantBackingOff, state.backingOff(justAfter))
			require.False(t, state.backingOff(state.NextAttemptAt.Add(time.Second)))
		})
	}

	t.Run("backoff grows with consecutive infra failures and stays capped", func(t *testing.T) {
		var previous time.Duration
		for failures := 1; failures <= 5; failures++ {
			jobs := make([]store.RepairJob, 0, failures)
			for i := range failures {
				jobs = append(jobs, infraJob(i))
			}
			state := repositoryMonitorRepairFailureStateFromJobs(spec, jobs, "head", "", time.Time{})
			delay := state.NextAttemptAt.Sub(state.LastFailureAt)
			require.Greater(t, delay, previous)
			require.LessOrEqual(t, delay, repositoryMonitorRepairDefaultMaxBackoff)
			previous = delay
		}
	})

	t.Run("switching failure classes keeps growing the backoff", func(t *testing.T) {
		jobs := []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3), meritJob(4)}
		before := repositoryMonitorRepairFailureStateFromJobs(spec, jobs[:len(jobs)-1], "head", "", time.Time{})
		after := repositoryMonitorRepairFailureStateFromJobs(spec, jobs, "head", "", time.Time{})
		require.False(t, after.parked())
		require.Greater(t, after.NextAttemptAt.Sub(after.LastFailureAt), before.NextAttemptAt.Sub(before.LastFailureAt))
	})

	t.Run("a success clears infra failures", func(t *testing.T) {
		success := base.Add(time.Hour)
		jobs := []store.RepairJob{infraJob(0), infraJob(1), {ID: "repair-ok", HeadSHA: "head", Phase: repositoryMonitorRepairPhaseSucceeded, CompletedAt: &success}}
		state := repositoryMonitorRepairFailureStateFromJobs(spec, jobs, "head", "", time.Time{})
		require.Zero(t, state.InfrastructureFailures)
		require.False(t, state.parked())
	})

	t.Run("an explicit command clears a parked outage", func(t *testing.T) {
		jobs := []store.RepairJob{infraJob(0), infraJob(1), infraJob(2), infraJob(3), infraJob(4), infraJob(5)}
		state := repositoryMonitorRepairFailureStateFromJobs(spec, jobs, "head", "", base.Add(time.Hour))
		require.False(t, state.parked())
		require.Zero(t, state.totalFailures())
	})

	t.Run("a failure on another head is ignored", func(t *testing.T) {
		job := infraJob(0)
		job.HeadSHA = "other"
		state := repositoryMonitorRepairFailureStateFromJobs(spec, []store.RepairJob{job}, "head", "", time.Time{})
		require.Zero(t, state.totalFailures())
	})
}

func TestRepositoryMonitorLegacyInfrastructureFailuresStopConsumingHeadBudget(t *testing.T) {
	now := time.Now().UTC()
	infraTaskA := repairInfraTask("default", "repair-task-a", "policy-command-a", repairRuntimeLostBeforeAcceptance)
	infraTaskB := repairInfraTask("default", "repair-task-b", "policy-command-b", repairRuntimeLostBeforeAcceptance)
	meritTask := repairInfraTask("default", "repair-task-c", "policy-command-c", nil)
	f := newRepairInfraFixture(t, "infra-legacy", infraTaskA, infraTaskB, meritTask)
	headLimit, prLimit := int32(2), int32(5)
	f.monitor.Spec.Repair.MaxRepairsPerHead, f.monitor.Spec.Repair.MaxRepairsPerPR = &headLimit, &prLimit

	jobs := make([]*store.RepairJob, 0, 2)
	for index, task := range []*corev1alpha1.Task{infraTaskA, infraTaskB} {
		task.Namespace = f.monitor.Namespace
		completedAt := now.Add(-time.Duration(3-index) * time.Hour)
		job := f.seedQueuedRepair(string(rune('a'+index)), task, completedAt)
		job.Phase, job.LastError, job.CompletedAt = repositoryMonitorRepairPhaseFailed, "task ended in phase Failed", &completedAt
		require.NoError(t, f.db.UpdateRepairJob(f.ctx, job))
		jobs = append(jobs, job)
	}
	policyReason, countPR, countHead := f.policy()
	require.Empty(t, policyReason, "Failed repairs whose Tasks show an infrastructure failure no longer exhaust the head budget")
	require.Zero(t, countPR)
	require.Zero(t, countHead)
	for _, job := range jobs {
		persisted, err := f.db.GetRepairJob(f.ctx, f.monitor.Namespace, job.ID)
		require.NoError(t, err)
		require.Equal(t, repairbudget.InfrastructureFailureReason(repairbudget.InfrastructureClassRuntimeLost), persisted.LastError)
	}

	meritTask.Namespace = f.monitor.Namespace
	completedAt := now.Add(-time.Hour)
	merit := f.seedQueuedRepair("c", meritTask, completedAt)
	merit.Phase, merit.LastError, merit.CompletedAt = repositoryMonitorRepairPhaseFailed, "task ended in phase Failed", &completedAt
	require.NoError(t, f.db.UpdateRepairJob(f.ctx, merit))
	_, _, countHead = f.policy()
	require.Equal(t, 1, countHead, "a repair that failed on its merits still consumes the head budget")

	meritTwo := repairInfraTask(f.monitor.Namespace, "repair-task-d", "policy-command-d", nil)
	require.NoError(t, f.r.Create(f.ctx, meritTwo))
	secondAt := now.Add(-30 * time.Minute)
	second := f.seedQueuedRepair("d", meritTwo, secondAt)
	second.Phase, second.LastError, second.CompletedAt = repositoryMonitorRepairPhaseFailed, "task ended in phase Failed", &secondAt
	require.NoError(t, f.db.UpdateRepairJob(f.ctx, second))
	policyReason, _, countHead = f.policy()
	require.Equal(t, repositoryMonitorRepairHeadBudgetReason, policyReason)
	require.Equal(t, 2, countHead)
}

func TestRepositoryMonitorInfrastructureFailureWithoutTaskEvidenceStaysCharged(t *testing.T) {
	f := newRepairInfraFixture(t, "infra-gone")
	now := time.Now().UTC()
	job := &store.RepairJob{
		ID: "repair-gone", MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, PRNumber: f.pr.Number, HeadSHA: f.pr.HeadSHA,
		Intent: repositoryMonitorCommandIntentFix, Source: repositoryMonitorControllerPolicySource, Phase: repositoryMonitorRepairPhaseFailed,
		LastError: "task ended in phase Failed", TaskName: "deleted-task", CompletedAt: &now,
	}
	require.NoError(t, f.db.CreateRepairJob(f.ctx, job))
	_, _, countHead := f.policy()
	require.Equal(t, 1, countHead, "without evidence of the failure class the repair is charged")
}

func TestRepositoryMonitorForgedInfrastructureReasonDoesNotExemptUnknownClass(t *testing.T) {
	f := newRepairInfraFixture(t, "infra-forged")
	now := time.Now().UTC()
	job := &store.RepairJob{
		ID: "repair-forged", MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, PRNumber: f.pr.Number, HeadSHA: f.pr.HeadSHA,
		Intent: repositoryMonitorCommandIntentFix, Source: repositoryMonitorControllerPolicySource, Phase: repositoryMonitorRepairPhaseFailed,
		LastError: repairbudget.InfrastructureFailureReasonPrefix + "not_a_class", CompletedAt: &now,
	}
	require.NoError(t, f.db.CreateRepairJob(f.ctx, job))
	_, _, countHead := f.policy()
	require.Equal(t, 1, countHead)
}

func TestRepositoryMonitorLegacyUnknownRepairOutcomeStaysCharged(t *testing.T) {
	for _, legacyError := range []string{"task ended in phase Failed", repairbudget.InfrastructureFailureReason(repairbudget.InfrastructureClassRuntimeLost)} {
		t.Run(legacyError, func(t *testing.T) {
			now := time.Now().UTC()
			task := repairInfraTask("default", "repair-task", "policy-command-a", repairAcceptedPromptOutcomeUnknown)
			fixture := newRepairInfraFixture(t, "legacy-unknown", task)
			job := fixture.seedQueuedRepair("a", task, now)
			job.Phase, job.LastError, job.CompletedAt = repositoryMonitorRepairPhaseFailed, legacyError, &now
			require.NoError(t, fixture.db.UpdateRepairJob(fixture.ctx, job))
			reason, countPR, countHead := fixture.policy()
			require.Empty(t, reason)
			require.Equal(t, 1, countPR)
			require.Equal(t, 1, countHead)
			persisted, err := fixture.db.GetRepairJob(fixture.ctx, fixture.monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, persisted.LastError)
		})
	}
}

func TestRepositoryMonitorAutomaticRepairRetriesOnlyDefinitiveRuntimeLoss(t *testing.T) {
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("retry-infra-repair")
	monitor.Spec.Repair.Enabled = true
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
	fixture := &repairInfraFixture{t: t, ctx: ctx, r: r, monitor: monitor, db: db, pr: pr}
	item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
	filter := store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Status: repositoryMonitorCommandAccepted}
	seen := map[string]struct{}{}
	for attempt := 1; attempt <= 4; attempt++ {
		handled, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item, false)
		require.NoError(t, err)
		require.True(t, handled, "attempt %d must schedule a repair", attempt)
		commands, _, err := db.ListCommandEvents(ctx, filter)
		require.NoError(t, err)
		require.Len(t, commands, 1, "attempt %d", attempt)
		command := commands[0]
		require.NotContains(t, seen, command.ID, "attempt %d reused the command of an earlier attempt", attempt)
		seen[command.ID] = struct{}{}

		command.Status = repositoryMonitorCommandProcessed
		require.NoError(t, db.UpdateCommandEvent(ctx, &command))
		edit, wantReason := repairRuntimeLostBeforeAcceptance, repairbudget.InfrastructureFailureReason(repairbudget.InfrastructureClassRuntimeLost)
		if attempt == 4 {
			edit, wantReason = repairAcceptedPromptOutcomeUnknown, repairbudget.ExecutionOutcomeUnknownReason
		}
		task := repairInfraTask(monitor.Namespace, "runtime-lost-"+command.ID, command.ID, edit)
		require.NoError(t, r.Create(ctx, task))
		job := fixture.seedQueuedRepairForCommand(&command, task)
		ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
		require.NoError(t, err)
		require.True(t, ingested)
		persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
		require.NoError(t, err)
		require.Equal(t, wantReason, persisted.LastError)
		failedAt := time.Now().Add(-time.Duration(5-attempt) * 3 * time.Hour)
		persisted.CompletedAt = &failedAt
		require.NoError(t, db.UpdateRepairJob(ctx, persisted))
		item.RepairState = repositoryMonitorRepairPhaseFailed
	}
	for _, head := range []string{pr.HeadSHA, "new-head"} {
		pr.HeadSHA = head
		item = repositoryMonitorItemFromPullRequest(monitor, pr, nil)
		_, err := r.tryRepositoryMonitorAutomaticRepair(ctx, monitor, &store.MonitorRun{}, "orka-agents", "orka", pr, item, false)
		require.NoError(t, err)
		require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, item.SkipReason)
		commands, _, err := db.ListCommandEvents(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, commands)
	}
	operatorCommand := &store.CommandEvent{
		ID: "explicit-repair", CommentID: "explicit-repair", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Source: "api",
		Intent: repositoryMonitorCommandIntentFix, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now(),
	}
	gate, err := r.repositoryMonitorPreflightCheckFailureBackoff(ctx, monitor, pr, operatorCommand, "", time.Now())
	require.NoError(t, err)
	require.True(t, gate.Allowed)
	require.NoError(t, db.CreateCommandEvent(ctx, operatorCommand))
	gate, err = r.repositoryMonitorPreflightCheckFailureBackoff(ctx, monitor, pr, nil, "", time.Now())
	require.NoError(t, err)
	require.True(t, gate.Allowed)
}

func TestRepositoryMonitorExplicitRepairMustPostdateUnknownOutcome(t *testing.T) {
	task := repairInfraTask("default", "unknown-task", "policy-command-a", repairAcceptedPromptOutcomeUnknown)
	f := newRepairInfraFixture(t, "explicit-after-unknown", task)
	job := f.seedQueuedRepair("a", task, time.Now().Add(-time.Hour))
	ingested, err := f.r.ingestCompletedRepositoryMonitorRepairTasks(f.ctx, f.monitor)
	require.NoError(t, err)
	require.True(t, ingested)
	persisted, err := f.db.GetRepairJob(f.ctx, f.monitor.Namespace, job.ID)
	require.NoError(t, err)
	require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, persisted.LastError)
	settledAt := repositoryMonitorRepairJobSettledAt(persisted)

	command := func(id string, createdAt time.Time) *store.CommandEvent {
		return &store.CommandEvent{
			ID: id, CommentID: id, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
			Kind: repositoryMonitorPullRequestKind, Number: f.pr.Number, HeadSHA: f.pr.HeadSHA, Source: "api",
			Intent: repositoryMonitorCommandIntentFix, Status: repositoryMonitorCommandAccepted, CreatedAt: createdAt,
		}
	}
	gate, err := f.r.repositoryMonitorPreflightCheckFailureBackoff(f.ctx, f.monitor, f.pr, command("explicit-before", settledAt.Add(-time.Second)), "", time.Now())
	require.NoError(t, err)
	require.False(t, gate.Allowed)
	require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, gate.Reason)

	gate, err = f.r.repositoryMonitorPreflightCheckFailureBackoff(f.ctx, f.monitor, f.pr, command("explicit-after", settledAt.Add(time.Second)), "", time.Now())
	require.NoError(t, err)
	require.True(t, gate.Allowed)
}

func TestRepositoryMonitorStoppedRepairKeepsUnknownOutcome(t *testing.T) {
	task := repairInfraTask("default", "stopped-unknown-task", "policy-command-a", repairAcceptedPromptOutcomeUnknown)
	f := newRepairInfraFixture(t, "stopped-unknown", task)
	job := f.seedQueuedRepair("a", task, time.Now().Add(-time.Hour))
	desired := store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorRepairWorkflowActionKind(job.Intent))
	if desired == "" {
		desired = store.RepositoryMonitorDesiredActionForIntent(repositoryMonitorRepairWorkflowActionKind(job.Intent))
	}
	require.NotEmpty(t, desired)
	require.NoError(t, f.db.CreateWorkAction(f.ctx, &store.WorkAction{
		ID: store.RepositoryMonitorWorkActionID("policy-command-a", desired), MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
		CommandEventID: "policy-command-a", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: f.pr.Number, TargetSHA: f.pr.HeadSHA,
		Intent: job.Intent, DesiredAction: desired, Status: repositoryMonitorWorkActionStatusCancelled,
	}))
	ingested, err := f.r.ingestCompletedRepositoryMonitorRepairTasks(f.ctx, f.monitor)
	require.NoError(t, err)
	require.True(t, ingested)
	persisted, err := f.db.GetRepairJob(f.ctx, f.monitor.Namespace, job.ID)
	require.NoError(t, err)
	require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, persisted.LastError)

	f.pr.HeadSHA = "new-head"
	gate, err := f.r.repositoryMonitorPreflightCheckFailureBackoff(f.ctx, f.monitor, f.pr, f.policyOf, "", time.Now())
	require.NoError(t, err)
	require.False(t, gate.Allowed)
	require.Equal(t, repairbudget.ExecutionOutcomeUnknownReason, gate.Reason)
}

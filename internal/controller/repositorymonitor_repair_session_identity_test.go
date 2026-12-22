package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repairSessionRuntime      = "codex"
	repairSessionConfigDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	repairSessionNewDigest    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

type repairSessionIdentityStub struct {
	expected ACPSessionLineageExpectation
	err      error
	probes   []*corev1alpha1.Task
}

func (s *repairSessionIdentityStub) ExpectedSessionLineage(_ context.Context, probe *corev1alpha1.Task) (ACPSessionLineageExpectation, error) {
	s.probes = append(s.probes, probe)
	return s.expected, s.err
}

func (h *repairSessionHarness) seedLineage(name string, stub *repairSessionIdentityStub) {
	h.t.Helper()
	h.controls.lineages[name] = &store.SessionLineage{
		Namespace: h.monitor.Namespace, SessionName: name, RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest,
	}
	h.reconciler.SessionIdentity = stub
}

func TestRepositoryMonitorRepairRotatesSessionWhenConfigurationIdentityChanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	for name, expected := range map[string]ACPSessionLineageExpectation{
		"runtime profile or pool replaced": {RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest},
		"runtime identity changed":         {RuntimeIdentity: "claude", ConfigDigest: repairSessionConfigDigest},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRepairSessionHarness(t)
			names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
			h.seedSession(names[0], "session-0", head)
			stub := &repairSessionIdentityStub{expected: expected}
			h.seedLineage(names[0], stub)

			task, err := h.createRepair(head)
			require.NoError(t, err)
			require.Equal(t, names[1], task.Spec.SessionRef.Name, "the first Task after an identity change starts on a new Session")
			require.True(t, task.Spec.SessionRef.Create)
			require.False(t, h.sessionExists(names[0]), "the Session bound to the old identity is retired up front")
			require.Len(t, stub.probes, 1)
			require.Equal(t, names[0], stub.probes[0].Spec.SessionRef.Name)
			require.Equal(t, "repairer", stub.probes[0].Spec.AgentRef.Name)
			require.Equal(t, corev1alpha1.WorkspaceIntentWrite, stub.probes[0].Spec.Workspace.Intent)
		})
	}
}

func TestRepositoryMonitorRepairReusesSessionWhenConfigurationIdentityIsUnchanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	stub := &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest}}
	h.seedLineage(names[0], stub)

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(names[0]))
	require.Len(t, stub.probes, 1)
}

func TestRepositoryMonitorRepairKeepsSessionWhenIdentityCannotBeResolvedOrIsNotRecorded(t *testing.T) {
	head := strings.Repeat("a", 40)
	changed := ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest}

	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	stub := &repairSessionIdentityStub{expected: changed, err: errors.New("agent not found")}
	h.seedLineage(names[0], stub)
	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name, "an unresolvable identity leaves the after-failure retirement as the backstop")
	require.True(t, h.sessionExists(names[0]))

	h = newRepairSessionHarness(t)
	h.seedSession(names[0], "session-0", head)
	stub = &repairSessionIdentityStub{expected: changed}
	h.reconciler.SessionIdentity = stub
	task, err = h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name, "a Session that has no recorded lineage yet cannot mismatch")
	require.Empty(t, stub.probes)
}

func TestRepositoryMonitorRepairWaitsForActiveTurnBeforeRotatingChangedIdentity(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", head)
	h.seedLineage(name, &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest}})
	h.controls.leased[name] = true

	_, err := h.createRepair(head)
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.True(t, h.sessionExists(name))
	require.Zero(t, repositoryMonitorTestTaskCount(t, h.reconciler))
}

func TestRepositoryMonitorRepairKeepsAfterFailureRetirementWhenIdentityLooksUnchanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	h.seedLineage(names[0], &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest}})
	failed := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "previous-repair", Namespace: h.monitor.Namespace, Labels: map[string]string{
			labels.LabelRepositoryMonitor: labels.SelectorValue(h.monitor.Name),
			labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorPullRequestKind),
			labels.LabelGitHubNumber:      "31",
		}},
		Spec: corev1alpha1.TaskSpec{SessionRef: &corev1alpha1.SessionReference{Name: names[0], Create: true}},
	}
	require.NoError(t, h.env.kubeClient.Create(h.ctx, failed))
	failed.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed, Attempt: 1,
		Reason: corev1alpha1.TaskExecutionReason(repairbudget.ReasonSessionConfigurationMismatch),
	}}
	require.NoError(t, h.env.kubeClient.Update(h.ctx, failed))

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[1], task.Spec.SessionRef.Name)
	require.False(t, h.sessionExists(names[0]))
}

func TestRepositoryMonitorRepairWaitsForQueuedTaskBeforeRotating(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	queued, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], queued.Spec.SessionRef.Name)
	h.seedLineage(names[0], &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: "claude", ConfigDigest: repairSessionNewDigest}})
	h.reconciler.Client = repairSessionLaggingTaskCache{Client: h.env.kubeClient}
	h.reconciler.APIReader = h.env.kubeClient

	_, err = h.createRepair(head)
	require.ErrorIs(t, err, errRepositoryMonitorRepairSessionTaskPending)
	require.NotErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.ErrorContains(t, err, queued.Name)
	require.True(t, h.sessionExists(names[0]))

	queued.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, h.env.kubeClient.Update(h.ctx, queued))
	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[1], task.Spec.SessionRef.Name)
	require.False(t, h.sessionExists(names[0]))
}

func TestRepositoryMonitorRepairSessionTaskWaitDoesNotSpendHandoffBudget(t *testing.T) {
	ctx := t.Context()
	fixture := newHandoffRepairFixture(t, ctx)
	monitor, env := fixture.monitor, fixture.env
	name := repositoryMonitorRepairSessionNames(monitor, handoffRepairTestBranch)[0]
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, monitor.Namespace, name, "waiting-repair-session")
	fixture.reconciler.DurableControlStore = &repairSessionControls{
		DurableControlStore: fixture.reconciler.DurableControlStore,
		baselines: map[string]*store.VerifiedBranchBaseline{name: {
			RepositoryID: repairSessionRepository, Ref: "refs/heads/" + handoffRepairTestBranch, SHA: fixture.head,
		}},
	}
	queued := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "waiting-repair", Namespace: monitor.Namespace},
		Spec: corev1alpha1.TaskSpec{
			SessionRef: &corev1alpha1.SessionReference{Name: name, Create: true},
			Timeout:    &metav1.Duration{Duration: 2 * time.Hour},
		},
	}
	require.NoError(t, env.kubeClient.Create(ctx, queued))
	for range repositoryMonitorClaimHandoffMaxWaits {
		require.NoError(t, fixture.reconciler.createMonitorEvent(ctx, monitor, fixture.run.ID, "", 0, "", repositoryMonitorClaimHandoffEvent, "previous claim wait", nil))
	}

	run, delay, err := fixture.reconciler.executeClaimedMonitorRun(ctx, monitor, *fixture.run, "orka-agents", "orka")
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorClaimHandoffRetryDelay, delay)
	require.Equal(t, repositoryMonitorRunPhaseWaitingForSession, run.Phase)
	require.Nil(t, run.CompletedAt)
	require.Empty(t, run.Error)

	assertParkedRepairScheduleStatus(t, fixture, run)

	monitor.Spec.Schedule = "@every 1h"
	monitor.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Hour))
	schedule, err := ParseRepositoryMonitorSchedule(monitor)
	require.NoError(t, err)
	state := repositoryMonitorReconcileState{owner: "orka-agents", repository: "orka", schedule: schedule}
	repairAPI := fixture.reconciler.GitHubAPIBaseURL
	inventoryAPI := newRepositoryMonitorPullRequestInventoryServerWithAuth(t, "[]", "Bearer forge-token")
	t.Cleanup(inventoryAPI.Close)
	fixture.reconciler.GitHubAPIBaseURL = inventoryAPI.URL

	run.StartedAt = time.Now().Add(time.Hour)
	require.NoError(t, env.state.UpdateMonitorRun(ctx, run))
	_, err = fixture.reconciler.reconcileRepositoryMonitorRuns(ctx, monitor, state)
	require.NoError(t, err)
	scheduled, _, err := env.state.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "schedule"})
	require.NoError(t, err)
	require.Len(t, scheduled, 1)
	require.Equal(t, repositoryMonitorRunPhaseQueued, scheduled[0].Phase)

	_, err = fixture.reconciler.reconcileRepositoryMonitorRuns(ctx, monitor, state)
	require.NoError(t, err)
	inventory, err := env.state.GetMonitorRun(ctx, monitor.Namespace, scheduled[0].ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseSucceeded, inventory.Phase)
	waiting, err := env.state.GetMonitorRun(ctx, monitor.Namespace, run.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseWaitingForSession, waiting.Phase)
	require.True(t, waiting.StartedAt.Equal(run.StartedAt))

	fixture.reconciler.GitHubAPIBaseURL = repairAPI
	run.StartedAt = time.Now().Add(-time.Minute)
	require.NoError(t, env.state.UpdateMonitorRun(ctx, run))
	poll := &store.MonitorRun{ID: "workflow-poll", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Trigger: repositoryMonitorRunTriggerWorkflow, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now()}
	require.NoError(t, env.state.CreateMonitorRun(ctx, poll))
	_, err = fixture.reconciler.reconcileRepositoryMonitorRuns(ctx, monitor, state)
	require.NoError(t, err)
	waiting, err = env.state.GetMonitorRun(ctx, monitor.Namespace, run.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseWaitingForSession, waiting.Phase)
	require.True(t, waiting.StartedAt.After(run.StartedAt))
	_, err = env.state.GetSession(ctx, monitor.Namespace, name)
	require.NoError(t, err)
	storedPoll, err := env.state.GetMonitorRun(ctx, monitor.Namespace, poll.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseQueued, storedPoll.Phase)

	storedPoll.StartedAt = time.Now().Add(time.Hour)
	require.NoError(t, env.state.UpdateMonitorRun(ctx, storedPoll))
	waiting.StartedAt = time.Now().Add(-time.Minute)
	require.NoError(t, env.state.UpdateMonitorRun(ctx, waiting))
	queued.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, env.kubeClient.Update(ctx, queued))
	env.setAvailability(t, ctx, monitor.Namespace, fixture.publication.SessionUID, store.SessionAvailable)
	_, err = fixture.reconciler.reconcileRepositoryMonitorRuns(ctx, monitor, state)
	require.NoError(t, err)
	storedPoll, err = env.state.GetMonitorRun(ctx, monitor.Namespace, poll.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseQueued, storedPoll.Phase)
	jobs, _, err := env.state.ListRepairJobs(ctx, store.RepairJobFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: 31})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	repair := &corev1alpha1.Task{}
	require.NoError(t, env.kubeClient.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: jobs[0].TaskName}, repair))
	require.Equal(t, repositoryMonitorRepairSessionNames(monitor, handoffRepairTestBranch)[1], repair.Spec.SessionRef.Name)
}

func TestRepositoryMonitorRepairKeepsLastSessionWhenSuccessorNamesAreExhausted(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	last := names[len(names)-1]
	h.seedSession(last, "last-session", head)
	completions := make(map[string]*store.SessionCleanupCompletion, len(names)-1)
	for _, name := range names[:len(names)-1] {
		completions[name] = &store.SessionCleanupCompletion{SessionUID: name + "-uid"}
	}
	h.reconciler.SessionCleanupCompletions = &issuePublicationCleanupFences{completions: completions}
	stub := &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: "claude", ConfigDigest: repairSessionNewDigest}}
	h.seedLineage(last, stub)

	_, err := h.createRepair(head)
	require.ErrorIs(t, err, store.ErrConflict)
	require.ErrorContains(t, err, "no successor")
	require.True(t, h.sessionExists(last))

	stub.expected = ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest}
	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, last, task.Spec.SessionRef.Name)
}

func TestRepositoryMonitorRepairRotatesForClaimedIdentityBoundRepairer(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	h.seedLineage(names[0], nil)
	agent := bindingTestAgent()
	agent.Name = h.monitor.Spec.Agents.Repairer.Name
	identity := identityBoundTestAgent(agent.Name, testClaimGrantedAt.Add(-time.Minute))
	agent.Spec.Identity = identity.Spec.Identity
	agent.Spec.Runtime.Type = identity.Spec.Runtime.Type
	agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{"Read", "Edit", "Bash"}}
	agent.Spec.Runtime.DefaultAllowedTools = []string{"Read", "Edit", "Bash"}
	claimedAgent(agent)
	h.monitor.CreationTimestamp = metav1.NewTime(testClaimGrantedAt.Add(time.Minute))
	binder, _ := newBindingTestReconciler(t, agent, bindingTestNamespace(), h.monitor)
	binder.ACPRuntimeImages.Claude = "docker.io/example/claude@sha256:" + strings.Repeat("a", 64)
	binder.Identity = testIdentityConfig()
	h.reconciler.SessionIdentity = binder

	task, err := h.createRepair(head)
	require.NoError(t, err)
	task.CreationTimestamp = metav1.NewTime(testClaimGrantedAt.Add(time.Minute))
	require.NoError(t, binder.validateTaskAgentCompatibility(task, agent))
	_, err = binder.ExpectedSessionLineage(h.ctx, task)
	require.NoError(t, err)
	require.Equal(t, names[1], task.Spec.SessionRef.Name)
	require.False(t, h.sessionExists(names[0]))
}

func assertParkedRepairScheduleStatus(t *testing.T, fixture *handoffRepairFixture, run *store.MonitorRun) {
	t.Helper()
	ctx := t.Context()
	monitor := fixture.monitor.DeepCopy()
	for _, test := range []struct {
		suspended bool
		schedule  string
		phase     string
		reason    string
	}{
		{true, "@every 1h", repositoryMonitorPhaseSuspended, "Suspended"},
		{false, "invalid schedule", repositoryMonitorPhaseError, repositoryMonitorReasonInvalidSchedule},
	} {
		require.NoError(t, fixture.env.kubeClient.Get(ctx, fixture.request.NamespacedName, monitor))
		monitor.Spec.Suspend = &test.suspended
		monitor.Spec.Schedule = test.schedule
		require.NoError(t, fixture.env.kubeClient.Update(ctx, monitor))
		state := repositoryMonitorReconcileState{owner: "orka-agents", repository: "orka", suspended: test.suspended}
		state.schedule, state.scheduleErr = ParseRepositoryMonitorSchedule(monitor)
		for _, offset := range []time.Duration{time.Hour, -time.Minute} {
			run.StartedAt = time.Now().Add(offset)
			require.NoError(t, fixture.env.state.UpdateMonitorRun(ctx, run))
			result, err := fixture.reconciler.reconcileRepositoryMonitorRuns(ctx, monitor, state)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			waiting, err := fixture.env.state.GetMonitorRun(ctx, monitor.Namespace, run.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRunPhaseWaitingForSession, waiting.Phase)
			require.NoError(t, fixture.env.kubeClient.Get(ctx, fixture.request.NamespacedName, monitor))
			ready := meta.FindStatusCondition(monitor.Status.Conditions, conditionReasonReady)
			require.NotNil(t, ready)
			require.Equal(t, metav1.ConditionFalse, ready.Status)
			require.Equal(t, test.reason, ready.Reason)
			require.Equal(t, test.phase, monitor.Status.Phase)
			if offset < 0 {
				require.True(t, waiting.StartedAt.After(run.StartedAt))
				require.Equal(t, run.ID, monitor.Status.LastRunID)
			} else {
				require.True(t, waiting.StartedAt.Equal(run.StartedAt))
			}
		}
	}
	monitor.Spec.Suspend = fixture.monitor.Spec.Suspend
	monitor.Spec.Schedule = fixture.monitor.Spec.Schedule
	require.NoError(t, fixture.env.kubeClient.Update(ctx, monitor))
}

func TestRepositoryMonitorRepairKeepsSessionForIncompatibleRepairer(t *testing.T) {
	for reason, configure := range map[string]func(*corev1alpha1.Agent){
		"providerRef": func(agent *corev1alpha1.Agent) {
			agent.Spec.ProviderRef = &corev1alpha1.ProviderReference{Name: "provider"}
		},
		"model.provider": func(agent *corev1alpha1.Agent) {
			agent.Spec.Model = &corev1alpha1.ModelConfig{Provider: "openai"}
		},
	} {
		t.Run(reason, func(t *testing.T) {
			head := strings.Repeat("a", 40)
			harness := newRepairSessionHarness(t)
			name := repositoryMonitorRepairSessionNames(harness.monitor, repairSessionHeadBranch)[0]
			harness.seedSession(name, "session-0", head)
			harness.seedLineage(name, nil)
			agent := bindingTestAgent()
			agent.Name = harness.monitor.Spec.Agents.Repairer.Name
			configure(agent)
			binder, _ := newBindingTestReconciler(t, agent, bindingTestNamespace())
			harness.reconciler.SessionIdentity = binder

			task, err := harness.createRepair(head)
			require.NoError(t, err)
			require.Equal(t, name, task.Spec.SessionRef.Name)
			require.True(t, harness.sessionExists(name))
			_, err = binder.ExpectedSessionLineage(harness.ctx, task)
			require.ErrorContains(t, err, reason)
		})
	}
}

func TestRepositoryMonitorRepairKeepsSessionForIncompatibleTurnCeiling(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", head)
	h.seedLineage(name, nil)
	agent := bindingTestAgent()
	agent.Name = h.monitor.Spec.Agents.Repairer.Name
	agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{MaxTurns: new(int32(20))}
	binder, _ := newBindingTestReconciler(t, agent, bindingTestNamespace())
	h.reconciler.SessionIdentity = binder

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, name, task.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(name))
	_, err = binder.ExpectedSessionLineage(h.ctx, task)
	require.ErrorContains(t, err, "the task resolves to 50")
}

func TestRepositoryMonitorRepairKeepsSessionWhenEntraProxyCannotServeNewRepairer(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	h.seedLineage(names[0], nil)
	agent := bindingTestAgent()
	agent.Name = h.monitor.Spec.Agents.Repairer.Name
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeClaude
	binder, _ := newBindingTestReconciler(t, agent, bindingTestNamespace())
	binder.ACPRuntimeImages.Claude = "docker.io/example/claude@sha256:" + strings.Repeat("a", 64)
	binder.ACPProviderProxyEntraIdentity = "models"
	h.reconciler.SessionIdentity = binder

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(names[0]))

	binder.ACPProviderProxyEntraIdentity = ""
	expected, err := binder.ExpectedSessionLineage(h.ctx, task)
	require.NoError(t, err)
	require.Equal(t, "claude", expected.RuntimeIdentity)
}

func TestExpectedSessionLineageUsesExternalRuntimeUIDAndProfile(t *testing.T) {
	fixture := newExternalACPDispatchFixtureWithOptions(t, "new-runtime", testAgentRuntimeMCPPolicy(), externalACPDispatchFixtureOptions{
		profileTransform: func(profile *harnessv2.RuntimeProfile) {
			profile.WorkspaceIntent = harnessv2.WorkspaceIntentWrite
		},
		supportsPublicationFinalization: true,
	})
	probe := bindingTestTask()
	probe.Spec.AgentRef.Name = fixture.agent.Name
	probe.Spec.Workspace.Intent = corev1alpha1.WorkspaceIntentWrite
	probe.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "repair-session", Create: true}
	_, err := fixture.reconciler.ExpectedSessionLineage(t.Context(), probe)
	require.ErrorContains(t, err, "allowedTools")
	probe.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{}}
	expected, err := fixture.reconciler.ExpectedSessionLineage(t.Context(), probe)
	require.NoError(t, err)
	require.Equal(t, "runtimeRef:"+string(fixture.runtime.UID), expected.RuntimeIdentity)
	require.Equal(t, fixture.runtime.Spec.Capabilities.Profile.Digest, expected.ConfigDigest)
	require.False(t, expected.matches(repairSessionRuntime, expected.ConfigDigest))
	require.False(t, expected.matches("runtimeRef:old-runtime-uid", expected.ConfigDigest))
}

func TestRepositoryMonitorRepairIdentityProbeHonorsAllowedPaths(t *testing.T) {
	head := strings.Repeat("a", 40)
	changed := ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest}
	for name, test := range map[string]struct {
		allowedPaths []string
		wantRotation bool
	}{
		"valid patterns reach the probe":      {allowedPaths: []string{"internal/**"}, wantRotation: true},
		"malformed pattern keeps the Session": {allowedPaths: []string{"["}, wantRotation: false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRepairSessionHarness(t)
			h.monitor.Spec.IssueWorkflow.Implementation.AllowedPaths = test.allowedPaths
			names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
			h.seedSession(names[0], "session-0", head)
			stub := &repairSessionIdentityStub{expected: changed}
			h.seedLineage(names[0], stub)

			task, err := h.createRepair(head)
			require.NoError(t, err)
			if test.wantRotation {
				require.Equal(t, names[1], task.Spec.SessionRef.Name)
				require.Len(t, stub.probes, 1)
				require.Equal(t, test.allowedPaths, stub.probes[0].Spec.Workspace.AllowedPaths)
				require.True(t, stub.probes[0].Spec.Workspace.DenyRepositoryControlPaths)
				return
			}
			require.Equal(t, names[0], task.Spec.SessionRef.Name)
			require.True(t, h.sessionExists(names[0]))
			require.Empty(t, stub.probes)
		})
	}
}

func TestRepositoryMonitorRepairSessionTaskWaitBacksOffWithoutRepeatingRunStart(t *testing.T) {
	for name, test := range map[string]struct {
		waited time.Duration
		want   time.Duration
	}{
		"first wait uses the base delay": {waited: 0, want: repositoryMonitorClaimHandoffRetryDelay},
		"longer waits back off":          {waited: 4 * time.Minute, want: 2 * time.Minute},
		"backoff is capped":              {waited: time.Hour, want: repositoryMonitorRepairSessionWaitMaxDelay},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newHandoffRepairFixture(t, ctx)
			monitor, env := fixture.monitor, fixture.env
			sessionName := repositoryMonitorRepairSessionNames(monitor, handoffRepairTestBranch)[0]
			seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, monitor.Namespace, sessionName, "waiting-repair-session")
			fixture.reconciler.DurableControlStore = &repairSessionControls{
				DurableControlStore: fixture.reconciler.DurableControlStore,
				baselines: map[string]*store.VerifiedBranchBaseline{sessionName: {
					RepositoryID: repairSessionRepository, Ref: "refs/heads/" + handoffRepairTestBranch, SHA: fixture.head,
				}},
			}
			require.NoError(t, env.kubeClient.Create(ctx, &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "waiting-repair", Namespace: monitor.Namespace},
				Spec:       corev1alpha1.TaskSpec{SessionRef: &corev1alpha1.SessionReference{Name: sessionName, Create: true}},
			}))
			run := *fixture.run
			if test.waited > 0 {
				require.NoError(t, env.state.CreateMonitorEvent(ctx, &store.MonitorEvent{
					ID: "mevt-earlier-start", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID,
					EventType: repositoryMonitorRunStartedEvent, Summary: "Repository monitor run started", MetadataJSON: "{}",
					CreatedAt: time.Now().Add(-test.waited),
				}))
				run.Phase = repositoryMonitorRunPhaseWaitingForSession
				require.NoError(t, env.state.UpdateMonitorRun(ctx, &run))
			}

			waiting, delay, err := fixture.reconciler.executeClaimedMonitorRun(ctx, monitor, run, "orka-agents", "orka")
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRunPhaseWaitingForSession, waiting.Phase)
			require.InDelta(t, test.want.Seconds(), delay.Seconds(), 2)
			started, _, err := env.state.ListMonitorEvents(ctx, store.MonitorEventFilter{
				Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunStartedEvent,
			})
			require.NoError(t, err)
			require.Len(t, started, 1, "a resumed wait does not record another run start")
		})
	}
}

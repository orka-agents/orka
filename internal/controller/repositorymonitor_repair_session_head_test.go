package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	repairSessionHeadBranch = "feature-fix"
	repairSessionRepository = "github.com/orka-agents/orka"
)

type repairSessionControls struct {
	store.DurableControlStore
	baselines map[string]*store.VerifiedBranchBaseline
	leased    map[string]bool
	lineages  map[string]*store.SessionLineage
}

func (s *repairSessionControls) GetSessionControl(ctx context.Context, namespace, name string) (*store.SessionControl, error) {
	control, err := s.DurableControlStore.GetSessionControl(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	overlay := *control
	if baseline := s.baselines[name]; baseline != nil {
		overlay.VerifiedBaseline = baseline
	}
	if s.leased[name] {
		overlay.Lease = &store.SessionMutationLease{}
	}
	if lineage := s.lineages[name]; lineage != nil {
		overlay.Lineage = lineage
	}
	return &overlay, nil
}

type repairSessionHarness struct {
	t          *testing.T
	ctx        context.Context
	env        *issuePublicationHandoffEnv
	controls   *repairSessionControls
	monitor    *corev1alpha1.RepositoryMonitor
	reconciler *RepositoryMonitorReconciler
	commands   int
}

func newRepairSessionHarness(t *testing.T) *repairSessionHarness {
	t.Helper()
	ctx := t.Context()
	monitor, secret := repositoryMonitorInventoryTestObjects("repair-session-head")
	monitor.UID = "repair-session-monitor-uid"
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	env := newIssuePublicationHandoffEnv(t, ctx, repositoryMonitorControllerObjects(monitor, secret)...)
	controls := &repairSessionControls{
		DurableControlStore: env.controls,
		baselines:           map[string]*store.VerifiedBranchBaseline{},
		leased:              map[string]bool{},
		lineages:            map[string]*store.SessionLineage{},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL.Path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	reconciler := &RepositoryMonitorReconciler{
		Client: env.kubeClient, Scheme: env.kubeClient.Scheme(), Store: env.state, DurableControlStore: controls,
		SessionDeleter: env.manager, SessionCleanupCompletions: env.state, GitHubAPIBaseURL: server.URL,
	}
	return &repairSessionHarness{t: t, ctx: ctx, env: env, controls: controls, monitor: monitor, reconciler: reconciler}
}

func (h *repairSessionHarness) seedSession(name, uid, headSHA string) {
	h.t.Helper()
	seedIssuePublicationSession(h.t, h.ctx, h.env.state, h.env.controls, h.env.fence, h.monitor.Namespace, name, uid)
	if headSHA != "" {
		h.controls.baselines[name] = &store.VerifiedBranchBaseline{
			RepositoryID: repairSessionRepository, Ref: "refs/heads/" + repairSessionHeadBranch, SHA: headSHA,
		}
	}
}

func (h *repairSessionHarness) pullRequest(headSHA string) repositoryMonitorPullRequest {
	return repositoryMonitorPullRequest{
		Number: 31, HeadSHA: headSHA, BaseSHA: strings.Repeat("0", 40), HeadBranch: repairSessionHeadBranch,
		HeadRepo: "orka-agents/orka", BaseBranch: "main",
	}
}

func (h *repairSessionHarness) createRepair(headSHA string) (*corev1alpha1.Task, error) {
	h.t.Helper()
	h.commands++
	pr := h.pullRequest(headSHA)
	command := &store.CommandEvent{ID: "cmd-repair-session-" + strconv.Itoa(h.commands), Intent: repositoryMonitorCommandIntentFix, Source: "api"}
	item := &store.MonitorItem{MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "31", Number: 31, HeadSHA: headSHA}
	run := &store.MonitorRun{ID: "run-repair-session-" + strconv.Itoa(h.commands)}
	_, _, err := h.reconciler.createRepositoryMonitorRepairTaskWithEvidence(h.ctx, h.monitor, run, command, "orka-agents", "orka", pr, item, 1, 1)
	if err != nil {
		return nil, err
	}
	task := &corev1alpha1.Task{}
	require.NoError(h.t, h.env.kubeClient.Get(h.ctx, types.NamespacedName{Namespace: h.monitor.Namespace, Name: repositoryMonitorRepairTaskName(h.monitor, pr, command)}, task))
	return task, nil
}

func (h *repairSessionHarness) sessionExists(name string) bool {
	h.t.Helper()
	_, err := h.env.controls.GetSessionControl(h.ctx, h.monitor.Namespace, name)
	return err == nil
}

func TestRepositoryMonitorRepairStartsNewSessionWhenHeadMoved(t *testing.T) {
	headA, headB, headC := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", headA)

	reused, err := h.createRepair(headA)
	require.NoError(t, err)
	require.Equal(t, names[0], reused.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(names[0]), "a repair of an unmoved head keeps its Session")
	reused.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, h.env.kubeClient.Update(h.ctx, reused))

	moved, err := h.createRepair(headB)
	require.NoError(t, err)
	require.Equal(t, names[1], moved.Spec.SessionRef.Name)
	require.True(t, moved.Spec.SessionRef.Create)
	require.False(t, moved.Spec.SessionRef.Append)
	require.Equal(t, headB, moved.Spec.Workspace.ExpectedRemoteSHA)
	require.Equal(t, headB, moved.Spec.Workspace.Ref)
	require.False(t, h.sessionExists(names[0]), "the Session that held the old head is retired")

	h.seedSession(names[1], "session-1", headB)
	moved.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, h.env.kubeClient.Update(h.ctx, moved))
	again, err := h.createRepair(headC)
	require.NoError(t, err)
	require.Equal(t, names[2], again.Spec.SessionRef.Name)
	require.Equal(t, headC, again.Spec.Workspace.ExpectedRemoteSHA)
	require.False(t, h.sessionExists(names[1]))
}

func TestRepositoryMonitorRepairKeepsSessionOfCurrentHeadAndForeignBaselines(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", head)
	h.controls.baselines[name].Ref = "refs/heads/another-branch"

	task, err := h.createRepair(strings.Repeat("b", 40))
	require.NoError(t, err)
	require.Equal(t, name, task.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(name))
}

func TestRepositoryMonitorRepairWaitsForActiveSessionTurnBeforeRetiring(t *testing.T) {
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", strings.Repeat("a", 40))
	h.controls.leased[name] = true

	_, err := h.createRepair(strings.Repeat("b", 40))
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.True(t, h.sessionExists(name))
	require.Zero(t, repositoryMonitorTestTaskCount(t, h.reconciler))

	h.controls.leased[name] = false
	task, err := h.createRepair(strings.Repeat("b", 40))
	require.NoError(t, err)
	require.NotEqual(t, name, task.Spec.SessionRef.Name)
	require.False(t, h.sessionExists(name))
}

func TestRepositoryMonitorRepairStartsNewSessionWhenRepairerConfigurationChanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	previous := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "previous-repair", Namespace: h.monitor.Namespace, Labels: map[string]string{
			labels.LabelRepositoryMonitor: labels.SelectorValue(h.monitor.Name),
			labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorPullRequestKind),
			labels.LabelGitHubNumber:      "31",
		}},
		Spec: corev1alpha1.TaskSpec{SessionRef: &corev1alpha1.SessionReference{Name: names[0], Create: true}},
	}
	previous.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending}
	require.NoError(t, h.env.kubeClient.Create(h.ctx, previous))

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name, "a Session without a rejected configuration is reused")
	require.NoError(t, h.env.kubeClient.Delete(h.ctx, task))

	previous.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed, Attempt: 1,
		Reason: corev1alpha1.TaskExecutionReason(repairbudget.ReasonSessionConfigurationMismatch),
	}}
	require.NoError(t, h.env.kubeClient.Update(h.ctx, previous))
	task, err = h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[1], task.Spec.SessionRef.Name)
	require.Equal(t, head, task.Spec.Workspace.ExpectedRemoteSHA)
	require.False(t, h.sessionExists(names[0]))
}

func TestRepositoryMonitorRepairSessionNamesAreBounded(t *testing.T) {
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	require.Len(t, names, repositoryMonitorRepairSessionGenerations)
	require.Equal(t, repositoryMonitorPublicationSessionName(h.monitor, repairSessionHeadBranch), names[0])
	require.Equal(t, repositoryMonitorRetiredRepairSessionName(h.monitor, repairSessionHeadBranch), names[1])
	seen := map[string]struct{}{}
	for _, name := range names {
		require.NotContains(t, seen, name)
		seen[name] = struct{}{}
	}
	fences := &issuePublicationCleanupFences{intents: map[string]bool{}, completions: map[string]*store.SessionCleanupCompletion{}}
	for _, name := range names {
		fences.completions[name] = &store.SessionCleanupCompletion{Namespace: h.monitor.Namespace, SessionName: name, SessionUID: "uid-" + name}
	}
	h.reconciler.SessionCleanupCompletions = fences
	_, err := h.reconciler.repositoryMonitorRepairSessionName(h.ctx, h.monitor, repairSessionHeadBranch)
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestRepositoryMonitorRepairSessionNamesDoNotCollideAcrossBranches(t *testing.T) {
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "repair-session-head", Namespace: "default"}}
	keys := []string{repairSessionHeadBranch, "orka-agents/fork:" + repairSessionHeadBranch}
	for generation := 1; generation < repositoryMonitorRepairSessionGenerations; generation++ {
		suffix := "#" + strconv.Itoa(generation)
		keys = append(keys, repairSessionHeadBranch+suffix, "orka-agents/fork:"+repairSessionHeadBranch+suffix)
	}
	owners := map[string]string{}
	for _, key := range keys {
		for _, name := range repositoryMonitorRepairSessionNames(monitor, key) {
			owner, taken := owners[name]
			require.False(t, taken, "Session name %s is shared by session keys %q and %q", name, owner, key)
			owners[name] = key
		}
	}
}

func TestRepositoryMonitorSessionConflictDoesNotConsumeRepairBudget(t *testing.T) {
	for _, reason := range []string{repairbudget.ReasonSessionBaselineMoved, repairbudget.ReasonSessionConfigurationMismatch} {
		t.Run(reason, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			monitor, _ := repositoryMonitorInventoryTestObjects("session-conflict-budget")
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			limit := int32(1)
			monitor.Spec.Repair.MaxRepairsPerPR, monitor.Spec.Repair.MaxRepairsPerHead = &limit, &limit
			pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: "head", HeadRepo: "orka-agents/orka"}
			command := &store.CommandEvent{
				ID: "policy-command", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
				Number: pr.Number, HeadSHA: pr.HeadSHA, Source: repositoryMonitorControllerPolicySource,
				Intent: repositoryMonitorCommandIntentFix, Status: repositoryMonitorCommandProcessed,
			}
			require.NoError(t, db.CreateCommandEvent(ctx, command))
			task := repositoryMonitorRefusedRepairTask(monitor.Namespace, command.ID)
			task.Status.Attempts = 1
			task.Status.Execution = &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
				Attempt: 1, PromptID: "prompt-original-task-1", Reason: corev1alpha1.TaskExecutionReason(reason), Message: "private details",
			}
			task.Status.Delivery = nil
			job := &store.RepairJob{
				ID: "repair-" + repositoryMonitorShortHash(command.ID), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				PRNumber: pr.Number, HeadSHA: pr.HeadSHA, Intent: command.Intent, Source: command.Source,
				Phase: repositoryMonitorRepairPhaseQueued, TaskName: task.Name,
			}
			require.NoError(t, db.CreateRepairJob(ctx, job))
			require.NoError(t, db.CreateGitHubMutationRecord(ctx, &store.GitHubMutationRecord{
				ID: repositoryMonitorRepairPushMutationID(job.ID), CommandEventID: command.ID, MonitorNamespace: monitor.Namespace,
				MonitorName: monitor.Name, Operation: pushBranchAction, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: pr.Number,
				TargetSHA: pr.HeadSHA, Status: repositoryMonitorRunPhaseQueued, RequestDigest: repositoryMonitorRepairTaskDigest(task),
			}))
			r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(), Store: db}
			ingested, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
			require.NoError(t, err)
			require.True(t, ingested)
			persisted, err := db.GetRepairJob(ctx, monitor.Namespace, job.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRepairPhaseFailed, persisted.Phase)
			require.Equal(t, repairbudget.PreStartFailureReason, persisted.LastError)
			policyReason, countPR, countHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, pr.HeadRepo, pr, "api-fix-job", repositoryMonitorCommandIntentFix)
			require.NoError(t, err)
			require.Empty(t, policyReason)
			require.Zero(t, countPR)
			require.Zero(t, countHead)
		})
	}
}

type repairSessionBusyDeleter struct{ err error }

func (d repairSessionBusyDeleter) DeleteSession(context.Context, string, string) error { return d.err }

func TestRepositoryMonitorRepairDefersRetiringSessionThatIsStillFinalizing(t *testing.T) {
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", strings.Repeat("a", 40))
	h.reconciler.SessionDeleter = repairSessionBusyDeleter{err: store.ConflictErrorf("session %s has unresolved publication state", name)}

	_, err := h.createRepair(strings.Repeat("b", 40))
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.True(t, h.sessionExists(name))
	require.Zero(t, repositoryMonitorTestTaskCount(t, h.reconciler))
}

func (h *repairSessionHarness) recordPushedRepair(id, from, pushed string, settled time.Time) {
	h.t.Helper()
	require.NoError(h.t, h.env.state.CreateRepairJob(h.ctx, &store.RepairJob{
		ID: id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, PRNumber: 31, Branch: repairSessionHeadBranch,
		Intent: repositoryMonitorCommandIntentFix, Phase: repositoryMonitorRepairPhaseSucceeded, HeadSHA: from, PushedSHA: pushed,
		CompletedAt: &settled,
	}))
}

func TestRepositoryMonitorRepairTreatsAPriorSessionHeadAsAStaleRead(t *testing.T) {
	first, second, third := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	foreign := strings.Repeat("f", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", third)
	h.recordPushedRepair("repair-one", first, second, time.Now())
	h.recordPushedRepair("repair-two", second, third, time.Now())
	require.NoError(t, h.env.state.CreateRepairJob(h.ctx, &store.RepairJob{
		ID: "repair-failed-on-foreign", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, PRNumber: 31,
		Branch: repairSessionHeadBranch, Phase: repositoryMonitorRepairPhaseFailed, HeadSHA: foreign,
	}))

	for _, stale := range []string{first, second} {
		_, err := h.createRepair(stale)
		require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending, "observed head %s", stale)
		require.True(t, h.sessionExists(name), "a stale head read must not retire the Session")
		require.Zero(t, repositoryMonitorTestTaskCount(t, h.reconciler))
	}

	task, err := h.createRepair(foreign)
	require.NoError(t, err)
	require.NotEqual(t, name, task.Spec.SessionRef.Name, "a head the Session never had is a real move, even when an earlier repair failed on it")
	require.False(t, h.sessionExists(name))
}

func TestRepositoryMonitorRepairRetiresSessionWhenHeadRevertsLongAfterItsPush(t *testing.T) {
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", second)
	h.recordPushedRepair("repair-old", first, second, time.Now().Add(-2*repositoryMonitorStaleHeadReadWindow))

	task, err := h.createRepair(first)
	require.NoError(t, err)
	require.NotEqual(t, name, task.Spec.SessionRef.Name, "a head reverted long after the push is a real move, not a stale read")
	require.Equal(t, first, task.Spec.Workspace.ExpectedRemoteSHA)
	require.False(t, h.sessionExists(name))
}

type repairSessionLaggingTaskCache struct{ client.Client }

func (c repairSessionLaggingTaskCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, isTask := obj.(*corev1alpha1.Task); isTask {
		return apierrors.NewNotFound(corev1alpha1.GroupVersion.WithResource("tasks").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c repairSessionLaggingTaskCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if tasks, ok := list.(*corev1alpha1.TaskList); ok {
		tasks.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func TestRepositoryMonitorRepairKeepsSessionOfATaskTheCacheHasNotSeen(t *testing.T) {
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", strings.Repeat("a", 40))
	existing := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "repair-just-created", Namespace: h.monitor.Namespace}}
	require.NoError(t, h.env.kubeClient.Create(h.ctx, existing))
	h.reconciler.Client = repairSessionLaggingTaskCache{Client: h.env.kubeClient}
	h.reconciler.APIReader = h.env.kubeClient
	require.True(t, apierrors.IsNotFound(h.reconciler.Get(h.ctx, client.ObjectKeyFromObject(existing), &corev1alpha1.Task{})))

	pr := h.pullRequest(strings.Repeat("b", 40))
	require.NoError(t, h.reconciler.retireStaleRepositoryMonitorRepairSession(h.ctx, h.monitor, existing.Name, pr, "orka-agents", "orka", repairSessionHeadBranch))
	require.True(t, h.sessionExists(name), "a repair Task the cache has not observed yet keeps its Session")
}

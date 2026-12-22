package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateBrokerTestName    = "installation"
	teammateBrokerTestUID     = "teammate-uid"
	teammateBrokerTestEntry   = "entry-2"
	teammateBrokerTestAgent   = "installation-reader"
	teammateBrokerTestMonitor = "project"
	teammateBrokerTestTool    = "cluster-status"
	teammateBrokerTestRepo    = "https://github.com/example/project"
	teammateBrokerTestQueued  = "queued follow-up text"
)

type teammateBrokerTestInbox struct {
	claim   storagev1.TeammateClaim
	turn    storagev1.TeammateTurn
	replay  []storagev1.TeammateMessage
	err     error
	actions []string
	last    storagev1.TeammateTurnRequest
}

func (i *teammateBrokerTestInbox) ReconcileTeammateClaim(_ context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	i.actions = append(i.actions, "claim:"+request.Action)
	return i.claim, i.err
}

func (i *teammateBrokerTestInbox) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	i.actions = append(i.actions, "turn:"+request.Action)
	i.last = request
	turn := i.turn
	if request.Action == teammateBrokerActionHistory && i.err == nil {
		return teammateBrokerTestHistory(turn, i.replay, request)
	}
	return turn, i.err
}

type teammateBrokerTestMonitors struct {
	record  storagev1.RepositoryMonitorRecord
	items   []storagev1.MonitorItem
	events  []storagev1.MonitorEvent
	actions []storagev1.WorkAction
	reads   int
}

func (m *teammateBrokerTestMonitors) GetRepositoryMonitor(context.Context, string, string) (*storagev1.RepositoryMonitorRecord, error) {
	m.reads++
	record := m.record
	return &record, nil
}

func (m *teammateBrokerTestMonitors) ListMonitorItems(context.Context, storagev1.MonitorItemFilter) ([]storagev1.MonitorItem, string, error) {
	m.reads++
	return m.items, "", nil
}

func (m *teammateBrokerTestMonitors) ListMonitorEvents(context.Context, storagev1.MonitorEventFilter) ([]storagev1.MonitorEvent, string, error) {
	m.reads++
	return m.events, "", nil
}

func (m *teammateBrokerTestMonitors) ListWorkActions(context.Context, storagev1.WorkActionFilter) ([]storagev1.WorkAction, string, error) {
	m.reads++
	return m.actions, "", nil
}

type teammateBrokerTestAccess struct {
	deny    string
	err     error
	reviews []authorizationv1.ResourceAttributes
	account TeammateBrokerAccount
}

func (a *teammateBrokerTestAccess) ReviewTeammateBrokerAccess(_ context.Context, account TeammateBrokerAccount, attributes authorizationv1.ResourceAttributes) (bool, error) {
	a.account = account
	a.reviews = append(a.reviews, attributes)
	return attributes.Resource != a.deny, a.err
}

type teammateBrokerTestGuard struct{}

func (teammateBrokerTestGuard) WithControllerEpochMutation(ctx context.Context, _ store.ControllerEpochFence, mutate func(context.Context) error) error {
	return mutate(ctx)
}

type teammateBrokerFixture struct {
	teammate *corev1alpha1.Teammate
	task     *corev1alpha1.Task
	agent    *corev1alpha1.Agent
	account  *corev1.ServiceAccount
	monitor  *corev1alpha1.RepositoryMonitor
	tool     *corev1alpha1.Tool
	inbox    *teammateBrokerTestInbox
	monitors *teammateBrokerTestMonitors
	access   *teammateBrokerTestAccess
	executor ACPMCPToolExecutorFunc
	disabled bool
}

func newTeammateBrokerFixture(t *testing.T) *teammateBrokerFixture {
	t.Helper()
	dedicated := map[string]string{teammateBrokerDedicatedAnnotation: booleanTrueValue}
	teammate := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{Name: teammateBrokerTestName, Namespace: "default", UID: teammateBrokerTestUID, Generation: 1}}
	teammate.Spec.Owner.Issuer = "https://login.example.org"
	teammate.Spec.Owner.Subject = "owner-subject"
	teammate.Spec.AgentRef.Name = teammateBrokerTestAgent
	teammate.Spec.ServiceAccountName = teammateBrokerTestAgent
	teammate.Spec.Purview.Monitors = []string{teammateBrokerTestMonitor}
	teammate.Spec.Purview.Tools = []string{teammateBrokerTestTool}

	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: acpDispatcherTestTaskName, Namespace: "default", UID: acpDispatcherTaskUID, Generation: 1,
		Labels:      map[string]string{teammateBrokerTaskLabel: teammateBrokerTestName},
		Annotations: map[string]string{teammateBrokerEntryAnnotation: teammateBrokerTestEntry},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: corev1alpha1.GroupVersion.String(), Kind: teammateBrokerOwnerKind,
			Name: teammateBrokerTestName, UID: teammateBrokerTestUID, Controller: new(true),
		}},
	}}
	task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: teammateBrokerTestAgent}

	attemptID, err := store.PromptAttemptKey{Namespace: "default", TaskUID: acpDispatcherTaskUID, Attempt: 1, PromptID: "prompt-1"}.CanonicalID()
	require.NoError(t, err)
	created := time.Now().Add(-time.Hour)
	return &teammateBrokerFixture{
		teammate: teammate,
		task:     task,
		agent: &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: teammateBrokerTestAgent, Namespace: "default", UID: "agent-uid", Generation: 1, Annotations: dedicated},
			Spec: corev1alpha1.AgentSpec{
				Model:   &corev1alpha1.ModelConfig{Name: "model"},
				Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2)},
			},
		},
		account: &corev1.ServiceAccount{
			ObjectMeta:                   metav1.ObjectMeta{Name: teammateBrokerTestAgent, Namespace: "default", UID: "account-uid", Annotations: dedicated},
			AutomountServiceAccountToken: new(false),
		},
		monitor: &corev1alpha1.RepositoryMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: teammateBrokerTestMonitor, Namespace: "default", UID: "monitor-uid"},
			Spec:       corev1alpha1.RepositoryMonitorSpec{RepoURL: teammateBrokerTestRepo, Branch: "main"},
		},
		tool: &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Name: teammateBrokerTestTool, Namespace: "default", UID: "tool-uid", Generation: 1},
			Spec: corev1alpha1.ToolSpec{
				Description: "Read cluster status", BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead,
				HTTP: &corev1alpha1.HTTPExecution{URL: "https://tools.example.test/status", Method: http.MethodGet},
			},
		},
		inbox: &teammateBrokerTestInbox{
			claim: storagev1.TeammateClaim{
				UID: teammateBrokerTestUID, AgentUID: "agent-uid", ServiceAccountUID: "account-uid",
				State: teammateBrokerClaimHeld, ActiveEntryID: teammateBrokerTestEntry, Generation: 3, StopGeneration: 1, Epoch: 2, Queued: 1,
			},
			turn: storagev1.TeammateTurn{
				EntryID: teammateBrokerTestEntry, TaskName: acpDispatcherTestTaskName, TaskUID: acpDispatcherTaskUID, AttemptID: attemptID,
				State: teammateBrokerTurnRunning, ClaimGeneration: 4, Epoch: 2, StopGeneration: 1, LeaseUntil: time.Now().Add(time.Hour),
			},
			replay: []storagev1.TeammateMessage{
				{ID: "message-1", EntryID: "entry-1", Order: 1, Epoch: 2, Kind: "wake", Role: "user", Text: "hourly report", CreatedAt: created},
				{ID: "message-2", EntryID: teammateBrokerTestEntry, Order: 2, Epoch: 2, Kind: "message", Role: "user", Text: "which failed", CreatedAt: created},
				{ID: "message-3", EntryID: "entry-3", Order: 3, Epoch: 2, Kind: "message", Role: "user", Text: teammateBrokerTestQueued, CreatedAt: created},
				{ID: "message-4", EntryID: "entry-1", Order: 4, Epoch: 2, Kind: "message", Role: "assistant", Text: "two failures", CreatedAt: created},
			},
		},
		monitors: &teammateBrokerTestMonitors{
			record: storagev1.RepositoryMonitorRecord{Namespace: "default", Name: teammateBrokerTestMonitor, UID: "monitor-uid"},
			items: []storagev1.MonitorItem{
				{
					MonitorNamespace: "default", MonitorName: teammateBrokerTestMonitor, Kind: repositoryMonitorPullRequestKind, Number: 7,
					Title: "Fix install", Body: "private body", State: "open", CIState: "failure", LastActionTaskName: "hidden-task",
				},
				{MonitorNamespace: "default", MonitorName: "other", Kind: repositoryMonitorPullRequestKind, Number: 8, Title: "Other monitor"},
			},
			events: []storagev1.MonitorEvent{{
				MonitorNamespace: "default", MonitorName: teammateBrokerTestMonitor, EventType: "ci_failed",
				Summary: "password=" + strings.Repeat("a1B2", 8), MetadataJSON: `{"hidden":"metadata"}`,
			}},
			actions: []storagev1.WorkAction{{
				ID: "hidden-action", MonitorNamespace: "default", MonitorName: teammateBrokerTestMonitor, Status: storagev1.WorkActionStatusBlocked,
				TargetKind: repositoryMonitorIssueKind, TargetNumber: 9, DesiredAction: "implement", BlockedReason: "needs_approval",
				Error: "hidden error", TaskName: "hidden-task",
			}},
		},
		access: &teammateBrokerTestAccess{},
	}
}

func (f *teammateBrokerFixture) call(t *testing.T, name, arguments string) *httptest.ResponseRecorder {
	t.Helper()
	request, profile := testMCPBrokerRequestForTool(t, harnessv2.MCPToolEffectReadOnly, name)
	policy := &request.Authorization.ToolPolicy
	policy.AllowBash = false
	if name == f.tool.Name {
		descriptor, err := customACPMCPToolDescriptor(f.tool)
		require.NoError(t, err)
		policy.Tools = []harnessv2.MCPToolDescriptor{descriptor}
		policy.DescriptorDigest, err = harnessv2.CanonicalMCPToolDescriptorDigest(policy.Tools)
		require.NoError(t, err)
	}
	digest, err := harnessv2.CanonicalRuntimeToolPolicyDigest(policy.AllowedToolNames, policy.DisallowedToolNames, policy.AllowBash)
	require.NoError(t, err)
	profile.ToolPolicyDigest, request.Authorization.ToolPolicyDigest = digest, digest
	request.Call.Arguments = json.RawMessage(arguments)
	request.Metadata.RequestDigest = ""
	request.Metadata.RequestDigest, err = harnessv2.CanonicalRequestDigest(request)
	require.NoError(t, err)

	scheme := newTestScheme()
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(f.teammate, f.task, f.agent, f.account, f.monitor, f.tool).Build()
	effects, fence := newMCPBrokerControlStore(t)
	bearer, capability := strings.Repeat("b", 32), []byte(strings.Repeat("c", 32))
	executor := f.executor
	if executor == nil {
		executor = func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
			t.Error("the tool executor ran")
			return nil, errors.New("unexpected execution")
		}
	}
	broker := &ACPMCPBroker{
		Credentials: ACPMCPBrokerCredentialResolverFunc(func(_ context.Context, got harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
			return ACPMCPBrokerCredentials{
				ControllerBearerToken: bearer, CapabilitySecret: capability, ExpectedFence: got.Metadata.Fence,
				RuntimeProfile: profile, ControllerFence: fence,
				Task: ACPMCPAuthenticatedTask{
					Name: f.task.Name, Namespace: f.task.Namespace, UID: acpDispatcherTaskUID,
					AgentName: teammateBrokerTestAgent, AgentUID: "agent-uid", TeammateTurn: claimsTeammateBrokerTurn(f.task),
				},
			}, nil
		}),
		Prompts:  ACPMCPPromptAuthorizerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) error { return nil }),
		Executor: executor, Effects: effects, EpochMutations: teammateBrokerTestGuard{},
	}
	if !f.disabled {
		broker.Teammates = &TeammateBroker{Reader: reader, Inbox: f.inbox, Monitors: f.monitors, Access: f.access}
	}
	return performMCPBrokerCall(t, broker, request, bearer, capability)
}

func TestTeammateBrokerHidesQueuedMessages(t *testing.T) {
	t.Parallel()
	f := newTeammateBrokerFixture(t)
	response := f.call(t, teammateBrokerToolName, `{"view":"messages"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	body := response.Body.String()
	require.Contains(t, body, "hourly report")
	require.Contains(t, body, "which failed")
	require.Contains(t, body, "two failures")
	require.NotContains(t, body, teammateBrokerTestQueued)
	require.NotContains(t, body, "message-3")
	require.NotContains(t, body, `"order"`)
	require.Equal(t, int64(3), f.inbox.last.Generation)

	replayed := newTeammateBrokerFixture(t)
	replayed.call(t, teammateBrokerToolName, `{"view":"messages"}`)
	require.Contains(t, replayed.inbox.actions, "turn:"+teammateBrokerActionHistory)

	missing := newTeammateBrokerFixture(t).call(t, teammateBrokerToolName, `{"view":"messages","id":"absent"}`)
	for _, arguments := range []string{`{"view":"messages","id":"message-3"}`, `{"view":"messages","after":"message-3"}`, `{"view":"journal","after":"entry-3"}`} {
		response = newTeammateBrokerFixture(t).call(t, teammateBrokerToolName, arguments)
		require.Equal(t, http.StatusOK, response.Code)
		require.JSONEq(t, missing.Body.String(), response.Body.String())
	}

	journal := newTeammateBrokerFixture(t).call(t, teammateBrokerToolName, `{"view":"journal"}`)
	require.Equal(t, http.StatusOK, journal.Code)
	require.Contains(t, journal.Body.String(), "entry-1")
	require.NotContains(t, journal.Body.String(), "entry-3")
	require.NotContains(t, journal.Body.String(), "hourly report")
}

func TestTeammateBrokerPagesOnlyVisibleMessages(t *testing.T) {
	t.Parallel()
	response := newTeammateBrokerFixture(t).call(t, teammateBrokerToolName, `{"view":"messages","after":"message-2","limit":1}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "message-4")
	require.NotContains(t, response.Body.String(), `"next"`)

	first := newTeammateBrokerFixture(t).call(t, teammateBrokerToolName, `{"view":"messages","limit":1}`)
	require.Contains(t, first.Body.String(), `"next":"message-1"`)
}

func TestTeammateBrokerRequiresLiveAuthority(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*teammateBrokerFixture){
		"missing owner":        func(f *teammateBrokerFixture) { f.task.OwnerReferences = nil },
		"label only":           func(f *teammateBrokerFixture) { f.task.OwnerReferences, f.task.Annotations = nil, nil },
		"non-controller owner": func(f *teammateBrokerFixture) { f.task.OwnerReferences[0].Controller = nil },
		"foreign owner group":  func(f *teammateBrokerFixture) { f.task.OwnerReferences[0].APIVersion = "example.org/v1" },
		"replaced Teammate":    func(f *teammateBrokerFixture) { f.teammate.UID = "replacement-uid" },
		"replaced Task":        func(f *teammateBrokerFixture) { f.task.UID = "replacement-uid" },
		"child Task":           func(f *teammateBrokerFixture) { f.task.Labels[labels.LabelParentTask] = "parent" },
		"transaction Task": func(f *teammateBrokerFixture) {
			f.task.Spec.Transaction = &corev1alpha1.TaskTransaction{ID: "transaction"}
		},
		"ordinary Session": func(f *teammateBrokerFixture) {
			f.task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"}
		},
		"replaced Agent":      func(f *teammateBrokerFixture) { f.agent.UID = "replacement-uid" },
		"undedicated Agent":   func(f *teammateBrokerFixture) { f.agent.Annotations = nil },
		"shell-bound runtime": func(f *teammateBrokerFixture) { f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex },
		"replaced account":    func(f *teammateBrokerFixture) { f.account.UID = "replacement-uid" },
		"mounted account":     func(f *teammateBrokerFixture) { f.account.AutomountServiceAccountToken = nil },
		"suspended claim":     func(f *teammateBrokerFixture) { f.inbox.claim.State = "Suspended" },
		"pending claim":       func(f *teammateBrokerFixture) { f.inbox.claim.State = "Pending" },
		"other active entry":  func(f *teammateBrokerFixture) { f.inbox.claim.ActiveEntryID = "entry-3" },
		"missing claim":       func(f *teammateBrokerFixture) { f.inbox.err = store.ErrNotFound },
		"stopped turn":        func(f *teammateBrokerFixture) { f.inbox.claim.StopGeneration++ },
		"other epoch":         func(f *teammateBrokerFixture) { f.inbox.turn.Epoch++ },
		"staged turn":         func(f *teammateBrokerFixture) { f.inbox.turn.State = "Staged" },
		"expired lease":       func(f *teammateBrokerFixture) { f.inbox.turn.LeaseUntil = time.Now().Add(-time.Second) },
		"other attempt":       func(f *teammateBrokerFixture) { f.inbox.turn.AttemptID = "other-attempt" },
		"other bound Task":    func(f *teammateBrokerFixture) { f.inbox.turn.TaskUID = "replacement-uid" },
		"input not replayed":  func(f *teammateBrokerFixture) { f.inbox.replay = f.inbox.replay[:1] },
		"tool outside ceiling": func(f *teammateBrokerFixture) {
			f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{"Read"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateBrokerFixture(t)
			change(f)
			response := f.call(t, teammateBrokerToolName, `{"view":"messages"}`)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
			require.NotContains(t, response.Body.String(), "hourly report")
		})
	}
}

func TestTeammateBrokerRefusesOrdinaryAndDisabledCalls(t *testing.T) {
	t.Parallel()
	ordinary := newTeammateBrokerFixture(t)
	ordinary.task.Labels, ordinary.task.Annotations, ordinary.task.OwnerReferences = nil, nil, nil
	require.Equal(t, http.StatusForbidden, ordinary.call(t, teammateBrokerToolName, `{"view":"messages"}`).Code)
	require.Empty(t, ordinary.inbox.actions)

	disabled := newTeammateBrokerFixture(t)
	disabled.disabled = true
	require.Equal(t, http.StatusServiceUnavailable, disabled.call(t, teammateBrokerToolName, `{"view":"messages"}`).Code)
}

func TestTeammateBrokerHidesStoreErrors(t *testing.T) {
	t.Parallel()
	f := newTeammateBrokerFixture(t)
	f.inbox.err = errors.New("private storage detail")
	response := f.call(t, teammateBrokerToolName, `{"view":"messages"}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.NotContains(t, response.Body.String(), "private storage detail")
	require.NotContains(t, teammateBrokerCallError(teammateBrokerReadError(f.inbox.err)).Error(), "private storage detail")
}

func TestTeammateBrokerProjectsMonitorRecords(t *testing.T) {
	t.Parallel()
	for view, test := range map[string]struct {
		contains  string
		resources []string
	}{
		teammateBrokerViewItems:     {contains: "Fix install", resources: []string{"repositorymonitors/items/project"}},
		teammateBrokerViewReadiness: {contains: `"ciState":"failure"`, resources: []string{"repositorymonitors/items/project"}},
		teammateBrokerViewEvents:    {contains: teammateBrokerOmittedText, resources: []string{"monitorevents//"}},
		teammateBrokerViewAttention: {contains: "needs_approval", resources: []string{"repositorymonitors//", "monitorworkactions//"}},
	} {
		t.Run(view, func(t *testing.T) {
			t.Parallel()
			f := newTeammateBrokerFixture(t)
			response := f.call(t, teammateBrokerToolName, `{"view":"`+view+`","monitor":"project"}`)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			body := response.Body.String()
			require.Contains(t, body, test.contains)
			require.NotContains(t, body, "hidden")
			require.NotContains(t, body, "private body")
			require.NotContains(t, body, "Other monitor")
			require.NotContains(t, body, "a1B2")
			resources := make([]string, 0, len(f.access.reviews))
			for _, review := range f.access.reviews {
				require.Equal(t, "list", review.Verb)
				require.Equal(t, corev1alpha1.GroupVersion.Group, review.Group)
				resources = append(resources, review.Resource+"/"+review.Subresource+"/"+review.Name)
			}
			require.Equal(t, test.resources, resources)
			require.Equal(t, TeammateBrokerAccount{Namespace: "default", Name: teammateBrokerTestAgent, UID: "account-uid"}, f.access.account)
		})
	}
}

func TestTeammateBrokerIntersectsPurviewAndAccess(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*teammateBrokerFixture)
		status int
	}{
		"unlisted monitor":   {func(f *teammateBrokerFixture) { f.teammate.Spec.Purview.Monitors = nil }, http.StatusForbidden},
		"access denied":      {func(f *teammateBrokerFixture) { f.access.deny = "repositorymonitors" }, http.StatusForbidden},
		"access unavailable": {func(f *teammateBrokerFixture) { f.access.err = errors.New("review failed") }, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateBrokerFixture(t)
			test.change(f)
			require.Equal(t, test.status, f.call(t, teammateBrokerToolName, `{"view":"items","monitor":"project"}`).Code)
			require.Zero(t, f.monitors.reads)
		})
	}

	replaced := newTeammateBrokerFixture(t)
	replaced.monitor.UID = "replacement-uid"
	response := replaced.call(t, teammateBrokerToolName, `{"view":"items","monitor":"project"}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "not_found")
	require.NotContains(t, response.Body.String(), "Fix install")
}

func TestTeammateBrokerToolBoundary(t *testing.T) {
	t.Parallel()
	succeed := func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
		return json.RawMessage(`{"status":"healthy"}`), nil
	}
	allowed := newTeammateBrokerFixture(t)
	allowed.executor = succeed
	response := allowed.call(t, teammateBrokerTestTool, `{}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "healthy")

	unlisted := newTeammateBrokerFixture(t)
	unlisted.teammate.Spec.Purview.Tools = nil
	require.Equal(t, http.StatusForbidden, unlisted.call(t, teammateBrokerTestTool, `{}`).Code)

	for _, name := range []string{"recall_memory", "web_search", "web_fetch", "send_message", "list_tasks"} {
		f := newTeammateBrokerFixture(t)
		f.teammate.Spec.Purview.Tools = []string{name}
		require.Equal(t, http.StatusForbidden, f.call(t, name, `{}`).Code, name)
	}

	failed := newTeammateBrokerFixture(t)
	failed.executor = func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
		return nil, errors.New("private upstream detail")
	}
	response = failed.call(t, teammateBrokerTestTool, `{}`)
	require.Equal(t, http.StatusBadGateway, response.Code)
	require.NotContains(t, response.Body.String(), "private upstream detail")

	revoked := newTeammateBrokerFixture(t)
	revoked.executor = func(ctx context.Context, request harnessv2.MCPBrokerCallRequest, descriptor harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
		revoked.inbox.claim.State = "Suspended"
		return succeed(ctx, request, descriptor)
	}
	response = revoked.call(t, teammateBrokerTestTool, `{}`)
	require.Equal(t, http.StatusForbidden, response.Code)
	require.NotContains(t, response.Body.String(), "healthy")
}

func TestDecodeTeammateBrokerReadArguments(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{}`, `{"view":"secrets"}`, `{"view":"messages","uid":"other"}`, `{"view":"messages","monitor":"project"}`,
		`{"view":"messages","limit":51}`, `{"view":"journal","id":"message-1"}`, `{"view":"items"}`,
		`{"view":"items","monitor":"project","kind":"task"}`, `{"view":"events","monitor":"project","number":4}`,
		`{"view":"attention","monitor":"project","number":4}`, `{"view":"messages"}{}`,
	} {
		_, err := decodeTeammateBrokerReadArguments(json.RawMessage(raw))
		require.ErrorIs(t, err, errTeammateBrokerArguments, raw)
	}
}

func TestKubernetesTeammateBrokerAccessReviewer(t *testing.T) {
	t.Parallel()
	account := TeammateBrokerAccount{Namespace: "default", Name: teammateBrokerTestAgent, UID: "account-uid"}
	for name, test := range map[string]struct {
		status authorizationv1.SubjectAccessReviewStatus
		want   bool
	}{
		"allowed":          {authorizationv1.SubjectAccessReviewStatus{Allowed: true}, true},
		"denied":           {authorizationv1.SubjectAccessReviewStatus{Allowed: true, Denied: true}, false},
		"evaluation error": {authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "failed"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := k8sfake.NewSimpleClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
				require.Equal(t, "system:serviceaccount:default:"+teammateBrokerTestAgent, review.Spec.User)
				require.Equal(t, account.UID, review.Spec.UID)
				require.Contains(t, review.Spec.Groups, "system:serviceaccounts:default")
				review.Status = test.status
				return true, review, nil
			})
			allowed, err := (KubernetesTeammateBrokerAccessReviewer{Client: client}).ReviewTeammateBrokerAccess(
				t.Context(), account, authorizationv1.ResourceAttributes{Namespace: "default", Verb: "list", Resource: "monitorevents"})
			require.NoError(t, err)
			require.Equal(t, test.want, allowed)
		})
	}
	_, err := KubernetesTeammateBrokerAccessReviewer{}.ReviewTeammateBrokerAccess(t.Context(), account, authorizationv1.ResourceAttributes{})
	require.ErrorIs(t, err, errTeammateBrokerUnavailable)
}

func TestTeammateBrokerPolicyProjection(t *testing.T) {
	t.Parallel()
	workspace := &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead, GitRepo: teammateBrokerTestRepo, Branch: "main"}
	for name, test := range map[string]struct {
		change    func(*teammateBrokerFixture)
		workspace *corev1alpha1.WorkspaceConfig
		want      []string
	}{
		"no workspace": {want: []string{teammateBrokerTestTool, teammateBrokerToolName}},
		"checkout":     {workspace: workspace, want: []string{"Glob", "Grep", "Read", teammateBrokerTestTool, teammateBrokerToolName}},
		"ceiling": {
			change: func(f *teammateBrokerFixture) {
				f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{"Read", "Bash", teammateBrokerToolName, "recall_memory"}}
			},
			workspace: workspace, want: []string{"Read", teammateBrokerToolName},
		},
		"codex": {change: func(f *teammateBrokerFixture) { f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex }},
		"write class": {change: func(f *teammateBrokerFixture) {
			f.tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassWrite
		}},
		"gateway pass":        {change: func(f *teammateBrokerFixture) { f.tool.Spec.HTTP.GatewayTaskPass = true }},
		"forwarding":          {change: func(f *teammateBrokerFixture) { f.tool.Spec.HTTP.Forward = &corev1alpha1.HTTPForward{} }},
		"memory":              {change: func(f *teammateBrokerFixture) { f.teammate.Spec.Purview.Tools = []string{"recall_memory"} }},
		"native name":         {change: func(f *teammateBrokerFixture) { f.teammate.Spec.Purview.Tools = []string{"bash"} }},
		"undedicated":         {change: func(f *teammateBrokerFixture) { f.agent.Annotations = nil }},
		"unlisted repository": {workspace: &corev1alpha1.WorkspaceConfig{GitRepo: "https://github.com/example/other"}},
		"write intent":        {workspace: &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: teammateBrokerTestRepo}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTeammateBrokerFixture(t)
			if test.change != nil {
				test.change(f)
			}
			reader := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(f.monitor, f.tool).Build()
			runtime, err := ProjectTeammateBrokerRuntime(t.Context(), reader, f.teammate, f.agent, test.workspace)
			if test.want == nil {
				require.Error(t, err)
				require.True(t, isPermanentACPAgentConfigurationError(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, runtime.AllowedTools)
			require.False(t, *runtime.AllowBash)
			require.Contains(t, runtime.DisallowedTools, "Bash")
			require.Contains(t, runtime.DisallowedTools, "WebFetch")
		})
	}
}

func TestTeammateBrokerBindingPolicy(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T, change func(*teammateBrokerFixture)) (harnessv2.MCPPolicyConfiguration, error) {
		t.Helper()
		f := newTeammateBrokerFixture(t)
		reader := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(f.teammate, f.monitor, f.tool).Build()
		runtime, err := ProjectTeammateBrokerRuntime(t.Context(), reader, f.teammate, f.agent, nil)
		require.NoError(t, err)
		f.task.Spec.AgentRuntime = runtime
		if change != nil {
			change(f)
		}
		plan, err := PlanACPRuntime(f.task, f.agent, ACPRuntimeImages{Claude: "docker.io/example/claude@sha256:" + strings.Repeat("a", 64)})
		require.NoError(t, err)
		return buildRuntimeSessionMCPConfiguration(t.Context(), reader, f.task, f.agent, plan.Profile)
	}

	configuration, err := build(t, nil)
	require.NoError(t, err)
	require.False(t, configuration.ToolPolicy.AllowBash)
	descriptor, ok := configuration.ToolPolicy.Descriptor(teammateBrokerToolName)
	require.True(t, ok)
	require.Equal(t, teammateBrokerReadDescriptor(), descriptor)

	for name, change := range map[string]func(*teammateBrokerFixture){
		"shell":        func(f *teammateBrokerFixture) { f.task.Spec.AgentRuntime.AllowBash = new(true) },
		"file tool":    func(f *teammateBrokerFixture) { f.task.Spec.AgentRuntime.AllowedTools = []string{"Read"} },
		"forged owner": func(f *teammateBrokerFixture) { f.task.OwnerReferences[0].UID = "replacement-uid" },
		"dedicated only": func(f *teammateBrokerFixture) {
			f.task.Labels, f.task.Annotations, f.task.OwnerReferences = nil, nil, nil
		},
		"ordinary teammate_read": func(f *teammateBrokerFixture) {
			f.task.Labels, f.task.Annotations, f.task.OwnerReferences, f.agent.Annotations = nil, nil, nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := build(t, change)
			require.Error(t, err)
			require.True(t, isPermanentACPAgentConfigurationError(err))
		})
	}
}

func TestTeammateProjectionRespectsTurnCeiling(t *testing.T) {
	t.Parallel()
	f := newTeammateBrokerFixture(t)
	f.agent.Spec.Runtime.DefaultMaxTurns = nil
	f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{MaxTurns: new(int32(12))}
	reader := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(f.monitor, f.tool).Build()
	spec, err := ProjectTeammateBrokerRuntime(t.Context(), reader, f.teammate, f.agent, nil)
	require.NoError(t, err)
	require.Equal(t, new(int32(12)), spec.MaxTurns)
}

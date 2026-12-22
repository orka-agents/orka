package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
	"github.com/orka-agents/orka/internal/store"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateHookEntry   = "entry-1"
	teammateHookTask    = "teammate-turn-1"
	teammateHookTaskUID = "turn-task-uid"
	teammateHookSession = "runtime-session-1"
	teammateHookCanary  = "private-read-error-detail"
)

type teammateHookInbox struct {
	storagev1.TeammateInboxStore
	claim storagev1.TeammateClaim
	turn  storagev1.TeammateTurn
	err   error
}

func (i *teammateHookInbox) ReconcileTeammateClaim(_ context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	if i.err != nil {
		return storagev1.TeammateClaim{}, i.err
	}
	if request.Action != teammateActionInspect || request.Namespace != teammateTestNamespace || request.UID != "teammate-uid" {
		return storagev1.TeammateClaim{}, storagev1.ErrValidation
	}
	if i.claim.State == "" {
		return storagev1.TeammateClaim{}, storagev1.ErrNotFound
	}
	return i.claim, nil
}

func (i *teammateHookInbox) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	if request.Action != teammateTurnActionInspect || request.EntryID == "" || request.Generation != i.claim.Generation ||
		request.Issuer != "https://login.example.org" || request.Subject != "4127" {
		return storagev1.TeammateTurn{}, storagev1.ErrValidation
	}
	if i.turn.EntryID != request.EntryID {
		return storagev1.TeammateTurn{}, storagev1.ErrNotFound
	}
	return i.turn, nil
}

type teammateHookFailingReader struct {
	client.Reader
	lists bool
}

func (r teammateHookFailingReader) Get(
	ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption,
) error {
	if !r.lists {
		return errors.New(teammateHookCanary)
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func (r teammateHookFailingReader) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if r.lists {
		return errors.New(teammateHookCanary)
	}
	return r.Reader.List(ctx, list, options...)
}

type teammateHookFixture struct {
	client   client.Client
	teammate *corev1alpha1.Teammate
	agent    *corev1alpha1.Agent
	inbox    *teammateHookInbox
	control  *promptAttemptReclaimControlStore
	options  TeammateHookOptions
}

func newTeammateHookFixture(t *testing.T, extra ...client.Object) *teammateHookFixture {
	t.Helper()
	h := newTeammateHarness(t, extra...)
	f := &teammateHookFixture{
		client: h.client, teammate: h.teammate(t), agent: &corev1alpha1.Agent{},
		inbox: &teammateHookInbox{}, control: &promptAttemptReclaimControlStore{},
	}
	require.NoError(t, h.client.Get(t.Context(), client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestAgent}, f.agent))
	clientset := k8sfake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{}, nil
	})
	owners, err := teammatepolicy.NewRegistry(teammatepolicy.Enrollment{Issuer: "https://login.example.org", Subject: "4127"})
	require.NoError(t, err)
	f.options = TeammateHookOptions{
		Tasks: &TaskReconciler{
			APIReader: h.client, KubeClient: clientset, DurableControlStore: f.control,
			AgentExecutionSnapshots: fakeSnapshotStore{err: store.ErrNotFound}, Mode: executionmode.HarnessV2,
			ACPRuntimeImages: ACPRuntimeImages{Claude: "registry.example.org/claude@sha256:" + strings.Repeat("a", 64)},
		},
		Inbox: f.inbox, Owners: owners, Now: func() time.Time { return h.now },
		ProviderProxy: RuntimePoolProviderProxyConfig{
			BaseURL: "http://provider-auth-proxy.orka-system.svc:8080", Namespace: "orka-system",
			PodLabels:   map[string]string{"app.kubernetes.io/component": "provider-auth-proxy"},
			BearerToken: bytes.Clone(runtimePoolTestProviderToken),
		},
	}
	return f
}

func (f *teammateHookFixture) hooks(t *testing.T) TeammateHooks {
	t.Helper()
	hooks, err := NewTeammateHooks(f.options)
	require.NoError(t, err)
	return hooks
}

func teammateHookClaim(state, activeEntryID string) storagev1.TeammateClaim {
	return storagev1.TeammateClaim{
		UID: "teammate-uid", AgentUID: "agent-uid", ServiceAccountUID: "account-uid",
		State: state, Generation: 3, Epoch: 1, ActiveEntryID: activeEntryID,
	}
}

func requireTeammateHookResult(t *testing.T, err error, reason string) {
	t.Helper()
	if reason == "" {
		require.NoError(t, err)
		return
	}
	blocked, ok := errors.AsType[*TeammateBlockedError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, reason, blocked.Reason, blocked.Message)
	require.NotContains(t, blocked.Message, teammateHookCanary)
}

func teammateHookTurnTask() *corev1alpha1.Task {
	controller := true
	task := &corev1alpha1.Task{ObjectMeta: teammateTestMeta(teammateHookTask, teammateHookTaskUID)}
	task.Labels = map[string]string{TeammateTaskLabel: teammateTestName}
	task.Annotations = map[string]string{TeammateEntryAnnotation: teammateHookEntry}
	task.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: teammateKind,
		Name: teammateTestName, UID: "teammate-uid", Controller: &controller,
	}}
	task.Spec = corev1alpha1.TaskSpec{
		Type: corev1alpha1.TaskTypeAgent, Prompt: TeammateTurnPrompt,
		AgentRef: &corev1alpha1.AgentReference{Name: teammateTestAgent},
	}
	return task
}

func TestNewTeammateHooksRequiresEveryDependency(t *testing.T) {
	for name, remove := range map[string]func(*TeammateHookOptions){
		"Task reconciler": func(o *TeammateHookOptions) { o.Tasks = nil },
		"uncached reader": func(o *TeammateHookOptions) { o.Tasks.APIReader = nil },
		"access reviews":  func(o *TeammateHookOptions) { o.Tasks.KubeClient = nil },
		"control store":   func(o *TeammateHookOptions) { o.Tasks.DurableControlStore = nil },
		"snapshots":       func(o *TeammateHookOptions) { o.Tasks.AgentExecutionSnapshots = nil },
		"private inbox":   func(o *TeammateHookOptions) { o.Inbox = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeammateHookFixture(t)
			remove(&f.options)
			hooks, err := NewTeammateHooks(f.options)
			require.Error(t, err)
			require.Nil(t, hooks.Eligible)
			require.Nil(t, hooks.RecordsRemoved)
		})
	}
}

func TestTeammateHooksEligible(t *testing.T) {
	turn := storagev1.TeammateTurn{EntryID: teammateHookEntry, TaskName: teammateHookTask, TaskUID: teammateHookTaskUID, State: "Bound"}
	for _, test := range []struct {
		name   string
		task   bool
		change func(*teammateHookFixture)
		reason string
	}{
		{"before a claim", false, func(*teammateHookFixture) {}, ""},
		{"pending claim", false, func(f *teammateHookFixture) { f.inbox.claim = teammateHookClaim(teammateClaimPending, "") }, ""},
		{"suspended claim", false, func(f *teammateHookFixture) { f.inbox.claim = teammateHookClaim(teammateClaimSuspended, "") }, ""},
		{"held claim", false, func(f *teammateHookFixture) { f.inbox.claim = teammateHookClaim(teammateClaimHeld, "") }, ""},
		{"active turn", true, func(f *teammateHookFixture) {
			f.inbox.claim, f.inbox.turn = teammateHookClaim(teammateClaimHeld, teammateHookEntry), turn
		}, ""},
		{"turn Task without an active entry", true, func(f *teammateHookFixture) {
			f.inbox.claim = teammateHookClaim(teammateClaimHeld, "")
		}, teammateReasonTurnSettling},
		{"active entry without a turn", true, func(f *teammateHookFixture) {
			f.inbox.claim = teammateHookClaim(teammateClaimHeld, teammateHookEntry)
		}, teammateReasonClaimConflict},
		{"completed active entry", false, func(f *teammateHookFixture) {
			f.inbox.claim, f.inbox.turn = teammateHookClaim(teammateClaimHeld, teammateHookEntry), turn
			f.inbox.turn.State = teammateTurnCompleted
		}, teammateReasonClaimConflict},
		{"retiring claim", false, func(f *teammateHookFixture) {
			f.inbox.claim = teammateHookClaim(teammateClaimRetiring, "")
		}, teammateReasonRetiring},
		{"claim of another Teammate", false, func(f *teammateHookFixture) {
			f.inbox.claim = teammateHookClaim(teammateClaimHeld, "")
			f.inbox.claim.UID = "other"
		}, teammateReasonClaimConflict},
		{"replaced Agent", false, func(f *teammateHookFixture) {
			f.inbox.claim = teammateHookClaim(teammateClaimHeld, "")
			f.inbox.claim.AgentUID = "previous"
		}, teammateReasonResourceReplaced},
		{"owner not enrolled", false, func(f *teammateHookFixture) { f.teammate.Spec.Owner.Subject = "4128" }, teammateReasonOwnerNotEligible},
		{"no enrollment", false, func(f *teammateHookFixture) { f.options.Owners = nil }, teammateReasonOwnerNotEligible},
		{"unavailable inbox", false, func(f *teammateHookFixture) { f.inbox.err = storagev1.ErrUnavailable }, teammateReasonStoreUnavailable},
		{"unclassified inbox error", false, func(f *teammateHookFixture) {
			f.inbox.err = errors.New(teammateHookCanary)
		}, teammateReasonStoreUnavailable},
		{"unreadable cluster", false, func(f *teammateHookFixture) {
			f.options.Tasks.APIReader = teammateHookFailingReader{Reader: f.client}
		}, teammateReasonEligibilityUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var extra []client.Object
			if test.task {
				extra = append(extra, teammateHookTurnTask())
			}
			f := newTeammateHookFixture(t, extra...)
			test.change(f)
			requireTeammateHookResult(t, f.hooks(t).Eligible(t.Context(), f.teammate), test.reason)
		})
	}
}

func teammateHookRegistration() *corev1alpha1.AgentRuntime {
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	digest := "sha256:" + strings.Repeat("b", 64)
	governance := &corev1alpha1.AgentRuntimeWorkspaceGovernanceCapabilities{
		Mode:                     corev1alpha1.AgentRuntimeWorkspaceGovernanceStrict,
		OrkaOwnedWorkspaceDeltas: true, PromptScopedBrokerAuthorization: true,
		NoDirectSCMPublication: true, OrkaOwnedCleanRoomPublication: true,
		ExactInstanceFencing: true, DuplicateSafeMutations: true, CancellationSettlement: true,
	}
	registration := &corev1alpha1.AgentRuntime{ObjectMeta: teammateTestMeta("registered", "runtime-uid")}
	registration.Spec = corev1alpha1.AgentRuntimeRegistrySpec{
		ContractVersion: &contract,
		Capabilities: &corev1alpha1.AgentRuntimeCapabilitiesSpec{
			RuntimeInstanceID: "instance-1",
			Profile: &corev1alpha1.AgentRuntimeProfileSpec{
				Digest: digest, AdapterName: "agentkit-serve-acp", ProviderKind: "agentkit",
				Model: "reviewed-model", WorkspaceIntent: corev1alpha1.WorkspaceIntentRead,
			},
			MCPPolicy: &corev1alpha1.AgentRuntimeMCPPolicySpec{
				AllowedTools: []string{teammatepolicy.RuntimeReadToolName}, DisallowedTools: []string{}, ApprovalRequiredTools: []string{},
			},
			WorkspaceGovernance: governance,
		},
	}
	registration.Status = corev1alpha1.AgentRuntimeStatus{
		Ready: true, ObservedGeneration: 1,
		ObservedCapabilities: &corev1alpha1.AgentRuntimeObservedCapabilities{
			RuntimeInstanceID: "instance-1", RuntimeProfileDigest: digest, WorkspaceGovernance: governance.DeepCopy(),
		},
	}
	return registration
}

func TestTeammateHooksRuntimeReady(t *testing.T) {
	registered := func(f *teammateHookFixture, name string) {
		f.agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: name}}
	}
	for _, test := range []struct {
		name   string
		change func(*teammateHookFixture, *corev1alpha1.AgentRuntime)
		reason string
	}{
		{"built-in runtime", func(*teammateHookFixture, *corev1alpha1.AgentRuntime) {}, ""},
		{"registered runtime", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) { registered(f, "registered") }, ""},
		{"registered runtime that is not ready", func(f *teammateHookFixture, runtime *corev1alpha1.AgentRuntime) {
			registered(f, "registered")
			runtime.Status.Ready = false
		}, teammateReasonRuntimeUnavailable},
		{"missing registered runtime", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			registered(f, "absent")
		}, teammateReasonReferenceNotFound},
		{"missing Tool", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.teammate.Spec.Purview.Tools = []string{"absent"}
		}, teammateReasonReferenceNotFound},
		{"shell runtime", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex
		}, teammateReasonRuntimeIncompatible},
		{"runtime without a dedicated pool", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCopilot
		}, teammateReasonRuntimeIncompatible},
		{"no configured image", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.options.Tasks.ACPRuntimeImages = ACPRuntimeImages{}
		}, teammateReasonRuntimeUnavailable},
		{"no provider proxy", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.options.ProviderProxy = RuntimePoolProviderProxyConfig{}
		}, teammateReasonRuntimeUnavailable},
		{"provider not served by the proxy", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.options.Tasks.ACPProviderProxyEntraIdentity = "managed"
		}, teammateReasonRuntimeIncompatible},
		{"rejected by the Task planner", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.agent.Spec.Execution = &corev1alpha1.ExecutionSpec{RuntimeClassName: "sandbox"}
		}, teammateReasonRuntimeIncompatible},
		{"another Agent", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			f.agent.Name = "other"
		}, teammateReasonRuntimeUnavailable},
		{"unreadable registration", func(f *teammateHookFixture, _ *corev1alpha1.AgentRuntime) {
			registered(f, "registered")
			f.options.Tasks.APIReader = teammateHookFailingReader{Reader: f.client}
		}, teammateReasonRuntimeUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTeammateHookFixture(t)
			registration := teammateHookRegistration()
			test.change(f, registration)
			require.NoError(t, f.client.Create(t.Context(), registration))
			requireTeammateHookResult(t, f.hooks(t).RuntimeReady(t.Context(), f.teammate, f.agent), test.reason)
		})
	}
}

type teammateHookRecords struct {
	task       *corev1alpha1.Task
	attempt    *corev1alpha1.PromptAttempt
	projection *store.OutboxProjection
	turn       storagev1.TeammateTurn
	extra      []client.Object
	unverified bool
	failList   bool
}

func newTeammateHookRecords(t *testing.T) *teammateHookRecords {
	t.Helper()
	task := teammateHookTurnTask()
	digest, err := taskScopedRuntimeSessionCleanupDigest(teammateHookTaskUID, 1, "instance-1", teammateHookSession, 1)
	require.NoError(t, err)
	task.Status = corev1alpha1.TaskStatus{
		Phase: corev1alpha1.TaskPhaseSucceeded,
		Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateSucceeded, Outcome: corev1alpha1.TaskExecutionOutcomeSucceeded,
			Attempt: 1, PromptID: "prompt-1", RuntimeInstanceID: "instance-1", RuntimeSessionUID: teammateHookSession,
			RuntimeSessionGeneration: 1, RuntimeSessionCleanupDigest: digest,
		},
	}
	attemptID, err := promptAttemptIDFromTaskUID(task, task.UID)
	require.NoError(t, err)
	attempt := teammateHookAttempt(teammateHookTaskUID)
	attempt.Spec.ID = attemptID
	attempt.Status.SessionUID = teammateHookSession
	return &teammateHookRecords{
		task: task, attempt: attempt,
		projection: &store.OutboxProjection{
			ID:    standaloneTaskTerminalProjectionIDForUID(teammateTestNamespace, task.UID, 1),
			State: store.OutboxProjectionDelivered,
		},
		turn: storagev1.TeammateTurn{
			EntryID: teammateHookEntry, TaskName: teammateHookTask, TaskUID: teammateHookTaskUID, AttemptID: attemptID, State: "Running",
		},
	}
}

func teammateHookAttempt(taskUID string) *corev1alpha1.PromptAttempt {
	attempt := &corev1alpha1.PromptAttempt{ObjectMeta: teammateTestMeta("attempt-"+taskUID, "attempt-uid-"+taskUID)}
	attempt.Spec = corev1alpha1.PromptAttemptSpec{ID: "attempt-id-" + taskUID, TaskUID: taskUID, Attempt: 1, PromptID: "prompt-1"}
	attempt.Status.ExecutionState = corev1alpha1.PromptAttemptExecutionState(store.PromptExecutionSucceeded)
	attempt.Status.DeliveryState = corev1alpha1.PromptAttemptDeliveryState(store.PromptDeliveryNotRequested)
	return attempt
}

func teammateHookEffect(kind, aggregateID string, state store.ExternalEffectState) *corev1alpha1.ExternalEffect {
	effect := &corev1alpha1.ExternalEffect{ObjectMeta: teammateTestMeta("effect", "effect-uid")}
	effect.Spec = corev1alpha1.ExternalEffectSpec{ID: "effect-id", Kind: kind, AggregateID: aggregateID}
	effect.Status.State = corev1alpha1.ExternalEffectControlState(state)
	return effect
}

func teammateHookPublication(taskUID string) *corev1alpha1.Publication {
	publication := &corev1alpha1.Publication{ObjectMeta: teammateTestMeta("publication", "publication-uid")}
	publication.Spec.ID, publication.Spec.TaskUID = "publication-id", taskUID
	publication.Status.State = corev1alpha1.PublicationControlState(store.PublicationPreparing)
	return publication
}

func teammateHookPool(taskUID string, expires time.Time) *corev1alpha1.RuntimePool {
	pool := &corev1alpha1.RuntimePool{ObjectMeta: teammateTestMeta("pool", "pool-uid")}
	pool.Status.Capacity.Reservations = []corev1alpha1.RuntimePoolCapacityReservationStatus{{
		PoolUID: "pool-uid", TaskUID: taskUID, Attempt: 1, ControllerEpoch: 1, RuntimeInstanceID: "instance-1", PromptSlots: 1,
		ReservedAt: metav1.NewTime(expires.Add(-time.Minute)), ExpiresAt: metav1.NewTime(expires),
	}}
	return pool
}

func (r *teammateHookRecords) fixture(t *testing.T) *teammateHookFixture {
	t.Helper()
	objects := append([]client.Object{}, r.extra...)
	if r.task != nil {
		objects = append(objects, r.task)
	}
	if r.attempt != nil {
		objects = append(objects, r.attempt)
	}
	f := newTeammateHookFixture(t, objects...)
	f.control.projection = r.projection
	if r.failList {
		f.options.Tasks.APIReader = teammateHookFailingReader{Reader: f.client, lists: true}
	}
	return f
}

func TestTeammateHooksTurnSettled(t *testing.T) {
	now := time.Date(2026, 12, 14, 8, 59, 50, 0, time.UTC)
	for _, test := range []struct {
		name    string
		change  func(*teammateHookRecords)
		settled bool
		reason  string
	}{
		{"complete evidence", func(*teammateHookRecords) {}, true, ""},
		{"Task without execution", func(r *teammateHookRecords) {
			r.task.Status.Phase, r.task.Status.Execution = corev1alpha1.TaskPhaseFailed, nil
			r.attempt, r.projection, r.turn.AttemptID = nil, nil, ""
		}, true, ""},
		{"no bound Task", func(r *teammateHookRecords) { r.turn.TaskUID = "" }, false, ""},
		{"running Task", func(r *teammateHookRecords) { r.task.Status.Phase = corev1alpha1.TaskPhaseRunning }, false, ""},
		{"terminal phase with running execution", func(r *teammateHookRecords) {
			r.task.Status.Execution.State = corev1alpha1.TaskExecutionStateRunning
		}, false, ""},
		{"runtime session not cleaned up", func(r *teammateHookRecords) {
			r.task.Status.Execution.RuntimeSessionCleanupDigest = ""
		}, false, ""},
		{"running attempt", func(r *teammateHookRecords) {
			r.attempt.Status.ExecutionState = corev1alpha1.PromptAttemptExecutionState(store.PromptExecutionRunning)
		}, false, ""},
		{"unsettled delivery", func(r *teammateHookRecords) {
			r.attempt.Status.DeliveryState = corev1alpha1.PromptAttemptDeliveryState(store.PromptDeliveryValidating)
		}, false, ""},
		{"missing attempt while the Task exists", func(r *teammateHookRecords) { r.attempt = nil }, false, ""},
		{"different recorded attempt", func(r *teammateHookRecords) { r.turn.AttemptID = "other" }, false, ""},
		{"missing projection", func(r *teammateHookRecords) { r.projection = nil }, false, ""},
		{"undelivered projection", func(r *teammateHookRecords) { r.projection.State = store.OutboxProjectionPending }, false, ""},
		{"tool effect in flight", func(r *teammateHookRecords) {
			r.extra = []client.Object{teammateHookEffect(acpMCPToolEffectKind, teammateHookSession, store.ExternalEffectInFlight)}
		}, false, ""},
		{"finished tool effect", func(r *teammateHookRecords) {
			r.extra = []client.Object{teammateHookEffect(acpMCPToolEffectKind, teammateHookSession, store.ExternalEffectSucceeded)}
		}, true, ""},
		{"publication in progress", func(r *teammateHookRecords) {
			r.extra = []client.Object{teammateHookPublication(teammateHookTaskUID)}
		}, false, ""},
		{"active reservation", func(r *teammateHookRecords) {
			r.extra = []client.Object{teammateHookPool(teammateHookTaskUID, now.Add(time.Minute))}
		}, false, ""},
		{"expired reservation", func(r *teammateHookRecords) {
			r.extra = []client.Object{teammateHookPool(teammateHookTaskUID, now.Add(-time.Minute))}
		}, true, ""},
		{"Task that lost its provenance", func(r *teammateHookRecords) { r.unverified = true }, false, teammateReasonTaskConflict},
		{"Task and attempts removed", func(r *teammateHookRecords) { r.task, r.attempt = nil, nil }, true, ""},
		{"replacement Task under the same name", func(r *teammateHookRecords) {
			r.task.UID, r.attempt, r.unverified = "replacement", nil, true
		}, true, ""},
		{"removed Task with a running attempt", func(r *teammateHookRecords) {
			r.task = nil
			r.attempt.Status.ExecutionState = corev1alpha1.PromptAttemptExecutionState(store.PromptExecutionRunning)
		}, false, ""},
		{"removed Task with an unknown outcome", func(r *teammateHookRecords) {
			r.task = nil
			r.attempt.Status.ExecutionState = corev1alpha1.PromptAttemptExecutionState(store.PromptExecutionOutcomeUnknown)
		}, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			records := newTeammateHookRecords(t)
			test.change(records)
			verified := records.task.DeepCopy()
			if records.unverified {
				verified = nil
			}
			f := records.fixture(t)
			settled, err := f.hooks(t).TurnSettled(t.Context(), f.teammate, records.turn, verified)
			requireTeammateHookResult(t, err, test.reason)
			require.Equal(t, test.settled, settled)
		})
	}
}

func TestTeammateHooksNeverSettleOnUnreadableEvidence(t *testing.T) {
	records := newTeammateHookRecords(t)
	records.failList = true
	f := records.fixture(t)
	settled, err := f.hooks(t).TurnSettled(t.Context(), f.teammate, records.turn, records.task)
	require.Error(t, err)
	require.False(t, settled)

	f.inbox.claim = teammateHookClaim(teammateClaimRetiring, "")
	removed, err := f.hooks(t).RecordsRemoved(t.Context(), f.teammate)
	require.Error(t, err)
	require.False(t, removed)
}

func teammateHookSnapshot(t *testing.T, attempt *corev1alpha1.PromptAttempt, agentUID string) fakeSnapshotStore {
	t.Helper()
	body, err := json.Marshal(agentExecutionSnapshotBody{Agent: agentExecutionSnapshotAgent{UID: agentUID}})
	require.NoError(t, err)
	attempt.Spec.SnapshotDigest = store.CanonicalAgentExecutionSnapshotDigest(body)
	return fakeSnapshotStore{snapshot: &store.AgentExecutionSnapshot{
		TaskUID: attempt.Spec.TaskUID, Digest: attempt.Spec.SnapshotDigest, Body: body,
	}}
}

func TestTeammateHooksRecordsRemoved(t *testing.T) {
	const orphan = "orphan-task-uid"
	now := time.Date(2026, 12, 14, 8, 59, 50, 0, time.UTC)
	missing := fakeSnapshotStore{err: store.ErrNotFound}
	for _, test := range []struct {
		name    string
		state   string
		records func(*testing.T) ([]client.Object, fakeSnapshotStore)
		removed bool
		reason  string
	}{
		{"no records", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return nil, missing
		}, true, ""},
		{"claim not retiring", teammateClaimHeld, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return nil, missing
		}, false, ""},
		{"owned Task", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookTurnTask()}, missing
		}, false, ""},
		{"Task without its owner reference", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			task := teammateHookTurnTask()
			task.OwnerReferences = nil
			task.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{SchemaVersion: 1, Backend: corev1alpha1.AgentExecutionBackendRuntimePool, ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2, Agent: &corev1alpha1.AgentExecutionAgentRef{UID: "agent-uid"}}
			return []client.Object{task}, missing
		}, false, teammateReasonRetiring},
		{"unrelated running Task", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			task := &corev1alpha1.Task{ObjectMeta: teammateTestMeta("ordinary", "ordinary-uid")}
			attempt := teammateHookAttempt("ordinary-uid")
			attempt.Status.ExecutionState = corev1alpha1.PromptAttemptExecutionState(store.PromptExecutionRunning)
			return []client.Object{
				task, attempt, teammateHookPublication("ordinary-uid"), teammateHookPool("ordinary-uid", now.Add(time.Minute)),
				teammateHookEffect(teammateWorkspacePrepareKind, "ordinary-uid", store.ExternalEffectInFlight),
			}, missing
		}, true, ""},
		{"attempt left by a removed turn Task", teammateClaimRetiring, func(t *testing.T) ([]client.Object, fakeSnapshotStore) {
			attempt := teammateHookAttempt(orphan)
			snapshots := teammateHookSnapshot(t, attempt, "agent-uid")
			return []client.Object{attempt}, snapshots
		}, false, teammateReasonRetiring},
		{"attempt left by another Agent", teammateClaimRetiring, func(t *testing.T) ([]client.Object, fakeSnapshotStore) {
			attempt := teammateHookAttempt(orphan)
			snapshots := teammateHookSnapshot(t, attempt, "other-agent-uid")
			effect := teammateHookEffect(teammateWorkspacePrepareKind, orphan, store.ExternalEffectInFlight)
			return []client.Object{attempt, effect}, snapshots
		}, true, ""},
		{"attempt that cannot be attributed", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookAttempt(orphan)}, missing
		}, false, teammateReasonRetiring},
		{"attempt with a mismatched snapshot", teammateClaimRetiring, func(t *testing.T) ([]client.Object, fakeSnapshotStore) {
			attempt := teammateHookAttempt(orphan)
			snapshots := teammateHookSnapshot(t, attempt, "other-agent-uid")
			attempt.Spec.SnapshotDigest = "sha256:" + strings.Repeat("c", 64)
			return []client.Object{attempt}, snapshots
		}, false, teammateReasonRetiring},
		{"attempt older than the Teammate", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			attempt := teammateHookAttempt(orphan)
			attempt.CreationTimestamp = metav1.NewTime(now.Add(-24 * time.Hour))
			return []client.Object{attempt}, missing
		}, true, ""},
		{"orphaned effect in flight", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookEffect(teammateWorkspaceResolveKind, orphan, store.ExternalEffectInFlight)}, missing
		}, false, ""},
		{"finished effect receipt", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookEffect(teammateWorkspaceResolveKind, orphan, store.ExternalEffectSucceeded)}, missing
		}, true, ""},
		{"orphaned publication in progress", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookPublication(orphan)}, missing
		}, false, ""},
		{"orphaned active reservation", teammateClaimRetiring, func(*testing.T) ([]client.Object, fakeSnapshotStore) {
			return []client.Object{teammateHookPool(orphan, now.Add(time.Minute))}, missing
		}, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects, snapshots := test.records(t)
			f := newTeammateHookFixture(t, objects...)
			f.inbox.claim = teammateHookClaim(test.state, "")
			f.options.Tasks.AgentExecutionSnapshots = snapshots
			removed, err := f.hooks(t).RecordsRemoved(t.Context(), f.teammate)
			requireTeammateHookResult(t, err, test.reason)
			require.Equal(t, test.removed, removed)
		})
	}
}

func TestTeammateHooksRecordsRemovedRequiresItsClaim(t *testing.T) {
	f := newTeammateHookFixture(t)
	removed, err := f.hooks(t).RecordsRemoved(t.Context(), f.teammate)
	require.ErrorIs(t, err, storagev1.ErrConflict)
	require.False(t, removed)
}

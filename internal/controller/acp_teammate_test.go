package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	acpTeammateTestName           = "researcher"
	acpTeammateTestUID            = "teammate-uid"
	acpTeammateTestAgentUID       = "agent-uid"
	acpTeammateTestServiceAccount = "service-account-uid"
	acpTeammateTestEntry          = "entry-2"
	acpTeammateTestInput          = "private input about the orchard"
	acpTeammateTestHistory        = "earlier private reply about pears"
	acpTeammateTestCharter        = "Answer the owner about orchards."
	acpTeammateTestAttempt        = "attempt-1"
	acpTeammateTestReply          = "from runtime"
	acpTeammateTestClaimAction    = "claim-inspect"
)

type fakeACPTeammateStore struct {
	storagev1.TeammateInboxStore

	mu         sync.Mutex
	claim      storagev1.TeammateClaim
	turn       storagev1.TeammateTurn
	messages   []storagev1.TeammateMessage
	reply      string
	claimReads int
	requests   []storagev1.TeammateTurnRequest
	failures   map[string][]error
}

func newFakeACPTeammateStore(taskName string, taskUID types.UID) *fakeACPTeammateStore {
	created := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	return &fakeACPTeammateStore{
		claim: storagev1.TeammateClaim{
			UID: acpTeammateTestUID, AgentUID: acpTeammateTestAgentUID, ServiceAccountUID: acpTeammateTestServiceAccount,
			State: acpTeammateClaimHeld, ActiveEntryID: acpTeammateTestEntry, Generation: 2, StopGeneration: 1, Epoch: 3,
		},
		turn: storagev1.TeammateTurn{
			EntryID: acpTeammateTestEntry, TaskName: taskName, TaskUID: string(taskUID), State: acpTeammateTurnBound,
			ClaimGeneration: 1, StopGeneration: 1, Epoch: 3,
		},
		messages: []storagev1.TeammateMessage{
			{ID: "m1", EntryID: "entry-1", Order: 1, Epoch: 3, Kind: "message", Role: "user", Text: "first question", CreatedAt: created},
			{ID: "m2", EntryID: "entry-1", Order: 2, Epoch: 3, Kind: "reply", Role: "assistant", Text: acpTeammateTestHistory, CreatedAt: created},
			{ID: "m3", EntryID: acpTeammateTestEntry, Order: 3, Epoch: 3, Kind: "message", Role: "user", Text: acpTeammateTestInput, CreatedAt: created},
		},
		failures: make(map[string][]error),
	}
}

func (s *fakeACPTeammateStore) takeFailure(action string) error {
	pending := s.failures[action]
	if len(pending) == 0 {
		return nil
	}
	s.failures[action] = pending[1:]
	return pending[0]
}

func (s *fakeACPTeammateStore) ReconcileTeammateClaim(
	_ context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimReads++
	if err := s.takeFailure(acpTeammateTestClaimAction); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if request.Action != acpTeammateActionInspect {
		return storagev1.TeammateClaim{}, store.ErrConflict
	}
	if s.claim.UID == "" || request.UID != s.claim.UID || request.Namespace != acpDispatcherTestNamespace {
		return storagev1.TeammateClaim{}, store.ErrNotFound
	}
	return s.claim, nil
}

func (s *fakeACPTeammateStore) AdvanceTeammateTurn(
	_ context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if err := s.takeFailure(request.Action); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if request.UID != s.claim.UID || request.Generation != s.claim.Generation {
		return storagev1.TeammateTurn{}, store.ErrConflict
	}
	if request.EntryID != s.turn.EntryID {
		return storagev1.TeammateTurn{}, store.ErrNotFound
	}
	if request.Action == acpTeammateActionInspect {
		return s.turn, nil
	}
	if request.Fence.Epoch < 1 || request.TaskUID != s.turn.TaskUID || request.ClaimGeneration != s.turn.ClaimGeneration ||
		request.Epoch != s.turn.Epoch || request.StopGeneration != s.turn.StopGeneration {
		return storagev1.TeammateTurn{}, store.ErrConflict
	}
	if request.Action == acpTeammateActionBegin {
		return s.begin(request)
	}
	if request.AttemptID != s.turn.AttemptID {
		return storagev1.TeammateTurn{}, store.ErrConflict
	}
	return s.advanceStarted(request)
}

func (s *fakeACPTeammateStore) begin(request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	resumed := s.turn.State == acpTeammateTurnRunning && s.turn.AttemptID == request.AttemptID
	if s.claim.State != acpTeammateClaimHeld || (s.turn.State != acpTeammateTurnBound && !resumed) {
		return storagev1.TeammateTurn{}, store.ErrConflict
	}
	s.turn.State, s.turn.AttemptID = acpTeammateTurnRunning, request.AttemptID
	s.turn.SoulDigest, s.turn.CharterDigest = request.SoulDigest, request.CharterDigest
	s.turn.LeaseUntil = time.Now().Add(request.LeaseDuration)
	return s.turn, nil
}

func (s *fakeACPTeammateStore) advanceStarted(request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	switch request.Action {
	case acpTeammateActionReplay:
		replayed := s.turn
		replayed.Messages = slices.Clone(s.messages)
		return replayed, nil
	case acpTeammateActionStage:
		if s.turn.State != acpTeammateTurnRunning && (s.turn.State != acpTeammateTurnStaged || s.reply != request.Reply) {
			return storagev1.TeammateTurn{}, store.ErrConflict
		}
		s.turn.State, s.reply = acpTeammateTurnStaged, request.Reply
		return s.turn, nil
	case acpTeammateActionAdopt:
		if time.Now().Before(s.turn.LeaseUntil) {
			return storagev1.TeammateTurn{}, store.ErrConflict
		}
		s.turn.ClaimGeneration++
		s.turn.LeaseUntil = time.Now().Add(request.LeaseDuration)
		return s.turn, nil
	case acpTeammateActionFinish:
		s.turn.State, s.turn.Outcome = acpTeammateTurnCompleted, request.Outcome
		return s.turn, nil
	default:
		return storagev1.TeammateTurn{}, store.ErrConflict
	}
}

func (s *fakeACPTeammateStore) requested(action string) []storagev1.TeammateTurnRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matching []storagev1.TeammateTurnRequest
	for _, request := range s.requests {
		if request.Action == action {
			matching = append(matching, request)
		}
	}
	return matching
}

func (s *fakeACPTeammateStore) snapshot() (storagev1.TeammateTurn, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turn, s.reply
}

func (s *fakeACPTeammateStore) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimReads + len(s.requests)
}

func (s *fakeACPTeammateStore) suspend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claim.State = "Suspended"
	s.claim.StopGeneration++
}

func acpTeammateTestTurns(inbox *fakeACPTeammateStore) *ACPTeammateTurns {
	return &ACPTeammateTurns{
		Store: inbox,
		Scope: func(_ context.Context, ref ACPTeammateTurnRef) (ACPTeammateTurnScope, error) {
			return ACPTeammateTurnScope{
				TeammateScope: storagev1.TeammateScope{
					Namespace: ref.Namespace, UID: string(ref.TeammateUID), Issuer: "issuer", Subject: "owner", Generation: 2,
				},
				AgentUID: acpTeammateTestAgentUID, ServiceAccountUID: acpTeammateTestServiceAccount,
			}, nil
		},
		Ready: func(context.Context, ACPTeammateReadiness) error { return nil },
		Charter: func(context.Context, ACPTeammateTurnRef) (ACPTeammateCharter, error) {
			return ACPTeammateCharter{Text: acpTeammateTestCharter, Digest: agentcontext.Digest(acpTeammateTestCharter)}, nil
		},
	}
}

func acpTeammateTestOwner() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: acpTeammateKind,
		Name: acpTeammateTestName, UID: acpTeammateTestUID, Controller: new(true),
	}
}

func markACPTeammateTask(task *corev1alpha1.Task) {
	if task.Labels == nil {
		task.Labels = make(map[string]string)
	}
	if task.Annotations == nil {
		task.Annotations = make(map[string]string)
	}
	task.Labels[acpTeammateLabel] = acpTeammateTestName
	task.Annotations[acpTeammateEntryAnnotation] = acpTeammateTestEntry
	task.OwnerReferences = []metav1.OwnerReference{acpTeammateTestOwner()}
}

func restrictACPTeammateTools(task *corev1alpha1.Task) {
	task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{}, AllowBash: new(false)}
}

func markACPTeammateAgent(agent *corev1alpha1.Agent) {
	agent.Annotations = map[string]string{acpTeammateOnlyAnnotation: booleanTrueValue}
}

func requireACPTeammatePrivate(t *testing.T, value string) {
	t.Helper()
	for _, fragment := range []string{
		acpTeammateTestInput, acpTeammateTestHistory, acpTeammateTestCharter, acpTeammateTestReply, "hello ", "served-model",
		acpDispatcherToolTitle, acpDispatcherToolResultPath, "inspect repository", "provider retry recovered", "deterministic",
	} {
		require.NotContains(t, value, fragment)
	}
}

type acpTeammateUnitFixture struct {
	inbox      *fakeACPTeammateStore
	kube       client.Client
	dispatcher *ACPDispatcher
	task       *corev1alpha1.Task
	agent      *corev1alpha1.Agent
	turn       *acpTeammateTurn
}

func newACPTeammateUnitFixture(t *testing.T, soul string) *acpTeammateUnitFixture {
	t.Helper()
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Namespace: acpDispatcherTestNamespace, Name: acpDispatcherTestTaskName, UID: acpDispatcherTaskUID,
	}}
	markACPTeammateTask(task)
	restrictACPTeammateTools(task)
	agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{
		Namespace: acpDispatcherTestNamespace, Name: "agent", UID: acpTeammateTestAgentUID, Generation: 1,
	}}
	markACPTeammateAgent(agent)
	if soul != "" {
		agent.Spec.Soul = &corev1alpha1.SoulSource{Inline: soul}
	}
	resolved, err := agentcontext.ResolveSoul(t.Context(), nil, agent)
	require.NoError(t, err)
	kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task.DeepCopy(), agent.DeepCopy()).Build()
	inbox := newFakeACPTeammateStore(task.Name, task.UID)
	dispatcher := &ACPDispatcher{Client: kube, APIReader: kube, TeammateTurns: acpTeammateTestTurns(inbox)}
	bound := &verifiedAgentExecution{
		binding: &corev1alpha1.AgentExecutionBinding{Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace: agent.Namespace, Name: agent.Name, UID: agent.UID, Generation: 1,
		}},
		configuration: harnessv2.AgentSessionConfiguration{SystemPrompt: agentcontext.Compose("", resolved)},
		mcpConfiguration: harnessv2.MCPPolicyConfiguration{
			ToolPolicy: harnessv2.MCPToolPolicy{AllowedToolNames: []string{}},
		},
	}
	turn := dispatcher.newACPTeammateTurn(task, bound, acpTeammateTestAttempt, store.ControllerEpochFence{Epoch: 1})
	require.NotNil(t, turn)
	return &acpTeammateUnitFixture{inbox: inbox, kube: kube, dispatcher: dispatcher, task: task, agent: agent, turn: turn}
}

func acceptACPTeammatePrompt(string, string) (bool, error) { return true, nil }

func (f *acpTeammateUnitFixture) prepare(ctx context.Context) error {
	return f.turn.prepare(ctx, ctx, nil, harnessv2.RuntimeProfile{}, acceptACPTeammatePrompt)
}

func (f *acpTeammateUnitFixture) updateAgent(t *testing.T, change func(*corev1alpha1.Agent)) {
	t.Helper()
	agent := &corev1alpha1.Agent{}
	require.NoError(t, f.kube.Get(t.Context(), client.ObjectKeyFromObject(f.agent), agent))
	change(agent)
	require.NoError(t, f.kube.Update(t.Context(), agent))
}

func (f *acpTeammateUnitFixture) stream(t *testing.T, text string) {
	t.Helper()
	_, publish := f.turn.observe(harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: text},
	}})
	require.False(t, publish)
}

func (f *acpTeammateUnitFixture) complete(t *testing.T, text string) *harnessv2.Event {
	t.Helper()
	var content []harnessv2.ContentBlock
	if text != "" {
		content = []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: text}}
	}
	public, publish := f.turn.observe(harnessv2.Event{Type: harnessv2.EventCompleted, Completed: &harnessv2.CompletedEvent{
		StopReason: harnessv2.ACPStopReasonEndTurn,
		Result:     harnessv2.PromptResult{Content: content, Model: "served-model", Usage: harnessv2.UsageUpdate{InputTokens: 7, OutputTokens: 3}},
	}})
	require.True(t, publish)
	return &public
}

func acpTeammateEventText(t *testing.T, event *harnessv2.Event) string {
	t.Helper()
	require.NotNil(t, event)
	require.NotNil(t, event.Completed)
	require.Len(t, event.Completed.Result.Content, 1)
	return event.Completed.Result.Content[0].Text
}

func TestACPTeammateReferenceRequiresCompleteOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		change   func(*corev1alpha1.Task)
		evidence bool
		verified bool
	}{
		{name: "complete", change: func(*corev1alpha1.Task) {}, evidence: true, verified: true},
		{name: "ordinary", change: func(task *corev1alpha1.Task) {
			task.Labels, task.Annotations, task.OwnerReferences = nil, nil, nil
		}},
		{name: "label only", evidence: true, change: func(task *corev1alpha1.Task) {
			task.Annotations, task.OwnerReferences = nil, nil
		}},
		{name: "annotation only", evidence: true, change: func(task *corev1alpha1.Task) {
			task.Labels, task.OwnerReferences = nil, nil
		}},
		{name: "owner only", evidence: true, change: func(task *corev1alpha1.Task) {
			task.Labels, task.Annotations = nil, nil
		}},
		{name: "owner is not the controller", evidence: true, change: func(task *corev1alpha1.Task) {
			task.OwnerReferences[0].Controller = nil
		}},
		{name: "owner in another group", evidence: true, change: func(task *corev1alpha1.Task) {
			task.OwnerReferences[0].APIVersion = "example.test/v1"
		}},
		{name: "owner of another kind", evidence: true, change: func(task *corev1alpha1.Task) {
			task.OwnerReferences[0].Kind = "Agent"
		}},
		{name: "label names another teammate", evidence: true, change: func(task *corev1alpha1.Task) {
			task.Labels[acpTeammateLabel] = "other"
		}},
		{name: "blank entry", evidence: true, change: func(task *corev1alpha1.Task) {
			task.Annotations[acpTeammateEntryAnnotation] = " "
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
				Namespace: acpDispatcherTestNamespace, Name: acpDispatcherTestTaskName, UID: acpDispatcherTaskUID,
			}}
			markACPTeammateTask(task)
			test.change(task)
			require.Equal(t, test.evidence, acpTeammateEvidence(task))
			ref, verified := acpTeammateTurnReference(task)
			require.Equal(t, test.verified, verified)
			if verified {
				require.Equal(t, ACPTeammateTurnRef{
					Namespace: acpDispatcherTestNamespace, TeammateName: acpTeammateTestName, TeammateUID: acpTeammateTestUID,
					EntryID: acpTeammateTestEntry, TaskName: acpDispatcherTestTaskName, TaskUID: acpDispatcherTaskUID,
				}, ref)
			}
		})
	}
}

func TestACPTeammateVerifyFailsClosed(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("store unavailable")
	for _, test := range []struct {
		name   string
		change func(*testing.T, *acpTeammateUnitFixture)
		want   error
	}{
		{name: "bound turn", change: func(*testing.T, *acpTeammateUnitFixture) {}},
		{name: "running turn of the same attempt", change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnRunning, acpTeammateTestAttempt
		}},
		{name: "read-only tool", change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.ToolPolicy = harnessv2.MCPToolPolicy{
				AllowedToolNames: []string{"lookup"},
				Tools:            []harnessv2.MCPToolDescriptor{{Name: "lookup", Effect: harnessv2.MCPToolEffectReadOnly}},
			}
		}},
		{name: "partial task evidence", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.verified = false
		}},
		{name: "no configuration", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns = nil
		}},
		{name: "no store", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Store = nil
		}},
		{name: "no readiness hook", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Ready = nil
		}},
		{name: "generic session", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session"}
		}},
		{name: "write workspace", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentWrite}
		}},
		{name: "shell", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.ToolPolicy.AllowBash = true
		}},
		{name: "implicit tool set", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.ToolPolicy.AllowedToolNames = nil
		}},
		{name: "consequential tool", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.ToolPolicy = harnessv2.MCPToolPolicy{
				AllowedToolNames: []string{"deploy"},
				Tools:            []harnessv2.MCPToolDescriptor{{Name: "deploy", Effect: harnessv2.MCPToolEffectConsequential}},
			}
		}},
		{name: "tool without a descriptor", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.ToolPolicy.AllowedToolNames = []string{"unknown"}
		}},
		{name: "native permission requests", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.turn.bound.mcpConfiguration.NativePermissions = harnessv2.NativePermissionsAsk
		}},
		{name: "live task was replaced", want: errACPTeammateUnverified, change: func(t *testing.T, f *acpTeammateUnitFixture) {
			require.NoError(t, f.kube.Delete(t.Context(), f.task.DeepCopy()))
			replacement := f.task.DeepCopy()
			replacement.UID, replacement.ResourceVersion = "replacement-uid", ""
			require.NoError(t, f.kube.Create(t.Context(), replacement))
		}},
		{name: "live task is gone", want: errACPTeammateUnverified, change: func(t *testing.T, f *acpTeammateUnitFixture) {
			require.NoError(t, f.kube.Delete(t.Context(), f.task.DeepCopy()))
		}},
		{name: "claim is missing", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim = storagev1.TeammateClaim{}
		}},
		{name: "claim is suspended", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.suspend()
		}},
		{name: "claim generation moved", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.Generation++
		}},
		{name: "claim names another agent", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.AgentUID = "other-agent"
		}},
		{name: "claim names another service account", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.ServiceAccountUID = "other-service-account"
		}},
		{name: "another entry is active", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.ActiveEntryID = "entry-9"
		}},
		{name: "stop generation moved", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.StopGeneration++
		}},
		{name: "conversation epoch moved", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.claim.Epoch++
		}},
		{name: "entry belongs to another task", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.TaskUID = "other-task-uid"
		}},
		{name: "entry was run by another attempt", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnRunning, "attempt-0"
		}},
		{name: "reply is already staged", want: errACPTeammateUnverified, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnStaged, acpTeammateTestAttempt
		}},
		{name: "task is not bound yet", want: errACPTeammateNotReady, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.State, f.inbox.turn.TaskUID = acpTeammateTurnClaimed, ""
		}},
		{name: "store is unavailable", want: unavailable, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.failures[acpTeammateTestClaimAction] = []error{unavailable}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, "")
			test.change(t, f)
			err := f.turn.verify(t.Context())
			if test.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, test.want)
			_, refused := errors.AsType[*acpTeammateRefusal](err)
			_, wantRefused := errors.AsType[*acpTeammateRefusal](test.want)
			require.Equal(t, wantRefused, refused)
		})
	}
}

func TestACPTeammatePrepareComposesPrivatePrompt(t *testing.T) {
	t.Parallel()
	const soul = "Prefer short answers."
	for _, test := range []struct {
		name       string
		soul       string
		soulDigest string
	}{
		{name: "without a soul", soulDigest: agentcontext.Digest("")},
		{name: "with a soul", soul: soul, soulDigest: agentcontext.Digest(soul)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, test.soul)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			require.NoError(t, f.prepare(ctx))

			begins := f.inbox.requested(acpTeammateActionBegin)
			require.Len(t, begins, 1)
			require.Equal(t, test.soulDigest, begins[0].SoulDigest)
			require.Equal(t, agentcontext.Digest(acpTeammateTestCharter), begins[0].CharterDigest)
			require.Equal(t, acpTeammateTestAttempt, begins[0].AttemptID)
			require.Greater(t, begins[0].LeaseDuration, acpTeammateLeaseMargin)
			require.LessOrEqual(t, begins[0].LeaseDuration, acpTeammateLeaseMargin+5*time.Minute)
			require.Len(t, f.inbox.requested(acpTeammateActionReplay), 1)

			require.Contains(t, f.turn.bootstrap, acpTeammateTestCharter)
			require.Contains(t, f.turn.bootstrap, acpTeammateTestHistory)
			require.NotContains(t, f.turn.bootstrap, acpTeammateTestInput)
			require.Contains(t, f.turn.userPrompt, acpTeammateTestInput)
			require.NotContains(t, f.turn.userPrompt, acpTeammateTestHistory)
		})
	}
}

func TestACPTeammatePrepareRefusesChangedConfiguration(t *testing.T) {
	t.Parallel()
	const soul = "Prefer short answers."
	for _, test := range []struct {
		name   string
		change func(*testing.T, *acpTeammateUnitFixture)
		want   error
	}{
		{name: "soul changed after binding", want: errACPTeammateConfigurationConflict, change: func(t *testing.T, f *acpTeammateUnitFixture) {
			f.updateAgent(t, func(agent *corev1alpha1.Agent) { agent.Spec.Soul.Inline = "Prefer long answers." })
		}},
		{name: "soul removed after binding", want: errACPTeammateConfigurationConflict, change: func(t *testing.T, f *acpTeammateUnitFixture) {
			f.updateAgent(t, func(agent *corev1alpha1.Agent) { agent.Spec.Soul = nil })
		}},
		{name: "epoch pinned another soul", want: errACPTeammateConfigurationConflict, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.SoulDigest = agentcontext.Digest("another soul")
		}},
		{name: "epoch pinned another charter", want: errACPTeammateConfigurationConflict, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.inbox.turn.CharterDigest = agentcontext.Digest("another charter")
		}},
		{name: "charter digest mismatch", want: errACPTeammateConfigurationConflict, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Charter = func(context.Context, ACPTeammateTurnRef) (ACPTeammateCharter, error) {
				return ACPTeammateCharter{Text: acpTeammateTestCharter, Digest: agentcontext.Digest("stale")}, nil
			}
		}},
		{name: "blank charter", want: errACPTeammateConfigurationConflict, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Charter = func(context.Context, ACPTeammateTurnRef) (ACPTeammateCharter, error) {
				return ACPTeammateCharter{Text: " ", Digest: agentcontext.Digest(" ")}, nil
			}
		}},
		{name: "agent is no longer reserved", want: errACPTeammateUnverified, change: func(t *testing.T, f *acpTeammateUnitFixture) {
			f.updateAgent(t, func(agent *corev1alpha1.Agent) { agent.Annotations = nil })
		}},
		{name: "readiness refused", want: errACPTeammateUnsupported, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Ready = func(context.Context, ACPTeammateReadiness) error {
				return fmt.Errorf("purview: %w", ErrACPTeammateTurnRefused)
			}
		}},
		{name: "readiness is transient", want: context.DeadlineExceeded, change: func(_ *testing.T, f *acpTeammateUnitFixture) {
			f.dispatcher.TeammateTurns.Ready = func(context.Context, ACPTeammateReadiness) error { return context.DeadlineExceeded }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, soul)
			test.change(t, f)
			require.ErrorIs(t, f.prepare(t.Context()), test.want)
			require.Empty(t, f.inbox.requested(acpTeammateActionBegin))
			require.Empty(t, f.inbox.requested(acpTeammateActionReplay))
			require.Empty(t, f.turn.userPrompt)
		})
	}
}

func TestACPTeammatePrepareReconcilesBeginConflict(t *testing.T) {
	t.Parallel()
	t.Run("next turn conflicts with epoch configuration", func(t *testing.T) {
		t.Parallel()
		f := newACPTeammateUnitFixture(t, "")
		f.inbox.failures[acpTeammateActionBegin] = []error{store.ErrSessionConfigurationMismatch}
		require.ErrorIs(t, f.prepare(t.Context()), errACPTeammateConfigurationConflict)
		require.Len(t, f.inbox.requested(acpTeammateActionBegin), 1)
		require.Empty(t, f.inbox.requested(acpTeammateActionReplay))
		require.Empty(t, f.turn.userPrompt)
	})
	t.Run("unchanged claim is retried", func(t *testing.T) {
		t.Parallel()
		f := newACPTeammateUnitFixture(t, "")
		f.inbox.failures[acpTeammateActionBegin] = []error{store.ErrConflict}
		err := f.prepare(t.Context())
		require.ErrorIs(t, err, store.ErrNotReady)
		_, refused := errors.AsType[*acpTeammateRefusal](err)
		require.False(t, refused)
	})
	t.Run("lost claim is refused", func(t *testing.T) {
		t.Parallel()
		f := newACPTeammateUnitFixture(t, "")
		charter := f.dispatcher.TeammateTurns.Charter
		f.dispatcher.TeammateTurns.Charter = func(ctx context.Context, ref ACPTeammateTurnRef) (ACPTeammateCharter, error) {
			f.inbox.suspend()
			return charter(ctx, ref)
		}
		require.ErrorIs(t, f.prepare(t.Context()), errACPTeammateUnverified)
		require.Empty(t, f.inbox.requested(acpTeammateActionReplay))
	})
}

func acpTeammateTestMessage(order int64, entryID, role, text string) storagev1.TeammateMessage {
	kind := "message"
	if role == "assistant" {
		kind = "reply"
	}
	return storagev1.TeammateMessage{
		ID: fmt.Sprintf("m%d", order), EntryID: entryID, Order: order, Kind: kind, Role: role, Text: text,
	}
}

func TestComposeACPTeammatePromptKeepsNewestWholeTurns(t *testing.T) {
	t.Parallel()
	messages := []storagev1.TeammateMessage{
		acpTeammateTestMessage(7, "current", "user", "now"),
		acpTeammateTestMessage(1, "oldest", "user", "oldest question"),
		acpTeammateTestMessage(2, "oldest", "assistant", strings.Repeat("a", 50<<10)),
		acpTeammateTestMessage(3, "middle", "user", "middle question"),
		acpTeammateTestMessage(4, "middle", "assistant", strings.Repeat("b", 50<<10)),
		acpTeammateTestMessage(5, "newest", "user", "newest question"),
		acpTeammateTestMessage(6, "newest", "assistant", strings.Repeat("c", 50<<10)),
	}
	bootstrap, userPrompt, err := composeACPTeammatePrompt(messages, "current", "boundary", "charter", acceptACPTeammatePrompt)
	require.NoError(t, err)
	require.NotContains(t, bootstrap, "oldest")
	require.Less(t, strings.Index(bootstrap, "middle question"), strings.Index(bootstrap, "newest question"))
	require.Contains(t, bootstrap, strings.Repeat("b", 50<<10))
	require.Contains(t, userPrompt, "\nnow\n")

	shrunk, _, err := composeACPTeammatePrompt(messages, "current", "boundary", "charter", func(bootstrap, _ string) (bool, error) {
		return len(bootstrap) < 60<<10, nil
	})
	require.NoError(t, err)
	require.NotContains(t, shrunk, "middle question")
	require.Contains(t, shrunk, "newest question")

	_, _, err = composeACPTeammatePrompt(messages, "current", "boundary", "charter", func(string, string) (bool, error) {
		return false, nil
	})
	require.ErrorIs(t, err, errACPTeammateInputTooLarge)
}

func TestComposeACPTeammatePromptBoundsInputByBytes(t *testing.T) {
	t.Parallel()
	const character = "界"
	largest := strings.Repeat(character, acpTeammateWindowBytes/len(character))
	history := acpTeammateTestMessage(1, "earlier", "user", "earlier question")

	bootstrap, userPrompt, err := composeACPTeammatePrompt(
		[]storagev1.TeammateMessage{history, acpTeammateTestMessage(2, "current", "user", largest)},
		"current", "boundary", "charter", acceptACPTeammatePrompt,
	)
	require.NoError(t, err)
	require.NotContains(t, bootstrap, "earlier question")
	require.Contains(t, userPrompt, largest)
	require.Contains(t, userPrompt, fmt.Sprintf("bytes=%d", len(largest)))

	_, _, err = composeACPTeammatePrompt(
		[]storagev1.TeammateMessage{acpTeammateTestMessage(2, "current", "user", largest+character)},
		"current", "boundary", "charter", acceptACPTeammatePrompt,
	)
	require.ErrorIs(t, err, errACPTeammateInputTooLarge)
}

func TestComposeACPTeammatePromptRejectsAmbiguousInput(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		messages []storagev1.TeammateMessage
	}{
		{name: "missing"},
		{name: "duplicate", messages: []storagev1.TeammateMessage{
			acpTeammateTestMessage(1, "current", "user", "one"), acpTeammateTestMessage(2, "current", "user", "two"),
		}},
		{name: "reply in place of the input", messages: []storagev1.TeammateMessage{
			acpTeammateTestMessage(1, "current", "assistant", "one"),
		}},
		{name: "blank", messages: []storagev1.TeammateMessage{acpTeammateTestMessage(1, "current", "user", " \n")}},
		{name: "invalid text", messages: []storagev1.TeammateMessage{acpTeammateTestMessage(1, "current", "user", "\xff")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := composeACPTeammatePrompt(test.messages, "current", "boundary", "charter", acceptACPTeammatePrompt)
			require.ErrorIs(t, err, errACPTeammateUnverified)
		})
	}
}

func TestACPTeammateCheckedReplyWithholdsSecrets(t *testing.T) {
	t.Parallel()
	token := "ghp_" + strings.Repeat("a", 36)
	for name, candidate := range map[string]string{
		"provider token":    "The value is " + token,
		"assignment":        "password: " + strings.Repeat("hunter", 3),
		"private key":       "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("A", 64),
		"invalid text":      "broken \xff text",
		"authorization":     "Authorization: Bearer " + strings.Repeat("b", 32),
		"invisible divider": "The value is " + token[:12] + "\u200b" + token[12:],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reply, refused := acpTeammateCheckedReply(candidate)
			require.True(t, refused)
			require.Equal(t, acpTeammateRefusalReply, reply)
		})
	}
	for _, candidate := range []string{"The orchard has twelve trees.", acpTeammateRefusalReply} {
		reply, refused := acpTeammateCheckedReply(candidate)
		require.False(t, refused)
		require.Equal(t, candidate, reply)
	}
}

func TestACPTeammateObservePublishesOnlyOpaqueEvents(t *testing.T) {
	t.Parallel()
	usage := &harnessv2.UsageUpdate{InputTokens: 7, OutputTokens: 3}
	for _, test := range []struct {
		name    string
		event   harnessv2.Event
		publish bool
	}{
		{name: "assistant", event: harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
			Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: acpTeammateTestReply},
		}}},
		{name: "tool", event: harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
			Kind: harnessv2.UpdateToolCall, ToolCall: &harnessv2.ToolCallUpdate{ToolCallID: "call", Title: acpDispatcherToolTitle},
		}}},
		{name: "plan", event: harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
			Kind: harnessv2.UpdatePlan, Plan: &harnessv2.PlanUpdate{Entries: []harnessv2.PlanEntry{{Content: "inspect repository"}}},
		}}},
		{name: "diagnostic", event: harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
			Kind: harnessv2.UpdateDiagnostic, Diagnostic: &harnessv2.DiagnosticUpdate{Code: "code", Message: acpTeammateTestInput},
		}}},
		{name: "empty update", event: harnessv2.Event{Type: harnessv2.EventUpdate}},
		{name: "usage", publish: true, event: harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
			Kind: harnessv2.UpdateUsage, Usage: usage,
			AssistantMessage: &harnessv2.AssistantMessageChunk{Text: acpTeammateTestReply},
		}}},
		{name: "failed", publish: true, event: harnessv2.Event{Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{
			StopReason: harnessv2.ACPStopReasonRefusal, Code: "deterministic", Message: acpTeammateTestInput, Usage: usage,
		}}},
		{name: "cancelled", publish: true, event: harnessv2.Event{Type: harnessv2.EventCancelled, Cancelled: &harnessv2.CancelledEvent{
			StopReason: harnessv2.ACPStopReasonCancelled, Reason: acpTeammateTestInput,
		}}},
		{name: "unknown", publish: true, event: harnessv2.Event{Type: harnessv2.EventOutcomeUnknown, OutcomeUnknown: &harnessv2.OutcomeUnknownEvent{
			Code: "deterministic", Message: acpTeammateTestInput,
		}}},
		{name: "completed", publish: true, event: harnessv2.Event{Type: harnessv2.EventCompleted, Completed: &harnessv2.CompletedEvent{
			StopReason: harnessv2.ACPStopReasonEndTurn, Result: harnessv2.PromptResult{
				Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: acpTeammateTestReply}}, Model: "served-model",
			},
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, "")
			public, publish := f.turn.observe(test.event)
			require.Equal(t, test.publish, publish)
			encoded, err := json.Marshal(public)
			require.NoError(t, err)
			requireACPTeammatePrivate(t, string(encoded))
		})
	}
}

func TestACPTeammateSettleReplyStagesCheckedText(t *testing.T) {
	t.Parallel()
	token := "ghp_" + strings.Repeat("a", 36)
	unavailable := errors.New(acpTeammateTestInput)
	for _, test := range []struct {
		name     string
		chunks   []string
		terminal string
		failures []error
		want     string
		stages   int
	}{
		{name: "terminal text", chunks: []string{"partial"}, terminal: "The orchard has twelve trees.", want: "The orchard has twelve trees.", stages: 1},
		{name: "streamed text", chunks: []string{"The orchard ", "has twelve trees."}, want: "The orchard has twelve trees.", stages: 1},
		{name: "secret split across chunks", chunks: []string{"The value is " + token[:9], token[9:]}, want: acpTeammateRefusalReply, stages: 1},
		{name: "secret in terminal text", chunks: []string{"harmless"}, terminal: token, want: acpTeammateRefusalReply, stages: 1},
		{name: "empty reply"},
		{name: "oversized stream", chunks: []string{strings.Repeat("a", 70<<10), strings.Repeat("b", 70<<10)}},
		{name: "oversized terminal", terminal: strings.Repeat("a", acpTeammateReplyBytes+1)},
		{name: "transient stage failure", terminal: "reply", failures: []error{unavailable}, want: "reply", stages: 2},
		{name: "stage conflict", terminal: "reply", failures: []error{store.ErrConflict}, stages: 1},
		{name: "stage unavailable", terminal: "reply", failures: []error{unavailable, unavailable, unavailable}, stages: acpTeammateStageAttempts},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, "")
			require.NoError(t, f.prepare(t.Context()))
			f.inbox.failures[acpTeammateActionStage] = test.failures
			for _, chunk := range test.chunks {
				f.stream(t, chunk)
			}
			settled := f.turn.settleReply(t.Context(), f.complete(t, test.terminal))
			turn, reply := f.inbox.snapshot()
			require.Len(t, f.inbox.requested(acpTeammateActionStage), test.stages)
			require.Zero(t, f.turn.assistant.Len())
			require.Nil(t, f.turn.completed)
			require.Equal(t, test.want, reply)
			if test.want == "" {
				require.Equal(t, harnessv2.EventFailed, settled.Type)
				require.Equal(t, acpTeammateFailureMessage, settled.Failed.Message)
				require.Equal(t, acpTeammateTurnRunning, turn.State)
				return
			}
			require.Equal(t, harnessv2.EventCompleted, settled.Type)
			require.Equal(t, f.turn.stageReference(), acpTeammateEventText(t, settled))
			require.Equal(t, uint64(7), settled.Completed.Result.Usage.InputTokens)
			require.Equal(t, acpTeammateTurnStaged, turn.State)
		})
	}
}

func TestACPTeammateSettleReplyDoesNotStageUnsuccessfulTurns(t *testing.T) {
	t.Parallel()
	f := newACPTeammateUnitFixture(t, "")
	require.NoError(t, f.prepare(t.Context()))
	f.stream(t, "partial private reply")
	terminal, publish := f.turn.observe(harnessv2.Event{Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{Code: "code", Message: "message"}})
	require.True(t, publish)
	require.Same(t, &terminal, f.turn.settleReply(t.Context(), &terminal))
	require.Empty(t, f.inbox.requested(acpTeammateActionStage))
	require.Zero(t, f.turn.assistant.Len())
}

func TestACPTeammatePublicErrorHidesContent(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{}
	source := errors.Join(store.ErrNotReady, &harnessv2.ClientError{
		Operation: "prompt", Kind: harnessv2.ClientErrorHTTP, StatusCode: 409, Message: acpTeammateTestInput,
	})
	require.Equal(t, source, acpTeammatePublicError(task, source))

	markACPTeammateTask(task)
	require.NoError(t, acpTeammatePublicError(task, nil))
	public := fmt.Errorf("dispatch: %w", acpTeammatePublicError(task, source))
	require.NotContains(t, public.Error(), acpTeammateTestInput)
	require.ErrorIs(t, public, store.ErrNotReady)
	clientErr, ok := errors.AsType[*harnessv2.ClientError](public)
	require.True(t, ok)
	require.Equal(t, 409, clientErr.StatusCode)
	require.Equal(t, harnessv2.ClientErrorHTTP, clientErr.Kind)
	require.Empty(t, clientErr.Message)
}

func acpTeammateTestProjection(state corev1alpha1.TaskExecutionState, phase corev1alpha1.TaskPhase) taskTerminalProjection {
	return taskTerminalProjection{Phase: phase, Execution: corev1alpha1.TaskExecutionStatus{State: state}}
}

func TestACPTeammateTerminalOutcome(t *testing.T) {
	t.Parallel()
	succeeded := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskPhaseSucceeded)
	failed := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateFailed, corev1alpha1.TaskPhaseFailed)
	workspaceLost := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskPhaseFailed)
	workspaceLost.Delivery = &corev1alpha1.TaskDeliveryStatus{Reason: acpRecoveredWorkspaceLostReason}
	for _, test := range []struct {
		name    string
		payload taskTerminalProjection
		change  func(*storagev1.TeammateClaim, *storagev1.TeammateTurn)
		want    string
	}{
		{name: "staged success", payload: succeeded, want: acpTeammateOutcomeSucceeded},
		{name: "success without a stage", payload: succeeded, want: acpTeammateOutcomeInterrupted,
			change: func(_ *storagev1.TeammateClaim, turn *storagev1.TeammateTurn) { turn.State = acpTeammateTurnRunning }},
		{name: "stage of another attempt", payload: succeeded, want: acpTeammateOutcomeInterrupted,
			change: func(_ *storagev1.TeammateClaim, turn *storagev1.TeammateTurn) { turn.AttemptID = "attempt-0" }},
		{name: "failure", payload: failed, want: acpTeammateOutcomeFailed},
		{name: "workspace lost", payload: workspaceLost, want: acpTeammateOutcomeInterrupted},
		{name: "unknown", want: acpTeammateOutcomeInterrupted,
			payload: acpTeammateTestProjection(corev1alpha1.TaskExecutionStateOutcomeUnknown, corev1alpha1.TaskPhaseFailed)},
		{name: "cancelled", want: acpTeammateOutcomeCancelled,
			payload: acpTeammateTestProjection(corev1alpha1.TaskExecutionStateCancelled, corev1alpha1.TaskPhaseCancelled)},
		{name: "suspended", payload: succeeded, want: acpTeammateOutcomeCancelled,
			change: func(claim *storagev1.TeammateClaim, _ *storagev1.TeammateTurn) { claim.State = "Suspended" }},
		{name: "stopped and resumed", payload: succeeded, want: acpTeammateOutcomeCancelled,
			change: func(claim *storagev1.TeammateClaim, _ *storagev1.TeammateTurn) { claim.StopGeneration++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			claim := storagev1.TeammateClaim{State: acpTeammateClaimHeld, StopGeneration: 1}
			turn := storagev1.TeammateTurn{State: acpTeammateTurnStaged, StopGeneration: 1, AttemptID: acpTeammateTestAttempt}
			if test.change != nil {
				test.change(&claim, &turn)
			}
			require.Equal(t, test.want, acpTeammateTerminalOutcome(test.payload, claim, turn, acpTeammateTestAttempt))
		})
	}
}

func TestSettleACPTeammateTurn(t *testing.T) {
	t.Parallel()
	succeeded := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskPhaseSucceeded)
	failed := acpTeammateTestProjection(corev1alpha1.TaskExecutionStateFailed, corev1alpha1.TaskPhaseFailed)
	unavailable := errors.New(acpTeammateTestInput)
	for _, test := range []struct {
		name     string
		payload  taskTerminalProjection
		change   func(*acpTeammateUnitFixture)
		want     error
		outcome  string
		finishes int
		adopts   int
	}{
		{name: "live lease", payload: succeeded, change: func(*acpTeammateUnitFixture) {}, outcome: acpTeammateOutcomeSucceeded, finishes: 1},
		{name: "expired lease", payload: succeeded, outcome: acpTeammateOutcomeSucceeded, finishes: 1, adopts: 1,
			change: func(f *acpTeammateUnitFixture) { f.inbox.turn.LeaseUntil = time.Now().Add(-time.Minute) }},
		{name: "one conflict", payload: succeeded, outcome: acpTeammateOutcomeSucceeded, finishes: 2,
			change: func(f *acpTeammateUnitFixture) {
				f.inbox.failures[acpTeammateActionFinish] = []error{store.ErrConflict}
			}},
		{name: "repeated conflict", payload: succeeded, want: store.ErrConflict, finishes: 2,
			change: func(f *acpTeammateUnitFixture) {
				f.inbox.failures[acpTeammateActionFinish] = []error{store.ErrConflict, store.ErrConflict}
			}},
		{name: "store unavailable", payload: succeeded, want: unavailable, finishes: 1,
			change: func(f *acpTeammateUnitFixture) {
				f.inbox.failures[acpTeammateActionFinish] = []error{unavailable}
			}},
		{name: "entry belongs to another task", payload: succeeded,
			change: func(f *acpTeammateUnitFixture) { f.inbox.turn.TaskUID = "other-task-uid" }},
		{name: "claim was released", payload: succeeded,
			change: func(f *acpTeammateUnitFixture) { f.inbox.claim = storagev1.TeammateClaim{} }},
		{name: "already completed", payload: succeeded, outcome: acpTeammateOutcomeFailed, change: func(f *acpTeammateUnitFixture) {
			f.inbox.turn.State, f.inbox.turn.Outcome = acpTeammateTurnCompleted, acpTeammateOutcomeFailed
		}},
		{name: "success without a store", payload: succeeded, want: store.ErrNotReady,
			change: func(f *acpTeammateUnitFixture) { f.dispatcher.TeammateTurns = nil }},
		{name: "failure without a store", payload: failed,
			change: func(f *acpTeammateUnitFixture) { f.dispatcher.TeammateTurns = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newACPTeammateUnitFixture(t, "")
			f.inbox.turn.State, f.inbox.turn.AttemptID = acpTeammateTurnStaged, acpTeammateTestAttempt
			f.inbox.turn.LeaseUntil = time.Now().Add(time.Hour)
			test.change(f)
			err := f.dispatcher.settleACPTeammateTurn(
				t.Context(), f.task, f.task.UID, acpTeammateTestAttempt, store.ControllerEpochFence{Epoch: 1}, test.payload,
			)
			if test.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, test.want)
				require.NotContains(t, err.Error(), acpTeammateTestInput)
			}
			turn, _ := f.inbox.snapshot()
			require.Equal(t, test.outcome, turn.Outcome)
			require.Len(t, f.inbox.requested(acpTeammateActionFinish), test.finishes)
			require.Len(t, f.inbox.requested(acpTeammateActionAdopt), test.adopts)
		})
	}
}

func TestSettleACPTeammateTurnIgnoresOrdinaryTasks(t *testing.T) {
	t.Parallel()
	inbox := newFakeACPTeammateStore(acpDispatcherTestTaskName, acpDispatcherTaskUID)
	dispatcher := &ACPDispatcher{TeammateTurns: acpTeammateTestTurns(inbox)}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Namespace: acpDispatcherTestNamespace, Name: acpDispatcherTestTaskName, UID: acpDispatcherTaskUID,
	}}
	require.Nil(t, dispatcher.newACPTeammateTurn(task, nil, acpTeammateTestAttempt, store.ControllerEpochFence{Epoch: 1}))
	require.NoError(t, dispatcher.settleACPTeammateTurn(
		t.Context(), task, task.UID, acpTeammateTestAttempt, store.ControllerEpochFence{Epoch: 1},
		acpTeammateTestProjection(corev1alpha1.TaskExecutionStateSucceeded, corev1alpha1.TaskPhaseSucceeded),
	))
	require.Zero(t, inbox.calls())
}

type acpTeammateRun struct {
	*taskScopedCreateConflictFixture
	inbox         *fakeACPTeammateStore
	prompts       atomic.Int32
	prompt        atomic.Pointer[harnessv2.StartPromptRequest]
	turnAtPrompt  atomic.Pointer[storagev1.TeammateTurn]
	runtimeCreate atomic.Int32
}

func newACPTeammateRun(
	t *testing.T,
	ctx context.Context,
	name string,
	taskUID types.UID,
	options dispatcherRuntimeServerOptions,
	onCreate func(*fakeACPTeammateStore),
	taskOptions ...func(*corev1alpha1.Task),
) *acpTeammateRun {
	t.Helper()
	run := &acpTeammateRun{inbox: newFakeACPTeammateStore(name, taskUID)}
	options.onPrompt = func(request harnessv2.StartPromptRequest) {
		turn, _ := run.inbox.snapshot()
		run.prompts.Add(1)
		run.prompt.Store(&request)
		run.turnAtPrompt.Store(&turn)
	}
	var agentOptions []func(*corev1alpha1.Agent)
	if len(taskOptions) > 0 {
		agentOptions = append(agentOptions, markACPTeammateAgent)
	}
	run.taskScopedCreateConflictFixture = newTaskScopedCreateConflictFixtureForAgent(
		t, ctx, name, taskUID, corev1alpha1.AgentRuntimeClaude, agentOptions,
		func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
			return newDispatcherRuntimeServerWithOptions(t, profile, digest, options, func(harnessv2.CreateRuntimeSessionRequest) {
				run.runtimeCreate.Add(1)
				if onCreate != nil {
					onCreate(run.inbox)
				}
			})
		}, append([]func(*corev1alpha1.Task){restrictACPTeammateTools}, taskOptions...)...,
	)
	run.dispatcher.TeammateTurns = acpTeammateTestTurns(run.inbox)
	return run
}

func (r *acpTeammateRun) requirePublicRecordsPrivate(t *testing.T, ctx context.Context) {
	t.Helper()
	task := r.currentTask(t, ctx)
	encoded, err := json.Marshal(task)
	require.NoError(t, err)
	requireACPTeammatePrivate(t, string(encoded))

	listed, err := r.dispatcher.EventStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
		Namespace: task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: task.Name, Limit: 100,
	})
	require.NoError(t, err)
	encoded, err = json.Marshal(listed)
	require.NoError(t, err)
	requireACPTeammatePrivate(t, string(encoded))

	attempt, err := r.dispatcher.Store.GetPromptAttempt(ctx, r.attemptID)
	require.NoError(t, err)
	encoded, err = json.Marshal(attempt)
	require.NoError(t, err)
	requireACPTeammatePrivate(t, string(encoded))

	projection, err := r.dispatcher.Store.GetOutboxProjection(ctx, standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, 1))
	require.NoError(t, err)
	requireACPTeammatePrivate(t, string(projection.Payload))

	receipt, err := r.controlStore.GetPromptResultReceipt(ctx, r.attemptID)
	if !errors.Is(err, store.ErrNotFound) {
		require.NoError(t, err)
		requireACPTeammatePrivate(t, string(receipt.Data))
	}
}

func TestACPDispatcherRunsTeammateTurnPrivately(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := newACPTeammateRun(t, ctx, "teammate-success", "a1a1a1a1-0000-4000-8000-000000000001",
		dispatcherRuntimeServerOptions{}, nil, markACPTeammateTask)
	defer run.stop()
	dispatchQueuedTask(ctx, t, run.dispatcher, run.task.DeepCopy())

	require.EqualValues(t, 1, run.prompts.Load())
	require.Equal(t, acpTeammateTurnRunning, run.turnAtPrompt.Load().State)
	require.Equal(t, run.attemptID, run.turnAtPrompt.Load().AttemptID)
	var sealed strings.Builder
	for _, block := range run.prompt.Load().Input.Content {
		sealed.WriteString(block.Text)
	}
	require.Contains(t, sealed.String(), acpTeammateTestCharter)
	require.Contains(t, sealed.String(), acpTeammateTestHistory)
	require.Contains(t, sealed.String(), acpTeammateTestInput)
	require.NotContains(t, sealed.String(), run.task.Spec.Prompt)

	turn, reply := run.inbox.snapshot()
	require.Equal(t, acpTeammateTurnCompleted, turn.State)
	require.Equal(t, acpTeammateOutcomeSucceeded, turn.Outcome)
	require.Equal(t, acpTeammateTestReply, reply)

	completed := run.currentTask(t, ctx)
	require.Equal(t, corev1alpha1.TaskExecutionStateSucceeded, completed.Status.Execution.State)
	require.Nil(t, completed.Spec.SessionRef)
	result, err := run.dispatcher.ResultStore.GetResult(ctx, completed.Namespace, completed.Name)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(result), acpTeammateStageReferencePrefix))
	requireACPTeammatePrivate(t, string(result))
	run.requirePublicRecordsPrivate(t, ctx)
}

func TestACPDispatcherSettlesUnsuccessfulTeammateTurns(t *testing.T) {
	t.Parallel()
	for index, test := range []struct {
		name     string
		terminal harnessv2.EventType
		state    corev1alpha1.TaskExecutionState
		outcome  string
	}{
		{name: "teammate-failed", terminal: harnessv2.EventFailed, state: corev1alpha1.TaskExecutionStateFailed, outcome: acpTeammateOutcomeFailed},
		{name: "teammate-cancelled", terminal: harnessv2.EventCancelled, state: corev1alpha1.TaskExecutionStateCancelled, outcome: acpTeammateOutcomeCancelled},
		{name: "teammate-unknown", terminal: harnessv2.EventOutcomeUnknown, state: corev1alpha1.TaskExecutionStateOutcomeUnknown, outcome: acpTeammateOutcomeInterrupted},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			taskUID := types.UID(fmt.Sprintf("a2a2a2a2-0000-4000-8000-%012d", index+1))
			run := newACPTeammateRun(t, ctx, test.name, taskUID, dispatcherRuntimeServerOptions{
				terminalEvents: map[harnessv2.PromptID]harnessv2.EventType{harnessv2.PromptID("prompt-" + string(taskUID) + "-1"): test.terminal},
			}, nil, markACPTeammateTask)
			defer run.stop()
			dispatchQueuedTask(ctx, t, run.dispatcher, run.task.DeepCopy())

			turn, reply := run.inbox.snapshot()
			require.Equal(t, acpTeammateTurnCompleted, turn.State)
			require.Equal(t, test.outcome, turn.Outcome)
			require.Empty(t, reply)
			require.Equal(t, test.state, run.currentTask(t, ctx).Status.Execution.State)
			run.requirePublicRecordsPrivate(t, ctx)
		})
	}
}

func TestACPDispatcherRefusesUnverifiedTeammateTasks(t *testing.T) {
	t.Parallel()
	t.Run("forged label", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		run := newACPTeammateRun(t, ctx, "teammate-forged", "a3a3a3a3-0000-4000-8000-000000000001",
			dispatcherRuntimeServerOptions{}, nil, markACPTeammateTask)
		defer run.stop()
		forged := run.task.DeepCopy()
		forged.OwnerReferences = nil
		delete(forged.Annotations, acpTeammateEntryAnnotation)
		_, _, err := loadTeammateBrokerTurn(ctx, run.dispatcher.APIReader, forged)
		require.ErrorIs(t, err, errTeammateBrokerDenied)
		_, ok := acpTeammateTurnReference(forged)
		require.False(t, ok)
		require.Zero(t, run.inbox.calls())
		require.Zero(t, run.runtimeCreate.Load())
		require.Zero(t, run.prompts.Load())
	})
	t.Run("store not configured", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		run := newACPTeammateRun(t, ctx, "teammate-unsupported", "a3a3a3a3-0000-4000-8000-000000000002",
			dispatcherRuntimeServerOptions{}, nil, markACPTeammateTask)
		defer run.stop()
		run.dispatcher.TeammateTurns = nil
		run.dispatcher.EventStore = run.controlStore
		task, _, err := run.dispatcher.reserveTask(ctx, run.task.DeepCopy())
		require.NoError(t, err)
		require.Nil(t, task)
		execution := run.currentTask(t, ctx).Status.Execution
		require.Equal(t, corev1alpha1.TaskExecutionStateFailed, execution.State)
		require.Equal(t, errACPTeammateUnsupported.reason, execution.Reason)
		require.Zero(t, run.runtimeCreate.Load())
		require.Zero(t, run.prompts.Load())
	})
	t.Run("suspended while the runtime starts", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		run := newACPTeammateRun(t, ctx, "teammate-suspended", "a3a3a3a3-0000-4000-8000-000000000003",
			dispatcherRuntimeServerOptions{}, func(inbox *fakeACPTeammateStore) { inbox.suspend() }, markACPTeammateTask)
		defer run.stop()
		dispatchQueuedTask(ctx, t, run.dispatcher, run.task.DeepCopy())
		require.EqualValues(t, 1, run.runtimeCreate.Load())
		require.Zero(t, run.prompts.Load())
		require.Empty(t, run.inbox.requested(acpTeammateActionReplay))
		turn, _ := run.inbox.snapshot()
		require.Equal(t, acpTeammateTurnCompleted, turn.State)
		require.Equal(t, acpTeammateOutcomeCancelled, turn.Outcome)
		run.requirePublicRecordsPrivate(t, ctx)
	})
}

func TestACPDispatcherLeavesOrdinaryTasksUnchanged(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := newACPTeammateRun(t, ctx, "ordinary-task", "a4a4a4a4-0000-4000-8000-000000000001", dispatcherRuntimeServerOptions{}, nil)
	defer run.stop()
	dispatchQueuedTask(ctx, t, run.dispatcher, run.task.DeepCopy())

	require.Zero(t, run.inbox.calls())
	require.EqualValues(t, 1, run.prompts.Load())
	content := run.prompt.Load().Input.Content
	require.Equal(t, run.task.Spec.Prompt, content[len(content)-1].Text)
	result, err := run.dispatcher.ResultStore.GetResult(ctx, run.task.Namespace, run.task.Name)
	require.NoError(t, err)
	require.Equal(t, acpTeammateTestReply, string(result))
	listed, err := run.dispatcher.EventStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
		Namespace: run.task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: run.task.Name, Limit: 100,
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(listed)
	require.NoError(t, err)
	require.Contains(t, string(encoded), acpTeammateTestReply)
}

func configureACPTeammateRecovery(t *testing.T, fixture *recoveryFixture, state string) (*corev1alpha1.Task, *fakeACPTeammateStore) {
	t.Helper()
	task := &corev1alpha1.Task{}
	key := client.ObjectKey{Namespace: acpDispatcherTestNamespace, Name: acpDispatcherTestTaskName}
	require.NoError(t, fixture.kubeClient.Get(fixture.ctx, key, task))
	markACPTeammateTask(task)
	require.NoError(t, fixture.kubeClient.Update(fixture.ctx, task))
	inbox := newFakeACPTeammateStore(task.Name, task.UID)
	inbox.turn.State, inbox.turn.AttemptID = state, fixture.attemptID
	inbox.turn.LeaseUntil = time.Now().Add(-time.Minute)
	fixture.dispatcher.TeammateTurns = acpTeammateTestTurns(inbox)
	return task, inbox
}

func TestACPDispatcherRecoversStagedTeammateReply(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixture(t, store.PromptExecutionSucceeded)
	defer fixture.close(t)
	task, inbox := configureACPTeammateRecovery(t, fixture, acpTeammateTurnStaged)
	inbox.reply = "staged before the restart"
	inbox.failures[acpTeammateActionFinish] = []error{errors.New(acpTeammateTestInput)}
	reference := acpTeammateStageReferencePrefix + "opaque"
	require.NoError(t, fixture.controlStore.SaveResult(fixture.ctx, task.Namespace, task.Name, []byte(reference)))
	projectionID := standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, 1)

	err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx)
	require.Error(t, err)
	require.NotContains(t, err.Error(), acpTeammateTestInput)
	_, err = fixture.dispatcher.Store.GetOutboxProjection(fixture.ctx, projectionID)
	require.ErrorIs(t, err, store.ErrNotFound)

	require.NoError(t, fixture.dispatcher.recoverStaleAttempts(fixture.ctx))
	turn, reply := inbox.snapshot()
	require.Equal(t, acpTeammateTurnCompleted, turn.State)
	require.Equal(t, acpTeammateOutcomeSucceeded, turn.Outcome)
	require.EqualValues(t, 2, turn.ClaimGeneration)
	require.Equal(t, "staged before the restart", reply)
	require.Len(t, inbox.requested(acpTeammateActionAdopt), 1)
	require.Empty(t, inbox.requested(acpTeammateActionStage))
	require.Empty(t, inbox.requested(acpTeammateActionReplay))
	_, err = fixture.dispatcher.Store.GetOutboxProjection(fixture.ctx, projectionID)
	require.NoError(t, err)
	result, err := fixture.controlStore.GetResult(fixture.ctx, task.Namespace, task.Name)
	require.NoError(t, err)
	require.Equal(t, reference, string(result))
}

func TestACPDispatcherInterruptsTeammateTurnLostBeforeStaging(t *testing.T) {
	t.Parallel()
	fixture := newACPRecoveryFixture(t, store.PromptExecutionRunning)
	defer fixture.close(t)
	_, inbox := configureACPTeammateRecovery(t, fixture, acpTeammateTurnRunning)
	task := configureRecoveryJournalIdentity(t, fixture)
	appendRecoveryPromptTerminal(t, fixture, task, harnessv2.EventOutcomeUnknown, false)

	require.NoError(t, fixture.dispatcher.recoverStaleAttempts(fixture.ctx))
	attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
	require.NoError(t, err)
	require.Equal(t, store.PromptExecutionOutcomeUnknown, attempt.ExecutionState)
	turn, reply := inbox.snapshot()
	require.Equal(t, acpTeammateTurnCompleted, turn.State)
	require.Equal(t, acpTeammateOutcomeInterrupted, turn.Outcome)
	require.Empty(t, reply)
	require.Len(t, inbox.requested(acpTeammateActionAdopt), 1)
	require.Empty(t, inbox.requested(acpTeammateActionReplay))
}

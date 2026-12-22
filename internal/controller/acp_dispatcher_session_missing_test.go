package controller

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

func TestACPDispatcherFailsCreateFalseTaskForMissingSession(t *testing.T) {
	checkSessionRejectedBeforeRuntime(t, "never-created", false, false)
}

func TestACPDispatcherRejectsGatewaySession(t *testing.T) {
	t.Run("create", func(t *testing.T) { checkSessionRejectedBeforeRuntime(t, "gateway-owned", true, false) })
	t.Run("transcript only", func(t *testing.T) { checkSessionRejectedBeforeRuntime(t, "gateway-owned", false, false) })
	t.Run("with control", func(t *testing.T) { checkSessionRejectedBeforeRuntime(t, "gateway-owned", false, true) })
}

func checkSessionRejectedBeforeRuntime(t *testing.T, name string, create, withControl bool) {
	t.Helper()
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	creates, prompts := 0, 0
	fixture := newTaskScopedCreateConflictFixtureForRuntime(t, ctx, "missing-session", "88888888-8888-8888-8888-888888888888", corev1alpha1.AgentRuntimeCodex,
		func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
			options := dispatcherRuntimeServerOptions{onPrompt: func(harnessv2.StartPromptRequest) { prompts++ }}
			return newDispatcherRuntimeServerWithOptions(t, profile, digest, options, func(harnessv2.CreateRuntimeSessionRequest) { creates++ })
		}, func(task *corev1alpha1.Task) {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: name, Create: create, Append: true}
		})
	defer fixture.stop()
	persistence := fixture.controlStore
	fixture.dispatcher.EventStore = persistence
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: persistence, Transcripts: persistence, Publications: persistence, BranchClaims: persistence,
		Lineages: persistence,
	})
	require.NoError(t, err)
	fixture.dispatcher.Sessions = continuity
	wantReason := corev1alpha1.TaskExecutionReason("SessionNotFound")
	wantMessage := "session never-created does not exist and sessionRef.create is false"
	if name == "gateway-owned" {
		admitOwnershipTestSession(t, persistence, "default", name)
		wantReason = "SessionOwnedByGateway"
		wantMessage = gatewaySessionMessage
	}

	if withControl {
		fence, err := fixture.dispatcher.Epochs.CurrentFence(ctx)
		require.NoError(t, err)
		_, err = continuity.EnsureSession(ctx, ACPEnsureSessionRequest{Namespace: "default", SessionName: name, SessionType: store.SessionTypeGateway, RequireExistingTranscript: true, Fence: fence})
		require.NoError(t, err)
	}
	reserved, target, err := fixture.dispatcher.reserveTask(ctx, fixture.task)
	require.NoError(t, err)
	require.NotNil(t, reserved)
	require.NoError(t, fixture.dispatcher.executeReservedTask(ctx, reserved, target))

	current := fixture.currentTask(t, ctx)
	require.Equal(t, corev1alpha1.TaskPhaseFailed, current.Status.Phase, "message: %s", current.Status.Message)
	require.Equal(t, wantReason, current.Status.Execution.Reason)
	require.Equal(t, wantMessage, current.Status.Execution.Message)
	attempt, err := persistence.GetPromptAttempt(ctx, fixture.attemptID)
	require.NoError(t, err)
	require.Equal(t, store.PromptExecutionFailed, attempt.ExecutionState)
	require.Empty(t, attempt.SessionUID)
	require.Equal(t, string(wantReason), attempt.TerminalReason)
	if name == "gateway-owned" {
		record, readErr := persistence.GetSession(ctx, "default", name)
		require.NoError(t, readErr)
		require.Len(t, record.Messages, 1)
		require.Equal(t, "gateway question", record.Messages[0].Content)
	}
	if withControl {
		control, readErr := persistence.GetSessionControl(ctx, "default", name)
		require.NoError(t, readErr)
		require.Nil(t, control.Lineage)
	} else {
		_, err = persistence.GetSessionControl(ctx, "default", name)
		require.ErrorIs(t, err, store.ErrNotFound, "a rejected Task must not create Session control")
	}
	require.Zero(t, creates)
	require.Zero(t, prompts)
}

func admitOwnershipTestSession(t *testing.T, ss store.GatewayEventStore, namespace, name string) {
	t.Helper()
	now := time.Now().UTC()
	_, created, err := ss.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
		Event: store.GatewayEvent{
			ID: "ownership-event", Namespace: namespace, NamespaceUID: "namespace-uid",
			GatewayUID: "gateway-uid", GatewayGeneration: 1, GatewayName: "chat",
			BindingName: "room", BindingUID: "binding-uid", ExternalEventID: "external-event",
			ProtocolVersion: "orka.gateway.v1", EventType: "text", AccountID: "acct", ContextID: "room",
			SenderID: "sender", Text: "gateway question", ReplyTarget: "room", SessionName: name,
			TaskName: "gateway-task", ReceivedAt: now, NextAttemptAt: now, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
		}, AppendUserMessage: true, PendingLimit: 100,
	})
	require.NoError(t, err)
	require.True(t, created)
}

func TestACPWorkspaceRejectsGatewaySession(t *testing.T) {
	task := workspaceBindingTestTask(func(ws *corev1alpha1.ExecutionWorkspaceSpec) {
		ws.ReusePolicy = corev1alpha1.WorkspaceReusePolicySession
	})
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "owned", Append: true}
	r, ss := newBindingTestReconciler(t, task, bindingTestNamespace())
	r.DurableControlStore = ss
	r.SessionManager = NewSessionManager(ss)
	r.ControllerEpochManager = NewControllerEpochManager(ss, "workspace-ownership-test")
	admitOwnershipTestSession(t, ss, task.Namespace, "owned")
	for _, create := range []bool{false, true} {
		task.Spec.SessionRef.Create = create
		_, err := r.planACPWorkspaceSessionUID(t.Context(), task)
		require.ErrorIs(t, err, errSessionOwnedByGateway)
		require.ErrorIs(t, err, store.ErrConflict)
	}
	r.SessionManager.SetGatewayEventStore(ss)
	task.Spec.SessionRef = &corev1alpha1.SessionReference{
		Name: "owned", MaxMessages: store.GatewayTranscriptMessageLimit,
		ThroughMessageID: store.GatewayUserMessageID("ownership-event"), PromptIncluded: true,
	}
	ctx := t.Context()
	now := time.Now().UTC()
	event, err := ss.ClaimNextGatewayEvent(ctx, task.Namespace, "dispatcher", now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, event)
	_, err = r.planACPWorkspaceSessionUID(ctx, task)
	require.ErrorIs(t, err, errSessionOwnedByGateway)
	task.Name = event.TaskName
	_, err = r.planACPWorkspaceSessionUID(ctx, task)
	require.ErrorIs(t, err, store.ErrNotReady)
	require.NoError(t, ss.MarkGatewayEventTaskCreated(ctx, task.Namespace, event.ID, task.Name, string(task.UID), "dispatcher", now))
	proposal, err := r.planACPWorkspaceSessionUID(ctx, task)
	require.NoError(t, err)
	require.NotEmpty(t, proposal)
	task.UID = "replacement-uid"
	_, err = r.ensureACPWorkspaceSessionUID(ctx, task, proposal)
	require.ErrorIs(t, err, errSessionOwnedByGateway)
	_, err = ss.GetSessionControl(ctx, task.Namespace, "owned")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestMissingSessionControlPropagatesReadFailure(t *testing.T) {
	sessions := failingGetSessionStore{err: store.ErrNotReady}
	err := missingSessionControlError(t.Context(), sessions, "default", "owned", errACPSessionNotFound)
	require.ErrorIs(t, err, store.ErrNotReady)
}

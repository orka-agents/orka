package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

type replyWaitFixture struct {
	broker      *ACPMCPBroker
	effects     *controlTestStore
	request     harnessv2.MCPBrokerCallRequest
	credentials ACPMCPBrokerCredentials
	attempts    *liveMCPPromptAttemptStore
	onResolve   func(call int, credentials *ACPMCPBrokerCredentials) error
	resolutions int
	executions  int
}

func newReplyWaitFixture(t *testing.T, toolName string) *replyWaitFixture {
	t.Helper()
	effects, fence := newMCPBrokerControlStore(t)
	request, profile := testMCPBrokerRequestForTool(t, harnessv2.MCPToolEffectConsequential, toolName)
	attempt := &store.PromptAttempt{
		Key:        mcpPromptLeaseKey(request.Namespace, request.Metadata),
		SessionUID: string(request.Authorization.RuntimeSessionUID), RuntimeInstanceID: string(request.Metadata.Fence.RuntimeInstanceID),
		ControllerEpoch: int64(request.Metadata.Fence.ControllerEpoch), ExecutionState: store.PromptExecutionAccepted,
	}
	var err error
	attempt.ID, err = attempt.Key.CanonicalID()
	require.NoError(t, err)
	f := &replyWaitFixture{
		effects: effects, request: request, attempts: &liveMCPPromptAttemptStore{},
		credentials: ACPMCPBrokerCredentials{
			ControllerBearerToken: strings.Repeat("b", 32), CapabilitySecret: bytes.Repeat([]byte("c"), 32),
			ExpectedFence: request.Metadata.Fence, RuntimeProfile: profile, ControllerFence: fence,
			Task:      ACPMCPAuthenticatedTask{Name: acpDispatcherTestTaskName, Namespace: request.Namespace, UID: string(request.Metadata.TaskUID)},
			TaskPhase: corev1alpha1.TaskPhasePending,
		},
	}
	f.attempts.current.Store(attempt)
	f.broker = &ACPMCPBroker{
		Credentials: ACPMCPBrokerCredentialResolverFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
			f.resolutions++
			f.requireUnreserved(t)
			current := f.credentials
			if f.onResolve != nil {
				if err := f.onResolve(f.resolutions, &current); err != nil {
					return ACPMCPBrokerCredentials{}, err
				}
			}
			return current, nil
		}),
		Prompts: DurableACPMCPPromptAuthorizer{Attempts: f.attempts},
		Executor: ACPMCPToolExecutorFunc(func(context.Context, harnessv2.MCPBrokerCallRequest, harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
			f.executions++
			return json.RawMessage(acpMCPTestOKBody), nil
		}),
		Effects: effects,
	}
	return f
}

func (f *replyWaitFixture) requireUnreserved(t *testing.T) {
	t.Helper()
	require.Zero(t, f.executions)
	identity := store.ExternalEffectIdentity{
		Kind: acpMCPToolEffectKind, Namespace: f.request.Namespace,
		AggregateID: string(f.request.Authorization.RuntimeSessionUID), OperationID: string(f.request.Metadata.OperationID),
	}
	id, err := identity.CanonicalID()
	require.NoError(t, err)
	_, err = f.effects.GetExternalEffect(t.Context(), id)
	require.ErrorIs(t, err, store.ErrNotFound, "the reply effect must not be reserved before the Task runs")
}

func (f *replyWaitFixture) call(t *testing.T) (int, harnessv2.MCPBrokerErrorCode) {
	t.Helper()
	response := performMCPBrokerCall(t, f.broker, f.request, f.credentials.ControllerBearerToken, f.credentials.CapabilitySecret)
	if response.Code == http.StatusOK {
		return response.Code, ""
	}
	return response.Code, decodeACPMCPBrokerErrorCode(t, response)
}

func TestACPMCPReplyWaitsForTaskRunningBeforeReservingEffect(t *testing.T) {
	t.Parallel()
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	f.onResolve = func(call int, credentials *ACPMCPBrokerCredentials) error {
		if call >= 4 {
			credentials.TaskPhase = corev1alpha1.TaskPhaseRunning
		}
		return nil
	}
	status, _ := f.call(t)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 4, f.resolutions)
	require.Equal(t, 1, f.executions)
}

func TestACPMCPReplyWaitIsScoped(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		tool     string
		awaiting bool
	}{
		"other consequential tool": {tool: acpMCPTestToolName, awaiting: true},
		"reply on a running Task":  {tool: aitools.GatewayReplyToolName},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReplyWaitFixture(t, test.tool)
			if !test.awaiting {
				f.credentials.TaskPhase = corev1alpha1.TaskPhaseRunning
			}
			status, _ := f.call(t)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, 1, f.resolutions, "the call must not wait or resolve authority again")
			require.Equal(t, 1, f.executions)
		})
	}
}

func TestACPMCPReplyRefusesUnacceptedPromptWithoutWaiting(t *testing.T) {
	t.Parallel()
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	submitting := *f.attempts.current.Load()
	submitting.ExecutionState = store.PromptExecutionSubmitting
	f.attempts.current.Store(&submitting)
	status, code := f.call(t)
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, harnessv2.MCPBrokerErrorPromptInactive, code)
	require.Equal(t, 1, f.resolutions)
	f.requireUnreserved(t)
}

func TestACPMCPReplyWaitStopsWhenAuthorityEnds(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*replyWaitFixture, *ACPMCPBrokerCredentials) error
		status int
		code   harnessv2.MCPBrokerErrorCode
	}{
		"task cancelled": {
			change: func(*replyWaitFixture, *ACPMCPBrokerCredentials) error {
				return newACPMCPTaskStateError(harnessv2.MCPBrokerErrorTaskInactive, nil, nil, errACPMCPTaskCancelled)
			},
			status: http.StatusGone, code: harnessv2.MCPBrokerErrorTaskInactive,
		},
		"task replaced": {
			change: func(_ *replyWaitFixture, credentials *ACPMCPBrokerCredentials) error {
				credentials.Task.UID = "replacement"
				return nil
			},
			status: http.StatusGone, code: harnessv2.MCPBrokerErrorTaskIdentityChanged,
		},
		"controller epoch changed": {
			change: func(_ *replyWaitFixture, credentials *ACPMCPBrokerCredentials) error {
				credentials.ControllerFence.Epoch++
				return nil
			},
			status: http.StatusGone, code: harnessv2.MCPBrokerErrorTaskIdentityChanged,
		},
		"session generation changed": {
			change: func(_ *replyWaitFixture, credentials *ACPMCPBrokerCredentials) error {
				credentials.ExpectedFence.RuntimeSessionGeneration++
				return nil
			},
			status: http.StatusGone, code: harnessv2.MCPBrokerErrorFenceStale,
		},
		"policy changed": {
			change: func(_ *replyWaitFixture, credentials *ACPMCPBrokerCredentials) error {
				credentials.RuntimeProfile.ToolPolicyDigest = testControllerMCPDigest("changed")
				return nil
			},
			status: http.StatusGone, code: harnessv2.MCPBrokerErrorPolicyStale,
		},
		"prompt settling": {
			change: func(f *replyWaitFixture, _ *ACPMCPBrokerCredentials) error {
				settling := *f.attempts.current.Load()
				settling.ExecutionState = store.PromptExecutionSettling
				f.attempts.current.Store(&settling)
				return nil
			},
			status: http.StatusForbidden, code: harnessv2.MCPBrokerErrorPromptInactive,
		},
		"authority unreadable": {
			change: func(*replyWaitFixture, *ACPMCPBrokerCredentials) error {
				return acpMCPAuthorityReadError(errors.New("simulated read outage"))
			},
			status: http.StatusServiceUnavailable, code: harnessv2.MCPBrokerErrorUnavailable,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
			f.onResolve = func(call int, credentials *ACPMCPBrokerCredentials) error {
				if call < 3 {
					return nil
				}
				credentials.TaskPhase = corev1alpha1.TaskPhaseRunning
				return test.change(f, credentials)
			}
			status, code := f.call(t)
			require.Equal(t, test.status, status)
			require.Equal(t, test.code, code)
			require.Equal(t, 3, f.resolutions)
			f.requireUnreserved(t)
		})
	}
}

func TestACPMCPReplyWaitHonorsOperationExpiry(t *testing.T) {
	t.Parallel()
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	f.request.Metadata.ExpiresAt = time.Now().UTC().Add(700 * time.Millisecond)
	var err error
	f.request.Metadata.RequestDigest, err = harnessv2.CanonicalRequestDigest(f.request)
	require.NoError(t, err)
	status, code := f.call(t)
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, harnessv2.MCPBrokerErrorUnavailable, code)
	require.False(t, time.Now().Before(f.request.Metadata.ExpiresAt))
	require.Less(t, time.Since(f.request.Metadata.ExpiresAt), acpMCPReplyRunningWait/2)
	f.requireUnreserved(t)
}

func TestACPMCPReplyWaitStopsOnCancellation(t *testing.T) {
	t.Parallel()
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	descriptor, ok := f.request.Authorization.ToolPolicy.Descriptor(aitools.GatewayReplyToolName)
	require.True(t, ok)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onResolve = func(call int, _ *ACPMCPBrokerCredentials) error {
		if call == 2 {
			cancel()
		}
		return nil
	}
	require.ErrorIs(t, f.broker.awaitReplyTaskRunning(ctx, f.request, descriptor, f.credentials), context.Canceled)
	require.Equal(t, 2, f.resolutions)
	f.requireUnreserved(t)
}

func TestKubernetesACPMCPBrokerCredentialResolverReportsTaskAwaitingRunning(t *testing.T) {
	fixture, task, request, resolver := newSnapshotBackedExternalMCPResolver(t)
	for _, test := range []struct {
		phase corev1alpha1.TaskPhase
		state corev1alpha1.TaskExecutionState
	}{
		{phase: corev1alpha1.TaskPhasePending, state: corev1alpha1.TaskExecutionStateSubmitting},
		{phase: corev1alpha1.TaskPhaseRunning, state: corev1alpha1.TaskExecutionStateRunning},
		{phase: corev1alpha1.TaskPhaseRunning, state: corev1alpha1.TaskExecutionStateSubmitting},
		{phase: corev1alpha1.TaskPhasePending, state: corev1alpha1.TaskExecutionStateRunning},
		{phase: corev1alpha1.TaskPhasePending, state: corev1alpha1.TaskExecutionStateAccepted},
	} {
		t.Run(string(test.phase)+"/"+string(test.state), func(t *testing.T) {
			current := &corev1alpha1.Task{}
			require.NoError(t, fixture.client.Get(fixture.ctx, client.ObjectKeyFromObject(task), current))
			current.Status.Phase = test.phase
			current.Status.Execution.State = test.state
			require.NoError(t, fixture.client.Status().Update(fixture.ctx, current))
			credentials, err := resolver.ResolveACPMCPBrokerCredentials(fixture.ctx, request)
			require.NoError(t, err)
			require.Equal(t, test.phase, credentials.TaskPhase)
		})
	}
}

func TestACPMCPReplyRejectsFinalizingBeforeReservation(t *testing.T) {
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	f.onResolve = func(call int, current *ACPMCPBrokerCredentials) error {
		if call > 1 {
			current.TaskPhase = corev1alpha1.TaskPhaseFinalizing
		}
		return nil
	}
	status, code := f.call(t)
	require.Equal(t, http.StatusGone, status)
	require.Equal(t, harnessv2.MCPBrokerErrorTaskInactive, code)
	f.requireUnreserved(t)
}

func TestACPMCPReplyWaitHonorsTaskDeadline(t *testing.T) {
	f := newReplyWaitFixture(t, aitools.GatewayReplyToolName)
	f.credentials.Task.Deadline = time.Now().Add(100 * time.Millisecond)
	status, code := f.call(t)
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, harnessv2.MCPBrokerErrorUnavailable, code)
	require.Less(t, time.Since(f.credentials.Task.Deadline), acpMCPReplyRunningWait/2)
	f.requireUnreserved(t)
}

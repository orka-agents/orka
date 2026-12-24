package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const startingReplyPendingReads = 2

type startingReplyFixture struct {
	*brokeredDataFixture
	live       client.WithWatch
	change     func(context.Context) error
	cancelCall context.CancelFunc
	executions int

	mu             sync.Mutex
	pendingReads   int
	prematureReads int
	changeErr      error
}

func newStartingReplyFixture(t *testing.T) *startingReplyFixture {
	t.Helper()
	f, _ := newBrokeredReplyFixture(t)
	s := &startingReplyFixture{brokeredDataFixture: f, live: f.kube}
	f.beforeData = func(context.Context) { s.executions++ }
	require.NoError(t, s.updateTask(t.Context(), func(task *corev1alpha1.Task) {
		fence := f.request.Metadata.Fence
		task.Status.Phase = corev1alpha1.TaskPhasePending
		task.Status.Execution = &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateSubmitting, Attempt: int32(f.request.Metadata.TaskAttempt), PromptID: string(f.request.Metadata.PromptID),
			RuntimePoolName: "pool", RuntimePoolUID: string(fence.RuntimePoolUID), RuntimeInstanceID: string(fence.RuntimeInstanceID),
			RuntimeSessionUID: string(fence.RuntimeSessionUID), RuntimeSessionGeneration: int64(fence.RuntimeSessionGeneration), ControllerEpoch: int64(fence.ControllerEpoch),
		}
	}))
	f.broker.Credentials = controller.ACPMCPBrokerCredentialResolverFunc(s.resolveCredentials)
	return s
}

func (s *startingReplyFixture) resolveCredentials(ctx context.Context, request harnessv2.MCPBrokerCallRequest) (controller.ACPMCPBrokerCredentials, error) {
	var tasks corev1alpha1.TaskList
	if err := s.live.List(ctx, &tasks, client.InNamespace(request.Namespace)); err != nil {
		return controller.ACPMCPBrokerCredentials{}, err
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if string(task.UID) != string(request.Metadata.TaskUID) {
			continue
		}
		if _, cancelled := task.Annotations[labels.AnnotationCancelRequested]; cancelled || !activeInternalWorkerTask(task) {
			return controller.ACPMCPBrokerCredentials{}, errors.New("task is not active")
		}
		s.observe(ctx, task)
		current := s.credentials
		current.TaskPhase = task.Status.Phase
		return current, nil
	}
	return controller.ACPMCPBrokerCredentials{}, errors.New("task identity was not found")
}

func (s *startingReplyFixture) updateTask(ctx context.Context, mutate func(*corev1alpha1.Task)) error {
	task := &corev1alpha1.Task{}
	if err := s.live.Get(ctx, client.ObjectKeyFromObject(s.task), task); err != nil {
		return err
	}
	mutate(task)
	return s.live.Update(ctx, task)
}

func (s *startingReplyFixture) observe(ctx context.Context, task *corev1alpha1.Task) {
	if task.UID != s.task.UID || task.Status.Phase != corev1alpha1.TaskPhasePending {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingReads++
	if _, err := s.effect(bounded); !errors.Is(err, store.ErrNotFound) {
		s.prematureReads++
		return
	}
	if s.pendingReads == startingReplyPendingReads {
		s.changeErr = s.change(bounded)
	}
}

func (s *startingReplyFixture) effect(ctx context.Context) (*store.ExternalEffect, error) {
	return s.control.GetExternalEffectByIdentity(ctx, store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: s.task.Namespace,
		AggregateID: string(s.request.Authorization.RuntimeSessionUID), OperationID: string(s.request.Metadata.OperationID),
	})
}

func (s *startingReplyFixture) callBounded(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s.cancelCall = cancel
	body, err := json.Marshal(s.request)
	require.NoError(t, err)
	capability, err := harnessv2.SignOperationCapability(s.credentials.CapabilitySecret, harnessv2.ClaimsForMutation(s.request.Metadata))
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, harnessv2.MCPBrokerCallPath, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+s.credentials.ControllerBearerToken)
	s.request.SetPoolHeaders(request.Header)
	request.Header.Set(harnessv2.OperationCapabilityHeader, capability)
	response := httptest.NewRecorder()
	s.broker.ServeHTTP(response, request)
	require.NotErrorIs(t, ctx.Err(), context.DeadlineExceeded, "the broker must settle the wait before the test deadline")
	return response
}

func (s *startingReplyFixture) requireWaitedBeforeReservation(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NoError(t, s.changeErr)
	require.Zero(t, s.prematureReads, "the broker effect was reserved while the Task was still Pending")
	require.GreaterOrEqual(t, s.pendingReads, startingReplyPendingReads, "the broker must poll the fresh Task until it changes")
}

func (s *startingReplyFixture) deliveries(t *testing.T) []store.GatewayDelivery {
	t.Helper()
	rows, err := s.data.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: s.task.Namespace})
	require.NoError(t, err)
	return rows
}

func startReplyTask(task *corev1alpha1.Task) {
	task.Status.Phase = corev1alpha1.TaskPhaseRunning
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateRunning
}

func decodeReplyResponse(t *testing.T, recorder *httptest.ResponseRecorder) harnessv2.MCPBrokerCallResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response harnessv2.MCPBrokerCallResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

func TestBrokeredGatewayReplyWaitsForTaskStart(t *testing.T) {
	t.Parallel()
	s := newStartingReplyFixture(t)
	s.change = func(ctx context.Context) error { return s.updateTask(ctx, startReplyTask) }

	first := decodeReplyResponse(t, s.callBounded(t))
	require.False(t, first.IsError, "an early reply must not memoize a gateway conflict: %s", first.Result)
	require.False(t, first.Replayed)
	s.requireWaitedBeforeReservation(t)
	require.Equal(t, 1, s.executions)
	rows := s.deliveries(t)
	require.Len(t, rows, 1)
	require.Equal(t, "working privately", rows[0].Text)
	require.Contains(t, string(first.Result), rows[0].ID)
	effect, err := s.effect(t.Context())
	require.NoError(t, err)
	require.Equal(t, store.ExternalEffectSucceeded, effect.State)

	replay := decodeReplyResponse(t, s.callBounded(t))
	require.True(t, replay.Replayed)
	require.False(t, replay.IsError)
	require.JSONEq(t, string(first.Result), string(replay.Result))
	s.requireWaitedBeforeReservation(t)
	require.Equal(t, 1, s.executions, "a replay must not execute the tool again")
	replayed := s.deliveries(t)
	require.Len(t, replayed, 1)
	require.Equal(t, rows[0].ID, replayed[0].ID)
}

func TestBrokeredGatewayReplyAuthorityLostBeforeTaskStart(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*startingReplyFixture, context.Context) error
	}{
		{"request cancelled", func(s *startingReplyFixture, _ context.Context) error {
			s.cancelCall()
			return nil
		}},
		{"prompt cancelled", func(s *startingReplyFixture, ctx context.Context) error {
			_, err := s.control.TransitionPromptAttemptExecution(ctx, s.cancellation())
			return err
		}},
		{"task cancelled", func(s *startingReplyFixture, ctx context.Context) error {
			return s.updateTask(ctx, func(task *corev1alpha1.Task) {
				task.Status.Phase = corev1alpha1.TaskPhaseCancelled
				task.Status.Execution.State = corev1alpha1.TaskExecutionStateCancelled
			})
		}},
		{"cancel requested", func(s *startingReplyFixture, ctx context.Context) error {
			return s.updateTask(ctx, func(task *corev1alpha1.Task) {
				startReplyTask(task)
				task.Annotations[labels.AnnotationCancelRequested] = "true"
			})
		}},
		{"task replaced", func(s *startingReplyFixture, ctx context.Context) error {
			return s.updateTask(ctx, func(task *corev1alpha1.Task) {
				startReplyTask(task)
				task.UID = "replacement"
			})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := newStartingReplyFixture(t)
			s.change = func(ctx context.Context) error { return test.change(s, ctx) }

			recorder := s.callBounded(t)
			if recorder.Code == http.StatusOK {
				require.True(t, decodeReplyResponse(t, recorder).IsError, recorder.Body.String())
			}
			require.NotContains(t, recorder.Body.String(), "gdm-")
			s.requireWaitedBeforeReservation(t)
			require.Zero(t, s.executions, "the tool must not run without authority")
			_, err := s.effect(t.Context())
			require.ErrorIs(t, err, store.ErrNotFound, "a refused wait must not reserve or memoize the operation")
			require.Empty(t, s.deliveries(t))
		})
	}
}

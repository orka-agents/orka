package controller

import (
	"context"
	"testing"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
)

type recordedPromptStep struct {
	store.DurableControlStore
	current store.PromptAttempt
	writes  []store.PromptAttemptExecutionTransition
}

func (s *recordedPromptStep) GetPromptAttempt(context.Context, string) (*store.PromptAttempt, error) {
	return &s.current, nil
}

func (s *recordedPromptStep) TransitionPromptAttemptExecution(_ context.Context, transition store.PromptAttemptExecutionTransition) (*store.PromptAttempt, error) {
	s.writes = append(s.writes, transition)
	s.current.Version++
	s.current.ExecutionState = transition.NewState
	return &s.current, nil
}

func TestPromptAttemptStepPreservesDispatcherIdentity(t *testing.T) {
	t.Parallel()
	records := &recordedPromptStep{current: store.PromptAttempt{ID: "attempt", Version: 17, ExecutionState: store.PromptExecutionReserved}}
	dispatcher := &ACPDispatcher{Store: records}
	binding := &attemptRuntimeBinding{RuntimeInstanceID: "runtime", SessionUID: "session", SessionGeneration: 9}
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 4, HolderID: "holder"}
	for range 2 {
		require.NoError(t, dispatcher.transitionAttempt(t.Context(), "attempt", fence, store.PromptExecutionReserved, store.PromptExecutionSessionStarting, "session-starting", binding))
	}
	err := dispatcher.transitionAttempt(t.Context(), "attempt", fence, store.PromptExecutionSubmitting, store.PromptExecutionAccepted, "accepted", nil)
	require.ErrorContains(t, err, "state is SessionStarting")
	require.Len(t, records.writes, 1)
	got := records.writes[0]
	digest, err := acpDomainDigest("attempt-transition", map[string]any{
		"id": "attempt", transitionFromField: store.PromptExecutionReserved, "to": store.PromptExecutionSessionStarting, operationField: "session-starting", versionField: int64(17),
	})
	require.NoError(t, err)
	require.Equal(t, "session-starting-17", got.OperationID)
	require.Equal(t, digest, got.OperationDigest)
	require.Equal(t, int64(17), got.ExpectedVersion)
	require.Equal(t, fence, got.Fence)
	require.Equal(t, binding.SessionUID, got.SessionUID)
	require.Equal(t, binding.SessionGeneration, got.SessionLeaseGeneration)
	require.Equal(t, binding.RuntimeInstanceID, got.RuntimeInstanceID)
}

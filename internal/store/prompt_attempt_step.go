package store

import (
	"context"
	"fmt"
	"strconv"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

type PromptAttemptExecutionStep struct {
	ID                     string
	Fence                  ControllerEpochFence
	From                   PromptExecutionState
	To                     PromptExecutionState
	Operation              string
	RuntimeInstanceID      string
	SessionUID             string
	SessionLeaseGeneration int64
}

type promptAttemptStepper interface {
	StepPromptAttemptExecution(context.Context, PromptAttemptExecutionStep) error
}

func (step PromptAttemptExecutionStep) Apply(ctx context.Context, attempts PromptAttemptStore) error {
	if s, ok := attempts.(promptAttemptStepper); ok {
		return s.StepPromptAttemptExecution(ctx, step)
	}
	current, err := attempts.GetPromptAttempt(ctx, step.ID)
	if err != nil {
		return err
	}
	transition, err := step.Transition(*current)
	if err != nil || transition == nil {
		return err
	}
	_, err = attempts.TransitionPromptAttemptExecution(ctx, *transition)
	return err
}

func (step PromptAttemptExecutionStep) Transition(attempt PromptAttempt) (*PromptAttemptExecutionTransition, error) {
	if attempt.ExecutionState == step.To {
		return nil, nil
	}
	if attempt.ExecutionState != step.From {
		return nil, fmt.Errorf("prompt attempt %s state is %s, want %s", step.ID, attempt.ExecutionState, step.From)
	}
	canonical, err := harnessv2.CanonicalValue(map[string]any{
		"id": step.ID, "from": step.From, "to": step.To, "operation": step.Operation, "version": attempt.Version,
	})
	if err != nil {
		return nil, err
	}
	digest := CanonicalBytesDigest(append([]byte("orka.acp.attempt-transition\x00"), canonical...))
	return &PromptAttemptExecutionTransition{
		ID: step.ID, Fence: step.Fence, ExpectedVersion: attempt.Version, ExpectedState: step.From, NewState: step.To,
		OperationID: step.Operation + "-" + strconv.FormatInt(attempt.Version, 10), OperationDigest: digest, UpdatedAt: time.Now().UTC(),
		RuntimeInstanceID: step.RuntimeInstanceID, SessionUID: step.SessionUID, SessionLeaseGeneration: step.SessionLeaseGeneration,
	}, nil
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	acpMCPReplyRunningWait         = 5 * time.Second
	acpMCPReplyRunningPollInterval = 100 * time.Millisecond
)

func checkReplyPhase(phase corev1alpha1.TaskPhase) (bool, error) {
	if phase == corev1alpha1.TaskPhaseRunning {
		return true, nil
	}
	if phase == "" || phase == corev1alpha1.TaskPhasePending {
		return false, nil
	}
	return false, newACPMCPTaskStateError(harnessv2.MCPBrokerErrorTaskInactive, nil, nil,
		errors.New("MCP reply task is not starting or running"))
}

func (b *ACPMCPBroker) awaitReplyTaskRunning(
	ctx context.Context,
	request harnessv2.MCPBrokerCallRequest,
	descriptor harnessv2.MCPToolDescriptor,
	credentials ACPMCPBrokerCredentials,
) error {
	if descriptor.Name != aitools.GatewayReplyToolName ||
		descriptor.Source != harnessv2.MCPToolSourceBrokeredBuiltin || descriptor.Effect != harnessv2.MCPToolEffectConsequential {
		return nil
	}
	if ready, err := checkReplyPhase(credentials.TaskPhase); ready || err != nil {
		return err
	}
	deadline := time.Now().Add(acpMCPReplyRunningWait)
	if request.Metadata.ExpiresAt.Before(deadline) {
		deadline = request.Metadata.ExpiresAt
	}
	if d := credentials.Task.Deadline; !d.IsZero() && d.Before(deadline) {
		deadline = d
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	delay := acpMCPReplyRunningPollInterval
	for {
		current, err := b.recheckReplyAuthority(waitCtx, request, credentials)
		if err != nil {
			return err
		}
		if err := externalEffectContextExpired(waitCtx); err != nil {
			return err
		}
		if ready, err := checkReplyPhase(current.TaskPhase); ready || err != nil {
			return err
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-time.After(delay):
			delay = min(2*delay, time.Second)
		}
	}
}

func (b *ACPMCPBroker) recheckReplyAuthority(
	ctx context.Context,
	request harnessv2.MCPBrokerCallRequest,
	expected ACPMCPBrokerCredentials,
) (ACPMCPBrokerCredentials, error) {
	current, err := b.Credentials.ResolveACPMCPBrokerCredentials(ctx, request)
	if err != nil {
		return ACPMCPBrokerCredentials{}, fmt.Errorf("refresh MCP reply authority: %w", err)
	}
	if current.Task.Name != expected.Task.Name || current.Task.Namespace != expected.Task.Namespace ||
		current.Task.UID != expected.Task.UID || current.ControllerFence != expected.ControllerFence {
		return ACPMCPBrokerCredentials{}, newACPMCPTaskStateError(harnessv2.MCPBrokerErrorTaskIdentityChanged, nil, nil,
			errors.New("MCP reply task identity is no longer active"))
	}
	if harnessv2.CompareFence(current.ExpectedFence, request.Metadata.Fence, true) != harnessv2.FenceMatch {
		return ACPMCPBrokerCredentials{}, newACPMCPTaskStateError(harnessv2.MCPBrokerErrorFenceStale, nil, nil,
			errors.New("MCP reply fence is stale"))
	}
	if err := request.Authorization.ValidateProfile(current.RuntimeProfile); err != nil {
		return ACPMCPBrokerCredentials{}, newACPMCPTaskStateError(harnessv2.MCPBrokerErrorPolicyStale, nil, nil, err)
	}
	if current.ExpectedMCPConfiguration != nil && !request.Authorization.Configuration().Matches(*current.ExpectedMCPConfiguration) {
		return ACPMCPBrokerCredentials{}, newACPMCPTaskStateError(harnessv2.MCPBrokerErrorPolicyStale, nil, nil,
			errors.New("MCP reply policy is stale"))
	}
	if err := b.Prompts.AuthorizeACPMCPPrompt(ctx, request); err != nil {
		return ACPMCPBrokerCredentials{}, fmt.Errorf("refresh MCP reply prompt authority: %w", err)
	}
	return current, nil
}

func refuseReplyWait(outcome *acpMCPBrokerOutcome, err error) {
	if stateErr, ok := errors.AsType[*acpMCPTaskStateError](err); ok {
		outcome.refuse(http.StatusGone, stateErr.code, "MCP task is not active for this runtime session", err)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errACPMCPAuthorityUnavailable) {
		outcome.refuse(http.StatusServiceUnavailable, harnessv2.MCPBrokerErrorUnavailable, "MCP broker is unavailable", err)
		return
	}
	outcome.refuse(http.StatusForbidden, harnessv2.MCPBrokerErrorPromptInactive, "MCP prompt is not active", err)
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const acpInvalidRuntimeProfileReason corev1alpha1.TaskExecutionReason = "InvalidRuntimeProfile"

func (r *TaskReconciler) checkBuiltInRuntimeServedByProviderProxy(agent *corev1alpha1.Agent, path agentExecutionPath) error {
	if path != agentExecutionPathACP || agent == nil || agent.Spec.Runtime == nil {
		return nil
	}
	return checkRuntimeTypeServedByProviderProxy(r.ACPProviderProxyEntraIdentity, agent.Name, agent.Spec.Runtime.Type)
}

func checkBoundRuntimeServedByProviderProxy(entraIdentity string, binding *corev1alpha1.AgentExecutionBinding) error {
	if binding == nil || binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool {
		return nil
	}
	agentName := ""
	if binding.Agent != nil {
		agentName = binding.Agent.Name
	}
	return checkRuntimeTypeServedByProviderProxy(entraIdentity, agentName, binding.RuntimeType)
}

func checkRuntimeTypeServedByProviderProxy(entraIdentity, agentName string, runtimeType corev1alpha1.AgentRuntimeType) error {
	if entraIdentity == "" || runtimeType != corev1alpha1.AgentRuntimeClaude {
		return nil
	}
	return fmt.Errorf("agent %q uses the claude runtime, but the provider auth proxy authenticates to Azure OpenAI with Entra "+
		"(--acp-provider-proxy-entra-identity), which does not serve the Anthropic Messages API that Claude calls; "+
		"use the codex, copilot or opencode runtime", agentName)
}

func providerProxyRefusalCommitted(attempt *store.PromptAttempt, message string) bool {
	return attempt != nil && attempt.ExecutionState == store.PromptExecutionFailed &&
		attempt.TerminalReason == string(acpInvalidRuntimeProfileReason) && attempt.OutcomeMarker == message
}

func (d *ACPDispatcher) resumeCommittedProviderProxyRefusal(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	refusal := checkBoundRuntimeServedByProviderProxy(d.ACPProviderProxyEntraIdentity, task.Status.AgentExecutionBinding)
	if refusal == nil {
		return false, nil
	}
	attemptID, err := promptAttemptIDFromTask(task)
	if err != nil {
		return true, err
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil || !providerProxyRefusalCommitted(attempt, refusal.Error()) {
		return false, nil
	}
	return true, d.settleProviderProxyIncompatibleTask(ctx, task, refusal.Error())
}

func (d *ACPDispatcher) settleProviderProxyIncompatibleTask(ctx context.Context, task *corev1alpha1.Task, message string) error {
	attemptID, err := promptAttemptIDFromTask(task)
	if err != nil {
		return err
	}
	fence, err := d.Epochs.CurrentFence(ctx)
	if err != nil {
		return err
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	refusedBefore := providerProxyRefusalCommitted(attempt, message)
	if store.IsTerminalPromptExecutionState(attempt.ExecutionState) && (task.Spec.SessionRef == nil || !refusedBefore) {
		return d.projectProviderProxyAdmissionFailure(ctx, task, fence)
	}
	if !refusedBefore && !acpTaskExecutionBeforeSubmission(corev1alpha1.TaskExecutionState(attempt.ExecutionState)) {
		return fmt.Errorf("%w: prompt attempt %s is past pre-admission", store.ErrConflict, attemptID)
	}
	recoveredSession, complete, err := d.prepareReservedTaskBeforeTerminal(ctx, task, attemptID, fence)
	if err != nil || !complete {
		return err
	}
	if err := d.transitionAttemptToFailed(ctx, attemptID, fence, "provider-proxy-incompatible", acpInvalidRuntimeProfileReason, message); err != nil {
		return err
	}
	attempt, err = d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	if task.Spec.SessionRef == nil || !promptAttemptHasRuntimeOrSessionBinding(attempt) {
		err = d.projectProviderProxyAdmissionFailure(ctx, task, fence)
	} else {
		err = d.failTaskBeforeRuntimeAdmission(
			ctx, task, attemptID, corev1alpha1.TaskExecutionStateFailed, corev1alpha1.TaskExecutionOutcomeFailed, acpInvalidRuntimeProfileReason, message,
		)
	}
	if err != nil {
		return err
	}
	return d.finalizeRecoveredTaskSessionAfterTerminal(ctx, task, fence, recoveredSession, errors.New(message))
}

func (d *ACPDispatcher) projectProviderProxyAdmissionFailure(ctx context.Context, task *corev1alpha1.Task, fence store.ControllerEpochFence) error {
	if !acpTaskHasRestoredSourceIdentityBinding(task) {
		reconciler := TaskReconciler{Client: d.Client, APIReader: d.APIReader, DurableControlStore: d.Store, ControllerEpochManager: d.Epochs}
		if handled, _, err := reconciler.reconcileDurableACPPlanningFailure(ctx, task); handled || err != nil {
			return err
		}
	}
	return d.recoverStaleTask(ctx, task, fence)
}

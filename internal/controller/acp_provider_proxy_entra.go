/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"fmt"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func (r *TaskReconciler) checkBuiltInRuntimeServedByProviderProxy(agent *corev1alpha1.Agent, path agentExecutionPath) error {
	if path != agentExecutionPathACP || agent == nil || agent.Spec.Runtime == nil {
		return nil
	}
	return r.checkRuntimeTypeServedByProviderProxy(agent.Name, agent.Spec.Runtime.Type)
}

func (r *TaskReconciler) checkBoundRuntimeServedByProviderProxy(binding *corev1alpha1.AgentExecutionBinding) error {
	if binding == nil || binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool {
		return nil
	}
	agentName := ""
	if binding.Agent != nil {
		agentName = binding.Agent.Name
	}
	return r.checkRuntimeTypeServedByProviderProxy(agentName, binding.RuntimeType)
}

func (r *TaskReconciler) checkRuntimeTypeServedByProviderProxy(agentName string, runtimeType corev1alpha1.AgentRuntimeType) error {
	if r.ACPProviderProxyEntraIdentity == "" || runtimeType != corev1alpha1.AgentRuntimeClaude {
		return nil
	}
	return fmt.Errorf("agent %q uses the claude runtime, but the provider auth proxy authenticates to Azure OpenAI with Entra "+
		"(--acp-provider-proxy-entra-identity), which does not serve the Anthropic Messages API that Claude calls; "+
		"use the codex, copilot or opencode runtime", agentName)
}

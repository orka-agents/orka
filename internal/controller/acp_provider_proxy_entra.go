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
	if path != agentExecutionPathACP || r.ACPProviderProxyEntraIdentity == "" || agent == nil || agent.Spec.Runtime == nil ||
		agent.Spec.Runtime.Type != corev1alpha1.AgentRuntimeClaude {
		return nil
	}
	return fmt.Errorf("agent %q uses the claude runtime, but the provider auth proxy authenticates to Azure OpenAI with Entra "+
		"(--acp-provider-proxy-entra-identity), which does not serve the Anthropic Messages API that Claude calls; "+
		"use the codex, copilot or opencode runtime", agent.Name)
}

package controller

import (
	"errors"
	"fmt"
	"slices"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
)

func validateRoomRuntime(task *corev1alpha1.Task, agent *corev1alpha1.Agent) error {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeAgent || agent == nil || agent.Spec.Runtime == nil {
		return errors.New("room execution requires an agent Task and an Agent with a runtime")
	}
	runtime := agent.Spec.Runtime
	if runtime.RuntimeRef != nil || runtime.Type != corev1alpha1.AgentRuntimeClaude {
		return errors.New("room execution requires the built-in claude runtime, the only one that can deny provider-hosted tools")
	}
	if err := validateACPAgentTools(agent); err != nil {
		return fmt.Errorf("room execution: %w", err)
	}
	if _, err := teammatepolicy.CheckRuntime(teammatepolicy.RuntimeRequest{Agent: agent}); err != nil {
		return fmt.Errorf("room execution: %w", err)
	}
	if !roomReplyOnly(runtime.DefaultAllowedTools, runtime.DefaultAllowBash) {
		return fmt.Errorf("room execution requires Agent defaultAllowedTools [%s] and defaultAllowBash false", aitools.GatewayReplyToolName)
	}
	if runtime.Ceiling == nil || !roomReplyOnly(runtime.Ceiling.AllowedTools, runtime.Ceiling.AllowBash) {
		return fmt.Errorf("room execution requires Agent ceiling allowedTools [%s] and allowBash false", aitools.GatewayReplyToolName)
	}
	allowBash := effectiveACPAllowBash(task, agent)
	if !roomReplyOnly(effectiveACPAllowedTools(task, agent), &allowBash) {
		return fmt.Errorf("room execution requires the Task to resolve to only %s without Bash", aitools.GatewayReplyToolName)
	}
	return validateRoomAuthority(task, agent)
}

func roomReplyOnly(allowed []string, allowBash *bool) bool {
	return slices.Equal(allowed, []string{aitools.GatewayReplyToolName}) && allowBash != nil && !*allowBash
}

func validateRoomAuthority(task *corev1alpha1.Task, agent *corev1alpha1.Agent) error {
	override := task.Spec.AgentRuntime
	switch {
	case override != nil && len(override.DisallowedTools) > 0:
		return errors.New("room execution does not support Task disallowedTools")
	case taskNativePermissions(override) != harnessv2.NativePermissionsPreapproved:
		return errors.New("room execution does not support requester permission decisions")
	case task.Spec.Workspace != nil || task.Spec.PriorTaskRef != nil || taskRequestsExecutionWorkspace(task) ||
		(agent.Spec.Execution != nil && agent.Spec.Execution.Workspace != nil):
		return errors.New("room execution does not support a workspace")
	case task.Spec.SecretRef != nil || len(task.Spec.Env) > 0 || agent.Spec.SecretRef != nil:
		return errors.New("room execution does not support Secrets or environment variables")
	case agent.HoldsIdentity():
		return errors.New("room execution does not support an Agent with an external identity")
	}
	return nil
}

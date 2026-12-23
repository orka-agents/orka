package gateway

import (
	"errors"
	"fmt"
	"slices"

	apiequality "k8s.io/apimachinery/pkg/api/equality"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/teammate"
)

func validateRoomAgent(agent *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) error {
	if agent == nil || binding == nil {
		return errors.New("room Agent and GatewayBinding are required")
	}
	if err := validateRoomAgentIdentity(agent, binding); err != nil {
		return err
	}
	if err := validateRoomAgentBinding(binding); err != nil {
		return err
	}
	if err := validateRoomAgentSpec(agent); err != nil {
		return err
	}
	return validateRoomAgentRuntime(agent)
}

func validateRoomAgentIdentity(agent *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) error {
	if agent.Namespace == "" || agent.Namespace != binding.Namespace {
		return errors.New("room Agent and GatewayBinding must share one namespace")
	}
	if agent.Name == "" || binding.Spec.AgentRef.Name != agent.Name {
		return errors.New("room GatewayBinding must reference the room Agent")
	}
	if agent.UID == "" || agent.Generation <= 0 {
		return errors.New("room Agent has no persisted identity to pin")
	}
	if binding.Name == "" || binding.UID == "" || binding.Generation <= 0 {
		return errors.New("room GatewayBinding has no persisted identity to pin")
	}
	if !agent.DeletionTimestamp.IsZero() || !binding.DeletionTimestamp.IsZero() {
		return errors.New("room Agent and GatewayBinding must not be deleting")
	}
	if _, dedicated := agent.Annotations[corev1alpha1.TeammateOnlyAnnotation]; dedicated {
		return errors.New("room Agent must be separate from any Teammate Agent")
	}
	return nil
}

func validateRoomAgentBinding(binding *gatewayv1alpha1.GatewayBinding) error {
	if binding.Spec.GatewayRef.Name == "" {
		return errors.New("room GatewayBinding must reference one Gateway")
	}
	if !binding.Spec.ExplicitRepliesOnly || !checkedBindingAllowed(binding) {
		return errors.New("room GatewayBinding does not permit checked replies")
	}
	session := binding.Spec.Session
	if session.Mode != gatewayv1alpha1.GatewaySessionThread || session.Name != "" {
		return errors.New("room GatewayBinding must use an unnamed thread session")
	}
	policy := binding.Spec.SenderPolicy
	if policy.Mode != gatewayv1alpha1.GatewaySenderPolicyAllowlist || len(policy.AllowedSenderIDs) == 0 || binding.Spec.Match.SenderID != "" {
		return errors.New("room GatewayBinding must authorize senders only through an explicit allowlist")
	}
	senders := slices.Sorted(slices.Values(policy.AllowedSenderIDs))
	if len(slices.Compact(senders)) != len(policy.AllowedSenderIDs) {
		return errors.New("room GatewayBinding must list each allowed sender once")
	}
	if retry := binding.Spec.TaskDefaults.RetryPolicy; retry != nil && retry.MaxRetries != 0 {
		return errors.New("room GatewayBinding must not retry turns")
	}
	return nil
}

func validateRoomAgentSpec(agent *corev1alpha1.Agent) error {
	spec := agent.Spec
	permitted := corev1alpha1.AgentSpec{
		Model: spec.Model, SystemPrompt: spec.SystemPrompt, Soul: spec.Soul,
		Session: spec.Session, Runtime: spec.Runtime, TTLAfterLastTask: spec.TTLAfterLastTask,
	}
	if !apiequality.Semantic.DeepEqual(spec, permitted) {
		return errors.New("room Agent may set only model, systemPrompt, soul, session, runtime and ttlAfterLastTask")
	}
	if agent.HoldsIdentity() {
		return errors.New("room Agent must not hold an external identity")
	}
	if (spec.SystemPrompt != nil && spec.SystemPrompt.ConfigMapRef != nil) || (spec.Soul != nil && spec.Soul.ConfigMapRef != nil) {
		return errors.New("room Agent instructions must be inline so its generation pins them")
	}
	if spec.Model == nil || !explicitRouteIdentity(spec.Model.Name) {
		return errors.New("room Agent requires an explicit model name")
	}
	model := corev1alpha1.ModelConfig{
		Name: spec.Model.Name, Temperature: spec.Model.Temperature, ContextWindow: spec.Model.ContextWindow,
		MaxTokens: spec.Model.MaxTokens, ToolOutputTokenLimit: spec.Model.ToolOutputTokenLimit,
	}
	if !apiequality.Semantic.DeepEqual(*spec.Model, model) {
		return errors.New("room Agent model must not select a provider or fallbacks")
	}
	return nil
}

func validateRoomAgentRuntime(agent *corev1alpha1.Agent) error {
	runtime := agent.Spec.Runtime
	if runtime == nil {
		return errors.New("room Agent must use an ACP runtime")
	}
	permitted := corev1alpha1.AgentCLIRuntime{
		Type: runtime.Type, ContractVersion: runtime.ContractVersion,
		DefaultMaxTurns: runtime.DefaultMaxTurns, DefaultAllowedTools: runtime.DefaultAllowedTools,
		DefaultAllowBash: runtime.DefaultAllowBash, DefaultReasoningEffort: runtime.DefaultReasoningEffort,
		Ceiling: runtime.Ceiling,
	}
	if runtime.Type == "" || !apiequality.Semantic.DeepEqual(*runtime, permitted) {
		return errors.New("room Agent must use a built-in runtime without a custom runtime, toolboxes or skills")
	}
	if runtime.ContractVersion == nil {
		return errors.New("room Agent must set runtime.contractVersion so defaulting cannot change its generation")
	}
	if !onlyRoomReplyTool(runtime.DefaultAllowedTools, runtime.DefaultAllowBash) {
		return errors.New("room Agent runtime defaults must allow only reply_in_conversation and forbid Bash")
	}
	if runtime.Ceiling == nil || !onlyRoomReplyTool(runtime.Ceiling.AllowedTools, runtime.Ceiling.AllowBash) {
		return errors.New("room Agent runtime ceiling must allow only reply_in_conversation and forbid Bash")
	}
	if _, err := teammate.CheckRuntime(teammate.RuntimeRequest{Agent: agent}); err != nil {
		return fmt.Errorf("room Agent runtime cannot enforce its policy: %w", err)
	}
	if runtime.Type != corev1alpha1.AgentRuntimeClaude {
		return errors.New("room runtime must support hosted tool denial")
	}
	return nil
}

func onlyRoomReplyTool(allowedTools []string, allowBash *bool) bool {
	return len(allowedTools) == 1 && allowedTools[0] == "reply_in_conversation" && allowBash != nil && !*allowBash
}

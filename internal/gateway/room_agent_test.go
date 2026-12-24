package gateway

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/teammate"
)

func linkedRoomAgent() *corev1alpha1.Agent {
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "room-agent", Namespace: "default", UID: "room-agent-uid", Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Model:        &corev1alpha1.ModelConfig{Name: "synthetic-model"},
			SystemPrompt: &corev1alpha1.PromptSource{Inline: "Use reply_in_conversation to answer questions in this room."},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type:                corev1alpha1.AgentRuntimeClaude,
				ContractVersion:     new(corev1alpha1.AgentRuntimeContractHarnessV2),
				DefaultAllowedTools: []string{"reply_in_conversation"},
				DefaultAllowBash:    new(false),
				Ceiling: &corev1alpha1.AgentRuntimeCeiling{
					AllowedTools: []string{"reply_in_conversation"},
					AllowBash:    new(false),
				},
			},
		},
	}
}

func roomAgentTestBinding() *gatewayv1alpha1.GatewayBinding {
	return &gatewayv1alpha1.GatewayBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "room", Namespace: "default", UID: "binding-uid", Generation: 1},
		Spec: gatewayv1alpha1.GatewayBindingSpec{
			ExplicitRepliesOnly: true,
			GatewayRef:          gatewayv1alpha1.GatewayBindingReference{Name: "chat"},
			AgentRef:            gatewayv1alpha1.GatewayBindingReference{Name: "room-agent"},
			Match:               gatewayv1alpha1.GatewayBindingMatch{AccountID: "acct", ContextID: "room"},
			SenderPolicy: gatewayv1alpha1.GatewaySenderPolicy{
				Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"user-2", "user-1"},
			},
			Session: gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionThread},
		},
	}
}

func TestValidateRoomAgentAcceptsLeastPrivilege(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*corev1alpha1.Agent, *gatewayv1alpha1.GatewayBinding)
	}{
		{"fixture", func(*corev1alpha1.Agent, *gatewayv1alpha1.GatewayBinding) {}},
		{"inline soul and model name", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) {
			agent.Spec.Soul = &corev1alpha1.SoulSource{Inline: "Be brief."}
			agent.Spec.Model = &corev1alpha1.ModelConfig{Name: "model"}
		}},
		{"one exact thread", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			binding.Spec.Match.ThreadID = "thread"
		}},
		{"zero retries", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			binding.Spec.TaskDefaults.RetryPolicy = &gatewayv1alpha1.GatewayTaskRetryPolicy{}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent, binding := linkedRoomAgent(), roomAgentTestBinding()
			tt.change(agent, binding)
			agentBefore, bindingBefore := agent.DeepCopy(), binding.DeepCopy()
			require.NoError(t, validateRoomAgent(agent, binding))
			require.Equal(t, agentBefore, agent)
			require.Equal(t, bindingBefore, binding)
		})
	}
}

func TestValidateRoomAgentSurvivesJSONRoundTrip(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(linkedRoomAgent())
	require.NoError(t, err)
	decoded := &corev1alpha1.Agent{}
	require.NoError(t, json.Unmarshal(encoded, decoded))
	require.NoError(t, validateRoomAgent(decoded, roomAgentTestBinding()))
}

func TestValidateRoomAgentRequiresBothObjects(t *testing.T) {
	t.Parallel()
	require.Error(t, validateRoomAgent(nil, roomAgentTestBinding()))
	require.Error(t, validateRoomAgent(linkedRoomAgent(), nil))
}

func TestValidateRoomAgentRejectsIdentity(t *testing.T) {
	t.Parallel()
	const (
		namespace = "must share one namespace"
		reference = "must reference the room Agent"
		persisted = "no persisted identity"
		deleting  = "must not be deleting"
		separate  = "separate from any Teammate Agent"
	)
	tests := []struct {
		name   string
		change func(*corev1alpha1.Agent, *gatewayv1alpha1.GatewayBinding)
		want   string
	}{
		{"other namespace", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) { agent.Namespace = "other" }, namespace},
		{"no namespace", func(agent *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			agent.Namespace, binding.Namespace = "", ""
		}, namespace},
		{"other Agent", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			binding.Spec.AgentRef.Name = "other"
		}, reference},
		{"no Agent name", func(agent *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			agent.Name, binding.Spec.AgentRef.Name = "", ""
		}, reference},
		{"no Agent UID", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) { agent.UID = "" }, persisted},
		{"no Agent generation", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) { agent.Generation = 0 }, persisted},
		{"no binding name", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) { binding.Name = "" }, persisted},
		{"no binding UID", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) { binding.UID = "" }, persisted},
		{"no binding generation", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			binding.Generation = 0
		}, persisted},
		{"Agent deleting", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) {
			agent.DeletionTimestamp = new(metav1.Now())
		}, deleting},
		{"binding deleting", func(_ *corev1alpha1.Agent, binding *gatewayv1alpha1.GatewayBinding) {
			binding.DeletionTimestamp = new(metav1.Now())
		}, deleting},
		{"Teammate Agent", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) {
			agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
		}, separate},
		{"malformed Teammate mark", func(agent *corev1alpha1.Agent, _ *gatewayv1alpha1.GatewayBinding) {
			agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: "false"}
		}, separate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent, binding := linkedRoomAgent(), roomAgentTestBinding()
			tt.change(agent, binding)
			require.ErrorContains(t, validateRoomAgent(agent, binding), tt.want)
		})
	}
}

func TestValidateRoomAgentRejectsBinding(t *testing.T) {
	t.Parallel()
	const (
		checked   = "does not permit checked replies"
		session   = "unnamed thread session"
		allowlist = "explicit allowlist"
	)
	tests := []struct {
		name   string
		change func(*gatewayv1alpha1.GatewayBindingSpec)
		want   string
	}{
		{"no Gateway", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.GatewayRef.Name = "" }, "must reference one Gateway"},
		{"no context", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.ContextID = "" }, checked},
		{"all senders", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.SenderPolicy.Mode = gatewayv1alpha1.GatewaySenderPolicyAll
		}, checked},
		{"no senders", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.AllowedSenderIDs = nil }, checked},
		{"padded sender", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.SenderPolicy.AllowedSenderIDs = []string{"user-1 "}
		}, checked},
		{"context session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
		}, checked},
		{"thread sender session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionThreadSender
		}, session},
		{"ephemeral session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionEphemeral
		}, session},
		{"named session", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Session.Name = "shared" }, session},
		{"implicit sender policy", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.Mode = "" }, allowlist},
		{"matched sender without a list", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Match.SenderID, spec.SenderPolicy.AllowedSenderIDs = "user-1", nil
		}, allowlist},
		{"matched sender beside the list", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.SenderID = "user-1" }, allowlist},
		{"repeated sender", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.SenderPolicy.AllowedSenderIDs = []string{"user-1", "user-2", "user-1"}
		}, "each allowed sender once"},
		{"retries", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.TaskDefaults.RetryPolicy = &gatewayv1alpha1.GatewayTaskRetryPolicy{MaxRetries: 1}
		}, "must not retry"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			binding := roomAgentTestBinding()
			tt.change(&binding.Spec)
			require.ErrorContains(t, validateRoomAgent(linkedRoomAgent(), binding), tt.want)
		})
	}
}

func TestValidateRoomAgentRejectsAuthority(t *testing.T) {
	t.Parallel()
	const (
		fields       = "may set only"
		identity     = "external identity"
		instructions = "must be inline"
		model        = "must not select a provider or fallbacks"
	)
	configMap := &corev1alpha1.ConfigMapKeySelector{Name: "instructions", Key: "text"}
	tests := []struct {
		name   string
		change func(*corev1alpha1.Agent)
		want   string
	}{
		{"provider", func(agent *corev1alpha1.Agent) {
			agent.Spec.ProviderRef = &corev1alpha1.ProviderReference{Name: "provider"}
		}, fields},
		{"secret", func(agent *corev1alpha1.Agent) {
			agent.Spec.SecretRef = &corev1.LocalObjectReference{Name: "credentials"}
		}, fields},
		{"tool", func(agent *corev1alpha1.Agent) {
			agent.Spec.Tools = []corev1alpha1.ToolReference{{Name: "recall_memory"}}
		}, fields},
		{"disabled tool", func(agent *corev1alpha1.Agent) {
			agent.Spec.Tools = []corev1alpha1.ToolReference{{Name: "recall_memory", Enabled: new(false)}}
		}, fields},
		{"skill", func(agent *corev1alpha1.Agent) { agent.Spec.Skills = make([]corev1alpha1.SkillReference, 1) }, fields},
		{"delegation", func(agent *corev1alpha1.Agent) {
			agent.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true}
		}, fields},
		{"disabled delegation", func(agent *corev1alpha1.Agent) {
			agent.Spec.Coordination = &corev1alpha1.CoordinationConfig{}
		}, fields},
		{"placement", func(agent *corev1alpha1.Agent) {
			agent.Spec.Execution = &corev1alpha1.ExecutionSpec{RuntimeClassName: "custom"}
		}, fields},
		{"resources", func(agent *corev1alpha1.Agent) {
			agent.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
		}, fields},
		{"declared identity", func(agent *corev1alpha1.Agent) { agent.Spec.Identity = &corev1alpha1.AgentIdentity{} }, fields},
		{"retained identity", func(agent *corev1alpha1.Agent) {
			agent.Status.IdentityClaim = &corev1alpha1.AgentIdentityClaim{Issuer: "issuer", ID: "id", Releasing: true}
		}, identity},
		{"prompt ConfigMap", func(agent *corev1alpha1.Agent) {
			agent.Spec.SystemPrompt = &corev1alpha1.PromptSource{ConfigMapRef: configMap}
		}, instructions},
		{"soul ConfigMap", func(agent *corev1alpha1.Agent) {
			agent.Spec.Soul = &corev1alpha1.SoulSource{ConfigMapRef: configMap, Digest: "sha256:digest"}
		}, instructions},
		{"model provider", func(agent *corev1alpha1.Agent) {
			agent.Spec.Model = &corev1alpha1.ModelConfig{Name: "synthetic-model", Provider: "provider"}
		}, model},
		{"model fallback", func(agent *corev1alpha1.Agent) {
			agent.Spec.Model = &corev1alpha1.ModelConfig{Name: "synthetic-model", Fallbacks: []corev1alpha1.ModelFallback{{ProviderRef: "provider"}}}
		}, model},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := linkedRoomAgent()
			tt.change(agent)
			require.ErrorContains(t, validateRoomAgent(agent, roomAgentTestBinding()), tt.want)
		})
	}
}

func TestValidateRoomAgentRejectsRuntime(t *testing.T) {
	t.Parallel()
	const (
		builtIn  = "must use a built-in runtime"
		defaults = "runtime defaults must allow"
		ceiling  = "runtime ceiling must allow"
		enforce  = "cannot enforce its policy"
	)
	tests := []struct {
		name   string
		change func(*corev1alpha1.AgentCLIRuntime)
		want   string
	}{
		{"no type", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Type = "" }, builtIn},
		{"custom runtime", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.Type, runtime.RuntimeRef = "", &corev1alpha1.AgentRuntimeReference{Name: "custom"}
		}, builtIn},
		{"custom runtime beside a type", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "custom"}
		}, builtIn},
		{"toolbox image", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.Toolboxes = []corev1alpha1.AgentToolbox{{Image: "image"}}
		}, builtIn},
		{"skill image", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.Skills = []corev1alpha1.AgentRuntimeSkill{{Name: "skill"}}
		}, builtIn},
		{"implicit contract", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.ContractVersion = nil }, "runtime.contractVersion"},
		{"default tools omitted", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.DefaultAllowedTools = nil }, defaults},
		{"default tool", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.DefaultAllowedTools = []string{"Read"} }, defaults},
		{"default Bash omitted", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.DefaultAllowBash = nil }, defaults},
		{"default Bash", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.DefaultAllowBash = new(true) }, defaults},
		{"ceiling omitted", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Ceiling = nil }, ceiling},
		{"ceiling tools omitted", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Ceiling.AllowedTools = nil }, ceiling},
		{"ceiling reply tool", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.Ceiling.AllowedTools = []string{"Read"}
		}, ceiling},
		{"ceiling Bash omitted", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Ceiling.AllowBash = nil }, ceiling},
		{"ceiling Bash", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Ceiling.AllowBash = new(true) }, ceiling},
		{"unknown runtime", func(runtime *corev1alpha1.AgentCLIRuntime) { runtime.Type = "other" }, enforce},
		{"unknown contract", func(runtime *corev1alpha1.AgentCLIRuntime) {
			runtime.ContractVersion = new(corev1alpha1.AgentRuntimeContractVersion("other"))
		}, enforce},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := linkedRoomAgent()
			tt.change(agent.Spec.Runtime)
			require.ErrorContains(t, validateRoomAgent(agent, roomAgentTestBinding()), tt.want)
		})
	}

	agent := linkedRoomAgent()
	agent.Spec.Runtime = nil
	require.ErrorContains(t, validateRoomAgent(agent, roomAgentTestBinding()), "must use an ACP runtime")
}

func TestValidateRoomAgentRejectsShellRuntime(t *testing.T) {
	t.Parallel()
	agent := linkedRoomAgent()
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex
	var runtimeErr *teammate.RuntimeError
	require.ErrorAs(t, validateRoomAgent(agent, roomAgentTestBinding()), &runtimeErr)
	require.Equal(t, teammate.RuntimeReasonShellRequired, runtimeErr.Reason)
}

func TestRequireRoomModel(t *testing.T) {
	for _, model := range []*corev1alpha1.ModelConfig{nil, {}, {Name: " "}} {
		agent := linkedRoomAgent()
		agent.Spec.Model = model
		require.ErrorContains(t, validateRoomAgent(agent, roomAgentTestBinding()), "explicit model")
	}
}

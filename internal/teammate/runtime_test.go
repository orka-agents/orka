package teammate

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	runtimeTestNamespace = "team"
	runtimeTestTool      = "cluster-status"
	runtimeTestInstance  = "runtime-1"
)

var runtimeTestDigest = "sha256:" + strings.Repeat("a", 64)

func runtimeTestAgent(kind corev1alpha1.AgentRuntimeType) *corev1alpha1.Agent {
	return &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: runtimeTestNamespace},
		Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: kind}},
	}
}

func runtimeTestExternalAgent() *corev1alpha1.Agent {
	agent := runtimeTestAgent("")
	agent.Spec.Runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "external"}
	return agent
}

func runtimeTestBrokeredTool() corev1alpha1.Tool {
	return corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: runtimeTestTool, Namespace: runtimeTestNamespace},
		Spec: corev1alpha1.ToolSpec{
			Description:       "Read cluster status",
			BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead,
			HTTP:              &corev1alpha1.HTTPExecution{URL: "http://status.team.svc"},
		},
	}
}

func runtimeTestRegistration() *corev1alpha1.AgentRuntime {
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	governance := &corev1alpha1.AgentRuntimeWorkspaceGovernanceCapabilities{
		Mode:                     corev1alpha1.AgentRuntimeWorkspaceGovernanceStrict,
		OrkaOwnedWorkspaceDeltas: true, PromptScopedBrokerAuthorization: true,
		NoDirectSCMPublication: true, OrkaOwnedCleanRoomPublication: true,
		ExactInstanceFencing: true, DuplicateSafeMutations: true, CancellationSettlement: true,
	}
	return &corev1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: "external", Namespace: runtimeTestNamespace, Generation: 2},
		Spec: corev1alpha1.AgentRuntimeRegistrySpec{
			ContractVersion: &contract,
			Capabilities: &corev1alpha1.AgentRuntimeCapabilitiesSpec{
				RuntimeInstanceID: runtimeTestInstance,
				Profile: &corev1alpha1.AgentRuntimeProfileSpec{
					Digest: runtimeTestDigest, AdapterName: "agentkit-serve-acp", ProviderKind: "agentkit",
					Model: "reviewed-model", WorkspaceIntent: corev1alpha1.WorkspaceIntentRead,
				},
				MCPPolicy: &corev1alpha1.AgentRuntimeMCPPolicySpec{
					AllowedTools:          []string{runtimeTestTool, RuntimeReadToolName},
					DisallowedTools:       []string{},
					ApprovalRequiredTools: []string{},
				},
				WorkspaceGovernance: governance,
			},
		},
		Status: corev1alpha1.AgentRuntimeStatus{
			Ready: true, ObservedGeneration: 2,
			ObservedCapabilities: &corev1alpha1.AgentRuntimeObservedCapabilities{
				RuntimeInstanceID: runtimeTestInstance, RuntimeProfileDigest: runtimeTestDigest,
				WorkspaceGovernance: governance.DeepCopy(),
			},
		},
	}
}

func requireRuntimeReason(t *testing.T, err error, want RuntimeReason) {
	t.Helper()
	var runtimeErr *RuntimeError
	require.ErrorAs(t, err, &runtimeErr)
	require.Equal(t, want, runtimeErr.Reason, runtimeErr.Message)
}

func TestCheckRuntimeBuiltIn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		kind    corev1alpha1.AgentRuntimeType
		native  []string
		allowed []string
	}{
		{corev1alpha1.AgentRuntimeClaude, []string{"Glob", "Grep", "Read"}, []string{"Glob", "Grep", "Read", runtimeTestTool, RuntimeReadToolName}},
		{corev1alpha1.AgentRuntimeCopilot, []string{"Glob", "Grep", "Read"}, []string{"Glob", "Grep", "Read", runtimeTestTool, RuntimeReadToolName}},
		{corev1alpha1.AgentRuntimeOpencode, []string{"Glob", "Read"}, []string{"Glob", "Read", runtimeTestTool, RuntimeReadToolName}},
	}
	for _, test := range tests {
		t.Run(string(test.kind), func(t *testing.T) {
			t.Parallel()
			policy, err := CheckRuntime(RuntimeRequest{
				Agent: runtimeTestAgent(test.kind), Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()}, WorkspaceFiles: true,
			})
			require.NoError(t, err)
			require.Equal(t, test.native, policy.NativeTools)
			require.Empty(t, policy.Withheld)
			task := policy.TaskRuntime()
			require.Equal(t, test.allowed, task.AllowedTools)
			require.NotNil(t, task.AllowBash)
			require.False(t, *task.AllowBash)
			require.Nil(t, task.MaxTurns)
		})
	}
}

func TestCheckRuntimeRejectsCodexEvenWithoutBash(t *testing.T) {
	t.Parallel()
	agent := runtimeTestAgent(corev1alpha1.AgentRuntimeCodex)
	allowBash := false
	agent.Spec.Runtime.DefaultAllowBash = &allowBash
	agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowBash: &allowBash}
	_, err := CheckRuntime(RuntimeRequest{Agent: agent})
	requireRuntimeReason(t, err, RuntimeReasonShellRequired)
}

func TestCheckRuntimeIntersectsCeiling(t *testing.T) {
	t.Parallel()
	turns := int32(20)
	agent := runtimeTestAgent(corev1alpha1.AgentRuntimeClaude)
	agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{
		AllowedTools: []string{"read", "Glob(/workspace/**)", RuntimeReadToolName}, MaxTurns: &turns,
	}
	request := RuntimeRequest{Agent: agent, Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()}, WorkspaceFiles: true}
	policy, err := CheckRuntime(request)
	require.NoError(t, err)
	require.Equal(t, []string{"Read", RuntimeReadToolName}, policy.AllowedTools())
	require.Equal(t, []string{"Glob", "Grep", runtimeTestTool}, policy.Withheld)
	require.Equal(t, turns, *policy.TaskRuntime().MaxTurns)

	agent.Spec.Runtime.Ceiling.AllowedTools = []string{}
	policy, err = CheckRuntime(request)
	require.NoError(t, err)
	require.NotNil(t, policy.TaskRuntime().AllowedTools)
	require.Empty(t, policy.TaskRuntime().AllowedTools)
}

func TestCheckRuntimeWithoutWorkspaceOffersNoFileTools(t *testing.T) {
	t.Parallel()
	policy, err := CheckRuntime(RuntimeRequest{Agent: runtimeTestAgent(corev1alpha1.AgentRuntimeClaude)})
	require.NoError(t, err)
	require.Equal(t, []string{RuntimeReadToolName}, policy.AllowedTools())
}

func TestCheckRuntimeRejectsAgent(t *testing.T) {
	t.Parallel()
	disabled := false
	tests := []struct {
		name   string
		mutate func(*corev1alpha1.Agent)
		want   RuntimeReason
	}{
		{"deleting", func(a *corev1alpha1.Agent) { a.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)} }, RuntimeReasonNotReady},
		{"no runtime", func(a *corev1alpha1.Agent) { a.Spec.Runtime = nil }, RuntimeReasonIncompatible},
		{"no selector", func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = "" }, RuntimeReasonIncompatible},
		{"two selectors", func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "external"}
		}, RuntimeReasonIncompatible},
		{"unknown kind", func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = "future" }, RuntimeReasonIncompatible},
		{"enabled tool", func(a *corev1alpha1.Agent) { a.Spec.Tools = []corev1alpha1.ToolReference{{Name: "web_search"}} }, RuntimeReasonToolNotAllowed},
		{"skill", func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Skills = []corev1alpha1.AgentRuntimeSkill{{Name: "triage"}}
		}, RuntimeReasonToolNotAllowed},
		{"toolbox", func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Toolboxes = []corev1alpha1.AgentToolbox{{MountPath: "/opt/tools"}}
		}, RuntimeReasonToolNotAllowed},
		{"coordination", func(a *corev1alpha1.Agent) {
			a.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true}
		}, RuntimeReasonToolNotAllowed},
		{"approvals", func(a *corev1alpha1.Agent) {
			a.Spec.Coordination = &corev1alpha1.CoordinationConfig{ApprovalRequiredTools: []string{runtimeTestTool}}
		}, RuntimeReasonToolNotAllowed},
		{"inert settings", func(a *corev1alpha1.Agent) {
			a.Spec.Tools = []corev1alpha1.ToolReference{{Name: "web_search", Enabled: &disabled}}
			a.Spec.Coordination = &corev1alpha1.CoordinationConfig{MaxDepth: 3}
		}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			agent := runtimeTestAgent(corev1alpha1.AgentRuntimeClaude)
			test.mutate(agent)
			_, err := CheckRuntime(RuntimeRequest{Agent: agent})
			if test.want == "" {
				require.NoError(t, err)
				return
			}
			requireRuntimeReason(t, err, test.want)
		})
	}
	_, err := CheckRuntime(RuntimeRequest{})
	requireRuntimeReason(t, err, RuntimeReasonNotReady)
}

func TestCheckRuntimeRejectsTool(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*corev1alpha1.Tool){
		"write class": func(tool *corev1alpha1.Tool) {
			tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassWrite
		},
		"coordination class": func(tool *corev1alpha1.Tool) {
			tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassCoordination
		},
		"no class":        func(tool *corev1alpha1.Tool) { tool.Spec.BrokeredToolClass = "" },
		"native name":     func(tool *corev1alpha1.Tool) { tool.Name = "bash" },
		"memory name":     func(tool *corev1alpha1.Tool) { tool.Name = "remember" },
		"built-in name":   func(tool *corev1alpha1.Tool) { tool.Name = "recall_memory" },
		"other namespace": func(tool *corev1alpha1.Tool) { tool.Namespace = "other" },
		"deleting":        func(tool *corev1alpha1.Tool) { tool.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)} },
		"remote MCP": func(tool *corev1alpha1.Tool) {
			tool.Spec.MCP = &corev1alpha1.MCPToolServer{Remote: &corev1alpha1.RemoteMCPServer{}}
		},
		"forwarding": func(tool *corev1alpha1.Tool) { tool.Spec.HTTP.Forward = &corev1alpha1.HTTPForward{} },
		"gateway":    func(tool *corev1alpha1.Tool) { tool.Spec.HTTP.GatewayTaskPass = true },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool := runtimeTestBrokeredTool()
			mutate(&tool)
			_, err := CheckRuntime(RuntimeRequest{
				Agent: runtimeTestAgent(corev1alpha1.AgentRuntimeClaude), Tools: []corev1alpha1.Tool{tool},
			})
			requireRuntimeReason(t, err, RuntimeReasonToolNotAllowed)
		})
	}
}

func TestCheckRuntimeExternal(t *testing.T) {
	t.Parallel()
	request := RuntimeRequest{
		Agent: runtimeTestExternalAgent(), Runtime: runtimeTestRegistration(),
		Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()}, WorkspaceFiles: true,
	}
	policy, err := CheckRuntime(request)
	require.NoError(t, err)
	require.True(t, policy.External)
	require.Empty(t, policy.NativeTools)
	require.Empty(t, policy.Withheld)
	require.Equal(t, &corev1alpha1.AgentRuntimeSpec{
		AllowedTools: []string{runtimeTestTool, RuntimeReadToolName},
	}, policy.TaskRuntime())

	request.Runtime.Spec.Capabilities.MCPPolicy.AllowedTools = []string{RuntimeReadToolName}
	policy, err = CheckRuntime(request)
	require.NoError(t, err)
	require.Equal(t, []string{runtimeTestTool}, policy.Withheld)
}

func TestCheckRuntimeRejectsExternal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*corev1alpha1.AgentRuntime)
		want   RuntimeReason
	}{
		{"other name", func(r *corev1alpha1.AgentRuntime) { r.Name = "other" }, RuntimeReasonIncompatible},
		{"other namespace", func(r *corev1alpha1.AgentRuntime) { r.Namespace = "other" }, RuntimeReasonIncompatible},
		{"no contract", func(r *corev1alpha1.AgentRuntime) { r.Spec.ContractVersion = nil }, RuntimeReasonIncompatible},
		{"no policy", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.MCPPolicy = nil }, RuntimeReasonIncompatible},
		{"implicit tools", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.MCPPolicy.AllowedTools = nil }, RuntimeReasonIncompatible},
		{"contradictory tools", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.MCPPolicy.DisallowedTools = []string{runtimeTestTool}
		}, RuntimeReasonIncompatible},
		{"codex provider", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.Profile.ProviderKind = "Codex" }, RuntimeReasonShellRequired},
		{"codex adapter", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.Profile.AdapterName = "codex-acp" }, RuntimeReasonShellRequired},
		{"unreviewed provider", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.Profile.ProviderKind = "operator-managed" }, RuntimeReasonIncompatible},
		{"unreviewed adapter", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.Profile.AdapterName = "custom" }, RuntimeReasonIncompatible},
		{"bash", func(r *corev1alpha1.AgentRuntime) { r.Spec.Capabilities.MCPPolicy.AllowBash = true }, RuntimeReasonUnsafePermissions},
		{"approvals", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.MCPPolicy.ApprovalRequiredTools = []string{runtimeTestTool}
		}, RuntimeReasonUnsafePermissions},
		{"write intent", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.Profile.WorkspaceIntent = corev1alpha1.WorkspaceIntentWrite
		}, RuntimeReasonUnsafePermissions},
		{"trusted governance", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.WorkspaceGovernance = &corev1alpha1.AgentRuntimeWorkspaceGovernanceCapabilities{
				Mode: corev1alpha1.AgentRuntimeWorkspaceGovernanceTrusted, Trusted: true,
			}
		}, RuntimeReasonUnsafePermissions},
		{"extra tool", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.MCPPolicy.AllowedTools = []string{RuntimeReadToolName, "web_search"}
		}, RuntimeReasonToolNotAllowed},
		{"native tool", func(r *corev1alpha1.AgentRuntime) {
			r.Spec.Capabilities.MCPPolicy.AllowedTools = []string{"Read", RuntimeReadToolName}
		}, RuntimeReasonToolNotAllowed},
		{"not ready", func(r *corev1alpha1.AgentRuntime) { r.Status.Ready = false }, RuntimeReasonNotReady},
		{"stale status", func(r *corev1alpha1.AgentRuntime) { r.Generation++ }, RuntimeReasonNotReady},
		{"no observation", func(r *corev1alpha1.AgentRuntime) { r.Status.ObservedCapabilities = nil }, RuntimeReasonNotReady},
		{"replaced instance", func(r *corev1alpha1.AgentRuntime) {
			r.Status.ObservedCapabilities.RuntimeInstanceID = "runtime-2"
		}, RuntimeReasonNotReady},
		{"replaced profile", func(r *corev1alpha1.AgentRuntime) {
			r.Status.ObservedCapabilities.RuntimeProfileDigest = "sha256:" + strings.Repeat("b", 64)
		}, RuntimeReasonNotReady},
		{"observed governance", func(r *corev1alpha1.AgentRuntime) {
			r.Status.ObservedCapabilities.WorkspaceGovernance.PromptScopedBrokerAuthorization = false
		}, RuntimeReasonUnsafePermissions},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runtime := runtimeTestRegistration()
			test.mutate(runtime)
			_, err := CheckRuntime(RuntimeRequest{
				Agent: runtimeTestExternalAgent(), Runtime: runtime, Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()},
			})
			requireRuntimeReason(t, err, test.want)
		})
	}

	_, err := CheckRuntime(RuntimeRequest{Agent: runtimeTestExternalAgent()})
	requireRuntimeReason(t, err, RuntimeReasonNotReady)
	_, err = CheckRuntime(RuntimeRequest{Agent: runtimeTestAgent(corev1alpha1.AgentRuntimeClaude), Runtime: runtimeTestRegistration()})
	requireRuntimeReason(t, err, RuntimeReasonIncompatible)

	agent := runtimeTestExternalAgent()
	agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{RuntimeReadToolName}}
	_, err = CheckRuntime(RuntimeRequest{
		Agent: agent, Runtime: runtimeTestRegistration(), Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()},
	})
	requireRuntimeReason(t, err, RuntimeReasonToolNotAllowed)
}

func TestCheckProviderHostedToolsPreservesWireDistinction(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]RuntimeReason{
		`{}`:                             RuntimeReasonHostedToolsUnknown,
		`{"providerHostedTools":null}`:   RuntimeReasonHostedToolsUnknown,
		`{"providerHostedTools":["x"]}`:  RuntimeReasonHostedToolsPresent,
		`{"providerHostedTools":[""]}`:   RuntimeReasonHostedToolsPresent,
		`{"providerHostedTools":[]}`:     "",
		`{"providerHostedTools":[    ]}`: "",
	} {
		var response struct {
			ProviderHostedTools []string `json:"providerHostedTools"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		err := CheckProviderHostedTools(response.ProviderHostedTools)
		if want == "" {
			require.NoError(t, err, body)
			continue
		}
		requireRuntimeReason(t, err, want)
	}
}

func runtimeTestDescriptor(name string, source harnessv2.MCPToolSource) harnessv2.MCPToolDescriptor {
	descriptor := harnessv2.MCPToolDescriptor{Name: name, Source: source, Effect: harnessv2.MCPToolEffectReadOnly}
	if source.Brokered() {
		descriptor.Description = "Read " + name
		descriptor.InputSchema = json.RawMessage(`{"type":"object"}`)
	}
	if source == harnessv2.MCPToolSourceBrokeredCustom {
		descriptor.DefinitionDigest = runtimeTestDigest
	}
	return descriptor
}

func runtimeTestDescriptors(policy RuntimePolicy) []harnessv2.MCPToolDescriptor {
	descriptors := make([]harnessv2.MCPToolDescriptor, 0, len(policy.NativeTools)+len(policy.BrokeredTools))
	for _, name := range policy.NativeTools {
		descriptors = append(descriptors, runtimeTestDescriptor(name, harnessv2.MCPToolSourceProviderNative))
	}
	for _, name := range policy.BrokeredTools {
		source := harnessv2.MCPToolSourceBrokeredCustom
		if name == RuntimeReadToolName {
			source = harnessv2.MCPToolSourceBrokeredBuiltin
		}
		descriptors = append(descriptors, runtimeTestDescriptor(name, source))
	}
	return descriptors
}

func sealRuntimeTestDispatch(t *testing.T, dispatch *RuntimeDispatch) {
	t.Helper()
	configuration := &dispatch.Configuration
	tools := &configuration.ToolPolicy
	slices.SortFunc(tools.Tools, func(a, b harnessv2.MCPToolDescriptor) int { return strings.Compare(a.Name, b.Name) })
	var err error
	tools.DescriptorDigest, err = harnessv2.CanonicalMCPToolDescriptorDigest(tools.Tools)
	require.NoError(t, err)
	configuration.ToolPolicyDigest, err = harnessv2.CanonicalRuntimeToolPolicyDigest(tools.AllowedToolNames, tools.DisallowedToolNames, tools.AllowBash)
	require.NoError(t, err)
	configuration.ApprovalPolicyDigest, err = harnessv2.CanonicalMCPApprovalPolicyDigest(configuration.ApprovalPolicy)
	require.NoError(t, err)
	configuration.MCPConfigurationDigest, err = harnessv2.CanonicalMCPConfigurationDigest(tools.AllowedToolNames)
	require.NoError(t, err)
	dispatch.Profile.ToolPolicyDigest = configuration.ToolPolicyDigest
	dispatch.Profile.ApprovalPolicyDigest = configuration.ApprovalPolicyDigest
	dispatch.Profile.MCPConfigurationDigest = configuration.MCPConfigurationDigest
	dispatch.Capabilities.RuntimeProfileDigest, err = harnessv2.CanonicalProfileDigest(dispatch.Profile)
	require.NoError(t, err)
}

func runtimeTestDispatch(t *testing.T) (RuntimePolicy, RuntimeDispatch) {
	t.Helper()
	policy, err := CheckRuntime(RuntimeRequest{
		Agent: runtimeTestAgent(corev1alpha1.AgentRuntimeClaude), Tools: []corev1alpha1.Tool{runtimeTestBrokeredTool()}, WorkspaceFiles: true,
	})
	require.NoError(t, err)
	dispatch := RuntimeDispatch{
		Profile: harnessv2.RuntimeProfile{
			ACPProfile: harnessv2.ACPProfileV1, AdapterDigests: map[string]string{"claude-agent-acp": runtimeTestDigest},
			ProviderKind: policy.ProviderKind, Model: "reviewed-model", AgentConfigurationDigest: runtimeTestDigest,
			WorkspaceIntent: harnessv2.WorkspaceIntentRead, ProxyCredentialRole: "provider-inference",
			ProxyCredentialScope: "model:reviewed-model", ResourceClass: "standard",
		},
		Capabilities: harnessv2.CapabilitiesResponse{
			Provider:            harnessv2.ProviderCapabilities{ProviderKinds: []string{policy.ProviderKind}, SupportsTools: true},
			WorkspaceGovernance: harnessv2.StrictWorkspaceGovernanceCapabilities(),
		},
		Configuration: harnessv2.MCPPolicyConfiguration{
			ToolPolicy: harnessv2.MCPToolPolicy{AllowedToolNames: policy.AllowedTools(), Tools: runtimeTestDescriptors(policy)},
		},
		ProviderHostedTools: []string{},
	}
	sealRuntimeTestDispatch(t, &dispatch)
	return policy, dispatch
}

func TestCheckDispatch(t *testing.T) {
	t.Parallel()
	addTool := func(d *RuntimeDispatch, descriptor harnessv2.MCPToolDescriptor) {
		tools := &d.Configuration.ToolPolicy
		tools.AllowedToolNames = append(tools.AllowedToolNames, descriptor.Name)
		slices.Sort(tools.AllowedToolNames)
		tools.Tools = append(tools.Tools, descriptor)
	}
	setTool := func(d *RuntimeDispatch, name string, mutate func(*harnessv2.MCPToolDescriptor)) {
		for i := range d.Configuration.ToolPolicy.Tools {
			if d.Configuration.ToolPolicy.Tools[i].Name == name {
				mutate(&d.Configuration.ToolPolicy.Tools[i])
			}
		}
	}
	tests := []struct {
		name   string
		mutate func(*RuntimeDispatch)
		want   RuntimeReason
	}{
		{"ready", func(*RuntimeDispatch) {}, ""},
		{"hosted tools unknown", func(d *RuntimeDispatch) { d.ProviderHostedTools = nil }, RuntimeReasonHostedToolsUnknown},
		{"hosted tools present", func(d *RuntimeDispatch) { d.ProviderHostedTools = []string{"web_search"} }, RuntimeReasonHostedToolsPresent},
		{"other provider", func(d *RuntimeDispatch) { d.Profile.ProviderKind = "copilot" }, RuntimeReasonIncompatible},
		{"write profile", func(d *RuntimeDispatch) { d.Profile.WorkspaceIntent = harnessv2.WorkspaceIntentWrite }, RuntimeReasonUnsafePermissions},
		{"weak governance", func(d *RuntimeDispatch) {
			d.Capabilities.WorkspaceGovernance.PromptScopedBrokerAuthorization = false
		}, RuntimeReasonUnsafePermissions},
		{"no brokered tools", func(d *RuntimeDispatch) { d.Capabilities.Provider.SupportsTools = false }, RuntimeReasonUnsafePermissions},
		{"bash allowed", func(d *RuntimeDispatch) { d.Configuration.ToolPolicy.AllowBash = true }, RuntimeReasonUnsafePermissions},
		{"unrestricted tools", func(d *RuntimeDispatch) {
			d.Configuration.ToolPolicy.AllowedToolNames = nil
			d.Configuration.ToolPolicy.Tools = nil
		}, RuntimeReasonUnsafePermissions},
		{"ask mode", func(d *RuntimeDispatch) {
			d.Configuration.NativePermissions = harnessv2.NativePermissionsAsk
		}, RuntimeReasonUnsafePermissions},
		{"approvals", func(d *RuntimeDispatch) {
			d.Configuration.ApprovalPolicy.RequiredTools = []string{runtimeTestTool}
		}, RuntimeReasonUnsafePermissions},
		{"injected coordination", func(d *RuntimeDispatch) {
			addTool(d, runtimeTestDescriptor("check_messages", harnessv2.MCPToolSourceBrokeredBuiltin))
		}, RuntimeReasonToolNotAllowed},
		{"injected memory", func(d *RuntimeDispatch) {
			addTool(d, runtimeTestDescriptor("recall_memory", harnessv2.MCPToolSourceBrokeredBuiltin))
		}, RuntimeReasonToolNotAllowed},
		{"native web", func(d *RuntimeDispatch) {
			addTool(d, runtimeTestDescriptor("WebFetch", harnessv2.MCPToolSourceProviderNative))
		}, RuntimeReasonToolNotAllowed},
		{"built-in shadows purview", func(d *RuntimeDispatch) {
			setTool(d, runtimeTestTool, func(descriptor *harnessv2.MCPToolDescriptor) {
				*descriptor = runtimeTestDescriptor(runtimeTestTool, harnessv2.MCPToolSourceBrokeredBuiltin)
			})
		}, RuntimeReasonToolNotAllowed},
		{"tool became consequential", func(d *RuntimeDispatch) {
			setTool(d, runtimeTestTool, func(descriptor *harnessv2.MCPToolDescriptor) {
				descriptor.Effect = harnessv2.MCPToolEffectConsequential
			})
		}, RuntimeReasonToolNotAllowed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			policy, dispatch := runtimeTestDispatch(t)
			test.mutate(&dispatch)
			sealRuntimeTestDispatch(t, &dispatch)
			err := policy.CheckDispatch(dispatch)
			if test.want == "" {
				require.NoError(t, err)
				return
			}
			requireRuntimeReason(t, err, test.want)
		})
	}
}

func TestCheckDispatchRequiresSelectedProfile(t *testing.T) {
	t.Parallel()
	policy, dispatch := runtimeTestDispatch(t)
	dispatch.Capabilities.RuntimeProfileDigest = harnessv2.ProfileDigest(runtimeTestDigest)
	requireRuntimeReason(t, policy.CheckDispatch(dispatch), RuntimeReasonIncompatible)

	policy, dispatch = runtimeTestDispatch(t)
	policy.External = true
	policy.ProfileDigest = runtimeTestDigest
	requireRuntimeReason(t, policy.CheckDispatch(dispatch), RuntimeReasonIncompatible)
	policy.ProfileDigest = string(dispatch.Capabilities.RuntimeProfileDigest)
	require.NoError(t, policy.CheckDispatch(dispatch))

	requireRuntimeReason(t, RuntimePolicy{}.CheckDispatch(dispatch), RuntimeReasonIncompatible)
}

func TestCheckDispatchAcceptsNormalizedNativeNames(t *testing.T) {
	t.Parallel()
	policy, dispatch := runtimeTestDispatch(t)
	tools := &dispatch.Configuration.ToolPolicy
	for i := range tools.Tools {
		tools.Tools[i].Name = strings.ToLower(tools.Tools[i].Name)
	}
	for i := range tools.AllowedToolNames {
		tools.AllowedToolNames[i] = strings.ToLower(tools.AllowedToolNames[i])
	}
	slices.Sort(tools.AllowedToolNames)
	sealRuntimeTestDispatch(t, &dispatch)
	require.NoError(t, policy.CheckDispatch(dispatch))
}

func TestAuthorizeCall(t *testing.T) {
	t.Parallel()
	policy, _ := runtimeTestDispatch(t)
	require.NoError(t, policy.AuthorizeCall(runtimeTestDescriptor(RuntimeReadToolName, harnessv2.MCPToolSourceBrokeredBuiltin)))
	require.NoError(t, policy.AuthorizeCall(runtimeTestDescriptor(runtimeTestTool, harnessv2.MCPToolSourceBrokeredCustom)))

	consequential := runtimeTestDescriptor(runtimeTestTool, harnessv2.MCPToolSourceBrokeredCustom)
	consequential.Effect = harnessv2.MCPToolEffectConsequential
	for _, descriptor := range []harnessv2.MCPToolDescriptor{
		runtimeTestDescriptor("Read", harnessv2.MCPToolSourceProviderNative),
		runtimeTestDescriptor("recall_memory", harnessv2.MCPToolSourceBrokeredBuiltin),
		runtimeTestDescriptor(RuntimeReadToolName, harnessv2.MCPToolSourceBrokeredCustom),
		runtimeTestDescriptor("unlisted", harnessv2.MCPToolSourceBrokeredCustom),
		consequential,
	} {
		requireRuntimeReason(t, policy.AuthorizeCall(descriptor), RuntimeReasonToolNotAllowed)
	}
	requireRuntimeReason(t, RuntimePolicy{}.AuthorizeCall(
		runtimeTestDescriptor(RuntimeReadToolName, harnessv2.MCPToolSourceBrokeredBuiltin),
	), RuntimeReasonToolNotAllowed)
}

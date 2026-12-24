package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
)

func restrictToRoomRuntime(task *corev1alpha1.Task, agent *corev1alpha1.Agent) {
	task.Spec.Workspace = nil
	runtime := agent.Spec.Runtime
	runtime.Type = corev1alpha1.AgentRuntimeClaude
	runtime.DefaultAllowedTools = []string{aitools.GatewayReplyToolName}
	runtime.DefaultAllowBash = new(false)
	runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{
		AllowedTools: []string{aitools.GatewayReplyToolName}, AllowBash: new(false),
	}
}

func TestValidateRoomRuntimeAccepts(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*corev1alpha1.Task, *corev1alpha1.Agent){
		"agent defaults": func(*corev1alpha1.Task, *corev1alpha1.Agent) {},
		"omitted contract version": func(_ *corev1alpha1.Task, agent *corev1alpha1.Agent) {
			agent.Spec.Runtime.ContractVersion = nil
		},
		"binding turn limit": func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{MaxTurns: new(int32(5))}
		},
		"matching task override": func(task *corev1alpha1.Task, _ *corev1alpha1.Agent) {
			task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{
				AllowedTools: []string{aitools.GatewayReplyToolName}, AllowBash: new(false),
			}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, agent := bindingTestTask(), bindingTestAgent()
			restrictToRoomRuntime(task, agent)
			mutate(task, agent)
			require.NoError(t, validateRoomRuntime(task, agent))
		})
	}
}

func TestValidateRoomRuntimeRejectsMissingInput(t *testing.T) {
	t.Parallel()
	task, agent := bindingTestTask(), bindingTestAgent()
	restrictToRoomRuntime(task, agent)
	require.Error(t, validateRoomRuntime(nil, agent))
	require.Error(t, validateRoomRuntime(task, nil))
}

func TestValidateRoomRuntimeRejectsAgent(t *testing.T) {
	t.Parallel()
	const reply = aitools.GatewayReplyToolName
	tests := map[string]struct {
		mutate func(*corev1alpha1.Agent)
		want   string
	}{
		"no runtime": {func(a *corev1alpha1.Agent) { a.Spec.Runtime = nil }, "Agent with a runtime"},
		"external runtime": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Type = ""
			a.Spec.Runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "external"}
		}, "built-in claude runtime"},
		"two runtimes": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.RuntimeRef = &corev1alpha1.AgentRuntimeReference{Name: "external"}
		}, "built-in claude runtime"},
		"codex":    {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex }, "built-in claude runtime"},
		"copilot":  {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCopilot }, "built-in claude runtime"},
		"opencode": {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Type = corev1alpha1.AgentRuntimeOpencode }, "built-in claude runtime"},
		"other contract": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.ContractVersion = new(corev1alpha1.AgentRuntimeContractVersion("other"))
		}, "contractVersion"},
		"implicit default tools": {func(a *corev1alpha1.Agent) { a.Spec.Runtime.DefaultAllowedTools = nil }, "defaultAllowedTools"},
		"empty default tools":    {func(a *corev1alpha1.Agent) { a.Spec.Runtime.DefaultAllowedTools = []string{} }, "defaultAllowedTools"},
		"extra default tool": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.DefaultAllowedTools = []string{reply, "Read"}
		}, "defaultAllowedTools"},
		"implicit default bash": {func(a *corev1alpha1.Agent) { a.Spec.Runtime.DefaultAllowBash = nil }, "defaultAllowBash"},
		"default bash":          {func(a *corev1alpha1.Agent) { a.Spec.Runtime.DefaultAllowBash = new(true) }, "defaultAllowBash"},
		"no ceiling":            {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Ceiling = nil }, "ceiling"},
		"unbounded ceiling tools": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Ceiling.AllowedTools = nil
		}, "ceiling"},
		"wider ceiling": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Ceiling.AllowedTools = []string{reply, "web_search"}
		}, "ceiling"},
		"unbounded ceiling bash": {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Ceiling.AllowBash = nil }, "ceiling"},
		"ceiling bash":           {func(a *corev1alpha1.Agent) { a.Spec.Runtime.Ceiling.AllowBash = new(true) }, "ceiling"},
		"enabled tool": {func(a *corev1alpha1.Agent) {
			a.Spec.Tools = []corev1alpha1.ToolReference{{Name: "web_search"}}
		}, "Agent.spec.tools"},
		"skill reference": {func(a *corev1alpha1.Agent) { a.Spec.Skills = []corev1alpha1.SkillReference{{Name: "triage"}} }, "skills"},
		"runtime skill": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Skills = []corev1alpha1.AgentRuntimeSkill{{Name: "triage"}}
		}, "skills"},
		"toolbox": {func(a *corev1alpha1.Agent) {
			a.Spec.Runtime.Toolboxes = []corev1alpha1.AgentToolbox{{MountPath: "/opt/tools"}}
		}, "toolboxes"},
		"coordination": {func(a *corev1alpha1.Agent) {
			a.Spec.Coordination = &corev1alpha1.CoordinationConfig{Enabled: true}
		}, "coordination"},
		"approvals": {func(a *corev1alpha1.Agent) {
			a.Spec.Coordination = &corev1alpha1.CoordinationConfig{ApprovalRequiredTools: []string{reply}}
		}, "coordination"},
		"execution workspace": {func(a *corev1alpha1.Agent) {
			a.Spec.Execution = &corev1alpha1.ExecutionSpec{Workspace: &corev1alpha1.ExecutionWorkspaceSpec{}}
		}, "workspace"},
		"secret": {func(a *corev1alpha1.Agent) { a.Spec.SecretRef = &corev1.LocalObjectReference{Name: "credentials"} }, "Secrets"},
		"identity": {func(a *corev1alpha1.Agent) {
			a.Spec.Identity = &corev1alpha1.AgentIdentity{Entra: &corev1alpha1.EntraAgentIdentity{
				AgentIdentityID: "00000000-0000-0000-0000-000000000001",
			}}
		}, "external identity"},
		"claimed identity": {func(a *corev1alpha1.Agent) { a.Status.IdentityClaim = &corev1alpha1.AgentIdentityClaim{} }, "external identity"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, agent := bindingTestTask(), bindingTestAgent()
			restrictToRoomRuntime(task, agent)
			test.mutate(agent)
			require.ErrorContains(t, validateRoomRuntime(task, agent), test.want)
		})
	}
}

func TestValidateRoomRuntimeRejectsTask(t *testing.T) {
	t.Parallel()
	const reply = aitools.GatewayReplyToolName
	override := func(runtime corev1alpha1.AgentRuntimeSpec) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) { task.Spec.AgentRuntime = &runtime }
	}
	tests := map[string]struct {
		mutate func(*corev1alpha1.Task)
		want   string
	}{
		"native AI":      {func(task *corev1alpha1.Task) { task.Spec.Type = corev1alpha1.TaskTypeAI }, "agent Task"},
		"extra tool":     {override(corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{reply, "WebFetch"}}), "resolve to only"},
		"no reply tool":  {override(corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{}}), "resolve to only"},
		"bash":           {override(corev1alpha1.AgentRuntimeSpec{AllowBash: new(true)}), "resolve to only"},
		"denied tool":    {override(corev1alpha1.AgentRuntimeSpec{DisallowedTools: []string{reply}}), "disallowedTools"},
		"requester asks": {override(corev1alpha1.AgentRuntimeSpec{PermissionDecisions: corev1alpha1.PermissionDecisionsRequester}), "permission decisions"},
		"inherited coordination tools": {func(task *corev1alpha1.Task) {
			task.Labels = map[string]string{labels.LabelParentTask: "parent"}
		}, "resolve to only"},
		"repository workspace": {func(task *corev1alpha1.Task) { task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{} }, "workspace"},
		"execution workspace": {func(task *corev1alpha1.Task) {
			task.Spec.Execution = &corev1alpha1.ExecutionSpec{Workspace: &corev1alpha1.ExecutionWorkspaceSpec{}}
		}, "workspace"},
		"prior task": {func(task *corev1alpha1.Task) {
			task.Spec.PriorTaskRef = &corev1alpha1.PriorTaskReference{Name: "prior"}
		}, "workspace"},
		"secret": {func(task *corev1alpha1.Task) {
			task.Spec.SecretRef = &corev1alpha1.SecretReference{Name: "credentials"}
		}, "Secrets"},
		"environment": {func(task *corev1alpha1.Task) { task.Spec.Env = []corev1.EnvVar{{Name: "MODE", Value: "room"}} }, "environment"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task, agent := bindingTestTask(), bindingTestAgent()
			restrictToRoomRuntime(task, agent)
			test.mutate(task)
			require.ErrorContains(t, validateRoomRuntime(task, agent), test.want)
		})
	}
}

func TestValidatedRoomRuntimeFreezesOnlyReply(t *testing.T) {
	r, task, agent := acpReplyPlanningFixture(t, true)
	restrictToRoomRuntime(task, agent)
	require.NoError(t, validateRoomRuntime(task, agent))

	candidate, err := r.resolveAgentExecutionCandidate(t.Context(), task, agent)
	require.NoError(t, err)
	body, err := decodeAgentExecutionSnapshot(candidate.snapshotBody)
	require.NoError(t, err)

	policy := body.MCPConfiguration.ToolPolicy
	require.Equal(t, []string{aitools.GatewayReplyToolName}, policy.AllowedToolNames)
	require.False(t, policy.AllowBash)
	require.Len(t, policy.Tools, 1)
	require.Equal(t, harnessv2.MCPToolSourceBrokeredBuiltin, policy.Tools[0].Source)
	require.Equal(t, harnessv2.NativePermissionsPreapproved, body.MCPConfiguration.NativePermissions)
	require.Equal(t, runtimePoolProviderClaude, body.RuntimeProfile.ProviderKind)
	require.Equal(t, harnessv2.WorkspaceIntentRead, body.RuntimeProfile.WorkspaceIntent)
	require.Nil(t, body.ExecutionWorkspace)

	digest, err := harnessv2.CanonicalRuntimeToolPolicyDigest([]string{aitools.GatewayReplyToolName}, nil, false)
	require.NoError(t, err)
	require.Equal(t, digest, body.RuntimeProfile.ToolPolicyDigest)
}

func TestValidateRoomRuntimeRejectsWithdrawnReply(t *testing.T) {
	r, task, agent := acpReplyPlanningFixture(t, true)
	restrictToRoomRuntime(task, agent)
	task.Annotations[labels.AnnotationAgentReadOnly] = "true"
	require.NoError(t, validateRoomRuntime(task, agent))

	projected, err := r.projectACPReplyPolicy(t.Context(), task, agent, false)
	require.NoError(t, err)
	require.ErrorContains(t, validateRoomRuntime(projected, agent), "resolve to only")
}

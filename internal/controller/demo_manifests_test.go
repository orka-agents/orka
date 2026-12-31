package controller

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/tools"
)

func renderDemoManifest(t *testing.T, runtimeType, renderer string, into any) {
	t.Helper()
	require.NoError(t, yaml.UnmarshalStrict(renderDemoOutput(t, runtimeType, renderer), into))
}

func renderDemoOutput(t *testing.T, runtimeType, renderer string) []byte {
	t.Helper()
	library := filepath.Join("..", "..", "hack", "demos", "lib")
	for _, name := range []string{"common.sh", "manifests.sh"} {
		_, err := os.ReadFile(filepath.Join(library, name))
		require.NoError(t, err)
	}
	cmd := exec.Command("bash", "-c", `. "$1/common.sh"; . "$1/manifests.sh"; "$2"`, "bash", library, renderer)
	cmd.Env = append(os.Environ(),
		"DEMO_WORKDIR="+t.TempDir(),
		"DEMO_RUNTIME_TYPE="+runtimeType,
		"DEMO_RUNTIME_MODEL=example-model",
		"DEMO_GIT_REPO=https://github.com/example/repo.git",
		"DEMO_GIT_BRANCH=main",
		"DEMO_GIT_SECRET_REF=git-credentials",
		"DEMO_AI_MODEL=chat-model",
		"DEMO_PROVIDER_REF=example",
		"DEMO_PUBLICATION_READ_SECRET_REF=target-read",
		"DEMO_PUBLICATION_SECRET_REF=target-write",
		"DEMO_FORGE_SECRET_REF=forge",
		"DEMO_CODER_AGENT_NAME=demo-coder",
	)
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	require.NoError(t, err)
	return output
}

func TestScheduledDemoManifestsAreAccepted(t *testing.T) {
	for _, runtimeType := range []corev1alpha1.AgentRuntimeType{corev1alpha1.AgentRuntimeCodex, corev1alpha1.AgentRuntimeClaude} {
		t.Run(string(runtimeType), func(t *testing.T) {
			agent, task := &corev1alpha1.Agent{}, &corev1alpha1.Task{}
			renderDemoManifest(t, string(runtimeType), "render_cron_agent_manifest", agent)
			renderDemoManifest(t, string(runtimeType), "render_cron_task_manifest", task)
			require.NotEmpty(t, task.Spec.Schedule)
			agent.UID, agent.Generation = "agent-uid", 1
			agent.Spec.Runtime.ContractVersion = new(corev1alpha1.AgentRuntimeContractHarnessV2)
			child := task.DeepCopy()
			child.UID = "child-uid"
			child.Labels = map[string]string{labels.LabelParentTask: task.Name}
			child.Spec.Schedule = ""

			require.NoError(t, (&TaskReconciler{}).validateTaskAgentCompatibility(child, agent))
			image := "docker.io/example/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			plan, err := PlanACPRuntime(child, agent, ACPRuntimeImages{Codex: image, Claude: image})
			require.NoError(t, err)

			registry := tools.NewRegistry()
			require.NoError(t, tools.RegisterBrokeredWebTools(registry))
			registry.Register(tools.NewSendMessageTool())
			registry.Register(tools.NewCheckMessagesTool())
			configuration, err := buildRuntimeSessionMCPConfigurationWithRegistry(
				context.Background(), nil, child, agent, plan.Profile, registry,
			)
			require.NoError(t, err)
			descriptor, ok := configuration.ToolPolicy.Descriptor("web_fetch")
			require.True(t, ok)
			require.Equal(t, harnessv2.MCPToolSourceBrokeredBuiltin, descriptor.Source)
		})
	}
}

func TestManualDemoManifestsAreAccepted(t *testing.T) {
	for _, runtimeType := range []string{"codex", "claude"} {
		t.Run(runtimeType, func(t *testing.T) {
			var task corev1alpha1.Task
			renderDemoManifest(t, runtimeType, "render_manual_task_manifest", &task)
			require.Equal(t, corev1alpha1.TaskTypeAI, task.Spec.Type)
			require.NotNil(t, task.Spec.AgentRef)
			documents := bytes.Split(renderDemoOutput(t, runtimeType, "render_pr_agents_manifest"), []byte("\n---\n"))
			require.Len(t, documents, 4)
			var coordinator corev1alpha1.Agent
			require.NoError(t, yaml.UnmarshalStrict(documents[3], &coordinator))
			require.Equal(t, task.Spec.AgentRef.Name, coordinator.Name)
			require.NoError(t, (&TaskReconciler{}).validateTaskAgentCompatibility(&task, &coordinator))
			require.Len(t, coordinator.Spec.Coordination.AllowedAgents, 3)
			for i, ref := range coordinator.Spec.Coordination.AllowedAgents {
				var agent corev1alpha1.Agent
				require.NoError(t, yaml.UnmarshalStrict(documents[i], &agent))
				require.Equal(t, ref.Name, agent.Name)
				agent.UID, agent.Generation = "agent-uid", 1
				agent.Spec.Runtime.ContractVersion = new(corev1alpha1.AgentRuntimeContractHarnessV2)
				child := &corev1alpha1.Task{}
				child.UID = "child-uid"
				child.Labels = map[string]string{labels.LabelParentTask: task.Name}
				child.Spec.Type, child.Spec.Prompt = corev1alpha1.TaskTypeAgent, "test"
				child.Spec.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead}
				if agent.Name == "demo-coder" {
					child.Spec.Workspace.Intent = corev1alpha1.WorkspaceIntentWrite
				}
				require.NoError(t, (&TaskReconciler{}).validateTaskAgentCompatibility(child, &agent))
				image := "docker.io/example/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
				_, err := PlanACPRuntime(child, &agent, ACPRuntimeImages{Codex: image, Claude: image})
				require.NoError(t, err)
			}
		})
	}
}

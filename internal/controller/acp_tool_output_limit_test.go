package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func toolOutputLimitAgent(runtime corev1alpha1.AgentRuntimeType, limit int32) *corev1alpha1.Agent {
	return &corev1alpha1.Agent{
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "model", ToolOutputTokenLimit: &limit},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: runtime},
		},
	}
}

func TestValidateACPAgentModelControlsToolOutputTokenLimit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		runtime   corev1alpha1.AgentRuntimeType
		limit     int32
		wantError string
	}{
		{name: "codex minimum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 256},
		{name: "codex maximum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 32768},
		{name: "codex below minimum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 255, wantError: "must be in range"},
		{name: "codex above maximum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 32769, wantError: "must be in range"},
		{name: "claude", runtime: corev1alpha1.AgentRuntimeClaude, limit: 4096, wantError: "does not support spec.model.toolOutputTokenLimit"},
		{name: "copilot", runtime: corev1alpha1.AgentRuntimeCopilot, limit: 4096, wantError: "does not support spec.model.toolOutputTokenLimit"},
		{name: "opencode", runtime: corev1alpha1.AgentRuntimeOpencode, limit: 4096, wantError: "does not support spec.model.toolOutputTokenLimit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := toolOutputLimitAgent(tt.runtime, tt.limit)
			err := validateACPAgentModelControls(agent.Spec.Runtime, agent.Spec.Model)
			if tt.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestValidateACPProviderSystemPromptCountsToolOutputTokenLimit(t *testing.T) {
	t.Parallel()
	configuration := harnessv2.AgentSessionConfiguration{ProviderKind: "codex", Model: "model"}
	configuration.ToolOutputTokenLimit = 4096
	for size := 96<<10 - 3000; size < 96<<10; size++ {
		configuration.SystemPrompt = strings.Repeat("x", size)
		if err := validateACPProviderSystemPrompt("codex", configuration); err != nil {
			configuration.ToolOutputTokenLimit = 0
			if validateACPProviderSystemPrompt("codex", configuration) != nil {
				t.Fatalf("size %d fails without the limit too", size)
			}
			return
		}
	}
	t.Fatal("limit key never counted against the size budget")
}

func TestValidateAgentRejectsToolOutputTokenLimitOutsideBuiltInRuntimes(t *testing.T) {
	t.Parallel()
	limit := int32(2048)
	for name, configure := range map[string]func(*corev1alpha1.Agent){
		"native provider loop": func(agent *corev1alpha1.Agent) { agent.Spec.Runtime = nil },
		"runtimeRef": func(agent *corev1alpha1.Agent) {
			agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "custom"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agent := baseAgent("limit")
			agent.Spec.Model.ToolOutputTokenLimit = &limit
			configure(agent)
			err := setupAgentReconciler().validateAgent(context.Background(), agent)
			if err == nil || !strings.Contains(err.Error(), "toolOutputTokenLimit") {
				t.Fatalf("validateAgent() error = %v, want toolOutputTokenLimit rejection", err)
			}
		})
	}
}

func TestBuildACPAgentSessionConfigurationToolOutputTokenLimit(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent}}
	agent := toolOutputLimitAgent(corev1alpha1.AgentRuntimeCodex, 2048)
	agent.UID = types.UID("agent-uid")
	agent.Generation = 1
	configuration, err := buildACPAgentSessionConfiguration(task, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if configuration.ToolOutputTokenLimit != 2048 {
		t.Fatalf("ToolOutputTokenLimit = %d, want 2048", configuration.ToolOutputTokenLimit)
	}
	withLimit, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	agent.Spec.Model.ToolOutputTokenLimit = nil
	configuration, err = buildACPAgentSessionConfiguration(task, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	withoutLimit, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	if configuration.ToolOutputTokenLimit != 0 || withLimit == withoutLimit {
		t.Fatalf("limit must change the configuration digest: %q vs %q", withLimit, withoutLimit)
	}
}

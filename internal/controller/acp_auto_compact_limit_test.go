package controller

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func autoCompactLimitAgent(runtime corev1alpha1.AgentRuntimeType, limit int32) *corev1alpha1.Agent {
	return &corev1alpha1.Agent{
		Spec: corev1alpha1.AgentSpec{
			Model:   &corev1alpha1.ModelConfig{Name: "model", AutoCompactTokenLimit: &limit},
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: runtime},
		},
	}
}

func TestValidateACPAgentModelControlsAutoCompactTokenLimit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		runtime   corev1alpha1.AgentRuntimeType
		limit     int32
		wantError string
	}{
		{name: "codex minimum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 16384},
		{name: "codex maximum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 1000000},
		{name: "codex below minimum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 16383, wantError: "must be in range"},
		{name: "codex above maximum", runtime: corev1alpha1.AgentRuntimeCodex, limit: 1000001, wantError: "must be in range"},
		{name: "claude", runtime: corev1alpha1.AgentRuntimeClaude, limit: 100000, wantError: "does not support spec.model.autoCompactTokenLimit"},
		{name: "copilot", runtime: corev1alpha1.AgentRuntimeCopilot, limit: 100000, wantError: "does not support spec.model.autoCompactTokenLimit"},
		{name: "opencode", runtime: corev1alpha1.AgentRuntimeOpencode, limit: 100000, wantError: "does not support spec.model.autoCompactTokenLimit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := autoCompactLimitAgent(tt.runtime, tt.limit)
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

func TestValidateACPProviderSystemPromptCountsAutoCompactTokenLimit(t *testing.T) {
	t.Parallel()
	configuration := harnessv2.AgentSessionConfiguration{ProviderKind: "codex", Model: "model"}
	configuration.AutoCompactTokenLimit = 100000
	for size := 96<<10 - 3000; size < 96<<10; size++ {
		configuration.SystemPrompt = strings.Repeat("x", size)
		if err := validateACPProviderSystemPrompt("codex", configuration); err != nil {
			configuration.AutoCompactTokenLimit = 0
			if validateACPProviderSystemPrompt("codex", configuration) != nil {
				t.Fatalf("size %d fails without the limit too", size)
			}
			return
		}
	}
	t.Fatal("limit key never counted against the size budget")
}

func TestValidateAgentRejectsAutoCompactTokenLimitOutsideBuiltInRuntimes(t *testing.T) {
	t.Parallel()
	limit := int32(100000)
	for name, configure := range map[string]func(*corev1alpha1.Agent){
		"native provider loop": func(agent *corev1alpha1.Agent) { agent.Spec.Runtime = nil },
		"runtimeRef": func(agent *corev1alpha1.Agent) {
			agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "custom"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agent := baseAgent("limit")
			agent.Spec.Model.AutoCompactTokenLimit = &limit
			configure(agent)
			err := setupAgentReconciler().validateAgent(context.Background(), agent)
			if err == nil || !strings.Contains(err.Error(), "autoCompactTokenLimit") {
				t.Fatalf("validateAgent() error = %v, want autoCompactTokenLimit rejection", err)
			}
		})
	}
}

func TestACPDispatcherGatesAutoCompactTokenLimitOnSupervisorCapability(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		advertise bool
		taskUID   types.UID
	}{
		{name: "compact-limit-unsupported", advertise: false, taskUID: "77777777-7777-7777-7777-777777777791"},
		{name: "compact-limit-supported", advertise: true, taskUID: "77777777-7777-7777-7777-777777777792"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var createsMu sync.Mutex
			var creates []harnessv2.CreateRuntimeSessionRequest
			limit := int32(100000)
			fixture := newTaskScopedCreateConflictFixtureForAgent(t, ctx, tt.name, tt.taskUID, corev1alpha1.AgentRuntimeCodex,
				[]func(*corev1alpha1.Agent){func(agent *corev1alpha1.Agent) { agent.Spec.Model.AutoCompactTokenLimit = &limit }},
				func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
					return newDispatcherRuntimeServerWithOptions(t, profile, digest, dispatcherRuntimeServerOptions{
						autoCompactTokenLimit: tt.advertise,
					}, func(request harnessv2.CreateRuntimeSessionRequest) {
						createsMu.Lock()
						creates = append(creates, request)
						createsMu.Unlock()
					})
				})
			defer fixture.stop()

			reserved, target, err := fixture.dispatcher.reserveTask(ctx, fixture.task)
			require.NoError(t, err)
			require.NotNil(t, reserved)
			_ = fixture.dispatcher.executeReservedTask(ctx, reserved, target)

			current := fixture.currentTask(t, ctx)
			createsMu.Lock()
			defer createsMu.Unlock()
			if tt.advertise {
				require.NotEmpty(t, creates, "a supervisor that advertises the capability must receive the RuntimeSession")
				for _, request := range creates {
					require.NotNil(t, request.AgentConfiguration)
					require.Equal(t, limit, request.AgentConfiguration.AutoCompactTokenLimit)
				}
				return
			}
			require.Equal(t, corev1alpha1.TaskExecutionStateReserved, current.Status.Execution.State)
			require.Contains(t, current.Status.Execution.Message, string(acpReservedRetrySessionConfiguration))
			require.Empty(t, creates, "a gated turn must not create a RuntimeSession")
		})
	}
}

func TestBuildACPAgentSessionConfigurationAutoCompactTokenLimit(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent}}
	agent := autoCompactLimitAgent(corev1alpha1.AgentRuntimeCodex, 100000)
	agent.UID = types.UID("agent-uid")
	agent.Generation = 1
	configuration, err := buildACPAgentSessionConfiguration(task, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if configuration.AutoCompactTokenLimit != 100000 {
		t.Fatalf("AutoCompactTokenLimit = %d, want 100000", configuration.AutoCompactTokenLimit)
	}
	withLimit, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	agent.Spec.Model.AutoCompactTokenLimit = nil
	configuration, err = buildACPAgentSessionConfiguration(task, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	withoutLimit, err := harnessv2.CanonicalAgentConfigurationDigest(configuration)
	if err != nil {
		t.Fatal(err)
	}
	if configuration.AutoCompactTokenLimit != 0 || withLimit == withoutLimit {
		t.Fatalf("limit must change the configuration digest: %q vs %q", withLimit, withoutLimit)
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/store"
	toolspkg "github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/tracing"
	"github.com/orka-agents/orka/internal/tracing/genai"
	"github.com/orka-agents/orka/internal/tracing/testutil"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/workers/common"
)

const customToolName = "custom_tool"

func TestGetAPIKey_EnvVar(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		envVar   string
		envValue string
		wantKey  string
	}{
		{
			name:     "anthropic API key",
			provider: "anthropic",
			envVar:   "ANTHROPIC_API_KEY",
			envValue: "test-anthropic-key",
			wantKey:  "test-anthropic-key",
		},
		{
			name:     "openai API key",
			provider: "openai",
			envVar:   "OPENAI_API_KEY",
			envValue: "test-openai-key",
			wantKey:  "test-openai-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := os.Getenv(tt.envVar)
			os.Setenv(tt.envVar, tt.envValue)    //nolint:errcheck
			defer os.Setenv(tt.envVar, original) //nolint:errcheck

			key := getAPIKey(tt.provider)
			if key != tt.wantKey {
				t.Errorf("getAPIKey(%s) = %s, want %s", tt.provider, key, tt.wantKey)
			}
		})
	}
}

func TestGetAPIKey_NotFound(t *testing.T) {
	originalAnthropic := os.Getenv("ANTHROPIC_API_KEY")
	originalOpenAI := os.Getenv("OPENAI_API_KEY")
	os.Unsetenv("ANTHROPIC_API_KEY") //nolint:errcheck
	os.Unsetenv("OPENAI_API_KEY")    //nolint:errcheck
	defer func() {
		if originalAnthropic != "" {
			os.Setenv("ANTHROPIC_API_KEY", originalAnthropic) //nolint:errcheck
		}
		if originalOpenAI != "" {
			os.Setenv("OPENAI_API_KEY", originalOpenAI) //nolint:errcheck
		}
	}()

	key := getAPIKey("unknown-provider")
	if key != "" {
		t.Errorf("getAPIKey() = %s, want empty string", key)
	}
}

func TestLoadSessionContext_NoFile(t *testing.T) {
	messages, err := loadSessionContext(filepath.Join(t.TempDir(), "missing.jsonl"), false)
	if err != nil {
		t.Fatal(err)
	}
	if messages != nil {
		t.Errorf("loadSessionContext() = %v, want nil", messages)
	}
}

func TestLoadSessionContext_ValidFile(t *testing.T) {
	tmpDir := t.TempDir()
	sessionDir := filepath.Join(tmpDir, "session")
	os.MkdirAll(sessionDir, 0755) //nolint:errcheck

	transcriptContent := `{"role":"user","content":"Hello"}
{"role":"assistant","content":"Hi there!"}
{"role":"user","content":"How are you?"}`

	transcriptPath := filepath.Join(sessionDir, "transcript.jsonl")
	os.WriteFile(transcriptPath, []byte(transcriptContent), 0644) //nolint:errcheck

	messages := []llm.Message{}
	lines := []string{
		`{"role":"user","content":"Hello"}`,
		`{"role":"assistant","content":"Hi there!"}`,
	}
	for _, line := range lines {
		var msg struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err == nil {
			messages = append(messages, llm.Message{
				Role:    msg.Role,
				Content: msg.Content,
			})
		}
	}

	if len(messages) != 2 {
		t.Errorf("Expected 2 messages, got %d", len(messages))
	}
}

func TestLoadSkillsFromVolume_PromptFile(t *testing.T) {
	skillsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(skillsDir, "PROMPT.md"), []byte("Primary skill prompt"), 0o644); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	original := os.Getenv("ORKA_SKILLS_DIR")
	os.Setenv("ORKA_SKILLS_DIR", skillsDir)      //nolint:errcheck
	defer os.Setenv("ORKA_SKILLS_DIR", original) //nolint:errcheck

	got := loadSkillsFromVolume()
	if got != "Primary skill prompt" {
		t.Fatalf("loadSkillsFromVolume() = %q, want %q", got, "Primary skill prompt")
	}
}

func TestLoadSkillsFromVolume_FallbackSkillFiles(t *testing.T) {
	skillsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(skillsDir, "skill-a"), 0o755); err != nil {
		t.Fatalf("mkdir skill-a: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "skill-b"), 0o755); err != nil {
		t.Fatalf("mkdir skill-b: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "skill-a", "SKILL.md"), []byte("Skill A"), 0o644); err != nil {
		t.Fatalf("write skill-a: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "skill-b", "SKILL.md"), []byte("Skill B"), 0o644); err != nil {
		t.Fatalf("write skill-b: %v", err)
	}

	original := os.Getenv("ORKA_SKILLS_DIR")
	os.Setenv("ORKA_SKILLS_DIR", skillsDir)      //nolint:errcheck
	defer os.Setenv("ORKA_SKILLS_DIR", original) //nolint:errcheck

	got := loadSkillsFromVolume()
	if got != "Skill A\n\nSkill B" {
		t.Fatalf("loadSkillsFromVolume() = %q, want %q", got, "Skill A\\n\\nSkill B")
	}
}

func TestBuildLLMTools_BuiltinTools(t *testing.T) {
	enabledTools := []string{"web_search"}
	customTools := map[string]*corev1alpha1.Tool{}

	llmTools := buildLLMTools(enabledTools, customTools)

	if len(llmTools) != 1 {
		t.Errorf("Expected 1 tool, got %d", len(llmTools))
	}
	if llmTools[0].Name != "web_search" {
		t.Errorf("Expected web_search tool, got %s", llmTools[0].Name)
	}
}

func TestBuildLLMTools_CustomTools(t *testing.T) {
	enabledTools := []string{customToolName}
	customTools := map[string]*corev1alpha1.Tool{
		customToolName: {
			Spec: corev1alpha1.ToolSpec{
				Description: "A custom tool",
				Parameters:  nil,
			},
		},
	}
	customTools[customToolName].Name = customToolName

	llmTools := buildLLMTools(enabledTools, customTools)

	if len(llmTools) != 1 {
		t.Errorf("Expected 1 tool, got %d", len(llmTools))
	}
	if llmTools[0].Name != customToolName {
		t.Errorf("Expected custom_tool, got %s", llmTools[0].Name)
	}
	if llmTools[0].Description != "A custom tool" {
		t.Errorf("Expected 'A custom tool', got %s", llmTools[0].Description)
	}
}

func TestBuildLLMTools_Mixed(t *testing.T) {
	enabledTools := []string{"web_search", customToolName}
	customTools := map[string]*corev1alpha1.Tool{
		customToolName: {
			Spec: corev1alpha1.ToolSpec{
				Description: "A custom tool",
			},
		},
	}
	customTools[customToolName].Name = customToolName

	llmTools := buildLLMTools(enabledTools, customTools)

	if len(llmTools) != 2 {
		t.Errorf("Expected 2 tools, got %d", len(llmTools))
	}
}

func TestBuildLLMTools_Empty(t *testing.T) {
	enabledTools := []string{}
	customTools := map[string]*corev1alpha1.Tool{}

	llmTools := buildLLMTools(enabledTools, customTools)

	if len(llmTools) != 0 {
		t.Errorf("Expected 0 tools, got %d", len(llmTools))
	}
}

func TestBuildLLMTools_MemoryFollowsEnabledList(t *testing.T) {
	t.Setenv(workerenv.ControllerURL, "http://controller.example")
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "task")
	restore := replaceDefaultToolRegistryForTest(t)
	defer restore()
	registerMemoryTools()
	for _, tc := range []struct {
		name    string
		enabled []string
	}{
		{name: "empty controller-resolved list"},
		{name: "single controller-resolved tool", enabled: []string{"recall_memory"}},
		{name: "coordination", enabled: []string{"recall_memory", "remember", "propose_memory", "search_transcript"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildLLMTools(normalizeEnabledTools(tc.enabled), nil)
			if len(got) != len(tc.enabled) {
				t.Fatalf("got %d tools, want %d", len(got), len(tc.enabled))
			}
			for i, tool := range got {
				if tool.Name != tc.enabled[i] {
					t.Fatalf("tool %d = %q, want %q", i, tool.Name, tc.enabled[i])
				}
			}
		})
	}
}

func TestBuildLLMTools_NotFound(t *testing.T) {
	enabledTools := []string{"nonexistent_tool"}
	customTools := map[string]*corev1alpha1.Tool{}

	llmTools := buildLLMTools(enabledTools, customTools)

	if len(llmTools) != 0 {
		t.Errorf("Expected 0 tools, got %d", len(llmTools))
	}
}

func TestFormatDurableMemoryContext_BoundsEntriesAndChars(t *testing.T) {
	createdAt := time.Date(2026, 5, 6, 12, 0, 0, 0, time.UTC)
	memories := make([]store.Memory, 0, 6)
	for i := 1; i <= 6; i++ {
		memories = append(memories, store.Memory{
			ID:        fmt.Sprintf("mem-%d", i),
			Namespace: "default",
			Source:    "task",
			TaskName:  fmt.Sprintf("task-%d", i),
			Content:   fmt.Sprintf("memory-%d durable guidance", i),
			CreatedAt: createdAt,
		})
	}

	got := formatDurableMemoryContext(memories, 1000)
	if got == "" {
		t.Fatal("expected memory context, got empty string")
	}
	if len(got) > 1000 {
		t.Fatalf("context length = %d, want <= 1000", len(got))
	}
	if count := strings.Count(got, "durable guidance"); count != defaultMemoryContextLimit {
		t.Fatalf("memory count = %d, want %d\n%s", count, defaultMemoryContextLimit, got)
	}
	if strings.Contains(got, "memory-6") {
		t.Fatalf("context included memory beyond default limit: %s", got)
	}

	bounded := formatDurableMemoryContext(memories, 220)
	if bounded == "" {
		t.Fatal("expected bounded memory context, got empty string")
	}
	if len(bounded) > 220 {
		t.Fatalf("bounded context length = %d, want <= 220\n%s", len(bounded), bounded)
	}
}

func TestFormatDurableMemoryContext_TruncatesIndividualMemory(t *testing.T) {
	longContent := strings.Repeat("x", memoryContextPerEntryMaxChars+500)
	got := formatDurableMemoryContext([]store.Memory{
		{
			ID:        "mem-1",
			Namespace: "default",
			Source:    "task",
			Content:   longContent,
			CreatedAt: time.Date(2026, 5, 6, 12, 0, 0, 0, time.UTC),
		},
	}, 5000)

	if got == "" {
		t.Fatal("expected memory context, got empty string")
	}
	if !strings.Contains(got, "durable memory truncated") {
		t.Fatalf("expected truncation marker in context: %s", got)
	}
	if strings.Contains(got, strings.Repeat("x", memoryContextPerEntryMaxChars+1)) {
		t.Fatalf("memory content was not truncated to per-entry limit")
	}
}

func TestAppendMemoryReflectionGuidance_IncludesRememberGuidance(t *testing.T) {
	got := appendMemoryReflectionGuidance("base prompt")

	for _, want := range []string{
		"base prompt",
		"## Durable Memory Reflection",
		"remember",
		"durable project facts",
		"repository conventions",
		"lessons learned",
		"reusable procedures",
		"Do not store secrets",
		"raw transcripts",
		"review-only",
		"not automatically applied",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("reflection guidance missing %q:\n%s", want, got)
		}
	}
}

func TestLoadPlanContext(t *testing.T) {
	t.Run("successful plan fetch", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/internal/v1/plans/default/test-task" {
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Summary":      "Phase 1 complete",
				"ProgressPct":  25,
				"GoalComplete": false,
				"PlanDocument": "# My Plan\n- Step 1 done",
				"Iteration":    1,
			})
		}))
		defer server.Close()

		t.Setenv("ORKA_CONTROLLER_URL", server.URL)
		t.Setenv("ORKA_TASK_NAME", "test-task")
		t.Setenv("ORKA_TASK_NAMESPACE", "default")

		result, err := loadPlanContext(t.Context())
		if err != nil {
			t.Fatalf("load plan context: %v", err)
		}
		if result == "" {
			t.Fatal("expected non-empty plan context")
		}
		if !strings.Contains(result, "Phase 1 complete") {
			t.Errorf("result should contain summary, got: %s", result)
		}
		if !strings.Contains(result, "25%") {
			t.Errorf("result should contain progress, got: %s", result)
		}
	})

	t.Run("no plan (404)", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		t.Setenv("ORKA_CONTROLLER_URL", server.URL)
		t.Setenv("ORKA_TASK_NAME", "test-task")
		t.Setenv("ORKA_TASK_NAMESPACE", "default")

		result, err := loadPlanContext(t.Context())
		if err != nil {
			t.Fatalf("load plan context: %v", err)
		}
		if result != "" {
			t.Errorf("expected empty result for 404, got: %s", result)
		}
	})

	t.Run("missing env vars", func(t *testing.T) {
		t.Setenv("ORKA_CONTROLLER_URL", "")
		t.Setenv("ORKA_TASK_NAME", "")
		t.Setenv("ORKA_TASK_NAMESPACE", "")

		result, err := loadPlanContext(t.Context())
		if err != nil {
			t.Fatalf("load plan context: %v", err)
		}
		if result != "" {
			t.Errorf("expected empty result for missing env vars, got: %s", result)
		}
	})
}

func TestAutonomousSystemPromptSuffix(t *testing.T) {
	t.Run("with max iterations", func(t *testing.T) {
		result := autonomousSystemPromptSuffix(3, 10)
		if !strings.Contains(result, "iteration: 3") {
			t.Errorf("should contain current iteration, got: %s", result)
		}
		if !strings.Contains(result, "of 10") {
			t.Errorf("should contain max iterations, got: %s", result)
		}
		if !strings.Contains(result, "Autonomous Coordinator") {
			t.Errorf("should contain autonomous instructions, got: %s", result)
		}
		for _, want := range []string{
			"at most eight coder repair passes",
			"at most three times",
			"more than 30 minutes",
			"run the reviewer tasks again",
		} {
			if !strings.Contains(result, want) {
				t.Errorf("should contain %q, got: %s", want, result)
			}
		}
	})

	t.Run("unlimited iterations", func(t *testing.T) {
		result := autonomousSystemPromptSuffix(0, 0)
		if !strings.Contains(result, "iteration: 0") {
			t.Errorf("should contain current iteration, got: %s", result)
		}
		if strings.Contains(result, "of 0") {
			t.Errorf("should not contain 'of 0' for unlimited, got: %s", result)
		}
	})
}

func TestRun_MissingProvider(t *testing.T) {
	t.Setenv("ORKA_AI_PROVIDER", "")
	t.Setenv("ORKA_AI_MODEL", "test-model")
	t.Setenv("ORKA_AI_PROMPT", "hello")

	err := run("")
	if err == nil {
		t.Fatal("expected error for missing ORKA_AI_PROVIDER")
	}
	if !strings.Contains(err.Error(), "ORKA_AI_PROVIDER is required") {
		t.Errorf("error = %q, want mention of ORKA_AI_PROVIDER", err)
	}
}

func TestRun_MissingModel(t *testing.T) {
	t.Setenv("ORKA_AI_PROVIDER", "openai")
	t.Setenv("ORKA_AI_MODEL", "")
	t.Setenv("ORKA_AI_PROMPT", "hello")

	err := run("")
	if err == nil {
		t.Fatal("expected error for missing ORKA_AI_MODEL")
	}
	if !strings.Contains(err.Error(), "ORKA_AI_MODEL is required") {
		t.Errorf("error = %q, want mention of ORKA_AI_MODEL", err)
	}
}

func TestRun_MissingPrompt(t *testing.T) {
	t.Setenv("ORKA_AI_PROVIDER", "openai")
	t.Setenv("ORKA_AI_MODEL", "gpt-4")
	t.Setenv("ORKA_AI_PROMPT", "")

	err := run("")
	if err == nil {
		t.Fatal("expected error for missing ORKA_AI_PROMPT")
	}
	if !strings.Contains(err.Error(), "ORKA_AI_PROMPT is required") {
		t.Errorf("error = %q, want mention of ORKA_AI_PROMPT", err)
	}
}

func TestRun_InvalidModelSettingsFailBeforeDependencies(t *testing.T) {
	tests := []struct {
		name  string
		field string
		value string
	}{
		{name: "temperature", field: workerenv.AITemperature, value: "invalid-temperature-value"},
		{name: "max tokens", field: workerenv.AIMaxTokens, value: "invalid-max-tokens-value"},
	}
	for _, tt := range tests {
		for _, withAPIKey := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/key=%t", tt.name, withAPIKey), func(t *testing.T) {
				t.Setenv(workerenv.AIProvider, "openai")
				t.Setenv(workerenv.AIModel, "test-model")
				t.Setenv(workerenv.AIPrompt, "hello")
				t.Setenv(workerenv.AITemperature, "")
				t.Setenv(workerenv.AIMaxTokens, "")
				t.Setenv(workerenv.EnableTelemetry, "false")
				t.Setenv(workerenv.ControllerURL, "")
				t.Setenv("KUBERNETES_SERVICE_HOST", "")
				t.Setenv("OPENAI_API_KEY", "")
				if withAPIKey {
					t.Setenv("OPENAI_API_KEY", "test-key")
				}
				t.Setenv(tt.field, tt.value)

				err := run("")
				if err == nil || !strings.Contains(err.Error(), tt.field) {
					t.Fatalf("run() error = %v, want validation failure naming %s before dependency setup", err, tt.field)
				}
				if strings.Contains(err.Error(), tt.value) {
					t.Fatal("validation error echoed the supplied environment value")
				}
			})
		}
	}
}

func TestRun_MissingAPIKey(t *testing.T) {
	t.Setenv("ORKA_AI_PROVIDER", "openai")
	t.Setenv("ORKA_AI_MODEL", "gpt-4")
	t.Setenv("ORKA_AI_PROMPT", "hello")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	err := run("")
	if err == nil {
		t.Fatal("expected error for missing API key")
	}
	if !strings.Contains(err.Error(), "API key") {
		t.Errorf("error = %q, want mention of API key", err)
	}
}

func TestCreateK8sClient_OutsideCluster(t *testing.T) {
	_, err := createK8sClient()
	if err == nil {
		t.Fatal("expected error when not running in cluster")
	}
	if !strings.Contains(err.Error(), "in-cluster") {
		t.Errorf("error = %q, want mention of in-cluster config", err)
	}
}

func TestLoadCustomTools_NilClient(t *testing.T) {
	tools, _ := loadCustomTools(context.Background(), nil, "default", nil)
	if len(tools) != 0 {
		t.Errorf("expected empty map, got %d tools", len(tools))
	}
}

func TestLoadCustomTools_BuiltinToolSkipped(t *testing.T) {
	tools, _ := loadCustomTools(context.Background(), nil, "default", []string{"web_search"})
	if len(tools) != 0 {
		t.Errorf("expected empty map for built-in tools, got %d tools", len(tools))
	}
}

func TestExecuteAgentLoop_NoToolCalls(t *testing.T) {
	provider := &mockProvider{
		response: &llm.CompletionResponse{
			Content:    "Task completed successfully",
			StopReason: "end_turn",
		},
	}

	messages := []llm.Message{
		{Role: roleUser, Content: "hello"},
	}

	result, err := executeAgentLoop(
		context.Background(), provider, messages, "", "test-model",
		nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "Task completed successfully" {
		t.Errorf("result = %q, want 'Task completed successfully'", result)
	}
}

func TestExecuteAgentLoop_PreservesModelSettings(t *testing.T) {
	restore := replaceDefaultToolRegistryForTest(t)
	defer restore()
	toolspkg.DefaultRegistry.Register(staticTestTool{name: customToolName})
	llmTools := toolspkg.DefaultRegistry.ToLLMTools([]string{customToolName})
	t.Setenv(workerenv.AITemperature, "invalid-loop-temperature")
	t.Setenv(workerenv.AIMaxTokens, "invalid-loop-max-tokens")

	settingsCases := []struct {
		name            string
		temperature     string
		maxTokens       string
		wantTemperature float64
		wantSet         bool
		wantMaxTokens   int
	}{
		{name: "defaults", wantMaxTokens: 0},
		{name: "explicit zero and small cap", temperature: "0", maxTokens: "256", wantSet: true, wantMaxTokens: 256},
		{
			name: "positive temperature and large cap", temperature: "0.75", maxTokens: "8192",
			wantTemperature: 0.75, wantSet: true, wantMaxTokens: 8192,
		},
		{name: "temperature only", temperature: "2", wantTemperature: 2, wantSet: true, wantMaxTokens: 0},
		{name: "cap only", maxTokens: "256", wantMaxTokens: 256},
		{name: "zero cap", maxTokens: "0", wantMaxTokens: 0},
		{name: "negative cap", maxTokens: "-256", wantMaxTokens: 0},
	}
	paths := []struct {
		name         string
		responses    []*llm.CompletionResponse
		errs         []error
		wantRequests int
	}{
		{
			name:         "initial",
			responses:    []*llm.CompletionResponse{{Content: doneResult, StopReason: "end_turn"}},
			wantRequests: 1,
		},
		{
			name: "tool followup",
			responses: []*llm.CompletionResponse{
				{
					ToolCalls:  []llm.ToolCall{{ID: "call-settings", Name: customToolName, Arguments: json.RawMessage(`{}`)}},
					StopReason: "tool_use",
				},
				{Content: doneResult, StopReason: "end_turn"},
			},
			wantRequests: 2,
		},
		{
			name:         "context overflow retry",
			responses:    []*llm.CompletionResponse{{Content: doneResult, StopReason: "end_turn"}},
			errs:         []error{&llm.ProviderError{StatusCode: http.StatusBadRequest, Message: "context window too long"}},
			wantRequests: 2,
		},
		{
			name: "blank final followup",
			responses: []*llm.CompletionResponse{
				{Content: " \n", StopReason: "end_turn"},
				{Content: doneResult, StopReason: "end_turn"},
			},
			wantRequests: 2,
		},
	}
	for _, settingsCase := range settingsCases {
		t.Run(settingsCase.name, func(t *testing.T) {
			settings, err := parseModelSettings(workerenv.AIWorkerEnv{
				Temperature: settingsCase.temperature,
				MaxTokens:   settingsCase.maxTokens,
			})
			if err != nil {
				t.Fatalf("parseModelSettings() error = %v", err)
			}
			for _, path := range paths {
				t.Run(path.name, func(t *testing.T) {
					provider := &mockProvider{responses: path.responses, errs: path.errs}
					messages := []llm.Message{
						{Role: roleUser, Content: "investigate"},
						{Role: roleUser, Content: strings.Repeat("older question ", 200)},
						{Role: "assistant", Content: strings.Repeat("older context ", 200)},
						{Role: roleUser, Content: "continue"},
					}
					result, err := executeAgentLoopWithEvents(
						context.Background(), provider, messages, "system prompt", "test-model", settings,
						llmTools, nil, nil, common.NoopEventRecorder{},
					)
					if err != nil || result != doneResult {
						t.Fatalf("executeAgentLoopWithEvents() = %q, %v, want done without error", result, err)
					}
					if len(provider.requests) != path.wantRequests {
						t.Fatalf("requests = %d, want %d", len(provider.requests), path.wantRequests)
					}
					for i, req := range provider.requests {
						if req.Temperature != settingsCase.wantTemperature ||
							req.TemperatureSet != settingsCase.wantSet || req.HasTemperature() != settingsCase.wantSet {
							t.Errorf("request %d temperature = %v (set %t, present %t), want %v (set %t)",
								i+1, req.Temperature, req.TemperatureSet, req.HasTemperature(),
								settingsCase.wantTemperature, settingsCase.wantSet)
						}
						if req.MaxTokens != settingsCase.wantMaxTokens {
							t.Errorf("request %d max tokens = %d, want %d", i+1, req.MaxTokens, settingsCase.wantMaxTokens)
						}
					}
					switch path.name {
					case "tool followup":
						followup := provider.requests[1].Messages
						last := followup[len(followup)-1]
						if last.Role != "tool" || last.ToolCallID != "call-settings" || last.Content != "tool result" {
							t.Fatalf("tool followup did not contain the executed tool result: %#v", last)
						}
					case "context overflow retry":
						if len(provider.requests[1].Messages) >= len(provider.requests[0].Messages) {
							t.Fatal("overflow retry did not truncate the context")
						}
					case "blank final followup":
						retry := provider.requests[1]
						last := retry.Messages[len(retry.Messages)-1]
						if len(retry.Tools) != 0 || last.Role != roleUser || last.Content != finalAnswerRetryPrompt {
							t.Fatal("blank final followup did not request a final answer without tools")
						}
					}
				})
			}
		})
	}
}

func TestExecuteAgentLoop_RetriesBlankFinalResponseOnceWithoutTools(t *testing.T) {
	provider := &mockProvider{responses: []*llm.CompletionResponse{
		{Content: " \n", StopReason: "end_turn"},
		{Content: "final answer", StopReason: "end_turn"},
	}}
	llmTools := []llm.Tool{{Name: "web_search"}}

	result, err := executeAgentLoop(
		context.Background(), provider, []llm.Message{{Role: "user", Content: "investigate"}}, "", "test-model",
		llmTools, nil, nil,
	)
	if err != nil {
		t.Fatalf("executeAgentLoop() error = %v", err)
	}
	if result != "final answer" {
		t.Fatalf("result = %q, want final answer", result)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(provider.requests))
	}
	if len(provider.requests[0].Tools) != 1 {
		t.Fatalf("first request tools = %d, want 1", len(provider.requests[0].Tools))
	}
	if len(provider.requests[1].Tools) != 0 {
		t.Fatalf("retry request tools = %d, want 0", len(provider.requests[1].Tools))
	}
	retryMessages := provider.requests[1].Messages
	if len(retryMessages) != 2 || retryMessages[1].Role != roleUser || retryMessages[1].Content != finalAnswerRetryPrompt {
		t.Fatalf("retry messages = %#v", retryMessages)
	}
}

func TestExecuteAgentLoop_RejectsBlankFinalResponseAfterRetry(t *testing.T) {
	provider := &mockProvider{responses: []*llm.CompletionResponse{
		{Content: "", StopReason: "stop"},
		{Content: "\t", StopReason: "end_turn"},
	}}

	_, err := executeAgentLoop(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "investigate"}}, "", "test-model",
		[]llm.Tool{{Name: "web_search"}}, nil, nil,
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "empty final response after one retry") {
		t.Fatalf("error = %q", err)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(provider.requests))
	}
	if len(provider.requests[1].Tools) != 0 {
		t.Fatalf("retry request tools = %d, want 0", len(provider.requests[1].Tools))
	}
}

func TestExecuteAgentLoop_RejectsNonCompletionStopReasons(t *testing.T) {
	stopReasons := []string{"length", "max_tokens", "incomplete", "failed", "pause_turn", "content_filter", "refusal"}
	for _, stopReason := range stopReasons {
		t.Run(stopReason, func(t *testing.T) {
			provider := &mockProvider{response: &llm.CompletionResponse{
				Content:    "partial output",
				StopReason: stopReason,
			}}

			_, err := executeAgentLoop(
				context.Background(), provider, []llm.Message{{Role: roleUser, Content: "investigate"}}, "", "test-model",
				nil, nil, nil,
			)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), stopReason) {
				t.Fatalf("error = %q, want stop reason %q", err, stopReason)
			}
		})
	}
}

func TestExecuteAgentLoop_RejectsMissingStopReason(t *testing.T) {
	provider := &mockProvider{response: &llm.CompletionResponse{Content: "partial output"}}

	_, err := executeAgentLoop(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "investigate"}}, "", "test-model",
		nil, nil, nil,
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unsupported completion outcome") {
		t.Fatalf("error = %q", err)
	}
}

func TestExecuteAgentLoop_RejectsNilResponse(t *testing.T) {
	provider := &mockProvider{}

	_, err := executeAgentLoop(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "investigate"}}, "", "test-model",
		nil, nil, nil,
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unsupported completion outcome") {
		t.Fatalf("error = %q", err)
	}
}

func TestAIWorkerEventCompletenessSmoke(t *testing.T) {
	provider := &mockProvider{
		response: &llm.CompletionResponse{
			Content:      "Task completed successfully",
			StopReason:   "end_turn",
			InputTokens:  12,
			OutputTokens: 8,
			Model:        "test-model",
			Provider:     "azure.ai.openai",
		},
	}
	recorder := common.NewFakeEventRecorder()
	common.RecordEvent(context.Background(), recorder, events.ExecutionEventTypeWorkerStarted,
		common.WithEventTaskName("task-events"),
		common.WithEventContent(eventContent(map[string]any{"provider": provider.Name(), "model": "test-model"})),
	)

	result, err := executeAgentLoopWithEvents(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "hello"}}, "", "test-model",
		modelSettings{maxTokens: 4096}, nil, nil, nil, recorder,
	)
	if err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}
	common.RecordEvent(context.Background(), recorder, events.ExecutionEventTypeResultSubmitted,
		common.WithEventTaskName("task-events"),
		common.WithEventContent(eventContent(map[string]any{"resultLength": len(result)})),
	)
	common.RecordEvent(context.Background(), recorder, events.ExecutionEventTypeWorkerCompleted,
		common.WithEventTaskName("task-events"),
	)

	assertRecordedEventTypesEventually(t, recorder, []string{
		events.ExecutionEventTypeWorkerStarted,
		events.ExecutionEventTypeModelRequestStarted,
		events.ExecutionEventTypeModelRequestCompleted,
		events.ExecutionEventTypeModelMessage,
		events.ExecutionEventTypeResultSubmitted,
		events.ExecutionEventTypeWorkerCompleted,
	})
	data, err := json.Marshal(recorder.Events())
	if err != nil {
		t.Fatalf("marshal events: %v", err)
	}
	if strings.Contains(string(data), "sk-test12345678901234567890") {
		t.Fatalf("AI worker events leaked fake API key: %s", data)
	}
	var sawResponseTelemetry bool
	for _, event := range recorder.Events() {
		if event.Type != events.ExecutionEventTypeModelRequestCompleted {
			continue
		}
		var content map[string]any
		if err := json.Unmarshal(event.Content, &content); err != nil {
			t.Fatalf("unmarshal model event content: %v", err)
		}
		if content["provider"] == "azure.ai.openai" && content["model"] == "test-model" {
			sawResponseTelemetry = true
			break
		}
	}
	if !sawResponseTelemetry {
		t.Fatalf("model completion event did not preserve response provider and model: %#v", recorder.Events())
	}
}

func TestAIWorkerRecordsRejectedToolTelemetry(t *testing.T) {
	spans := testutil.NewSpanHarness(t)
	provider := &mockProvider{responses: []*llm.CompletionResponse{
		{
			Content: "calling disabled tool",
			ToolCalls: []llm.ToolCall{{
				ID:        "call-disabled",
				Name:      "disabled_tool",
				Arguments: json.RawMessage(`{}`),
			}},
			StopReason: "tool_use",
			Model:      "test-model",
		},
		{Content: "done", StopReason: "end_turn", Model: "test-model"},
	}}
	recorder := common.NewFakeEventRecorder()

	if _, err := executeAgentLoopWithEvents(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "use disabled tool"}}, "", "test-model",
		modelSettings{maxTokens: 4096}, nil, nil, nil, recorder,
	); err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}

	for _, span := range spans.Recorder.Ended() {
		if span.Name() != "execute_tool rejected_tool" {
			continue
		}
		attrs := map[string]string{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
		if attrs[genai.AttrToolCallID] != "call-disabled" || attrs[genai.AttrErrorType] != "tool_not_enabled" {
			t.Fatalf("rejected span attrs = %#v", attrs)
		}
		return
	}
	t.Fatalf("missing rejected tool span, got %#v", spans.Recorder.Ended())
}

func TestAIWorkerEventToolCallCompleteness(t *testing.T) {
	restore := replaceDefaultToolRegistryForTest(t)
	defer restore()
	toolspkg.DefaultRegistry.Register(staticTestTool{name: customToolName})
	llmTools := toolspkg.DefaultRegistry.ToLLMTools([]string{customToolName})
	provider := &mockProvider{responses: []*llm.CompletionResponse{
		{
			Content: "calling tool",
			ToolCalls: []llm.ToolCall{{
				ID:        "call-1",
				Name:      customToolName,
				Arguments: json.RawMessage(`{"path":"README.md"}`),
			}},
			StopReason: "tool_use",
			Model:      "test-model",
		},
		{Content: doneResult, StopReason: "end_turn", Model: "test-model"},
	}}
	recorder := common.NewFakeEventRecorder()

	result, err := executeAgentLoopWithEvents(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "use tool"}}, "", "test-model",
		modelSettings{maxTokens: 4096}, llmTools, nil, nil, recorder,
	)
	if err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}
	if result != doneResult {
		t.Fatalf("result = %q, want done", result)
	}
	assertRecordedEventTypesEventually(t, recorder, []string{
		events.ExecutionEventTypeToolCallStarted,
		events.ExecutionEventTypeToolCallCompleted,
	})
	captured := recorder.Events()
	var sawToolMetadata bool
	for _, event := range captured {
		if event.Type == events.ExecutionEventTypeToolCallCompleted &&
			event.ToolName == customToolName &&
			event.ToolCallID == "call-1" {
			sawToolMetadata = true
		}
	}
	if !sawToolMetadata {
		t.Fatalf("tool call metadata missing in events: %#v", captured)
	}
}

func TestAIWorkerEventContextTruncated(t *testing.T) {
	provider := &mockProvider{
		errs:      []error{&llm.ProviderError{StatusCode: http.StatusBadRequest, Message: "context window too long"}},
		responses: []*llm.CompletionResponse{{Content: "ok", StopReason: "end_turn", Model: "test-model"}},
	}
	recorder := common.NewFakeEventRecorder()
	result, err := executeAgentLoopWithEvents(
		context.Background(), provider,
		[]llm.Message{{Role: roleUser, Content: strings.Repeat("hello ", 200)}},
		"", "test-model", modelSettings{maxTokens: 4096}, nil, nil, nil, recorder,
	)
	if err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}
	if result != "ok" {
		t.Fatalf("result = %q, want ok", result)
	}
	assertRecordedEventTypesEventually(t, recorder, []string{events.ExecutionEventTypeContextTruncated})
}

func TestAIWorkerEventRecorderFailureDoesNotChangeResult(t *testing.T) {
	provider := &mockProvider{response: &llm.CompletionResponse{Content: "ok", StopReason: "end_turn"}}
	result, err := executeAgentLoopWithEvents(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "hello"}}, "", "test-model",
		modelSettings{maxTokens: 4096}, nil, nil, nil, panicEventRecorder{},
	)
	if err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}
	if result != "ok" {
		t.Fatalf("result = %q, want ok", result)
	}
}

func TestAIWorkerEventRecordsValidationFailure(t *testing.T) {
	gotBody := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/events/default/task/invalid-ai-task" {
			t.Errorf("path = %s, want internal event path", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotBody <- body
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "invalid-ai-task")
	t.Setenv(workerenv.AIProvider, "")
	t.Setenv(workerenv.AIModel, "")
	t.Setenv(workerenv.AIPrompt, "")

	err := run("")
	if err == nil {
		t.Fatal("run() error = nil, want validation failure")
	}
	select {
	case body := <-gotBody:
		if body["type"] != events.ExecutionEventTypeWorkerFailed {
			t.Fatalf("event type = %#v, want WorkerFailed", body["type"])
		}
		if body["taskName"] != "invalid-ai-task" {
			t.Fatalf("taskName = %#v, want invalid-ai-task", body["taskName"])
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for WorkerFailed event")
	}
}

func TestExecuteAgentLoop_CompletionError(t *testing.T) {
	provider := &mockProvider{
		err: fmt.Errorf("provider error"),
	}

	messages := []llm.Message{
		{Role: roleUser, Content: "hello"},
	}

	_, err := executeAgentLoop(
		context.Background(), provider, messages, "", "test-model",
		nil, nil, nil,
	)
	if err == nil {
		t.Fatal("expected error from provider failure")
	}
	if !strings.Contains(err.Error(), "completion failed") {
		t.Errorf("error = %q, want mention of completion failed", err)
	}
}

func TestFinishAIWorkerRun_SettlesBeforeTerminalPublication(t *testing.T) {
	for _, canceledBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceledBefore=%t", canceledBefore), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if canceledBefore {
				cancel()
			}
			recorder := &terminalAIEventRecorder{cancel: cancel}
			err := finishAIWorkerRun(ctx, recorder, "task", nil)
			want := "WorkerCompleted"
			if canceledBefore {
				want = "WorkerFailed"
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want cancellation", err)
				}
			} else if err != nil {
				t.Fatalf("settled success changed after publication: %v", err)
			}
			if len(recorder.types) != 1 || recorder.types[0] != want {
				t.Fatalf("terminal events = %v, want only %s", recorder.types, want)
			}
			if !recorder.bounded || !recorder.activeAfterCancel {
				t.Fatal("terminal publication needs an independent bounded context")
			}
			if !errors.Is(recorder.ctx.Err(), context.Canceled) {
				t.Fatal("publication context was not released")
			}
		})
	}
}

func TestDeliverAIRunKeepsArtifactsUnlessCanceled(t *testing.T) {
	const invoice = `{"total_cents":1000}`
	providerFailure := errors.New("provider unavailable")
	reply := func(content, stopReason string) []*llm.CompletionResponse {
		return []*llm.CompletionResponse{{Content: content, StopReason: stopReason}}
	}
	for _, test := range []struct {
		name      string
		responses []*llm.CompletionResponse
		errs      []error
		result    string
		canceled  bool
		uploads   int32
		wantErr   bool
	}{
		{name: "empty after retry", responses: append(reply("", "stop"), reply("\t", "stop")...), uploads: 1, wantErr: true},
		{name: "token limit", responses: reply("partial", "length"), uploads: 1, wantErr: true},
		{name: "provider error", errs: []error{providerFailure}, uploads: 1, wantErr: true},
		{name: "result rejected", result: "done", uploads: 1, wantErr: true},
		{name: "refused", responses: reply("", "refusal"), uploads: 1, wantErr: true},
		{name: "canceled", responses: reply("partial", "length"), canceled: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ORKA_ARTIFACTS_DIR", dir)
			t.Setenv(workerenv.TaskName, "writer")
			t.Setenv(workerenv.TaskNamespace, "default")
			if err := os.WriteFile(filepath.Join(dir, "invoice.json"), []byte(invoice), 0o600); err != nil {
				t.Fatal(err)
			}
			var uploads atomic.Int32
			mux := http.NewServeMux()
			const uploadRoute = "POST /internal/v1/artifacts/default/writer/invoice.json"
			mux.HandleFunc(uploadRoute, func(writer http.ResponseWriter, request *http.Request) {
				body, err := io.ReadAll(request.Body)
				if err != nil || string(body) != invoice {
					t.Errorf("invoice upload = %q, err = %v", body, err)
				}
				uploads.Add(1)
				writer.WriteHeader(http.StatusCreated)
			})
			mux.HandleFunc("/", func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(http.StatusForbidden)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			t.Setenv(workerenv.ControllerURL, server.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var runErr error
			if test.result == "" {
				provider := &mockProvider{responses: test.responses, errs: test.errs}
				_, runErr = executeAgentLoop(ctx, provider, nil, "", "test-model", nil, nil, nil)
				if runErr == nil {
					t.Fatal("agent loop succeeded; want a failed run")
				}
			}
			if test.canceled {
				cancel()
			}
			err := deliverAIRun(ctx, common.NewFakeEventRecorder(), "writer", test.result, runErr)
			if (err != nil) != test.wantErr || (runErr != nil && !errors.Is(err, runErr)) {
				t.Fatalf("deliverAIRun() = %v, want original failure %v", err, runErr)
			}
			if test.name == "provider error" && !errors.Is(err, providerFailure) {
				t.Fatalf("deliverAIRun() = %v, want provider failure preserved", err)
			}
			if got := uploads.Load(); got != test.uploads {
				t.Fatalf("uploads = %d, want %d", got, test.uploads)
			}
		})
	}
}

type terminalAIEventRecorder struct {
	cancel            context.CancelFunc
	types             []string
	ctx               context.Context
	bounded           bool
	activeAfterCancel bool
}

func (r *terminalAIEventRecorder) Record(ctx context.Context, eventType string, _ ...common.EventOption) {
	r.types = append(r.types, eventType)
	r.cancel()
	r.ctx = ctx
	_, r.bounded = ctx.Deadline()
	r.activeAfterCancel = ctx.Err() == nil
}

func TestUploadAIArtifacts_ReturnsCancellationDuringFailureEvent(t *testing.T) {
	artifactDir := filepath.Join(t.TempDir(), "artifacts")
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		t.Fatalf("create artifacts dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "evidence.txt"), []byte("evidence"), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("ORKA_ARTIFACTS_DIR", artifactDir)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "artifact-failure-task")

	ctx, cancel := context.WithCancel(context.Background())
	err := uploadAIArtifacts(ctx, cancelAIEventRecorder{cancel: cancel}, "artifact-failure-task")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("uploadAIArtifacts() error = %v, want context canceled", err)
	}
}

type cancelAIEventRecorder struct {
	cancel context.CancelFunc
}

func (r cancelAIEventRecorder) Record(context.Context, string, ...common.EventOption) {
	r.cancel()
}

func TestWriteResult_CancelsInFlightRequest(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestStarted)
		<-releaseRequest
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	defer close(releaseRequest)

	t.Setenv(workerenv.ResultEndpoint, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- writeResult(ctx, "test result") }()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for result request")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("writeResult() error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("writeResult() did not stop after cancellation")
	}
}

func TestWriteResult_NoEndpoint(t *testing.T) {
	t.Setenv("ORKA_RESULT_ENDPOINT", "")
	t.Setenv("ORKA_CONTROLLER_URL", "")

	err := writeResult(context.Background(), "test result")
	if err == nil {
		t.Fatal("expected error without result endpoint")
	}
}

func TestWriteResult_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("ORKA_RESULT_ENDPOINT", server.URL)

	err := writeResult(context.Background(), "test result")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadSessionContext_WithTempFile(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "session")
	os.MkdirAll(transcriptDir, 0o755) //nolint:errcheck

	content := `{"role":"user","content":"Hello"}
{"role":"assistant","content":"Hi there"}
{"role":"tool","content":"tool result"}
`
	transcriptPath := filepath.Join(transcriptDir, "transcript.jsonl")
	os.WriteFile(transcriptPath, []byte(content), 0o644) //nolint:errcheck

	messages, err := loadSessionContext(transcriptPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].Content != "Hello" || messages[1].Content != "Hi there" {
		t.Fatalf("loadSessionContext() = %#v, want user and assistant messages only", messages)
	}
}

func TestLoadPlanContext_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	t.Setenv("ORKA_CONTROLLER_URL", server.URL)
	t.Setenv("ORKA_TASK_NAME", "test-task")
	t.Setenv("ORKA_TASK_NAMESPACE", "default")

	result, err := loadPlanContext(t.Context())
	if err == nil {
		t.Fatal("expected plan fetch error")
	}
	if result != "" {
		t.Errorf("expected empty result for server error, got: %s", result)
	}
}

func TestLoadPlanContext_EmptyPlanDocument(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Summary":      "Phase 1",
			"ProgressPct":  50,
			"GoalComplete": false,
			"PlanDocument": "",
			"Iteration":    1,
		})
	}))
	defer server.Close()

	t.Setenv("ORKA_CONTROLLER_URL", server.URL)
	t.Setenv("ORKA_TASK_NAME", "test-task")
	t.Setenv("ORKA_TASK_NAMESPACE", "default")

	result, err := loadPlanContext(t.Context())
	if err != nil {
		t.Fatalf("load plan context: %v", err)
	}
	if result != "" {
		t.Errorf("expected empty result for empty PlanDocument, got: %s", result)
	}
}

func TestLoadPlanContext_MalformedJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{not json}")) //nolint:errcheck
	}))
	defer server.Close()

	t.Setenv("ORKA_CONTROLLER_URL", server.URL)
	t.Setenv("ORKA_TASK_NAME", "test-task")
	t.Setenv("ORKA_TASK_NAMESPACE", "default")

	result, err := loadPlanContext(t.Context())
	if err == nil {
		t.Fatal("expected plan fetch error")
	}
	if result != "" {
		t.Errorf("expected empty result for malformed JSON, got: %s", result)
	}
}

type mockProvider struct {
	response  *llm.CompletionResponse
	responses []*llm.CompletionResponse
	err       error
	errs      []error
	requests  []*llm.CompletionRequest
}

func (m *mockProvider) Complete(_ context.Context, req *llm.CompletionRequest) (*llm.CompletionResponse, error) {
	reqCopy := *req
	reqCopy.Messages = append([]llm.Message(nil), req.Messages...)
	reqCopy.Tools = append([]llm.Tool(nil), req.Tools...)
	m.requests = append(m.requests, &reqCopy)
	if len(m.errs) > 0 {
		err := m.errs[0]
		m.errs = m.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	if len(m.responses) > 0 {
		resp := m.responses[0]
		m.responses = m.responses[1:]
		return resp, nil
	}
	return m.response, m.err
}

func (m *mockProvider) Stream(_ context.Context, _ *llm.CompletionRequest) (<-chan llm.StreamChunk, error) {
	return nil, fmt.Errorf("stream not implemented")
}

func (m *mockProvider) Name() string {
	return "mock"
}

type staticTestTool struct {
	name string
}

func (t staticTestTool) Name() string { return t.name }

func (t staticTestTool) Description() string { return "test tool" }

func (t staticTestTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

func (t staticTestTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "tool result", nil
}

type panicEventRecorder struct{}

func (panicEventRecorder) Record(context.Context, string, ...common.EventOption) {
	panic("event recorder failed")
}

func replaceDefaultToolRegistryForTest(t *testing.T) func() {
	t.Helper()
	original := toolspkg.DefaultRegistry
	toolspkg.DefaultRegistry = toolspkg.NewRegistry()
	return func() { toolspkg.DefaultRegistry = original }
}

func assertEventTypesPresent(t *testing.T, got []string, want []string) {
	t.Helper()
	seen := make(map[string]bool, len(got))
	for _, typ := range got {
		seen[typ] = true
	}
	for _, typ := range want {
		if !seen[typ] {
			t.Fatalf("event types %v missing %s", got, typ)
		}
	}
}

func assertRecordedEventTypesEventually(t *testing.T, recorder *common.FakeEventRecorder, want []string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	var got []string
	for time.Now().Before(deadline) {
		got = recorder.EventTypes()
		if hasEventTypes(got, want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertEventTypesPresent(t, got, want)
}

func hasEventTypes(got []string, want []string) bool {
	seen := make(map[string]bool, len(got))
	for _, typ := range got {
		seen[typ] = true
	}
	for _, typ := range want {
		if !seen[typ] {
			return false
		}
	}
	return true
}

func TestExecuteAgentLoopTracingStepParentsModelAndToolSiblings(t *testing.T) {
	if _, err := tracing.Init("test", false); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	spans := testutil.NewSpanHarness(t)
	restore := replaceDefaultToolRegistryForTest(t)
	defer restore()
	toolspkg.DefaultRegistry.Register(staticTestTool{name: customToolName})
	llmTools := toolspkg.DefaultRegistry.ToLLMTools([]string{customToolName})
	provider := llm.NewTracingProvider(&mockProvider{responses: []*llm.CompletionResponse{
		{
			Content: "calling tool",
			ToolCalls: []llm.ToolCall{{
				ID:        "call-1",
				Name:      customToolName,
				Arguments: json.RawMessage(`{"path":"README.md"}`),
			}},
			StopReason: "tool_use",
			Model:      "test-model",
		},
		{Content: "done", StopReason: "end_turn", Model: "test-model"},
	}})
	baseToolCtx := &toolspkg.ToolContext{TaskID: "task-a", Namespace: "team-a", Tenant: "team-a"}
	result, err := executeAgentLoopWithEvents(
		context.Background(), provider, []llm.Message{{Role: roleUser, Content: "use tool"}}, "", "test-model",
		modelSettings{maxTokens: 4096}, llmTools, nil, nil, common.NoopEventRecorder{}, baseToolCtx,
	)
	if err != nil {
		t.Fatalf("executeAgentLoopWithEvents() error = %v", err)
	}
	if result != "done" {
		t.Fatalf("result = %q, want done", result)
	}

	ended := spans.Recorder.Ended()
	toolSpan := testutil.SpanNamed(ended, "execute_tool "+customToolName)
	if toolSpan == nil {
		t.Fatal("missing tool span")
	}
	var stepSpan sdktrace.ReadOnlySpan
	for _, span := range testutil.SpansNamed(ended, "agent.step") {
		attrs := testutil.AttributeMap(span)
		if attrs["agent.step.tool_call_count"].AsInt64() == 1 {
			stepSpan = span
			break
		}
	}
	if stepSpan == nil {
		t.Fatal("missing first agent.step span")
	}
	var modelSpan sdktrace.ReadOnlySpan
	for _, span := range testutil.SpansNamed(ended, "chat test-model") {
		if span.Parent().SpanID() == stepSpan.SpanContext().SpanID() {
			modelSpan = span
			break
		}
	}
	if modelSpan == nil {
		t.Fatal("missing model span under first step")
	}
	if got, want := toolSpan.Parent().SpanID(), stepSpan.SpanContext().SpanID(); got != want {
		t.Fatalf("tool parent = %s, want step %s", got, want)
	}
	if toolSpan.Parent().SpanID() == modelSpan.SpanContext().SpanID() {
		t.Fatalf("tool span is child of model span; want sibling under step")
	}
	attrs := testutil.AttributeMap(stepSpan)
	if got := attrs[tracing.AttrTaskID].AsString(); got != "task-a" {
		t.Fatalf("step %s = %q", tracing.AttrTaskID, got)
	}
}

func TestBuildInitialMessagesDoesNotDuplicateTranscriptPrompt(t *testing.T) {
	session := []llm.Message{{Role: roleUser, Content: "current gateway message"}}
	messages := buildInitialMessages(session, "current gateway message", true, "", "")
	if len(messages) != 1 || messages[0].Content != "current gateway message" {
		t.Fatalf("messages = %#v, want transcript prompt exactly once", messages)
	}
	fallback := buildInitialMessages(nil, "current gateway message", true, "", "")
	if len(fallback) != 1 || fallback[0].Content != "current gateway message" {
		t.Fatalf("fallback messages = %#v", fallback)
	}
}

func TestBuildInitialMessagesPreservesAutonomousContextWithIncludedPrompt(t *testing.T) {
	session := []llm.Message{{Role: roleUser, Content: "current gateway message"}}
	planContext := "## Previous Plan State\n\nkeep the migration plan"
	approvalContext := "## Resolved Human Approvals\n\n- APPROVED call-1"
	fullPrompt := planContext + "\n\n" + approvalContext + "\n\n## Task\n\ncurrent gateway message"
	messages := buildInitialMessages(session, fullPrompt, true, planContext, approvalContext)
	if len(messages) != 1 {
		t.Fatalf("messages = %#v, want one merged user message", messages)
	}
	if strings.Count(messages[0].Content, "current gateway message") != 1 ||
		!strings.Contains(messages[0].Content, "Previous Plan State") ||
		!strings.Contains(messages[0].Content, "Resolved Human Approvals") {
		t.Fatalf("merged content = %q", messages[0].Content)
	}
}

func TestBuildInitialMessagesPreservesCompleteApprovalsWhenPlanIsTruncated(t *testing.T) {
	current := strings.Repeat("u", 64<<10)
	planContext := "## Previous Plan State\n\n" + strings.Repeat("p", 64<<10)
	approvalContext := "## Resolved Human Approvals\n\n- APPROVED critical-call"
	messages := buildInitialMessages(
		[]llm.Message{{Role: roleUser, Content: current}},
		planContext+"\n\n"+approvalContext+"\n\n## Task\n\n"+current,
		true,
		planContext,
		approvalContext,
	)
	if len(messages) != 1 || !strings.Contains(messages[0].Content, approvalContext) {
		t.Fatalf("resolved approvals were not preserved: %#v", messages)
	}
	if strings.Count(messages[0].Content, "APPROVED critical-call") != 1 ||
		strings.Count(messages[0].Content, current) != 1 {
		t.Fatalf("merged context duplicated or lost required content")
	}
}

func TestBuildInitialMessagesBoundsTranscriptBytesAndKeepsFinalUser(t *testing.T) {
	current := strings.Repeat("u", 64<<10)
	session := []llm.Message{
		{Role: roleUser, Content: "old question"},
		{Role: "assistant", Content: strings.Repeat("a", 80<<10)},
		{Role: roleUser, Content: current},
	}
	messages := buildInitialMessages(session, current, true, "", "")
	total := 0
	foundCurrent := false
	for _, message := range messages {
		total += initialMessageBytes(message)
		if message.Role == roleUser && message.Content == current {
			foundCurrent = true
		}
	}
	if total > maxSessionContextBytes {
		t.Fatalf("bounded messages use %d bytes, want <= %d", total, maxSessionContextBytes)
	}
	if !foundCurrent {
		t.Fatalf("final user message missing from %#v", messages)
	}
	if len(messages) != 1 || strings.Contains(messages[0].Content, "old question") {
		t.Fatalf("history is not a contiguous suffix: %#v", messages)
	}
}

func TestBuildInitialMessagesPreservesOversizedTaskPrompt(t *testing.T) {
	prompt := strings.Repeat("p", 128<<10)
	messages := buildInitialMessages(
		[]llm.Message{{Role: "assistant", Content: "prior context"}},
		prompt,
		false,
		"",
		"",
	)
	if len(messages) == 0 || messages[len(messages)-1].Content != prompt {
		t.Fatalf("oversized Task prompt was changed: last=%d bytes", len(messages[len(messages)-1].Content))
	}
}

func TestBuildInitialMessagesDropsLeadingOrphanAssistant(t *testing.T) {
	messages := buildInitialMessages([]llm.Message{
		{Role: roleUser, Content: strings.Repeat("q", 96<<10)},
		{Role: "assistant", Content: "orphaned reply"},
		{Role: roleUser, Content: "current question"},
	}, "current question", true, "", "")
	if len(messages) != 1 || messages[0].Role != roleUser || messages[0].Content != "current question" {
		t.Fatalf("bounded turn history = %#v, want only the complete current user turn", messages)
	}
}

func TestParseSessionContextIncludesGatewaySenderProvenance(t *testing.T) {
	encoded, err := json.Marshal(store.SessionMessage{
		Role: roleUser, Content: "current", SourceType: "gateway-event",
		Metadata: map[string]string{
			"senderId": "user-1", "senderDisplayName": "User One", "accountId": "acct", "contextId": "room",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := parseSessionContext(append(encoded, '\n'), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Role != roleUser {
		t.Fatalf("parseSessionContext() = %#v", messages)
	}
	for _, want := range []string{`senderId="user-1"`, `senderDisplayName="User One"`, `contextId="room"`, "current"} {
		if !strings.Contains(messages[0].Content, want) {
			t.Fatalf("parsed content = %q, want %q", messages[0].Content, want)
		}
	}
}

func TestSealChildTaskViaControllerAsksTheParentEndpoint(t *testing.T) {
	var path, auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.EscapedPath(), r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "parent-task")
	t.Setenv(workerenv.ServiceAccountTokenPath, "")
	t.Setenv(workerenv.ServiceAccountToken, "sa-token")
	previous := sealHTTPClient
	sealHTTPClient = server.Client
	t.Cleanup(func() { sealHTTPClient = previous })
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "child task", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{RequestedBy: &corev1alpha1.RequestedBy{
			Issuer: "https://issuer.example.test", Subject: "alice",
		}},
	}
	if err := sealChildTaskViaController(context.Background(), nil, child); err != nil {
		t.Fatal(err)
	}
	wantPath := "/internal/v1/tasks/default/parent-task/children/child%20task/requester-stamp"
	if path != wantPath || auth != "Bearer sa-token" {
		t.Fatalf("path = %q auth = %q", path, auth)
	}
	path = ""
	plain := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	if err := sealChildTaskViaController(context.Background(), nil, plain); err != nil || path != "" {
		t.Fatalf("plain child: err = %v path = %q", err, path)
	}
}

func TestSealChildTaskViaControllerRetriesConflicts(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "parent-task")
	t.Setenv(workerenv.ServiceAccountTokenPath, "")
	t.Setenv(workerenv.ServiceAccountToken, "sa-token")
	previousClient, previousBackoff := sealHTTPClient, sealConflictBackoff
	sealHTTPClient, sealConflictBackoff = server.Client, time.Millisecond
	t.Cleanup(func() { sealHTTPClient, sealConflictBackoff = previousClient, previousBackoff })
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{RequestedBy: &corev1alpha1.RequestedBy{
			Issuer: "https://issuer.example.test", Subject: "alice",
		}},
	}
	if err := sealChildTaskViaController(context.Background(), nil, child); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want two conflicts then success", got)
	}
	attempts.Store(-1000)
	if err := sealChildTaskViaController(context.Background(), nil, child); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != -996 {
		t.Fatalf("bounded attempts = %d, want 4", got+1000)
	}
}

func TestSealChildTaskViaControllerRetriesTransientFailures(t *testing.T) {
	var attempts atomic.Int32
	var status atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(int(status.Load()))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Setenv(workerenv.ControllerURL, server.URL)
	t.Setenv(workerenv.TaskNamespace, "default")
	t.Setenv(workerenv.TaskName, "parent-task")
	t.Setenv(workerenv.ServiceAccountTokenPath, "")
	t.Setenv(workerenv.ServiceAccountToken, "sa-token")
	previousClient, previousBackoff := sealHTTPClient, sealConflictBackoff
	sealHTTPClient, sealConflictBackoff = server.Client, time.Millisecond
	t.Cleanup(func() { sealHTTPClient, sealConflictBackoff = previousClient, previousBackoff })
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "child", Namespace: "default"},
		Spec: corev1alpha1.TaskSpec{RequestedBy: &corev1alpha1.RequestedBy{
			Issuer: "https://issuer.example.test", Subject: "alice",
		}},
	}
	for _, tc := range []struct {
		status int32
		want   int32
	}{{http.StatusServiceUnavailable, 2}, {http.StatusForbidden, 1}} {
		attempts.Store(0)
		status.Store(tc.status)
		if err := sealChildTaskViaController(context.Background(), nil, child); err != nil {
			t.Fatal(err)
		}
		if got := attempts.Load(); got != tc.want {
			t.Fatalf("status %d: attempts = %d, want %d", tc.status, got, tc.want)
		}
	}
}

func TestSealHTTPClientStaysOnTheController(t *testing.T) {
	client := sealHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatalf("transport = %#v, want no proxy", client.Transport)
	}
	if client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("the seal client must not follow redirects")
	}
}

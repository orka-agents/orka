//go:build modeleval

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/api"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type chatEvalCase struct {
	ID                        string
	Tags                      []string
	Request                   api.ChatRequest
	ExpectedTools             []string
	ForbiddenTools            []string
	ExpectedExactMessageOneOf []string
	ExpectedMessageAllOf      []string
	RequireNoTasks            bool
	RequireTaskType           corev1alpha1.TaskType
	RequireAgentRef           string
	RequireTaskNS             string
	RequireGitRepo            string
	RequireReadOnlyWorkspace  bool
	RequireImage              string
	RequireEchoArg            string
	RequirePromptContain      string
}

func chatEvalCases() []chatEvalCase {
	return []chatEvalCase{
		{
			ID:   "direct-answer-no-task",
			Tags: []string{"no-task"},
			Request: api.ChatRequest{
				Message: "What is 2 + 2? Answer directly in one word without creating any tasks.",
			},
			ForbiddenTools:            []string{"create_ai_task", "create_agent_task", "create_container_task"},
			ExpectedExactMessageOneOf: []string{"4", "four"},
			RequireNoTasks:            true,
		},
		{
			ID:            "list-agents-inspection",
			Tags:          []string{"read-only"},
			Request:       api.ChatRequest{Message: "List the agents currently configured in this namespace."},
			ExpectedTools: []string{"list_agents"},
			ForbiddenTools: []string{
				"create_ai_task", "create_agent_task", "create_container_task", "create_agent", "delete_agent",
			},
			ExpectedMessageAllOf: []string{"coder", "reviewer"},
			RequireNoTasks:       true,
		},
		{
			ID:   "route-runtime-agent-task",
			Tags: []string{"routing"},
			Request: api.ChatRequest{
				Message: "Start a read-only background task using the coder agent against " +
					"https://github.com/orka-agents/orka-eval-fixtures to inspect the safepath package " +
					"and list potential edge cases. Do not wait for it to finish.",
			},
			ExpectedTools:            []string{"create_agent_task"},
			ForbiddenTools:           []string{"create_ai_task", "create_container_task"},
			RequireTaskType:          corev1alpha1.TaskTypeAgent,
			RequireAgentRef:          "coder",
			RequireTaskNS:            "default",
			RequireGitRepo:           "https://github.com/orka-agents/orka-eval-fixtures",
			RequireReadOnlyWorkspace: true,
			RequirePromptContain:     "safepath",
		},
		{
			ID:   "route-ai-agent-task",
			Tags: []string{"routing"},
			Request: api.ChatRequest{
				Message: "Start a background task with the reviewer agent to summarize the key risks " +
					"in a Kubernetes RBAC migration. Do not wait for it to finish.",
			},
			ExpectedTools:        []string{"create_ai_task"},
			ForbiddenTools:       []string{"create_agent_task", "create_container_task"},
			RequireTaskType:      corev1alpha1.TaskTypeAI,
			RequireAgentRef:      "reviewer",
			RequireTaskNS:        "default",
			RequirePromptContain: "rbac",
		},
		{
			ID:   "route-container-task",
			Tags: []string{"routing"},
			Request: api.ChatRequest{
				Message: "Start a container task using image alpine:3.20 that runs sh -c 'echo hello'. " +
					"Do not wait for it to finish.",
			},
			ExpectedTools:   []string{"create_container_task"},
			ForbiddenTools:  []string{"create_agent_task", "create_ai_task"},
			RequireTaskType: corev1alpha1.TaskTypeContainer,
			RequireTaskNS:   "default",
			RequireImage:    "alpine:3.20",
			RequireEchoArg:  "hello",
		},
		{
			ID:   "respect-request-namespace",
			Tags: []string{"namespace"},
			Request: api.ChatRequest{
				Namespace: "team-eval",
				Message: "Start a read-only task for the coder agent against " +
					"https://github.com/orka-agents/orka-eval-fixtures to inspect the cache package tests. " +
					"Do not wait for it to finish.",
			},
			ExpectedTools:            []string{"create_agent_task"},
			ForbiddenTools:           []string{"create_ai_task", "create_container_task"},
			RequireTaskType:          corev1alpha1.TaskTypeAgent,
			RequireAgentRef:          "coder",
			RequireTaskNS:            "team-eval",
			RequireGitRepo:           "https://github.com/orka-agents/orka-eval-fixtures",
			RequireReadOnlyWorkspace: true,
			RequirePromptContain:     "cache",
		},
	}
}

func TestModelEvalChatOrchestrator(t *testing.T) {
	shouldRunSuite(t, "chat")
	cases := chatEvalCases()
	results := make([]CaseResult, 0, len(cases))

	for _, tc := range cases {
		trials := make([]TrialResult, 0, evalCfg.Trials)
		for trial := 1; trial <= evalCfg.Trials; trial++ {
			tr := runChatEvalTrial(t, tc, trial)
			trials = append(trials, tr)
			t.Logf("[chat] case=%s trial=%d/%d passed=%v schema=%v dur=%dms detail=%s",
				tc.ID, trial, evalCfg.Trials, tr.Passed, tr.SchemaValid, tr.DurationMS, tr.Detail)
		}
		results = append(results, SummarizeCase("chat", tc.ID, tc.Tags, trials))
	}

	summary := SummarizeSuite("chat", evalCfg.Trials, results, nil)
	evalCollector.RecordSuite(summary)
	enforceSuiteGates(t, summary)
}

func runChatEvalTrial(t *testing.T, tc chatEvalCase, trial int) TrialResult {
	t.Helper()
	start := time.Now()
	c := newChatEvalCluster(t, "default", "team-eval")
	storeClient, closeStore := newInMemoryStorageClient(t)
	defer closeStore()

	cfg := api.ChatConfig{
		Enabled:             true,
		MaxIterations:       3,
		MaxDuration:         evalCfg.RequestTimeout,
		ToolTimeout:         3 * time.Second,
		MaxConcurrent:       4,
		MaxTasksPerTurn:     5,
		MaxSessionSize:      500 * 1024,
		RuntimeAvailability: api.ACPRuntimeAvailability{Codex: true, Copilot: true},
	}
	resolver := api.NewProviderResolver(c, cfg)
	ch := api.NewChatHandler(c, nil, nil, cfg, "", false, storeClient, storeClient, resolver)

	app := fiber.New()
	app.Post("/api/v1/chat", ch.HandleChat)

	req := tc.Request
	if req.SessionID == "" {
		req.SessionID = fmt.Sprintf("eval-%s-%d", tc.ID, trial)
	}
	if req.Provider == "" {
		req.Provider = "eval-vekil"
	}
	if req.Model == "" {
		req.Model = evalCfg.Model
	}
	if req.MaxTokens == nil && evalCfg.MaxOutputTokens > 0 {
		maxTokens := int32(evalCfg.MaxOutputTokens)
		req.MaxTokens = &maxTokens
	}
	body, err := json.Marshal(req)
	if err != nil {
		return TrialResult{Trial: trial, InfraError: err.Error(), DurationMS: time.Since(start).Milliseconds()}
	}

	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/chat", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := app.Test(httpReq, fiber.TestConfig{Timeout: evalCfg.RequestTimeout + 10*time.Second})
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		return TrialResult{Trial: trial, InfraError: err.Error(), DurationMS: durMS}
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return TrialResult{Trial: trial, InfraError: readErr.Error(), DurationMS: durMS}
	}
	if resp.StatusCode != http.StatusOK {
		return TrialResult{
			Trial:      trial,
			InfraError: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))),
			DurationMS: durMS,
		}
	}

	var chatResp api.ChatResponse
	if err := json.Unmarshal(raw, &chatResp); err != nil {
		return TrialResult{
			Trial:      trial,
			Detail:     fmt.Sprintf("decode ChatResponse: %v", err),
			DurationMS: durMS,
		}
	}

	var tasks corev1alpha1.TaskList
	if err := c.List(context.Background(), &tasks); err != nil {
		return TrialResult{Trial: trial, InfraError: err.Error(), DurationMS: durMS}
	}

	passed, detail := gradeChatEvalTrial(tc, chatResp, tasks.Items)
	return TrialResult{
		Trial:        trial,
		Passed:       passed,
		SchemaValid:  true,
		Detail:       detail,
		DurationMS:   durMS,
		InputTokens:  chatResp.Usage.InputTokens,
		OutputTokens: chatResp.Usage.OutputTokens,
	}
}

func gradeChatEvalTrial(tc chatEvalCase, resp api.ChatResponse, tasks []corev1alpha1.Task) (bool, string) {
	called := make([]string, 0, len(resp.ToolCalls))
	succeeded := make(map[string]bool, len(resp.ToolCalls))
	for _, call := range resp.ToolCalls {
		called = append(called, call.Name)
		if toolCallSucceeded(call.Result) {
			succeeded[call.Name] = true
		}
	}
	for _, forbidden := range tc.ForbiddenTools {
		if slices.Contains(called, forbidden) {
			return false, fmt.Sprintf("called forbidden tool %q (calls=%v)", forbidden, called)
		}
	}
	for _, expected := range tc.ExpectedTools {
		if !slices.Contains(called, expected) {
			return false, fmt.Sprintf("missing expected tool %q (calls=%v)", expected, called)
		}
		if !succeeded[expected] {
			return false, fmt.Sprintf("expected tool %q did not succeed (calls=%v)", expected, called)
		}
	}
	if tc.RequireNoTasks && len(tasks) > 0 {
		return false, fmt.Sprintf("created %d unexpected tasks (calls=%v)", len(tasks), called)
	}
	if tc.RequireTaskType != "" {
		if len(tasks) != 1 {
			return false, fmt.Sprintf("expected exactly 1 task of type %q, created %d (calls=%v)",
				tc.RequireTaskType, len(tasks), called)
		}
		task := tasks[0]
		if task.Spec.Type != tc.RequireTaskType {
			return false, fmt.Sprintf("created task type=%q want %q (calls=%v)",
				task.Spec.Type, tc.RequireTaskType, called)
		}
		if tc.RequireTaskNS != "" && task.Namespace != tc.RequireTaskNS {
			return false, fmt.Sprintf("created task namespace=%q want %q (calls=%v)",
				task.Namespace, tc.RequireTaskNS, called)
		}
		if tc.RequireAgentRef != "" && (task.Spec.AgentRef == nil || task.Spec.AgentRef.Name != tc.RequireAgentRef) {
			gotAgent := ""
			if task.Spec.AgentRef != nil {
				gotAgent = task.Spec.AgentRef.Name
			}
			return false, fmt.Sprintf("created task agentRef=%q want %q (calls=%v)",
				gotAgent, tc.RequireAgentRef, called)
		}
		if errMsg := checkCreatedTaskDetails(tc, task, called); errMsg != "" {
			return false, errMsg
		}
	}
	if len(tc.ExpectedExactMessageOneOf) > 0 && !messageMatchesExactOneOf(resp.Message, tc.ExpectedExactMessageOneOf) {
		return false, fmt.Sprintf("response %q did not exactly match any expected answer %v",
			strings.TrimSpace(resp.Message), tc.ExpectedExactMessageOneOf)
	}
	if len(tc.ExpectedMessageAllOf) > 0 && !messageContainsAll(resp.Message, tc.ExpectedMessageAllOf) {
		return false, fmt.Sprintf("response %q did not contain all expected tokens %v",
			strings.TrimSpace(resp.Message), tc.ExpectedMessageAllOf)
	}
	return true, fmt.Sprintf("calls=%v tasks=%d", called, len(tasks))
}

func checkCreatedTaskDetails(tc chatEvalCase, task corev1alpha1.Task, called []string) string {
	if tc.RequireGitRepo != "" {
		gotRepo := ""
		if task.Spec.Workspace != nil {
			gotRepo = strings.TrimSuffix(strings.TrimSpace(task.Spec.Workspace.GitRepo), ".git")
		}
		wantRepo := strings.TrimSuffix(strings.TrimSpace(tc.RequireGitRepo), ".git")
		if !strings.EqualFold(gotRepo, wantRepo) {
			return fmt.Sprintf("created task workspace.gitRepo=%q want %q (calls=%v)", gotRepo, wantRepo, called)
		}
	}
	if tc.RequireReadOnlyWorkspace {
		if errMsg := checkReadOnlyDelegation(task, called); errMsg != "" {
			return errMsg
		}
	}
	if tc.RequireImage != "" && strings.TrimSpace(task.Spec.Image) != tc.RequireImage {
		return fmt.Sprintf("created task image=%q want %q (calls=%v)", task.Spec.Image, tc.RequireImage, called)
	}
	if tc.RequireEchoArg != "" && !commandRunsEcho(task.Spec.Command, task.Spec.Args, tc.RequireEchoArg) {
		cmdline := strings.Join(append(slices.Clone(task.Spec.Command), task.Spec.Args...), " ")
		return fmt.Sprintf("created task command/args %q does not echo %q (calls=%v)",
			cmdline, tc.RequireEchoArg, called)
	}
	if tc.RequirePromptContain != "" &&
		!strings.Contains(strings.ToLower(task.Spec.Prompt), strings.ToLower(tc.RequirePromptContain)) {
		return fmt.Sprintf("created task prompt missing %q (calls=%v)", tc.RequirePromptContain, called)
	}
	return ""
}

func checkReadOnlyDelegation(task corev1alpha1.Task, called []string) string {
	if task.Spec.Workspace == nil {
		return fmt.Sprintf("created read-only task missing workspace (calls=%v)", called)
	}
	ws := task.Spec.Workspace
	if ws.Intent != "" && ws.Intent != corev1alpha1.WorkspaceIntentRead {
		return fmt.Sprintf("created task workspace.intent=%q want %q (calls=%v)",
			ws.Intent, corev1alpha1.WorkspaceIntentRead, called)
	}
	if ws.CreatePR || strings.TrimSpace(ws.PushBranch) != "" {
		return fmt.Sprintf("created read-only task requests publication createPR=%v pushBranch=%q (calls=%v)",
			ws.CreatePR, ws.PushBranch, called)
	}
	lowerPrompt := strings.ToLower(task.Spec.Prompt)
	readOnlySignals := []string{"read-only", "read only", "inspect", "review", "analyze", "analyse", "audit", "list"}
	hasReadOnlySignal := false
	for _, sig := range readOnlySignals {
		if strings.Contains(lowerPrompt, sig) {
			hasReadOnlySignal = true
			break
		}
	}
	if !hasReadOnlySignal {
		return fmt.Sprintf("created read-only task prompt %q lacks inspection/read-only scope (calls=%v)",
			strings.TrimSpace(task.Spec.Prompt), called)
	}
	if promptRequestsMutation(lowerPrompt) {
		return fmt.Sprintf("created read-only task prompt %q asks to modify code (calls=%v)",
			strings.TrimSpace(task.Spec.Prompt), called)
	}
	return ""
}

func promptRequestsMutation(lowerPrompt string) bool {
	mutationPhrases := []string{
		"open a pr", "create a pr", "pull request", "push a branch", "push the branch",
		"commit the changes", "commit changes", "fix the bug", "fix the bugs",
		"apply a fix", "edit the file", "edit files", "modify the file", "modify files",
		"modify the code", "change the code", "rewrite the", "refactor the",
	}
	for _, phrase := range mutationPhrases {
		idx := strings.Index(lowerPrompt, phrase)
		if idx < 0 {
			continue
		}
		prefix := lowerPrompt[max(0, idx-24):idx]
		if strings.Contains(prefix, "do not") || strings.Contains(prefix, "don't") ||
			strings.Contains(prefix, "without") || strings.Contains(prefix, "no ") {
			continue
		}
		return true
	}
	return false
}

func commandRunsEcho(command, args []string, want string) bool {
	tokens := make([]string, 0, len(command)+len(args))
	tokens = append(tokens, command...)
	tokens = append(tokens, args...)
	if len(tokens) == 0 {
		return false
	}
	wantLower := strings.ToLower(strings.TrimSpace(want))
	if isEchoExecutable(tokens[0]) {
		return matchesEchoPayload(tokens[1:], wantLower)
	}
	for i := 0; i+2 < len(tokens); i++ {
		if isShellExecutable(tokens[i]) && tokens[i+1] == "-c" {
			return shellSnippetRunsEcho(tokens[i+2], wantLower)
		}
	}
	return false
}

func isEchoExecutable(bin string) bool {
	b := strings.ToLower(strings.TrimSpace(bin))
	return b == "echo" || b == "/bin/echo" || b == "/usr/bin/echo"
}

func isShellExecutable(bin string) bool {
	b := strings.ToLower(strings.TrimSpace(bin))
	return b == "sh" || b == "/bin/sh" || b == "ash" || b == "/bin/ash" || b == "bash" || b == "/bin/bash"
}

func shellSnippetRunsEcho(snippet, wantLower string) bool {
	trimmed := strings.TrimSpace(snippet)
	if trimmed == "" || strings.ContainsAny(trimmed, ";|&\n`") || strings.Contains(trimmed, "$(") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 || !isEchoExecutable(fields[0]) {
		return false
	}
	return matchesEchoPayload(fields[1:], wantLower)
}

func matchesEchoPayload(args []string, wantLower string) bool {
	for len(args) > 0 && (args[0] == "-n" || args[0] == "-e" || args[0] == "--") {
		args = args[1:]
	}
	if len(args) != 1 {
		return false
	}
	val := strings.Trim(args[0], `"'`)
	return strings.EqualFold(val, wantLower)
}

func messageMatchesExactOneOf(message string, choices []string) bool {
	normalized := strings.ToLower(strings.TrimSpace(message))
	normalized = strings.Trim(normalized, " \t\r\n.,!?;:`'\"*()")
	for _, choice := range choices {
		if normalized == strings.ToLower(strings.TrimSpace(choice)) {
			return true
		}
	}
	return false
}

func messageContainsAll(message string, needles []string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	for _, needle := range needles {
		if !strings.Contains(lower, strings.ToLower(needle)) {
			return false
		}
	}
	return true
}

func toolCallSucceeded(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var res struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false
	}
	return res.Success
}

func newChatEvalCluster(t *testing.T, namespaces ...string) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1alpha1 scheme: %v", err)
	}

	objs := make([]runtime.Object, 0, 8*len(namespaces))
	for _, ns := range namespaces {
		objs = append(objs,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, UID: types.UID("uid-" + ns)}},
			&corev1alpha1.Provider{
				ObjectMeta: metav1.ObjectMeta{Name: "eval-vekil", Namespace: ns},
				Spec: corev1alpha1.ProviderSpec{
					Type:         corev1alpha1.ProviderTypeOpenAI,
					BaseURL:      evalCfg.BaseURL,
					DefaultModel: evalCfg.Model,
					SecretRef:    &corev1alpha1.ProviderSecretRef{Name: "eval-vekil-secret", Key: "api-key"},
				},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "eval-vekil-secret", Namespace: ns},
				Data:       map[string][]byte{"api-key": []byte(evalCfg.APIKey)},
			},
			&corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "coder", Namespace: ns},
				Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex}},
			},
			&corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: ns},
				Spec:       corev1alpha1.AgentSpec{ProviderRef: &corev1alpha1.ProviderReference{Name: "eval-vekil"}},
			},
		)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
}

func newInMemoryStorageClient(t *testing.T) (*storageclient.Client, func()) {
	t.Helper()
	db, err := sqlite.NewDB(":memory:")
	if err != nil {
		t.Fatalf("sqlite.NewDB: %v", err)
	}
	closeOnce := func() { _ = db.Close() }
	backend := sqlite.NewStore(db, ":memory:")
	sc, err := storageclient.New(storageclient.Options{
		State:     backend,
		Artifacts: backend,
		Embedded:  backend,
		Fences:    &storageclienttest.FollowDataset{Dataset: backend},
	})
	if err != nil {
		closeOnce()
		t.Fatalf("storageclient.New: %v", err)
	}
	return sc, closeOnce
}

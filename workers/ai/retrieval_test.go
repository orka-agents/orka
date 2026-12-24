package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/llm/anthropic/anthropictest"
	"github.com/orka-agents/orka/internal/retrieval"
	"github.com/orka-agents/orka/internal/worker"
	"github.com/orka-agents/orka/workers/common"
)

const (
	retrievalToolName = "reference-read"
	retrievalQuery    = "throttle limit"
	retrievalLimit    = "Throttle limit is 17 requests"
	retrievalContact  = "Escalation contact is ORBIT-58"
	retrievalUnknown  = "insufficient evidence"
)

func newRetrievalModel(t *testing.T, stale string, advertised []string, finals chan<- map[string]string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools []struct {
				Name        string
				Description string
				InputSchema map[string]json.RawMessage `json:"input_schema"`
			}
			Messages []struct {
				Content []struct {
					Type      string
					ToolUseID string `json:"tool_use_id"`
					Content   []struct{ Text string }
				}
			}
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			http.Error(w, "invalid model request", http.StatusBadRequest)
			return
		}
		names := make([]string, 0, len(request.Tools))
		for _, tool := range request.Tools {
			names = append(names, tool.Name)
			assert.Contains(t, tool.Description, "Never combine")
			for _, key := range []string{"oneOf", "anyOf", "allOf"} {
				assert.NotContains(t, tool.InputSchema, key)
			}
			var properties map[string]json.RawMessage
			assert.NoError(t, json.Unmarshal(tool.InputSchema["properties"], &properties))
			assert.Len(t, properties, 3)
			for _, key := range []string{"query", "source", "revision"} {
				assert.Contains(t, properties, key)
			}
		}
		assert.ElementsMatch(t, advertised, names)
		results := map[string]string{}
		for _, message := range request.Messages {
			for _, block := range message.Content {
				if block.Type == "tool_result" {
					for _, part := range block.Content {
						results[block.ToolUseID] += part.Text
					}
				}
			}
		}
		source := regexp.MustCompile(`docs/[a-z]+\.md`).FindString(results["query"])
		revision := regexp.MustCompile(`\b[0-9a-f]{40}\b`).FindString(results["query"])
		steps := []struct {
			id    string
			input map[string]string
		}{
			{"query", map[string]string{"query": retrievalQuery}},
			{"stale", map[string]string{"source": source, "revision": stale}},
			{"exact", map[string]string{"source": source, "revision": revision}},
		}
		reason, content := "end_turn", map[string]any{"type": "text", "text": retrievalUnknown}
		if len(results) < len(steps) {
			step := steps[len(results)]
			reason = "tool_use"
			content = map[string]any{"type": "tool_use", "id": step.id, "name": retrievalToolName, "input": step.input}
		} else {
			limit := regexp.MustCompile(`Throttle limit is \d+ requests`).FindString(results["query"])
			contact := regexp.MustCompile(`Escalation contact is ORBIT-\d+`).FindString(results["exact"])
			if limit != "" && contact != "" {
				content["text"] = limit + "; " + contact
			}
			finals <- results
		}
		message, err := json.Marshal(map[string]any{
			"id": "retrieval-fixture", "type": "message", "role": "assistant", "model": "retrieval-model",
			"content": []any{content}, "stop_reason": reason,
			"usage": map[string]int{"input_tokens": 1, "output_tokens": 1},
		})
		assert.NoError(t, err)
		assert.NoError(t, anthropictest.WriteMessage(w, string(message)))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestAdaptiveRetrievalAgentLoop(t *testing.T) {
	revision, stale := strings.Repeat("a1", 20), strings.Repeat("b2", 20)
	filler := strings.Repeat("Routine maintenance notes cover ordinary operations.\n", 100)
	handler, err := retrieval.NewHandler(revision, []retrieval.Document{
		{Path: "docs/billing.md", Text: "# Billing\nReviews happen monthly.\n"},
		{Path: "docs/quasar.md", Text: "# Quasar\n" + retrievalLimit + ".\n\n" + filler + "\n" + retrievalContact + ".\n"},
	})
	require.NoError(t, err)
	for name, enabled := range map[string][]string{"enabled": {retrievalToolName}, "off": nil} {
		t.Run(name, func(t *testing.T) {
			reads := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, readErr := io.ReadAll(r.Body)
				assert.NoError(t, readErr)
				reads <- r.Method + " " + r.URL.Path + " " + string(body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			data, err := os.ReadFile("../../examples/adaptive-retrieval/tool.yaml")
			require.NoError(t, err)
			tool := &corev1alpha1.Tool{}
			require.NoError(t, yaml.UnmarshalStrict(data, tool))
			require.Equal(t, retrievalToolName, tool.Name)
			require.NotNil(t, tool.Spec.HTTP)
			endpoint, err := url.Parse(tool.Spec.HTTP.URL)
			require.NoError(t, err)
			tool.Spec.HTTP.URL = server.URL + endpoint.Path
			finals := make(chan map[string]string, 4)
			provider, err := llm.NewProvider("anthropic", llm.ProviderConfig{
				APIKey: "placeholder", BaseURL: newRetrievalModel(t, stale, enabled, finals),
			})
			require.NoError(t, err)
			customTools := map[string]*corev1alpha1.Tool{retrievalToolName: tool}
			answer, err := executeAgentLoopWithEvents(t.Context(), llm.NewRetryProvider(provider),
				[]llm.Message{{Role: roleUser, Content: "State the throttle limit and escalation contact."}},
				"", "retrieval-model", modelSettings{maxTokens: 128}, buildLLMTools(enabled, customTools), customTools,
				worker.NewToolExecutorForNamespace("default", nil, server.Client()), common.NoopEventRecorder{})
			require.NoError(t, err)
			require.Len(t, finals, 1)
			results := <-finals
			if len(enabled) == 0 {
				assert.Equal(t, retrievalUnknown, answer)
				assert.Empty(t, reads)
				for _, id := range []string{"query", "stale", "exact"} {
					assert.Contains(t, results[id], "was not enabled")
				}
				return
			}
			assert.Equal(t, retrievalLimit+"; "+retrievalContact, answer)
			assert.NotContains(t, results["query"], retrievalContact)
			assert.NotContains(t, results["stale"], retrievalContact)
			require.Len(t, reads, 3)
			assert.Equal(t, `POST /read {"query":"`+retrievalQuery+`"}`, <-reads)
			assert.Equal(t, `POST /read {"revision":"`+stale+`","source":"docs/quasar.md"}`, <-reads)
			assert.Equal(t, `POST /read {"revision":"`+revision+`","source":"docs/quasar.md"}`, <-reads)
		})
	}
}

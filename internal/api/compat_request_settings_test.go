package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/llm/anthropic/anthropictest"
)

const settingsChatCompletionsPath = "/openai/v1/chat/completions"

func upstreamBodyFor(t *testing.T, path, body, orkaTools string) (int, string, map[string]any) {
	t.Helper()
	bodies := make(chan map[string]any, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		bodies <- request
		_ = anthropictest.WriteMessage(w, fmt.Sprintf(`{"id":"fixture","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"%s\nOK"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`, goalStateSentinel))
	}))
	defer upstream.Close()

	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: defaultNamespace},
		Spec: corev1alpha1.ProviderSpec{
			Type: corev1alpha1.ProviderTypeAnthropic, DefaultModel: "test-model", BaseURL: upstream.URL,
			SecretRef: &corev1alpha1.ProviderSecretRef{Name: "fixture", Key: "key"},
		},
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fixture", Namespace: defaultNamespace}, Data: map[string][]byte{"key": []byte("local-fixture-only")}}
	openaiHandler, app := setupTestOpenAIHandler(provider, secret)
	anthropicHandler, _ := setupTestAnthropicHandler(provider, secret)
	chatClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithRuntimeObjects(provider, secret).Build()
	chatHandler := newTestChatHandler(t, chatClient, newTestSessionStore(t), newTestResultStore(t), DefaultChatConfig())
	app.Post(settingsChatCompletionsPath, openaiHandler.HandleChatCompletions)
	app.Post("/anthropic/v1/messages", anthropicHandler.HandleMessages)
	app.Post("/api/v1/chat", chatHandler.HandleChat)

	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Orka-Tools", orkaTools)
	response, err := app.Test(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	select {
	case got := <-bodies:
		return response.StatusCode, string(data), got
	default:
		return response.StatusCode, string(data), nil
	}
}

func TestRequestSettingsReachTheProvider(t *testing.T) {
	t.Parallel()
	for _, route := range []struct{ name, path, body, stop string }{
		{"chat completions", settingsChatCompletionsPath, `{"model":"test-model","messages":[{"role":"user","content":"hello"}]%s}`, `,"stop":["END","STOP"]`},
		{"messages", "/anthropic/v1/messages", `{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}]%s}`, `,"stop_sequences":["END","STOP"]`},
		{"chat", "/api/v1/chat", `{"message":"hello"%s}`, ""},
	} {
		for _, stream := range []string{"", `,"stream":true`} {
			for _, orkaTools := range []string{"enabled", "disabled"} {
				if route.name == "chat" && (stream != "" || orkaTools == "disabled") {
					continue
				}
				t.Run(fmt.Sprintf("%s/stream=%t/tools=%s", route.name, stream != "", orkaTools), func(t *testing.T) {
					t.Parallel()
					status, data, body := upstreamBodyFor(t, route.path, fmt.Sprintf(route.body, stream), orkaTools)
					require.Equal(t, http.StatusOK, status, data)
					require.NotContains(t, body, "temperature")
					require.NotContains(t, body, "stop_sequences")

					status, data, body = upstreamBodyFor(t, route.path, fmt.Sprintf(route.body, stream+`,"temperature":0`+route.stop), orkaTools)
					require.Equal(t, http.StatusOK, status, data)
					require.Contains(t, body, "temperature")
					require.Zero(t, body["temperature"])
					if route.stop != "" {
						require.Equal(t, []any{"END", "STOP"}, body["stop_sequences"])
					}
				})
			}
		}
	}
}

func TestChatCompletionsKeepsEverySystemAndDeveloperMessage(t *testing.T) {
	t.Parallel()
	status, data, body := upstreamBodyFor(t, settingsChatCompletionsPath, `{"model":"test-model","messages":[
		{"role":"system","content":"first rule"},
		{"role":"developer","content":"second rule"},
		{"role":"user","content":"hello"},
		{"role":"system","content":[{"type":"text","text":"third rule"}]},
		{"role":"system","content":""}
	]}`, "disabled")
	require.Equal(t, http.StatusOK, status, data)
	system, err := json.Marshal(body["system"])
	require.NoError(t, err)
	require.JSONEq(t, `[{"type":"text","text":"first rule\n\nsecond rule\n\nthird rule","cache_control":{"type":"ephemeral"}}]`, string(system))
	require.Len(t, body["messages"], 1)
}

func TestChatCompletionsMessageRoles(t *testing.T) {
	t.Parallel()
	for role, wantStatus := range map[string]int{
		"system": http.StatusOK, "developer": http.StatusOK, "user": http.StatusOK, "assistant": http.StatusOK,
		"tool": http.StatusOK, "function": http.StatusOK, "critic": http.StatusBadRequest, "": http.StatusBadRequest,
	} {
		t.Run("role="+role, func(t *testing.T) {
			t.Parallel()
			status, data, body := upstreamBodyFor(t, settingsChatCompletionsPath,
				fmt.Sprintf(`{"model":"test-model","messages":[{"role":"user","content":"hello"},{"role":%q,"content":"text"}]}`, role), "disabled")
			require.Equal(t, wantStatus, status, data)
			if wantStatus == http.StatusOK {
				return
			}
			require.Nil(t, body)
			var got OAIError
			require.NoError(t, json.Unmarshal([]byte(data), &got))
			require.Equal(t, OAIErrorTypeInvalidRequest, got.Error.Type)
			require.Equal(t, "messages[1].role", *got.Error.Param)
		})
	}
}

func TestChatCompletionsStopForms(t *testing.T) {
	t.Parallel()
	for stop, want := range map[string]any{`"END"`: []any{"END"}, `["END",""]`: []any{"END"}, `""`: nil, `[]`: nil, `null`: nil} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			status, data, body := upstreamBodyFor(t, settingsChatCompletionsPath,
				fmt.Sprintf(`{"model":"test-model","messages":[{"role":"user","content":"hello"}],"stop":%s}`, stop), "disabled")
			require.Equal(t, http.StatusOK, status, data)
			require.Equal(t, want, body["stop_sequences"])
		})
	}
}

func TestChatCompletionsSendsToolInputToAnthropic(t *testing.T) {
	t.Parallel()
	for arguments, want := range map[string]map[string]any{
		`{"path":"a"}`: {"path": "a"}, ``: {}, `null`: {}, `[]`: {}, `{"path":`: {},
	} {
		t.Run("arguments="+arguments, func(t *testing.T) {
			t.Parallel()
			quoted, err := json.Marshal(arguments)
			require.NoError(t, err)
			status, data, body := upstreamBodyFor(t, settingsChatCompletionsPath, fmt.Sprintf(`{"model":"test-model","messages":[
				{"role":"user","content":"hello"},
				{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":%s}}]},
				{"role":"tool","tool_call_id":"call-1","content":"found"}
			]}`, quoted), "disabled")
			require.Equal(t, http.StatusOK, status, data)
			block := body["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)
			require.Contains(t, block, "input")
			require.Equal(t, want, block["input"])
		})
	}
}

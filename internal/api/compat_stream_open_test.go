package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type compatStreamRoute struct {
	name, path, body, terminal string
}

var compatStreamRoutes = []compatStreamRoute{
	{"chat completions", "/openai/v1/chat/completions", `{"model":"fixture/test-model","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`, "data: [DONE]"},
	{"responses", responsesPath, `{"model":"fixture/test-model","stream":true,"store":false,"max_output_tokens":32,"input":"hello"}`, "event: response.completed"},
	{"messages", "/anthropic/v1/messages", `{"model":"fixture/test-model","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`, "event: message_stop"},
}

type compatStreamUpstream struct {
	minOutputTokens float64
	delay           time.Duration
	responsesStatus int
	requests        atomic.Int32
	firstSeen       chan struct{}
	buffered        atomic.Bool
}

func (u *compatStreamUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.requests.Add(1)
	var request map[string]any
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, "invalid fixture request", http.StatusBadRequest)
		return
	}
	time.Sleep(u.delay)
	responsesAPI := strings.HasSuffix(r.URL.Path, "/responses")
	if responsesAPI && u.responsesStatus != 0 {
		w.WriteHeader(u.responsesStatus)
		return
	}
	if limit, ok := request["max_output_tokens"].(float64); ok && limit < u.minOutputTokens {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"max_output_tokens is below the minimum of %v","type":"invalid_request_error"}}`, u.minOutputTokens)
		return
	}
	if request["stream"] != true {
		upstreamResponse(w, "first second")
		return
	}
	first := `{"type":"response.output_text.delta","item_id":"upstream-message","output_index":0,"content_index":0,"delta":"first"}`
	completed, _ := json.Marshal(map[string]any{"type": "response.completed", "response": responsesFixtureResponse("first second")})
	rest := []string{`{"type":"response.output_text.delta","item_id":"upstream-message","output_index":0,"content_index":0,"delta":" second"}`, string(completed)}
	if !responsesAPI {
		first = `{"id":"chat","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"content":"first"}}]}`
		rest = []string{
			`{"id":"chat","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{"content":" second"},"finish_reason":"stop"}]}`,
			`{"id":"chat","object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
			`[DONE]`,
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: %s\n\n", first)
	w.(http.Flusher).Flush()
	select {
	case <-u.firstSeen:
	case <-r.Context().Done():
		return
	case <-time.After(10 * time.Second):
		u.buffered.Store(true)
		panic(http.ErrAbortHandler)
	}
	for _, event := range rest {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

type compatStreamResult struct {
	body         string
	requests     int32
	incremental  bool
	firstContent time.Duration
	usage        []store.UsageObservation
}

func runCompatStream(t *testing.T, route compatStreamRoute, upstream *compatStreamUpstream) compatStreamResult {
	t.Helper()
	upstream.firstSeen = make(chan struct{})
	model := httptest.NewServer(upstream)
	t.Cleanup(model.Close)
	provider := &corev1alpha1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "fixture", Namespace: defaultNamespace}, Spec: corev1alpha1.ProviderSpec{
		Type: corev1alpha1.ProviderTypeOpenAI, DefaultModel: "test-model", BaseURL: model.URL + "/v1", SecretRef: &corev1alpha1.ProviderSecretRef{Name: "fixture", Key: "key"},
	}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fixture", Namespace: defaultNamespace}, Data: map[string][]byte{"key": []byte("local-fixture-only")}}
	backend := newInternalExecutionEventStore(t)
	reader := testInternalExecutionEventClient(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultNamespace, UID: "usage-namespace"}})
	openaiHandler, app := setupTestOpenAIHandler(provider, secret)
	openaiHandler.resultStore, openaiHandler.apiReader = backend, reader
	anthropicHandler, _ := setupTestAnthropicHandler(provider, secret)
	anthropicHandler.resultStore, anthropicHandler.apiReader = backend, reader
	app.Post("/openai/v1/chat/completions", openaiHandler.HandleChatCompletions)
	app.Post(responsesPath, openaiHandler.HandleResponses)
	app.Post("/anthropic/v1/messages", anthropicHandler.HandleMessages)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, serveCompatTestApp(t, app)+route.path, strings.NewReader(route.body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Orka-Tools", "disabled")
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	start := time.Now()
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)

	var result compatStreamResult
	var body strings.Builder
	lines := bufio.NewReader(response.Body)
	for {
		line, readErr := lines.ReadString('\n')
		body.WriteString(line)
		if result.firstContent == 0 && strings.Contains(line, "first") {
			result.firstContent = time.Since(start)
			close(upstream.firstSeen)
		}
		if readErr != nil {
			require.ErrorIs(t, readErr, io.EOF)
			break
		}
	}
	result.body, result.requests = body.String(), upstream.requests.Load()
	result.incremental = result.firstContent != 0 && !upstream.buffered.Load()
	data, err := backend.LoadUsage(t.Context(), store.UsageFilter{Namespaces: []string{defaultNamespace}})
	require.NoError(t, err)
	for _, observation := range data.Observations {
		if observation.Status != store.UsageStatusStarted {
			result.usage = append(result.usage, observation)
		}
	}
	return result
}

func TestCompatStreamOpensUpstreamOnce(t *testing.T) {
	t.Parallel()
	for _, route := range compatStreamRoutes {
		t.Run(route.name, func(t *testing.T) {
			t.Parallel()
			result := runCompatStream(t, route, &compatStreamUpstream{minOutputTokens: 16})
			require.EqualValues(t, 1, result.requests, result.body)
			require.True(t, result.incremental, "the first upstream chunk must reach the client before the upstream finishes: %s", result.body)
			require.Contains(t, result.body, " second")
			require.Contains(t, result.body, route.terminal)
			require.Len(t, result.usage, 1)
			require.True(t, result.usage[0].Complete)
			require.EqualValues(t, 7, *result.usage[0].InputTokens)
			require.EqualValues(t, 3, *result.usage[0].OutputTokens)
		})
	}
}

func TestCompatStreamFallsBackToChatCompletions(t *testing.T) {
	t.Parallel()
	for _, route := range compatStreamRoutes {
		for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusForbidden} {
			t.Run(fmt.Sprintf("%s/%d", route.name, status), func(t *testing.T) {
				t.Parallel()
				result := runCompatStream(t, route, &compatStreamUpstream{minOutputTokens: 16, responsesStatus: status})
				require.EqualValues(t, 2, result.requests, result.body)
				require.True(t, result.incremental, result.body)
				require.Contains(t, result.body, route.terminal)
				calls, completed := map[string]bool{}, map[string]bool{}
				for _, observation := range result.usage {
					calls[observation.CounterID] = true
					if observation.Complete {
						completed[observation.CounterID] = true
					}
				}
				require.Len(t, calls, 2)
				require.Len(t, completed, 1)
			})
		}
	}
}

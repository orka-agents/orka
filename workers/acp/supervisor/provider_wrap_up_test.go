package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

type wrapUpUpstream struct {
	mu       sync.Mutex
	bodies   []string
	failures map[int]int
}

func (u *wrapUpUpstream) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.bodies = append(u.bodies, string(body))
	status := u.failures[len(u.bodies)]
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"upstream failed"}}`)
		return
	}
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func (u *wrapUpUpstream) snapshot() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

func runWrapUpPrompt(t *testing.T, upstream *wrapUpUpstream, maxTurns, percent int32, requests int) (*providerProxySession, []int) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(server.Close)
	proxy := newTestProviderProxy(t, ProviderProxyConfig{UpstreamBaseURL: server.URL, UpstreamBearerToken: "test-auth-token"})
	session, binding, err := proxy.newSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.close)
	now := time.Now().UTC()
	if err := session.activateWithTurnBudget(testPromptOneID, maxTurns, percent, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	statuses := make([]int, 0, requests)
	for range requests {
		response := doProviderProxyRequest(
			t, http.MethodPost, binding.BaseURL+providerResponsesPath, binding.Credential,
			[]byte(`{"model":"test-model","input":[{"role":"user","content":"fix the bug"}]}`), nil,
		)
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		statuses = append(statuses, response.StatusCode)
	}
	return session, statuses
}

func wrapUpNoticeIndexes(bodies []string) []int {
	var indexes []int
	for i, body := range bodies {
		if strings.Contains(body, "Orka runtime notice") {
			indexes = append(indexes, i+1)
		}
	}
	return indexes
}

func TestProviderProxyInjectsWrapUpOnceAtThreshold(t *testing.T) {
	upstream := &wrapUpUpstream{}
	session, statuses := runWrapUpPrompt(t, upstream, 4, 50, 5)
	bodies := upstream.snapshot()
	if len(bodies) != 4 {
		t.Fatalf("upstream requests = %d, want 4", len(bodies))
	}
	if got := wrapUpNoticeIndexes(bodies); len(got) != 1 || got[0] != 3 {
		t.Fatalf("wrap-up notice on requests %v, want [3]", got)
	}
	if !strings.Contains(bodies[2], "has used 2 of its 4 model requests") {
		t.Fatalf("wrap-up notice body = %s", bodies[2])
	}
	var payload struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(bodies[2]), &payload); err != nil || len(payload.Input) != 2 {
		t.Fatalf("wrapped input = %s (%v)", bodies[2], err)
	}
	if statuses[4] != http.StatusBadRequest {
		t.Fatalf("request past the limit status = %d, want %d", statuses[4], http.StatusBadRequest)
	}
	if got := session.turnBudget(testPromptOneID); got == nil || *got != (harnessv2.TurnBudget{Used: 4, Limit: 4}) {
		t.Fatalf("turn budget = %+v, want 4 of 4", got)
	}
}

func TestProviderProxySendsNoWrapUpWhenUnset(t *testing.T) {
	upstream := &wrapUpUpstream{}
	session, _ := runWrapUpPrompt(t, upstream, 4, 0, 3)
	if got := wrapUpNoticeIndexes(upstream.snapshot()); len(got) != 0 {
		t.Fatalf("wrap-up notice on requests %v, want none", got)
	}
	if got := session.turnBudget(testPromptOneID); got == nil || *got != (harnessv2.TurnBudget{Used: 3, Limit: 4}) {
		t.Fatalf("turn budget = %+v, want 3 of 4", got)
	}
	if got := session.turnBudget("another-prompt"); got != nil {
		t.Fatalf("turn budget for another prompt = %+v, want nil", got)
	}
}

func TestProviderProxyRetriesWrapUpAfterFailedDelivery(t *testing.T) {
	upstream := &wrapUpUpstream{failures: map[int]int{4: http.StatusInternalServerError}}
	_, _ = runWrapUpPrompt(t, upstream, 10, 30, 6)
	if got := wrapUpNoticeIndexes(upstream.snapshot()); len(got) != 2 || got[0] != 4 || got[1] != 5 {
		t.Fatalf("wrap-up notice on requests %v, want [4 5]", got)
	}
}

func TestProviderProxyRetriesWrapUpAfterAbandonedRequest(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		index := len(bodies)
		mu.Unlock()
		if index == 2 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(server.Close)
	proxy := newTestProviderProxy(t, ProviderProxyConfig{UpstreamBaseURL: server.URL, UpstreamBearerToken: "test-auth-token"})
	session, binding, err := proxy.newSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.close)
	now := time.Now().UTC()
	if err := session.activateWithTurnBudget(testPromptOneID, 10, 10, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	send := func(timeout time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		request, err := http.NewRequestWithContext(
			ctx, http.MethodPost, binding.BaseURL+providerResponsesPath,
			bytes.NewReader([]byte(`{"model":"test-model","input":[{"role":"user","content":"fix the bug"}]}`)),
		)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(providerAuthorizationHeader, "Bearer "+binding.Credential)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	send(5 * time.Second)
	send(200 * time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for {
		session.mu.Lock()
		released := session.inflightInference == 0
		session.mu.Unlock()
		if released || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	send(5 * time.Second)
	send(5 * time.Second)
	mu.Lock()
	snapshot := append([]string(nil), bodies...)
	mu.Unlock()
	if got := wrapUpNoticeIndexes(snapshot); len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Fatalf("wrap-up notice on requests %v, want [2 3]", got)
	}
}

func TestInjectProviderWrapUpFormats(t *testing.T) {
	notice := providerWrapUpNotice(6, 8)
	for _, test := range []struct {
		name     string
		provider string
		path     string
		body     string
		want     string
		skip     bool
	}{
		{
			name: "responses", provider: providerKindCodex, path: providerResponsesPath,
			body: "{\"model\":\"m\",\n  \"input\": [ {\"role\":\"user\",\"content\":\"a<b\"} ] ,\"stream\":true}",
			want: "{\"model\":\"m\",\n  \"input\": [ {\"role\":\"user\",\"content\":\"a<b\"} ," +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + notice + `"}]}` + "] ,\"stream\":true}",
		},
		{
			name: "responses string input", provider: providerKindCodex, path: providerResponsesPath,
			body: `{"model":"m","input":"hello"}`, skip: true,
		},
		{
			name: "chat completions", provider: providerKindOpencode, path: providerOpenAIChatCompletionsV1Path,
			body: `{"messages":[{"role":"system","content":"s"},{"role":"tool","content":"x"}],"model":"m"}`,
			want: `{"messages":[{"role":"system","content":"s"},{"role":"tool","content":"x"},{"role":"user","content":"` + notice + `"}],"model":"m"}`,
		},
		{
			name: "anthropic array content", provider: providerKindClaude, path: "/v1/messages",
			body: `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
			want: `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"},{"type":"text","text":"` + notice + `"}]}]}`,
		},
		{
			name: "anthropic string content", provider: providerKindClaude, path: "/v1/messages",
			body: `{"model":"m","messages":[{"role":"user","content":"go"}]}`,
			want: `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"go"},{"type":"text","text":"` + notice + `"}]}]}`,
		},
		{
			name: "anthropic assistant last", provider: providerKindClaude, path: "/v1/messages",
			body: `{"model":"m","messages":[{"role":"user","content":"go"},{"role":"assistant","content":"ok"}]}`, skip: true,
		},
		{
			name: "compaction", provider: providerKindCodex, path: "/responses/compact",
			body: `{"model":"m","input":[{"role":"user","content":"x"}]}`, skip: true,
		},
		{
			name: "empty messages", provider: providerKindOpencode, path: providerOpenAIChatCompletionsPath,
			body: `{"model":"m","messages":[]}`, skip: true,
		},
		{
			name: "trailing data", provider: providerKindOpencode, path: providerOpenAIChatCompletionsPath,
			body: `{"model":"m","messages":[{"role":"user","content":"x"}]} {}`, skip: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := injectProviderWrapUp(test.provider, test.path, []byte(test.body), 6, 8)
			if test.skip {
				if ok {
					t.Fatalf("injected into %s", got)
				}
				return
			}
			if !ok {
				t.Fatal("wrap-up was not injected")
			}
			if string(got) != test.want {
				t.Fatalf("body =\n%s\nwant\n%s", got, test.want)
			}
			if !json.Valid(got) {
				t.Fatalf("body is not valid JSON: %s", got)
			}
		})
	}
}

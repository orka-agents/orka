package supervisor

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/providerproxy"
)

const multiRequestUsageMode = "multi-request-usage"

func completedUsageStream(input, cached, output int) string {
	return fmt.Sprintf("event: response.completed\n"+`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d},"output_tokens":%d,"total_tokens":%d}}}`+"\n\n", input, cached, output, input+output)
}

func TestSupervisorAccountsForProviderRequests(t *testing.T) {
	noCounts := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	for _, tc := range []struct {
		name                  string
		streams               [3]string
		input, output, cached uint64
		complete, provider    bool
	}{
		{"all", [3]string{completedUsageStream(1500, 1024, 125), completedUsageStream(1960, 1450, 155), completedUsageStream(2100, 1800, 83)}, 5560, 363, 4274, true, true},
		{"gap", [3]string{completedUsageStream(1500, 1024, 125), noCounts, completedUsageStream(2100, 1800, 83)}, 3600, 208, 2824, false, true},
		{"no coverage", [3]string{noCounts, noCounts, noCounts}, 120, 30, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				i := calls.Add(1) - 1
				if int(i) >= len(tc.streams) {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.streams[i])
			}))
			defer upstream.Close()
			server, cfg, profile := newTestServerWithUpstream(t, multiRequestUsageMode, upstream.URL, testUpstreamToken)
			endpoint := httptest.NewServer(server.Handler())
			defer endpoint.Close()
			client, err := harnessv2.NewClient(endpoint.URL, harnessv2.WithControllerBearerToken(cfg.ControllerBearerToken), harnessv2.WithOperationCapabilitySecret(cfg.CapabilitySecret))
			if err != nil {
				t.Fatal(err)
			}
			create := testCreateSessionRequest(t, cfg, profile)
			if _, err := client.CreateRuntimeSession(t.Context(), create); err != nil {
				t.Fatal(err)
			}
			request := testStartPromptRequest(t, cfg, create.Metadata.Fence)
			summary, err := client.StreamPrompt(t.Context(), create.RuntimeSessionID, request, func(harnessv2.Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if !summary.Accepted || summary.Terminal == nil || summary.Terminal.Completed == nil || calls.Load() != 3 {
				t.Fatalf("expected three requests and successful completion, calls=%d", calls.Load())
			}
			u := summary.Terminal.Completed.Result.Usage
			cacheOK := u.CachedInputTokens == nil && !tc.provider || u.CachedInputTokens != nil && *u.CachedInputTokens == tc.cached
			if !u.Reported || u.ProviderReported != tc.provider || u.Complete != tc.complete || u.InputTokens != tc.input || u.OutputTokens != tc.output || !cacheOK {
				t.Fatalf("unexpected provider usage: %+v", u)
			}
		})
	}
}

func TestProviderUsageQualifiedRetryCountsOnce(t *testing.T) {
	var sends atomic.Int32
	want := completedUsageStream(1500, 1024, 125)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sends.Add(1) == 1 {
			http.Error(scriptedQualificationWriter{w, r.Header.Get(testRouteHeader)}, "scripted rejection", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, want)
	}))
	defer upstream.Close()
	cfg := ProviderProxyConfig{ProviderKind: providerKindCodex, Model: "test-model", UpstreamBearerToken: testUpstreamToken}
	qualifyScriptedProxy(&cfg)
	proxy, session, binding := activeTestProviderProxySession(t, cfg)
	defer session.close()
	dialTestUpstream(t, proxy, cfg.UpstreamBaseURL, upstream.URL)
	resp := doProviderProxyRequest(t, http.MethodPost, binding.BaseURL+"/responses", binding.Credential, []byte(`{"model":"test-model","stream":true}`), nil)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != want || sends.Load() != 2 {
		t.Fatalf("qualified retry: status=%d sends=%d err=%v", resp.StatusCode, sends.Load(), err)
	}
	if err := session.waitInference(t.Context()); err != nil {
		t.Fatal(err)
	}
	usage := session.promptUsage(testPromptOneID, nil)
	if usage == nil || usage.Incomplete || !usage.ProviderReported || *usage.InputTokens != 1500 || *usage.OutputTokens != 125 {
		t.Fatalf("retry accounted incorrectly: %+v", usage)
	}
}

func TestProviderUsageIsBoundedToAttempt(t *testing.T) {
	now := time.Now()
	s := &providerProxySession{proxy: &providerProxy{providerKind: providerKindCodex}}
	if err := s.activateWithMaxTurns("first", 4, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	defer s.deactivate("second")
	s.mu.Lock()
	s.inferenceRequests = 3
	s.issuedInference = 4
	s.mu.Unlock()
	s.recordInferenceUsage("old", 1, providerproxy.ResponsesUsage{InputTokens: 999})
	s.recordInferenceUsage("first", 5, providerproxy.ResponsesUsage{InputTokens: 999})
	s.recordInferenceUsage("first", 0, providerproxy.ResponsesUsage{InputTokens: 999})
	var wg sync.WaitGroup
	for _, seq := range []uint64{4, 2, 1, 4, 1, 2} {
		wg.Go(func() {
			usage := providerproxy.ResponsesUsage{InputTokens: int64(seq), OutputTokens: 1, Incomplete: seq == 1, CachedInputTokens: new(int64(0))}
			if seq == 2 {
				usage.CachedInputTokens = nil
			}
			s.recordInferenceUsage("first", seq, usage)
		})
	}
	wg.Wait()
	got := s.promptUsage("first", nil)
	if got == nil || !got.Incomplete || *got.InputTokens != 7 || *got.OutputTokens != 3 || got.CachedReadTokens != nil {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	legacy := (&promptState{}).terminalUsageUpdate(got)
	data, err := json.Marshal(legacy)
	if err != nil || strings.Contains(string(data), "providerReported") || legacy.Complete || legacy.InputTokens != 7 {
		t.Fatalf("legacy usage: %s, err=%v", data, err)
	}
	s.deactivate("first")
	if err := s.activateWithMaxTurns("second", 2, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	s.recordInferenceUsage("first", 1, providerproxy.ResponsesUsage{InputTokens: 999})
	if got := s.promptUsage("second", nil); got != nil {
		t.Fatal("carried counts across prompts")
	}
}

func TestProviderUsageFallback(t *testing.T) {
	fallback := &acp.PromptUsage{InputTokens: new(int64(10)), OutputTokens: new(int64(2))}
	s := &providerProxySession{proxy: &providerProxy{providerKind: providerKindCodex}, turnPromptID: "one", inferenceRequests: 1}
	if got := s.promptUsage("one", fallback); got != fallback {
		t.Fatal("single request usage changed")
	}
	s.inferenceRequests = 2
	if got := s.promptUsage("one", fallback); got == nil || !got.Incomplete || got.ProviderReported || fallback.Incomplete {
		t.Fatal("ambiguous agent totals marked complete or mutated")
	}
	s.proxy.providerKind = providerKindAgentKit
	if got := s.promptUsage("one", fallback); got != fallback {
		t.Fatal("non-Codex usage changed")
	}
}

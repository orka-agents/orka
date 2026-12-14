package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	streamCreated    = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	streamInProgress = "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	streamRateLimit  = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"tokens\",\"code\":\"rate_limit_exceeded\",\"message\":\"token rate limit exceeded\"}}\n\n"
	streamFailed     = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"token rate limit exceeded\"},\"output\":[]}}\n\n"
	streamDelta      = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
	streamCompleted  = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\"}}\n\n"
	streamRefusal    = streamCreated + streamInProgress + streamRateLimit + streamFailed
	streamSuccess    = streamCreated + streamInProgress + streamDelta + streamCompleted
)

func writeStream(w http.ResponseWriter, send int32, body string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Send", strconv.Itoa(int(send)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func assertRetryBudgetReleased(t *testing.T, h *retryHarness) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.proxy.upstreamRetry.budget.inUse() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		t.Fatalf("buffer budget in use after the request: %d", used)
	}
}

func TestUpstreamRetryReplaysPreOutputStreamRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusal   string
		hint      string
		wantDelay func(time.Duration) bool
	}{
		{"backoff", streamRefusal, "", func(d time.Duration) bool {
			return d >= upstreamRetryBaseDelay && d <= upstreamRetryBaseDelay*5/4
		}},
		{"hint", streamRefusal, "1500", func(d time.Duration) bool { return d == 1500*time.Millisecond }},
		{"response_failed_only", streamCreated + streamFailed, "", func(d time.Duration) bool { return d >= upstreamRetryBaseDelay }},
		{"first_event", streamRateLimit, "", func(d time.Duration) bool { return d >= upstreamRetryBaseDelay }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				if string(got) != retrySecretBody {
					t.Errorf("send %d body=%q", sends.Load()+1, got)
				}
				n := sends.Add(1)
				if n == 1 {
					if tc.hint != "" {
						w.Header().Set("Retry-After-Ms", tc.hint)
					}
					writeStream(w, n, tc.refusal)
					return
				}
				writeStream(w, n, streamSuccess)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			if response.Code != http.StatusOK || response.Body.String() != streamSuccess || sends.Load() != 2 {
				t.Fatalf("HTTP=%d body=%q sends=%d, want only the retried successful stream", response.Code, response.Body.String(), sends.Load())
			}
			if got := response.Header().Get("X-Send"); got != "2" {
				t.Fatalf("relayed headers from send %q, want the successful send", got)
			}
			if len(h.delays) != 1 || !tc.wantDelay(h.delays[0]) {
				t.Fatalf("delays=%v", h.delays)
			}
			want := fmt.Sprintf("provider upstream request retry: attempt=2 status=200 stream=rate_limited delay=%s", h.delays[0])
			if len(h.logs) != 1 || h.logs[0] != want {
				t.Fatalf("logs=%q, want %q", h.logs, want)
			}
			for _, line := range h.logs {
				if strings.Contains(line, "canary") || strings.Contains(line, "token rate limit") || strings.Contains(line, testSharedProviderToken) {
					t.Fatalf("retry log leaked request or provider content: %q", line)
				}
			}
			assertRetryBudgetReleased(t, h)
		})
	}
}

func TestUpstreamRetryRelaysExhaustedStreamRefusalUnchanged(t *testing.T) {
	limited := func(w http.ResponseWriter, n int32) {
		w.Header().Set("Retry-After-Ms", "10")
		w.Header().Set("X-Send", strconv.Itoa(int(n)))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"rate_limit_exceeded","send":%d}}`, n)
	}
	refuse := func(w http.ResponseWriter, n int32) { writeStream(w, n, streamRefusal) }
	for _, tc := range []struct {
		name       string
		sends      []func(http.ResponseWriter, int32)
		wantStatus int
		wantBody   string
		wantSend   string
		wantDelays int
	}{
		{"stream_refusals", []func(http.ResponseWriter, int32){refuse, refuse, refuse}, http.StatusOK, streamRefusal, "3", 2},
		{"http_then_stream", []func(http.ResponseWriter, int32){limited, refuse, refuse}, http.StatusOK, streamRefusal, "3", 2},
		{"stream_then_http", []func(http.ResponseWriter, int32){refuse, limited, limited}, http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","send":3}}`, "3", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n := sends.Add(1)
				tc.sends[min(int(n), len(tc.sends))-1](w, n)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			if sends.Load() != upstreamRetryMaxSends || response.Code != tc.wantStatus || response.Body.String() != tc.wantBody {
				t.Fatalf("sends=%d HTTP=%d body=%q, want the last response relayed unchanged", sends.Load(), response.Code, response.Body.String())
			}
			if response.Header().Get("X-Send") != tc.wantSend || len(h.delays) != tc.wantDelays {
				t.Fatalf("X-Send=%q delays=%v", response.Header().Get("X-Send"), h.delays)
			}
			assertRetryBudgetReleased(t, h)
		})
	}
}

func TestUpstreamRetryKeepsStreamRefusalWhenHintExceedsBudget(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		writeStream(w, sends.Add(1), streamRefusal)
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	response := h.serve(retrySecretBody)
	if sends.Load() != 1 || response.Code != http.StatusOK || response.Body.String() != streamRefusal || len(h.delays) != 0 {
		t.Fatalf("sends=%d HTTP=%d delays=%v body=%q, want the original stream relayed at once", sends.Load(), response.Code, h.delays, response.Body.String())
	}
	if response.Header().Get("Retry-After") != "60" {
		t.Fatal("lost the provider's retry hint")
	}
	assertRetryBudgetReleased(t, h)
}

func TestUpstreamRetryNeverResendsIneligibleStreams(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
	}{
		{"refusal_after_output", "text/event-stream", streamCreated + streamDelta + streamRateLimit},
		{"other_error", "text/event-stream", streamCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"rate limit\"}}\n\n"},
		{"message_only", "text/event-stream", streamCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"rate limit exceeded\"}}\n\n"},
		{"failed_with_output_tokens", "text/event-stream", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"},\"output\":[],\"usage\":{\"output_tokens\":4}}}\n\n"},
		{"unterminated_refusal", "text/event-stream", streamCreated + "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n"},
		{"success", "text/event-stream", streamSuccess},
		{"not_event_stream", "application/json", "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Retry-After-Ms", "1")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			if sends.Load() != 1 || response.Code != http.StatusOK || response.Body.String() != tc.body || len(h.delays) != 0 {
				t.Fatalf("sends=%d HTTP=%d delays=%v body=%q, want a single send relayed unchanged", sends.Load(), response.Code, h.delays, response.Body.String())
			}
			assertRetryBudgetReleased(t, h)
		})
	}
}

func TestUpstreamRetryDisabledNeverResendsStreamRefusal(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStream(w, sends.Add(1), streamRefusal)
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, upstream.URL, testSharedProviderToken)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(retrySecretBody))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if sends.Load() != 1 || response.Code != http.StatusOK || response.Body.String() != streamRefusal {
		t.Fatalf("sends=%d HTTP=%d body=%q", sends.Load(), response.Code, response.Body.String())
	}
}

func TestUpstreamRetryRelaysStreamWhenBufferBudgetRunsOut(t *testing.T) {
	for name, limit := range map[string]int64{
		"no_read_buffer": int64(len(retrySecretBody)) + 1024,
		"held_bytes":     int64(len(retrySecretBody)) + upstreamRetryStreamProbeChunk + 64,
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeStream(w, sends.Add(1), streamRefusal)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, limit)
			response := h.serve(retrySecretBody)
			if sends.Load() != 1 || response.Code != http.StatusOK || response.Body.String() != streamRefusal {
				t.Fatalf("sends=%d HTTP=%d body=%q, want the stream relayed unchanged without a retry", sends.Load(), response.Code, response.Body.String())
			}
			assertRetryBudgetReleased(t, h)
		})
	}
}

func TestUpstreamRetryHoldsLargePreludeEvents(t *testing.T) {
	instructions := strings.Repeat("Follow the repository instructions. ", 9000)
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"instructions\":\"" + instructions + "\",\"output\":[]}}\n\n"
	progress := "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"instructions\":\"" + instructions + "\",\"output\":[]}}\n\n"
	for _, tc := range []struct {
		name      string
		refusal   string
		wantSends int32
	}{
		{"refusal_after_large_prelude", created + progress + streamRateLimit, 2},
		{"prelude_over_hold_limit", created + progress + created + progress + streamRateLimit, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n := sends.Add(1)
				if n == 1 {
					writeStream(w, n, tc.refusal)
					return
				}
				writeStream(w, n, streamSuccess)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			want := streamSuccess
			if tc.wantSends == 1 {
				want = tc.refusal
			}
			if sends.Load() != tc.wantSends || response.Code != http.StatusOK || response.Body.String() != want {
				t.Fatalf("sends=%d HTTP=%d body length=%d, want %d sends and %d bytes", sends.Load(), response.Code, response.Body.Len(), tc.wantSends, len(want))
			}
			assertRetryBudgetReleased(t, h)
		})
	}
}

func TestUpstreamRetrySkipsQualifiedCodexStreamRefusal(t *testing.T) {
	var sends atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStream(w, sends.Add(1), streamRefusal)
	}))
	defer backend.Close()
	cfg := proxyConfig{UpstreamBaseURL: fixtureEgress, Codex429RetryBaseURL: fixtureEgress, Codex429RetryModel: fixtureModel, UpstreamRetry: true}
	proxy := newQualificationProxy(t, cfg, backend.Listener.Addr().String())
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixturePost))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	request.Header.Set(routeHeader, fixtureChallenge)
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if sends.Load() != 1 || response.Code != http.StatusOK || response.Body.String() != streamRefusal {
		t.Fatalf("sends=%d HTTP=%d, want the qualified Codex stream relayed once", sends.Load(), response.Code)
	}
}

func TestUpstreamRetryRelaysHeldPreludeWhenProbeTimesOut(t *testing.T) {
	release := make(chan struct{})
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStream(w, sends.Add(1), streamCreated)
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, streamDelta+streamCompleted)
	}))
	defer upstream.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	h := newRetryHarness(t, upstream.URL, 0)
	h.proxy.upstreamRetry.probeTimeout = 50 * time.Millisecond
	front := httptest.NewServer(h.proxy)
	defer front.Close()
	request, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/responses", strings.NewReader(retrySecretBody))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	response, err := front.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck
	prefix := make([]byte, len(streamCreated))
	if _, err := io.ReadFull(response.Body, prefix); err != nil || string(prefix) != streamCreated {
		t.Fatalf("held prelude=%q err=%v, want it relayed while the upstream is still quiet", prefix, err)
	}
	close(release)
	rest, err := io.ReadAll(response.Body)
	if err != nil || string(rest) != streamDelta+streamCompleted || sends.Load() != 1 {
		t.Fatalf("rest=%q err=%v sends=%d", rest, err, sends.Load())
	}
	assertRetryBudgetReleased(t, h)
}

func TestUpstreamRetryStreamProbeStopsWhenClientLeaves(t *testing.T) {
	upstreamDone := make(chan struct{})
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamDone)
		writeStream(w, sends.Add(1), streamCreated)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	front := httptest.NewServer(h.proxy)
	defer front.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/responses", strings.NewReader(retrySecretBody))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	if response, err := front.Client().Do(request); err == nil {
		_ = response.Body.Close()
		t.Fatalf("HTTP=%d, want the client to give up before the probe ended", response.StatusCode)
	}
	select {
	case <-upstreamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream stream stayed open after the client left")
	}
	if sends.Load() != 1 || len(h.delays) != 0 {
		t.Fatalf("sends=%d delays=%v, want no retry after the client left", sends.Load(), h.delays)
	}
	assertRetryBudgetReleased(t, h)
}

func TestUpstreamRetryReleasesDiscardedStreamConnections(t *testing.T) {
	var sends atomic.Int32
	var open atomic.Int64
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := sends.Add(1)
		if n%2 == 1 {
			writeStream(w, n, streamCreated+streamRateLimit)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		writeStream(w, n, streamSuccess)
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	upstream.Start()
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	for range 10 {
		if response := h.serve(retrySecretBody); response.Code != http.StatusOK || response.Body.String() != streamSuccess {
			t.Fatalf("HTTP=%d body=%q", response.Code, response.Body.String())
		}
	}
	h.proxy.client.Transport.(*http.Transport).CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d upstream connections still held after discarded stream refusals", n)
	}
	assertRetryBudgetReleased(t, h)
}

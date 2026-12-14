package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const retrySecretBody = `{"model":"m","input":"retry-body-canary"}`

type retryHarness struct {
	proxy  *providerAuthProxy
	delays []time.Duration
	logs   []string
	mu     sync.Mutex
}

func newRetryHarness(t *testing.T, upstreamURL string, bufferBytes int64) *retryHarness {
	t.Helper()
	proxy, err := newProviderAuthProxy(proxyConfig{UpstreamBaseURL: upstreamURL, UpstreamRetry: true, UpstreamRetryBuffer: bufferBytes}, []byte(testSharedProviderToken))
	if err != nil {
		t.Fatalf("new provider auth proxy: %v", err)
	}
	h := &retryHarness{proxy: proxy}
	proxy.upstreamRetry.sleep = func(ctx context.Context, d time.Duration) bool {
		h.mu.Lock()
		h.delays = append(h.delays, d)
		h.mu.Unlock()
		return ctx.Err() == nil
	}
	proxy.upstreamRetry.logf = func(format string, args ...any) {
		h.mu.Lock()
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
		h.mu.Unlock()
	}
	return h
}

func (h *retryHarness) serve(body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	request.Header.Set("X-Request-Canary", "header-canary")
	response := httptest.NewRecorder()
	h.proxy.ServeHTTP(response, request)
	return response
}

func TestUpstreamRetryReplays429BeforeRelay(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if string(got) != retrySecretBody || r.ContentLength != int64(len(retrySecretBody)) {
			t.Errorf("send %d body=%q length=%d", sends.Load()+1, got, r.ContentLength)
		}
		if sends.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.Header().Set("X-Ms-Retry-After-Ms", "2500")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"429"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	response := h.serve(retrySecretBody)
	if response.Code != http.StatusOK || response.Body.String() != "data: ok\n\n" || sends.Load() != 2 {
		t.Fatalf("HTTP=%d body=%q sends=%d, want one retried 200", response.Code, response.Body.String(), sends.Load())
	}
	if len(h.delays) != 1 || h.delays[0] != 2500*time.Millisecond {
		t.Fatalf("delays=%v, want the longest Retry-After hint", h.delays)
	}
	if len(h.logs) != 1 || h.logs[0] != "provider upstream request retry: attempt=2 status=429 delay=2.5s" {
		t.Fatalf("logs=%q", h.logs)
	}
	for _, line := range h.logs {
		if strings.Contains(line, "canary") || strings.Contains(line, testSharedProviderToken) {
			t.Fatalf("retry log leaked request content: %q", line)
		}
	}
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		t.Fatalf("buffer budget in use after request: %d", used)
	}
}

func TestUpstreamRetryStopsAfterThreeSends(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := sends.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{"send":%d}`, n)
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	response := h.serve(retrySecretBody)
	if sends.Load() != upstreamRetryMaxSends || response.Code != http.StatusTooManyRequests || response.Body.String() != `{"send":3}` {
		t.Fatalf("sends=%d HTTP=%d body=%q, want the third 429 relayed", sends.Load(), response.Code, response.Body.String())
	}
	if len(h.delays) != 2 || h.delays[0] < upstreamRetryBaseDelay || h.delays[1] < 2*upstreamRetryBaseDelay || h.delays[1] > 2*upstreamRetryBaseDelay*5/4 {
		t.Fatalf("delays=%v, want jittered exponential backoff", h.delays)
	}
}

func TestUpstreamRetryKeeps429WhenRetryAfterExceedsBudget(t *testing.T) {
	for name, header := range map[string][2]string{
		"seconds":  {"Retry-After", "60"},
		"date":     {"Retry-After", time.Now().Add(10 * time.Minute).UTC().Format(http.TimeFormat)},
		"ms":       {"Retry-After-Ms", "90000"},
		"overflow": {"Retry-After", "99999999999999999999999"},
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				w.Header().Set(header[0], header[1])
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "limited")
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			if sends.Load() != 1 || response.Code != http.StatusTooManyRequests || response.Body.String() != "limited" || len(h.delays) != 0 {
				t.Fatalf("sends=%d HTTP=%d delays=%v, want the original 429 relayed at once", sends.Load(), response.Code, h.delays)
			}
			if response.Header().Get(header[0]) != header[1] {
				t.Fatalf("lost %s", header[0])
			}
		})
	}
}

func TestUpstreamRetryNeverRetriesOtherResponses(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `data: {"type":"response.failed","error":{"code":"rate_limit_exceeded"}}`)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			response := h.serve(retrySecretBody)
			if sends.Load() != 1 || response.Code != status {
				t.Fatalf("sends=%d HTTP=%d, want a single send relayed", sends.Load(), response.Code)
			}
		})
	}
}

func TestUpstreamRetryDisabledByDefault(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	proxy := newTestProxy(t, upstream.URL, testSharedProviderToken)
	if proxy.upstreamRetry != nil {
		t.Fatal("upstream retry must be off unless configured")
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(retrySecretBody))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if sends.Load() != 1 || response.Code != http.StatusTooManyRequests {
		t.Fatalf("sends=%d HTTP=%d", sends.Load(), response.Code)
	}
}

type scriptedTransport struct {
	next  http.RoundTripper
	mu    sync.Mutex
	calls int
	fail  func(call int, req *http.Request) error
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if err := s.fail(call, req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return s.next.RoundTrip(req)
}

func TestUpstreamRetryTransportFailures(t *testing.T) {
	errDial := errors.New("dial tcp: connection refused")
	for _, tc := range []struct {
		name      string
		written   bool
		writeErr  error
		wantCode  int
		wantCalls int
	}{
		{"unsent_is_retried", false, nil, http.StatusOK, 2},
		{"sent_is_not_retried", true, nil, http.StatusBadGateway, 1},
		{"partly_sent_is_not_retried", true, errors.New("write: connection reset by peer"), http.StatusBadGateway, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				if string(got) != retrySecretBody {
					t.Errorf("body=%q", got)
				}
				sends.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			transport := &scriptedTransport{next: h.proxy.client.Transport, fail: func(call int, req *http.Request) error {
				if call != 1 {
					return nil
				}
				if tc.written {
					_, _ = io.Copy(io.Discard, req.Body)
					if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteRequest != nil {
						trace.WroteRequest(httptrace.WroteRequestInfo{Err: tc.writeErr})
					}
				}
				return errDial
			}}
			h.proxy.client.Transport = transport
			response := h.serve(retrySecretBody)
			if response.Code != tc.wantCode || transport.calls != tc.wantCalls {
				t.Fatalf("HTTP=%d calls=%d, want %d after %d calls", response.Code, transport.calls, tc.wantCode, tc.wantCalls)
			}
			if tc.written && sends.Load() != 0 {
				t.Fatal("a request that reached the upstream was resent")
			}
		})
	}
}

func TestUpstreamRetrySkipsQualifiedCodexRoute(t *testing.T) {
	cfg := proxyConfig{UpstreamBaseURL: fixtureEgress, Codex429RetryBaseURL: fixtureEgress, Codex429RetryModel: fixtureModel, UpstreamRetry: true}
	runQualificationExchange(t, cfg, "/v1/responses", fixturePost, fixtureChallenge, false, 429, 1, true)
	runQualificationExchange(t, cfg, "/v1/responses", fixturePost, fixtureChallenge, true, 429, 1, true)
}

func TestUpstreamRetryStreamsOversizedBodiesWithoutRetry(t *testing.T) {
	large := bytes.Repeat([]byte("x"), upstreamRetryMaxBodyBytes+1)
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%t", chunked), func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				if !bytes.Equal(got, large) {
					t.Errorf("body length %d, want %d", len(got), len(large))
				}
				sends.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(large))
			if chunked {
				request.ContentLength = -1
			}
			request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
			response := httptest.NewRecorder()
			h.proxy.ServeHTTP(response, request)
			if sends.Load() != 1 || response.Code != http.StatusTooManyRequests {
				t.Fatalf("sends=%d HTTP=%d, want the oversized request streamed once", sends.Load(), response.Code)
			}
			if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
				t.Fatalf("budget in use: %d", used)
			}
		})
	}
}

func TestUpstreamRetryBufferBudgetIsGlobal(t *testing.T) {
	const requests = 8
	const size = 1 << 20
	const limit = 3 * size
	body := strings.Repeat("y", size)
	var h *retryHarness
	var arrived, peak atomic.Int64
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if string(got) != body {
			t.Errorf("body length %d", len(got))
		}
		used := h.proxy.upstreamRetry.budget.inUse()
		for {
			old := peak.Load()
			if used <= old || peak.CompareAndSwap(old, used) {
				break
			}
		}
		if arrived.Add(1) == requests {
			close(release)
		}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	h = newRetryHarness(t, upstream.URL, limit)
	var wg sync.WaitGroup
	codes := make(chan int, requests)
	for range requests {
		wg.Go(func() {
			codes <- h.serve(body).Code
		})
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("HTTP=%d, want every request served", code)
		}
	}
	if p := peak.Load(); p > limit || p == 0 {
		t.Fatalf("peak buffered bytes %d, want within (0, %d]", p, limit)
	}
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		t.Fatalf("budget in use after requests: %d", used)
	}
}

func TestUpstreamRetryReleasesBufferWhenResponseStarts(t *testing.T) {
	headersSent := make(chan struct{})
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(headersSent)
		<-finish
		_, _ = io.WriteString(w, "done")
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	front := httptest.NewServer(h.proxy)
	defer front.Close()
	request, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/responses", strings.NewReader(retrySecretBody))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	response, err := front.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck
	<-headersSent
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		close(finish)
		t.Fatalf("buffer still reserved while the response streams: %d", used)
	}
	close(finish)
	if got, _ := io.ReadAll(response.Body); string(got) != "done" {
		t.Fatalf("body=%q", got)
	}
}

func TestUpstreamRetryWindowSpansAllAttempts(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := sends.Add(1)
		w.Header().Set("Retry-After", map[int32]string{1: "40", 2: "30"}[n])
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, "send %d", n)
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	var mu sync.Mutex
	clock := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	h.proxy.upstreamRetry.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	h.proxy.upstreamRetry.sleep = func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		h.delays = append(h.delays, d)
		clock = clock.Add(d)
		return true
	}
	response := h.serve(retrySecretBody)
	if sends.Load() != 2 || response.Code != http.StatusTooManyRequests || response.Body.String() != "send 2" || len(h.delays) != 1 {
		t.Fatalf("sends=%d HTTP=%d body=%q delays=%v, want the second 429 relayed once the window is spent", sends.Load(), response.Code, response.Body.String(), h.delays)
	}
}

type failingBody struct{ sent bool }

func (b *failingBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errors.New("client went away")
	}
	b.sent = true
	return copy(p, "partial"), nil
}

func TestUpstreamRetryReleasesBudgetWhenBodyReadFails(t *testing.T) {
	for _, length := range []int64{-1, 1024} {
		t.Run(fmt.Sprintf("length=%d", length), func(t *testing.T) {
			var sends atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
			}))
			defer upstream.Close()
			h := newRetryHarness(t, upstream.URL, 0)
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", &failingBody{})
			request.ContentLength = length
			request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
			response := httptest.NewRecorder()
			h.proxy.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || sends.Load() != 0 {
				t.Fatalf("HTTP=%d sends=%d, want a 400 without an upstream send", response.Code, sends.Load())
			}
			if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
				t.Fatalf("aborted upload leaked %d buffered bytes", used)
			}
		})
	}
}

func TestUpstreamRetryCountsOversizedChunkedPrefixUntilClosed(t *testing.T) {
	h := newRetryHarness(t, "http://upstream.test", 0)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(make([]byte, upstreamRetryMaxBodyBytes+10)))
	request.ContentLength = -1
	body, retry, err := h.proxy.upstreamRetry.buffer(request, request.Body)
	if err != nil || retry != nil || body == nil {
		t.Fatalf("oversized chunked body must stream without retry: err=%v", err)
	}
	if used := h.proxy.upstreamRetry.budget.inUse(); used != upstreamRetryMaxBodyBytes {
		t.Fatalf("buffered prefix counted as %d bytes, want %d until the body is closed", used, upstreamRetryMaxBodyBytes)
	}
	if n, _ := io.Copy(io.Discard, body); n != upstreamRetryMaxBodyBytes+10 {
		t.Fatalf("streamed %d bytes", n)
	}
	_ = body.Close()
	_ = body.Close()
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		t.Fatalf("budget in use after close: %d", used)
	}
}

func TestUpstreamRetryDoesNotWaitForStalled429Body(t *testing.T) {
	var sends atomic.Int32
	stall := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sends.Add(1) == 1 {
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			w.(http.Flusher).Flush()
			<-stall
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	defer close(stall)
	h := newRetryHarness(t, upstream.URL, 0)
	done := make(chan int, 1)
	go func() { done <- h.serve(retrySecretBody).Code }()
	select {
	case code := <-done:
		if code != http.StatusOK || sends.Load() != 2 {
			t.Fatalf("HTTP=%d sends=%d, want the retry served", code, sends.Load())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("retry waited on a stalled 429 body")
	}
}

func TestUpstreamRetryRelaysOriginal429WhenSleepOverrunsWindow(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "original")
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	var mu sync.Mutex
	clock := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	h.proxy.upstreamRetry.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	h.proxy.upstreamRetry.sleep = func(context.Context, time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(upstreamRetryBudget)
		return true
	}
	response := h.serve(retrySecretBody)
	if sends.Load() != 1 || response.Code != http.StatusTooManyRequests || response.Body.String() != "original" {
		t.Fatalf("sends=%d HTTP=%d body=%q, want the original 429 once the window closed", sends.Load(), response.Code, response.Body.String())
	}
}

func TestUpstreamRetryRefundsUnusedChunkedReservation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if string(got) != retrySecretBody || r.ContentLength != int64(len(retrySecretBody)) {
			t.Errorf("body=%q length=%d", got, r.ContentLength)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(retrySecretBody))
	request.ContentLength = -1
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	response := httptest.NewRecorder()
	h.proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("HTTP=%d", response.Code)
	}
	if used := h.proxy.upstreamRetry.budget.inUse(); used != 0 {
		t.Fatalf("budget leaked %d bytes", used)
	}
}

func TestUpstreamRetryReleasesDiscarded429Connections(t *testing.T) {
	var sends atomic.Int32
	var open atomic.Int64
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sends.Add(1)%2 == 1 {
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, strings.Repeat("r", 64<<10))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		case http.StateActive, http.StateIdle:
		}
	}
	upstream.Start()
	defer upstream.Close()
	h := newRetryHarness(t, upstream.URL, 0)
	for range 10 {
		if code := h.serve(retrySecretBody).Code; code != http.StatusOK {
			t.Fatalf("HTTP=%d", code)
		}
	}
	h.proxy.client.Transport.(*http.Transport).CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d upstream connections still held after discarded 429 responses", n)
	}
}

func TestUpstreamRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header http.Header
		want   time.Duration
		ok     bool
	}{
		{"none", http.Header{}, 0, false},
		{"invalid", http.Header{"Retry-After": {"soon"}, "Retry-After-Ms": {"NaN"}}, 0, false},
		{"seconds", http.Header{"Retry-After": {"3"}}, 3 * time.Second, true},
		{"ms_rounds_up", http.Header{"Retry-After-Ms": {"1.2"}}, 2 * time.Millisecond, true},
		{"longest", http.Header{"Retry-After": {"1"}, "X-Ms-Retry-After-Ms": {"1500"}}, 1500 * time.Millisecond, true},
		{"past_date", http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}, 0, true},
		{"date", http.Header{"Retry-After": {now.Add(7 * time.Second).Format(http.TimeFormat)}}, 7 * time.Second, true},
		{"negative_ms", http.Header{"Retry-After-Ms": {"-5"}}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := upstreamRetryAfter(tc.header, now)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("got %v,%t want %v,%t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

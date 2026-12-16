package supervisor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	rateLimitCreated  = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	rateLimitProgress = "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	rateLimitDelta    = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	rateLimitError    = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"tokens\",\"code\":\"rate_limit_exceeded\",\"message\":\"Your requests have exceeded token rate limit.\"}}\n\n"
	rateLimitFailed   = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Your requests have exceeded token rate limit.\"},\"output\":[]}}\n\n"
	rateLimitSuccess  = rateLimitCreated + rateLimitProgress + rateLimitDelta + "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
)

func eventStreamResponse(body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "text/event-stream")
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func (f upstreamFailureFixture) relayInference(t *testing.T, response *http.Response) string {
	t.Helper()
	testBeginInferenceRequest(f.proxy)
	defer f.proxy.releaseInferenceRequest(providerRequestInference)
	seq := testAllocateInferenceSeq(f.proxy)
	if err := f.proxy.consumeInferenceRequest(f.promptID, providerRequestInference, f.now); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	relay := &providerProxy{maxResponseBytes: 1 << 20}
	relay.relayUpstreamResponse(context.Background(), recorder, f.proxy, f.promptID, providerRequestInference, seq, response)
	return recorder.Body.String()
}

func TestProviderRateLimitTerminalEvent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		response    func() *http.Response
		wantMessage string
		wantRetry   int64
	}{
		{
			name: "error event inside a 200 stream",
			response: func() *http.Response {
				return eventStreamResponse(rateLimitCreated+rateLimitProgress+rateLimitError+rateLimitFailed, nil)
			},
			wantMessage: "provider rate limited the final inference request inside its HTTP 200 response stream: Your requests have exceeded token rate limit.",
		},
		{
			name: "response failed inside a 200 stream with a hint",
			response: func() *http.Response {
				return eventStreamResponse(rateLimitCreated+rateLimitFailed, http.Header{"Retry-After-Ms": {"2500"}})
			},
			wantMessage: "provider rate limited the final inference request inside its HTTP 200 response stream (retry after 2.5s): ",
			wantRetry:   3,
		},
		{
			name: "in-stream refusal with a long Retry-After",
			response: func() *http.Response {
				return eventStreamResponse(rateLimitCreated+rateLimitFailed, http.Header{"Retry-After": {"60"}})
			},
			wantMessage: "provider rate limited the final inference request inside its HTTP 200 response stream (retry after 1m0s): ",
			wantRetry:   60,
		},
		{
			name: "fractional hint below the hold threshold",
			response: func() *http.Response {
				return eventStreamResponse(rateLimitCreated+rateLimitFailed, http.Header{"Retry-After-Ms": {"29500"}})
			},
			wantMessage: "provider rate limited the final inference request inside its HTTP 200 response stream (retry after 29.5s): ",
			wantRetry:   29,
		},
		{
			name: "hint at the hold threshold",
			response: func() *http.Response {
				return eventStreamResponse(rateLimitCreated+rateLimitFailed, http.Header{"Retry-After-Ms": {"30000"}})
			},
			wantMessage: "provider rate limited the final inference request inside its HTTP 200 response stream (retry after 30s): ",
			wantRetry:   30,
		},
		{
			name: "HTTP 429 with Retry-After",
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"7"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"rate_limit_exceeded","message":"Rate limit reached"}}`)),
				}
			},
			wantMessage: "provider rate limited the final inference request with HTTP 429 (retry after 7s): Rate limit reached",
			wantRetry:   7,
		},
		{
			name: "HTTP 429 with a long Retry-After",
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": {"90"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Rate limit reached"}}`)),
				}
			},
			wantMessage: "provider rate limited the final inference request with HTTP 429 (retry after 1m30s): Rate limit reached",
			wantRetry:   90,
		},
		{
			name: "HTTP 429 without a hint",
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Rate limit reached"}}`)),
				}
			},
			wantMessage: "provider rate limited the final inference request with HTTP 429: Rate limit reached",
		},
		{
			name: "excessive hint is bounded",
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": {"99999999999999999999"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"daily limit"}}`)),
				}
			},
			wantMessage: "provider rate limited the final inference request with HTTP 429 (retry after 1h0m0s): daily limit",
			wantRetry:   3600,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newUpstreamFailureFixture(t)
			fixture.prompt.providerRateLimitHints = true
			fixture.relayInference(t, tc.response())
			terminal, settledResult := fixture.settleCompleted(t)
			if terminal.Type != harnessv2.EventFailed || terminal.Failed == nil ||
				terminal.Failed.Code != providerRateLimitedCode || terminal.Failed.Retryable ||
				terminal.Failed.StopReason != harnessv2.ACPStopReasonRefusal ||
				!strings.HasPrefix(terminal.Failed.Message, tc.wantMessage) {
				t.Fatalf("rate-limited terminal event = %#v, want message prefix %q", terminal.Failed, tc.wantMessage)
			}
			if strings.Contains(terminal.Failed.Message, "502") {
				t.Fatalf("rate-limited terminal event reports a synthetic 502: %q", terminal.Failed.Message)
			}
			if terminal.Failed.RetryAfterSeconds != tc.wantRetry {
				t.Fatalf("retry-after seconds = %d, want %d", terminal.Failed.RetryAfterSeconds, tc.wantRetry)
			}
			upstreamErr, ok := errors.AsType[*providerUpstreamFailureError](settledResult.Err)
			if settledResult.Outcome != acp.PromptOutcomeFailed || !ok || !upstreamErr.RateLimit.limited {
				t.Fatalf("rate-limited settled result = %#v", settledResult)
			}
		})
	}
}

func TestProviderRateLimitTerminalOmitsHintForOlderController(t *testing.T) {
	fixture := newUpstreamFailureFixture(t)
	fixture.relayInference(t, eventStreamResponse(rateLimitCreated+rateLimitFailed, http.Header{"Retry-After": {"60"}}))
	terminal, _ := fixture.settleCompleted(t)
	if terminal.Failed == nil || terminal.Failed.Code != providerRateLimitedCode || terminal.Failed.RetryAfterSeconds != 0 {
		t.Fatalf("legacy terminal = %#v", terminal.Failed)
	}
}

func TestProviderStreamFailuresKeepUpstreamErrorCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream string
	}{
		{"rate limit after output", rateLimitCreated + rateLimitDelta + rateLimitError},
		{"non-rate-limit error", rateLimitCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"rate limit wording only\"}}\n\n"},
		{"rate limit text without a structured code", rateLimitCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"rate limit exceeded\"}}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newUpstreamFailureFixture(t)
			fixture.relayInference(t, eventStreamResponse(tc.stream, http.Header{"Retry-After": {"3"}}))
			terminal, _ := fixture.settleCompleted(t)
			if terminal.Type != harnessv2.EventFailed || terminal.Failed == nil ||
				terminal.Failed.Code != providerUpstreamErrorCode || terminal.Failed.RetryAfterSeconds != 0 ||
				!strings.HasPrefix(terminal.Failed.Message, "provider upstream returned HTTP 502 for the final inference request: provider stream reported a terminal error: ") {
				t.Fatalf("stream failure terminal event = %#v, want today's upstream error", terminal.Failed)
			}
		})
	}
}

func TestProviderProxyRateLimitAccounting(t *testing.T) {
	t.Run("recovered by a later success", func(t *testing.T) {
		fixture := newUpstreamFailureFixture(t)
		fixture.relayInference(t, eventStreamResponse(rateLimitCreated+rateLimitError, nil))
		if body := fixture.relayInference(t, eventStreamResponse(rateLimitSuccess, nil)); body != rateLimitSuccess {
			t.Fatalf("relayed body = %q", body)
		}
		terminal, settledResult := fixture.settleCompleted(t)
		if terminal.Type != harnessv2.EventCompleted || settledResult.Err != nil {
			t.Fatalf("recovered terminal event = %#v result=%#v", terminal, settledResult)
		}
	})

	t.Run("a later non-rate-limit failure decides", func(t *testing.T) {
		fixture := newUpstreamFailureFixture(t)
		fixture.relayInference(t, eventStreamResponse(rateLimitCreated+rateLimitError, nil))
		fixture.recordInference(t, http.StatusInternalServerError, "server fault")
		terminal, _ := fixture.settleCompleted(t)
		if terminal.Failed == nil || terminal.Failed.Code != providerUpstreamErrorCode {
			t.Fatalf("terminal event = %#v, want the final failure's code", terminal.Failed)
		}
	})

	t.Run("reset on the next prompt", func(t *testing.T) {
		fixture := newUpstreamFailureFixture(t)
		fixture.relayInference(t, eventStreamResponse(rateLimitCreated+rateLimitError, nil))
		fixture.proxy.deactivate(fixture.promptID)
		if err := fixture.proxy.activateWithMaxTurns("prompt-next", 5, fixture.now.Add(time.Minute), fixture.now); err != nil {
			t.Fatal(err)
		}
		if failure, failed := fixture.proxy.upstreamFailureUnrecovered("prompt-next"); failed || failure.RateLimit.limited {
			t.Fatalf("rate limit leaked into the next prompt: %#v", failure)
		}
	})

	t.Run("unconfirmed Codex retry after a 429", func(t *testing.T) {
		fixture := newUpstreamFailureFixture(t)
		seq := testAllocateInferenceSeq(fixture.proxy)
		fixture.proxy.retainUnrecoveredCodexRejection(providerProxyAuthorization{promptID: fixture.promptID, inferenceSeq: seq})
		failure, failed := fixture.proxy.upstreamFailureUnrecovered(fixture.promptID)
		if !failed || !failure.RateLimit.limited || failure.code() != providerRateLimitedCode {
			t.Fatalf("unconfirmed retry failure = %#v", failure)
		}
	})
}

func TestProviderRateLimitRedactsProviderDetail(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	fixture := newUpstreamFailureFixture(t)
	leaky := rateLimitCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"limit for api_key=" +
		testLeakedAPIKey + " Authorization: Bearer " + testLeakedJWT + " on /_orka/provider/secret-route\"}}\n\n"
	fixture.relayInference(t, eventStreamResponse(leaky, nil))
	terminal, settledResult := fixture.settleCompleted(t)
	if terminal.Failed == nil || terminal.Failed.Code != providerRateLimitedCode {
		t.Fatalf("terminal event = %#v", terminal.Failed)
	}
	assertNoLeakedCredential(t, "terminal Failed event message", terminal.Failed.Message)
	assertNoLeakedCredential(t, "settled result error", settledResult.Err.Error())
	if strings.Contains(terminal.Failed.Message, providerProxyPathPrefix) {
		t.Fatalf("terminal message leaked the session route: %q", terminal.Failed.Message)
	}
	var settlement string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, fixture.promptID) {
			settlement += line
		}
	}
	if !strings.Contains(settlement, "the provider rate limited the final inference request") ||
		!strings.Contains(settlement, "upstreamStatus=200") || !strings.Contains(settlement, "inStream=true") {
		t.Fatalf("settlement log = %q", settlement)
	}
	if strings.Contains(settlement, "limit for") {
		t.Fatalf("settlement log carried provider error text: %q", settlement)
	}
	assertNoLeakedCredential(t, "settlement log", settlement)
}

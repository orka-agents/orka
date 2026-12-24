/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/providerproxy"
)

func TestSessionUpstreamDetailRedactsEverySessionSecretBeforeTruncation(t *testing.T) {
	server, cfg, profile := newTestServerWithUpstream(t, providerProxyCanaryMode, testUnreachableUpstreamURL, supervisorUpstreamTokenCanary)
	create := testCreateSessionRequest(t, cfg, profile)
	if response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg); response.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", response.Code, response.Body.String())
	}
	server.mu.Lock()
	state := server.sessions[create.RuntimeSessionID]
	server.mu.Unlock()
	if state == nil || state.providerProxy == nil {
		t.Fatal("runtime session omitted its provider proxy binding")
	}
	prose := strings.TrimSpace(strings.Repeat("word ", (providerUpstreamDetailMaxBytes-6)/len("word ")))
	for name, secret := range map[string]string{"controller bearer": cfg.ControllerBearerToken, "capability secret": string(cfg.CapabilitySecret)} {
		state.providerProxy.mu.Lock()
		detail := state.providerProxy.upstreamDetailWithoutCredentials(prose + " " + secret + " tail")
		state.providerProxy.mu.Unlock()
		if !strings.HasPrefix(detail, "word word") || strings.Contains(detail, secret[:6]) {
			t.Fatalf("%s: detail %q, want the prose without a fragment of the secret", name, detail)
		}
	}
}

func TestUpstreamErrorBodyDetailIsKeptOnlyWhenTheCaptureHoldsTheWholeBody(t *testing.T) {
	proxy, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	credential := string(session.credential)
	const rejection = `{"error":{"message":"model is not deployed"}}`
	exactBody := rejection + strings.Repeat(" ", providerUpstreamDetailProbeBytes-len(rejection))
	for _, tc := range []struct {
		name, body, wantDetail string
	}{
		{name: "whole body", body: rejection, wantDetail: "model is not deployed"},
		{name: "exact capture limit", body: exactBody, wantDetail: "model is not deployed"},
		{name: "one byte over the limit", body: exactBody + " "},
		{name: "credential cut at the capture limit", body: strings.Repeat(" ", providerUpstreamDetailProbeBytes-6) + credential + " more"},
	} {
		seq := testAllocateInferenceSeq(session)
		if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
			t.Fatal(err)
		}
		proxy.relayUpstreamResponse(context.Background(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, &http.Response{
			StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)),
		}, nil)
		failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
		if !failed || failure.InferenceSeq != seq || failure.Status != http.StatusBadRequest || failure.Detail != tc.wantDetail {
			t.Fatalf("%s: failure = %+v/%v, want request %d failed with 400 and detail %q", tc.name, failure, failed, seq, tc.wantDetail)
		}
	}
}

func TestUpstreamFailureLogNamesTheFinalRequestWithoutProviderText(t *testing.T) {
	proxy, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	first := testAllocateInferenceSeq(session)
	if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
		t.Fatal(err)
	}
	session.recordInferenceOutcome(testPromptOneID, providerRequestInference, first, http.StatusOK, "")

	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	prompt := &promptState{request: harnessv2.StartPromptRequest{Metadata: harnessv2.MutationMetadata{PromptID: testPromptOneID}}}
	state := &sessionState{providerProxy: session}
	const privateText = "private request prose"
	const opaqueValue = "unlisted-opaque-value"
	credential := string(session.credential)
	for _, tc := range []struct {
		name, body     string
		stream         bool
		status         int
		callerSeesText bool
	}{
		{name: "HTTP rejection", status: http.StatusBadRequest, callerSeesText: true, body: `{"error":"` + privateText + ` Bearer ` + opaqueValue + `"}`},
		{name: "interrupted SSE terminal error", stream: true, status: http.StatusBadGateway,
			body: `data: {"type":"response.failed","error":"` + privateText + ` ` + credential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seq := testAllocateInferenceSeq(session)
			if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
				t.Fatal(err)
			}
			response := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			if tc.stream {
				response.StatusCode = http.StatusOK
				response.Header.Set("Content-Type", "text/event-stream")
				writer := &prefixDisconnectedWriter{header: http.Header{}, limit: len(tc.body) - len(credential) + 6}
				func() {
					defer func() {
						if recover() != http.ErrAbortHandler {
							t.Fatal("expected relay to abort after downstream write failure")
						}
					}()
					proxy.relayUpstreamResponse(t.Context(), writer, session, testPromptOneID, providerRequestInference, seq, response, nil)
				}()
			} else {
				proxy.relayUpstreamResponse(t.Context(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, response, nil)
			}
			buffer.Reset()
			result := providerUpstreamFailureResult(state, prompt, acp.PromptResult{Outcome: acp.PromptOutcomeCompleted})
			if result.Outcome != acp.PromptOutcomeFailed || result.Err == nil {
				t.Fatal("expected settlement to fail the prompt")
			}
			if callerDetail := result.Err.Error(); strings.Contains(callerDetail, privateText) != tc.callerSeesText || strings.Contains(callerDetail, credential[:6]) {
				t.Fatalf("caller detail %q: want provider text only from a whole error line or body, and never a credential fragment", callerDetail)
			}
			var record map[string]any
			if err := json.Unmarshal(buffer.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record["promptID"] != testPromptOneID || record["inferenceSeq"] != float64(seq) || record["upstreamStatus"] != float64(tc.status) ||
				record["failureCategory"] != "provider_inference_failed" {
				t.Fatal("expected settlement log to identify the failed inference request")
			}
			if _, hasDetail := record["upstreamDetail"]; hasDetail || strings.Contains(buffer.String(), privateText) ||
				strings.Contains(buffer.String(), opaqueValue) || strings.Contains(buffer.String(), credential[:6]) {
				t.Fatal("settlement log contained provider text")
			}
		})
	}
}

func TestUpstreamFailureDetailRedactsCredentialsCutAtTheDetailLimit(t *testing.T) {
	_, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	const mcpCredential = "mcp-session-credential-0123"
	session.redactUpstreamDetailWith(newCredentialRedactor(mcpCredential))
	prose := strings.TrimSpace(strings.Repeat("word ", (providerUpstreamDetailMaxBytes-6)/len("word ")))
	for name, credential := range map[string]string{
		"proxy bearer": testUpstreamToken, "session credential": string(session.credential), "other session secret": mcpCredential,
	} {
		if start := len(prose) + 1; start >= providerUpstreamDetailMaxBytes || start+len(credential) <= providerUpstreamDetailMaxBytes {
			t.Fatalf("%s: credential spans bytes %d-%d, want it cut by the %d-byte limit", name, start, start+len(credential), providerUpstreamDetailMaxBytes)
		}
		for form, reflected := range map[string]string{"whole": credential, "split by a newline": credential[:3] + "\n" + credential[3:]} {
			name, detail := name+" "+form, prose+" "+reflected+" tail"
			for path, record := range map[string]func(seq uint64){
				"recorded": func(seq uint64) {
					session.recordInferenceOutcome(testPromptOneID, providerRequestInference, seq, http.StatusBadGateway, detail)
				},
				"attached": func(seq uint64) {
					session.recordInferenceOutcome(testPromptOneID, providerRequestInference, seq, http.StatusBadGateway, "")
					session.attachInferenceFailureDetail(testPromptOneID, providerRequestInference, seq, detail)
				},
			} {
				seq := testAllocateInferenceSeq(session)
				if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
					t.Fatal(err)
				}
				record(seq)
				failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
				if !failed || failure.InferenceSeq != seq || !strings.HasPrefix(failure.Detail, "word word") {
					t.Fatalf("%s %s: failure = %+v/%v, want request %d with its prose", name, path, failure, failed, seq)
				}
				if fragment := credential[:min(6, len(credential))]; strings.Contains(failure.Detail, fragment) {
					t.Fatalf("%s %s: detail %q keeps the credential fragment %q", name, path, failure.Detail, fragment)
				}
			}
		}
	}
}

type cancelledAfterBodyReader struct {
	body []byte
}

func (r *cancelledAfterBodyReader) Read(p []byte) (int, error) {
	n := copy(p, r.body)
	r.body = r.body[n:]
	return n, context.Canceled
}

func (r *cancelledAfterBodyReader) Close() error { return nil }

func TestInterruptedUpstreamErrorBodyKeepsDetailOnlyWhenItIsCompleteJSON(t *testing.T) {
	proxy, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	credential := string(session.credential)
	const whole = `{"error":{"code":"rate_limit_exceeded","message":"quota window"}}`
	cut := `{"error":{"message":"quota window ` + credential[:6]
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name, body, wantDetail string
		retryBody, clipped     bool
		disconnect             bool
	}{
		{name: "read interrupted after a complete JSON body", body: whole, retryBody: true, wantDetail: "quota window"},
		{name: "read interrupted inside a credential", body: cut, retryBody: true},
		{name: "clipped snapshot", body: whole, retryBody: true, clipped: true},
		{name: "caller disconnect after a complete JSON body", body: whole, disconnect: true, wantDetail: "quota window"},
		{name: "caller disconnect after a cut body", body: cut, disconnect: true},
	} {
		seq := testAllocateInferenceSeq(session)
		if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
			t.Fatal(err)
		}
		body := io.NopCloser(strings.NewReader(tc.body))
		if tc.retryBody {
			body = &codexRetryErrorBody{ReadCloser: &cancelledAfterBodyReader{body: []byte(tc.body)}, ctx: cancelled, clipped: tc.clipped}
		}
		response := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Body: body}
		if tc.disconnect {
			func() {
				defer func() {
					if recover() != http.ErrAbortHandler {
						t.Fatalf("%s: expected relay to abort after downstream write failure", tc.name)
					}
				}()
				proxy.relayUpstreamResponse(context.Background(), &prefixDisconnectedWriter{header: http.Header{}}, session, testPromptOneID, providerRequestInference, seq, response, nil)
			}()
		} else {
			proxy.relayUpstreamResponse(context.Background(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, response, nil)
		}
		failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
		if !failed || failure.InferenceSeq != seq || failure.Status != http.StatusTooManyRequests || failure.Detail != tc.wantDetail {
			t.Fatalf("%s: failure = %+v/%v, want request %d failed with 429 and detail %q", tc.name, failure, failed, seq, tc.wantDetail)
		}
	}
}

func TestUpstreamErrorDetailKeepsNoFragmentOfASplitOrCappedCredential(t *testing.T) {
	proxy, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	credential := string(session.credential)
	head, tail := credential[:6], credential[6:]
	live, stop := context.WithCancel(context.Background())
	defer stop()
	for _, tc := range []struct {
		name, body, wantDetail string
		stream, retryBody      bool
	}{
		{name: "stream error line split by a newline", stream: true,
			body: "data: {\"type\":\"error\",\"error\":{\"message\":\"rejected " + head + "\n" + tail + "\"}}\n\n", wantDetail: "provider stream reported a terminal error: \"type\":\"error\""},
		{name: "plain-text error event split by a newline", stream: true,
			body: "event: error\ndata: rejected " + head + "\n" + tail + "\n\n", wantDetail: "provider stream reported a terminal error: event:error"},
		{name: "error event split across two JSON string data lines", stream: true,
			body: "event: error\ndata: \"rejected " + head + "\"\ndata: \"" + tail + "\"\n\n", wantDetail: "provider stream reported a terminal error: event:error"},
		{name: "stream response.failed message split by a JSON escape", stream: true,
			body: "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"rejected " + head + "\\n" + tail + "\"}}}\n\n", wantDetail: "provider stream reported a terminal error: rejected [REDACTED]"},
		{name: "error body of another shape split by a JSON escape", body: `{"detail":"rejected ` + head + `\n` + tail + `"}`, wantDetail: "detail: rejected [REDACTED]"},
		{name: "malformed JSON string split by a JSON escape", body: `"rejected ` + head + `\n` + tail},
		{name: "confirmed rejection capped inside a credential", retryBody: true,
			body: strings.Repeat(" ", providerproxy.Codex429RejectionDetailBytes-len(head)) + head},
		{name: "confirmed rejection cut short inside a credential", retryBody: true, body: "rejected " + head},
	} {
		seq := testAllocateInferenceSeq(session)
		if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
			t.Fatal(err)
		}
		response := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
		if tc.retryBody {
			response.Body = &codexRetryErrorBody{ReadCloser: response.Body, ctx: live}
		}
		if tc.stream {
			response.StatusCode = http.StatusOK
			response.Header.Set("Content-Type", "text/event-stream")
		}
		proxy.relayUpstreamResponse(context.Background(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, response, nil)
		failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
		if !failed || failure.InferenceSeq != seq || failure.Detail != tc.wantDetail {
			t.Fatalf("%s: failure = %+v/%v, want request %d with detail %q", tc.name, failure, failed, seq, tc.wantDetail)
		}
		if strings.Contains(failure.Detail, head) || strings.Contains(failure.Detail, tail[:6]) {
			t.Fatalf("%s: detail %q keeps a credential fragment", tc.name, failure.Detail)
		}
	}
}

func TestUpstreamFailureDetailRedactsOverlappingCredentialsAcrossSets(t *testing.T) {
	_, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	containsProxyBearer := "HEADCTRL-" + testUpstreamToken + "-TAILCTRL"
	const leftOverlap, rightOverlap = "LEFTMCP-shared-span", "shared-span-RIGHTMCP"
	session.redactUpstreamDetailWith(newCredentialRedactor(containsProxyBearer, leftOverlap, rightOverlap))
	for name, tc := range map[string]struct {
		reflected string
		fragments []string
	}{
		"proxy bearer inside a longer session secret":      {reflected: containsProxyBearer, fragments: []string{"HEADCTRL", "TAILCTRL", testUpstreamToken}},
		"session secrets overlapping at different offsets": {reflected: "LEFTMCP-shared-span-RIGHTMCP", fragments: []string{"LEFTMCP", "RIGHTMCP", "shared-span"}},
	} {
		detail := "word word " + tc.reflected + " tail"
		for path, record := range map[string]func(seq uint64){
			"recorded": func(seq uint64) {
				session.recordInferenceOutcome(testPromptOneID, providerRequestInference, seq, http.StatusBadGateway, detail)
			},
			"attached": func(seq uint64) {
				session.recordInferenceOutcome(testPromptOneID, providerRequestInference, seq, http.StatusBadGateway, "")
				session.attachInferenceFailureDetail(testPromptOneID, providerRequestInference, seq, detail)
			},
		} {
			seq := testAllocateInferenceSeq(session)
			if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
				t.Fatal(err)
			}
			record(seq)
			failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
			if !failed || failure.InferenceSeq != seq || !strings.HasPrefix(failure.Detail, "word word") || !strings.HasSuffix(failure.Detail, "tail") {
				t.Fatalf("%s %s: failure = %+v/%v, want request %d with its prose", name, path, failure, failed, seq)
			}
			for _, fragment := range tc.fragments {
				if strings.Contains(failure.Detail, fragment) {
					t.Fatalf("%s %s: detail %q keeps the credential fragment %q", name, path, failure.Detail, fragment)
				}
			}
		}
	}
}

func TestUpstreamErrorDetailRedactsSensitiveFieldsOfStructuredBodies(t *testing.T) {
	proxy, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	const opaque = "opaque-upstream-key-0123456789"
	for _, tc := range []struct {
		name, body, wantDetail string
	}{
		{name: "top-level sensitive field", body: `{"api_key":"` + opaque + `"}`, wantDetail: "api_key: [REDACTED]"},
		{name: "escaped sensitive field name", body: `{"api_key":"` + opaque + `"}`, wantDetail: "api_key: [REDACTED]"},
		{name: "nested sensitive object", body: `{"error":{"code":"invalid_key","auth":{"client_secret":{"value":"` + opaque + `"}}}}`,
			wantDetail: "code: invalid_key client_secret: [REDACTED]"},
		{name: "sensitive field inside an array", body: `{"errors":[{"reason":"denied","token":"` + opaque + `"}]}`, wantDetail: "reason: denied token: [REDACTED]"},
	} {
		seq := testAllocateInferenceSeq(session)
		if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
			t.Fatal(err)
		}
		proxy.relayUpstreamResponse(context.Background(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, &http.Response{
			StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)),
		}, nil)
		failure, failed := session.upstreamFailureUnrecovered(testPromptOneID)
		if !failed || failure.InferenceSeq != seq || failure.Detail != tc.wantDetail {
			t.Fatalf("%s: failure = %+v/%v, want request %d with detail %q", tc.name, failure, failed, seq, tc.wantDetail)
		}
		if strings.Contains(failure.Error(), opaque[:12]) {
			t.Fatalf("%s: caller-facing error %q keeps the opaque credential", tc.name, failure.Error())
		}
	}
}

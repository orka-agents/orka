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
	for _, tc := range []struct {
		name, body, wantDetail string
	}{
		{name: "whole body", body: `{"error":{"message":"model is not deployed"}}`, wantDetail: "model is not deployed"},
		{name: "credential cut at the capture limit", body: strings.Repeat(" ", providerUpstreamDetailProbeBytes-6) + credential + " more"},
	} {
		seq := testAllocateInferenceSeq(session)
		if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
			t.Fatal(err)
		}
		proxy.relayUpstreamResponse(context.Background(), httptest.NewRecorder(), session, testPromptOneID, providerRequestInference, seq, &http.Response{
			StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)),
		})
		failure, failed := session.unrecoveredUpstreamFailure(testPromptOneID)
		if !failed || failure.inferenceSeq != seq || failure.status != http.StatusBadRequest || failure.detail != tc.wantDetail {
			t.Fatalf("%s: failure = %+v/%v, want request %d failed with 400 and detail %q", tc.name, failure, failed, seq, tc.wantDetail)
		}
	}
}

func TestUpstreamFailureLogNamesTheFinalRequestWithoutSessionCredentials(t *testing.T) {
	const sessionCredential = "opaque-session-value-0123"
	_, session, _ := activeTestProviderProxySession(t, ProviderProxyConfig{
		UpstreamBaseURL: testUnreachableUpstreamURL, UpstreamBearerToken: testUpstreamToken,
	})
	defer session.close()
	first := testAllocateInferenceSeq(session)
	if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
		t.Fatal(err)
	}
	second := testAllocateInferenceSeq(session)
	if err := session.consumeInferenceRequest(testPromptOneID, providerRequestInference, time.Now()); err != nil {
		t.Fatal(err)
	}
	session.recordInferenceOutcome(testPromptOneID, providerRequestInference, first, http.StatusOK, "")
	session.recordInferenceOutcome(testPromptOneID, providerRequestInference, second, http.StatusBadGateway,
		"provider stream reported a terminal error: rejected "+sessionCredential)

	failure, failed := session.unrecoveredUpstreamFailure(testPromptOneID)
	if !failed || failure.inferenceSeq != second || failure.status != http.StatusBadGateway {
		t.Fatalf("unrecoveredUpstreamFailure = %+v/%v, want request %d failed with 502", failure, failed, second)
	}
	var buffer bytes.Buffer
	slog.New(slog.NewJSONHandler(&buffer, nil)).Error("settled", failure.logAttrs(testPromptOneID, newCredentialRedactor(sessionCredential))...)
	var record map[string]any
	if err := json.Unmarshal(buffer.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record["promptID"] != testPromptOneID || record["inferenceSeq"] != float64(second) || record["upstreamStatus"] != float64(http.StatusBadGateway) {
		t.Fatalf("log record = %v, want the prompt, request sequence and status", record)
	}
	detail, _ := record["upstreamDetail"].(string)
	if !strings.HasPrefix(detail, "provider stream reported a terminal error: rejected") || strings.Contains(buffer.String(), sessionCredential) {
		t.Fatalf("upstreamDetail = %q in %s, want the cause without the session credential", detail, buffer.String())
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
				failure, failed := session.unrecoveredUpstreamFailure(testPromptOneID)
				if !failed || failure.inferenceSeq != seq || !strings.HasPrefix(failure.detail, "word word") {
					t.Fatalf("%s %s: failure = %+v/%v, want request %d with its prose", name, path, failure, failed, seq)
				}
				if fragment := credential[:min(6, len(credential))]; strings.Contains(failure.detail, fragment) {
					t.Fatalf("%s %s: detail %q keeps the credential fragment %q", name, path, failure.detail, fragment)
				}
			}
		}
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package supervisor

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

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

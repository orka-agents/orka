package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestControllerMCPBrokerClientReturnsTypedRefusalCodes(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		transport bool
		want      harnessv2.MCPBrokerErrorCode
	}{
		{name: "known code", status: http.StatusGone, body: `{"error":"MCP task is not active","code":"broker_task_identity_changed"}`, want: harnessv2.MCPBrokerErrorTaskIdentityChanged},
		{name: "unknown code", status: http.StatusForbidden, body: `{"error":"private broker diagnostic","code":"secret_internal_state"}`, want: harnessv2.MCPBrokerErrorRejected},
		{name: "legacy body", status: http.StatusUnauthorized, body: `{"error":"MCP broker authentication failed"}`, want: harnessv2.MCPBrokerErrorRejected},
		{name: "unreadable body", status: http.StatusBadGateway, body: `private broker diagnostic`, want: harnessv2.MCPBrokerErrorRejected},
		{name: "invalid success", status: http.StatusOK, body: `{"unexpected":true}`, want: harnessv2.MCPBrokerErrorInvalidResponse},
		{name: "transport", transport: true, want: harnessv2.MCPBrokerErrorUnreachable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestControllerMCPBrokerClient(t)
			client.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if tc.transport {
					return nil, errors.New("private dial diagnostic")
				}
				return &http.Response{
					StatusCode: tc.status, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(tc.body)), Request: request,
				}, nil
			})
			_, err := client.Call(context.Background(), testControllerMCPBrokerCallRequest(t, "call-1"))
			code, ok := harnessv2.MCPBrokerErrorCodeOf(err)
			if !ok || code != tc.want {
				t.Fatalf("Call() error = %v, code = %q ok=%v; want %q", err, code, ok, tc.want)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("Call() error leaked a broker diagnostic: %v", err)
			}
		})
	}
}

func TestMCPProxyReturnsTypedBrokerRefusalAsToolError(t *testing.T) {
	broker := MCPBrokerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
		return harnessv2.MCPBrokerCallResponse{}, &harnessv2.MCPBrokerError{Status: http.StatusGone, Code: harnessv2.MCPBrokerErrorTaskIdentityChanged}
	})
	session, endpoint := newTestMCPProxySession(t, broker, false)
	now := time.Now().UTC()
	authorization, lease := testMCPAuthorization(t, session.fence, now, false)
	if err := session.activate(t.Context(), authorization, lease, now); err != nil {
		t.Fatal(err)
	}
	if err := session.markRunning(authorization.PromptID, now); err != nil {
		t.Fatal(err)
	}
	refused := decodeMCPResponse(t, doMCPRequest(t, endpoint, "credential", `{"jsonrpc":"2.0","id":"refused","method":"tools/call","params":{"name":"lookup","arguments":{}}}`))
	if refused.Error != nil {
		t.Fatalf("typed broker refusal = JSON-RPC error %#v, want an isError tool result", refused.Error)
	}
	result, ok := refused.Result.(map[string]any)
	if !ok || result["isError"] != true {
		t.Fatalf("typed broker refusal = %#v, want result.isError", refused)
	}
	structured, ok := result["structuredContent"].(map[string]any)
	if !ok || structured["errorType"] != string(harnessv2.MCPBrokerErrorTaskIdentityChanged) ||
		structured["brokerRefused"] != true || structured["tool"] != "lookup" || structured["retryable"] != true ||
		!strings.Contains(structured["error"].(string), "execution identity changed") {
		t.Fatalf("typed broker refusal content = %#v", structured)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("typed broker refusal text = %#v", result["content"])
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil || decoded["errorType"] != string(harnessv2.MCPBrokerErrorTaskIdentityChanged) {
		t.Fatalf("typed broker refusal text = %q err=%v", text, err)
	}
}

func TestMCPProxyKeepsUndeclaredBrokerFailuresAsRPCErrors(t *testing.T) {
	for _, failure := range []*harnessv2.MCPBrokerError{
		{Code: harnessv2.MCPBrokerErrorUnreachable},
		{Status: http.StatusOK, Code: harnessv2.MCPBrokerErrorUnreachable},
		{Status: http.StatusOK, Code: harnessv2.MCPBrokerErrorInvalidResponse},
		{Status: http.StatusBadGateway, Code: harnessv2.MCPBrokerErrorToolExecutionFailed},
		{Status: http.StatusBadGateway, Code: harnessv2.MCPBrokerErrorInvalidToolResult},
		{Status: http.StatusServiceUnavailable, Code: harnessv2.MCPBrokerErrorApprovalContinuationLost},
		{Status: http.StatusServiceUnavailable, Code: harnessv2.MCPBrokerErrorRejected},
	} {
		broker := MCPBrokerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
			return harnessv2.MCPBrokerCallResponse{}, failure
		})
		session, endpoint := newTestMCPProxySession(t, broker, false)
		now := time.Now().UTC()
		authorization, lease := testMCPAuthorization(t, session.fence, now, false)
		if err := session.activate(t.Context(), authorization, lease, now); err != nil {
			t.Fatal(err)
		}
		if err := session.markRunning(authorization.PromptID, now); err != nil {
			t.Fatal(err)
		}
		failed := decodeMCPResponse(t, doMCPRequest(t, endpoint, "credential", `{"jsonrpc":"2.0","id":"failed","method":"tools/call","params":{"name":"lookup","arguments":{}}}`))
		if failed.Error == nil || failed.Error.Code != -32002 || failed.Result != nil {
			t.Fatalf("outcome-unknown broker failure %#v = %#v, want JSON-RPC -32002 rather than a refusal", failure, failed)
		}
		if !strings.Contains(failed.Error.Message, string(failure.Code)) || !strings.Contains(failed.Error.Message, "may have run") {
			t.Fatalf("outcome-unknown broker failure message = %q, want its code and an outcome-unknown warning", failed.Error.Message)
		}
	}
}

func TestMCPProxyReportsInvalidBrokerResponsesAsOutcomeUnknown(t *testing.T) {
	broker := MCPBrokerFunc(func(_ context.Context, request harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
		return harnessv2.MCPBrokerCallResponse{Protocol: harnessv2.ProtocolVersion, CallID: "other-call", Result: json.RawMessage(`{"ok":true}`)}, nil
	})
	session, endpoint := newTestMCPProxySession(t, broker, false)
	now := time.Now().UTC()
	authorization, lease := testMCPAuthorization(t, session.fence, now, false)
	if err := session.activate(t.Context(), authorization, lease, now); err != nil {
		t.Fatal(err)
	}
	if err := session.markRunning(authorization.PromptID, now); err != nil {
		t.Fatal(err)
	}
	failed := decodeMCPResponse(t, doMCPRequest(t, endpoint, "credential", `{"jsonrpc":"2.0","id":"invalid","method":"tools/call","params":{"name":"lookup","arguments":{}}}`))
	if failed.Error == nil || failed.Error.Code != -32002 ||
		!strings.Contains(failed.Error.Message, string(harnessv2.MCPBrokerErrorInvalidResponse)) || !strings.Contains(failed.Error.Message, "may have run") {
		t.Fatalf("invalid broker response = %#v, want -32002 naming broker_invalid_response with an outcome-unknown warning", failed)
	}
}

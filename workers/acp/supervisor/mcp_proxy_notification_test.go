package supervisor

import (
	"context"
	"io"
	"net/http"
	"testing"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestMCPProxyAcceptsNotificationsWithoutAReply(t *testing.T) {
	broker := MCPBrokerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) (harnessv2.MCPBrokerCallResponse, error) {
		t.Error("a notification reached the broker")
		return harnessv2.MCPBrokerCallResponse{}, nil
	})
	_, server := newTestMCPProxySession(t, broker, false)
	for _, method := range []string{"notifications/initialized", "notifications/cancelled", "notifications/roots/list_changed"} {
		response := doMCPRequest(t, server, "credential", `{"jsonrpc":"2.0","method":"`+method+`","params":{"requestId":"call-1"}}`)
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusAccepted || len(body) != 0 {
			t.Errorf("%s = HTTP %d %q, want 202 without a body", method, response.StatusCode, body)
		}
	}
}

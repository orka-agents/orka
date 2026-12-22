/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package llm

import (
	"context"
	"net/http"
	"testing"
)

func TestControllerRelayTransportIgnoresProcessProxy(t *testing.T) {
	client, err := NewControllerRelayHTTPClient("https://example.openai.azure.com", &ControllerRelay{
		URL: "http://orka.orka-system.svc:8080/internal/v1/tasks/default/task-1/providers/primary",
		Token: func(context.Context) (string, error) {
			return "worker-sa-token", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	relay, ok := client.Transport.(*relayTransport)
	if !ok {
		t.Fatalf("relay client transport = %T, want *relayTransport", client.Transport)
	}
	base, ok := relay.base.(*http.Transport)
	if !ok {
		t.Fatalf("relay base transport = %T, want *http.Transport", relay.base)
	}
	if base.Proxy != nil {
		t.Fatal("relay base transport consults a proxy, want direct connections to the controller")
	}
	shared, ok := SharedHTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("shared transport = %T, want *http.Transport", SharedHTTPClient().Transport)
	}
	if base.ResponseHeaderTimeout != shared.ResponseHeaderTimeout {
		t.Fatalf("relay ResponseHeaderTimeout = %s, want %s", base.ResponseHeaderTimeout, shared.ResponseHeaderTimeout)
	}
	if shared.Proxy == nil {
		t.Fatal("shared provider transport stopped honoring proxy settings")
	}
}

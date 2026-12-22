/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package contexttoken

import (
	"context"
	"testing"

	"github.com/orka-agents/orka/internal/tokenexchange"
)

type capturingExchanger struct {
	request tokenexchange.Request
}

func (c *capturingExchanger) Exchange(_ context.Context, req tokenexchange.Request) (tokenexchange.Result, error) {
	c.request = req
	return tokenexchange.Result{AccessToken: "exchanged"}, nil
}

func TestTTSClientPassesDisableProxyToTokenExchange(t *testing.T) {
	for _, disable := range []bool{false, true} {
		client, err := NewTTSClient(TTSConfig{
			Endpoint:     "https://tts.example.test/token",
			TokenSource:  TTSTokenSourceIncoming,
			DisableProxy: disable,
		})
		if err != nil {
			t.Fatalf("NewTTSClient() error = %v", err)
		}
		exchanger := &capturingExchanger{}
		client.exchanger = exchanger
		if _, err := client.Exchange(context.Background(), ExchangeRequest{SubjectToken: "subject", Scope: "tools:call"}); err != nil {
			t.Fatalf("Exchange() error = %v", err)
		}
		if exchanger.request.DisableProxy != disable {
			t.Fatalf("token exchange DisableProxy = %v, want %v", exchanger.request.DisableProxy, disable)
		}
	}
}

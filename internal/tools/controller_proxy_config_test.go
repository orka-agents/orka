/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"testing"

	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestChildTransactionTokenExchangeConfigDisablesProxy(t *testing.T) {
	t.Setenv(workerenv.ContextTokenTTSEndpoint, "https://tts.example.test/token")
	t.Setenv(workerenv.ContextTokenTTSTokenSource, contexttoken.TTSTokenSourceIncoming)
	t.Setenv(workerenv.ContextTokenChildScope, "agents:run")

	config, enabled, err := childTransactionTokenExchangeConfig()
	if err != nil || !enabled {
		t.Fatalf("childTransactionTokenExchangeConfig() = enabled %v, err %v", enabled, err)
	}
	if !config.DisableProxy {
		t.Fatal("child token exchange config consults the process proxy, want direct connections")
	}
}

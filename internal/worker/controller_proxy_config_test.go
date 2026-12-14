/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package worker

import (
	"testing"

	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestToolExecutorEnvTokenExchangeConfigDisablesProxy(t *testing.T) {
	t.Setenv(workerenv.ContextTokenTTSEndpoint, "https://tts.example.test/token")
	t.Setenv(workerenv.ContextTokenTTSTokenSource, contexttoken.TTSTokenSourceIncoming)

	config, _, _, err := (&ToolExecutor{}).toolTransactionExchangeConfig()
	if err != nil {
		t.Fatalf("toolTransactionExchangeConfig() error = %v", err)
	}
	if !config.DisableProxy {
		t.Fatal("worker token exchange config consults the process proxy, want direct connections")
	}
}

func TestOutboundTTSClientKeyIncludesDisableProxy(t *testing.T) {
	config := contexttoken.TTSConfig{Endpoint: "https://tts.example.test/token", TokenSource: contexttoken.TTSTokenSourceIncoming}
	direct := config
	direct.DisableProxy = true
	if outboundTTSClientKey(config) == outboundTTSClientKey(direct) {
		t.Fatal("token exchange client cache key ignores DisableProxy")
	}
}

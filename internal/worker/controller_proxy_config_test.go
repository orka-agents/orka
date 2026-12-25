/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package worker

import (
	"testing"

	"github.com/orka-agents/orka/internal/contexttoken"
)

func TestOutboundTTSClientKeyIncludesDisableProxy(t *testing.T) {
	config := contexttoken.TTSConfig{Endpoint: "https://tts.example.test/token", TokenSource: contexttoken.TTSTokenSourceIncoming}
	direct := config
	direct.DisableProxy = true
	if outboundTTSClientKey(config) == outboundTTSClientKey(direct) {
		t.Fatal("token exchange client cache key ignores DisableProxy")
	}
}

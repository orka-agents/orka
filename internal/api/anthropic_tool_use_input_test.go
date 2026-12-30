package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/llm"
)

func TestAnthropicToolUseAlwaysCarriesAnInputObject(t *testing.T) {
	t.Parallel()
	for _, arguments := range []string{"", " "} {
		response := convertToAnthropicResponse(&llm.CompletionResponse{
			ToolCalls: []llm.ToolCall{{ID: "call-1", Name: "list_agents", Arguments: json.RawMessage(arguments)}},
		}, "gpt-4o", oaiStopReasonToolUse)
		encoded, err := json.Marshal(response)
		require.NoError(t, err)
		require.Contains(t, string(encoded), `"input":{}`)
	}
}

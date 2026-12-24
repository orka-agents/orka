package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/llm"
)

func TestToolLoopKeepsShortenedHistoryAfterContextIsTooLong(t *testing.T) {
	t.Parallel()
	history := make([]llm.Message, 0, 40)
	for range 40 {
		history = append(history, llm.Message{Role: chatRoleUser, Content: strings.Repeat("x", 400)})
	}
	provider := &mockAnthropicProvider{
		errors: []error{&llm.ProviderError{StatusCode: http.StatusBadRequest, Message: "context is too long"}},
		responses: []*llm.CompletionResponse{
			nil,
			{Content: "early", StopReason: oaiStopReasonEndTurn},
			{Content: goalStateSentinel + "\ndone", StopReason: oaiStopReasonEndTurn},
		},
	}
	response, err := runNonStreamingToolLoop(t.Context(), provider, &llm.CompletionRequest{Model: "test-model", Messages: history},
		"test-model", ChatConfig{MaxIterations: 5, MaxPrematureEndRetries: 1}, nil)
	require.NoError(t, err)
	require.Contains(t, response.Content, "done")
	require.Len(t, provider.requests, 3)
	require.Less(t, len(provider.requests[1].Messages), len(history))
	require.Less(t, len(provider.requests[2].Messages), len(history))
}

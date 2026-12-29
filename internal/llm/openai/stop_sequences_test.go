package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/llm"
)

func TestChatCompletionsStopSequences(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tt := range []struct {
			name, content, wantReason string
			stop                      []string
			wantSent                  any
		}{
			{name: "sent", content: "Hello", stop: []string{"END", "STOP"}, wantSent: []any{"END", "STOP"}, wantReason: "stop"},
			{name: "unset", content: "Hello", wantReason: "stop"},
			{name: "empty list", content: "Hello", stop: []string{}, wantReason: "stop"},
			{name: "stopped before any text", stop: []string{"END"}, wantSent: []any{"END"}, wantReason: "stop_sequence"},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				bodies := make(chan map[string]any, 1)
				provider := chatTerminalProvider(t, func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						http.Error(w, "invalid fixture request", http.StatusBadRequest)
						return
					}
					bodies <- body
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						chatTerminalDelta(t, w, map[string]any{"content": tt.content}, "stop")
						_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"id":"chat","object":"chat.completion","model":"gpt-4","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, tt.content)
				})
				req := &llm.CompletionRequest{Model: "gpt-4", Messages: []llm.Message{{Role: "user", Content: "hi"}}, StopSequences: tt.stop}
				reason := ""
				if stream {
					chunks, err := provider.Stream(t.Context(), req)
					require.NoError(t, err)
					for chunk := range chunks {
						require.NoError(t, chunk.Error)
						if chunk.Done {
							reason = chunk.StopReason
						}
					}
				} else {
					response, err := provider.Complete(t.Context(), req)
					require.NoError(t, err)
					reason = response.StopReason
				}
				require.Equal(t, tt.wantSent, (<-bodies)["stop"])
				require.Equal(t, tt.wantReason, reason)
			})
		}
	}
}

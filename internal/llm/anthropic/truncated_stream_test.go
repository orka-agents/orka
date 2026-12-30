package anthropic

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/llm/anthropic/anthropictest"
)

const textBlockEvents = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"

func TestStreamReportsTruncatedStream(t *testing.T) {
	provider := newStreamTestProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, messageStartEvent+textBlockEvents)
	})
	chunks, err := provider.Stream(t.Context(), &llm.CompletionRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := readStream(t, chunks, 0)
	if text != "partial" || err == nil || err.Error() != "anthropic stream ended before the message finished" {
		t.Errorf("text = %q, error = %v; want the partial text and the truncation", text, err)
	}
}

func TestRetryProviderReplacesStreamTruncatedBeforeOutput(t *testing.T) {
	var calls atomic.Int32
	provider := newStreamTestProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, messageStartEvent)
			return
		}
		_ = anthropictest.WriteMessage(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	chunks, err := llm.NewRetryProvider(provider).Stream(t.Context(), &llm.CompletionRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if text, err := readStream(t, chunks, 0); text != "done" || err != nil || calls.Load() != 2 {
		t.Errorf("text = %q, error = %v, calls = %d; want the retried reply", text, err, calls.Load())
	}
}

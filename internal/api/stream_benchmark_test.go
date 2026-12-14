package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
)

func BenchmarkCompleteViaStream(b *testing.B) {
	for _, count := range []int{128, 4096} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			provider := streamChunksProvider{chunks: make([]llm.StreamChunk, count+1)}
			for i := range count {
				provider.chunks[i].Content = "word"
			}
			provider.chunks[count] = llm.StreamChunk{Done: true, StopReason: "stop"}
			req := &llm.CompletionRequest{ResponsesInput: true}
			b.ReportAllocs()
			for b.Loop() {
				resp, err := completeViaStream(b.Context(), provider, req)
				if err != nil {
					b.Fatal(err)
				}
				if len(resp.Content) != count*4 || len(resp.OutputItems) != 1 || resp.OutputItems[0].Content != resp.Content {
					b.Fatal("incorrect stream content")
				}
			}
		})
	}
}

func BenchmarkResponsesStreamWriter(b *testing.B) {
	for _, count := range []int{128, 4096} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			w := bufio.NewWriter(io.Discard)
			b.ReportAllocs()
			for b.Loop() {
				stream := responsesStreamWriter{writer: w, response: &ResponsesResponse{}, textIndex: -1}
				for range count {
					if err := stream.text("word"); err != nil {
						b.Fatal(err)
					}
				}
				if err := stream.finishText(completionStatusCompleted); err != nil {
					b.Fatal(err)
				}
				if len(stream.response.Output[0].Content[0].Text) != count*4 {
					b.Fatal("incorrect stream content")
				}
			}
		})
	}
}

func BenchmarkAHPTurnText(b *testing.B) {
	for _, count := range []int{128, 4096} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				emitter := &ahpActionsEmitter{}
				turn := ahpTurn{ctx: b.Context(), emit: emitter}
				for range count {
					turn.text("word")
				}
				if len(emitter.actions) != count+1 || len(turn.reply) != min(4*count, ahpExchangeMax) {
					b.Fatal("incorrect turn output")
				}
			}
		})
	}
}

func BenchmarkResponsesHTTPStream(b *testing.B) {
	const count = 4096
	var upstream bytes.Buffer
	for i := range count {
		fmt.Fprintf(&upstream, "event: response.output_text.delta\ndata: "+`{"type":"response.output_text.delta","item_id":"upstream-message","output_index":0,"content_index":0,"delta":"word","sequence_number":%d}`+"\n\n", i)
	}
	final, err := json.Marshal(responsesFixtureResponse(strings.Repeat("word", count)))
	if err != nil {
		b.Fatal(err)
	}
	fmt.Fprintf(&upstream, "event: response.completed\ndata: "+`{"type":"response.completed","response":%s}`+"\n\n", final)
	_, app := setupResponsesHTTP(b, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(upstream.Bytes())
	})
	b.ReportAllocs()
	for b.Loop() {
		status, body := requestResponses(b, app, `{"model":"fixture/test-model","store":false,"stream":true,"input":"hi"}`, true)
		if status != http.StatusOK || !bytes.Contains(body, []byte("event: response.completed\n")) || bytes.Count(body, []byte("event: response.output_text.delta\n")) != count {
			b.Fatal("incomplete HTTP stream")
		}
	}
}

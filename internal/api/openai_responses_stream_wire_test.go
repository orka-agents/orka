package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesStreamWriterTextDeltaWireFormat(t *testing.T) {
	t.Parallel()
	sink := &bytes.Buffer{}
	stream := responsesStreamWriter{writer: bufio.NewWriter(sink), response: &ResponsesResponse{}, textIndex: -1}
	deltas := []string{"Hello ", `<a href="x">&</a>`, "世界   🐳", "\n"}
	var want strings.Builder
	for _, delta := range deltas {
		before := sink.Len()
		require.NoError(t, stream.text(delta))
		sequence := stream.sequence - 1
		want.WriteString(delta)
		item := stream.response.Output[0]
		payload, err := json.Marshal(map[string]any{
			"type": "response.output_text.delta", "sequence_number": sequence, "item_id": item.ID,
			"output_index": 0, "content_index": 0, "delta": delta, "logprobs": []any{},
		})
		require.NoError(t, err)
		frame := fmt.Sprintf("event: response.output_text.delta\ndata: %s\n\n", payload)
		require.Equal(t, frame, sink.String()[sink.Len()-len(frame):])
		require.Greater(t, sink.Len(), before)
	}
	require.Empty(t, stream.response.Output[0].Content[0].Text)
	require.NoError(t, stream.finishText(completionStatusCompleted))
	require.Equal(t, want.String(), stream.response.Output[0].Content[0].Text)
	require.Contains(t, sink.String(), "event: response.output_text.done\n")
	doneData := sink.String()[strings.Index(sink.String(), "event: response.output_text.done\ndata: ")+len("event: response.output_text.done\ndata: "):]
	var done map[string]any
	require.NoError(t, json.NewDecoder(strings.NewReader(doneData)).Decode(&done))
	require.Equal(t, want.String(), done["text"])
}

func TestResponsesStreamWriterFlushesEveryEvent(t *testing.T) {
	t.Parallel()
	sink := &bytes.Buffer{}
	stream := responsesStreamWriter{writer: bufio.NewWriterSize(sink, 1<<16), response: &ResponsesResponse{}, textIndex: -1}
	for i := range 5 {
		require.NoError(t, stream.text("x"))
		require.True(t, strings.HasSuffix(sink.String(), "\n\n"))
		require.Equal(t, i+1, strings.Count(sink.String(), "event: response.output_text.delta\n"))
	}
}

func TestResponsesStreamWriterFailKeepsPartialText(t *testing.T) {
	t.Parallel()
	sink := &bytes.Buffer{}
	stream := responsesStreamWriter{writer: bufio.NewWriter(sink), response: &ResponsesResponse{}, textIndex: -1}
	require.NoError(t, stream.text("partial "))
	require.NoError(t, stream.text("answer"))
	stream.fail()
	require.Equal(t, "failed", stream.response.Status)
	item := stream.response.Output[0]
	require.Equal(t, responsesStatusIncomplete, item.Status)
	require.Equal(t, "partial answer", item.Content[0].Text)
	require.Contains(t, sink.String(), `"text":"partial answer"`)
	require.Contains(t, sink.String(), "event: response.failed\n")
}

func TestResponsesStreamWriterEncodeFailureWritesNothing(t *testing.T) {
	t.Parallel()
	sink := &bytes.Buffer{}
	stream := responsesStreamWriter{writer: bufio.NewWriter(sink), response: &ResponsesResponse{}, textIndex: -1}
	require.Error(t, stream.event("response.created", map[string]any{"bad": make(chan int)}))
	require.NoError(t, stream.writer.Flush())
	require.Zero(t, sink.Len())
	require.NoError(t, stream.event("response.created", map[string]any{"ok": true}))
	require.Equal(t, "event: response.created\ndata: {\"ok\":true,\"sequence_number\":1,\"type\":\"response.created\"}\n\n", sink.String())
}

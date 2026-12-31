package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/llm"
)

func streamedData(t *testing.T, handler fiber.Handler) []string {
	t.Helper()
	app := fiber.New()
	app.Post("/test", handler)
	response, err := app.Test(httptest.NewRequest(http.MethodPost, "/test", nil))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var data []string
	for line := range strings.SplitSeq(string(body), "\n") {
		if value, ok := strings.CutPrefix(line, "data: "); ok {
			data = append(data, value)
		}
	}
	return data
}

func TestOpenAICoordinatorStreamEndsWithUsage(t *testing.T) {
	t.Parallel()
	handler, _ := setupTestOpenAIHandler()
	provider := &oaiMockProvider{resp: &llm.CompletionResponse{
		Content: goalStateSentinel + "\nDone", StopReason: oaiStopReasonEndTurn, InputTokens: 13, OutputTokens: 5,
	}}
	data := streamedData(t, func(c fiber.Ctx) error {
		return handler.handleStreamingToolLoop(c, t.Context(), provider, &llm.CompletionRequest{Model: "test-model"},
			"completion-1", "test-model", 1700000000, &StreamOptions{IncludeUsage: true}, nil)
	})
	require.GreaterOrEqual(t, len(data), 3)
	require.Equal(t, "[DONE]", data[len(data)-1])
	var finish, usage OAIResponse
	require.NoError(t, json.Unmarshal([]byte(data[len(data)-3]), &finish))
	require.NoError(t, json.Unmarshal([]byte(data[len(data)-2]), &usage))
	require.Len(t, finish.Choices, 1)
	require.Equal(t, new("stop"), finish.Choices[0].FinishReason)
	require.Nil(t, finish.Usage)
	require.Equal(t, []OAIChoice{}, usage.Choices)
	require.Equal(t, &OAIUsage{PromptTokens: 13, CompletionTokens: 5, TotalTokens: 18}, usage.Usage)
}

func TestOpenAIStreamKeepsParallelToolCallsApartAndEndsWithUsage(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCall{
		{ID: "call-1", Name: "first", Arguments: json.RawMessage(`{"a":1}`)},
		{ID: "call-2", Name: "second", Arguments: json.RawMessage(`{"b":2}`)},
	}
	for name, provider := range map[string]*mockAnthropicProvider{
		"live": {streamChunks: []llm.StreamChunk{
			{Content: "hello"}, {ToolCall: &calls[0]}, {ToolCall: &calls[1]},
			{Done: true, StopReason: oaiStopReasonToolUse, InputTokens: 13, OutputTokens: 5},
		}},
		"fallback": {streamErr: errors.New("stream unavailable"), responses: []*llm.CompletionResponse{
			{Content: "hello", ToolCalls: calls, StopReason: oaiStopReasonToolUse, InputTokens: 13, OutputTokens: 5},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			handler, _ := setupTestOpenAIHandler()
			data := streamedData(t, func(c fiber.Ctx) error {
				return handler.handleStreamingCompletion(c, context.Background(), provider, &llm.CompletionRequest{Model: "test-model"},
					"completion-1", "test-model", 1700000000, &StreamOptions{IncludeUsage: true})
			})
			require.Equal(t, "[DONE]", data[len(data)-1])

			type toolCall struct{ id, name, arguments string }
			var content, finish string
			tools := map[int]toolCall{}
			usageTokens := 0
			for i, raw := range data[:len(data)-1] {
				var chunk struct {
					Choices []struct {
						Delta struct {
							Role      string `json:"role"`
							Content   string `json:"content"`
							ToolCalls []struct {
								Index    int    `json:"index"`
								ID       string `json:"id"`
								Function struct {
									Name      string `json:"name"`
									Arguments string `json:"arguments"`
								} `json:"function"`
							} `json:"tool_calls"`
						} `json:"delta"`
						FinishReason *string `json:"finish_reason"`
					} `json:"choices"`
					Usage *struct {
						TotalTokens int `json:"total_tokens"`
					} `json:"usage"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &chunk), raw)
				if chunk.Usage != nil {
					require.NotEmpty(t, finish, "usage arrived before the finish reason")
					usageTokens = chunk.Usage.TotalTokens
				}
				for _, choice := range chunk.Choices {
					require.Empty(t, finish, "choice arrived after the finish reason")
					if i == 0 {
						require.Equal(t, "assistant", choice.Delta.Role)
					}
					content += choice.Delta.Content
					for _, call := range choice.Delta.ToolCalls {
						merged := tools[call.Index]
						merged.id += call.ID
						merged.name += call.Function.Name
						merged.arguments += call.Function.Arguments
						tools[call.Index] = merged
					}
					if choice.FinishReason != nil {
						finish = *choice.FinishReason
					}
				}
			}
			require.Equal(t, "hello", content)
			require.Equal(t, map[int]toolCall{0: {"call-1", "first", `{"a":1}`}, 1: {"call-2", "second", `{"b":2}`}}, tools)
			require.Equal(t, "tool_calls", finish)
			require.Equal(t, 18, usageTokens)
		})
	}
}

func TestAnthropicStreamClosesEveryBlockAndTheMessage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		maxDuration time.Duration
		responses   []*llm.CompletionResponse
		minBlocks   int
		wantText    string
	}{
		{name: "tool turn then report", maxDuration: time.Minute, minBlocks: 2, wantText: "final report", responses: []*llm.CompletionResponse{
			{Content: "calling a tool", StopReason: oaiStopReasonToolUse, ToolCalls: []llm.ToolCall{{ID: "call-1", Name: "not_offered", Arguments: json.RawMessage(`{}`)}}},
			{Content: goalStateSentinel + "\nfinal report", StopReason: oaiStopReasonEndTurn},
		}},
		{name: "out of time", maxDuration: time.Nanosecond, minBlocks: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler, _ := setupTestAnthropicHandler()
			handler.config.MaxDuration = tt.maxDuration
			provider := &mockAnthropicProvider{streamErr: errors.New("stream unavailable"), responses: tt.responses}
			data := streamedData(t, func(c fiber.Ctx) error {
				request := &llm.CompletionRequest{Model: "test-model", Messages: []llm.Message{{Role: chatRoleUser, Content: "hello"}}}
				return handler.handleStreamingMessages(c, context.Background(), provider, request, "test-model", nil)
			})

			var text string
			var outer []string
			blocks, open := 0, false
			for _, raw := range data {
				var event struct {
					Type  string `json:"type"`
					Index int    `json:"index"`
					Delta struct {
						Text string `json:"text"`
					} `json:"delta"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &event), raw)
				switch event.Type {
				case "content_block_start":
					require.False(t, open, "block started inside another block")
					require.Equal(t, blocks, event.Index)
					open = true
				case "content_block_delta":
					require.True(t, open, "delta outside a block")
					require.Equal(t, blocks, event.Index)
					text += event.Delta.Text
				case "content_block_stop":
					require.True(t, open, "stop without a block")
					require.Equal(t, blocks, event.Index)
					open = false
					blocks++
				case "ping":
				default:
					require.False(t, open, "%s inside a block", event.Type)
					outer = append(outer, event.Type)
				}
			}
			require.Equal(t, []string{"message_start", "message_delta", "message_stop"}, outer)
			require.GreaterOrEqual(t, blocks, tt.minBlocks)
			require.NotEmpty(t, text)
			require.Contains(t, text, tt.wantText)
		})
	}
}

func TestAnthropicStreamEventsCarryRequiredBlockFields(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCall{
		{ID: "tool-1", Name: "search", Arguments: json.RawMessage(`{"q":"x"}`)},
		{ID: "tool-2", Name: "refresh"},
	}
	text := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		`{"type":"content_block_stop","index":0}`,
	}
	tools := func(first int) []string {
		return []string{
			fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"tool-1","name":"search","input":{}}}`, first),
			fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"x\"}"}}`, first),
			fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, first),
			fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"tool-2","name":"refresh","input":{}}}`, first+1),
			fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":""}}`, first+1),
			fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, first+1),
		}
	}
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{name: "text then tools", content: "hello", want: append(slices.Clone(text), tools(1)...)},
		{name: "tools only", want: tools(0)},
	} {
		chunks := []llm.StreamChunk{{Content: tt.content}, {ToolCall: &calls[0]}, {ToolCall: &calls[1]}, {Done: true, StopReason: oaiStopReasonToolUse}}
		for source, provider := range map[string]*mockAnthropicProvider{
			"live": {streamChunks: chunks},
			"fallback": {streamErr: errors.New("stream unavailable"), responses: []*llm.CompletionResponse{
				{Content: tt.content, ToolCalls: calls, StopReason: oaiStopReasonToolUse},
			}},
		} {
			t.Run(tt.name+"/"+source, func(t *testing.T) {
				t.Parallel()
				handler, _ := setupTestAnthropicHandler()
				data := streamedData(t, func(c fiber.Ctx) error {
					return handler.handleStreamingProxy(c, context.Background(), provider, &llm.CompletionRequest{Model: "test-model"}, "test-model")
				})
				require.Len(t, data, len(tt.want)+3)
				require.Contains(t, data[0], `"type":"message_start"`)
				for i, want := range tt.want {
					require.JSONEq(t, want, data[i+1])
				}
				require.JSONEq(t, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":0}}`, data[len(data)-2])
				require.JSONEq(t, `{"type":"message_stop"}`, data[len(data)-1])
			})
		}
	}
}

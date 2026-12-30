package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/workers/common"
)

func TestContextOverflowKeepsRecentToolCallsWithLargeArguments(t *testing.T) {
	const calls = 8
	messages := make([]llm.Message, 0, 1+2*calls)
	messages = append(messages, llm.Message{Role: roleUser, Content: "write the files"})
	for i := range calls {
		id := fmt.Sprintf("call-%d", i)
		messages = append(messages,
			llm.Message{Role: roleAssistant, ToolCalls: []llm.ToolCall{{
				ID: id, Name: "file_write", Arguments: json.RawMessage(`{"content":"` + strings.Repeat("x", 4000) + `"}`),
			}}},
			llm.Message{Role: roleTool, ToolCallID: id, Content: "ok"},
		)
	}
	provider := &mockProvider{
		errs:      []error{&llm.ProviderError{StatusCode: http.StatusBadRequest, Message: "context window too long"}},
		responses: []*llm.CompletionResponse{{Content: "ok", StopReason: "end_turn"}},
	}
	_, kept, err := completeWithTruncation(
		t.Context(), provider, &llm.CompletionRequest{Messages: messages}, messages, common.NewFakeEventRecorder(), 0,
	)
	if err != nil {
		t.Fatalf("completeWithTruncation() error = %v", err)
	}
	if len(kept) >= len(messages) || len(kept) < 3 || kept[len(kept)-1].ToolCallID != "call-7" {
		t.Fatalf("kept %d of %d messages; want the recent tool calls that fit half the context", len(kept), len(messages))
	}
}

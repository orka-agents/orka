/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package anthropic

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
)

const multiKeySchema = `{"type":"object","description":"A reviewed value.",` +
	`"$defs":{"precise":{"type":"number","maximum":9007199254740993}},` +
	`"properties":{"value":{"$ref":"#/$defs/precise"},"note":{"type":"string"}},` +
	`"required":["value"],"additionalProperties":false,"title":"Reviewed"}`

func cacheTestTools() []llm.Tool {
	return []llm.Tool{
		{Name: "web_search", Description: "Search the web", Parameters: json.RawMessage(multiKeySchema)},
		{Name: "code_exec", Description: "Run code", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}`)},
		{Name: "file_read", Description: "Read a file", Parameters: json.RawMessage(`{"properties":{"path":{"type":"string"}},"required":["path"],"type":"object"}`)},
	}
}

func cacheTestRequest(tools []llm.Tool) *llm.CompletionRequest {
	return &llm.CompletionRequest{
		Model:        "claude-sonnet-4-6",
		SystemPrompt: "Static orchestrator instructions.",
		Messages:     []llm.Message{{Role: "user", Content: "Turn 1"}},
		Tools:        tools,
	}
}

func marshalParams(t testing.TB, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func TestBuildRequestParamsSerializesIdenticalInputIdentically(t *testing.T) {
	req := cacheTestRequest(cacheTestTools())
	first := marshalParams(t, buildRequestParams(req))
	for i := range 200 {
		if got := marshalParams(t, buildRequestParams(req)); !bytes.Equal(got, first) {
			t.Fatalf("serialization %d differs from the first:\nfirst %s\ngot   %s", i, first, got)
		}
	}
}

func TestBuildRequestParamsIgnoresToolOrder(t *testing.T) {
	tools := cacheTestTools()
	want := marshalParams(t, buildRequestParams(cacheTestRequest(tools)))
	for _, order := range [][]int{{1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		permuted := make([]llm.Tool, 0, len(order))
		for _, i := range order {
			permuted = append(permuted, tools[i])
		}
		before := slices.Clone(permuted)
		if got := marshalParams(t, buildRequestParams(cacheTestRequest(permuted))); !bytes.Equal(got, want) {
			t.Fatalf("order %v changed the request:\nwant %s\ngot  %s", order, want, got)
		}
		if !slices.EqualFunc(permuted, before, func(a, b llm.Tool) bool { return a.Name == b.Name }) {
			t.Fatalf("order %v: buildRequestParams reordered the caller's tools", order)
		}
	}
}

func TestBuildToolParamsCanonicalInputSchema(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		want   string
	}{
		{
			name:   "sorts top-level keys and keeps values verbatim",
			schema: `{"type":"object","required":["q"],"properties":{"q":{"type":"string","maxLength":9007199254740993}}}`,
			want:   `{"properties":{"q":{"type":"string","maxLength":9007199254740993}},"required":["q"],"type":"object"}`,
		},
		{
			name:   "adds a missing type",
			schema: `{"properties":{}}`,
			want:   `{"properties":{},"type":"object"}`,
		},
		{name: "empty schema", schema: ``, want: `{"type":"object"}`},
		{name: "empty object", schema: `{}`, want: `{"type":"object"}`},
		{name: "null schema", schema: `null`, want: `{"type":"object"}`},
		{name: "invalid schema", schema: `[1]`, want: `{"type":"object"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := marshalParams(t, buildToolParams([]llm.Tool{{Name: "tool", Parameters: json.RawMessage(tc.schema)}}))
			var wire []struct {
				InputSchema json.RawMessage `json:"input_schema"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				t.Fatalf("unmarshal tools: %v", err)
			}
			if len(wire) != 1 || string(wire[0].InputSchema) != tc.want {
				t.Fatalf("input_schema = %s, want %s", raw, tc.want)
			}
		})
	}
}

func TestBuildRequestParamsCacheBreakpoints(t *testing.T) {
	const prefix = "coordinator instructions\n\n"
	for _, tc := range []struct {
		name       string
		req        llm.CompletionRequest
		wantSystem []string
	}{
		{
			name:       "stable prefix and client prompt",
			req:        llm.CompletionRequest{SystemPrompt: prefix + "client prompt", SystemPromptStable: len(prefix)},
			wantSystem: []string{prefix, "client prompt"},
		},
		{
			name:       "empty client prompt",
			req:        llm.CompletionRequest{SystemPrompt: prefix, SystemPromptStable: len(prefix)},
			wantSystem: []string{prefix},
		},
		{
			name:       "whitespace-only client prompt",
			req:        llm.CompletionRequest{SystemPrompt: prefix + " \n\t ", SystemPromptStable: len(prefix)},
			wantSystem: []string{prefix},
		},
		{
			name:       "whitespace-only system prompt",
			req:        llm.CompletionRequest{SystemPrompt: " \n "},
			wantSystem: nil,
		},
		{
			name: "responses input system messages",
			req: llm.CompletionRequest{
				SystemPrompt: prefix + "client prompt", SystemPromptStable: len(prefix), ResponsesInput: true,
				Messages: []llm.Message{
					{Role: "system", Content: "first"},
					{Role: "system", Content: "  "},
					{Role: "system", Content: "second"},
				},
			},
			wantSystem: []string{prefix, "client prompt", "first", "second"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.Model = "claude-sonnet-4-6"
			req.Tools = cacheTestTools()
			req.Messages = append(req.Messages, llm.Message{Role: "user", Content: "Turn 1"})
			params := buildRequestParams(&req)

			gotSystem := make([]string, 0, len(params.System))
			for _, block := range params.System {
				gotSystem = append(gotSystem, block.Text)
			}
			if !slices.Equal(gotSystem, tc.wantSystem) {
				t.Fatalf("system blocks = %q, want %q", gotSystem, tc.wantSystem)
			}

			want := 1
			if n := len(params.System); n > 0 {
				want += min(n, 2)
				for i := range params.System {
					wantMark := 0
					if i == 0 || i == n-1 {
						wantMark = 1
					}
					if got := cacheMarks(t, params.System[i]); got != wantMark {
						t.Errorf("system block %d has %d cache_control, want %d", i, got, wantMark)
					}
				}
			}
			if got := cacheMarks(t, params.Tools); got != 0 {
				t.Errorf("tools carry %d cache_control, want 0", got)
			}
			if got := cacheMarks(t, params.Messages[len(params.Messages)-1]); got != 1 {
				t.Errorf("last message has %d cache_control, want 1", got)
			}
			if got := cacheMarks(t, params); got != want || got > 3 {
				t.Fatalf("cache_control count = %d, want %d and at most 3", got, want)
			}
		})
	}
}

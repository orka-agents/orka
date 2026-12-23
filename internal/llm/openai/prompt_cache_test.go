/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
)

func TestToolConvertersSortToolsByName(t *testing.T) {
	tools := []llm.Tool{
		{Name: "web_search", Description: "Search web", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)},
		{Name: "code_exec", Description: "Run code", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`)},
		{Name: "file_read", Description: "Read file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
	}
	permuted := []llm.Tool{tools[2], tools[0], tools[1]}

	for name, convert := range map[string]func([]llm.Tool) any{
		"chat":      func(tools []llm.Tool) any { return convertChatTools(tools) },
		"responses": func(tools []llm.Tool) any { return convertResponsesTools(tools) },
	} {
		a, err := json.Marshal(convert(tools))
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		b, err := json.Marshal(convert(permuted))
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("%s: tool payloads differ across permutations:\n%s\n%s", name, a, b)
		}
		code, file, web := strings.Index(string(a), `"code_exec"`), strings.Index(string(a), `"file_read"`), strings.Index(string(a), `"web_search"`)
		if code < 0 || code > file || file > web {
			t.Fatalf("%s: tools not sorted by name: %s", name, a)
		}
	}
}

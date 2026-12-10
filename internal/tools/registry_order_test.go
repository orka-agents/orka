/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"slices"
	"testing"
)

func TestToLLMToolsSortsAndDeduplicates(t *testing.T) {
	reg := NewRegistry()
	reg.Register(NewWebSearchTool())
	reg.Register(NewCodeExecTool())
	reg.Register(NewFileReadTool())
	reg.Register(NewFileWriteTool())
	reg.Register(NewWebFetchTool())

	names := []string{"web_search", "code_exec", "unknown", "file_read", "web_fetch", "code_exec", "file_write", "web_search"}
	before := slices.Clone(names)
	want := []string{"code_exec", "file_read", "file_write", "web_fetch", "web_search"}

	got := make([]string, 0, len(want))
	for _, tool := range reg.ToLLMTools(names) {
		got = append(got, tool.Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ToLLMTools() = %v, want %v", got, want)
	}
	if !slices.Equal(names, before) {
		t.Fatalf("ToLLMTools reordered its input to %v", names)
	}
}

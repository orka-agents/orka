/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package llm

import (
	"encoding/json"
	"slices"
	"testing"
)

func toolNames(tools []Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestCanonicalizeToolsSortsByNameWithoutMutatingInput(t *testing.T) {
	input := []Tool{
		{Name: "web_search", Description: "Search"},
		{Name: "code_exec", Description: "first", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "file_read", Description: "Read"},
		{Name: "code_exec", Description: "second"},
	}
	before := slices.Clone(input)

	got := CanonicalizeTools(input)

	if want := []string{"code_exec", "code_exec", "file_read", "web_search"}; !slices.Equal(toolNames(got), want) {
		t.Fatalf("names = %v, want %v", toolNames(got), want)
	}
	if got[0].Description != "first" || got[1].Description != "second" {
		t.Fatalf("equal names lost their input order: %+v", got[:2])
	}
	if !slices.Equal(toolNames(input), toolNames(before)) {
		t.Fatalf("input reordered to %v", toolNames(input))
	}
	for _, order := range [][]int{{2, 0, 1, 3}, {3, 2, 1, 0}} {
		permuted := make([]Tool, 0, len(order))
		for _, i := range order {
			permuted = append(permuted, input[i])
		}
		if names := toolNames(CanonicalizeTools(permuted)); !slices.Equal(names, toolNames(got)) {
			t.Fatalf("order %v canonicalized to %v, want %v", order, names, toolNames(got))
		}
	}
}

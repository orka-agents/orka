package sqlite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func TestFoldASCIIFoldsOnlyASCIILetters(t *testing.T) {
	for in, want := range map[string]string{
		"":              "",
		"already lower": "already lower",
		"MiXeD 123":     "mixed 123",
		"Ärger im BÜRO": "Ärger im bÜro",
		"İSTANBUL":      "İstanbul",
		"ǅ":             "ǅ",
	} {
		require.Equal(t, want, foldASCII(in), in)
		require.Len(t, foldASCII(in), len(in), "folding never changes the byte length")
	}
}

func TestMemoryTagsFoldASCIIOnly(t *testing.T) {
	s := setupTestStore(t)
	ctx := context.Background()

	memory := &store.Memory{Namespace: "ns-tags", Source: "task", Content: "note", Tags: []string{"Ärger", "OPS", "ops"}}
	require.NoError(t, s.CreateMemory(ctx, memory))
	got, err := s.GetMemory(ctx, "ns-tags", memory.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"Ärger", "ops"}, got.Tags)

	for tag, want := range map[string]int{"Ärger": 1, "ÄRGER": 1, "ärger": 0, "Ops": 1} {
		listed, err := s.ListMemories(ctx, store.MemoryFilter{Namespace: "ns-tags", Tags: []string{tag}})
		require.NoError(t, err)
		require.Len(t, listed, want, tag)
	}

	legacy := &store.Memory{Namespace: "ns-tags", Source: "task", Content: "legacy"}
	require.NoError(t, s.CreateMemory(ctx, legacy))
	_, err = s.db.ExecContext(ctx, `UPDATE memories SET tags_json = ? WHERE id = ?`, `["ärger"]`, legacy.ID)
	require.NoError(t, err)
	listed, err := s.ListMemories(ctx, store.MemoryFilter{Namespace: "ns-tags", Tags: []string{"ärger"}})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, legacy.ID, listed[0].ID)
}

func TestSearchTranscriptMatchesAcrossU0000(t *testing.T) {
	s := setupTestStore(t)
	require.NoError(t, s.CreateSession(t.Context(), &store.SessionRecord{
		Namespace: "default", Name: "session", SessionType: "task",
	}))
	require.NoError(t, s.AppendMessages(t.Context(), "default", "session", []store.SessionMessage{
		{ID: "nul", Order: 1, Role: "user", Content: "prefix\x00Tail token"},
		{ID: "plain", Order: 2, Role: "user", Content: "suffix-foo"},
	}))

	for query, want := range map[string][]string{
		"tail token": {"nul"},
		"foo\x00bar": nil,
		"foo":        {"plain"},
		"x\x00t":     {"nul"},
	} {
		results, err := s.SearchTranscript(t.Context(), store.TranscriptSearchFilter{
			Namespace: "default", SessionName: "session", Query: query,
		})
		require.NoError(t, err)
		var got []string
		for _, result := range results {
			got = append(got, result.StableMessageID)
		}
		require.Equal(t, want, got, "%q", query)
	}
}

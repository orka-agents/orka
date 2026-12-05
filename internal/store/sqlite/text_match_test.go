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

func TestContainsPatternMatchesLiterally(t *testing.T) {
	require.Equal(t, `%100\% a\_b \\x%`, containsPattern(`100% A_B \x`))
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

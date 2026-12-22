package storagetest

import (
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const textTenant = "tenant-text"

func runTextRules(t *testing.T, newProvider StateFactory) {
	t.Run("U+0000 is kept or refused, never truncated", func(t *testing.T) {
		p, ctx := newProvider(t), t.Context()
		from := "sender\x00tail"
		err := p.SendMessage(ctx, &storagev1.Message{Namespace: textTenant, FromTask: from, ToTask: "peer",
			ParentTask: "parent", Content: "hello"})
		messages, listErr := p.ListUnreadMessages(ctx, textTenant, "peer", "parent", 0)
		require.NoError(t, listErr)
		requireKeptOrRefused(t, err, len(messages), func() string { return messages[0].FromTask }, from,
			"a message's sender")

		agent := "agent\x00tail"
		err = p.CreateMemory(ctx, &storagev1.Memory{ID: "mem-nul", Namespace: textTenant, AgentName: agent,
			Source: "task", Content: "a memory"})
		stored, getErr := p.GetMemory(ctx, textTenant, "mem-nul")
		count := 0
		if getErr == nil {
			count = 1
		} else {
			require.ErrorIs(t, getErr, storagev1.ErrNotFound)
		}
		requireKeptOrRefused(t, err, count, func() string { return stored.AgentName }, agent, "a memory's agent name")
	})

	t.Run("matching folds ASCII letters only and is literal", func(t *testing.T) {
		p, ctx := newProvider(t), t.Context()
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

		for i, memory := range []storagev1.Memory{
			{ID: "mem-umlaut", Content: "Ärger im Büro", Tags: []string{"Ärger", "Ops"}},
			{ID: "mem-percent", Content: "100% done"},
			{ID: "mem-digits", Content: "1000 done"},
			{ID: "mem-underscore", Content: "a_b"},
			{ID: "mem-letter", Content: "axb"},
		} {
			memory.Namespace, memory.Source = textTenant, "task"
			memory.CreatedAt, memory.UpdatedAt = at.Add(time.Duration(i)*time.Minute), at.Add(time.Duration(i)*time.Minute)
			require.NoError(t, p.CreateMemory(ctx, &memory))
		}
		for name, tc := range map[string]struct {
			filter storagev1.MemoryFilter
			want   []string
		}{
			"exact non-ASCII text":                    {storagev1.MemoryFilter{Query: "Ärger"}, []string{"mem-umlaut"}},
			"ASCII letters fold":                      {storagev1.MemoryFilter{Query: "BüRO"}, []string{"mem-umlaut"}},
			"a non-ASCII capital matches only itself": {storagev1.MemoryFilter{Query: "ärger"}, nil},
			"a non-ASCII letter does not fold":        {storagev1.MemoryFilter{Query: "BÜRO"}, nil},
			"query matches a tag":                     {storagev1.MemoryFilter{Query: "OPS"}, []string{"mem-umlaut"}},
			"% is literal":                            {storagev1.MemoryFilter{Query: "100%"}, []string{"mem-percent"}},
			"_ is literal":                            {storagev1.MemoryFilter{Query: "a_b"}, []string{"mem-underscore"}},
			"a tag matches itself":                    {storagev1.MemoryFilter{Tags: []string{"Ärger"}}, []string{"mem-umlaut"}},
			"a tag folds ASCII letters":               {storagev1.MemoryFilter{Tags: []string{"oPS"}}, []string{"mem-umlaut"}},
			"a tag's non-ASCII capital":               {storagev1.MemoryFilter{Tags: []string{"ärger"}}, nil},
			"a tag is equal, not contained":           {storagev1.MemoryFilter{Tags: []string{"Op"}}, nil},
		} {
			tc.filter.Namespace = textTenant
			listed, err := p.ListMemories(ctx, tc.filter)
			require.NoError(t, err, name)
			require.Equal(t, tc.want, sortedMemoryIDs(listed), name)
		}

		for i, title := range []string{"Ärger im Büro", "100% done", "1000 done"} {
			created := at.Add(time.Duration(i) * time.Minute)
			require.NoError(t, p.CreateMemoryProposal(ctx, &storagev1.MemoryProposal{
				Namespace: textTenant, Title: title, CreatedAt: created, UpdatedAt: created}))
		}
		for query, want := range map[string][]string{
			"Ärger": {"Ärger im Büro"},
			"BüRO":  {"Ärger im Büro"},
			"ärger": nil,
			"100%":  {"100% done"},
			"_00":   nil,
		} {
			proposals, err := p.ListMemoryProposals(ctx, storagev1.MemoryProposalFilter{Namespace: textTenant, Query: query})
			require.NoError(t, err, query)
			var titles []string
			for _, proposal := range proposals {
				titles = append(titles, proposal.Title)
			}
			require.Equal(t, want, titles, query)
		}

		createSessionFixture(t, p, textTenant, "search", sessionsTypeTask, at)
		require.NoError(t, p.AppendMessages(ctx, textTenant, "search", []storagev1.SessionMessage{
			{ID: "m-umlaut", Role: "user", Content: "Ärger im Büro"},
			{ID: "m-percent", Role: "user", Content: "100% done"},
			{ID: "m-digits", Role: "user", Content: "1000 done"},
		}))
		for query, want := range map[string][]string{
			"Ärger":           {"m-umlaut"},
			"BüRO":            {"m-umlaut"},
			"ärger":           nil,
			"100%":            {"m-percent"},
			"_000":            nil,
			"DONE 100%":       {"m-percent"},
			`"ärger" Büro`:    nil,
			"'im Büro' äRGER": nil,
			"'im Büro' Ärger": {"m-umlaut"},
			"done done DONE":  {"m-digits", "m-percent"},
			"\"unclosed Büro": nil,
			"'IM büro":        {"m-umlaut"},
		} {
			hits, err := p.SearchTranscript(ctx, storagev1.TranscriptSearchFilter{Namespace: textTenant, Query: query})
			require.NoError(t, err, query)
			var ids []string
			for _, hit := range hits {
				ids = append(ids, hit.StableMessageID)
			}
			sort.Strings(ids)
			require.Equal(t, want, ids, query)
		}

		for i, reason := range []string{"Ärger im Büro", "100% done", "1000 done"} {
			require.NoError(t, p.CreateDroppedFinding(ctx, &storagev1.DroppedFinding{Namespace: textTenant,
				RepositoryScan: "scan", ScanRunID: "run", TaskName: "task", Reason: reason, Layer: "schema",
				CreatedAt: at.Add(time.Duration(i) * time.Minute)}))
		}
		for query, want := range map[string][]string{
			"BüRO":  {"Ärger im Büro"},
			"ärger": nil,
			"100%":  {"100% done"},
			"_000":  nil,
		} {
			dropped, _, err := p.ListDroppedFindings(ctx, storagev1.DroppedFindingFilter{Namespace: textTenant,
				ReasonContains: query})
			require.NoError(t, err, query)
			var reasons []string
			for _, finding := range dropped {
				reasons = append(reasons, finding.Reason)
			}
			require.Equal(t, want, reasons, query)
		}
	})
}

func requireKeptOrRefused(t *testing.T, err error, stored int, read func() string, want, what string) {
	t.Helper()
	switch {
	case err == nil:
		require.Equal(t, 1, stored, "%s holding U+0000 was stored once", what)
		require.Equal(t, want, read(), "%s holding U+0000 reads back unchanged", what)
	case errors.Is(err, storagev1.ErrValidation):
		require.Zero(t, stored, "a refused write of %s holding U+0000 commits nothing", what)
	default:
		require.Failf(t, "unexpected error", "%s holding U+0000: %v", what, err)
	}
}

func sortedMemoryIDs(memories []storagev1.Memory) []string {
	if len(memories) == 0 {
		return nil
	}
	ids := make([]string, 0, len(memories))
	for _, memory := range memories {
		ids = append(ids, memory.ID)
	}
	sort.Strings(ids)
	return ids
}

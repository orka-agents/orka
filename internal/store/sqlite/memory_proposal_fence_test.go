package sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func fencedTestMemoryProposal(title string) *store.MemoryProposal {
	return &store.MemoryProposal{
		Namespace: "ns-fence",
		TaskName:  "task-a",
		AgentName: "agent-a",
		Type:      "memory",
		Title:     title,
		Content:   "Keep migrations idempotent.",
	}
}

func requireMemoryProposalTitles(t *testing.T, s *Store, want ...string) {
	t.Helper()
	proposals, err := s.ListMemoryProposals(t.Context(), store.MemoryProposalFilter{Namespace: "ns-fence"})
	require.NoError(t, err)
	got := make([]string, 0, len(proposals))
	for _, proposal := range proposals {
		got = append(got, proposal.Title)
	}
	require.ElementsMatch(t, want, got)
}

func TestCreateMemoryProposalRefusesARevokedFenceJob(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	job := store.TaskJobIdentity{Namespace: "ns-fence", TaskUID: "task-uid", JobUID: "job-old"}
	fence, _, err := s.ResolveTaskDataFence(ctx, "ns-fence", "")
	require.NoError(t, err)
	fence.Jobs = []store.TaskJobIdentity{job}
	fenced := store.WithTaskDataFence(ctx, fence)
	require.NoError(t, s.CreateMemoryProposal(fenced, fencedTestMemoryProposal("before")))
	require.NoError(t, s.RevokeTaskJob(ctx, job))
	require.ErrorIs(t, s.CreateMemoryProposal(fenced, fencedTestMemoryProposal("after")), store.ErrTaskJobRevoked)
	requireMemoryProposalTitles(t, s, "before")
}

func TestCreateMemoryProposalRefusesAStaleFence(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	stale, _, err := s.ResolveTaskDataFence(ctx, "ns-fence", "")
	require.NoError(t, err)
	require.NoError(t, s.DeleteResult(ctx, "ns-fence", "unrelated-task"))
	require.ErrorIs(t, s.CreateMemoryProposal(store.WithTaskDataFence(ctx, stale), fencedTestMemoryProposal("stale")), store.ErrTaskDataCleanupChanged)
	requireMemoryProposalTitles(t, s)
	require.NoError(t, s.CreateMemoryProposal(ctx, fencedTestMemoryProposal("unfenced")))
	requireMemoryProposalTitles(t, s, "unfenced")
}

package api

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

func TestMCPApprovalListKeepsPendingRequestsAndReportsTruncation(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t)
	f.allowAll()
	createMCPTestTask(t, f, "busy", corev1alpha1.TaskPhaseRunning)
	for i := range mcpMaxCollectionEntries + 1 {
		id := fmt.Sprintf("decided-%d", i)
		appendMCPTestApproval(t, f, "busy", id)
		_, err := f.store.AppendExecutionEvent(t.Context(), &store.ExecutionEvent{
			Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: "busy", TaskName: "busy",
			Type: events.ExecutionEventTypeApprovalApproved, Content: json.RawMessage(fmt.Sprintf(`{"approvalID":%q}`, id)),
		})
		require.NoError(t, err)
	}
	appendMCPTestApproval(t, f, "busy", "waiting")

	listed := f.mcpTool(t, mcpToolListPendingApprovals, map[string]any{"task": "busy", "includeDecided": true})
	require.False(t, listed.IsError, listed.Content)
	entries := listed.StructuredContent["approvals"].([]any)
	require.Len(t, entries, mcpMaxCollectionEntries)
	require.Equal(t, "decided-2", entries[0].(map[string]any)["id"], "the oldest decided requests go first")
	require.Equal(t, "waiting", entries[len(entries)-1].(map[string]any)["id"], "the request a person must decide is dropped")
	require.Equal(t, true, listed.StructuredContent["truncated"])

	listed = f.mcpTool(t, mcpToolListPendingApprovals, map[string]any{"task": "busy"})
	require.Len(t, listed.StructuredContent["approvals"].([]any), 1)
	require.Equal(t, false, listed.StructuredContent["truncated"])
}

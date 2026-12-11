package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

func TestBrokeredMemoryProposalRecordsTheAuthenticatedTask(t *testing.T) {
	t.Parallel()
	task, kube, data := setupBrokeredTranscriptSearch(t)
	task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: "agent-a"}
	require.NoError(t, kube.Update(t.Context(), task))
	ctx := tools.WithToolContext(t.Context(), &tools.ToolContext{
		Brokered: true, Namespace: task.Namespace, TaskID: task.Name, AgentName: "context-agent",
		MemoryProposalWriter: NewTaskMemoryProposalWriter(kube, data, client.ObjectKeyFromObject(task), string(task.UID), allowBrokeredTaskData),
	})

	_, err := tools.NewRememberMemoryTool().Execute(ctx, json.RawMessage(`{"content":"Batch API calls.","agent_name":"another-agent"}`))
	require.NoError(t, err)
	_, err = tools.NewProposeMemoryTool().Execute(ctx, json.RawMessage(`{"title":"Skill","content":"c","agentName":"another-agent"}`))
	require.NoError(t, err)

	proposals, err := data.ListMemoryProposals(t.Context(), store.MemoryProposalFilter{Namespace: task.Namespace})
	require.NoError(t, err)
	require.Len(t, proposals, 2)
	for _, proposal := range proposals {
		require.Equal(t, task.Namespace, proposal.Namespace)
		require.Equal(t, task.Name, proposal.TaskName)
		require.Equal(t, "agent-a", proposal.AgentName)
		require.Equal(t, "pending", proposal.Status)
	}
}

func TestBrokeredMemoryProposalRefusesStaleOrUnavailableIdentity(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"replaced", "completed", "execution outcome", "deleted", "transactions unavailable",
		"prompt guard unavailable", "missing UID", "consolidation type"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			task, kube, data := setupBrokeredTranscriptSearch(t)
			var backing tools.MemoryProposalWriter = data
			if failure == "transactions unavailable" {
				backing = struct{ tools.MemoryProposalWriter }{data}
			}
			guard := allowBrokeredTaskData
			if failure == "prompt guard unavailable" {
				guard = nil
			}
			uid := string(task.UID)
			if failure == "missing UID" {
				uid = ""
			}
			ctx := tools.WithToolContext(t.Context(), &tools.ToolContext{
				Brokered: true, Namespace: task.Namespace, TaskID: task.Name,
				MemoryProposalWriter: NewTaskMemoryProposalWriter(kube, backing, client.ObjectKeyFromObject(task), uid, guard),
			})
			switch failure {
			case "replaced":
				require.NoError(t, kube.Delete(t.Context(), task))
				task.UID, task.ResourceVersion = "replacement-uid", ""
				require.NoError(t, kube.Create(t.Context(), task))
			case "completed":
				task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
				require.NoError(t, kube.Update(t.Context(), task))
			case "execution outcome":
				task.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{Phase: corev1alpha1.TaskPhaseSucceeded}
				require.NoError(t, kube.Update(t.Context(), task))
			case "deleted":
				require.NoError(t, kube.Delete(t.Context(), task))
			}
			args := `{"title":"t","content":"c"}`
			if failure == "consolidation type" {
				args = `{"type":"memory_retire","title":"t","content":"c"}`
			}
			result, err := tools.NewProposeMemoryTool().Execute(ctx, json.RawMessage(args))
			require.Error(t, err)
			require.Empty(t, result)
			proposals, err := data.ListMemoryProposals(t.Context(), store.MemoryProposalFilter{Namespace: task.Namespace})
			require.NoError(t, err)
			require.Empty(t, proposals)
		})
	}
}

package controller

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestTeammateExampleSessionContinuity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	readTask := func(file string) *corev1alpha1.Task {
		data, err := os.ReadFile(filepath.Join("..", "..", "examples", "teammate", file))
		require.NoError(t, err)
		var task corev1alpha1.Task
		require.NoError(t, yaml.UnmarshalStrict(data, &task))
		require.NotNil(t, task.Spec.SessionRef)
		require.True(t, task.Spec.SessionRef.Append)
		require.NotNil(t, task.Spec.Workspace)
		require.Equal(t, corev1alpha1.WorkspaceIntentRead, task.Spec.Workspace.Intent)
		return &task
	}
	hourly := readTask("hourly.yaml")
	question := readTask("question.yaml")
	require.Equal(t, "0 * * * *", hourly.Spec.Schedule)
	require.Equal(t, "Forbid", string(hourly.Spec.ConcurrencyPolicy))
	require.NotNil(t, hourly.Spec.Suspend)
	require.True(t, *hourly.Spec.Suspend)
	require.True(t, hourly.Spec.SessionRef.Create)
	require.False(t, question.Spec.SessionRef.Create)
	require.Equal(t, hourly.Spec.SessionRef.Name, question.Spec.SessionRef.Name)
	require.Equal(t, hourly.Spec.Workspace, question.Spec.Workspace)
	require.Equal(t, hourly.Spec.AgentRef, question.Spec.AgentRef)

	s, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "reports.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, s, ACPBootstrapLimits{})
	control := ensureACPSessionForTest(t, continuity, fence, hourly.Spec.SessionRef.Name)
	uid := control.SessionUID
	steps := []struct {
		task      *corev1alpha1.Task
		id, reply string
	}{
		{hourly, "first-report", "Install dependencies."},
		{hourly, "second-report", "Run the tests."},
		{question, "follow-up", "Install dependencies before running tests."},
	}
	history := make([]string, 0, len(steps)*2)
	for i, step := range steps {
		turn, attempt := openACPSessionTurnForTest(t, continuity, s, fence, control, step.id, "prompt-"+step.id, step.task.Spec.Prompt)
		completeACPAttemptExecutionForTest(t, s, fence, attempt, false)
		finalized, err := continuity.FinalizeAssistantResult(ctx, ACPFinalizeAssistantRequest{
			SessionTurn: *turn, Fence: fence, AssistantResult: step.reply,
			Projection:  acpSessionProjectionForTest(step.id+"-done", "Succeeded"),
			FinalizedAt: time.Date(2026, 7, 24, 17+i, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		control = &finalized.Session
		require.Equal(t, uid, control.SessionUID)
		history = append(history, step.task.Spec.Prompt, step.reply)
		replay, err := continuity.BuildBootstrapTranscriptWithLimit(ctx, *control, int(step.task.Spec.SessionRef.MaxMessages))
		require.NoError(t, err)
		require.Len(t, replay.Messages, len(history))
		for j, want := range history {
			require.Equal(t, want, replay.Messages[j].Content)
		}
	}
}

package controller

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

type sessionBaselineOverlay struct {
	store.SessionControlStore
	name     string
	baseline *store.VerifiedBranchBaseline
}

func (o sessionBaselineOverlay) GetSessionControl(ctx context.Context, namespace, name string) (*store.SessionControl, error) {
	control, err := o.SessionControlStore.GetSessionControl(ctx, namespace, name)
	if err != nil || name != o.name {
		return control, err
	}
	overlay := *control
	overlay.VerifiedBaseline = o.baseline
	return &overlay, nil
}

func TestACPDispatcherFailsMovedSessionBaselineBeforeRuntimeWithoutChargingRepair(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const sessionName, branch = "repair-session", "feature-fix"
	baselineSHA, movedSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	creates, prompts := 0, 0
	fixture := newTaskScopedCreateConflictFixtureForRuntime(t, ctx, "moved-baseline", "99999999-9999-9999-9999-999999999999", corev1alpha1.AgentRuntimeCodex,
		func(profile harnessv2.RuntimeProfile, digest harnessv2.ProfileDigest, _ *client.Client) *httptest.Server {
			options := dispatcherRuntimeServerOptions{onPrompt: func(harnessv2.StartPromptRequest) { prompts++ }, supportsPublicationFinalization: true}
			return newDispatcherRuntimeServerWithOptions(t, profile, digest, options, func(harnessv2.CreateRuntimeSessionRequest) { creates++ })
		}, func(task *corev1alpha1.Task) {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: sessionName, Create: true}
			task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{
				Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/orka-agents/orka", Branch: branch, Ref: movedSHA,
				PublicationGitRepo: "https://github.com/orka-agents/orka", PushBranch: branch, ExpectedRemoteSHA: movedSHA,
			}
		})
	defer fixture.stop()
	persistence := fixture.dispatcher.ResultStore.(*sealedTestStore)
	fixture.dispatcher.EventStore = persistence
	overlay := sessionBaselineOverlay{SessionControlStore: fixture.controlStore, name: sessionName, baseline: &store.VerifiedBranchBaseline{
		RepositoryID: "github.com/orka-agents/orka", Ref: "refs/heads/" + branch, SHA: baselineSHA,
	}}
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: overlay, Transcripts: persistence, Publications: fixture.controlStore, BranchClaims: fixture.controlStore,
		Lineages: fixture.controlStore,
	})
	require.NoError(t, err)
	fixture.dispatcher.Sessions = continuity
	fence, err := fixture.dispatcher.Epochs.CurrentFence(ctx)
	require.NoError(t, err)
	_, err = continuity.EnsureSession(ctx, ACPEnsureSessionRequest{
		Namespace: fixture.task.Namespace, SessionName: sessionName, SessionType: defaultACPSessionType, Fence: fence, CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	reserved, target, err := fixture.dispatcher.reserveTask(ctx, fixture.task)
	require.NoError(t, err)
	require.NotNil(t, reserved)
	require.NoError(t, fixture.dispatcher.executeReservedTask(ctx, reserved, target))

	current := fixture.currentTask(t, ctx)
	require.Equal(t, corev1alpha1.TaskPhaseFailed, current.Status.Phase, "execution message: %s", current.Status.Execution.Message)
	require.Equal(t, corev1alpha1.TaskExecutionReason(repairbudget.ReasonSessionBaselineMoved), current.Status.Execution.Reason, "message: %s", current.Status.Execution.Message)
	reason, _ := repairbudget.ClassifyPreStartFailure(current.Status)
	require.Equal(t, repairbudget.PreStartFailureReason, reason, "status: %#v", current.Status)
	attempt, err := fixture.controlStore.GetPromptAttempt(ctx, fixture.attemptID)
	require.NoError(t, err)
	require.Equal(t, store.PromptExecutionFailed, attempt.ExecutionState)
	require.Equal(t, repairbudget.ReasonSessionBaselineMoved, attempt.TerminalReason)
	require.Zero(t, prompts)
}

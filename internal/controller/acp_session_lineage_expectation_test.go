package controller

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func TestExpectedSessionLineageMatchesTheBoundTaskLineage(t *testing.T) {
	task, agent := bindingTestTask(), bindingTestAgent()
	reconciler, _ := newBindingTestReconciler(t, task, agent, bindingTestNamespace())

	candidate, err := reconciler.resolveAgentExecutionCandidate(t.Context(), task, agent)
	require.NoError(t, err)
	body, err := decodeAgentExecutionSnapshot(candidate.snapshotBody)
	require.NoError(t, err)

	probe := task.DeepCopy()
	probe.UID, probe.Generation, probe.Name = "", 0, "probe"
	expected, err := reconciler.ExpectedSessionLineage(t.Context(), probe)
	require.NoError(t, err)
	require.Equal(t, ACPSessionLineageExpectation{RuntimeIdentity: string(corev1alpha1.AgentRuntimeCodex), ConfigDigest: body.ProfileDigest}, expected)
	require.True(t, expected.matches(string(corev1alpha1.AgentRuntimeCodex), body.ProfileDigest))
	require.Empty(t, probe.UID, "resolving a lineage must not mutate the probe")

	again, err := reconciler.ExpectedSessionLineage(t.Context(), probe)
	require.NoError(t, err)
	require.Equal(t, expected, again, "an unchanged runtime reuses the Session lineage")
}

func TestExpectedSessionLineageChangesWithAgentRevision(t *testing.T) {
	task := bindingTestTask()
	original := bindingTestAgent()
	reconciler, _ := newBindingTestReconciler(t, task, original, bindingTestNamespace())
	before, err := reconciler.ExpectedSessionLineage(t.Context(), task)
	require.NoError(t, err)

	revised := bindingTestAgent()
	revised.Generation++
	reconciler, _ = newBindingTestReconciler(t, task, revised, bindingTestNamespace())
	after, err := reconciler.ExpectedSessionLineage(t.Context(), task)
	require.NoError(t, err)
	require.Equal(t, before.RuntimeIdentity, after.RuntimeIdentity)
	require.NotEqual(t, before.ConfigDigest, after.ConfigDigest)
}

func TestExpectedSessionLineageRequiresAnAgentReference(t *testing.T) {
	task := bindingTestTask()
	reconciler, _ := newBindingTestReconciler(t, task, bindingTestNamespace())
	task.Spec.AgentRef = nil
	_, err := reconciler.ExpectedSessionLineage(t.Context(), task)
	require.Error(t, err)
	task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: "missing"}
	_, err = reconciler.ExpectedSessionLineage(t.Context(), task)
	require.ErrorContains(t, err, "resolve Agent")
}

func TestSessionLineageConfigDigestFromSnapshotMatchesThePlanFormula(t *testing.T) {
	profile := "sha256:" + strings.Repeat("1", 64)
	image := "docker.io/example/codex@sha256:" + strings.Repeat("a", 64)
	binding := "sha256:" + strings.Repeat("2", 64)

	plain, err := acpSessionLineageConfigDigestFromSnapshot(agentExecutionSnapshotBody{ProfileDigest: profile, RuntimeImage: image})
	require.NoError(t, err)
	require.Equal(t, profile, plain)

	body := agentExecutionSnapshotBody{ProfileDigest: profile, RuntimeImage: image, ExecutionWorkspace: &agentExecutionSnapshotWorkspaceBinding{
		ReusePolicy: string(corev1alpha1.WorkspaceReusePolicySession), BindingDigest: binding,
	}}
	reused, err := acpSessionLineageConfigDigestFromSnapshot(body)
	require.NoError(t, err)
	want, err := acpSessionLineageConfigDigest(ACPRuntimePlan{
		Digest: harnessv2.ProfileDigest(profile), Image: image,
		Workspace: &ACPRuntimeWorkspaceBinding{ReusePolicy: corev1alpha1.WorkspaceReusePolicySession, BindingDigest: binding},
	})
	require.NoError(t, err)
	require.Equal(t, want, reused)
	require.NotEqual(t, profile, reused)

	body.RuntimeImage = "docker.io/example/codex@sha256:" + strings.Repeat("b", 64)
	moved, err := acpSessionLineageConfigDigestFromSnapshot(body)
	require.NoError(t, err)
	require.NotEqual(t, reused, moved, "a session-reuse workspace lineage follows the runtime image")
}

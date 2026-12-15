package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repairSessionRuntime      = "codex"
	repairSessionConfigDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	repairSessionNewDigest    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

type repairSessionIdentityStub struct {
	expected ACPSessionLineageExpectation
	err      error
	probes   []*corev1alpha1.Task
}

func (s *repairSessionIdentityStub) ExpectedSessionLineage(_ context.Context, probe *corev1alpha1.Task) (ACPSessionLineageExpectation, error) {
	s.probes = append(s.probes, probe)
	return s.expected, s.err
}

func (h *repairSessionHarness) seedLineage(name string, stub *repairSessionIdentityStub) {
	h.t.Helper()
	h.controls.lineages[name] = &store.SessionLineage{
		Namespace: h.monitor.Namespace, SessionName: name, RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest,
	}
	h.reconciler.SessionIdentity = stub
}

func TestRepositoryMonitorRepairRotatesSessionWhenConfigurationIdentityChanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	for name, expected := range map[string]ACPSessionLineageExpectation{
		"runtime profile or pool replaced": {RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest},
		"runtime identity changed":         {RuntimeIdentity: "claude", ConfigDigest: repairSessionConfigDigest},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRepairSessionHarness(t)
			names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
			h.seedSession(names[0], "session-0", head)
			stub := &repairSessionIdentityStub{expected: expected}
			h.seedLineage(names[0], stub)

			task, err := h.createRepair(head)
			require.NoError(t, err)
			require.Equal(t, names[1], task.Spec.SessionRef.Name, "the first Task after an identity change starts on a new Session")
			require.True(t, task.Spec.SessionRef.Create)
			require.False(t, h.sessionExists(names[0]), "the Session bound to the old identity is retired up front")
			require.Len(t, stub.probes, 1)
			require.Equal(t, names[0], stub.probes[0].Spec.SessionRef.Name)
			require.Equal(t, "repairer", stub.probes[0].Spec.AgentRef.Name)
			require.Equal(t, corev1alpha1.WorkspaceIntentWrite, stub.probes[0].Spec.Workspace.Intent)
		})
	}
}

func TestRepositoryMonitorRepairReusesSessionWhenConfigurationIdentityIsUnchanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	stub := &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest}}
	h.seedLineage(names[0], stub)

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name)
	require.True(t, h.sessionExists(names[0]))
	require.Len(t, stub.probes, 1)
}

func TestRepositoryMonitorRepairKeepsSessionWhenIdentityCannotBeResolvedOrIsNotRecorded(t *testing.T) {
	head := strings.Repeat("a", 40)
	changed := ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest}

	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	stub := &repairSessionIdentityStub{expected: changed, err: errors.New("agent not found")}
	h.seedLineage(names[0], stub)
	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name, "an unresolvable identity leaves the after-failure retirement as the backstop")
	require.True(t, h.sessionExists(names[0]))

	h = newRepairSessionHarness(t)
	h.seedSession(names[0], "session-0", head)
	stub = &repairSessionIdentityStub{expected: changed}
	h.reconciler.SessionIdentity = stub
	task, err = h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[0], task.Spec.SessionRef.Name, "a Session that has no recorded lineage yet cannot mismatch")
	require.Empty(t, stub.probes)
}

func TestRepositoryMonitorRepairWaitsForActiveTurnBeforeRotatingChangedIdentity(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	name := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)[0]
	h.seedSession(name, "session-0", head)
	h.seedLineage(name, &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionNewDigest}})
	h.controls.leased[name] = true

	_, err := h.createRepair(head)
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.True(t, h.sessionExists(name))
	require.Zero(t, repositoryMonitorTestTaskCount(t, h.reconciler))
}

func TestRepositoryMonitorRepairKeepsAfterFailureRetirementWhenIdentityLooksUnchanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	h := newRepairSessionHarness(t)
	names := repositoryMonitorRepairSessionNames(h.monitor, repairSessionHeadBranch)
	h.seedSession(names[0], "session-0", head)
	h.seedLineage(names[0], &repairSessionIdentityStub{expected: ACPSessionLineageExpectation{RuntimeIdentity: repairSessionRuntime, ConfigDigest: repairSessionConfigDigest}})
	failed := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "previous-repair", Namespace: h.monitor.Namespace, Labels: map[string]string{
			labels.LabelRepositoryMonitor: labels.SelectorValue(h.monitor.Name),
			labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorPullRequestKind),
			labels.LabelGitHubNumber:      "31",
		}},
		Spec: corev1alpha1.TaskSpec{SessionRef: &corev1alpha1.SessionReference{Name: names[0], Create: true}},
	}
	require.NoError(t, h.env.kubeClient.Create(h.ctx, failed))
	failed.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed, Attempt: 1,
		Reason: corev1alpha1.TaskExecutionReason(repairbudget.ReasonSessionConfigurationMismatch),
	}}
	require.NoError(t, h.env.kubeClient.Update(h.ctx, failed))

	task, err := h.createRepair(head)
	require.NoError(t, err)
	require.Equal(t, names[1], task.Spec.SessionRef.Name)
	require.False(t, h.sessionExists(names[0]))
}

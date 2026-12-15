package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorIssueImplementationReceivesSelectedPlanVerbatim(t *testing.T) {
	t.Parallel()
	const marker = "PLAN-TAIL-MARKER"
	long := strings.Repeat("Keep the existing interface. ", 400) + marker
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "empty steps", payload: `{"status":"ready","risk":"low","steps":[]}`},
		{name: "object steps", payload: `{"status":"ready","risk":"low","steps":[{"text":"Edit the handler"}]}`},
		{name: "no schema version", payload: `{"status":"ready","risk":"low","summary":"Short plan"}`},
		{name: "long plan", payload: fmt.Sprintf(`{"schemaVersion":"orka.issuePlan.v1","status":"ready","risk":"low","steps":[%q]}`, long)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, monitor, run, _, item := issueImplementationPlanTestCommand(t)
			ctx := t.Context()
			now := time.Now()
			storeIssueImplementationTestPlan(t, r, monitor, item, "selected", tc.payload, now.Add(-time.Hour))
			for i := range 12 {
				require.NoError(t, r.Store.CreateActionRecord(ctx, &store.ActionRecord{
					ID: fmt.Sprintf("research-%d", i), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
					Kind: item.Kind, Number: item.Number, ActionKind: repositoryMonitorIssueActionResearch, SnapshotDigest: item.SnapshotDigest,
					Summary: "Existing research", PayloadJSON: `{"problemStatement":"Preserve compatibility."}`,
					CreatedAt: now.Add(time.Duration(i) * time.Second),
				}))
			}

			created, err := r.processIssueCommandRun(ctx, monitor, run, item, "orka-agents", "orka")
			require.NoError(t, err)
			require.Equal(t, 1, created)
			var task corev1alpha1.Task
			require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastActionTaskName}, &task))
			input := repositoryMonitorCommandContextTestPromptInput(t, task.Spec.Prompt)
			require.Equal(t, "selected", input["planID"])
			var want any
			require.NoError(t, json.Unmarshal([]byte(tc.payload), &want))
			require.Equal(t, want, input["selectedPlan"])
			require.Equal(t, strings.Count(tc.payload, marker), strings.Count(task.Spec.Prompt, marker))
			prior, ok := input["priorActions"].([]any)
			require.True(t, ok)
			for _, entry := range prior {
				require.NotEqual(t, repositoryMonitorIssueActionPlan, entry.(map[string]any)[repositoryMonitorEventActionKindKey])
			}
		})
	}
}

func TestRepositoryMonitorIssueImplementationIgnoresPlanForAnotherSnapshot(t *testing.T) {
	t.Parallel()
	r, monitor, run, command, item := issueImplementationPlanTestCommand(t)
	ctx := t.Context()
	requirePlan := false
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = &requirePlan
	stale := *item
	stale.SnapshotDigest = "older-snapshot"
	storeIssueImplementationTestPlan(t, r, monitor, &stale, "stale", `{"status":"ready","risk":"low","steps":["Edit the older issue."]}`, time.Now())

	created, err := r.queueRepositoryMonitorIssueImplementation(ctx, monitor, run, command, item, "orka-agents", "orka", "stale")
	require.NoError(t, err)
	require.Equal(t, 1, created)
	var task corev1alpha1.Task
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastActionTaskName}, &task))
	input := repositoryMonitorCommandContextTestPromptInput(t, task.Spec.Prompt)
	require.NotContains(t, input, "selectedPlan")
	require.NotContains(t, input, "planID")
}

func TestRepositoryMonitorIssueImplementationRecoversTaskCreatedWithoutSelectedPlan(t *testing.T) {
	t.Parallel()
	r, monitor, run, command, item := issueImplementationPlanTestCommand(t)
	ctx := t.Context()
	storeIssueImplementationTestPlan(t, r, monitor, item, "plan", `{"status":"ready","risk":"low","steps":["Keep both APIs working."]}`, time.Now())
	taskName, created, err := r.createRepositoryMonitorIssueActionTask(ctx, monitor, run, command, item, "orka-agents", "orka", repositoryMonitorIssueActionImplementation, repositoryMonitorIssuePhaseImplementationQueued, monitor.Spec.Agents.Implementer)
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, r.recordImplementationJobQueued(ctx, monitor, command, item, taskName, repositoryMonitorIssueImplementationBranch(monitor, item, command), "plan"))
	var before corev1alpha1.Task
	taskKey := types.NamespacedName{Namespace: monitor.Namespace, Name: taskName}
	require.NoError(t, r.Get(ctx, taskKey, &before))
	require.NotContains(t, before.Spec.Prompt, "selectedPlan")

	n, err := r.queueRepositoryMonitorIssueImplementation(ctx, monitor, run, command, item, "orka-agents", "orka", "plan")
	require.NoError(t, err)
	require.Zero(t, n)
	var after corev1alpha1.Task
	require.NoError(t, r.Get(ctx, taskKey, &after))
	require.Equal(t, before.Spec.Prompt, after.Spec.Prompt)
}

func issueImplementationPlanTestCommand(t *testing.T) (*RepositoryMonitorReconciler, *corev1alpha1.RepositoryMonitor, *store.MonitorRun, *store.CommandEvent, *store.MonitorItem) {
	t.Helper()
	r, monitor, monitorStore := commandContextTestReconciler(t)
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind,
		ItemKey: "31", Number: 31, Title: "Keep API compatible", Body: "Keep the old callers working.",
		LabelsJSON: "[]", SnapshotDigest: "current-issue-snapshot", WorkflowPhase: repositoryMonitorIssuePhasePlanned,
	}
	command := &store.CommandEvent{
		ID: "implement-31", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: item.Kind, Number: item.Number, Intent: repositoryMonitorCommandIntentImplement,
		Status: repositoryMonitorCommandAccepted, IssueSnapshotDigest: item.SnapshotDigest, CreatedAt: time.Now(),
	}
	require.NoError(t, monitorStore.CreateCommandEvent(t.Context(), command))
	return r, monitor, &store.MonitorRun{ID: "implement-run", CommandEventID: command.ID}, command, item
}

func storeIssueImplementationTestPlan(t *testing.T, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, id, payload string, createdAt time.Time) {
	t.Helper()
	require.NoError(t, r.Store.CreateActionRecord(t.Context(), &store.ActionRecord{
		ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: item.Kind, Number: item.Number,
		ActionKind: repositoryMonitorIssueActionPlan, SnapshotDigest: item.SnapshotDigest, Verdict: repositoryMonitorIssueVerdictReady,
		Summary: "Plan", PayloadJSON: payload, CreatedAt: createdAt,
	}))
}

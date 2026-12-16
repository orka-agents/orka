package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorIssueCommandReevaluatesInventoryBlock(test *testing.T) {
	const (
		implementLabel = "orka:implement"
		excludeLabel   = "orka:exclude"
		protectedLabel = "orka:protected"
	)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		test.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		test.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		storedReason string
		storedLabels []string
		liveLabel    string
		wantBlock    string
	}{
		{name: "required label added", storedReason: repositoryMonitorSkipReasonMissingLabel, liveLabel: implementLabel},
		{name: "excluded label removed", storedReason: repositoryMonitorSkipReasonExcluded, storedLabels: []string{implementLabel, excludeLabel}, liveLabel: implementLabel},
		{name: "blocked label removed", storedReason: repositoryMonitorSkipReasonBlockedLabel, storedLabels: []string{implementLabel, protectedLabel}, liveLabel: implementLabel},
		{name: "stopped by command", storedReason: repositoryMonitorIssueSkipStoppedByCommand, liveLabel: implementLabel, wantBlock: repositoryMonitorIssueSkipStoppedByCommand},
		{name: "security sensitive", storedReason: repositoryMonitorReviewVerdictSecuritySensitive, liveLabel: implementLabel, wantBlock: repositoryMonitorReviewVerdictSecuritySensitive},
		{name: "required label still missing", storedReason: repositoryMonitorSkipReasonMissingLabel, wantBlock: repositoryMonitorSkipReasonMissingLabel},
	} {
		test.Run(tc.name, func(subtest *testing.T) {
			ctx := subtest.Context()
			monitorStore := setupControllerSQLiteStore(subtest)
			monitor, secret := repositoryMonitorInventoryTestObjects("issue-inventory-block")
			monitor.Spec.Targets.Issues.Enabled = true
			monitor.Spec.Targets.Issues.IncludeLabels = []string{implementLabel}
			monitor.Spec.Targets.Issues.ExcludeLabels = []string{excludeLabel}
			monitor.Spec.Policy.ProtectedLabels = []string{protectedLabel}
			monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			storedIssue := repositoryMonitorIssue{Number: 42, Title: "Inventory block", State: repositoryMonitorItemStateOpen, Labels: tc.storedLabels}
			item := repositoryMonitorItemFromIssue(monitor, storedIssue, nil)
			item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
			item.SkipReason = tc.storedReason
			item.LastVerdict = repositoryMonitorVerdictSkipped
			if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
				subtest.Fatalf("UpsertMonitorItem() error = %v", err)
			}

			liveIssue := storedIssue
			liveIssue.Labels = nil
			var responseLabel string
			if tc.liveLabel != "" {
				liveIssue.Labels = []string{tc.liveLabel}
				responseLabel = fmt.Sprintf(`{"name":%q}`, tc.liveLabel)
			}
			if digest := repositoryMonitorItemFromIssue(monitor, liveIssue, nil).SnapshotDigest; digest != item.SnapshotDigest {
				subtest.Fatalf("live digest = %q, want stored digest %q", digest, item.SnapshotDigest)
			}
			body := fmt.Sprintf(`{"number":%d,"title":%q,"state":%q,"labels":[%s]}`, liveIssue.Number, liveIssue.Title, liveIssue.State, responseLabel)
			reconciler := &RepositoryMonitorReconciler{
				Client: kubeClient, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: "https://github.example.invalid",
				HTTPClient: &http.Client{Transport: controlReadinessHTTPTransport(func(req *http.Request) (*http.Response, error) {
					response := ""
					switch {
					case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/issues/42":
						response = body
					case req.Method == http.MethodGet && req.URL.Path == "/user":
						response = `{"login":"orka-bot"}`
					case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
						response = `[]`
					default:
						return nil, fmt.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
				})},
			}
			command := &store.CommandEvent{
				ID: "cmd-implement", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorIssueKind, Number: item.Number, Source: "github_label", Label: implementLabel,
				Intent: repositoryMonitorCommandIntentImplement, IssueSnapshotDigest: item.SnapshotDigest, Status: "accepted", CreatedAt: time.Now(),
			}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				subtest.Fatalf("CreateCommandEvent() error = %v", err)
			}
			run := &store.MonitorRun{
				ID: "run-implement", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: repositoryMonitorTriggerLabelCommand,
				CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: item.Number,
			}
			_, created, _, err := reconciler.processIssueInventoryRun(ctx, monitor, run, "orka-agents", "orka")
			if err != nil {
				subtest.Fatalf("processIssueInventoryRun() error = %v", err)
			}

			wantTasks, wantStatus := 1, repositoryMonitorWorkActionStatusRunning
			if tc.wantBlock != "" {
				wantTasks, wantStatus = 0, repositoryMonitorWorkActionStatusBlocked
			}
			actionID := store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorCommandIntentImplement)
			action, err := monitorStore.GetWorkAction(ctx, monitor.Namespace, actionID)
			if err != nil {
				subtest.Fatalf("GetWorkAction() error = %v", err)
			}
			if action.Status != wantStatus || action.BlockedReason != tc.wantBlock {
				subtest.Errorf("work action status/reason = %q/%q, want %q/%q", action.Status, action.BlockedReason, wantStatus, tc.wantBlock)
			}
			var tasks corev1alpha1.TaskList
			if err := kubeClient.List(ctx, &tasks); err != nil {
				subtest.Fatalf("list Tasks: %v", err)
			}
			if created != wantTasks || len(tasks.Items) != wantTasks {
				subtest.Fatalf("created %d, listed %d Tasks, want %d", created, len(tasks.Items), wantTasks)
			}
			if wantTasks == 1 && tasks.Items[0].Annotations[repositoryMonitorIssueAnnotationActionKind] != repositoryMonitorIssueActionPlan {
				subtest.Errorf("Task %q is not a plan Task", tasks.Items[0].Name)
			}
		})
	}
}

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func repositoryMonitorAuthorTestPullRequestJSON(number int, author string, prLabels ...string) string {
	labelJSON := make([]string, 0, len(prLabels))
	for _, label := range prLabels {
		labelJSON = append(labelJSON, fmt.Sprintf(`{"name":%q}`, label))
	}
	return fmt.Sprintf(`{"number":%d,"title":"PR %d","state":"open","draft":false,"mergeable_state":"clean","user":{"login":%q},"base":{"ref":"main","sha":"base%d","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"branch-%d","sha":"sha%d","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[%s]}`,
		number, number, author, number, number, number, strings.Join(labelJSON, ","))
}

func repositoryMonitorAuthorTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	return scheme
}

func TestRepositoryMonitorPullRequestAuthorScope(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{}
	alice := repositoryMonitorPullRequest{State: "open", BaseBranch: "main", Author: "Alice"}
	bot := repositoryMonitorPullRequest{State: "open", BaseBranch: "main", Author: "dependabot[bot]", Labels: []string{"orka:review"}}
	bob := repositoryMonitorPullRequest{State: "open", BaseBranch: "main", Author: "bob", Labels: []string{"orka:review"}}
	if !repositoryMonitorPullRequestIncluded(spec, bob) || !repositoryMonitorPullRequestReviewed(spec, bob) {
		t.Fatal("unset authors must leave every pull request in scope")
	}
	if got := filterRepositoryMonitorIncludedPullRequests(spec, []repositoryMonitorPullRequest{alice, bob}); len(got) != 2 {
		t.Fatalf("unset authors filtered %d pull requests, want 2", len(got))
	}

	spec.Targets.PullRequests.Authors = []string{"alice", "Dependabot[BOT]"}
	if !repositoryMonitorPullRequestIncluded(spec, alice) || !repositoryMonitorPullRequestReviewed(spec, alice) {
		t.Fatal("an author must match case-insensitively")
	}
	if !repositoryMonitorPullRequestIncluded(spec, bot) {
		t.Fatal("a [bot] author must match case-insensitively")
	}
	if repositoryMonitorPullRequestIncluded(spec, bob) || repositoryMonitorPullRequestReviewed(spec, bob) {
		t.Fatal("a pull request from another author must be out of scope")
	}
	if got := filterRepositoryMonitorIncludedPullRequests(spec, []repositoryMonitorPullRequest{alice, bob, bot}); len(got) != 2 || got[0].Author != "Alice" || got[1].Author != "dependabot[bot]" {
		t.Fatalf("filtered pull requests = %#v, want only the selected authors", got)
	}
	if got := repositoryMonitorPullRequestNotIncludedTargetReason(spec, bob); got != repositoryMonitorTargetReasonAuthorNotIncluded {
		t.Fatalf("target reason = %q, want %q", got, repositoryMonitorTargetReasonAuthorNotIncluded)
	}

	spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
	if repositoryMonitorPullRequestIncluded(spec, alice) {
		t.Fatal("a matching author without the include label must be out of scope when both rules are set")
	}
	alice.Labels = []string{"orka:review"}
	if !repositoryMonitorPullRequestIncluded(spec, alice) {
		t.Fatal("a matching author with the include label must be in scope")
	}
	if repositoryMonitorPullRequestIncluded(spec, bob) {
		t.Fatal("a labelled pull request from another author must stay out of scope")
	}
	spec.Repair.CIOnlyLabels = []string{"orka:ci"}
	spec.Repair.IncludeLabels = []string{"orka:fix"}
	bob.Labels = []string{"orka:ci", "orka:fix"}
	if repositoryMonitorPullRequestIncluded(spec, bob) {
		t.Fatal("a CI-only label must not admit a pull request from another author")
	}
	if full, ciOnly, labelled := repositoryMonitorPullRequestRepairScope(spec, bob); full || ciOnly || labelled {
		t.Fatalf("repair scope for another author = %t/%t/%t, want none", full, ciOnly, labelled)
	}
	alice.Labels = []string{"orka:fix"}
	if full, _, labelled := repositoryMonitorPullRequestRepairScope(spec, alice); !full || !labelled {
		t.Fatal("repair label on a selected author's pull request must keep its repair scope")
	}
}

func TestRepositoryMonitorPullRequestAuthorsRejectIssueImplementation(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{}
	spec.Targets.PullRequests.Authors = []string{"alice"}
	if err := validateRepositoryMonitorSupportedTargets(spec); err != nil {
		t.Fatalf("authors without issue implementation: %v", err)
	}
	spec.Targets.Issues.Enabled = true
	spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	if err := validateRepositoryMonitorSupportedTargets(spec); err == nil || !strings.Contains(err.Error(), "spec.targets.pullRequests.authors") {
		t.Fatalf("authors with issue implementation error = %v, want rejection", err)
	}
	disabled := false
	spec.IssueWorkflow.Implementation.Enabled = &disabled
	if err := validateRepositoryMonitorSupportedTargets(spec); err != nil {
		t.Fatalf("authors with implementation disabled: %v", err)
	}
}

func TestRepositoryMonitorInventoryScopesPullRequestsByAuthors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorAuthorTestScheme(t)
	server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, "["+strings.Join([]string{
		repositoryMonitorAuthorTestPullRequestJSON(1, "bob"),
		repositoryMonitorAuthorTestPullRequestJSON(2, "Alice"),
		repositoryMonitorAuthorTestPullRequestJSON(3, "alice"),
		repositoryMonitorAuthorTestPullRequestJSON(4, "carol"),
	}, ",")+"]")
	t.Cleanup(server.Close)
	monitor, secret := repositoryMonitorInventoryTestObjects("authors-inventory")
	monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
	maxPerRun := int32(1)
	monitor.Spec.Targets.PullRequests.MaxPerRun = &maxPerRun
	repair := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "repair-4", Namespace: "default", Labels: map[string]string{
		labels.LabelRepositoryMonitor: labels.SelectorValue(monitor.Name),
		labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorPullRequestKind),
		labels.LabelGitHubNumber:      "4",
	}}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(append(repositoryMonitorControllerObjects(monitor, secret), repair)...).
		Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore, GitHubAPIBaseURL: server.URL}
	if err := monitorStore.UpsertMonitorItem(ctx, &store.MonitorItem{MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "4", Number: 4, State: repositoryMonitorItemStateOpen, HeadSHA: "sha4"}); err != nil {
		t.Fatalf("UpsertMonitorItem() error = %v", err)
	}
	if err := monitorStore.CreateMonitorRun(ctx, &store.MonitorRun{ID: "run-authors", MonitorNamespace: "default", MonitorName: monitor.Name, Trigger: "manual", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatalf("CreateMonitorRun() error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var tasks corev1alpha1.TaskList
	if err := cl.List(ctx, &tasks); err != nil {
		t.Fatalf("List tasks error = %v", err)
	}
	reviewed := map[string]bool{}
	for _, task := range tasks.Items {
		if task.Name != repair.Name {
			reviewed[task.Labels[labels.LabelGitHubNumber]] = true
		}
	}
	if len(reviewed) != 1 || !reviewed["2"] {
		t.Fatalf("review tasks for pull requests %v, want only #2: maxPerRun counts only author-admitted pull requests, in order", reviewed)
	}
	var cancelled corev1alpha1.Task
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: repair.Name}, &cancelled); err != nil || cancelled.Status.Phase != corev1alpha1.TaskPhaseCancelled {
		t.Fatalf("repair task phase = %q err=%v, want cancelled once its pull request left the author scope", cancelled.Status.Phase, err)
	}
	retired, err := monitorStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorPullRequestKind, "4")
	if err != nil || retired.State != repositoryMonitorItemStateOutOfScope || retired.SkipReason != repositoryMonitorSkipReasonNotIncluded {
		t.Fatalf("author-excluded item = %#v err=%v, want retired as not_included with no label rules configured", retired, err)
	}
	events, _, err := monitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: "default", MonitorName: monitor.Name, EventType: "item_retired", Limit: 5})
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Summary, "selected author") {
		t.Fatalf("retired events = %#v err=%v, want one author retirement", events, err)
	}
	if skipped, err := monitorStore.GetMonitorItem(ctx, "default", monitor.Name, repositoryMonitorPullRequestKind, "1"); err == nil && skipped.State == repositoryMonitorItemStateOpen {
		t.Fatalf("pull request #1 by another author was inventoried: %#v", skipped)
	}
}

func TestRepositoryMonitorInventoryAuthorsComposeWithIncludeLabels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorAuthorTestScheme(t)
	server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, "["+strings.Join([]string{
		repositoryMonitorAuthorTestPullRequestJSON(1, "alice", "orka:review"),
		repositoryMonitorAuthorTestPullRequestJSON(2, "alice"),
		repositoryMonitorAuthorTestPullRequestJSON(3, "bob", "orka:review"),
	}, ",")+"]")
	t.Cleanup(server.Close)
	monitor, secret := repositoryMonitorInventoryTestObjects("authors-labels")
	monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
	monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore, GitHubAPIBaseURL: server.URL}
	if err := monitorStore.CreateMonitorRun(ctx, &store.MonitorRun{ID: "run-authors-labels", MonitorNamespace: "default", MonitorName: monitor.Name, Trigger: "manual", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatalf("CreateMonitorRun() error = %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	var tasks corev1alpha1.TaskList
	if err := cl.List(ctx, &tasks); err != nil {
		t.Fatalf("List tasks error = %v", err)
	}
	if len(tasks.Items) != 1 || tasks.Items[0].Labels[labels.LabelGitHubNumber] != "1" {
		t.Fatalf("tasks = %d, want one review task for #1 (author and label both match)", len(tasks.Items))
	}
}

func TestRepositoryMonitorTargetedCommandBlockedByAuthor(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"api_command", "github_label_command"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := repositoryMonitorAuthorTestScheme(t)
			server := newRepositoryMonitorSinglePullRequestServerWithBodyAndAuth(t, 31, repositoryMonitorAuthorTestPullRequestJSON(31, "bob"), "Bearer forge-token")
			t.Cleanup(server.Close)
			monitor, secret := repositoryMonitorInventoryTestObjects("authors-fix")
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			monitor.Spec.Repair.Enabled = true
			monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
			configureRepositoryMonitorTestWriteCredentials(monitor)
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
				Build()
			reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore, GitHubAPIBaseURL: server.URL}
			processedAt := time.Now()
			command := &store.CommandEvent{ID: "cmd-authors-31", MonitorNamespace: "default", MonitorName: monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 31, Intent: "fix", Status: "accepted", CreatedAt: processedAt, ProcessedAt: &processedAt}
			if err := monitorStore.CreateCommandEvent(ctx, command); err != nil {
				t.Fatalf("CreateCommandEvent() error = %v", err)
			}
			if err := monitorStore.CreateMonitorRun(ctx, &store.MonitorRun{ID: "run-authors-31", MonitorNamespace: "default", MonitorName: monitor.Name, Trigger: trigger, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 31, CommandEventID: command.ID, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
				t.Fatalf("CreateMonitorRun() error = %v", err)
			}
			if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: monitor.Name}}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			var tasks corev1alpha1.TaskList
			if err := cl.List(ctx, &tasks); err != nil || len(tasks.Items) != 0 {
				t.Fatalf("tasks = %d err=%v, want no repair task for a pull request from another author", len(tasks.Items), err)
			}
			events, _, err := monitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: "default", MonitorName: monitor.Name, EventType: "command_target_blocked", Limit: 5})
			if err != nil || len(events) != 1 || !strings.Contains(events[0].Summary, repositoryMonitorTargetReasonAuthorNotIncluded) {
				t.Fatalf("blocked events = %#v err=%v, want %s", events, err, repositoryMonitorTargetReasonAuthorNotIncluded)
			}
		})
	}
}

func TestRepositoryMonitorTargetCommandBlockReasonForAuthor(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{}
	spec.Targets.PullRequests.Authors = []string{"alice"}
	run := &store.MonitorRun{CommandEventID: "cmd-1", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7}
	other := []repositoryMonitorPullRequest{{Number: 7, State: "open", BaseBranch: "main", Author: "bob", Labels: []string{"orka:review"}}}
	if got := repositoryMonitorTargetPullRequestCommandBlockReason(spec, other, "main", run); got != repositoryMonitorTargetReasonAuthorNotIncluded {
		t.Fatalf("reason = %q, want %q", got, repositoryMonitorTargetReasonAuthorNotIncluded)
	}
	own := []repositoryMonitorPullRequest{{Number: 7, State: "open", BaseBranch: "main", Author: "ALICE"}}
	if got := repositoryMonitorTargetPullRequestCommandBlockReason(spec, own, "main", run); got != "" {
		t.Fatalf("reason = %q, want no block for a selected author", got)
	}
}

func TestRepositoryMonitorStopPublishesReadinessForSelectedAuthor(t *testing.T) {
	f := newRepositoryMonitorCommandReadinessFixture(t)
	monitor := f.monitor.DeepCopy()
	require.NoError(t, f.reconciler.Get(t.Context(), types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}, monitor))
	monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
	require.NoError(t, f.reconciler.Update(t.Context(), monitor))
	f.monitor = monitor
	f.command.Intent = repositoryMonitorCommandIntentStop
	require.NoError(t, f.reconciler.Store.UpdateCommandEvent(t.Context(), f.command))
	f.reconciler.HTTPClient = &http.Client{Transport: controlReadinessHTTPTransport(func(req *http.Request) (*http.Response, error) {
		response, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/pulls/1") {
			return response, err
		}
		var body map[string]any
		decodeErr := json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		if decodeErr != nil {
			return nil, decodeErr
		}
		body["user"] = map[string]any{"login": "Alice"}
		data, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return nil, marshalErr
		}
		response.Body = io.NopCloser(strings.NewReader(string(data)))
		response.ContentLength = int64(len(data))
		return response, nil
	})}
	f.createRun(t, time.Now().Add(-time.Minute))
	var run *store.MonitorRun
	var err error
	for range 3 {
		f.reconcile(t)
		run, err = f.reconciler.Store.GetMonitorRun(t.Context(), f.monitor.Namespace, f.runID)
		require.NoError(t, err)
		if run.Phase == repositoryMonitorRunPhaseSucceeded || run.Phase == repositoryMonitorRunPhaseFailed {
			break
		}
	}
	require.Equal(t, repositoryMonitorRunPhaseSucceeded, run.Phase)
	require.NotEmpty(t, f.statuses, "a stop on a selected author's pull request must publish its readiness")
	require.Equal(t, repositoryMonitorStatusFailure, f.statuses[len(f.statuses)-1].State)
}

func TestRepositoryMonitorAskRefusesPullRequestFromAnotherAuthor(t *testing.T) {
	t.Parallel()
	server := newRepositoryMonitorSinglePullRequestServerWithBodyAndAuth(t, 31, repositoryMonitorAuthorTestPullRequestJSON(31, "bob"), "Bearer forge-token")
	t.Cleanup(server.Close)
	monitor, _ := repositoryMonitorInventoryTestObjects("authors-ask")
	monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
	reconciler := &RepositoryMonitorReconciler{Store: setupControllerSQLiteStore(t), GitHubAPIBaseURL: server.URL}
	command := &store.CommandEvent{ID: "ask-authors-31", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 31}
	_, err := reconciler.repositoryMonitorAskTarget(t.Context(), monitor, command, "orka-agents", "orka", "forge-token")
	var targetErr *errRepositoryMonitorAskTarget
	require.ErrorAs(t, err, &targetErr)
	require.Equal(t, "pull request author is not selected", targetErr.reason)
}

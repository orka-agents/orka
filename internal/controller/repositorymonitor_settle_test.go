package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	settleTestHead = "head41"
	settleTestBase = "base41"
)

type settleTestCheck struct {
	name, status, conclusion string
}

type settleTestGitHub struct {
	mu        sync.Mutex
	pushedAt  time.Time
	checks    []settleTestCheck
	statuses  []string
	reviews   []string
	threads   bool
	noSuites  bool
	suites5xx bool
	timeline  []map[string]any
	calls     map[string]int
}

func (g *settleTestGitHub) set(fn func(*settleTestGitHub)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

func (g *settleTestGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/repos/orka-agents/orka")
	if g.calls == nil {
		g.calls = map[string]int{}
	}
	g.calls[path]++
	switch {
	case path == "/pulls/41":
		_, _ = fmt.Fprintf(w, `{"number":41,"title":"Settle","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"alice"},"base":{"ref":"main","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}`, settleTestBase, settleTestHead)
	case path == "/pulls/41/files":
		_, _ = w.Write([]byte(`[]`))
	case strings.HasPrefix(path, "/compare/"):
		_, _ = w.Write([]byte(`{"files":[]}`))
	case path == "/actions/runs":
		_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
	case path == "/commits/"+settleTestHead+"/check-suites" && g.suites5xx:
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
	case path == "/commits/"+settleTestHead+"/check-suites" && g.noSuites:
		_, _ = w.Write([]byte(`{"total_count":0,"check_suites":[]}`))
	case path == "/issues/41/timeline":
		_ = json.NewEncoder(w).Encode(g.timeline)
	case path == "/commits/"+settleTestHead+"/check-suites":
		_, _ = fmt.Fprintf(w, `{"total_count":1,"check_suites":[{"created_at":%q}]}`, g.pushedAt.UTC().Format(time.RFC3339))
	case path == "/commits/"+settleTestHead+"/check-runs":
		runs := make([]map[string]any, 0, len(g.checks))
		for i, check := range g.checks {
			runs = append(runs, map[string]any{"id": i + 1, "name": check.name, "status": check.status, "conclusion": check.conclusion, "app": map[string]any{"id": 1}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
	case path == "/commits/"+settleTestBase+"/check-runs":
		_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":99,"name":"unrelated","status":"completed","conclusion":"success","app":{"id":1}}]}`))
	case path == "/commits/"+settleTestHead+"/status":
		statuses := make([]map[string]any, 0, len(g.statuses))
		for i, state := range g.statuses {
			statuses = append(statuses, map[string]any{"id": 500 + i, "context": fmt.Sprintf("ci/status-%d", i), "state": state})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "success", "total_count": len(statuses), "statuses": statuses})
	case strings.HasSuffix(path, "/status"):
		_, _ = w.Write([]byte(`{"state":"success","total_count":0,"statuses":[]}`))
	case path == "/pulls/41/reviews":
		reviews := make([]map[string]any, 0, len(g.reviews))
		for _, login := range g.reviews {
			reviews = append(reviews, map[string]any{"commit_id": settleTestHead, "state": "COMMENTED", "user": map[string]any{"login": login}})
		}
		_ = json.NewEncoder(w).Encode(reviews)
	case r.URL.Path == "/graphql":
		nodes := []map[string]any{}
		if g.threads {
			nodes = append(nodes, map[string]any{
				"id": "PRRT_bot_1", "isResolved": false, "isOutdated": false, "path": "pkg/handler.go", "line": 42,
				"comments": map[string]any{"nodes": []map[string]any{{"id": "PRRC_bot_1", "updatedAt": "2026-11-24T00:00:00Z", "author": map[string]any{"__typename": "Bot", "login": "coderabbitai"}, "body": "Handle nil error here."}}},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}}}}}})
	default:
		http.NotFound(w, r)
	}
}

type settleTestEnv struct {
	github     *settleTestGitHub
	monitor    *corev1alpha1.RepositoryMonitor
	reconciler *RepositoryMonitorReconciler
	store      store.RepositoryMonitorStore
	pr         repositoryMonitorPullRequest
	item       *store.MonitorItem
}

func newSettleTestEnv(t *testing.T, name string, settle *corev1alpha1.RepositoryMonitorRepairSettleSpec, findings bool) *settleTestEnv {
	t.Helper()
	ctx := context.Background()
	github := &settleTestGitHub{pushedAt: time.Now().Add(-15 * time.Minute)}
	server := httptest.NewServer(github)
	t.Cleanup(server.Close)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	monitor.Spec.Branch = "main"
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Repair.Settle = settle
	monitor.Spec.Repair.ExternalComments = corev1alpha1.RepositoryMonitorRepairExternalCommentsSpec{Enabled: true, RequireAuthorPermission: "write", AllowedBots: []string{"coderabbitai[bot]"}}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	monitorStore := setupControllerSQLiteStore(t)
	reconciler := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore, GitHubAPIBaseURL: server.URL}
	pr := repositoryMonitorPullRequest{Number: 41, State: "open", BaseBranch: "main", BaseSHA: settleTestBase, HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadSHA: settleTestHead, MergeableState: "clean"}
	item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
	if findings {
		record := &store.ReviewRecord{ID: "review-41", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 41, HeadSHA: settleTestHead, Verdict: repositoryMonitorReviewVerdictNeedsChanges, Summary: "Missing nil check.", Repairable: true, ValidationStatus: repositoryMonitorValidationStatusNotRun}
		if err := monitorStore.CreateReviewRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		item.LastReviewID, item.LastVerdict, item.LastReviewedHeadSHA = record.ID, record.Verdict, record.HeadSHA
		if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	return &settleTestEnv{github: github, monitor: monitor, reconciler: reconciler, store: monitorStore, pr: pr, item: item}
}

func settleTestSpec(quiet, grace, maxWait time.Duration) *corev1alpha1.RepositoryMonitorRepairSettleSpec {
	return &corev1alpha1.RepositoryMonitorRepairSettleSpec{
		QuietPeriod:   &metav1.Duration{Duration: quiet},
		ReviewerGrace: &metav1.Duration{Duration: grace},
		MaxWait:       &metav1.Duration{Duration: maxWait},
	}
}

func (e *settleTestEnv) try(t *testing.T) bool {
	t.Helper()
	run := &store.MonitorRun{ID: "poll", MonitorNamespace: e.monitor.Namespace, MonitorName: e.monitor.Name, Trigger: "workflow", StartedAt: time.Now()}
	handled, err := e.reconciler.tryRepositoryMonitorAutomaticRepair(context.Background(), e.monitor, run, "orka-agents", "orka", e.pr, e.item, false)
	if err != nil {
		t.Fatalf("tryRepositoryMonitorAutomaticRepair() error = %v", err)
	}
	return handled
}

func (e *settleTestEnv) commands(t *testing.T) []store.CommandEvent {
	t.Helper()
	commands, _, err := e.store.ListCommandEvents(context.Background(), store.CommandEventFilter{Namespace: e.monitor.Namespace, MonitorName: e.monitor.Name, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	return commands
}

func (e *settleTestEnv) prompt(t *testing.T, intent string) string {
	t.Helper()
	ctx := context.Background()
	input, stored, err := e.reconciler.repositoryMonitorRepairTaskInput(ctx, e.monitor, intent, "repair-task", "orka-agents/orka", e.pr)
	if err != nil || stored != "" {
		t.Fatalf("repositoryMonitorRepairTaskInput() stored=%q err=%v", stored, err)
	}
	prompt, err := e.reconciler.buildRepositoryMonitorRepairPromptWithCI(ctx, e.monitor, intent, "orka-agents/orka", e.pr, e.item, input)
	if err != nil {
		t.Fatal(err)
	}
	return prompt
}

func (e *settleTestEnv) wakeups(t *testing.T) []store.MonitorRun {
	t.Helper()
	runs, _, err := e.store.ListMonitorRuns(context.Background(), store.MonitorRunFilter{Namespace: e.monitor.Namespace, MonitorName: e.monitor.Name, Phase: repositoryMonitorRunPhaseQueued, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func TestEvaluateRepositoryMonitorSettle(t *testing.T) {
	t.Parallel()
	config := repositoryMonitorSettleConfig{quietPeriod: 2 * time.Minute, reviewerGrace: 10 * time.Minute, maxWait: 45 * time.Minute}
	now := time.Now()
	tests := []struct {
		name         string
		obs          repositoryMonitorHeadObservation
		wantSettled  bool
		wantReview   bool
		wantWaiting  string
		wantDeadline time.Duration
		wantPending  int
	}{
		{name: "quiet period holds repair and review", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-30 * time.Second)}, wantWaiting: "Waiting for a quiet period", wantDeadline: 90 * time.Second},
		{name: "second push restarts the wait", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-time.Second)}, wantWaiting: "Waiting for a quiet period", wantDeadline: 119 * time.Second},
		{name: "running checks hold the repair but not the review", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-5 * time.Minute), pendingChecks: []string{"a", "b", "c"}}, wantReview: true, wantWaiting: "Waiting for 3 checks", wantDeadline: 40 * time.Minute, wantPending: 3},
		{name: "missing reviewer holds both until grace", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-5 * time.Minute), missingReviewers: []string{"bot"}}, wantWaiting: "Waiting for 1 reviewer", wantDeadline: 5 * time.Minute},
		{name: "checks and reviewers are named together", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-5 * time.Minute), pendingChecks: []string{"a", "b", "c"}, missingReviewers: []string{"bot"}}, wantWaiting: "Waiting for 3 checks and 1 reviewer", wantDeadline: 5 * time.Minute, wantPending: 3},
		{name: "reviewer grace passed", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-11 * time.Minute), missingReviewers: []string{"bot"}}, wantSettled: true, wantReview: true},
		{name: "maxWait goes ahead with pending checks", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-50 * time.Minute), pendingChecks: []string{"slow"}, missingReviewers: []string{"bot"}}, wantSettled: true, wantReview: true, wantPending: 1},
		{name: "unknown push time acts as before", obs: repositoryMonitorHeadObservation{pendingChecks: []string{"a"}}, wantSettled: true, wantReview: true},
		{name: "settled head", obs: repositoryMonitorHeadObservation{pushedAt: now.Add(-3 * time.Minute)}, wantSettled: true, wantReview: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := evaluateRepositoryMonitorSettle(config, tt.obs, now)
			if state.settled != tt.wantSettled || state.reviewReady != tt.wantReview || state.waiting != tt.wantWaiting || len(state.pendingChecks) != tt.wantPending {
				t.Fatalf("state = %+v, want settled=%t review=%t waiting=%q pending=%d", state, tt.wantSettled, tt.wantReview, tt.wantWaiting, tt.wantPending)
			}
			if tt.wantDeadline != 0 {
				if got := state.deadline.Sub(now); got < tt.wantDeadline-time.Second || got > tt.wantDeadline+time.Second {
					t.Fatalf("deadline in %s, want about %s", got, tt.wantDeadline)
				}
			}
		})
	}
}

func TestRepositoryMonitorSettleConfigIsOptIn(t *testing.T) {
	t.Parallel()
	monitor := &corev1alpha1.RepositoryMonitor{}
	monitor.Spec.Repair.Enabled = true
	if _, ok := repositoryMonitorSettleConfigFor(monitor); ok {
		t.Fatal("settling is on without spec.repair.settle")
	}
	monitor.Spec.Repair.Settle = &corev1alpha1.RepositoryMonitorRepairSettleSpec{}
	config, ok := repositoryMonitorSettleConfigFor(monitor)
	if !ok || config.quietPeriod != 2*time.Minute || config.reviewerGrace != 10*time.Minute || config.maxWait != 45*time.Minute {
		t.Fatalf("defaults = %+v ok=%t", config, ok)
	}
	monitor.Spec.Repair.Settle = settleTestSpec(time.Minute, time.Minute, 0)
	if _, ok := repositoryMonitorSettleConfigFor(monitor); ok {
		t.Fatal("maxWait 0 did not turn settling off")
	}
}

func TestRepositoryMonitorSettleHoldsRepairUntilChecksFinishThenRepairsOnce(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-checks", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.threads = true
		g.checks = []settleTestCheck{{"build", "completed", "failure"}, {"tests", "in_progress", ""}}
	})
	if !env.try(t) {
		t.Fatal("a settling head was not held")
	}
	if commands := env.commands(t); len(commands) != 0 {
		t.Fatalf("repair started while a check was still running: %+v", commands)
	}
	if env.item.SkipReason != repositoryMonitorSkipReasonSettling {
		t.Fatalf("skip reason = %q, want settling", env.item.SkipReason)
	}
	events := repositoryMonitorTestEvents(t, env.store, env.monitor, repositoryMonitorEventItemSkipped)
	if len(events) != 1 || !strings.Contains(events[0].Summary, "Waiting for 1 check") || !strings.Contains(events[0].MetadataJSON, repositoryMonitorSettleEventDeadlineField) {
		t.Fatalf("settling events = %+v, want one naming the wait and the deadline", events)
	}
	env.try(t)
	if again := repositoryMonitorTestEvents(t, env.store, env.monitor, repositoryMonitorEventItemSkipped); len(again) != 1 {
		t.Fatalf("a repeated poll recorded %d settling events, want 1", len(again))
	}

	env.github.set(func(g *settleTestGitHub) { g.checks[0] = settleTestCheck{"build", "in_progress", ""} })
	env.try(t)
	if changed := repositoryMonitorTestEvents(t, env.store, env.monitor, repositoryMonitorEventItemSkipped); len(changed) != 2 {
		t.Fatalf("a changed wait recorded %d settling events, want 2", len(changed))
	}

	env.github.set(func(g *settleTestGitHub) { g.checks[0] = settleTestCheck{"build", "completed", "failure"} })
	env.try(t)
	env.try(t)
	if back := repositoryMonitorTestEvents(t, env.store, env.monitor, repositoryMonitorEventItemSkipped); len(back) != 3 {
		t.Fatalf("a wait that returned to an earlier state recorded %d settling events, want 3", len(back))
	}

	env.github.set(func(g *settleTestGitHub) { g.checks[1] = settleTestCheck{"tests", "completed", "success"} })
	if !env.try(t) {
		t.Fatal("a settled head was not repaired")
	}
	commands := env.commands(t)
	if len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFix {
		t.Fatalf("commands = %+v, want exactly one fix", commands)
	}
	prompt := env.prompt(t, repositoryMonitorCommandIntentFix)
	for _, want := range []string{`"failingChecks"`, `"build"`, "Missing nil check.", "PRRT_bot_1"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("combined fix prompt lacks %s:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, `"pendingChecks"`) {
		t.Fatalf("settled prompt lists pending checks:\n%s", prompt)
	}
	if !repositoryMonitorRepairPromptInstructionsMatch(prompt, repositoryMonitorCommandIntentFix) {
		t.Fatal("combined fix prompt fails the instructions match")
	}
}

func TestRepositoryMonitorSettleWithoutFindingsFallsBackToFixCI(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-ci-only", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) { g.checks = []settleTestCheck{{"build", "completed", "failure"}} })
	if !env.try(t) {
		t.Fatal("settled head with a broken check was not repaired")
	}
	if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFixCI {
		t.Fatalf("commands = %+v, want one fix_ci", commands)
	}
}

func TestRepositoryMonitorSettleWaitsForListedReviewerUntilGrace(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-reviewer", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-3 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	if !env.try(t) || len(env.commands(t)) != 0 || env.item.SkipReason != repositoryMonitorSkipReasonSettling {
		t.Fatalf("repair was not held for the listed reviewer: skip=%q commands=%+v", env.item.SkipReason, env.commands(t))
	}
	events := repositoryMonitorTestEvents(t, env.store, env.monitor, repositoryMonitorEventItemSkipped)
	if len(events) != 1 || !strings.Contains(events[0].Summary, "Waiting for 1 reviewer") {
		t.Fatalf("events = %+v, want a wait for one reviewer", events)
	}
	env.github.set(func(g *settleTestGitHub) { g.reviews = []string{"coderabbitai[bot]"} })
	env.try(t)
	if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFix {
		t.Fatalf("commands after the reviewer reviewed = %+v, want one fix", commands)
	}
}

func TestRepositoryMonitorSettleGoesAheadAfterReviewerGrace(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-grace", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-11 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	env.try(t)
	if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFix {
		t.Fatalf("commands = %+v, want one fix once the reviewer grace passed", commands)
	}
}

func TestRepositoryMonitorSettleMaxWaitRepairsAndMarksPendingChecks(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-maxwait", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-50 * time.Minute)
		g.checks = []settleTestCheck{{"build", "completed", "failure"}, {"tests", "in_progress", ""}}
	})
	env.try(t)
	if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFix {
		t.Fatalf("commands = %+v, want one fix once maxWait passed", commands)
	}
	prompt := env.prompt(t, repositoryMonitorCommandIntentFix)
	decoded, ok := repositoryMonitorRepairPromptInput(prompt)
	var pending []string
	if !ok || json.Unmarshal(decoded["pendingChecks"], &pending) != nil || len(pending) != 1 || pending[0] != "tests" || !strings.Contains(prompt, `"build"`) {
		t.Fatalf("maxWait prompt does not mark the running check as pending (pending=%v ok=%t):\n%s", pending, ok, prompt)
	}
}

func TestRepositoryMonitorWithoutSettleActsOnPartialCI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		settle *corev1alpha1.RepositoryMonitorRepairSettleSpec
	}{
		{name: "no settle block"},
		{name: "maxWait zero", settle: settleTestSpec(time.Minute, time.Minute, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newSettleTestEnv(t, "settle-off", tt.settle, true)
			env.github.set(func(g *settleTestGitHub) {
				g.pushedAt = time.Now()
				g.checks = []settleTestCheck{{"build", "completed", "failure"}, {"tests", "in_progress", ""}}
			})
			env.try(t)
			if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFixCI {
				t.Fatalf("commands = %+v, want today's immediate fix_ci", commands)
			}
			if env.item.SkipReason == repositoryMonitorSkipReasonSettling {
				t.Fatal("a monitor without settling reported settling")
			}
		})
	}
}

func TestRepositoryMonitorSettleIgnoresItsOwnReadinessStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-readiness", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
		g.statuses = []string{"pending", "pending"}
	})
	if err := env.reconciler.recordRepositoryMonitorGitHubMutation(ctx, env.monitor, &store.GitHubMutationRecord{ID: "ready", Operation: repositoryMonitorReadinessOperation, TargetSHA: settleTestHead, ExternalID: "500"}); err != nil {
		t.Fatal(err)
	}
	state, enabled, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
	if err != nil || !enabled {
		t.Fatalf("repositoryMonitorSettleState() enabled=%t err=%v", enabled, err)
	}
	if state.settled || state.waiting != "Waiting for 1 check" {
		t.Fatalf("state = %+v, want only the foreign pending status to count", state)
	}
	env.github.set(func(g *settleTestGitHub) {
		g.checks = []settleTestCheck{{"build", "completed", "failure"}}
		g.statuses = []string{"success", "pending"}
	})
	state, _, err = env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
	if err != nil || state.settled || state.waiting != "Waiting for 1 check" {
		t.Fatalf("state with a failed check and a pending status = %+v err=%v, want the pending status to count", state, err)
	}
}

func TestRepositoryMonitorSettleHoldsReviewUntilQuietPeriod(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-review", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.monitor.Spec.Repair.ExternalComments = corev1alpha1.RepositoryMonitorRepairExternalCommentsSpec{}
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-20 * time.Second)
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	process := func(id string) {
		t.Helper()
		run := &store.MonitorRun{ID: id, MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, StartedAt: time.Now()}
		if _, _, _, err := env.reconciler.processPullRequestInventoryRun(ctx, env.monitor, run, "orka-agents", "orka"); err != nil {
			t.Fatal(err)
		}
	}
	taskCount := func() int { return repositoryMonitorTestTaskCount(t, env.reconciler) }
	process("quiet-1")
	if taskCount() != 0 {
		t.Fatal("a head was reviewed inside the quiet period")
	}
	env.github.set(func(g *settleTestGitHub) { g.pushedAt = time.Now().Add(-5 * time.Second) })
	env.reconciler.settlePushed = nil
	process("quiet-2")
	if taskCount() != 0 {
		t.Fatal("a second push did not restart the quiet period")
	}
	env.github.set(func(g *settleTestGitHub) { g.pushedAt = time.Now().Add(-2 * time.Minute) })
	env.reconciler.settlePushed = nil
	process("quiet-3")
	if taskCount() != 1 {
		t.Fatalf("review tasks = %d, want one review once the quiet period passed even with a check still running", taskCount())
	}
}

func TestRepositoryMonitorSettleWakesAtDeadlineWithoutPollOrEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-wake", settleTestSpec(4*time.Second, 0, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now()
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: env.monitor.Name}}
	if err := env.store.CreateMonitorRun(ctx, &store.MonitorRun{ID: "event-run", MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: "workflow", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	first, err := env.reconciler.Reconcile(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	wakeups := env.wakeups(t)
	if len(wakeups) != 1 {
		t.Fatalf("queued runs = %+v, want one wake-up run", wakeups)
	}
	if first.RequeueAfter <= 0 || first.RequeueAfter > time.Until(wakeups[0].StartedAt)+time.Second {
		t.Fatalf("Reconcile() requeue = %s, want the controller to come back at the wake-up deadline in %s", first.RequeueAfter, time.Until(wakeups[0].StartedAt))
	}
	if len(wakeups) != 1 || !strings.HasPrefix(wakeups[0].ID, "settle-") || wakeups[0].TargetNumber != 41 || wakeups[0].TargetSHA != settleTestHead || !wakeups[0].StartedAt.After(time.Now()) {
		t.Fatalf("queued runs = %+v, want one wake-up run in the future for the head", wakeups)
	}
	if commands := env.commands(t); len(commands) != 0 {
		t.Fatalf("repair started inside the quiet period: %+v", commands)
	}
	time.Sleep(time.Until(wakeups[0].StartedAt) + 100*time.Millisecond)
	if _, err := env.reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFix {
		t.Fatalf("commands after the deadline = %+v, want one fix queued by the wake-up run", commands)
	}
	done, err := env.store.GetMonitorRun(ctx, "default", wakeups[0].ID)
	if err != nil || done.Phase == repositoryMonitorRunPhaseQueued {
		t.Fatalf("wake-up run = %+v err=%v, want it processed", done, err)
	}
}

func TestRepositoryMonitorWorkflowPollIgnoresFutureWakeups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-poll", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	if err := env.store.UpsertMonitorItem(ctx, env.item); err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateMonitorRun(ctx, &store.MonitorRun{ID: "settle-future", MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: repositoryMonitorRunTriggerSettle, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := env.reconciler.queueRepositoryMonitorWorkflowPoll(ctx, env.monitor); err != nil {
		t.Fatal(err)
	}
	runs := env.wakeups(t)
	if len(runs) != 2 {
		t.Fatalf("queued runs = %+v, want the future wake-up plus a poll run", runs)
	}
}

func TestRepositoryMonitorCommandsSkipSettling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-command", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-10 * time.Second)
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	command := &store.CommandEvent{ID: "cmd-fix-settling", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 41, Source: "api", Intent: repositoryMonitorCommandIntentFix, HeadSHA: settleTestHead, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := env.store.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	run := &store.MonitorRun{ID: "run-fix-settling", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, StartedAt: time.Now()}
	handled, created, err := env.reconciler.tryProcessPullRequestCommandRun(ctx, env.monitor, run, "orka-agents", "orka", env.pr, env.item)
	if err != nil || !handled || created != 1 {
		t.Fatalf("tryProcessPullRequestCommandRun() handled=%t created=%d err=%v, want the fix to run at once", handled, created, err)
	}
	if env.item.SkipReason == repositoryMonitorSkipReasonSettling {
		t.Fatal("a command was held by settling")
	}
}

func TestRepositoryMonitorSettlePushTimeUsesOnlyGitHubServerTimes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name        string
		mutate      func(*settleTestGitHub, time.Time)
		wantSettled bool
		wantWait    time.Duration
	}{
		{
			name: "future committer date cannot hold the head",
			mutate: func(g *settleTestGitHub, now time.Time) {
				g.noSuites = true
				g.timeline = []map[string]any{{"event": "committed", "sha": settleTestHead, "committer": map[string]any{"date": now.Add(48 * time.Hour).UTC().Format(time.RFC3339)}}}
			},
			wantSettled: true,
		},
		{
			name: "past committer date cannot skip the wait",
			mutate: func(g *settleTestGitHub, now time.Time) {
				g.noSuites = true
				g.checks = []settleTestCheck{{"tests", "queued", ""}}
				g.timeline = []map[string]any{{"event": "head_ref_force_pushed", "commit_id": settleTestHead, "created_at": now.Add(-20 * time.Second).UTC().Format(time.RFC3339)}, {"event": "committed", "sha": settleTestHead, "committer": map[string]any{"date": now.Add(-48 * time.Hour).UTC().Format(time.RFC3339)}}}
			},
			wantWait: time.Minute,
		},
		{
			name: "recent committer date stands in when GitHub reports no push time",
			mutate: func(g *settleTestGitHub, now time.Time) {
				g.noSuites = true
				g.timeline = []map[string]any{{"event": "committed", "sha": settleTestHead, "committer": map[string]any{"date": now.Add(-30 * time.Second).UTC().Format(time.RFC3339)}}}
			},
			wantWait: 30 * time.Second,
		},
		{
			name: "future check suite time is clamped to now",
			mutate: func(g *settleTestGitHub, now time.Time) {
				g.pushedAt = now.Add(48 * time.Hour)
			},
			wantWait: time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newSettleTestEnv(t, "settle-push-time", settleTestSpec(time.Minute, 0, 45*time.Minute), false)
			env.github.set(func(g *settleTestGitHub) { tt.mutate(g, time.Now()) })
			state, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
			if err != nil {
				t.Fatal(err)
			}
			if state.settled != tt.wantSettled {
				t.Fatalf("state = %+v, want settled=%t", state, tt.wantSettled)
			}
			if tt.wantWait != 0 {
				if until := time.Until(state.deadline); until > tt.wantWait || until < tt.wantWait-30*time.Second {
					t.Fatalf("deadline in %s, want within %s", until, tt.wantWait)
				}
			}
		})
	}
}

func TestRepositoryMonitorSettleHoldingRepairDoesNotHoldTheReview(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-review-not-held", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.checks = []settleTestCheck{{"build", "completed", "failure"}, {"tests", "in_progress", ""}}
		g.reviews = []string{"coderabbitai[bot]"}
	})
	if env.try(t) {
		t.Fatal("a repair held for CI also stopped the review of an unreviewed head")
	}
	if commands := env.commands(t); len(commands) != 0 {
		t.Fatalf("repair started while a check was still running: %+v", commands)
	}
	if env.item.SkipReason != repositoryMonitorSkipReasonSettling {
		t.Fatalf("skip reason = %q, want settling recorded for the held repair", env.item.SkipReason)
	}
}

func TestRepositoryMonitorSettledIntentKeepsReviewFirstOrdering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-ordering", settleTestSpec(time.Minute, 0, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.threads = true
		g.checks = []settleTestCheck{{"build", "completed", "failure"}}
	})
	tests := []struct {
		name                 string
		reviewFirst, ciFirst bool
		want                 string
	}{
		{name: "head not yet reviewed under requireGreenCI repairs CI only", reviewFirst: true, ciFirst: true, want: repositoryMonitorCommandIntentFixCI},
		{name: "reviewed head repairs threads and CI together", reviewFirst: true, want: repositoryMonitorCommandIntentFix},
		{name: "unlabelled scope repairs threads and CI together", want: repositoryMonitorCommandIntentFix},
	}
	for _, tt := range tests {
		got, err := env.reconciler.repositoryMonitorAutomaticRepairIntent(ctx, env.monitor, "orka-agents", "orka", env.pr, env.item, true, tt.reviewFirst, tt.ciFirst)
		if err != nil || got != tt.want {
			t.Fatalf("%s: intent = %q err=%v, want %q", tt.name, got, err, tt.want)
		}
	}
}

func TestRepositoryMonitorSettleLookupFailureDoesNotFailACommandPrompt(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-best-effort", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), true)
	env.github.set(func(g *settleTestGitHub) {
		g.suites5xx = true
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	prompt := env.prompt(t, repositoryMonitorCommandIntentFix)
	if strings.Contains(prompt, `"pendingChecks"`) || !strings.Contains(prompt, "Missing nil check.") {
		t.Fatalf("prompt = %s, want the findings without pending checks", prompt)
	}
}

func TestRepositoryMonitorDormantWakeupDoesNotBlockScheduledRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-dormant", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	if err := env.store.CreateMonitorRun(ctx, &store.MonitorRun{ID: "settle-dormant-run", MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: repositoryMonitorRunTriggerSettle, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	active, err := env.reconciler.activeMonitorRunExists(ctx, env.monitor)
	if err != nil || active {
		t.Fatalf("activeMonitorRunExists() = %t err=%v, want a dormant wake-up not to count as active", active, err)
	}
	processed, requeueAfter, err := env.reconciler.processNextQueuedMonitorRun(ctx, env.monitor, "orka-agents", "orka")
	if err != nil || processed != nil || requeueAfter != 0 {
		t.Fatalf("processNextQueuedMonitorRun() = %+v, %s, %v, want to leave the dormant wake-up and not stop the reconcile", processed, requeueAfter, err)
	}
}

package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorPreservesCurrentReviewOnOlderPoll(t *testing.T) {
	t.Parallel()
	for _, phase := range []corev1alpha1.TaskPhase{corev1alpha1.TaskPhasePending, corev1alpha1.TaskPhaseRunning, corev1alpha1.TaskPhaseSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			body := strings.Replace(repositoryMonitorBackoffPullRequests, `"number":7`, `"number":7,"updated_at":"2026-01-02T00:00:00Z"`, 1)
			r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "review-race", body, nil)
			poll := func(run *store.MonitorRun, want int) *store.MonitorItem {
				t.Helper()
				_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
				require.NoError(t, err)
				require.Equal(t, want, created)
				item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
				require.NoError(t, err)
				return item
			}
			first := poll(&store.MonitorRun{ID: "current", Trigger: "schedule"}, 1)
			require.True(t, first.GitHubUpdatedAt.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)))
			var tasks corev1alpha1.TaskList
			require.NoError(t, r.List(ctx, &tasks))
			require.Len(t, tasks.Items, 1)
			task := tasks.Items[0].DeepCopy()
			task.Status.Phase = phase
			if phase == corev1alpha1.TaskPhaseSucceeded {
				task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
				require.NoError(t, db.SaveResult(ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelope(t, 7, "head7", repositoryMonitorReviewVerdictPassed)))
			}
			require.NoError(t, r.Update(ctx, task))
			if phase == corev1alpha1.TaskPhaseSucceeded {
				_, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
				require.NoError(t, err)
			}
			current, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
			require.NoError(t, err)
			if phase == corev1alpha1.TaskPhaseSucceeded {
				require.Equal(t, repositoryMonitorReviewVerdictPassed, current.LastVerdict)
			}
			stale := strings.NewReplacer("head7", "earlier", "2026-01-02", "2026-01-01").Replace(body)
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/repos/orka-agents/orka/pulls":
					_, _ = w.Write([]byte(stale))
				case "/repos/orka-agents/orka/pulls/7":
					_, _ = w.Write([]byte(strings.Trim(stale, "[]")))
				case "/repos/orka-agents/orka/git/ref/heads/feature":
					reads.Add(1)
					_, _ = w.Write([]byte(`{"ref":"refs/heads/feature","object":{"type":"commit","sha":"head7"}}`))
				default:
					t.Errorf("unexpected request during stale inventory: %s", req.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			original := r.GitHubAPIBaseURL
			r.GitHubAPIBaseURL = server.URL
			for _, run := range []*store.MonitorRun{
				{ID: "late-workflow", Trigger: repositoryMonitorRunTriggerWorkflow, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7, TargetSHA: "earlier"},
				{ID: "late-schedule", Trigger: "schedule"},
			} {
				require.Equal(t, current, poll(run, 0))
			}
			require.Equal(t, int32(2), reads.Load())
			r.GitHubAPIBaseURL = original
			latest := poll(&store.MonitorRun{ID: "caught-up", Trigger: "schedule"}, 0)
			require.Equal(t, current.LastReviewID, latest.LastReviewID)
			require.Equal(t, current.LastVerdict, latest.LastVerdict)
			require.NoError(t, r.List(ctx, &tasks))
			require.Len(t, tasks.Items, 1)
			require.Equal(t, task.Name, tasks.Items[0].Name)
		})
	}
}

func TestRepositoryMonitorKeepsReviewOfOmittedOpenPR(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "omitted")
	poll := func(id, trigger string, want int) *store.MonitorItem {
		t.Helper()
		run := &store.MonitorRun{ID: id, Trigger: trigger}
		_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
		require.NoError(t, err)
		require.Equal(t, want, created)
		item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
		require.NoError(t, err)
		return item
	}
	first := poll("initial", "schedule", 1)
	original := r.GitHubAPIBaseURL
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/orka-agents/orka/pulls":
			_, _ = w.Write([]byte("[]"))
		case "/repos/orka-agents/orka/pulls/7":
			lookups.Add(1)
			_, _ = w.Write([]byte(strings.Trim(repositoryMonitorBackoffPullRequests, "[]")))
		default:
			t.Errorf("unexpected request while PR was omitted: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	r.GitHubAPIBaseURL = server.URL
	require.Equal(t, first, poll("omitted", repositoryMonitorRunTriggerWorkflow, 0))
	require.Equal(t, int32(1), lookups.Load())
	r.GitHubAPIBaseURL = original
	require.Equal(t, first.LastReviewID, poll("returned", "schedule", 0).LastReviewID)

	var tasks corev1alpha1.TaskList
	require.NoError(t, r.List(ctx, &tasks))
	require.Len(t, tasks.Items, 1)
	task := &tasks.Items[0]
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	require.NoError(t, db.SaveResult(ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelope(t, 7, "head7", repositoryMonitorReviewVerdictPassed)))
	require.NoError(t, r.Update(ctx, task))
	ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	require.NoError(t, err)
	require.True(t, ingested)
	require.Equal(t, repositoryMonitorReviewVerdictPassed, poll("settled", "schedule", 0).LastVerdict)
}

func TestRepositoryMonitorLimitsOmittedPullRequestLookups(t *testing.T) {
	t.Parallel()
	const detail = `{"number":7,"state":"open","user":{"login":"alice"},"labels":[{"name":"review"}],"head":{"sha":"head7","ref":"feature","repo":{"full_name":"orka-agents/orka"}},"base":{"ref":"main","sha":"base"}}`
	for _, tc := range []struct {
		name, old, replacement string
		skip, keep             bool
	}{
		{name: "same open PR", keep: true},
		{name: "closed", old: `"open"`, replacement: `"closed"`},
		{name: "draft", old: `"state"`, replacement: `"draft":true,"state"`},
		{name: "merged", old: `"state"`, replacement: `"merged":true,"state"`},
		{name: "other PR", old: `"number":7`, replacement: `"number":8`},
		{name: "pushed", old: "head7", replacement: "next"},
		{name: "renamed", old: "feature", replacement: "other"},
		{name: "fork", old: "orka-agents/orka", replacement: "someone/orka"},
		{name: "retargeted", old: "main", replacement: "stable"},
		{name: "base advanced", old: `"sha":"base"`, replacement: `"sha":"other"`},
		{name: "not selected", old: `"review"`, replacement: `"unrelated"`},
		{name: "protected", old: `{"name":"review"}`, replacement: `{"name":"review"},{"name":"blocked"}`},
		{name: "other author", old: "alice", replacement: "bob"},
		{name: "author excluded"},
		{name: "not found"},
		{name: "unavailable"},
		{name: "expired", skip: true},
		{name: "command", skip: true},
		{name: "requesters", skip: true},
		{name: "completed", skip: true},
		{name: "stopped", skip: true},
		{name: "no task", skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("omitted")
			monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"review"}
			monitor.Spec.Policy.ProtectedLabels = []string{"blocked"}
			run := &store.MonitorRun{Trigger: "schedule"}
			item := &store.MonitorItem{Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: "head7", HeadBranch: "feature", BaseBranch: "main", BaseSHA: "base", Author: "alice", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: "monrev-review", UpdatedAt: time.Now()}
			switch tc.name {
			case "expired":
				item.UpdatedAt = item.UpdatedAt.Add(-repositoryMonitorStaleHeadReadWindow)
			case "command":
				run.CommandEventID = "requested"
			case "requesters":
				monitor.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{}
			case "completed":
				item.LastVerdict = repositoryMonitorReviewVerdictPassed
			case "stopped":
				item.SkipReason = repositoryMonitorIssueSkipStoppedByCommand
			case "no task":
				item.LastReviewID = ""
			case "author excluded":
				monitor.Spec.Targets.PullRequests.Authors = []string{"bob"}
			}
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				reads.Add(1)
				switch tc.name {
				case "not found":
					w.WriteHeader(http.StatusNotFound)
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					_, _ = w.Write([]byte(strings.Replace(detail, tc.old, tc.replacement, 1)))
				}
			}))
			defer server.Close()
			r := &RepositoryMonitorReconciler{GitHubAPIBaseURL: server.URL}
			got := r.repositoryMonitorOmittedPRStillUnderReview(t.Context(), monitor, run, "orka-agents", "orka", "", item)
			require.Equal(t, tc.keep, got)
			if tc.skip {
				require.Zero(t, reads.Load())
			} else {
				require.Equal(t, int32(1), reads.Load())
			}
		})
	}
}

func TestRepositoryMonitorSkipsTimestampOnlyPullRequestWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	body := strings.Replace(repositoryMonitorBackoffPullRequests, `"number":7`, `"number":7,"updated_at":"2026-01-02T00:00:00Z"`, 1)
	r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "timestamp-only", body, nil)
	counted := &countingMonitorStore{RepositoryMonitorStore: db}
	r.Store = counted
	poll := func(id string, want int) {
		t.Helper()
		run := &store.MonitorRun{ID: id, Trigger: "schedule"}
		_, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, run, "orka-agents", "orka")
		require.NoError(t, err)
		require.Equal(t, want, created)
	}
	poll("initial", 1)
	poll("pending", 0)
	counted.resetCounts()

	var response atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/repos/orka-agents/orka/pulls" {
			t.Errorf("unexpected request: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(response.Load().(string)))
	}))
	defer server.Close()
	r.GitHubAPIBaseURL = server.URL
	for i := 1; i <= 10; i++ {
		updated := time.Date(2026, 1, 2, 0, i, 0, 0, time.UTC)
		response.Store(strings.Replace(body, "2026-01-02T00:00:00Z", updated.Format(time.RFC3339), 1))
		poll(updated.Format("1504"), 0)
	}
	require.Zero(t, counted.upsertItemCalls.Load())
	require.Zero(t, counted.createEventCalls.Load())
	response.Store(strings.Replace(response.Load().(string), `"number":7`, `"number":7,"title":"Renamed"`, 1))
	poll("rename", 0)
	require.EqualValues(t, 1, counted.upsertItemCalls.Load())
	require.EqualValues(t, 1, counted.createEventCalls.Load())
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	require.NoError(t, err)
	require.Equal(t, "Renamed", item.Title)
	require.True(t, item.GitHubUpdatedAt.Equal(time.Date(2026, 1, 2, 0, 10, 0, 0, time.UTC)))

	issue := &store.MonitorItem{Kind: repositoryMonitorIssueKind, GitHubUpdatedAt: item.GitHubUpdatedAt}
	changed := *issue
	changed.GitHubUpdatedAt = changed.GitHubUpdatedAt.Add(time.Second)
	require.True(t, monitorItemMeaningfullyChanged(issue, &changed))
}

func TestRepositoryMonitorLimitsConflictingHeadChecks(t *testing.T) {
	t.Parallel()
	monitor, _ := repositoryMonitorInventoryTestObjects("recent")
	now := time.Now().UTC()
	const repo = "orka-agents/orka"
	current := repositoryMonitorPullRequest{
		Number: 7, HeadSHA: "current", HeadBranch: "feature", BaseBranch: "main", BaseSHA: "base", HeadRepo: repo, UpdatedAt: now.Add(-2 * time.Minute),
	}
	item := repositoryMonitorItemFromPullRequest(monitor, current, nil)
	item.LastVerdict, item.LastReviewID, item.UpdatedAt = repositoryMonitorRunPhaseQueued, "review", now.Add(-time.Minute)
	for _, name := range []string{
		"same", "newer", "missing", "older", "tie", "no forge timestamp", "legacy timestamp", "expired", "future",
		"other monitor", "other PR", "fork", "other branch", "base changed", "retargeted", "manual", "command", "exhaustive", "event",
		"no review", "failed", "wrong reviewed head", "current reviewed", "empty head",
	} {
		t.Run(name, func(t *testing.T) {
			run := &store.MonitorRun{Trigger: "schedule"}
			prev, pr := *item, current
			pr.HeadSHA = "different"
			want := ""
			switch name {
			case "same":
				pr.HeadSHA = current.HeadSHA
			case "newer":
				pr.UpdatedAt = now
			case "missing":
				require.Empty(t, repositoryMonitorRecentReviewHead(monitor, run, repo, pr, nil, now))
				return
			case "older":
				pr.UpdatedAt = now.Add(-3 * time.Minute)
				want = current.HeadSHA
			case "tie":
				want = current.HeadSHA
			case "no forge timestamp":
				pr.UpdatedAt = time.Time{}
				want = current.HeadSHA
			case "legacy timestamp":
				prev.GitHubUpdatedAt = prev.UpdatedAt
				pr.UpdatedAt = now
				want = current.HeadSHA
			case "expired":
				prev.UpdatedAt = now.Add(-repositoryMonitorStaleHeadReadWindow)
			case "future":
				prev.UpdatedAt = now.Add(time.Second)
			case "other monitor":
				prev.MonitorName = "different"
			case "other PR":
				pr.Number++
			case "fork":
				pr.HeadRepo = "other/fork"
			case "other branch":
				pr.HeadBranch = "different"
			case "base changed":
				pr.BaseSHA = "other"
			case "retargeted":
				pr.BaseBranch = "release"
			case "manual":
				run.Trigger = "manual"
			case "event":
				run.Trigger = "pull_request_event"
			case "exhaustive":
				run.Trigger, run.ID = repositoryMonitorRunTriggerWorkflow, "exhaustive-review"
			case "command":
				run.CommandEventID = "explicit"
			case "no review":
				prev.LastReviewID = ""
			case "failed":
				prev.LastVerdict = repositoryMonitorRunPhaseFailed
			case "wrong reviewed head":
				prev.LastVerdict, prev.LastReviewedHeadSHA = repositoryMonitorReviewVerdictPassed, "other"
			case "current reviewed":
				prev.LastVerdict, prev.LastReviewedHeadSHA = repositoryMonitorReviewVerdictPassed, current.HeadSHA
				want = current.HeadSHA
			case "empty head":
				pr.HeadSHA = ""
			}
			require.Equal(t, want, repositoryMonitorRecentReviewHead(monitor, run, repo, pr, &prev, now))
		})
	}
}

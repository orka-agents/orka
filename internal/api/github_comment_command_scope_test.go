package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type commentScopePullRequest struct {
	number     int
	state      string
	draft      bool
	author     string
	base       string
	repository string
	labels     []string
	status     int
	calls      atomic.Int32
}

func (p *commentScopePullRequest) json(t *testing.T) []byte {
	t.Helper()
	labels := make([]map[string]string, 0, len(p.labels))
	for _, label := range p.labels {
		labels = append(labels, map[string]string{"name": label})
	}
	data, err := json.Marshal(map[string]any{
		"number": p.number,
		"state":  p.state,
		"draft":  p.draft,
		"user":   map[string]string{"login": p.author},
		"base":   map[string]any{"ref": p.base, "repo": map[string]string{"full_name": p.repository}},
		"head":   map[string]string{"sha": "head-sha"},
		"labels": labels,
	})
	if err != nil {
		t.Errorf("marshal pull request: %v", err)
	}
	return data
}

func newCommentScopeEnv(t *testing.T, configure func(*corev1alpha1.RepositoryMonitor)) (*commentTestEnv, *commentScopePullRequest) {
	t.Helper()
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		createdFirst(monitor)
		withResearcher(monitor)
		enabled := true
		monitor.Spec.Targets.PullRequests.Enabled = &enabled
		if configure != nil {
			configure(monitor)
		}
	})
	pr := &commentScopePullRequest{number: commentTestIssue, state: "open", author: "contributor", base: githubWebhookTestDefaultBranch, repository: "sozercan/vekil"}
	fallback := env.github.serve(t).Config.Handler
	path := fmt.Sprintf("/repos/sozercan/vekil/pulls/%d", commentTestIssue)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			fallback.ServeHTTP(w, r)
			return
		}
		pr.calls.Add(1)
		if pr.status != 0 {
			http.Error(w, "pull request lookup refused", pr.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(pr.json(t))
	}))
	t.Cleanup(server.Close)
	t.Setenv(githubAPIBaseURLEnv, server.URL)
	return env, pr
}

func resetPullRequestScope(monitor *corev1alpha1.RepositoryMonitor) {
	enabled := true
	monitor.Spec.Branch = githubWebhookTestDefaultBranch
	monitor.Spec.Targets.PullRequests = corev1alpha1.RepositoryMonitorPullRequestTarget{Enabled: &enabled, IncludeDrafts: true}
}

func TestGitHubCommentCommand_PullRequestAskGoesToTheOldestMonitorInScope(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*corev1alpha1.RepositoryMonitor)
		arrange   func(*commentScopePullRequest)
		wantFirst bool
	}{
		{name: "both in scope", wantFirst: true},
		{name: "other base branch", configure: func(m *corev1alpha1.RepositoryMonitor) { m.Spec.Branch = "release" }},
		{name: "default base branch", configure: func(m *corev1alpha1.RepositoryMonitor) { m.Spec.Branch = "" }, wantFirst: true},
		{name: "draft", arrange: func(p *commentScopePullRequest) { p.draft = true }},
		{name: "missing include label", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
		}},
		{name: "include label", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
		}, arrange: func(p *commentScopePullRequest) { p.labels = []string{"Orka:Review"} }, wantFirst: true},
		{name: "CI-only label", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
			m.Spec.Repair.CIOnlyLabels = []string{"orka:fix-ci"}
		}, arrange: func(p *commentScopePullRequest) { p.labels = []string{"orka:fix-ci"} }, wantFirst: true},
		{name: "other author", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Targets.PullRequests.Authors = []string{"someone-else"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, pr := newCommentScopeEnv(t, tc.configure)
			env.addLaterMonitor(t, resetPullRequestScope)
			if tc.arrange != nil {
				tc.arrange(pr)
			}
			payload := commentTestPayload{pullRequest: true, body: "/orka ask what changed"}
			status, response := env.deliver(t, "delivery-scope", payload)
			if status != http.StatusCreated || response["matchedMonitors"] != float64(1) {
				t.Fatalf("status = %d response = %#v, want one monitor to accept the ask", status, response)
			}
			wantFirst, wantLater := 0, 1
			if tc.wantFirst {
				wantFirst, wantLater = 1, 0
			}
			if first, later := env.commands(t), env.laterCommands(t); len(first) != wantFirst || len(later) != wantLater {
				t.Fatalf("oldest commands = %#v later commands = %#v, want %d and %d", first, later, wantFirst, wantLater)
			}
			if pr.calls.Load() != 1 || env.github.permissionCalls.Load() != 1 || env.github.identityCalls.Load() != 1 {
				t.Fatalf("pull request calls = %d other calls = %d, want one of each lookup", pr.calls.Load(), env.github.calls())
			}
		})
	}
}

func TestGitHubCommentCommand_RecordedPullRequestAskStaysPinnedWhenScopeChanges(t *testing.T) {
	env, pr := newCommentScopeEnv(t, nil)
	env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) { monitor.Spec.Branch = "release" })
	payload := commentTestPayload{pullRequest: true, body: "/orka ask what changed"}
	if status, response := env.deliver(t, "delivery-first", payload); status != http.StatusCreated {
		t.Fatalf("status = %d response = %#v, want created", status, response)
	}
	pr.base = "release"
	status, response := env.deliver(t, "delivery-again", payload)
	if status != http.StatusAccepted || response["monitorRunsCached"] != float64(1) {
		t.Fatalf("status = %d response = %#v, want a duplicate", status, response)
	}
	if first, later := env.commands(t), env.laterCommands(t); len(first) != 1 || len(later) != 0 {
		t.Fatalf("oldest commands = %#v later commands = %#v, want the recorded owner kept", first, later)
	}
	if calls := pr.calls.Load(); calls != 1 {
		t.Fatalf("pull request calls = %d, want none for the redelivery", calls)
	}
}

func TestGitHubCommentCommand_PullRequestScopeLookupIsSkippedWhenItCannotChangeTheOwner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		later   bool
		payload commentTestPayload
	}{
		{name: "one candidate", payload: commentTestPayload{pullRequest: true}},
		{name: "rejected association", later: true, payload: commentTestPayload{pullRequest: true, association: "NONE"}},
		{name: "issue", later: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, pr := newCommentScopeEnv(t, nil)
			if tc.later {
				env.addLaterMonitor(t, nil)
			}
			tc.payload.body = "/orka ask what changed"
			if status, response := env.deliver(t, "delivery-no-lookup", tc.payload); status >= http.StatusMultipleChoices {
				t.Fatalf("status = %d response = %#v, want success", status, response)
			}
			if calls := pr.calls.Load(); calls != 0 {
				t.Fatalf("pull request calls = %d, want none", calls)
			}
			if tc.payload.association == "NONE" && env.github.calls() != 0 {
				t.Fatalf("GitHub calls = %d, want none for a rejected association", env.github.calls())
			}
		})
	}
}

func TestGitHubCommentCommand_FailedPullRequestScopeLookupRecordsNothing(t *testing.T) {
	cases := map[string]func(*commentScopePullRequest){
		"not found":          func(p *commentScopePullRequest) { p.status = http.StatusNotFound },
		"forbidden":          func(p *commentScopePullRequest) { p.status = http.StatusForbidden },
		"server error":       func(p *commentScopePullRequest) { p.status = http.StatusInternalServerError },
		"other pull request": func(p *commentScopePullRequest) { p.number++ },
		"other repository":   func(p *commentScopePullRequest) { p.repository = "sozercan/other" },
		"missing base":       func(p *commentScopePullRequest) { p.base = "" },
		"missing state":      func(p *commentScopePullRequest) { p.state = "" },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			env, pr := newCommentScopeEnv(t, nil)
			env.addLaterMonitor(t, nil)
			arrange(pr)
			status, response := env.deliver(t, "delivery-lookup-failed", commentTestPayload{pullRequest: true, body: "/orka ask what changed"})
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d response = %#v, want the ask refused", status, response)
			}
			if first, later := env.commands(t), env.laterCommands(t); len(first) != 0 || len(later) != 0 {
				t.Fatalf("oldest commands = %#v later commands = %#v, want none", first, later)
			}
			if pr.calls.Load() != 1 || env.github.calls() != 0 {
				t.Fatalf("pull request calls = %d other calls = %d, want only the failed lookup", pr.calls.Load(), env.github.calls())
			}
		})
	}
}

func TestGitHubCommentCommand_PullRequestOutsideEveryScopeIsIgnored(t *testing.T) {
	for name, arrange := range map[string]func(*commentScopePullRequest){
		"other base branch": func(p *commentScopePullRequest) { p.base = "release" },
		"closed":            func(p *commentScopePullRequest) { p.state = "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			env, pr := newCommentScopeEnv(t, nil)
			env.addLaterMonitor(t, nil)
			arrange(pr)
			status, response := env.deliver(t, "delivery-unscoped", commentTestPayload{pullRequest: true, body: "/orka ask what changed"})
			requireIgnored(t, status, response, "not in the scope")
			if first, later := env.commands(t), env.laterCommands(t); len(first) != 0 || len(later) != 0 {
				t.Fatalf("oldest commands = %#v later commands = %#v, want none", first, later)
			}
		})
	}
}

func TestGitHubCommentCommand_RefusalByTheScopedPullRequestOwnerIsFinal(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(*corev1alpha1.RepositoryMonitor)
		labels     []string
		wantStatus string
	}{
		{name: "role", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Triggers.GitHub.Comments.RequireActorPermission = githubPermissionAdmin
		}, wantStatus: githubCommandStatusRejected},
		{name: "protected label", configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Policy.ProtectedLabels = []string{"hold"}
		}, labels: []string{"hold"}, wantStatus: githubCommandStatusBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, pr := newCommentScopeEnv(t, tc.configure)
			env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) {
				monitor.Spec.Triggers.GitHub.Comments.RequireActorPermission = githubPermissionWrite
				monitor.Spec.Policy.ProtectedLabels = nil
			})
			pr.labels = tc.labels
			env.deliver(t, "delivery-refused", commentTestPayload{pullRequest: true, labels: tc.labels, body: "/orka ask what changed"})
			if commands := env.commands(t); len(commands) != 1 || commands[0].Status != tc.wantStatus {
				t.Fatalf("commands = %#v, want one %s", commands, tc.wantStatus)
			}
			if later := env.laterCommands(t); len(later) != 0 {
				t.Fatalf("later commands = %#v, want no fallback", later)
			}
		})
	}
}

func TestGitHubCommentCommand_UnscopedMonitorWithoutCredentialDoesNotBlockTheOwner(t *testing.T) {
	env, pr := newCommentScopeEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Branch = "release"
		monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: "missing-forge-secret"}
	})
	env.addLaterMonitor(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		resetPullRequestScope(monitor)
		monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: githubWebhookTestGitSecret}
	})
	status, response := env.deliver(t, "delivery-missing-credential", commentTestPayload{pullRequest: true, body: "/orka ask what changed"})
	if status != http.StatusCreated || pr.calls.Load() != 1 {
		t.Fatalf("status = %d response = %#v calls = %d, want the monitor in scope to answer after one lookup", status, response, pr.calls.Load())
	}
	if first, later := env.commands(t), env.laterCommands(t); len(first) != 0 || len(later) != 1 {
		t.Fatalf("oldest commands = %#v later commands = %#v, want only the monitor in scope", first, later)
	}
}

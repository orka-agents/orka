package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	commentRequestersTestTeam       = "acme/reviewers"
	commentRequestersTestTeamPath   = "/orgs/acme/teams/reviewers"
	commentRequestersTestRepoPath   = "/repos/sozercan/vekil"
	commentRequestersTestMemberPath = commentRequestersTestTeamPath + "/memberships/" + commentTestAuthor
	commentRequestersTestOwnersPath = commentRequestersTestRepoPath + "/contents/.github/CODEOWNERS"
)

type commentRequestersGitHub struct {
	mu            sync.Mutex
	defaultBranch string
	baseBranch    string
	owners        map[string]string
	members       map[string]string
	failures      map[string]int
	bodies        map[string]string
	paths         []string
	refs          []string
}

func (g *commentRequestersGitHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path := r.URL.Path
	g.paths = append(g.paths, path)
	if status := g.failures[path]; status != 0 {
		http.Error(w, `{"message":"lookup refused"}`, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if body, ok := g.bodies[path]; ok {
		_, _ = w.Write([]byte(body))
		return
	}
	switch {
	case path == commentRequestersTestRepoPath:
		_ = json.NewEncoder(w).Encode(map[string]string{"full_name": "sozercan/vekil", "default_branch": g.defaultBranch})
	case path == fmt.Sprintf("%s/pulls/%d", commentRequestersTestRepoPath, commentTestIssue):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": commentTestIssue, "state": "open",
			"base": map[string]any{"ref": g.baseBranch, "repo": map[string]string{"full_name": "sozercan/vekil"}},
			"head": map[string]string{"ref": "feature", "sha": "head-sha"},
		})
	case strings.HasPrefix(path, commentRequestersTestRepoPath+"/contents/"):
		ref := r.URL.Query().Get("ref")
		g.refs = append(g.refs, ref)
		content, ok := g.owners[ref]
		if !ok || path != commentRequestersTestOwnersPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
	case path == commentRequestersTestTeamPath:
		_ = json.NewEncoder(w).Encode(map[string]string{"slug": "reviewers", "privacy": "closed"})
	case strings.HasPrefix(path, commentRequestersTestTeamPath+"/memberships/"):
		state, ok := g.members[strings.TrimPrefix(path, commentRequestersTestTeamPath+"/memberships/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	default:
		http.NotFound(w, r)
	}
}

func newCommentRequestersEnv(t *testing.T, requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec, configure func(*corev1alpha1.RepositoryMonitor)) (*commentTestEnv, *commentRequestersGitHub) {
	t.Helper()
	env := newCommentTestEnv(t, func(monitor *corev1alpha1.RepositoryMonitor) {
		withResearcher(monitor)
		enabled := true
		monitor.Spec.Targets.PullRequests.Enabled = &enabled
		monitor.Spec.Triggers.GitHub.Comments.Requesters = requesters
		if configure != nil {
			configure(monitor)
		}
	})
	github := &commentRequestersGitHub{
		defaultBranch: githubWebhookTestDefaultBranch,
		baseBranch:    githubWebhookTestDefaultBranch,
		owners:        map[string]string{githubWebhookTestDefaultBranch: "* @" + commentTestAuthor + "\n"},
		members:       map[string]string{commentTestAuthor: "active"},
		failures:      map[string]int{},
		bodies:        map[string]string{},
	}
	fallback := env.github.serve(t).Config.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" || strings.HasSuffix(r.URL.Path, "/permission") {
			fallback.ServeHTTP(w, r)
			return
		}
		github.serveHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv(githubAPIBaseURLEnv, server.URL)
	return env, github
}

func commentRequestersTeams() *corev1alpha1.RepositoryMonitorReviewRequestersSpec {
	return &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{commentRequestersTestTeam}}
}

func commentRequestersCodeOwners() *corev1alpha1.RepositoryMonitorReviewRequestersSpec {
	return &corev1alpha1.RepositoryMonitorReviewRequestersSpec{CodeOwners: "Repository"}
}

func requireCommentRequesterRefused(t *testing.T, env *commentTestEnv) {
	t.Helper()
	commands := env.commands(t)
	if len(commands) != 1 || commands[0].Status != githubCommandStatusRejected || commands[0].Error != repositoryMonitorCommandErrorRequester {
		t.Fatalf("commands = %#v, want one rejected by the requester policy", commands)
	}
	if runs := env.runs(t); len(runs) != 0 {
		t.Fatalf("runs = %#v, want none for a refused requester", runs)
	}
	events := env.rejectionsFor(t, env.monitor.Name)
	if len(events) != 1 || !strings.Contains(events[0].MetadataJSON, repositoryMonitorCommandReasonRequester) || !strings.Contains(events[0].MetadataJSON, repositoryMonitorCommentRequestersPolicy) {
		t.Fatalf("rejections = %#v, want one naming the requester policy", events)
	}
}

func TestGitHubCommentCommand_RequestersGateEveryIntent(t *testing.T) {
	for _, intent := range repositoryMonitorCommentIntents {
		t.Run(intent+" admitted", func(t *testing.T) {
			env, github := newCommentRequestersEnv(t, commentRequestersTeams(), nil)
			env.deliver(t, "delivery-admitted", commentTestPayload{body: "/orka " + intent})
			if commands := env.commands(t); len(commands) != 1 || commands[0].Intent != intent || commands[0].Status != githubCommandStatusAccepted {
				t.Fatalf("commands = %#v, want one accepted %s", commands, intent)
			}
			if !slices.Contains(github.paths, commentRequestersTestMemberPath) {
				t.Fatalf("GitHub paths = %q, want a membership lookup", github.paths)
			}
		})
		t.Run(intent+" refused", func(t *testing.T) {
			env, github := newCommentRequestersEnv(t, commentRequestersTeams(), nil)
			github.members = map[string]string{commentTestAuthor: "pending"}
			env.deliver(t, "delivery-refused", commentTestPayload{body: "/orka " + intent})
			requireCommentRequesterRefused(t, env)
		})
	}
}

func TestGitHubCommentCommand_RequesterRefusalSurvivesRedelivery(t *testing.T) {
	env, github := newCommentRequestersEnv(t, commentRequestersTeams(), nil)
	github.members = map[string]string{}
	payload := commentTestPayload{body: "/orka plan"}
	env.deliver(t, "delivery-refused", payload)
	github.members = map[string]string{commentTestAuthor: "active"}
	env.deliver(t, "delivery-refused-again", payload)
	requireCommentRequesterRefused(t, env)
}

func TestGitHubCommentCommand_RevokedRequesterIsRefusedOnTheNextComment(t *testing.T) {
	env, github := newCommentRequestersEnv(t, commentRequestersTeams(), nil)
	env.deliver(t, "delivery-before", commentTestPayload{commentID: 1, body: "/orka ask first"})
	github.members = map[string]string{}
	env.deliver(t, "delivery-after", commentTestPayload{commentID: 2, body: "/orka ask second"})
	statuses := map[string]string{}
	for _, command := range env.commands(t) {
		statuses[command.CommentID] = command.Status
	}
	if len(statuses) != 2 || statuses["1"] != githubCommandStatusAccepted || statuses["2"] != githubCommandStatusRejected {
		t.Fatalf("command statuses = %#v, want only the comment before the revocation accepted", statuses)
	}
}

func TestGitHubCommentCommand_RequesterLookupsFollowTheOtherChecks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec
		configure  func(*corev1alpha1.RepositoryMonitor)
		permission string
		payload    commentTestPayload
		wantStatus string
		wantPolicy string
	}{
		{name: "requesters unset", permission: githubPermissionMaintain, wantStatus: githubCommandStatusAccepted},
		{name: "role too low", requesters: commentRequestersTeams(), permission: githubPermissionWrite, wantStatus: githubCommandStatusRejected, wantPolicy: "spec.triggers.github.comments.requireActorPermission=maintain"},
		{name: "guard label", requesters: commentRequestersTeams(), permission: githubPermissionMaintain, configure: func(m *corev1alpha1.RepositoryMonitor) {
			m.Spec.Policy.ProtectedLabels = []string{"hold"}
		}, payload: commentTestPayload{labels: []string{"hold"}}, wantStatus: githubCommandStatusBlocked},
		{name: "rejected association", requesters: commentRequestersTeams(), permission: githubPermissionMaintain, payload: commentTestPayload{association: "NONE"}, wantPolicy: repositoryMonitorCommentAssociationPolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, github := newCommentRequestersEnv(t, tc.requesters, tc.configure)
			env.github.permission = tc.permission
			tc.payload.body = "/orka plan"
			env.deliver(t, "delivery-order", tc.payload)
			if len(github.paths) != 0 {
				t.Fatalf("requester lookups = %q, want none", github.paths)
			}
			commands := env.commands(t)
			if tc.wantStatus == "" {
				if len(commands) != 0 {
					t.Fatalf("commands = %#v, want none", commands)
				}
			} else if len(commands) != 1 || commands[0].Status != tc.wantStatus {
				t.Fatalf("commands = %#v, want one %s", commands, tc.wantStatus)
			}
			if tc.wantPolicy != "" {
				if events := env.rejectionsFor(t, env.monitor.Name); len(events) != 1 || !strings.Contains(events[0].MetadataJSON, tc.wantPolicy) {
					t.Fatalf("rejections = %#v, want one naming %s", events, tc.wantPolicy)
				}
			}
		})
	}
}

func TestGitHubCommentCommand_CodeOwnersComeFromTrustedBranches(t *testing.T) {
	const trunk = "trunk"
	admits := "* @" + commentTestAuthor + "\n"
	refuses := "* @someone-else\n"
	for _, tc := range []struct {
		name        string
		pullRequest bool
		baseBranch  string
		owners      map[string]string
		admitted    bool
		wantRefs    []string
	}{
		{name: "issue uses the default branch", owners: map[string]string{trunk: admits}, admitted: true, wantRefs: []string{trunk}},
		{name: "issue ignores the monitored branch", owners: map[string]string{trunk: refuses, "main": admits}, wantRefs: []string{trunk}},
		{name: "pull request uses its base", pullRequest: true, baseBranch: "main", owners: map[string]string{"main": admits}, admitted: true, wantRefs: []string{"main"}},
		{name: "pull request ignores its head", pullRequest: true, baseBranch: "main", owners: map[string]string{"main": refuses, "feature": admits, "head-sha": admits}, wantRefs: []string{"main"}},
		{name: "pull request with an unmonitored base", pullRequest: true, baseBranch: "side", owners: map[string]string{"side": admits}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, github := newCommentRequestersEnv(t, commentRequestersCodeOwners(), nil)
			github.defaultBranch, github.baseBranch, github.owners = trunk, tc.baseBranch, tc.owners
			env.deliver(t, "delivery-owners", commentTestPayload{pullRequest: tc.pullRequest, body: "/orka ask what is this"})
			if !slices.Equal(github.refs, tc.wantRefs) {
				t.Fatalf("CODEOWNERS refs = %q, want %q", github.refs, tc.wantRefs)
			}
			if !tc.admitted {
				requireCommentRequesterRefused(t, env)
				return
			}
			if commands := env.commands(t); len(commands) != 1 || commands[0].Status != githubCommandStatusAccepted {
				t.Fatalf("commands = %#v, want one accepted", commands)
			}
		})
	}
}

func TestGitHubCommentCommand_UnavailableRequestersRecordNothing(t *testing.T) {
	pullPath := fmt.Sprintf("%s/pulls/%d", commentRequestersTestRepoPath, commentTestIssue)
	for _, tc := range []struct {
		name        string
		codeOwners  bool
		pullRequest bool
		path        string
		status      int
		body        string
	}{
		{name: "team refused", path: commentRequestersTestTeamPath, status: http.StatusForbidden},
		{name: "team not visible", path: commentRequestersTestTeamPath, status: http.StatusNotFound},
		{name: "membership server error", path: commentRequestersTestMemberPath, status: http.StatusBadGateway},
		{name: "membership malformed", path: commentRequestersTestMemberPath, body: "not json"},
		{name: "CODEOWNERS refused", codeOwners: true, path: commentRequestersTestOwnersPath, status: http.StatusForbidden},
		{name: "CODEOWNERS missing", codeOwners: true, path: commentRequestersTestOwnersPath, status: http.StatusNotFound},
		{name: "CODEOWNERS malformed", codeOwners: true, path: commentRequestersTestOwnersPath, body: `{"type":"file","encoding":"base64","content":"%%%"}`},
		{name: "repository refused", codeOwners: true, path: commentRequestersTestRepoPath, status: http.StatusForbidden},
		{name: "default branch omitted", codeOwners: true, path: commentRequestersTestRepoPath, body: `{"full_name":"sozercan/vekil"}`},
		{name: "other repository", codeOwners: true, path: commentRequestersTestRepoPath, body: `{"full_name":"sozercan/other","default_branch":"main"}`},
		{name: "pull request unavailable", codeOwners: true, pullRequest: true, path: pullPath, status: http.StatusBadGateway},
		{name: "pull request malformed", codeOwners: true, pullRequest: true, path: pullPath, body: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requesters := commentRequestersTeams()
			if tc.codeOwners {
				requesters = commentRequestersCodeOwners()
			}
			env, github := newCommentRequestersEnv(t, requesters, nil)
			if tc.status != 0 {
				github.failures[tc.path] = tc.status
			} else {
				github.bodies[tc.path] = tc.body
			}
			payload := commentTestPayload{pullRequest: tc.pullRequest, body: "/orka ask what is this"}
			if status, response := env.deliver(t, "delivery-unavailable", payload); status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d response = %#v, want the command refused while the requester is unknown", status, response)
			}
			if commands := env.commands(t); len(commands) != 0 {
				t.Fatalf("commands = %#v, want none", commands)
			}
			clear(github.failures)
			clear(github.bodies)
			if status, response := env.deliver(t, "delivery-recovered", payload); status != http.StatusCreated {
				t.Fatalf("status = %d response = %#v, want the redelivered command accepted", status, response)
			}
		})
	}
}

func TestGitHubCommentRequestersDoNotGateLabelCommands(t *testing.T) {
	env, github := newCommentRequestersEnv(t, commentRequestersTeams(), func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Triggers.GitHub.Labels.Enabled = true
	})
	github.members = map[string]string{}
	body := []byte(`{
		"action":"labeled",
		"label":{"name":"orka:implement"},
		"repository":{"full_name":"sozercan/vekil","html_url":"https://github.com/sozercan/vekil","clone_url":"https://github.com/sozercan/vekil.git","default_branch":"main"},
		"issue":{"number":77,"state":"open","title":"Parser","body":"The parser drops the last field.","html_url":"https://github.com/sozercan/vekil/issues/77","labels":[{"name":"orka:implement"}]},
		"sender":{"login":"octocat"}
	}`)
	resp := performSignedGitHubWebhook(t, env.server, githubEventIssues, "delivery-label", env.secret, body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d body = %s, want the label command accepted", resp.StatusCode, readRespBody(t, resp))
	}
	if commands := env.commands(t); len(commands) != 1 || commands[0].Source != githubCommandEventSourceLabel || commands[0].Status != githubCommandStatusAccepted {
		t.Fatalf("commands = %#v, want one accepted label command", commands)
	}
	if len(github.paths) != 0 {
		t.Fatalf("requester lookups = %q, want none for a label", github.paths)
	}
}

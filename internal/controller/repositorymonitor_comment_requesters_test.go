package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const commentRequestersTestTeam = "orka-agents/reviewers"

type commentRequestersAskGitHub struct {
	*repositoryMonitorRequestersGitHub
	defaultBranch   string
	repositoryReads int
}

func (g *commentRequestersAskGitHub) update(change func(*commentRequestersAskGitHub)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change(g)
}

func (g *commentRequestersAskGitHub) serveRepository(w http.ResponseWriter) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.repositoryReads++
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"full_name": "orka-agents/orka", "default_branch": g.defaultBranch})
}

func newCommentRequestersAskEnv(t *testing.T, requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec) (*askTestEnv, *commentRequestersAskGitHub) {
	t.Helper()
	env := newAskTestEnv(t)
	env.monitor.Spec.Triggers.GitHub.Comments.Requesters = requesters
	github := &commentRequestersAskGitHub{
		repositoryMonitorRequestersGitHub: &repositoryMonitorRequestersGitHub{
			codeOwners:    repositoryMonitorRequestersOwners("* @maintainer\n"),
			teams:         map[string]map[string]string{commentRequestersTestTeam: {"maintainer": "active"}},
			hiddenTeams:   map[string]bool{},
			collaborators: map[string]string{"maintainer": "maintain"},
		},
		defaultBranch: "main",
	}
	fallback := env.github.serve(t).Config.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/orka-agents/orka" {
			github.serveRepository(w)
			return
		}
		if !github.serve(w, r) {
			fallback.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	env.reconciler.GitHubAPIBaseURL = server.URL
	return env, github
}

func commentRequestersTestTeams() *corev1alpha1.RepositoryMonitorReviewRequestersSpec {
	return &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{commentRequestersTestTeam}}
}

func commentRequestersTestCodeOwners() *corev1alpha1.RepositoryMonitorReviewRequestersSpec {
	return &corev1alpha1.RepositoryMonitorReviewRequestersSpec{CodeOwners: repositoryMonitorCodeOwnersRepository}
}

type commentRequestersAskCase struct {
	requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec
	change     func(*commentRequestersAskGitHub)
	restore    func(*commentRequestersAskGitHub)
}

func TestRepositoryMonitorAskRefusesARequesterWhoseAccessWasRevoked(t *testing.T) {
	for name, tc := range map[string]commentRequestersAskCase{
		"removed from the team": {requesters: commentRequestersTestTeams(), change: func(g *commentRequestersAskGitHub) {
			g.teams[commentRequestersTestTeam] = map[string]string{}
		}},
		"membership no longer active": {requesters: commentRequestersTestTeams(), change: func(g *commentRequestersAskGitHub) {
			g.teams[commentRequestersTestTeam] = map[string]string{"maintainer": "pending"}
		}},
		"removed from CODEOWNERS": {requesters: commentRequestersTestCodeOwners(), change: func(g *commentRequestersAskGitHub) {
			g.codeOwners = repositoryMonitorRequestersOwners("* @someone-else\n")
		}},
		"repository role lowered": {requesters: commentRequestersTestTeams(), change: func(g *commentRequestersAskGitHub) {
			g.collaborators["maintainer"] = "write"
		}},
	} {
		t.Run(name+" before the start", func(t *testing.T) {
			env, github := newCommentRequestersAskEnv(t, tc.requesters)
			env.addAsk(t, "cmd-ask-requester", repositoryMonitorIssueKind, 77, "summarize")
			github.update(tc.change)
			if env.reconcile(t) {
				t.Fatal("a refused ask must not stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none for a refused requester", len(tasks))
			}
			requireAskRefusedForAuthor(t, env, "cmd-ask-requester")
		})
		t.Run(name+" before the reply", func(t *testing.T) {
			env, github := newCommentRequestersAskEnv(t, tc.requesters)
			startAskAndFinishTask(t, env, "cmd-ask-requester", nil)
			github.update(tc.change)
			if env.reconcile(t) {
				t.Fatal("a refused ask must not stay pending")
			}
			requireAskRefusedForAuthor(t, env, "cmd-ask-requester")
		})
	}
}

func TestRepositoryMonitorAskWaitsWhileRequestersAreUnavailable(t *testing.T) {
	for name, tc := range map[string]commentRequestersAskCase{
		"team not visible": {
			requesters: commentRequestersTestTeams(),
			change:     func(g *commentRequestersAskGitHub) { g.hiddenTeams[commentRequestersTestTeam] = true },
			restore:    func(g *commentRequestersAskGitHub) { g.hiddenTeams[commentRequestersTestTeam] = false },
		},
		"CODEOWNERS refused": {
			requesters: commentRequestersTestCodeOwners(),
			change:     func(g *commentRequestersAskGitHub) { g.contentsDeny = true },
			restore:    func(g *commentRequestersAskGitHub) { g.contentsDeny = false },
		},
		"CODEOWNERS server error": {
			requesters: commentRequestersTestCodeOwners(),
			change:     func(g *commentRequestersAskGitHub) { g.contentsCode = http.StatusBadGateway },
			restore:    func(g *commentRequestersAskGitHub) { g.contentsCode = 0 },
		},
		"CODEOWNERS missing": {
			requesters: commentRequestersTestCodeOwners(),
			change:     func(g *commentRequestersAskGitHub) { g.codeOwners = nil },
			restore: func(g *commentRequestersAskGitHub) {
				g.codeOwners = repositoryMonitorRequestersOwners("* @maintainer\n")
			},
		},
		"CODEOWNERS malformed": {
			requesters: commentRequestersTestCodeOwners(),
			change: func(g *commentRequestersAskGitHub) {
				g.contentsBody = map[string]map[string]any{"main:CODEOWNERS": {"type": "file", "encoding": "base64", "content": "%%%"}}
			},
			restore: func(g *commentRequestersAskGitHub) { g.contentsBody = nil },
		},
		"default branch omitted": {
			requesters: commentRequestersTestCodeOwners(),
			change:     func(g *commentRequestersAskGitHub) { g.defaultBranch = "" },
			restore:    func(g *commentRequestersAskGitHub) { g.defaultBranch = "main" },
		},
	} {
		t.Run(name+" at the start", func(t *testing.T) {
			env, github := newCommentRequestersAskEnv(t, tc.requesters)
			env.addAsk(t, "cmd-ask-unavailable", repositoryMonitorIssueKind, 77, "summarize")
			github.update(tc.change)
			if !env.reconcile(t) {
				t.Fatal("an ask whose requester could not be verified must stay pending")
			}
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none while the requester is unverified", len(tasks))
			}
			github.update(tc.restore)
			env.reconcile(t)
			if tasks := env.tasks(t); len(tasks) != 1 {
				t.Fatalf("tasks = %d, want the ask started once the requester is verified", len(tasks))
			}
		})
		t.Run(name+" at the reply", func(t *testing.T) {
			env, github := newCommentRequestersAskEnv(t, tc.requesters)
			startAskAndFinishTask(t, env, "cmd-ask-unavailable", nil)
			github.update(tc.change)
			if !env.reconcile(t) {
				t.Fatal("an answer whose requester could not be verified must stay pending")
			}
			if replies := env.github.replyBodies(); len(replies) != 0 {
				t.Fatalf("replies = %#v, want none while the requester is unverified", replies)
			}
			requireNoAskReplyMutation(t, env, "cmd-ask-unavailable")
			github.update(tc.restore)
			env.reconcile(t)
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want the held answer posted once", len(replies))
			}
		})
	}
}

func TestRepositoryMonitorAskRequesterCheckIgnoresTheRunCache(t *testing.T) {
	for name, tc := range map[string]commentRequestersAskCase{
		"team": {requesters: commentRequestersTestTeams(), change: func(g *commentRequestersAskGitHub) {
			g.teams[commentRequestersTestTeam] = map[string]string{}
		}},
		"code owners": {requesters: commentRequestersTestCodeOwners(), change: func(g *commentRequestersAskGitHub) {
			g.codeOwners = repositoryMonitorRequestersOwners("* @someone-else\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			env, github := newCommentRequestersAskEnv(t, tc.requesters)
			command := &store.CommandEvent{ID: "cmd-ask-fresh", Source: repositoryMonitorCommandSourceComment, Author: "maintainer", Kind: repositoryMonitorIssueKind, Number: 77}
			ctx := withRepositoryMonitorRequestersCache(context.Background())
			if admitted, problem, err := env.reconciler.repositoryMonitorRequesterPolicyAdmitted(ctx, tc.requesters, env.reconciler.GitHubAPIBaseURL, "test-token", "orka-agents", "orka", "main", "maintainer"); err != nil || problem != nil || !admitted {
				t.Fatalf("admitted = %t problem = %v err = %v, want the run cache primed with an admission", admitted, problem, err)
			}
			if err := env.reconciler.authorizeRepositoryMonitorAskAuthor(ctx, env.monitor, command, "orka-agents", "orka", "test-token"); err != nil {
				t.Fatalf("authorizeRepositoryMonitorAskAuthor() error = %v, want admitted", err)
			}
			github.update(tc.change)
			err := env.reconciler.authorizeRepositoryMonitorAskAuthor(ctx, env.monitor, command, "orka-agents", "orka", "test-token")
			if _, ok := errors.AsType[*errRepositoryMonitorAskTarget](err); !ok {
				t.Fatalf("authorizeRepositoryMonitorAskAuthor() error = %v, want a refusal despite the cached admission", err)
			}
		})
	}
}

func TestRepositoryMonitorAskWithoutRequestersMakesNoRequesterLookups(t *testing.T) {
	env, github := newCommentRequestersAskEnv(t, nil)
	startAskAndFinishTask(t, env, "cmd-ask-unset", nil)
	env.reconcile(t)
	if replies := env.github.replyBodies(); len(replies) != 1 {
		t.Fatalf("replies = %d, want one", len(replies))
	}
	if github.gateRequests != 0 || github.repositoryReads != 0 || github.roleReads != 2 {
		t.Fatalf("requester lookups = %d repository reads = %d role reads = %d, want only the role check at start and reply", github.gateRequests, github.repositoryReads, github.roleReads)
	}
}

func TestRepositoryMonitorAskRequestersNeverReplaceTheRoleCheck(t *testing.T) {
	env, github := newCommentRequestersAskEnv(t, commentRequestersTestTeams())
	github.update(func(g *commentRequestersAskGitHub) { g.collaborators["maintainer"] = "write" })
	env.addAsk(t, "cmd-ask-role", repositoryMonitorIssueKind, 77, "summarize")
	env.reconcile(t)
	requireAskRefusedForAuthor(t, env, "cmd-ask-role")
	if github.gateRequests != 0 {
		t.Fatalf("requester lookups = %d, want none after the role check refused the author", github.gateRequests)
	}
}

func TestRepositoryMonitorCommentRequestersAreSeparateFromReviewRequesters(t *testing.T) {
	env, github := newCommentRequestersAskEnv(t, &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{"orka-agents/operators"}})
	github.update(func(g *commentRequestersAskGitHub) {
		g.teams["orka-agents/operators"] = map[string]string{"operator": "active"}
	})
	env.monitor.Spec.Review.Requesters = commentRequestersTestTeams()
	for login, want := range map[string]bool{"maintainer": false, "operator": true} {
		admitted, _, err := env.reconciler.repositoryMonitorCommentRequesterAdmitted(context.Background(), env.monitor, "orka-agents", "orka", "test-token", repositoryMonitorIssueKind, 77, login)
		if err != nil || admitted != want {
			t.Fatalf("%s: admitted = %t err = %v, want %t from the comment policy", login, admitted, err, want)
		}
	}
	if !reflect.DeepEqual(env.monitor.Spec.Review.Requesters, commentRequestersTestTeams()) {
		t.Fatalf("review requesters = %#v, want them unchanged", env.monitor.Spec.Review.Requesters)
	}
}

func TestRepositoryMonitorCommentRequestersReadCodeOwnersFromTrustedRefs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind          string
		number        int64
		defaultBranch string
		prBase        string
		owners        map[string]string
		teams         []string
		want          bool
		wantErr       bool
		wantRefs      []string
	}{
		{name: "issue uses the default branch", kind: repositoryMonitorIssueKind, number: 77, defaultBranch: "trunk", owners: map[string]string{"trunk:.github/CODEOWNERS": "* @maintainer\n"}, want: true, wantRefs: []string{"trunk"}},
		{name: "issue ignores owners on the monitored branch", kind: repositoryMonitorIssueKind, number: 77, defaultBranch: "trunk", owners: map[string]string{"trunk:.github/CODEOWNERS": "* @someone-else\n", "main:.github/CODEOWNERS": "* @maintainer\n"}, wantRefs: []string{"trunk"}},
		{name: "pull request uses its base branch", kind: repositoryMonitorPullRequestKind, number: 88, defaultBranch: "trunk", owners: map[string]string{"main:.github/CODEOWNERS": "* @maintainer\n"}, want: true, wantRefs: []string{"main"}},
		{name: "pull request ignores owners on its head", kind: repositoryMonitorPullRequestKind, number: 88, defaultBranch: "trunk", owners: map[string]string{"main:.github/CODEOWNERS": "* @someone-else\n", "fix:.github/CODEOWNERS": "* @maintainer\n", "head-sha:.github/CODEOWNERS": "* @maintainer\n"}, wantRefs: []string{"main"}},
		{name: "pull request with an unmonitored base", kind: repositoryMonitorPullRequestKind, number: 88, defaultBranch: "main", prBase: "side", owners: map[string]string{"side:.github/CODEOWNERS": "* @maintainer\n"}},
		{name: "named team does not depend on the base", kind: repositoryMonitorPullRequestKind, number: 88, defaultBranch: "main", prBase: "side", teams: []string{commentRequestersTestTeam}, want: true},
		{name: "unknown target kind", kind: "commit", number: 1, defaultBranch: "main", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requesters := commentRequestersTestCodeOwners()
			requesters.Teams = tc.teams
			env, github := newCommentRequestersAskEnv(t, requesters)
			env.github.prBase = tc.prBase
			github.update(func(g *commentRequestersAskGitHub) {
				g.defaultBranch = tc.defaultBranch
				g.codeOwners = tc.owners
			})
			admitted, skipped, err := env.reconciler.repositoryMonitorCommentRequesterAdmitted(context.Background(), env.monitor, "orka-agents", "orka", "test-token", tc.kind, tc.number, "maintainer")
			if err == nil && skipped != (tc.prBase == "side") {
				t.Fatalf("CODEOWNERS skipped = %t, base = %q", skipped, tc.prBase)
			}
			if (err != nil) != tc.wantErr || admitted != tc.want {
				t.Fatalf("admitted = %t err = %v, want %t and error %t", admitted, err, tc.want, tc.wantErr)
			}
			if !slices.Equal(github.contentsRefs, tc.wantRefs) {
				t.Fatalf("CODEOWNERS refs = %q, want %q", github.contentsRefs, tc.wantRefs)
			}
			if requesters.CodeOwners != repositoryMonitorCodeOwnersRepository || !slices.Equal(requesters.Teams, tc.teams) {
				t.Fatalf("requesters = %#v, want the monitor's policy unchanged", requesters)
			}
		})
	}
}

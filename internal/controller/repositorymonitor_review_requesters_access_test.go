package controller

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorReviewRequestersCodeOwnersNeedWriteAccess(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name          string
		owners        string
		actor         string
		role          string
		teams         map[string]map[string]string
		secretTeams   map[string]bool
		teamRepoRoles map[string]string
		wantTasks     int
	}{
		{name: "a code owner with write access is admitted", owners: "* @alice\n", actor: "alice", role: "write", wantTasks: 1},
		{name: "a code owner reduced to triage is refused", owners: "* @alice\n", actor: "alice", role: "triage"},
		{name: "a code owner without repository access is refused", owners: "* @alice\n", actor: "alice"},
		{name: "an owner team member with only read access is refused", owners: "* @orka-agents/maintainers\n", actor: "bob", role: "read", teams: map[string]map[string]string{"orka-agents/maintainers": {"bob": "active"}}},
		{name: "a writer in a visible owner team with write access is admitted", owners: "* @orka-agents/maintainers\n", actor: "bob", role: "write", teams: map[string]map[string]string{"orka-agents/maintainers": {"bob": "active"}}, wantTasks: 1},
		{name: "a writer in a read-only owner team is refused", owners: "* @orka-agents/maintainers\n", actor: "bob", role: "write", teams: map[string]map[string]string{"orka-agents/maintainers": {"bob": "active"}}, teamRepoRoles: map[string]string{"orka-agents/maintainers": "read"}},
		{name: "a writer in an owner team without repository access is refused", owners: "* @orka-agents/maintainers\n", actor: "bob", role: "write", teams: map[string]map[string]string{"orka-agents/maintainers": {"bob": "active"}}, teamRepoRoles: map[string]string{"orka-agents/maintainers": ""}},
		{name: "a writer in a secret owner team is refused", owners: "* @orka-agents/maintainers\n", actor: "bob", role: "write", teams: map[string]map[string]string{"orka-agents/maintainers": {"bob": "active"}}, secretTeams: map[string]bool{"orka-agents/maintainers": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			collaborators := map[string]string{}
			if tt.role != "" {
				collaborators[tt.actor] = tt.role
			}
			github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners(tt.owners), teams: tt.teams, secretTeams: tt.secretTeams, teamRepoRoles: tt.teamRepoRoles, collaborators: collaborators}).labeled(tt.actor, labelledAt)
			h := newRepositoryMonitorRequestersHarness(t, "owner-access", github, nil)
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != tt.wantTasks {
				t.Fatalf("review tasks = %d, want %d", created, tt.wantTasks)
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersRememberRefusedLookupsForTheRun(t *testing.T) {
	github := &repositoryMonitorRequestersGitHub{contentsDeny: true, collaborators: map[string]string{}}
	h := newRepositoryMonitorRequestersHarness(t, "refused-cache", github, nil)
	ctx := withRepositoryMonitorRequestersCache(h.ctx)
	for _, login := range []string{"alice", "bob", "carol"} {
		admitted, problem, err := h.reconciler.repositoryMonitorRequesterAdmitted(ctx, h.monitor, h.reconciler.GitHubAPIBaseURL, "test-token", "orka-agents", "orka", "main", login)
		if err != nil || admitted || problem == nil || problem.reason != repositoryMonitorRequestersReasonPermission {
			t.Fatalf("%s: admitted = %t problem = %v err = %v, want a permission problem", login, admitted, problem, err)
		}
	}
	if github.gateRequests != 1 {
		t.Fatalf("CODEOWNERS reads = %d, want 1: a refused read is remembered for the run", github.gateRequests)
	}
}

func TestRepositoryMonitorReviewRequestersRefusalAfterADeadReReviewRestoresTheVerdict(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("triager", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "dead-rereview", github, nil)
	if err := h.store.CreateReviewRecord(h.ctx, &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictPassed, ValidationStatus: repositoryMonitorValidationStatusNotRun, CreatedAt: time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.reconciler.createMonitorEvent(h.ctx, h.monitor, "", repositoryMonitorPullRequestKind, 7, "head7", "review_result_ingested", "review applied", map[string]any{eventReviewIDField: "review-7"}); err != nil {
		t.Fatal(err)
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "deleted-rereview", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewedHeadSHA: "head7"})
	h.run(repositoryMonitorRequestersPollRun("poll"))
	item := h.item()
	if item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.LastReviewID != "review-7" || item.SkipReason != repositoryMonitorSkipReasonRequesterNotAuthorized {
		t.Fatalf("item = %+v, want the reviewed verdict and its record restored and the refusal recorded", item)
	}
	if !repositoryMonitorValidationAllowsAutomergeForTest(t, h.reconciler, h.ctx, h.monitor, item) {
		t.Fatal("automerge validation rejected the restored review record")
	}
}

func TestRepositoryMonitorReviewRequestersAdmittedHeadAfterADeadReReviewRestoresTheRecord(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", time.Now().Add(-3*time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "dead-admitted-rereview", github, nil)
	if err := h.store.CreateReviewRecord(h.ctx, &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictPassed, ValidationStatus: repositoryMonitorValidationStatusNotRun, CreatedAt: time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.reconciler.createMonitorEvent(h.ctx, h.monitor, "", repositoryMonitorPullRequestKind, 7, "head7", "review_result_ingested", "review applied", map[string]any{eventReviewIDField: "review-7"}); err != nil {
		t.Fatal(err)
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "deleted-rereview", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewedHeadSHA: "head7"})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
		t.Fatalf("review tasks = %d, want 0 for a label that predates the last review", created)
	}
	item := h.item()
	if item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.LastReviewID != "review-7" {
		t.Fatalf("item = %+v, want the reviewed verdict and its record restored", item)
	}
	if !repositoryMonitorValidationAllowsAutomergeForTest(t, h.reconciler, h.ctx, h.monitor, item) {
		t.Fatal("automerge validation rejected the restored review record")
	}
}

func TestRepositoryMonitorReviewRequestersAPICommandsDoNotWaitOnTheGate(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(map[bool]string{false: "review only", true: "with automatic repair"}[repair], func(t *testing.T) {
			testRepositoryMonitorReviewRequestersAPICommand(t, repair)
		})
	}
}

func TestRepositoryMonitorReviewRequestersSkipIneligiblePullRequestsBeforeLookup(t *testing.T) {
	for _, reason := range []string{"draft", "blocked_label"} {
		t.Run(reason, func(t *testing.T) {
			eligible := strings.Trim(strings.TrimSpace(repositoryMonitorRequestersTestPR), "[]")
			ineligible := strings.NewReplacer(`"number":7`, `"number":6`, `"head7"`, `"head6"`).Replace(eligible)
			if reason == "draft" {
				ineligible = strings.Replace(ineligible, `"draft":false`, `"draft":true`, 1)
			} else {
				ineligible = strings.Replace(ineligible, `{"name":"orka:review"}`, `{"name":"orka:review"},{"name":"hold"}`, 1)
			}
			github := (&repositoryMonitorRequestersGitHub{
				prBody:     "[" + ineligible + "," + eligible + "]",
				codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n"),
			}).labeled("maintainer", time.Now().Add(-time.Hour))
			h := newRepositoryMonitorRequestersHarness(t, "skip-ineligible", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Repair.Enabled = true
				m.Spec.Policy.ProtectedLabels = []string{"hold"}
			})
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 || github.otherPRReads != 0 {
				t.Fatalf("reviews = %d ineligible history reads = %d, want 1 review and no ineligible reads", created, github.otherPRReads)
			}
			item, err := h.store.GetMonitorItem(h.ctx, h.monitor.Namespace, h.monitor.Name, repositoryMonitorPullRequestKind, "6")
			if err != nil || item.SkipReason != reason {
				t.Fatalf("ineligible item = %+v err=%v, want skip reason %q", item, err, reason)
			}
		})
	}
}

func testRepositoryMonitorReviewRequestersAPICommand(t *testing.T, repair bool) {
	github := (&repositoryMonitorRequestersGitHub{contentsCode: http.StatusBadGateway}).labeled("maintainer", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "api-command", github, func(m *corev1alpha1.RepositoryMonitor) {
		if repair {
			m.Spec.Repair.Enabled = true
			m.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
		}
	})
	pr := repositoryMonitorPullRequest{Number: 7, State: "open", BaseBranch: "main", HeadSHA: "head7", Labels: []string{"orka:review"}}
	if _, err := h.reconciler.repositoryMonitorReviewRequestDecision(withRepositoryMonitorRequestersCache(h.ctx), h.monitor, "orka-agents", "orka", pr); err == nil {
		t.Fatal("decision error = nil, want the injected GitHub failure")
	}
	reads := github.gateRequests
	command := &store.CommandEvent{
		ID: "api-review", CommentID: "api-review", DedupeKey: "api-review", IdempotencyKey: "api-review",
		MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 7,
		Source: "api", Author: "operator", Permission: "api", Intent: repositoryMonitorCommandIntentReview, Command: repositoryMonitorCommandIntentReview,
		HeadSHA: "head7", Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now(),
	}
	if err := h.store.CreateCommandEvent(h.ctx, command); err != nil {
		t.Fatal(err)
	}
	run := repositoryMonitorRequestersWebhookRun("api-review-run")
	run.CommandEventID = command.ID
	run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
	if _, created, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka"); err != nil || created != 1 {
		t.Fatalf("created = %d err = %v, want the API review command to run without the requester lookups", created, err)
	}
	if github.gateRequests != reads {
		t.Fatalf("requester lookups during API command = %d, want 0", github.gateRequests-reads)
	}
}

func TestRepositoryMonitorReviewRequestersReadEachRoleOncePerRun(t *testing.T) {
	github := &repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}
	h := newRepositoryMonitorRequestersHarness(t, "role-cache", github, nil)
	ctx := withRepositoryMonitorRequestersCache(h.ctx)
	for range 3 {
		admitted, problem, err := h.reconciler.repositoryMonitorRequesterAdmitted(ctx, h.monitor, h.reconciler.GitHubAPIBaseURL, "test-token", "orka-agents", "orka", "main", "maintainer")
		if err != nil || problem != nil || !admitted {
			t.Fatalf("admitted = %t problem = %v err = %v, want admitted", admitted, problem, err)
		}
	}
	if github.roleReads != 1 {
		t.Fatalf("repository role reads = %d, want 1 per run", github.roleReads)
	}
}

func TestRepositoryMonitorReviewRequestersNamedTeamsNeedNoRepositoryRole(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{
		teams:         map[string]map[string]string{"orka-agents/reviewers": {"carol": "active"}},
		collaborators: map[string]string{},
	}).labeled("carol", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "named-team", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{"orka-agents/reviewers"}}
	})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
		t.Fatalf("review tasks = %d, want 1: an explicitly named team is admitted as configured", created)
	}
}

func TestRepositoryMonitorReviewRequestersFollowGitHubCodeOwnersSearchOrder(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name      string
		files     map[string]string
		wantTasks int
	}{
		{name: ".github wins over the root file", files: map[string]string{"main:.github/CODEOWNERS": "* @maintainer\n", "main:CODEOWNERS": "* @triager\n"}},
		{name: "the root file wins over docs", files: map[string]string{"main:CODEOWNERS": "* @maintainer\n", "main:docs/CODEOWNERS": "* @triager\n"}},
		{name: "docs is read last", files: map[string]string{"main:docs/CODEOWNERS": "* @triager\n"}, wantTasks: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			github := (&repositoryMonitorRequestersGitHub{codeOwners: tt.files, collaborators: map[string]string{"maintainer": "write", "triager": "write"}}).labeled("triager", labelledAt)
			h := newRepositoryMonitorRequestersHarness(t, "search-order", github, nil)
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != tt.wantTasks {
				t.Fatalf("review tasks = %d, want %d", created, tt.wantTasks)
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersUnreadableCodeOwnersFailClosed(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	t.Run("a large file is read as raw content", func(t *testing.T) {
		github := (&repositoryMonitorRequestersGitHub{
			contentsBody: map[string]map[string]any{"main:.github/CODEOWNERS": {"type": "file", "encoding": "none"}},
			rawContents:  map[string]string{"main:.github/CODEOWNERS": "* @maintainer\n#" + strings.Repeat("x", 1<<20)},
		}).labeled("maintainer", labelledAt)
		h := newRepositoryMonitorRequestersHarness(t, "raw-codeowners", github, nil)
		if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
			t.Fatalf("review tasks = %d, want 1", created)
		}
	})
	t.Run("a file GitHub does not return inline", func(t *testing.T) {
		github := (&repositoryMonitorRequestersGitHub{
			contentsBody: map[string]map[string]any{"main:.github/CODEOWNERS": {"type": "file", "encoding": "none", "content": ""}},
			codeOwners:   repositoryMonitorRequestersOwners("* @maintainer\n"),
		}).labeled("maintainer", labelledAt)
		h := newRepositoryMonitorRequestersHarness(t, "large-codeowners", github, nil)
		if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
			t.Fatalf("review tasks = %d, want 0", created)
		}
		if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonCodeOwners {
			t.Fatalf("condition = %+v, want %s", condition, repositoryMonitorRequestersReasonCodeOwners)
		}
	})
	t.Run("a file over GitHub's size limit", func(t *testing.T) {
		oversized := "* @maintainer\n#" + strings.Repeat("x", repositoryMonitorCodeOwnersMaxBytes) + "\n"
		github := (&repositoryMonitorRequestersGitHub{
			contentsBody: map[string]map[string]any{"main:CODEOWNERS": {"type": "file", "encoding": "none"}},
			rawContents:  repositoryMonitorRequestersOwners(oversized),
		}).labeled("maintainer", labelledAt)
		h := newRepositoryMonitorRequestersHarness(t, "oversized-codeowners", github, nil)
		if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
			t.Fatalf("review tasks = %d, want 0", created)
		}
		if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonCodeOwners {
			t.Fatalf("condition = %+v, want %s", condition, repositoryMonitorRequestersReasonCodeOwners)
		}
	})
	t.Run("a server error fails the run", func(t *testing.T) {
		github := (&repositoryMonitorRequestersGitHub{contentsCode: http.StatusBadGateway}).labeled("maintainer", labelledAt)
		h := newRepositoryMonitorRequestersHarness(t, "contents-5xx", github, nil)
		run := repositoryMonitorRequestersPollRun("poll")
		run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
		if _, created, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka"); err == nil || created != 0 {
			t.Fatalf("created = %d err = %v, want the run to fail", created, err)
		}
	})
}

func TestRepositoryMonitorReviewRequestersGateRepairsFromReviewLabels(t *testing.T) {
	behind := strings.Replace(repositoryMonitorRequestersTestPR, `"mergeable_state":"clean"`, `"mergeable_state":"behind"`, 1)
	for _, tt := range []struct {
		name        string
		actor       string
		wantCommand bool
	}{
		{name: "an admitted labeller's pull request is repaired", actor: "maintainer", wantCommand: true},
		{name: "a refused labeller's pull request is not repaired", actor: "triager"},
		{name: "a writer who is not a code owner is not repaired", actor: "outsider"},
	} {
		for _, settle := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s settle=%t", tt.name, settle), func(t *testing.T) {
				github := (&repositoryMonitorRequestersGitHub{prBody: behind, codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled(tt.actor, time.Now().Add(-time.Hour))
				h := newRepositoryMonitorRequestersHarness(t, "review-label-repair", github, func(m *corev1alpha1.RepositoryMonitor) {
					m.Spec.Repair.Enabled = true
					m.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
					if settle {
						m.Spec.Repair.Settle = &corev1alpha1.RepositoryMonitorRepairSettleSpec{}
					}
				})
				h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "review-task", LastVerdict: repositoryMonitorReviewVerdictPassed, LastReviewedHeadSHA: "head7"})
				if err := h.store.CreateReviewRecord(h.ctx, &store.ReviewRecord{
					ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
					Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictPassed, ValidationStatus: repositoryMonitorValidationStatusNotRun, CreatedAt: time.Now(),
				}); err != nil {
					t.Fatal(err)
				}
				h.run(repositoryMonitorRequestersPollRun("poll"))
				commands, _, err := h.store.ListCommandEvents(h.ctx, store.CommandEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				if got := len(commands) > 0; got != tt.wantCommand {
					t.Fatalf("repair commands = %+v, want any = %t", commands, tt.wantCommand)
				}
				command := &store.CommandEvent{Source: repositoryMonitorControllerPolicySource, Intent: repositoryMonitorCommandIntentUpdateBranch}
				pr := repositoryMonitorPullRequest{Number: 7, State: "open", BaseBranch: "main", HeadSHA: "head7", Labels: []string{"orka:review"}}
				reason, err := h.reconciler.repositoryMonitorPolicyRepairWithdrawnReason(h.ctx, h.monitor, command, "orka-agents", "orka", pr)
				if err != nil {
					t.Fatal(err)
				}
				wantReason := repositoryMonitorRepairSkipLabelActorNotPermitted
				if tt.wantCommand {
					wantReason = ""
				}
				if reason != wantReason {
					t.Fatalf("queued repair recheck reason = %q, want %q", reason, wantReason)
				}
			})
		}
	}
}

func TestRepositoryMonitorReviewRequestersFreshRequestPrecedesFullRepair(t *testing.T) {
	for _, role := range []string{"maintain", "write"} {
		t.Run(role, func(t *testing.T) {
			reviewedAt := time.Now().Add(-time.Hour)
			behind := strings.NewReplacer(`"mergeable_state":"clean"`, `"mergeable_state":"behind"`, `{"name":"orka:review"}`, `{"name":"orka:review"},{"name":"orka:fix"}`).Replace(repositoryMonitorRequestersTestPR)
			github := (&repositoryMonitorRequestersGitHub{
				prBody:        behind,
				codeOwners:    repositoryMonitorRequestersOwners("* @maintainer\n"),
				collaborators: map[string]string{"maintainer": role},
			}).labeledWith("maintainer", "orka:fix", reviewedAt.Add(-time.Minute)).labeled("maintainer", reviewedAt.Add(time.Minute))
			h := newRepositoryMonitorRequestersHarness(t, "review-before-repair", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Repair.Enabled = true
				m.Spec.Repair.IncludeLabels = []string{"orka:fix"}
				m.Spec.Triggers.GitHub.Labels.RequireActorPermission = "maintain"
			})
			h.seedReviewedHead(reviewedAt)
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
				t.Fatalf("review tasks = %d, want 1 on the same poll", created)
			}
			commands, _, err := h.store.ListCommandEvents(h.ctx, store.CommandEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Limit: 10})
			if err != nil || len(commands) != 0 {
				t.Fatalf("repair commands = %+v err=%v, want none", commands, err)
			}
			wantRefusals := 0
			if role == "write" {
				wantRefusals = 1
			}
			refusals, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventRepairRefused, Limit: 5})
			if err != nil || len(refusals) != wantRefusals {
				t.Fatalf("repair refusals = %+v err=%v, want %d", refusals, err, wantRefusals)
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersRefusalKeepsAReviewedHeadsVerdict(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("triager", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "keep-verdict", github, nil)
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "review-task", LastVerdict: repositoryMonitorReviewVerdictPassed, LastReviewedHeadSHA: "head7"})
	h.run(repositoryMonitorRequestersPollRun("poll"))
	item := h.item()
	if item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.SkipReason != repositoryMonitorSkipReasonRequesterNotAuthorized {
		t.Fatalf("item = %+v, want the passed verdict kept with the refusal recorded", item)
	}
}

func TestRepositoryMonitorReviewRequestersRefusalLeavesCIOnlyRepair(t *testing.T) {
	body := strings.Replace(repositoryMonitorRequestersTestPR, `"labels":[{"name":"orka:review"}]`, `"labels":[{"name":"orka:review"},{"name":"orka:fix-ci"}]`, 1)
	github := (&repositoryMonitorRequestersGitHub{
		prBody:     body,
		codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n"),
		checks:     map[string]string{"head7": "failure", "base7": "success"},
	}).labeled("triager", time.Now().Add(-time.Hour)).labeledWith("maintainer", "orka:fix-ci", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "ci-only", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Repair.Enabled = true
		m.Spec.Repair.CIOnlyLabels = []string{"orka:fix-ci"}
		m.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	})
	h.run(repositoryMonitorRequestersPollRun("poll"))
	commands, _, err := h.store.ListCommandEvents(h.ctx, store.CommandEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFixCI {
		t.Fatalf("repair commands = %+v, want one fix_ci command from the writer's CI-only label", commands)
	}
}

func TestRepositoryMonitorReviewRequestersFreshRequestLetsCIRepairUnblockAGreenCIReview(t *testing.T) {
	reviewedAt := time.Now().Add(-time.Hour)
	behind := strings.Replace(repositoryMonitorRequestersTestPR, `"mergeable_state":"clean"`, `"mergeable_state":"behind"`, 1)
	github := (&repositoryMonitorRequestersGitHub{
		prBody:     behind,
		codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n"),
		checks:     map[string]string{"head7": "failure", "base7": "success"},
	}).labeled("maintainer", reviewedAt.Add(time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "fresh-green-ci", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Repair.Enabled = true
		m.Spec.Review.RequireGreenCI = true
		m.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	})
	h.seedReviewedHead(reviewedAt)
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
		t.Fatalf("review tasks = %d, want none while CI is red", created)
	}
	commands, _, err := h.store.ListCommandEvents(h.ctx, store.CommandEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0].Intent != repositoryMonitorCommandIntentFixCI {
		t.Fatalf("repair commands = %+v, want one fix_ci command and no other repair before the requested review", commands)
	}
}

func TestRepositoryMonitorReviewRequestersLabelInBothListsNeedsTheRepairPermission(t *testing.T) {
	for _, tt := range []struct {
		name      string
		role      string
		wantTasks int
	}{
		{name: "a team member below the repair permission is refused", role: "read"},
		{name: "a team member with the repair permission is admitted", role: "write", wantTasks: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			github := (&repositoryMonitorRequestersGitHub{
				codeOwners:    repositoryMonitorRequestersOwners("* @maintainer\n"),
				teams:         map[string]map[string]string{"orka-agents/reviewers": {"reviewer": "active"}},
				collaborators: map[string]string{"reviewer": tt.role},
			}).labeled("reviewer", time.Now().Add(-time.Hour))
			h := newRepositoryMonitorRequestersHarness(t, "label-in-both-lists", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Repair.IncludeLabels = []string{"orka:review"}
				m.Spec.Review.Requesters.Teams = []string{"orka-agents/reviewers"}
			})
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != tt.wantTasks {
				t.Fatalf("review tasks = %d, want %d", created, tt.wantTasks)
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersRefusedRepairLabelLookupLeavesAnAdmittedReview(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(map[bool]string{false: "review only", true: "with automatic repair and a fresh request"}[repair], func(t *testing.T) {
			reviewedAt := time.Now().Add(-2 * time.Hour)
			body := strings.Replace(repositoryMonitorRequestersTestPR, `{"name":"orka:review"}`, `{"name":"orka:review"},{"name":"orka:fix"}`, 1)
			github := (&repositoryMonitorRequestersGitHub{
				prBody:           body,
				codeOwners:       repositoryMonitorRequestersOwners("* @maintainer\n"),
				teams:            map[string]map[string]string{"orka-agents/fixers": {"fixer": "active"}},
				collaboratorDeny: map[string]bool{"fixer": true},
			}).labeledWith("fixer", "orka:fix", reviewedAt.Add(-time.Minute)).labeled("maintainer", reviewedAt.Add(time.Minute))
			h := newRepositoryMonitorRequestersHarness(t, "repair-label-lookup", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Repair.Enabled = repair
				m.Spec.Repair.IncludeLabels = []string{"orka:fix"}
				m.Spec.Review.Requesters.Teams = []string{"orka-agents/fixers"}
			})
			h.seedReviewedHead(reviewedAt)
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
				t.Fatalf("review tasks = %d, want 1 from the admitted review label", created)
			}
			if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonPermission {
				t.Fatalf("condition = %+v, want the refused repair-label lookup reported", condition)
			}
		})
	}
}

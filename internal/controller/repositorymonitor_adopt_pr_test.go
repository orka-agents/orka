package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type adoptPullRequestFixture struct {
	Number   int64
	Login    string
	Ref      string
	HeadRepo string
	Body     string
}

type adoptGitHubServer struct {
	mu          sync.Mutex
	userStatus  int
	viewerLogin string
	pulls       []adoptPullRequestFixture
	comments    []string
	posted      int
	pullsStatus int
	pageSize    int

	userRateLimited bool
	commentStatus   int
	graphqlBody     string
	pullsBody       string
}

func (s *adoptGitHubServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/user":
		if s.userRateLimited {
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if s.userStatus != 0 && s.userStatus != http.StatusOK {
			http.Error(w, `{"message":"denied"}`, s.userStatus)
			return
		}
		_, _ = fmt.Fprint(w, `{"login":"orka-bot"}`)
	case req.Method == http.MethodPost && req.URL.Path == "/graphql":
		if s.graphqlBody != "" {
			_, _ = fmt.Fprint(w, s.graphqlBody)
			return
		}
		if s.viewerLogin == "" {
			http.Error(w, `{"message":"denied"}`, http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"login":%q}}}`, s.viewerLogin)
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
		if s.pullsStatus != 0 {
			http.Error(w, `{"message":"unavailable"}`, s.pullsStatus)
			return
		}
		if s.pullsBody != "" {
			_, _ = fmt.Fprint(w, s.pullsBody)
			return
		}
		pulls := s.pulls
		if s.pageSize > 0 {
			page, _ := strconv.Atoi(req.URL.Query().Get("page"))
			start := (page - 1) * s.pageSize
			end := min(start+s.pageSize, len(pulls))
			if end < len(pulls) {
				w.Header().Set("Link", `<next>; rel="next"`)
			}
			pulls = pulls[min(start, len(pulls)):end]
		}
		out := make([]map[string]any, 0, len(pulls))
		for _, pull := range pulls {
			headRepo := pull.HeadRepo
			if headRepo == "" {
				headRepo = "orka-agents/orka"
			}
			out = append(out, map[string]any{
				"number": pull.Number, "html_url": fmt.Sprintf("https://github.com/orka-agents/orka/pull/%d", pull.Number), "body": pull.Body,
				"user": map[string]any{"login": pull.Login},
				"head": map[string]any{"ref": pull.Ref, "repo": map[string]any{"full_name": headRepo}},
				"base": map[string]any{"repo": map[string]any{"full_name": "orka-agents/orka"}},
			})
		}
		_ = json.NewEncoder(w).Encode(out)
	case req.URL.Path == "/repos/orka-agents/orka/issues/42/comments" && req.Method == http.MethodGet:
		out := make([]map[string]string, 0, len(s.comments))
		for _, body := range s.comments {
			out = append(out, map[string]string{"body": body})
		}
		_ = json.NewEncoder(w).Encode(out)
	case req.URL.Path == "/repos/orka-agents/orka/issues/42/comments" && req.Method == http.MethodPost:
		if s.commentStatus != 0 {
			http.Error(w, `{"message":"forbidden"}`, s.commentStatus)
			return
		}
		var payload struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(req.Body).Decode(&payload)
		s.comments = append(s.comments, payload.Body)
		s.posted++
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"id":1}`)
	default:
		http.NotFound(w, req)
	}
}

func (s *adoptGitHubServer) commentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posted
}

type adoptHarness struct {
	monitor    *corev1alpha1.RepositoryMonitor
	reconciler *RepositoryMonitorReconciler
	store      store.RepositoryMonitorStore
	server     *adoptGitHubServer
}

func newAdoptHarness(t *testing.T, name string) *adoptHarness {
	t.Helper()
	server := &adoptGitHubServer{}
	monitor, reconciler, monitorStore := newRepositoryMonitorPolicyReconciler(t, name, server, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Repair.Enabled = false
		m.Spec.Agents.Repairer = nil
		m.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
		m.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	})
	return &adoptHarness{monitor: monitor, reconciler: reconciler, store: monitorStore, server: server}
}

func (h *adoptHarness) run(t *testing.T, item *store.MonitorItem, id, intent string) (int, error) {
	t.Helper()
	ctx := context.Background()
	command := &store.CommandEvent{ID: id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number, Source: "label", CommentID: id, Intent: intent, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := h.store.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	run := &store.MonitorRun{ID: "run-" + id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: item.Number, StartedAt: time.Now()}
	return h.reconciler.processIssueCommandRun(ctx, h.monitor, run, item, "orka-agents", "orka")
}

func (h *adoptHarness) item(phase string) *store.MonitorItem {
	return &store.MonitorItem{MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "42", Number: 42, SnapshotDigest: "sha256:adopt", WorkflowPhase: phase}
}

func (h *adoptHarness) requireNoTask(t *testing.T) {
	t.Helper()
	if tasks := repositoryMonitorTestTaskCount(t, h.reconciler); tasks != 0 {
		t.Fatalf("created %d Tasks, want none", tasks)
	}
}

func TestRepositoryMonitorImplementAdoptsExistingPullRequestAfterStoreLoss(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-store-lost")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)

	created, err := h.run(t, item, "cmd-adopt-1", repositoryMonitorCommandIntentImplement)
	if err != nil || created != 0 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v", created, err)
	}
	h.requireNoTask(t)
	if item.WorkflowPhase != repositoryMonitorIssuePhasePROpened || item.LinkedPRNumber != 77 {
		t.Fatalf("item phase=%q linked=%d, want pr_opened linked to #77", item.WorkflowPhase, item.LinkedPRNumber)
	}
	if h.server.commentCount() != 1 || !strings.Contains(h.server.comments[0], "An implementation pull request already exists: #77") {
		t.Fatalf("comments = %q, want exactly one adoption comment", h.server.comments)
	}
	events := repositoryMonitorTestEvents(t, h.store, h.monitor, "existing_pull_request")
	if len(events) != 1 || !strings.Contains(events[0].Summary, "#77") {
		t.Fatalf("existing_pull_request events = %+v", events)
	}
	stored, err := h.store.GetMonitorItem(context.Background(), h.monitor.Namespace, h.monitor.Name, repositoryMonitorIssueKind, "42")
	if err != nil || stored.LinkedPRNumber != 77 || stored.WorkflowPhase != repositoryMonitorIssuePhasePROpened {
		t.Fatalf("stored item = %+v err=%v", stored, err)
	}
}

func TestRepositoryMonitorRepeatedCommandPostsNoSecondAdoptionComment(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-repeat")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}

	if _, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-repeat-1", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if _, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-repeat-2", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	h.requireNoTask(t)
	if h.server.commentCount() != 1 {
		t.Fatalf("posted %d comments, want exactly one across repeated commands", h.server.commentCount())
	}
}

func TestRepositoryMonitorEditedIssueAdoptsOpenPullRequestInsteadOfPlanning(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-edited")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	item.LinkedPRNumber = 0

	if _, err := h.run(t, item, "cmd-edited", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	h.requireNoTask(t)
	if item.WorkflowPhase != repositoryMonitorIssuePhasePROpened || item.LinkedPRNumber != 77 {
		t.Fatalf("item phase=%q linked=%d", item.WorkflowPhase, item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorPlanCommandAdoptsExistingPullRequest(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-plan")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)

	if _, err := h.run(t, item, "cmd-plan", "plan"); err != nil {
		t.Fatal(err)
	}
	h.requireNoTask(t)
	if item.WorkflowPhase != repositoryMonitorIssuePhasePROpened {
		t.Fatalf("item phase=%q, want pr_opened", item.WorkflowPhase)
	}
}

func TestRepositoryMonitorIgnoresPullRequestsThatDoNotQualify(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pull adoptPullRequestFixture
	}{
		{name: "another author", pull: adoptPullRequestFixture{Number: 77, Login: "someone-else", Ref: "orka/issue-42-deadbeef00"}},
		{name: "fork head", pull: adoptPullRequestFixture{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00", HeadRepo: "someone/orka"}},
		{name: "other issue with the same number prefix", pull: adoptPullRequestFixture{Number: 77, Login: "orka-bot", Ref: "orka/issue-420-deadbeef00"}},
		{name: "body closes another issue", pull: adoptPullRequestFixture{Number: 77, Login: "orka-bot", Ref: "feature/x", Body: "Closes #420"}},
		{name: "another author closing keyword", pull: adoptPullRequestFixture{Number: 77, Login: "someone-else", Ref: "feature/x", Body: "Closes #42"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newAdoptHarness(t, "adopt-ignore")
			h.server.pulls = []adoptPullRequestFixture{tt.pull}
			item := h.item(repositoryMonitorIssuePhaseDiscovered)
			if _, err := h.run(t, item, "cmd-ignore", repositoryMonitorCommandIntentImplement); err != nil {
				t.Fatal(err)
			}
			if h.server.commentCount() != 0 || item.LinkedPRNumber != 0 || item.WorkflowPhase == repositoryMonitorIssuePhasePROpened {
				t.Fatalf("adopted a pull request that does not qualify: phase=%q linked=%d comments=%d", item.WorkflowPhase, item.LinkedPRNumber, h.server.commentCount())
			}
			if tasks := repositoryMonitorTestTaskCount(t, h.reconciler); tasks != 1 {
				t.Fatalf("created %d Tasks, want the normal planning Task", tasks)
			}
		})
	}
}

func TestRepositoryMonitorAdoptsPullRequestThatClosesTheIssue(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-body")
	h.server.pulls = []adoptPullRequestFixture{{Number: 88, Login: "orka-bot", Ref: "renamed/branch", Body: "Fixes #42."}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-body", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 88 || item.WorkflowPhase != repositoryMonitorIssuePhasePROpened {
		t.Fatalf("item phase=%q linked=%d, want #88 adopted", item.WorkflowPhase, item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorNoOpenPullRequestRunsNormally(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-closed")
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-closed", repositoryMonitorCommandIntentImplement)
	if err != nil || created != 1 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want a planning Task once the old pull request is closed", created, err)
	}
	if h.server.commentCount() != 0 {
		t.Fatalf("posted %d comments with no pull request to adopt", h.server.commentCount())
	}
}

func TestRepositoryMonitorAdoptionMatchesAppInstallationLogin(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-app")
	h.server.userStatus = http.StatusForbidden
	h.server.viewerLogin = "orka-app"
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-app[bot]", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-app", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 77 {
		t.Fatalf("linked=%d, want the App's pull request adopted", item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorUnresolvedForgeLoginSkipsAdoption(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-no-login")
	h.server.userStatus = http.StatusForbidden
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-no-login", repositoryMonitorCommandIntentImplement)
	if err != nil || created != 1 || item.LinkedPRNumber != 0 {
		t.Fatalf("created=%d err=%v linked=%d, want the command to proceed unchanged", created, err, item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorOpenedPullRequestRefusalNamesLinkedPullRequest(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-refusal")
	item := h.item(repositoryMonitorIssuePhasePROpened)
	item.LinkedPRNumber = 77
	if _, err := h.run(t, item, "cmd-refusal", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	h.requireNoTask(t)
	commandID := "cmd-refusal"
	action, err := h.store.GetWorkAction(context.Background(), h.monitor.Namespace, store.RepositoryMonitorWorkActionID(commandID, store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionPlan)))
	if err != nil {
		action, err = h.store.GetWorkAction(context.Background(), h.monitor.Namespace, store.RepositoryMonitorWorkActionID(commandID, store.RepositoryMonitorDesiredActionForActionKind(repositoryMonitorIssueActionImplementation)))
	}
	if err != nil || !strings.HasPrefix(action.BlockedReason, "phase_transition_not_allowed:") || !strings.Contains(action.BlockedReason, "#77") {
		t.Fatalf("work action = %+v err=%v, want a refusal naming #77", action, err)
	}
}

func TestRepositoryMonitorAdoptionRequiresExactForgeLogin(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-exact-login")
	h.server.userStatus = http.StatusForbidden
	h.server.viewerLogin = "orka-app"
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-app", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-exact", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 0 || h.server.commentCount() != 0 {
		t.Fatalf("adopted a human account's pull request as the App's: linked=%d comments=%d", item.LinkedPRNumber, h.server.commentCount())
	}
}

func TestRepositoryMonitorAdoptionLookupOutageDoesNotStartDuplicateWork(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-outage")
	h.server.pullsStatus = http.StatusBadGateway
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-outage", repositoryMonitorCommandIntentImplement)
	if err == nil || created != 0 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want the run to fail for retry", created, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionRateLimitDoesNotStartDuplicateWork(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-rate-limit")
	h.server.userRateLimited = true
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-rate-limit", repositoryMonitorCommandIntentImplement)
	if err == nil || created != 0 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want the run to fail for retry", created, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionGraphQLRateLimitDoesNotStartDuplicateWork(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-graphql-rate-limit")
	h.server.userStatus = http.StatusForbidden
	h.server.graphqlBody = `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-graphql-rate-limit", repositoryMonitorCommandIntentImplement)
	if err == nil || created != 0 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want the run to fail for retry", created, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionUndecodableListingSkipsAdoption(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-undecodable")
	h.server.pullsBody = `<html>not json</html>`
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	created, err := h.run(t, item, "cmd-undecodable", repositoryMonitorCommandIntentImplement)
	if err != nil || created != 1 {
		t.Fatalf("processIssueCommandRun() created=%d err=%v, want the command to proceed when the listing can never be decoded", created, err)
	}
}

func TestRepositoryMonitorAdoptionProceedsWhenCommentIsRejected(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-comment-forbidden")
	h.server.commentStatus = http.StatusForbidden
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-comment-forbidden", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	h.requireNoTask(t)
	if item.LinkedPRNumber != 77 || item.WorkflowPhase != repositoryMonitorIssuePhasePROpened {
		t.Fatalf("item phase=%q linked=%d, want #77 adopted without the comment", item.WorkflowPhase, item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorAdoptionSkippedWhenImplementationDisabled(t *testing.T) {
	t.Parallel()
	server := &adoptGitHubServer{pulls: []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}}
	monitor, reconciler, monitorStore := newRepositoryMonitorPolicyReconciler(t, "adopt-disabled", server, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Repair.Enabled = false
		m.Spec.Agents.Repairer = nil
		m.Spec.IssueWorkflow.Implementation.Enabled = new(false)
		m.Spec.IssueWorkflow.Implementation.RequirePlan = new(false)
	})
	h := &adoptHarness{monitor: monitor, reconciler: reconciler, store: monitorStore, server: server}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-disabled", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.SkipReason != "issue_workflow_phase_disabled" || item.LinkedPRNumber != 0 || server.commentCount() != 0 {
		t.Fatalf("skip=%q linked=%d comments=%d, want the disabled phase to block without GitHub writes", item.SkipReason, item.LinkedPRNumber, server.commentCount())
	}
}

func TestRepositoryMonitorAdoptionFollowsPullRequestPages(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-pages")
	h.server.pageSize = 1
	h.server.pulls = []adoptPullRequestFixture{
		{Number: 10, Login: "someone-else", Ref: "feature/a"},
		{Number: 11, Login: "someone-else", Ref: "feature/b"},
		{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"},
	}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-pages", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 77 {
		t.Fatalf("linked=%d, want #77 found on a later page", item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorAdoptionCommentIsAudited(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-audit")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	if _, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-audit", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	marker := repositoryMonitorExistingPullRequestMarker(h.monitor, 42, 77)
	record, err := h.store.GetGitHubMutationRecord(context.Background(), h.monitor.Namespace, "ghmut-"+repositoryMonitorShortHash(marker))
	if err != nil || record.Status != repositoryMonitorRunPhaseSucceeded || record.Operation != "create_comment" {
		t.Fatalf("mutation record = %+v err=%v, want a succeeded create_comment", record, err)
	}
}

func withAdoptionLookups(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"orka-bot"}`))
			return
		}
		if req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		next.ServeHTTP(w, req)
	})
}

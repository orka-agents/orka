package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type adoptPullRequestFixture struct {
	Number   int64
	Login    string
	Ref      string
	HeadRepo string
	Body     string
	Base     string
}

type adoptGitHubServer struct {
	mu              sync.Mutex
	userStatus      int
	viewerLogin     string
	pulls           []adoptPullRequestFixture
	comments        []string
	posted          int
	pullsStatus     int
	pageSize        int
	commentPageSize int
	commentLogins   []string
	beforePost      func()

	userRateLimited   bool
	userBody          string
	commentStatus     int
	commentRetryAfter string
	graphqlBody       string
	pullsBody         string
	interruptPulls    bool
	linkedPullBody    string
	linkedPullStatus  int
}

func (s *adoptGitHubServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost && req.URL.Path == "/repos/orka-agents/orka/issues/42/comments" && s.beforePost != nil {
		s.beforePost()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/user":
		if s.userRateLimited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, `{"message":"denied"}`, http.StatusForbidden)
			return
		}
		if s.userStatus != 0 && s.userStatus != http.StatusOK {
			http.Error(w, `{"message":"denied"}`, s.userStatus)
			return
		}
		body := s.userBody
		if body == "" {
			body = `{"login":"orka-bot"}`
		}
		_, _ = fmt.Fprint(w, body)
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/issues/42":
		_, _ = fmt.Fprint(w, `{"number":42,"state":"open","title":"Issue to implement","user":{"login":"author"}}`)
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/issues/43":
		_, _ = fmt.Fprint(w, `{"number":43,"state":"open","title":"Unrelated issue","user":{"login":"author"}}`)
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
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/77":
		if s.linkedPullStatus != 0 {
			w.WriteHeader(s.linkedPullStatus)
			return
		}
		body := s.linkedPullBody
		if body == "" {
			body = `{"state":"open","merged":false}`
		}
		_, _ = fmt.Fprint(w, body)
	case req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls":
		s.writePullRequestsPage(w, req)
	case req.URL.Path == "/repos/orka-agents/orka/issues/42/comments" && req.Method == http.MethodGet:
		s.writeCommentsPage(w, req)
	case req.URL.Path == "/repos/orka-agents/orka/issues/42/comments" && req.Method == http.MethodPost:
		if s.commentStatus != 0 {
			if s.commentRetryAfter != "" {
				w.Header().Set("Retry-After", s.commentRetryAfter)
			}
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
		_, _ = fmt.Fprintf(w, `{"id":%d,"html_url":"https://github.com/orka-agents/orka/issues/42#issuecomment-%d"}`, len(s.comments), len(s.comments))
	default:
		http.NotFound(w, req)
	}
}

func (s *adoptGitHubServer) writePullRequestsPage(w http.ResponseWriter, req *http.Request) {
	if s.interruptPulls {
		w.Header().Set("Content-Length", "100")
		_, _ = fmt.Fprint(w, `[{"number":`)
		return
	}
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
		headRepo := firstNonEmptyString(pull.HeadRepo, "orka-agents/orka")
		out = append(out, map[string]any{
			"number": pull.Number, "html_url": fmt.Sprintf("https://github.com/orka-agents/orka/pull/%d", pull.Number), "body": pull.Body,
			"user": map[string]any{"login": pull.Login},
			"head": map[string]any{"ref": pull.Ref, "repo": map[string]any{"full_name": headRepo}},
			"base": map[string]any{"ref": firstNonEmptyString(pull.Base, "main"), "repo": map[string]any{"full_name": "orka-agents/orka"}},
		})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *adoptGitHubServer) writeCommentsPage(w http.ResponseWriter, req *http.Request) {
	start, end := 0, len(s.comments)
	if s.commentPageSize > 0 {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		start = min((page-1)*s.commentPageSize, end)
		end = min(start+s.commentPageSize, end)
		if end < len(s.comments) {
			w.Header().Set("Link", `<next>; rel="next"`)
		}
	}
	out := make([]map[string]any, 0, end-start)
	for index := start; index < end; index++ {
		login := "orka-bot"
		if index < len(s.commentLogins) {
			login = s.commentLogins[index]
		}
		out = append(out, map[string]any{"id": index + 1, "html_url": fmt.Sprintf("https://github.com/orka-agents/orka/issues/42#issuecomment-%d", index+1), "body": s.comments[index], "user": map[string]string{"login": login}})
	}
	_ = json.NewEncoder(w).Encode(out)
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
	run := h.commandRun(t, item, id, intent)
	return h.reconciler.processIssueCommandRun(context.Background(), h.monitor, run, item, "orka-agents", "orka")
}

func (h *adoptHarness) commandRun(t *testing.T, item *store.MonitorItem, id, intent string) *store.MonitorRun {
	t.Helper()
	ctx := context.Background()
	command := &store.CommandEvent{ID: id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorIssueKind, Number: item.Number, Source: "label", CommentID: id, Intent: intent, Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now()}
	if err := h.store.CreateCommandEvent(ctx, command); err != nil {
		t.Fatal(err)
	}
	return &store.MonitorRun{ID: "run-" + id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Trigger: "command", CommandEventID: command.ID, TargetKind: repositoryMonitorIssueKind, TargetNumber: item.Number, StartedAt: time.Now()}
}

func (h *adoptHarness) useAppCredential(t *testing.T) {
	t.Helper()
	secret := repositoryMonitorControllerTestSecret("forge-app-fixture", map[string][]byte{repositoryMonitorTokenKey: []byte("ghs_test_fixture")})
	if err := h.reconciler.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	h.monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: secret.Name}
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
	h.useAppCredential(t)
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

func TestRepositoryMonitorClosedAdoptedPullRequestAllowsImplementation(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-closed-pr")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-adopt-first", repositoryMonitorCommandIntentImplement); err != nil || item.LinkedPRNumber != 77 {
		t.Fatalf("linked=%d err=%v; want adopted PR", item.LinkedPRNumber, err)
	}
	item, err := h.store.GetMonitorItem(context.Background(), h.monitor.Namespace, h.monitor.Name, item.Kind, item.ItemKey)
	if err != nil {
		t.Fatal(err)
	}
	h.server.pulls = nil
	h.server.linkedPullStatus = http.StatusServiceUnavailable
	if _, err := h.run(t, item, "cmd-adopt-outage", repositoryMonitorCommandIntentImplement); !repositoryMonitorGitHubLookupTransient(err) || item.LinkedPRNumber != 77 {
		t.Fatalf("linked=%d err=%v; want transient failure to preserve the link", item.LinkedPRNumber, err)
	}
	h.server.linkedPullStatus = 0
	h.server.linkedPullBody = `{"state":"closed","merged":true}`
	if created, err := h.run(t, item, "cmd-adopt-merged", repositoryMonitorCommandIntentImplement); err != nil || created != 0 || item.LinkedPRNumber != 77 {
		t.Fatalf("created=%d linked=%d err=%v; want merged PR to remain linked", created, item.LinkedPRNumber, err)
	}
	h.server.linkedPullBody = `{"state":"closed","merged":false}`
	if created, err := h.run(t, item, "cmd-adopt-closed", repositoryMonitorCommandIntentImplement); err != nil || created != 1 || item.LinkedPRNumber != 0 {
		t.Fatalf("created=%d linked=%d err=%v; want normal planning after closing the PR", created, item.LinkedPRNumber, err)
	}
}

func TestRepositoryMonitorAdoptionDoesNotDisplaceActivePlanningTask(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-active-plan")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhasePlanQueued)
	item.LastActionTaskName = "active-decompose"
	item.LastActionKind = repositoryMonitorIssueActionDecompose
	if created, err := h.run(t, item, "cmd-plan-active", repositoryMonitorCommandIntentPlan); err != nil || created != 0 || item.LinkedPRNumber != 0 || item.WorkflowPhase != repositoryMonitorIssuePhasePlanQueued || h.server.commentCount() != 0 {
		t.Fatalf("created=%d phase=%s linked=%d err=%v; want the active task to retain its phase", created, item.WorkflowPhase, item.LinkedPRNumber, err)
	}
}

func TestRepositoryMonitorAdoptionDoesNotRequirePlanner(t *testing.T) {
	t.Parallel()
	for _, intent := range []string{repositoryMonitorCommandIntentPlan, repositoryMonitorCommandIntentImplement} {
		t.Run(intent, func(t *testing.T) {
			h := newAdoptHarness(t, "adopt-no-planner")
			h.monitor.Spec.Agents.Planner = nil
			h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
			item := h.item(repositoryMonitorIssuePhaseDiscovered)
			if created, err := h.run(t, item, "cmd-adopt-no-planner", intent); err != nil || created != 0 || item.LinkedPRNumber != 77 {
				t.Fatalf("created=%d linked=%d err=%v; want adoption without a planner", created, item.LinkedPRNumber, err)
			}
			h.requireNoTask(t)
		})
	}
}

func TestRepositoryMonitorAdoptsPullRequestOpenedDuringPlanning(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := newAdoptHarness(t, "adopt-after-plan")
	h.monitor.Spec.Targets.Issues.Enabled = true
	item := repositoryMonitorItemFromIssue(h.monitor, repositoryMonitorIssue{Number: 42, State: "open", Title: "Issue to implement", Author: "author"}, nil)
	const commandID = "cmd-plan-handoff"
	if created, err := h.run(t, item, commandID, repositoryMonitorCommandIntentImplement); err != nil || created != 1 || item.WorkflowPhase != repositoryMonitorIssuePhasePlanQueued {
		t.Fatalf("created=%d phase=%s err=%v; want plan queued", created, item.WorkflowPhase, err)
	}
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "renamed", Body: "Fixes #42 <!-- tracking note -->"}}
	plan := &store.ActionRecord{ID: "plan-42", CommandEventID: commandID, ActionKind: repositoryMonitorIssueActionPlan, TaskName: item.LastActionTaskName, Verdict: repositoryMonitorIssueVerdictReady}
	if applied, err := h.reconciler.applyIssueActionRecord(ctx, h.monitor, item, plan, nil); err != nil || !applied || item.WorkflowPhase != repositoryMonitorIssuePhasePlanned || item.LinkedPRNumber != 0 {
		t.Fatalf("applied=%t phase=%s linked=%d err=%v; want plan recorded before adoption", applied, item.WorkflowPhase, item.LinkedPRNumber, err)
	}
	h.server.commentStatus = http.StatusForbidden
	h.server.commentRetryAfter = "120"
	started := time.Now()
	handoff, delay, err := h.reconciler.processNextQueuedMonitorRun(ctx, h.monitor, "orka-agents", "orka")
	if err != nil || handoff == nil || handoff.Trigger != repositoryMonitorRunTriggerImplementationHandoff || handoff.Phase != repositoryMonitorRunPhaseQueued || delay != 120*time.Second || handoff.StartedAt.Before(started.Add(delay)) {
		t.Fatalf("handoff=%+v delay=%s err=%v; want retry queued for at least 120s", handoff, delay, err)
	}
	h.requireUnrelatedRunDuringHandoffBackoff(t)
	h.server.commentStatus = 0
	handoff.StartedAt = time.Now()
	if err := h.store.UpdateMonitorRun(ctx, handoff); err != nil {
		t.Fatal(err)
	}
	if processed, _, err := h.reconciler.processNextQueuedMonitorRun(ctx, h.monitor, "orka-agents", "orka"); err != nil || processed == nil || processed.ID != handoff.ID || processed.Phase != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("processed=%+v err=%v; want successful handoff retry", processed, err)
	}
	stored, err := h.store.GetMonitorItem(ctx, h.monitor.Namespace, h.monitor.Name, repositoryMonitorIssueKind, "42")
	if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhasePROpened || stored.LinkedPRNumber != 77 {
		t.Fatalf("stored=%+v err=%v; want adoption after planning", stored, err)
	}
	if tasks := repositoryMonitorTestTaskCount(t, h.reconciler); tasks != 1 {
		t.Fatalf("created %d tasks, want only the planner", tasks)
	}
}

func (h *adoptHarness) requireUnrelatedRunDuringHandoffBackoff(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	other := h.commandRun(t, &store.MonitorItem{Number: 43}, "resume-other-issue", repositoryMonitorCommandIntentResume)
	other.Phase = repositoryMonitorRunPhaseQueued
	if err := h.store.CreateMonitorRun(ctx, other); err != nil {
		t.Fatal(err)
	}
	if processed, _, err := h.reconciler.processNextQueuedMonitorRun(ctx, h.monitor, "orka-agents", "orka"); err != nil || processed == nil || processed.ID != other.ID || processed.Phase != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("processed=%+v err=%v; want unrelated run to succeed during handoff backoff", processed, err)
	}
	if processed, delay, err := h.reconciler.processNextQueuedMonitorRun(ctx, h.monitor, "orka-agents", "orka"); err != nil || processed != nil || delay <= repositoryMonitorCommandRetryDelay {
		t.Fatalf("processed=%+v delay=%s err=%v; want no early handoff retry", processed, delay, err)
	}
}

func TestRepositoryMonitorAdoptionRequiresExactForgeLogin(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-exact-login")
	h.server.userStatus = http.StatusForbidden
	h.server.viewerLogin = "orka-app"
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-app[bot]", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-exact", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 0 || h.server.commentCount() != 0 {
		t.Fatalf("treated a non-App credential as the App: linked=%d comments=%d", item.LinkedPRNumber, h.server.commentCount())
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
	h.useAppCredential(t)
	h.server.userStatus = http.StatusForbidden
	h.server.graphqlBody = `{"data":{"viewer":{"login":"orka-app"}},"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`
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
		m.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
		m.Spec.IssueWorkflow.Implementation.Enabled = new(false)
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
	h.server.pulls = make([]adoptPullRequestFixture, repositoryMonitorAdoptMaxPages+1)
	h.server.pulls[0] = adoptPullRequestFixture{Number: 76, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00", Base: "release"}
	h.server.pulls[repositoryMonitorAdoptMaxPages-1] = adoptPullRequestFixture{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-pages", repositoryMonitorCommandIntentImplement); err != nil {
		t.Fatal(err)
	}
	if item.LinkedPRNumber != 77 {
		t.Fatalf("linked=%d, want #77 found on a later page", item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorAdoptionStopsAtPageLimit(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-page-limit")
	h.server.pageSize = 1
	h.server.pulls = make([]adoptPullRequestFixture, repositoryMonitorAdoptMaxPages+1)
	h.server.pulls[repositoryMonitorAdoptMaxPages] = adoptPullRequestFixture{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if created, err := h.run(t, item, "cmd-page-limit", repositoryMonitorCommandIntentImplement); !errors.Is(err, errRepositoryMonitorAdoptRetryable) || created != 0 || item.LinkedPRNumber != 0 {
		t.Fatalf("created=%d linked=%d err=%v; want incomplete lookup without planning", created, item.LinkedPRNumber, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionDoesNotPostAfterIncompleteCommentScan(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-comment-page-limit")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	h.server.commentPageSize = 1
	h.server.comments = make([]string, repositoryMonitorAdoptMaxPages+1)
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-comment-page-limit", repositoryMonitorCommandIntentImplement); err != nil || item.LinkedPRNumber != 77 || h.server.commentCount() != 0 {
		t.Fatalf("linked=%d comments=%d err=%v; want adoption without a potentially duplicate comment", item.LinkedPRNumber, h.server.commentCount(), err)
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

func TestRepositoryMonitorAdoptionIgnoresQuotedClosingPhrases(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"<!-- Fixes #42 -->", "> Fixes #42", "```md\nFixes #42\n```", "Example: `Fixes #42`", "Example: <code>Fixes #42</code>"} {
		if repositoryMonitorPullRequestBodyClosesIssue(body, 42) {
			t.Errorf("matched a closing phrase in %q", body)
		}
	}
	for _, body := range []string{"Fixes #42 <!-- tracking note -->", "## Fixes #42 <!-- tracking note -->", "Notes: <code>example</code>; fixes #42"} {
		if !repositoryMonitorPullRequestBodyClosesIssue(body, 42) {
			t.Errorf("missed a closing phrase in %q", body)
		}
	}
}

func TestRepositoryMonitorAdoptionCommentMarkersRequireForgeAuthor(t *testing.T) {
	t.Parallel()
	for _, ownMarker := range []bool{false, true} {
		t.Run(strconv.FormatBool(ownMarker), func(t *testing.T) {
			h := newAdoptHarness(t, "adopt-comment-pages")
			h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
			h.server.commentPageSize = 1
			h.server.comments = make([]string, repositoryMonitorAdoptMaxPages)
			marker := repositoryMonitorExistingPullRequestMarker(h.monitor, 42, 77)
			h.server.comments[0] = marker
			h.server.commentLogins = []string{"someone-else"}
			if ownMarker {
				h.server.comments[len(h.server.comments)-1] = marker
			}
			if _, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-comment-pages", repositoryMonitorCommandIntentImplement); err != nil {
				t.Fatal(err)
			}
			if posted := h.server.commentCount(); (ownMarker && posted != 0) || (!ownMarker && posted != 1) {
				t.Fatalf("posted %d comments with own marker present = %v", posted, ownMarker)
			}
		})
	}
}

func TestRepositoryMonitorAdoptionCommentHasOneClaimOwner(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-overlap")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	entered, release := make(chan struct{}), make(chan struct{})
	var postOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	h.server.beforePost = func() {
		postOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	ctx := context.Background()
	firstItem := h.item(repositoryMonitorIssuePhaseDiscovered)
	firstRun := h.commandRun(t, firstItem, "cmd-overlap-first", repositoryMonitorCommandIntentImplement)
	done := make(chan error, 1)
	go func() {
		_, err := h.reconciler.processIssueCommandRun(ctx, h.monitor, firstRun, firstItem, "orka-agents", "orka")
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("first command did not attempt to post: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first command did not reach the GitHub server")
	}
	_, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-overlap-second", repositoryMonitorCommandIntentImplement)
	if !errors.Is(err, errRepositoryMonitorMutationInFlight) {
		t.Fatalf("second command was not held by the active claim: %v", err)
	}
	unblock()
	if err := <-done; err != nil || h.server.commentCount() != 1 {
		t.Fatalf("first command err=%v comments=%d; want exactly one comment", err, h.server.commentCount())
	}
}

func TestRepositoryMonitorAdoptionRecoversExpiredCommentClaim(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-expired-claim")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	marker := repositoryMonitorExistingPullRequestMarker(h.monitor, 42, 77)
	h.server.comments = []string{marker}
	record := &store.GitHubMutationRecord{
		ID: "ghmut-" + repositoryMonitorShortHash(marker), MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name,
		Operation: "create_comment", TargetKind: repositoryMonitorIssueKind, TargetNumber: 42,
		Status: repositoryMonitorAutomergeStateStarted, CreatedAt: time.Now().Add(-2 * repositoryMonitorAdoptCommentLease),
	}
	if err := h.store.CreateGitHubMutationRecord(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-expired-claim", repositoryMonitorCommandIntentImplement); err != nil || item.LinkedPRNumber != 77 || h.server.commentCount() != 0 {
		t.Fatalf("linked=%d err=%v; want to adopt without repeating the previous comment", item.LinkedPRNumber, err)
	}
	recovered, err := h.store.GetGitHubMutationRecord(context.Background(), h.monitor.Namespace, record.ID)
	if err != nil || recovered.Status != repositoryMonitorRunPhaseSucceeded || recovered.ExternalID != "1" || !strings.HasSuffix(recovered.GitHubURL, "#issuecomment-1") {
		t.Fatalf("recovered=%+v err=%v; want the original audit completed", recovered, err)
	}
}

func TestRepositoryMonitorAdoptionInterruptedLookupSchedulesCommandRetry(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-interrupted")
	h.monitor.Spec.Targets.Issues.Enabled = true
	h.server.interruptPulls = true
	ctx := context.Background()
	run := h.commandRun(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-interrupted", repositoryMonitorCommandIntentImplement)
	run.Phase = repositoryMonitorRunPhaseQueued
	if err := h.store.CreateMonitorRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	processed, _, err := h.reconciler.executeClaimedMonitorRun(ctx, h.monitor, *run, "orka-agents", "orka")
	if err != nil || processed == nil || !strings.HasPrefix(processed.Error, "[retry_scheduled]") || !strings.Contains(processed.Error, "unexpected EOF") {
		t.Fatalf("processed = %+v, err = %v; want interrupted response classified for retry", processed, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionDoesNotUseGraphQLAfterMalformedUserResponse(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-malformed-user")
	h.useAppCredential(t)
	h.server.userBody = "<html>invalid identity</html>"
	h.server.viewerLogin = "orka-app"
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-app[bot]", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if created, err := h.run(t, item, "cmd-malformed-user", repositoryMonitorCommandIntentImplement); err != nil || created != 1 || item.LinkedPRNumber != 0 {
		t.Fatalf("created=%d err=%v linked=%d; want normal planning", created, err, item.LinkedPRNumber)
	}
}

func TestRepositoryMonitorAdoptionRetriesThrottledComment(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-comment-throttled")
	h.monitor.Spec.Targets.Issues.Enabled = true
	h.server.commentStatus = http.StatusForbidden
	h.server.commentRetryAfter = "120"
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	_, err := h.run(t, item, "cmd-comment-throttled", repositoryMonitorCommandIntentImplement)
	if apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); !ok || apiErr.RetryAfter != 120*time.Second || repositoryMonitorRunFailureState(err) != repositoryMonitorRunFailureGitHubRateLimited || item.LinkedPRNumber != 0 {
		t.Fatalf("err=%v linked=%d; want rate-limited retry before adopting", err, item.LinkedPRNumber)
	}
	ctx := context.Background()
	run := h.commandRun(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-comment-throttled-run", repositoryMonitorCommandIntentImplement)
	run.Phase = repositoryMonitorRunPhaseQueued
	if err := h.store.CreateMonitorRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	processed, delay, err := h.reconciler.executeClaimedMonitorRun(ctx, h.monitor, *run, "orka-agents", "orka")
	if err != nil || processed == nil || processed.Phase != repositoryMonitorRunPhaseQueued || delay != 120*time.Second || processed.StartedAt.Before(started.Add(delay)) {
		t.Fatalf("processed=%+v delay=%s err=%v; want retry queued for at least 120s", processed, delay, err)
	}
	command, err := h.store.GetCommandEvent(ctx, h.monitor.Namespace, run.CommandEventID)
	if err != nil {
		t.Fatal(err)
	}
	if blocked, queued, err := h.reconciler.ensureNoExistingCommandRunBlocksQueue(ctx, h.monitor, *command, run.ID); err != nil || !blocked || queued {
		t.Fatalf("blocked=%t queued=%t err=%v; want command reconciliation to preserve its scheduled retry", blocked, queued, err)
	}
	if processed, delay, err := h.reconciler.processNextQueuedMonitorRun(ctx, h.monitor, "orka-agents", "orka"); err != nil || processed != nil || delay <= repositoryMonitorCommandRetryDelay {
		t.Fatalf("processed=%+v delay=%s err=%v; want no early retry", processed, delay, err)
	}
	h.requireNoTask(t)
}

func TestRepositoryMonitorAdoptionAdvancesPastFailedCommentClaim(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-failed-claim")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	h.server.commentStatus = http.StatusForbidden
	if _, err := h.run(t, h.item(repositoryMonitorIssuePhaseDiscovered), "cmd-forbidden", repositoryMonitorCommandIntentImplement); err != nil || h.server.commentCount() != 0 {
		t.Fatalf("err=%v comments=%d; want adoption without posting a forbidden comment", err, h.server.commentCount())
	}
	h.server.commentStatus = 0
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-after-forbidden", repositoryMonitorCommandIntentImplement); err != nil || item.LinkedPRNumber != 77 || h.server.commentCount() != 1 {
		t.Fatalf("err=%v linked=%d comments=%d; want a successful adoption after the failed claim", err, item.LinkedPRNumber, h.server.commentCount())
	}
}

func TestRepositoryMonitorAdoptionRetriesRequestTimeout(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-http-timeout")
	h.server.pullsStatus = http.StatusRequestTimeout
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if _, err := h.run(t, item, "cmd-http-timeout", repositoryMonitorCommandIntentImplement); repositoryMonitorRunFailureState(err) != repositoryMonitorRunRetryScheduled {
		t.Fatalf("err=%v; want HTTP 408 classified for retry", err)
	}
	h.requireNoTask(t)
}

type adoptionHandoffFailingStore struct {
	store.RepositoryMonitorStore
	failRun   bool
	failEvent bool
}

func (s *adoptionHandoffFailingStore) CreateMonitorRun(ctx context.Context, run *store.MonitorRun) error {
	if s.failRun {
		s.failRun = false
		return store.ErrUnavailable
	}
	return s.RepositoryMonitorStore.CreateMonitorRun(ctx, run)
}

func (s *adoptionHandoffFailingStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	if s.failEvent && event.EventType == repositoryMonitorExistingPullRequestEvent {
		s.failEvent = false
		return store.ErrUnavailable
	}
	return s.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

func TestRepositoryMonitorAdoptionHandoffCanRetryBeforeItemIsTerminal(t *testing.T) {
	t.Parallel()
	h := newAdoptHarness(t, "adopt-handoff-retry")
	h.server.pulls = []adoptPullRequestFixture{{Number: 77, Login: "orka-bot", Ref: "orka/issue-42-deadbeef00"}}
	h.reconciler.Store = &adoptionHandoffFailingStore{RepositoryMonitorStore: h.store, failRun: true, failEvent: true}
	ctx := context.Background()
	item := h.item(repositoryMonitorIssuePhaseDiscovered)
	if err := h.store.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	run := h.commandRun(t, item, "cmd-handoff-retry", repositoryMonitorCommandIntentImplement)
	for range 2 {
		_, err := h.reconciler.processIssueCommandRun(ctx, h.monitor, run, item, "orka-agents", "orka")
		if !errors.Is(err, store.ErrUnavailable) || repositoryMonitorRunFailureState(err) != repositoryMonitorRunRetryScheduled || item.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered {
			t.Fatalf("phase=%s err=%v; want retry before terminal update", item.WorkflowPhase, err)
		}
		stored, err := h.store.GetMonitorItem(ctx, h.monitor.Namespace, h.monitor.Name, item.Kind, item.ItemKey)
		if err != nil || stored.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered {
			t.Fatalf("stored=%+v err=%v; want item left retryable", stored, err)
		}
		item = stored
	}
	if _, err := h.reconciler.processIssueCommandRun(ctx, h.monitor, run, item, "orka-agents", "orka"); err != nil || item.LinkedPRNumber != 77 || h.server.commentCount() != 1 {
		t.Fatalf("linked=%d comments=%d err=%v; want completed handoff and one comment", item.LinkedPRNumber, h.server.commentCount(), err)
	}
	runs, _, err := h.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Limit: 10})
	if err != nil || len(runs) != 1 || runs[0].TargetNumber != 77 {
		t.Fatalf("runs=%+v err=%v; want one linked review run", runs, err)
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

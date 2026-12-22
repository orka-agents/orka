package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const repositoryMonitorRequestersTestPR = `[
	{"number":7,"title":"Change","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"contributor"},"base":{"ref":"main","sha":"base7","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":"head7","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[{"name":"orka:review"}]}
]`

type repositoryMonitorRequestersGitHub struct {
	mu               sync.Mutex
	events           []map[string]any
	fullHistory      bool
	exactHistory     bool
	otherPRReads     int
	codeOwners       map[string]string
	contentsDeny     bool
	rateLimitBody    string
	rateLimitHeaders map[string]string
	teams            map[string]map[string]string
	hiddenTeams      map[string]bool
	contentsRefs     []string
	gateRequests     int
	collaborators    map[string]string
	prBody           string
	contentsCode     int
	secretTeams      map[string]bool
	teamRepoRoles    map[string]string
	collaboratorDeny map[string]bool
	contentsBody     map[string]map[string]any
	rawContents      map[string]string
	checks           map[string]string
	roleReads        int
}

func (g *repositoryMonitorRequestersGitHub) labeled(actor string, at time.Time) *repositoryMonitorRequestersGitHub {
	return g.labeledWith(actor, "orka:review", at)
}

func (g *repositoryMonitorRequestersGitHub) labeledWith(actor, label string, at time.Time) *repositoryMonitorRequestersGitHub {
	g.events = append(g.events, map[string]any{"id": len(g.events) + 1, "event": "labeled", "actor": map[string]any{"login": actor}, "label": map[string]any{"name": label}, "created_at": at.UTC().Format(time.RFC3339)})
	return g
}

func (g *repositoryMonitorRequestersGitHub) unlabeled(actor string, at time.Time) *repositoryMonitorRequestersGitHub {
	g.events = append(g.events, map[string]any{"id": len(g.events) + 1, "event": "unlabeled", "actor": map[string]any{"login": actor}, "label": map[string]any{"name": "orka:review"}, "created_at": at.UTC().Format(time.RFC3339)})
	return g
}

func (g *repositoryMonitorRequestersGitHub) serve(w http.ResponseWriter, req *http.Request) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := req.URL.Path
	switch {
	case g.checks != nil && strings.HasSuffix(path, "/check-runs"):
		sha := strings.TrimSuffix(strings.TrimPrefix(path, "/repos/orka-agents/orka/commits/"), "/check-runs")
		runs := []map[string]any{}
		if conclusion, ok := g.checks[sha]; ok && (req.URL.Query().Get("page") == "" || req.URL.Query().Get("page") == "1") {
			runs = append(runs, map[string]any{"id": 1, "name": "tests", "status": "completed", "conclusion": conclusion})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
		return true
	case g.checks != nil && strings.HasSuffix(path, "/status"):
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "statuses": []any{}})
		return true
	case path == "/repos/orka-agents/orka/issues/6/events":
		g.otherPRReads++
		w.WriteHeader(http.StatusBadGateway)
		return true
	case path == "/repos/orka-agents/orka/issues/7/events":
		return g.serveEvents(w, req)
	case strings.HasPrefix(path, "/repos/orka-agents/orka/contents/"):
		return g.serveContents(w, req)
	case strings.HasPrefix(path, "/orgs/"):
		return g.serveTeams(w, req)
	case strings.HasPrefix(path, "/repos/orka-agents/orka/collaborators/"):
		g.roleReads++
		login := strings.TrimSuffix(strings.TrimPrefix(path, "/repos/orka-agents/orka/collaborators/"), "/permission")
		if g.collaboratorDeny[login] {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			return true
		}
		role, ok := g.collaborators[login]
		if !ok {
			http.NotFound(w, req)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"permission": "read", "role_name": role})
		return true
	}
	return false
}

func (g *repositoryMonitorRequestersGitHub) serveEvents(w http.ResponseWriter, req *http.Request) bool {
	path := req.URL.Path
	g.gateRequests++
	if g.fullHistory {
		page := make([]map[string]any, repositoryMonitorGitHubPerPage)
		for i := range page {
			page[i] = map[string]any{"event": "commented", "actor": map[string]any{"login": "someone"}}
		}
		pageNumber, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if pageNumber == 1 {
			copy(page, g.events)
		}
		if !g.exactHistory || pageNumber < repositoryMonitorIssueEventPageLimit {
			w.Header().Set("Link", fmt.Sprintf(`<%s?page=%d>; rel="next"`, path, pageNumber+1))
		}
		_ = json.NewEncoder(w).Encode(page)
		return true
	}
	if req.URL.Query().Get("page") != "1" {
		_, _ = w.Write([]byte(`[]`))
		return true
	}
	_ = json.NewEncoder(w).Encode(g.events)
	return true
}

func (g *repositoryMonitorRequestersGitHub) serveContents(w http.ResponseWriter, req *http.Request) bool {
	path := req.URL.Path
	g.gateRequests++
	g.contentsRefs = append(g.contentsRefs, req.URL.Query().Get("ref"))
	if g.rateLimitBody != "" {
		for name, value := range g.rateLimitHeaders {
			w.Header().Set(name, value)
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(g.rateLimitBody))
		return true
	}
	if g.contentsDeny {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		return true
	}
	if g.contentsCode != 0 {
		w.WriteHeader(g.contentsCode)
		_, _ = w.Write([]byte(`{"message":"server error"}`))
		return true
	}
	file := strings.TrimPrefix(path, "/repos/orka-agents/orka/contents/")
	key := req.URL.Query().Get("ref") + ":" + file
	if req.Header.Get("Accept") == "application/vnd.github.raw+json" {
		if content, ok := g.rawContents[key]; ok && req.Header.Get("Authorization") == repositoryMonitorTestBearerHeader() {
			_, _ = w.Write([]byte(content))
		} else {
			http.NotFound(w, req)
		}
		return true
	}
	if raw, ok := g.contentsBody[key]; ok {
		_ = json.NewEncoder(w).Encode(raw)
		return true
	}
	content, ok := g.codeOwners[key]
	if !ok {
		http.NotFound(w, req)
		return true
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
	return true
}

func (g *repositoryMonitorRequestersGitHub) serveTeams(w http.ResponseWriter, req *http.Request) bool {
	path := req.URL.Path
	g.gateRequests++
	parts := strings.Split(strings.TrimPrefix(path, "/orgs/"), "/")
	if len(parts) < 3 || parts[1] != "teams" {
		http.NotFound(w, req)
		return true
	}
	team := parts[0] + "/" + parts[2]
	members, ok := g.teams[team]
	if !ok || g.hiddenTeams[team] {
		http.NotFound(w, req)
		return true
	}
	if len(parts) == 3 {
		privacy := "closed"
		if g.secretTeams[team] {
			privacy = "secret"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"slug": parts[2], "privacy": privacy})
		return true
	}
	if len(parts) == 6 && parts[3] == "repos" {
		if req.Header.Get("Accept") != "application/vnd.github.v3.repository+json" {
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		if role, limited := g.teamRepoRoles[team]; limited && role == "" {
			http.NotFound(w, req)
			return true
		}
		push := g.teamRepoRoles[team] != "read"
		_ = json.NewEncoder(w).Encode(map[string]any{"full_name": parts[4] + "/" + parts[5], "permissions": map[string]bool{"pull": true, "push": push}})
		return true
	}
	state, ok := members[parts[4]]
	if !ok {
		http.NotFound(w, req)
		return true
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"state": state, "role": "member"})
	return true
}

type repositoryMonitorRequestersHarness struct {
	t          *testing.T
	ctx        context.Context
	client     client.Client
	store      *storageclient.Client
	reconciler *RepositoryMonitorReconciler
	monitor    *corev1alpha1.RepositoryMonitor
	github     *repositoryMonitorRequestersGitHub
}

func newRepositoryMonitorRequestersHarness(t *testing.T, name string, github *repositoryMonitorRequestersGitHub, mutate func(*corev1alpha1.RepositoryMonitor)) *repositoryMonitorRequestersHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	if github.collaborators == nil {
		github.collaborators = map[string]string{"maintainer": "write", "teammate": "maintain", "invitee": "write", "outsider": "write", "reviewer": "read", "triager": "triage"}
	}
	monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
	monitor.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{CodeOwners: repositoryMonitorCodeOwnersRepository}
	if mutate != nil {
		mutate(monitor)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	body := repositoryMonitorRequestersTestPR
	if github.prBody != "" {
		body = github.prBody
	}
	server := newUnstartedRepositoryMonitorPullRequestInventoryServer(t, body, repositoryMonitorTestBearerHeader())
	t.Cleanup(server.Close)
	original := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if github.serve(w, req) {
			return
		}
		original.ServeHTTP(w, req)
	})
	server.Start()
	monitorStore := setupControllerSQLiteStore(t)
	return &repositoryMonitorRequestersHarness{
		t: t, ctx: context.Background(), client: cl, store: monitorStore, monitor: monitor, github: github,
		reconciler: &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: monitorStore, GitHubAPIBaseURL: server.URL},
	}
}

func repositoryMonitorRequestersPollRun(id string) *store.MonitorRun {
	return &store.MonitorRun{ID: id, Trigger: "schedule", TargetKind: repositoryMonitorPullRequestKind}
}

func repositoryMonitorRequestersWebhookRun(id string) *store.MonitorRun {
	return &store.MonitorRun{ID: id, Trigger: "pull_request_event", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 7, TargetSHA: "head7"}
}

func (h *repositoryMonitorRequestersHarness) run(run *store.MonitorRun) int {
	h.t.Helper()
	run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
	_, created, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka")
	if err != nil {
		h.t.Fatalf("processPullRequestInventoryRun(%s) error = %v", run.ID, err)
	}
	return created
}

func (h *repositoryMonitorRequestersHarness) item() *store.MonitorItem {
	h.t.Helper()
	item, err := h.store.GetMonitorItem(h.ctx, h.monitor.Namespace, h.monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		h.t.Fatalf("GetMonitorItem() error = %v", err)
	}
	return item
}

func (h *repositoryMonitorRequestersHarness) condition() *metav1.Condition {
	h.t.Helper()
	var current corev1alpha1.RepositoryMonitor
	if err := h.client.Get(h.ctx, types.NamespacedName{Namespace: h.monitor.Namespace, Name: h.monitor.Name}, &current); err != nil {
		h.t.Fatal(err)
	}
	return meta.FindStatusCondition(current.Status.Conditions, repositoryMonitorReviewRequestersConditionType)
}

func (h *repositoryMonitorRequestersHarness) skipEvents() int {
	h.t.Helper()
	events, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: "item_skipped", Limit: 20})
	if err != nil {
		h.t.Fatal(err)
	}
	return len(events)
}

func (h *repositoryMonitorRequestersHarness) seedReviewedHead(reviewedAt time.Time) {
	h.t.Helper()
	record := &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictPassed, CreatedAt: reviewedAt,
	}
	if err := h.store.CreateReviewRecord(h.ctx, record); err != nil {
		h.t.Fatal(err)
	}
	item := &store.MonitorItem{
		MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7,
		State: repositoryMonitorItemStateOpen, BaseBranch: "main", HeadSHA: "head7", LastReviewID: "missing-task",
		LastVerdict: repositoryMonitorReviewVerdictPassed, LastReviewedHeadSHA: "head7",
	}
	if err := h.store.UpsertMonitorItem(h.ctx, item); err != nil {
		h.t.Fatal(err)
	}
}

func repositoryMonitorRequestersOwners(content string) map[string]string {
	return map[string]string{"main:CODEOWNERS": content}
}

func TestRepositoryMonitorReviewRequestersGateLabelledReviews(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	tests := []struct {
		name       string
		github     *repositoryMonitorRequestersGitHub
		mutate     func(*corev1alpha1.RepositoryMonitor)
		wantTasks  int
		wantSkip   string
		wantReason string
	}{
		{
			name:       "a CODEOWNERS user's label is reviewed",
			github:     (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", labelledAt),
			wantTasks:  1,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name:       "a label re-applied by a triager who is not a code owner is refused",
			github:     (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", labelledAt).unlabeled("triager", labelledAt.Add(time.Minute)).labeled("triager", labelledAt.Add(2*time.Minute)),
			wantSkip:   repositoryMonitorSkipReasonRequesterNotAuthorized,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name: "an active member of a CODEOWNERS team is reviewed",
			github: (&repositoryMonitorRequestersGitHub{
				codeOwners: repositoryMonitorRequestersOwners("# owners\n/docs/ @someone-else\n* @orka-agents/maintainers\n"),
				teams:      map[string]map[string]string{"orka-agents/maintainers": {"teammate": "active"}},
			}).labeled("teammate", labelledAt),
			wantTasks:  1,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name: "a pending invitation to a CODEOWNERS team is refused",
			github: (&repositoryMonitorRequestersGitHub{
				codeOwners: repositoryMonitorRequestersOwners("* @orka-agents/maintainers\n"),
				teams:      map[string]map[string]string{"orka-agents/maintainers": {"invitee": "pending"}},
			}).labeled("invitee", labelledAt),
			wantSkip:   repositoryMonitorSkipReasonRequesterNotAuthorized,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name: "a CODEOWNERS team in another organization is ignored",
			github: (&repositoryMonitorRequestersGitHub{
				codeOwners: repositoryMonitorRequestersOwners("* @elsewhere/maintainers\n"),
				teams:      map[string]map[string]string{"elsewhere/maintainers": {"outsider": "active"}},
			}).labeled("outsider", labelledAt),
			wantSkip:   repositoryMonitorSkipReasonRequesterNotAuthorized,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name: "a named team admits its member without CODEOWNERS",
			github: (&repositoryMonitorRequestersGitHub{
				teams: map[string]map[string]string{"orka-agents/reviewers": {"reviewer": "active"}},
			}).labeled("reviewer", labelledAt),
			mutate: func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{"orka-agents/reviewers"}}
			},
			wantTasks:  1,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name: "a named team does not bypass repair label permissions",
			github: (&repositoryMonitorRequestersGitHub{
				prBody: strings.ReplaceAll(repositoryMonitorRequestersTestPR, "orka:review", "orka:fix"),
				teams:  map[string]map[string]string{"orka-agents/reviewers": {"triager": "active"}},
			}).labeledWith("triager", "orka:fix", labelledAt),
			mutate: func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{"orka-agents/reviewers"}}
				m.Spec.Repair.IncludeLabels = []string{"orka:fix"}
			},
			wantSkip:   repositoryMonitorSkipReasonRequesterNotAuthorized,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name:       "a full tenth page without a continuation is complete",
			github:     (&repositoryMonitorRequestersGitHub{fullHistory: true, exactHistory: true, codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", labelledAt),
			wantTasks:  1,
			wantReason: repositoryMonitorRequestersReasonReady,
		},
		{
			name:       "a credential without Contents read permission admits nobody",
			github:     (&repositoryMonitorRequestersGitHub{contentsDeny: true}).labeled("maintainer", labelledAt),
			wantSkip:   repositoryMonitorSkipReasonRequestersUnavailable,
			wantReason: repositoryMonitorRequestersReasonPermission,
		},
		{
			name:       "a base branch without CODEOWNERS admits nobody",
			github:     (&repositoryMonitorRequestersGitHub{codeOwners: map[string]string{"head7:CODEOWNERS": "* @maintainer\n"}}).labeled("maintainer", labelledAt),
			wantSkip:   repositoryMonitorSkipReasonRequestersUnavailable,
			wantReason: repositoryMonitorRequestersReasonCodeOwners,
		},
		{
			name: "a team the credential cannot see admits nobody",
			github: (&repositoryMonitorRequestersGitHub{
				teams:       map[string]map[string]string{"orka-agents/reviewers": {"reviewer": "active"}},
				hiddenTeams: map[string]bool{"orka-agents/reviewers": true},
			}).labeled("reviewer", labelledAt),
			mutate: func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{Teams: []string{"orka-agents/reviewers"}}
			},
			wantSkip:   repositoryMonitorSkipReasonRequestersUnavailable,
			wantReason: repositoryMonitorRequestersReasonTeam,
		},
		{
			name:       "label history longer than Orka reads admits nobody",
			github:     &repositoryMonitorRequestersGitHub{fullHistory: true, codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")},
			wantSkip:   repositoryMonitorSkipReasonRequestersUnavailable,
			wantReason: repositoryMonitorRequestersReasonEvents,
		},
	}
	for _, tt := range tests {
		for _, path := range []struct {
			name string
			run  func(string) *store.MonitorRun
		}{{"poll", repositoryMonitorRequestersPollRun}, {"webhook", repositoryMonitorRequestersWebhookRun}} {
			t.Run(tt.name+"/"+path.name, func(t *testing.T) {
				h := newRepositoryMonitorRequestersHarness(t, "requesters", tt.github, tt.mutate)
				if created := h.run(path.run("first")); created != tt.wantTasks {
					t.Fatalf("review tasks created = %d, want %d", created, tt.wantTasks)
				}
				if got := h.item().SkipReason; got != tt.wantSkip {
					t.Fatalf("skip reason = %q, want %q", got, tt.wantSkip)
				}
				condition := h.condition()
				if path.name == "webhook" && tt.wantReason == repositoryMonitorRequestersReasonReady {
					if condition != nil {
						t.Fatalf("%s condition = %+v, want a targeted run without problems to leave it unset", repositoryMonitorReviewRequestersConditionType, condition)
					}
				} else if condition == nil || condition.Reason != tt.wantReason {
					t.Fatalf("%s condition = %+v, want reason %s", repositoryMonitorReviewRequestersConditionType, condition, tt.wantReason)
				}
				for _, ref := range tt.github.contentsRefs {
					if ref != "main" {
						t.Fatalf("CODEOWNERS read at ref %q, want only the base branch", ref)
					}
				}
				if tt.wantSkip == "" {
					return
				}
				if created := h.run(path.run("second")); created != 0 {
					t.Fatalf("second run created %d review tasks, want 0", created)
				}
				if got := h.skipEvents(); got != 1 {
					t.Fatalf("item_skipped events = %d, want 1 across two runs", got)
				}
			})
		}
	}
}

func TestRepositoryMonitorReviewRequestersUnsetKeepsLabelOnlySelection(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{}).labeled("anyone", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "requesters-unset", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.Requesters = nil
	})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
		t.Fatalf("review tasks created = %d, want 1", created)
	}
	if github.gateRequests != 0 {
		t.Fatalf("requester lookups = %d, want none without spec.review.requesters", github.gateRequests)
	}
	if condition := h.condition(); condition != nil {
		t.Fatalf("condition = %+v, want none without spec.review.requesters", condition)
	}
}

func TestRepositoryMonitorReviewRequestersRelabelReviewsTheHeadOnce(t *testing.T) {
	reviewedAt := time.Now().Add(-time.Hour)
	for _, trigger := range []string{repositoryMonitorReviewTriggerOpen, "push"} {
		for _, path := range []struct {
			name string
			run  func(string) *store.MonitorRun
		}{{"poll", repositoryMonitorRequestersPollRun}, {"webhook", repositoryMonitorRequestersWebhookRun}} {
			t.Run(trigger+"/"+path.name, func(t *testing.T) {
				github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).
					labeled("maintainer", reviewedAt.Add(-time.Hour)).
					unlabeled("maintainer", reviewedAt.Add(30*time.Minute)).
					labeled("maintainer", reviewedAt.Add(31*time.Minute))
				h := newRepositoryMonitorRequestersHarness(t, "relabel", github, func(m *corev1alpha1.RepositoryMonitor) {
					m.Spec.Review.Trigger = trigger
				})
				h.seedReviewedHead(reviewedAt)
				if created := h.run(path.run("relabel-1")); created != 1 {
					t.Fatalf("review tasks after re-label = %d, want 1", created)
				}
				events, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventReviewRequestAccepted, Limit: 5})
				if err != nil || len(events) != 1 || events[0].Actor != "maintainer" {
					t.Fatalf("accepted review request events = %+v err=%v, want one by maintainer", events, err)
				}
				item := h.item()
				item.LastVerdict, item.LastReviewID = repositoryMonitorReviewVerdictPassed, "missing-task"
				if err := h.store.UpsertMonitorItem(h.ctx, item); err != nil {
					t.Fatal(err)
				}
				if created := h.run(path.run("relabel-2")); created != 0 {
					t.Fatalf("review tasks on the next run = %d, want 0: one label is one request", created)
				}
			})
		}
	}
}

func TestRepositoryMonitorReviewRequestersIgnoreLabelsOlderThanTheLastReview(t *testing.T) {
	reviewedAt := time.Now().Add(-time.Hour)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", reviewedAt.Add(-time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "rollout", github, nil)
	h.seedReviewedHead(reviewedAt)
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
		t.Fatalf("review tasks = %d, want 0 for a label that predates the last review", created)
	}
	if got := h.item().SkipReason; got != repositoryMonitorSkipReasonReviewed {
		t.Fatalf("skip reason = %q, want %q", got, repositoryMonitorSkipReasonReviewed)
	}
}

func TestRepositoryMonitorReviewRequestersGateRepairLabels(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name          string
		codeOwners    string
		wantPermitted bool
	}{
		{name: "a writer outside CODEOWNERS cannot start a reviewing repair", codeOwners: "* @someone-else\n"},
		{name: "a writer in CODEOWNERS can start a reviewing repair", codeOwners: "* @maintainer\n", wantPermitted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			github := &repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners(tt.codeOwners), collaborators: map[string]string{"maintainer": "write", "reader": "read"}}
			github.labeledWith("maintainer", "orka:fix", labelledAt)
			github.labeledWith("reader", "orka:fix-second", labelledAt.Add(time.Minute))
			h := newRepositoryMonitorRequestersHarness(t, "repair-requesters", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Repair.IncludeLabels = []string{"orka:fix", "orka:fix-second"}
			})
			pr := repositoryMonitorPullRequest{Number: 7, State: "open", BaseBranch: "main", HeadSHA: "head7", Labels: []string{"orka:fix", "orka:fix-second"}}
			permitted, _, err := h.reconciler.repositoryMonitorRepairLabelActorPermitted(h.ctx, h.monitor, "orka-agents", "orka", pr, h.monitor.Spec.Repair.IncludeLabels, true)
			if err != nil {
				t.Fatal(err)
			}
			if permitted != tt.wantPermitted {
				t.Fatalf("permitted = %t, want %t", permitted, tt.wantPermitted)
			}
			ciOnly, _, err := h.reconciler.repositoryMonitorRepairLabelActorPermitted(h.ctx, h.monitor, "orka-agents", "orka", pr, h.monitor.Spec.Repair.IncludeLabels, false)
			if err != nil || !ciOnly {
				t.Fatalf("permitted without review = %t err=%v, want the permission check alone", ciOnly, err)
			}
			refusal, actor, err := h.reconciler.repositoryMonitorLabelledRepairRefusal(h.ctx, h.monitor, "orka-agents", "orka", pr, true, true)
			if err != nil {
				t.Fatal(err)
			}
			if wantRefusal := !tt.wantPermitted; (refusal == repositoryMonitorRepairSkipLabelActorNotPermitted) != wantRefusal {
				t.Fatalf("labelled full repair refusal = %q, want refused = %t", refusal, wantRefusal)
			}
			if !tt.wantPermitted {
				metadata := repositoryMonitorRepairRefusalMetadata(refusal, actor, nil)
				if actor.permission != "write" || repositoryMonitorEventPolicy(h.monitor, repositoryMonitorPullRequestKind, metadata) != "spec.review.requesters" {
					t.Fatalf("refusal = %#v, want the writer's role and the requester policy", metadata)
				}
			}
		})
	}
}

func TestParseRepositoryMonitorCodeOwners(t *testing.T) {
	owners := parseRepositoryMonitorCodeOwners("# comment\n*   @Alice @org/Team-A owner@example.com\n/docs/ @bob # trailing\n/bad @org/\n/none\n")
	for _, login := range []string{"alice", "bob"} {
		if _, ok := owners.users[login]; !ok {
			t.Fatalf("users = %v, want %s", owners.users, login)
		}
	}
	if len(owners.users) != 2 || len(owners.teams) != 1 || owners.teams[0].key() != "org/team-a" {
		t.Fatalf("owners = %+v, want two users and team org/team-a", owners)
	}
}

func TestParseRepositoryMonitorCodeOwnersSyntax(t *testing.T) {
	for _, tt := range []struct {
		name      string
		content   string
		wantUsers []string
		wantTeams []string
	}{
		{name: "full-line and inline comments", content: "# @alice\n  # @bob\n* @carol # @dave\n*#@erin @frank\n", wantUsers: []string{"carol"}},
		{name: "an escaped space stays in the pattern", content: "/docs/\\ @alice @maintainer\n", wantUsers: []string{"maintainer"}},
		{name: "an escaped hash still starts a comment", content: "/a\\#b @carol\n/x\\#\\ @alice @dave\n* @erin\n", wantUsers: []string{"erin"}},
		{name: "tabs separate fields and indentation is ignored", content: "*\t@alice\n  /docs/ @bob\n", wantUsers: []string{"alice", "bob"}},
		{name: "an escaped backslash ends with the pattern", content: "/x\\\\ @dave\n", wantUsers: []string{"dave"}},
		{name: "a pattern without owners admits nobody", content: "/docs/\n*\n/a\\ @alice\n"},
		{name: "email owners are not logins", content: "* alice@example.com @bob\n", wantUsers: []string{"bob"}},
		{name: "another organization's team is kept for the org check", content: "* @other-org/maintainers\n", wantTeams: []string{"other-org/maintainers"}},
		{name: "logins and team slugs are matched case-insensitively", content: "* @Alice @Org/Team-A @org/team-a\n", wantUsers: []string{"alice"}, wantTeams: []string{"org/team-a"}},
		{name: "blank lines and CRLF line endings", content: "\r\n\n* @alice\r\n\r\n/docs/ @bob\r\n", wantUsers: []string{"alice", "bob"}},
		{name: "a carriage return inside a line does not separate fields", content: "/x\r@mallory\n/y @carol\r\n", wantUsers: []string{"carol"}},
		{name: "enterprise managed user logins", content: "* @Alice_Acme @bob\n", wantUsers: []string{"alice_acme", "bob"}},
		{name: "underscores stay invalid in organization names", content: "* @my_org/team @bob\n* @carol\n", wantUsers: []string{"carol"}},
		{name: "a malformed owner skips its whole line", content: "* @alice @bad!name\n* @carol carol\n* @org/ @dave\n* @a/b/c @erin\n* @frank\n", wantUsers: []string{"frank"}},
		{name: "escapes in an owner make it malformed", content: "* @al\\ice @bob\n* @carol\n", wantUsers: []string{"carol"}},
		{name: "a lone at sign is malformed", content: "* @ @alice\n", wantUsers: nil},
		{name: "negated and bracketed patterns are invalid", content: "!/docs/ @alice\n/[ab]/ @bob\n* @carol\n", wantUsers: []string{"carol"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			owners := parseRepositoryMonitorCodeOwners(tt.content)
			gotUsers := slices.Sorted(maps.Keys(owners.users))
			if (len(gotUsers) != 0 || len(tt.wantUsers) != 0) && !slices.Equal(gotUsers, tt.wantUsers) {
				t.Fatalf("users = %v, want %v", gotUsers, tt.wantUsers)
			}
			var gotTeams []string
			for _, team := range owners.teams {
				gotTeams = append(gotTeams, team.key())
			}
			if !slices.Equal(gotTeams, tt.wantTeams) {
				t.Fatalf("teams = %v, want %v", gotTeams, tt.wantTeams)
			}
		})
	}
}

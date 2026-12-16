package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const cycleRepo = "orka-agents/orka-eval-fixtures"
const cycleAPI = "/repos/" + cycleRepo

var cycleSHA = regexp.MustCompile("^[a-f0-9]{40}$")

type cycleRevision struct {
	Base, Head, Title, Body string
	CompactEvidence         bool
	previous                string
	Files, Delta            []repositoryMonitorPullRequestFileResponse
}

func (r cycleRevision) validate(t *testing.T, previous *cycleRevision) {
	t.Helper()
	if !cycleSHA.MatchString(r.Base) || !cycleSHA.MatchString(r.Head) || r.Base == r.Head || len(r.Files) == 0 || len(r.Files) >= repositoryMonitorGitHubCompareMaxFiles {
		t.Fatal("invalid synthetic revision")
	}
	if previous != nil && (r.Base != previous.Base || r.Head == previous.Head || len(r.Delta) == 0 || len(r.Delta) >= repositoryMonitorGitHubCompareMaxFiles) {
		t.Fatal("invalid synthetic delivery")
	}
}

type cycleForge struct {
	mu         sync.RWMutex
	rev        cycleRevision
	unexpected bool
}

func (g *cycleForge) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := req.URL.Path
	p := cycleAPI + "/pulls/31"
	r := g.rev
	var reply any
	switch {
	case path == "/graphql" && req.Method == http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		if err != nil || !strings.Contains(string(body), "reviewThreads") || strings.Contains(string(body), "mutation") {
			g.unexpected = true
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
		return
	case req.Method != http.MethodGet:
		g.unexpected = true
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	case path == p || path == cycleAPI+"/pulls":
		repo := map[string]any{"full_name": cycleRepo, "clone_url": "https://github.com/" + cycleRepo + ".git", "html_url": "https://github.com/" + cycleRepo}
		reply = map[string]any{
			"number": 31, "title": r.Title, "body": r.Body, "state": "open", "draft": false,
			"mergeable": true, "mergeable_state": "clean", "changed_files": len(r.Files),
			"user": map[string]any{"login": "contributor"}, "labels": []any{},
			"head": map[string]any{"ref": "feature", "sha": r.Head, "repo": repo},
			"base": map[string]any{"ref": "main", "sha": r.Base, "repo": repo},
		}
		if path != p {
			reply = []any{reply}
		}
	case path == p+"/files":
		reply = r.Files
	case path == cycleAPI+"/compare/"+r.Base+"..."+r.Head:
		reply = map[string]any{"status": "ahead", "files": r.Files}
	case r.previous != "" && path == cycleAPI+"/compare/"+r.previous+"..."+r.Head:
		reply = map[string]any{"status": "ahead", "files": r.Delta, "ahead_by": 1, "behind_by": 0, "total_commits": 1}
	case strings.HasSuffix(path, "/check-runs"):
		reply = map[string]any{"total_count": 0, "check_runs": []any{}}
	case strings.HasSuffix(path, "/status"):
		reply = map[string]any{"state": "success", "total_count": 0, "statuses": []any{}}
	case strings.HasSuffix(path, "/actions/runs"):
		reply = map[string]any{"total_count": 0, "workflow_runs": []any{}}
	case strings.HasSuffix(path, "/reviews") || strings.HasSuffix(path, "/comments"):
		reply = []any{}
	default:
		g.unexpected = true
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func cycleCompactRepairEvidence(t *testing.T, prompt string, record *store.ReviewRecord) string {
	t.Helper()
	const limit = repositoryMonitorValidationEvidenceLimit
	before, input, ok := strings.Cut(prompt, repositoryMonitorRepairPromptInputMarker)
	var payload map[string]any
	if !ok || json.Unmarshal([]byte(input), &payload) != nil {
		t.Fatal("invalid repair input")
	}
	evidence, ok := payload["reviewEvidence"].(string)
	if !ok || utf8.RuneCountInString(evidence) <= limit {
		return prompt
	}
	findings, err := repositoryMonitorReviewFindingsFromRecord(record)
	if err != nil {
		t.Fatal("invalid review ledger")
	}
	open := repositoryMonitorOpenFindings(findings)
	encoded, err := repositoryMonitorReviewFindingsJSON(open)
	raw := record.Summary + "\n" + encoded
	if err != nil || sanitizeRepositoryMonitorReviewText(raw, limit) != evidence {
		t.Fatal("repair evidence does not match the accepted review")
	}
	clean := sanitizeRepositoryMonitorReviewText(raw, len(raw))
	start := strings.LastIndexByte(clean, '\n') + 1
	var rows []repositoryMonitorReviewFinding
	if json.Unmarshal([]byte(clean[start:]), &rows) != nil || len(rows) != len(open) {
		t.Fatal("cannot project the sanitized ledger")
	}
	for i := range rows {
		rows[i].FirstHead, rows[i].FirstReview, rows[i].Status = "", "", ""
		rows[i].Body = boundedString(rows[i].Body, 240)
	}
	compact, err := repositoryMonitorReviewFindingsJSON(rows)
	projected := clean[:start] + compact
	if err != nil || utf8.RuneCountInString(projected) > limit {
		t.Fatal("projected evidence exceeds the budget")
	}
	payload["reviewEvidence"] = projected
	payload["reviewEvidenceTruncated"] = true
	payload["openFindingsOmitted"] = 0
	out, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal("cannot encode repair input")
	}
	return before + repositoryMonitorRepairPromptInputMarker + string(out) + "\n"
}

func TestReviewCycle(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("cycle setup or reconciliation failed (%T)", err)
		}
	}
	input := json.NewDecoder(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	forge := &cycleForge{}
	var rev cycleRevision
	check(input.Decode(&rev))
	rev.validate(t, nil)
	compactEvidence := rev.CompactEvidence
	forge.rev = rev
	server := httptest.NewServer(forge)
	defer server.Close()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	check(corev1alpha1.AddToScheme(scheme))
	check(corev1.AddToScheme(scheme))
	monitor, secret := repositoryMonitorInventoryTestObjects("cycle")
	monitor.Spec.RepoURL = "https://github.com/" + cycleRepo
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	monitor.Spec.Repair.Enabled = true
	configureRepositoryMonitorTestWriteCredentials(monitor)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	rec := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
	key := types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}
	reconcile := func() {
		t.Helper()
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		check(err)
		forge.mu.RLock()
		defer forge.mu.RUnlock()
		if forge.unexpected {
			t.Fatal("unexpected synthetic forge request")
		}
	}
	run := 0
	inventory := func() {
		t.Helper()
		run++
		check(db.CreateMonitorRun(ctx, &store.MonitorRun{
			ID: fmt.Sprintf("cycle-%d", run), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Trigger: "workflow", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 31, TargetSHA: rev.Head,
			Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute),
		}))
	}
	item := func() *store.MonitorItem {
		t.Helper()
		v, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "31")
		check(err)
		return v
	}
	seen := map[string]bool{}
	inventory()
	for step := 0; step < 6; step++ {
		var task *corev1alpha1.Task
		for pass := 0; pass < 6 && task == nil; pass++ {
			reconcile()

			var tasks corev1alpha1.TaskList
			check(cl.List(ctx, &tasks))
			for idx := range tasks.Items {
				q := &tasks.Items[idx]
				if !seen[q.Name] && !q.Status.Phase.IsTerminal() {
					if task != nil {
						t.Fatal("concurrent review or repair")
					}
					task = q.DeepCopy()
				}
			}
		}
		it := item()
		if task == nil {
			check(output.Encode(map[string]any{
				"stage":   "settled",
				"head":    it.LastReviewedHeadSHA,
				"verdict": it.LastVerdict,
				"repair":  it.RepairState,
				"skip":    it.SkipReason,
			}))
			return
		}
		seen[task.Name] = true
		if task.Spec.AgentRef == nil || task.Spec.Workspace == nil {
			t.Fatal("missing agent or workspace")
		}
		stage := task.Spec.AgentRef.Name
		prompt := task.Spec.Prompt
		if stage == "repairer" && (task.Spec.Workspace.ExpectedRemoteSHA != rev.Head || task.Spec.Workspace.PushBranch != "feature") {
			t.Fatal("repair binding mismatch")
		}
		switch stage {
		case "reviewer":
			review, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
			if !ok || review.HeadSHA != rev.Head || review.BaseSHA != rev.Base || repositoryMonitorReviewContextGap(task.Spec.Prompt) != "" {
				t.Fatal("incomplete or stale review context")
			}
			if rev.previous != "" {
				plan, ok := repositoryMonitorReviewPromptPlan(task.Spec.Prompt)
				if !ok || plan.Mode != repositoryMonitorReviewModeIncremental || !strings.Contains(task.Spec.Prompt, repositoryMonitorReviewPreviousFindingsInstruction) {
					t.Fatal("expected incremental follow-up")
				}
			}
		case "repairer":
			if !strings.Contains(task.Spec.Prompt, rev.Head) {
				t.Fatal("unbound repair prompt")
			}
			if compactEvidence {
				record, err := db.GetReviewRecord(ctx, monitor.Namespace, it.LastReviewID)
				check(err)
				if record == nil || record.MonitorNamespace != monitor.Namespace || record.MonitorName != monitor.Name ||
					record.Kind != repositoryMonitorPullRequestKind || record.Number != it.Number || record.HeadSHA != rev.Head {
					t.Fatal("repair projection has no matching review")
				}
				prompt = cycleCompactRepairEvidence(t, prompt, record)
			}
		default:
			t.Fatal("unexpected agent")
		}
		check(output.Encode(map[string]any{
			"stage":   stage,
			"task":    task.Name,
			"prompt":  prompt,
			"head":    rev.Head,
			"verdict": it.LastVerdict,
			"repair":  it.RepairState,
		}))
		var reply struct {
			Answer   string
			Revision *cycleRevision
			Stop     bool
			Failed   bool
		}
		check(input.Decode(&reply))
		if reply.Stop {
			return
		}
		if reply.Failed {
			task.Status.Phase = corev1alpha1.TaskPhaseFailed
			check(cl.Status().Update(ctx, task))
		} else if stage == "reviewer" {
			env, err := json.Marshal(map[string]any{"version": 1, "summary": reply.Answer})
			check(err)
			check(db.SaveResult(ctx, task.Namespace, task.Name, env))
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
			check(cl.Status().Update(ctx, task))
		} else if stage == "repairer" && reply.Revision != nil {
			reply.Revision.validate(t, &rev)
			prev := rev.Head
			rev = *reply.Revision
			rev.previous = prev
			forge.mu.Lock()
			forge.rev = rev
			forge.mu.Unlock()
			markRepositoryMonitorTestTaskDelivered(t, ctx, cl, task.Name, "feature", rev.Head)
		} else {
			t.Fatal("invalid cycle transition")
		}
		reconcile()

		it = item()
		status := map[string]any{
			"stage": "ingested", "task": task.Name, "head": it.HeadSHA, "reviewed": it.LastReviewedHeadSHA,
			"verdict": it.LastVerdict, "repair": it.RepairState, "skip": it.SkipReason,
		}
		if stage == "reviewer" && it.LastReviewID != "" {
			record, err := db.GetReviewRecord(ctx, monitor.Namespace, it.LastReviewID)
			check(err)
			if record == nil {
				t.Fatal("missing review record")
			}
			status["repairable"] = record.Repairable
			status["recordHead"] = record.HeadSHA
			fs, err := repositoryMonitorReviewFindingsFromRecord(record)
			check(err)
			status["open"] = len(repositoryMonitorOpenFindings(fs))
			blocking := 0
			var ids []string
			for _, f := range fs {
				if repositoryMonitorFindingBlocks(monitor.Spec, f) {
					blocking++
					ids = append(ids, f.ID)
				}
			}
			status["blocking"] = blocking
			status["blockingIDs"] = ids
			status["findings"] = len(fs)
		}
		check(output.Encode(status))
		if reply.Failed || (stage == "reviewer" && it.LastVerdict != repositoryMonitorReviewVerdictNeedsChanges) {
			return
		}
		inventory()
	}
	t.Fatal("cycle step limit")
}

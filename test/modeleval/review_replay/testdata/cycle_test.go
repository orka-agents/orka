package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const cycleRepo = "orka-agents/orka-eval-fixtures"
const cycleAPI = "/repos/" + cycleRepo

var cycleSHA = regexp.MustCompile("^[a-f0-9]{40}$")

type cycleRevision struct {
	Base, Head, Title, Body string
	CompactEvidence         bool
	Audit                   string
	previous                string
	commits                 int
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
	mu           sync.RWMutex
	rev          cycleRevision
	branchHead   string
	behind       map[string]int
	refReads     int
	check        string
	unexpected   bool
	omit         bool
	omittedReads int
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
	case path == cycleAPI+"/git/ref/heads/feature" && g.branchHead != "":
		g.refReads++
		reply = map[string]any{"ref": "refs/heads/feature", "object": map[string]string{"type": "commit", "sha": g.branchHead}}
	case path == cycleAPI+"/pulls" && g.omit:
		reply = []any{}
	case path == p || path == cycleAPI+"/pulls":
		if g.omit {
			g.omittedReads++
		}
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
		reply = map[string]any{"status": "ahead", "files": r.Files, "merge_base_commit": map[string]string{"sha": r.Base}}
	case r.previous != "" && path == cycleAPI+"/compare/"+r.previous+"..."+r.Head:
		commits := max(1, r.commits)
		reply = map[string]any{"status": "ahead", "files": r.Delta, "ahead_by": commits, "behind_by": 0, "total_commits": commits}
	case g.behind[path] > 0:
		reply = map[string]any{"status": "behind", "files": []any{}, "ahead_by": 0, "behind_by": g.behind[path], "total_commits": 0}
	case strings.HasSuffix(path, "/check-runs"):
		checks := []any{}
		if g.check != "" {
			checks = append(checks, map[string]string{"name": "tests", "status": "completed", "conclusion": g.check})
		}
		reply = map[string]any{"total_count": len(checks), "check_runs": checks}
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

func cycleFindingTable(summary, ledger string) (string, bool) {
	var rows []map[string]json.RawMessage
	if json.Unmarshal([]byte(ledger), &rows) != nil || len(rows) == 0 {
		return "", false
	}
	ids := make(map[string]bool)
	for _, row := range rows {
		var id string
		if json.Unmarshal(row["id"], &id) != nil || id == "" || ids[id] {
			return "", false
		}
		ids[id] = true
	}
	common := make(map[string]json.RawMessage)
	var columns []string
	for field, first := range rows[0] {
		same := true
		for _, row := range rows[1:] {
			value, ok := row[field]
			if !ok || len(row) != len(rows[0]) {
				return "", false
			}
			same = same && string(value) == string(first)
		}
		if same {
			common[field] = first
		} else {
			columns = append(columns, field)
		}
	}
	if len(columns) == 0 {
		return "", false
	}
	slices.Sort(columns)
	header, err := json.Marshal(map[string]any{"summary": summary, "common": common})
	if err != nil {
		return "", false
	}
	var table strings.Builder
	table.Write(header)
	table.WriteByte('\n')
	table.WriteString(strings.Join(columns, "\t"))
	for _, row := range rows {
		table.WriteByte('\n')
		for i, field := range columns {
			if i != 0 {
				table.WriteByte('\t')
			}
			value := row[field]
			if value[0] == '"' {
				value = value[1 : len(value)-1]
			}
			table.Write(value)
		}
	}
	return table.String(), true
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
	if redactRepositoryMonitorReviewText(strings.TrimSpace(raw)) != strings.TrimSpace(raw) {
		return prompt
	}
	clean := sanitizeRepositoryMonitorReviewText(raw, len(raw))
	start := strings.LastIndexByte(clean, '\n')
	if clean == evidence || start < 0 {
		return prompt
	}
	projected, ok := cycleFindingTable(clean[:start], clean[start+1:])
	if !ok || utf8.RuneCountInString(projected) > limit {
		return prompt
	}
	payload["reviewEvidence"] = projected
	payload["reviewEvidenceFormat"] = "JSON summary and shared fields, then tab-separated findings with JSON escapes"
	out, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal("cannot encode repair input")
	}
	return before + repositoryMonitorRepairPromptInputMarker + string(out) + "\n"
}

var cycleWriteFailure = errors.New("injected cycle write failure")

type cycleLaunch struct {
	Agent string `json:"agent"`
	Task  string `json:"task"`
	Head  string `json:"head"`
	uid   string
}

type cycleAudit struct {
	store.RepositoryMonitorStore
	store.UsageStore
	repairWrites int
	mode         string
	initialHead  string
	fired        bool
	launches     []cycleLaunch
	deliveries   []string
}

func (a *cycleAudit) interrupt(stage, write string) bool {
	if a.fired || a.mode != stage+"_"+write {
		return false
	}
	a.fired = true
	return true
}

func (a *cycleAudit) UpdateGitHubMutationRecord(ctx context.Context, record *store.GitHubMutationRecord) error {
	if record.Operation == pushBranchAction && record.RequestDigest != "" && a.interrupt("repair", "identity") {
		return cycleWriteFailure
	}
	return a.RepositoryMonitorStore.UpdateGitHubMutationRecord(ctx, record)
}

func (a *cycleAudit) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	if event.EventType == "repair_task_created" && a.interrupt("repair", "receipt") {
		return cycleWriteFailure
	}
	if event.EventType == repositoryMonitorReviewCreatedEvent {
		stage := "review"
		if event.ItemSHA != a.initialHead {
			stage = "re_review"
		}
		if a.interrupt(stage, "receipt") {
			return cycleWriteFailure
		}
	}
	return a.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

func (a *cycleAudit) RegisterUsageTask(ctx context.Context, task store.UsageTask) error {
	stage := task.Role
	if stage == "review" && len(a.deliveries) != 0 {
		stage = "re_review"
	}
	if a.interrupt(stage, "usage") {
		return cycleWriteFailure
	}
	if err := a.UsageStore.RegisterUsageTask(ctx, task); err != nil {
		return err
	}
	if stage == "repair" {
		a.repairWrites++
	}
	if a.interrupt(stage, "usage_ack") {
		return cycleWriteFailure
	}
	return nil
}

func (a *cycleAudit) checkUsage(t *testing.T, monitor *corev1alpha1.RepositoryMonitor) int {
	t.Helper()
	end := time.Now().UTC().Add(time.Minute)
	data, err := a.LoadUsage(t.Context(), store.UsageFilter{
		Namespaces: []string{monitor.Namespace}, From: end.Add(-time.Hour), Until: end, AsOf: end,
	})
	id := store.UsageWorkID(monitor.Namespace, string(monitor.UID), cycleRepo, repositoryMonitorPullRequestKind, 31)
	if err != nil || len(data.Works) != 1 || data.Works[0].ID != id || len(data.Tasks) != len(a.launches) {
		t.Fatalf("usage records differ from accepted Tasks (work items %d, rows %d, launches %d, error %T)", len(data.Works), len(data.Tasks), len(a.launches), err)
	}
	work := data.Works[0]
	if work.MonitorUID != string(monitor.UID) || work.MonitorName != monitor.Name || work.Number != 31 ||
		work.Repository != cycleRepo || work.Kind != repositoryMonitorPullRequestKind || work.NamespaceUID == "" {
		t.Fatal("usage work does not identify the expected monitor and PR")
	}
	byUID := make(map[string]store.UsageTask)
	for _, task := range data.Tasks {
		byUID[task.TaskUID] = task
	}
	for i, launch := range a.launches {
		uid := launch.uid
		task, ok := byUID[uid]
		role := "review"
		if launch.Agent == "repairer" {
			role = "repair"
		}
		if !ok || uid == "" || task.TaskName != launch.Task || task.Namespace != monitor.Namespace ||
			task.NamespaceUID != work.NamespaceUID || task.PRNumber != 31 || task.WorkID != id || task.Role != role || task.Repository != cycleRepo {
			t.Fatalf("launch %d does not match its usage attribution (present %t missingWork %t missingRole %t)", i+1, ok, task.WorkID == "", task.Role == "")
		}
		delete(byUID, uid)
	}
	if (a.mode == "steady" || a.mode == "overlap" || a.mode == "late_receipt") && a.repairWrites != len(a.deliveries) {
		t.Fatalf("got %d repair usage writes for %d launches", a.repairWrites, len(a.deliveries))
	}
	return len(data.Tasks)
}

func (a *cycleAudit) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if !a.fired {
		if len(a.launches) == 0 {
			return a.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
		}
		last := a.launches[len(a.launches)-1]
		queued := item.LastVerdict == repositoryMonitorRunPhaseQueued && item.LastReviewID == last.Task && last.Agent == "reviewer"
		switch {
		case a.mode == "ack" && queued && item.HeadSHA == a.initialHead:
			if err := a.RepositoryMonitorStore.UpsertMonitorItem(ctx, item); err != nil {
				return err
			}
			a.fired = true
			return cycleWriteFailure
		case a.mode == "review" && queued && item.HeadSHA == a.initialHead,
			a.mode == "re_review" && queued && item.HeadSHA != a.initialHead,
			a.mode == "repair" && item.RepairState == repositoryMonitorRepairPhaseQueued && last.Agent == "repairer",
			a.mode == "result" && item.LastReviewedHeadSHA == a.initialHead && item.LastReviewID != "",
			a.mode == "delivered" && item.RepairState == repositoryMonitorRepairPhaseSucceeded && len(a.deliveries) > 0:
			a.fired = true
			return cycleWriteFailure
		}
	}
	return a.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func (a *cycleAudit) UpdateRepairJob(ctx context.Context, job *store.RepairJob) error {
	if !a.fired && a.mode == "push" && job.Phase == repositoryMonitorRepairPhaseSucceeded && job.PushedSHA != "" {
		a.fired = true
		return cycleWriteFailure
	}
	return a.RepositoryMonitorStore.UpdateRepairJob(ctx, job)
}

func (a *cycleAudit) create(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	task, ok := obj.(*corev1alpha1.Task)
	if !ok {
		return cl.Create(ctx, obj, opts...)
	}
	if task.Spec.AgentRef == nil || task.Spec.Workspace == nil {
		return errors.New("unbound cycle task")
	}
	task.UID = types.UID(fmt.Sprintf("cycle-task-%d", len(a.launches)+1))
	task.CreationTimestamp = metav1.Now()
	if err := cl.Create(ctx, task, opts...); err != nil {
		return err
	}
	a.launches = append(a.launches, cycleLaunch{
		Agent: task.Spec.AgentRef.Name, Task: task.Name, Head: task.Spec.Workspace.Ref, uid: string(task.UID),
	})
	return nil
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
	initial := rev
	compactEvidence := rev.CompactEvidence
	forge.rev = rev
	if rev.Audit == "ci_command" {
		forge.check = "success"
	}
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
	if rev.Audit == "ci_command" {
		monitor.Spec.Review.RequireGreenCI = true
	}
	configureRepositoryMonitorTestWriteCredentials(monitor)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	audit := &cycleAudit{RepositoryMonitorStore: db, UsageStore: db, mode: rev.Audit, initialHead: rev.Head, deliveries: []string{}}
	var state store.RepositoryMonitorStore = db
	if audit.mode != "" {
		state = audit
		cl = interceptor.NewClient(cl, interceptor.Funcs{Create: audit.create})
	}
	newController := func() *RepositoryMonitorReconciler {
		return &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: state, ResultStore: db, GitHubAPIBaseURL: server.URL}
	}
	rec := newController()
	key := types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}
	run := 0
	queue := func(trigger string, number int64, head string) {
		t.Helper()
		run++
		check(db.CreateMonitorRun(ctx, &store.MonitorRun{
			ID: fmt.Sprintf("cycle-%d", run), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Trigger: trigger, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: head,
			Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute),
		}))
	}
	inventory := func() {
		queue("workflow", 31, rev.Head)
	}
	reconcile := func() {
		t.Helper()
		before := audit.fired
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if !before && audit.fired {
			if err != nil && !errors.Is(err, cycleWriteFailure) {
				check(err)
			}
			rec = newController()
			if audit.mode != "result" && audit.mode != "push" {
				inventory()
			}
			_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		}
		check(err)
		forge.mu.RLock()
		defer forge.mu.RUnlock()
		if forge.unexpected {
			t.Fatal("unexpected synthetic forge request")
		}
	}
	item := func() *store.MonitorItem {
		t.Helper()
		v, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "31")
		check(err)
		return v
	}
	checkStaleHead := func(source cycleRevision) {
		t.Helper()
		audit.fired = true
		before := len(audit.launches)
		forge.mu.Lock()
		forge.rev, forge.branchHead = source, rev.Head
		forge.behind = map[string]int{}
		for i, head := range audit.deliveries {
			forge.behind[cycleAPI+"/compare/"+head+"..."+source.Head] = i + 1
		}
		forge.mu.Unlock()
		for _, trigger := range []string{"workflow", "schedule"} {
			rec = newController()
			if trigger == "workflow" {
				queue(trigger, 31, source.Head)
			} else {
				queue(trigger, 0, "")
			}
			reconcile()
			row, err := db.GetMonitorRun(ctx, monitor.Namespace, fmt.Sprintf("cycle-%d", run))
			check(err)
			if row.Phase != repositoryMonitorRunPhaseSucceeded || len(audit.launches) != before || row.SkippedCount != 1 {
				t.Fatal("stale pull request after repair was not deferred")
			}
		}
		forge.mu.Lock()
		forge.rev, forge.branchHead, forge.behind = rev, "", nil
		reads := forge.refReads
		forge.mu.Unlock()
		if reads != 2 {
			t.Fatal("expected one branch check per stale poll")
		}
	}
	finish := func() {
		t.Helper()
		if audit.mode == "" {
			return
		}
		const polls = 3
		original := item()
		if audit.mode == "earlier_pass" && len(audit.deliveries) == 2 {
			checkStaleHead(initial)
		}
		before := len(audit.launches)
		fired := audit.fired
		for range polls {
			inventory()
			reconcile()
			row, err := db.GetMonitorRun(ctx, monitor.Namespace, fmt.Sprintf("cycle-%d", run))
			check(err)
			if row.Phase != repositoryMonitorRunPhaseSucceeded || row.CreatedTaskCount != 0 {
				t.Fatal("post-completion inventory did not settle")
			}
		}
		last := item()
		jobs, next, err := db.ListRepairJobs(ctx, store.RepairJobFilter{
			Namespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: 31, Limit: 10,
		})
		check(err)
		if next != "" || len(jobs) != len(audit.deliveries) {
			t.Fatal("unexpected repair job count")
		}
		repairs := make(map[string]string)
		for _, job := range jobs {
			mutation, err := db.GetGitHubMutationRecord(ctx, monitor.Namespace, repositoryMonitorRepairPushMutationID(job.ID))
			check(err)
			if job.Phase != repositoryMonitorRepairPhaseSucceeded || job.Branch != "feature" || job.CompletedAt == nil ||
				mutation.Status != repositoryMonitorRunPhaseSucceeded || mutation.ExternalID != job.PushedSHA ||
				mutation.TargetSHA != job.HeadSHA || job.PushedSHA == "" || repairs[job.TaskName] != "" {
				t.Fatal("repair delivery does not match the durable job and mutation")
			}
			repairs[job.TaskName] = job.PushedSHA
		}
		check(output.Encode(map[string]any{
			"stage": "audit", "mode": audit.mode, "fired": fired, "launches": audit.launches, "deliveries": audit.deliveries,
			"polls": polls, "late": len(audit.launches) - before, "head": last.LastReviewedHeadSHA, "repairs": repairs,
			"attributed": audit.checkUsage(t, monitor),
			"stable":     last.LastReviewID != "" && last.LastReviewID == original.LastReviewID,
		}))
	}
	var pendingDelivery string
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
						if audit.mode != "" {
							check(output.Encode(map[string]any{"stage": "concurrent_tasks"}))
						}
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
			finish()
			return
		}
		seen[task.Name] = true
		if audit.mode != "" {
			tr := &TaskReconciler{Client: cl, APIReader: cl, ExecutionEventStore: db}
			check(tr.retainUsageTask(ctx, task))
		}
		if task.Spec.AgentRef == nil || task.Spec.Workspace == nil {
			t.Fatal("missing agent or workspace")
		}
		stage := task.Spec.AgentRef.Name
		if audit.mode == "ci_command" && stage == "reviewer" {
			before := len(audit.launches)
			id := fmt.Sprintf("request-%d", before)
			now := time.Now()
			forge.mu.Lock()
			forge.check = "failure"
			forge.mu.Unlock()
			check(db.CreateCommandEvent(ctx, &store.CommandEvent{
				ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, MonitorGeneration: monitor.Generation,
				Repo: cycleRepo, Kind: repositoryMonitorPullRequestKind, Number: 31, HeadSHA: rev.Head,
				Intent: "review", Command: "review", CommentID: id, Source: "issue_comment",
				Status: "accepted", CreatedAt: now, ProcessedAt: &now,
			}))
			check(db.CreateMonitorRun(ctx, &store.MonitorRun{
				ID: "review-" + id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Trigger: repositoryMonitorTriggerLabelCommand, CommandEventID: id, TargetKind: repositoryMonitorPullRequestKind,
				TargetNumber: 31, TargetSHA: rev.Head, Phase: repositoryMonitorRunPhaseQueued, StartedAt: now.Add(-time.Minute),
			}))
			rec = newController()
			reconcile()
			work, err := db.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(id, "review"))
			check(err)
			if work.Status != repositoryMonitorWorkActionStatusBlocked || work.BlockedReason != repositoryMonitorCINotGreen || work.TaskName != "" {
				t.Fatal("the explicit request did not stay blocked by CI")
			}
			held := item()
			if held.CIState != repositoryMonitorCINotGreen || held.LastVerdict != repositoryMonitorRunPhaseQueued || held.LastReviewID != task.Name {
				t.Fatal("blocking a command lost the original review")
			}
			forge.mu.Lock()
			forge.check = "success"
			forge.mu.Unlock()
			rec = newController()
			if rev.Head == initial.Head {
				queue("schedule", 0, "")
			} else {
				inventory()
			}
			reconcile()
			if len(audit.launches) != before || item().LastReviewID != task.Name {
				t.Fatal("green CI replaced the pending review")
			}
			audit.fired = true
		}
		if audit.mode == "omitted" && stage == "reviewer" {
			audit.fired = true
			before := len(audit.launches)
			forge.mu.Lock()
			forge.omit = true
			reads := forge.omittedReads
			forge.mu.Unlock()
			rec = newController()
			queue("schedule", 0, "")
			reconcile()
			forge.mu.Lock()
			forge.omit = false
			checked := forge.omittedReads == reads+1
			forge.mu.Unlock()
			if !checked || item().LastReviewID != task.Name || item().LastVerdict != repositoryMonitorRunPhaseQueued {
				t.Fatal("full inventory lost a verified review")
			}
			rec = newController()
			inventory()
			reconcile()
			if len(audit.launches) != before || item().LastReviewID != task.Name {
				t.Fatal("returning PR started another review")
			}
		}
		if audit.mode == "overlap" {
			audit.fired = true
			before := len(audit.launches)
			for _, trigger := range []string{"workflow", "schedule", "workflow"} {
				rec = newController()
				queue(trigger, 0, "")
				reconcile()
				row, err := db.GetMonitorRun(ctx, monitor.Namespace, fmt.Sprintf("cycle-%d", run))
				check(err)
				if row.Phase != repositoryMonitorRunPhaseSucceeded || len(audit.launches) != before {
					t.Fatal("inventory replaced active work")
				}
			}
		}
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
				delta, ok := repositoryMonitorReviewPromptDelta(task.Spec.Prompt)
				if !ok || delta.BaseSHA != rev.previous || delta.HeadSHA != rev.Head || len(delta.Files) != len(rev.Delta) {
					t.Fatal("follow-up comparison changed")
				}
				for _, file := range rev.Delta {
					if !slices.ContainsFunc(delta.Files, func(got repositoryMonitorReviewContextFile) bool {
						return got.Path == file.Filename && got.Patch == file.Patch
					}) {
						t.Fatal("follow-up patch missing or changed")
					}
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
			Answer       string
			Revision     *cycleRevision
			Contribution *cycleRevision
			Stop         bool
			Failed       bool
		}
		check(input.Decode(&reply))
		source := rev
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
			if audit.mode == "late_receipt" {
				forge.branchHead = rev.Head
				pendingDelivery = task.Name
			}
			forge.mu.Unlock()
			if pendingDelivery == "" {
				markRepositoryMonitorTestTaskDelivered(t, ctx, cl, task.Name, "feature", rev.Head)
				audit.deliveries = append(audit.deliveries, rev.Head)
			}
			if audit.mode == "overlap" || audit.mode == "delivery_poll" {
				queue("workflow", 0, "")
			}
			if audit.mode == "delivery_poll" {
				audit.fired = true
				forge.mu.Lock()
				forge.rev, forge.branchHead = source, rev.Head
				forge.mu.Unlock()
			}
		} else {
			t.Fatal("invalid cycle transition")
		}
		reconcile()

		if stage == "reviewer" && pendingDelivery != "" {
			before := item()
			if before.LastReviewedHeadSHA != rev.Head || before.LastReviewID != repositoryMonitorReviewRecordID(task) {
				t.Fatal("follow-up was not accepted before delivery")
			}
			forge.mu.Lock()
			forge.branchHead = ""
			forge.mu.Unlock()
			markRepositoryMonitorTestTaskDelivered(t, ctx, cl, pendingDelivery, "feature", rev.Head)
			audit.deliveries = append(audit.deliveries, rev.Head)
			pendingDelivery = ""
			audit.fired = true
			rec = newController()
			reconcile()
			after := item()
			if after.LastReviewID != before.LastReviewID || after.LastReviewedHeadSHA != rev.Head ||
				after.LastVerdict != before.LastVerdict || after.RepairState != repositoryMonitorRepairPhaseSucceeded {
				t.Fatal("late delivery invalidated the follow-up")
			}
		}

		if stage == "repairer" && audit.mode == "delivery_poll" {
			forge.mu.Lock()
			forge.rev, forge.branchHead = rev, ""
			reads := forge.refReads
			forge.mu.Unlock()
			row, err := db.GetMonitorRun(ctx, monitor.Namespace, fmt.Sprintf("cycle-%d", run))
			check(err)
			if reads != len(audit.deliveries) || row.Phase != repositoryMonitorRunPhaseSucceeded || row.SkippedCount != 1 {
				t.Fatal("overlapping stale inventory did not check the delivery")
			}
			inventory()
			reconcile()
		}
		if stage == "repairer" && !audit.fired {
			switch audit.mode {
			case "contributor":
				if reply.Contribution == nil {
					t.Fatal("missing contributor push")
				}
				reply.Contribution.validate(t, &rev)
				rev = *reply.Contribution
				rev.previous = source.Head
				rev.commits = 2
				if rev.Head == source.Head {
					t.Fatal("contributor push reused the original commit")
				}
				checkStaleHead(source)
			case "lag":
				checkStaleHead(source)
			case "earlier_push":
				if len(audit.deliveries) == 2 {
					checkStaleHead(initial)
				}
			}
		}

		it = item()
		status := map[string]any{
			"stage": "ingested", "task": task.Name, "head": it.HeadSHA, "reviewed": it.LastReviewedHeadSHA,
			"verdict": it.LastVerdict, "repair": it.RepairState, "skip": it.SkipReason,
		}
		if stage == "reviewer" && it.LastReviewID != "" {
			record, err := db.GetReviewRecord(ctx, monitor.Namespace, it.LastReviewID)
			check(err)
			if record == nil || record.ID != repositoryMonitorReviewRecordID(task) {
				t.Fatal("missing or mismatched review record")
			}
			status["repairable"] = record.Repairable
			status["recordHead"] = record.HeadSHA
			status["reviewID"] = record.ID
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
			finish()
			return
		}
		inventory()
	}
	t.Fatal("cycle step limit")
}

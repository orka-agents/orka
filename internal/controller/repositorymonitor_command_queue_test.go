package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type commandQueueTestHarness struct {
	t          *testing.T
	ctx        context.Context
	store      store.RepositoryMonitorStore
	resultDB   store.ResultStore
	artifactDB store.ArtifactStore
	scheme     *runtime.Scheme
	client     client.Client
	monitor    *corev1alpha1.RepositoryMonitor
	reconciler *RepositoryMonitorReconciler
	server     *httptest.Server
	req        ctrl.Request

	mu       sync.Mutex
	issues   map[string]map[string]any
	comments map[string][]string
}

func newCommandQueueTestHarness(t *testing.T, name string, includeLabels []string, issues map[string]map[string]any) *commandQueueTestHarness {
	t.Helper()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}
	h := &commandQueueTestHarness{
		t:          t,
		ctx:        context.Background(),
		store:      db,
		resultDB:   db,
		artifactDB: db,
		scheme:     scheme,
		issues:     issues,
		comments:   map[string][]string{},
	}
	h.server = httptest.NewServer(http.HandlerFunc(h.handleGitHub))
	t.Cleanup(h.server.Close)

	prEnabled := false
	requirePlan := false
	maxActive := int32(1)
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Targets.Issues.IncludeLabels = includeLabels
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = &requirePlan
	monitor.Spec.IssueWorkflow.Implementation.MaxActive = &maxActive
	configureRepositoryMonitorTestWriteCredentials(monitor)

	h.monitor = monitor
	h.client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	h.reconciler = h.newReconciler()
	h.req = ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}
	return h
}

func (h *commandQueueTestHarness) newReconciler() *RepositoryMonitorReconciler {
	return &RepositoryMonitorReconciler{
		Client:           h.client,
		Scheme:           h.scheme,
		Store:            h.store,
		ResultStore:      h.resultDB,
		ArtifactStore:    h.artifactDB,
		GitHubAPIBaseURL: h.server.URL,
	}
}

func (h *commandQueueTestHarness) handleGitHub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/orka-agents/orka/issues/"):
		num := strings.TrimPrefix(r.URL.Path, "/repos/orka-agents/orka/issues/")
		h.mu.Lock()
		issue, ok := h.issues[num]
		h.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		payload, _ := json.Marshal(issue)
		_, _ = w.Write(payload)
	case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.Contains(r.URL.Path, "/comments"):
		raw, _ := io.ReadAll(r.Body)
		var parsed struct {
			Body string `json:"body"`
		}
		_ = json.Unmarshal(raw, &parsed)
		h.mu.Lock()
		h.comments[r.URL.Path] = append(h.comments[r.URL.Path], parsed.Body)
		commentID := 9000 + len(h.comments[r.URL.Path])
		h.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"id":%d,"html_url":"https://github.com/orka-agents/orka/issues/1#issuecomment-%d"}`, commentID, commentID)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (h *commandQueueTestHarness) enqueueImplement(id string, num int64, createdAt time.Time) {
	h.t.Helper()
	cmd := &store.CommandEvent{
		ID:               id,
		CommentID:        id,
		MonitorNamespace: h.monitor.Namespace,
		MonitorName:      h.monitor.Name,
		Repo:             "orka-agents/orka",
		Kind:             repositoryMonitorIssueKind,
		Number:           num,
		Intent:           repositoryMonitorCommandIntentImplement,
		Status:           repositoryMonitorCommandAccepted,
		CreatedAt:        createdAt,
	}
	if err := h.store.CreateCommandEvent(h.ctx, cmd); err != nil {
		h.t.Fatalf("CreateCommandEvent(%s) error = %v", id, err)
	}
}

func (h *commandQueueTestHarness) reconcileN(n int) {
	h.t.Helper()
	for range n {
		if _, err := h.reconciler.Reconcile(h.ctx, h.req); err != nil {
			h.t.Fatalf("Reconcile() error = %v", err)
		}
	}
}

func (h *commandQueueTestHarness) tasks() []corev1alpha1.Task {
	h.t.Helper()
	var list corev1alpha1.TaskList
	if err := h.client.List(h.ctx, &list); err != nil {
		h.t.Fatalf("List tasks error = %v", err)
	}
	return list.Items
}

func (h *commandQueueTestHarness) findTaskForIssue(num string) *corev1alpha1.Task {
	for _, task := range h.tasks() {
		if task.Annotations["orka.ai/monitor-item-number"] == num {
			copyTask := task
			return &copyTask
		}
	}
	return nil
}

func (h *commandQueueTestHarness) failIssueTask(num string) {
	h.t.Helper()
	task := h.findTaskForIssue(num)
	if task == nil {
		h.t.Fatalf("task for issue %s not found", num)
	}
	task.Status.Phase = corev1alpha1.TaskPhaseFailed
	task.Status.Message = "simulated failure"
	if err := h.client.Status().Update(h.ctx, task); err != nil {
		h.t.Fatalf("Status().Update(%s) error = %v", num, err)
	}
}

func (h *commandQueueTestHarness) assertQueued(cmdID string) {
	h.t.Helper()
	action, err := h.store.GetWorkAction(h.ctx, h.monitor.Namespace, store.RepositoryMonitorWorkActionID(cmdID, repositoryMonitorCommandIntentImplement))
	if err != nil {
		h.t.Fatalf("GetWorkAction(%s) error = %v", cmdID, err)
	}
	if action.Status != repositoryMonitorWorkActionStatusQueued || action.Phase != repositoryMonitorImplementationBudgetQueuePhase {
		h.t.Fatalf("action %s = %#v, want queued/%s", cmdID, action, repositoryMonitorImplementationBudgetQueuePhase)
	}
}

func sampleOpenIssue(num int64, title string, labels ...string) map[string]any {
	labelObjs := make([]map[string]string, 0, len(labels))
	for _, l := range labels {
		labelObjs = append(labelObjs, map[string]string{"name": l})
	}
	return map[string]any{
		"number":     num,
		"title":      title,
		"body":       "Body for " + title,
		"state":      "open",
		"updated_at": "2026-06-01T00:00:00Z",
		"html_url":   fmt.Sprintf("https://github.com/orka-agents/orka/issues/%d", num),
		"user":       map[string]any{"login": "alice"},
		"labels":     labelObjs,
	}
}

func TestRepositoryMonitorCommandQueueUnderMaxActiveDrainsFIFOAndAcrossRestart(t *testing.T) {
	t.Parallel()
	h := newCommandQueueTestHarness(t, "cmd-queue-fifo", nil, map[string]map[string]any{
		"101": sampleOpenIssue(101, "Issue 101"),
		"102": sampleOpenIssue(102, "Issue 102"),
		"103": sampleOpenIssue(103, "Issue 103"),
	})

	baseTime := time.Now().Add(-time.Minute)
	h.enqueueImplement("cmd-impl-101", 101, baseTime)
	h.enqueueImplement("cmd-impl-102", 102, baseTime.Add(time.Second))
	h.enqueueImplement("cmd-impl-103", 103, baseTime.Add(2*time.Second))

	h.reconcileN(4)
	if got := len(h.tasks()); got != 1 || h.findTaskForIssue("101") == nil {
		t.Fatalf("initial tasks = %d, want only issue 101 active", got)
	}
	h.assertQueued("cmd-impl-102")
	h.assertQueued("cmd-impl-103")

	h.mu.Lock()
	comments102 := append([]string(nil), h.comments["/repos/orka-agents/orka/issues/102/comments"]...)
	comments103 := append([]string(nil), h.comments["/repos/orka-agents/orka/issues/103/comments"]...)
	h.mu.Unlock()
	if len(comments102) == 0 || !strings.Contains(comments102[0], "## Implementation queued") || !strings.Contains(comments102[0], "position 1") || !strings.Contains(comments102[0], "| **Skipped** | **Queued** | **Next** |") {
		t.Fatalf("issue 102 queued status comment = %v, want queued at position 1 without a plan", comments102)
	}
	if len(comments103) == 0 || !strings.Contains(comments103[0], "## Implementation queued") || !strings.Contains(comments103[0], "position 2") {
		t.Fatalf("issue 103 queued status comment = %v, want queued at position 2", comments103)
	}

	queuedItem, err := h.store.GetMonitorItem(h.ctx, h.monitor.Namespace, h.monitor.Name, repositoryMonitorIssueKind, "102")
	if err != nil || queuedItem == nil || queuedItem.StatusCommentID == "" {
		t.Fatalf("issue 102 status comment not recorded: item=%+v err=%v", queuedItem, err)
	}
	h.reconciler = h.newReconciler()
	h.reconciler.CommentAssetBaseURL = repositoryMonitorCommentStyleTestBase
	h.failIssueTask("101")
	h.reconcileN(3)

	if got := len(h.tasks()); got != 2 || h.findTaskForIssue("102") == nil {
		t.Fatalf("after 101 settled across restart: tasks=%d, want 102 drained next", got)
	}
	h.mu.Lock()
	updates := append([]string(nil), h.comments["/repos/orka-agents/orka/issues/comments/"+queuedItem.StatusCommentID]...)
	h.mu.Unlock()
	if len(updates) != 1 || !strings.Contains(updates[0], "## Orka is implementing this issue") || !strings.Contains(updates[0], "panel-live-light.svg") || !strings.Contains(updates[0], "badge-working.svg") || strings.Contains(updates[0], "position 1") {
		t.Fatalf("issue 102 status comment updates = %v, want one Working update without a queue position", updates)
	}
	h.assertQueued("cmd-impl-103")

	h.reconcileN(2)
	if got := len(h.tasks()); got != 2 {
		t.Fatalf("idempotency check: tasks=%d, want 2", got)
	}

	h.failIssueTask("102")
	h.reconcileN(3)
	if got := len(h.tasks()); got != 3 || h.findTaskForIssue("103") == nil {
		t.Fatalf("after 102 settled: tasks=%d, want 103 drained", got)
	}
}

func TestRepositoryMonitorCommandQueueDropsClosedUnlabelledAndStoppedQueuedIssues(t *testing.T) {
	t.Parallel()
	h := newCommandQueueTestHarness(t, "cmd-queue-drop", []string{"ready"}, map[string]map[string]any{
		"201": sampleOpenIssue(201, "Active 201", "ready"),
		"202": sampleOpenIssue(202, "Stopped 202", "ready"),
		"203": sampleOpenIssue(203, "Closed 203", "ready"),
		"204": sampleOpenIssue(204, "Unlabelled 204", "ready"),
		"205": sampleOpenIssue(205, "Eligible 205", "ready"),
	})

	baseTime := time.Now().Add(-time.Minute)
	for i, num := range []int64{201, 202, 203, 204, 205} {
		h.enqueueImplement(fmt.Sprintf("cmd-drop-%d", num), num, baseTime.Add(time.Duration(i)*time.Second))
	}
	h.reconcileN(6)
	if got := len(h.tasks()); got != 1 || h.findTaskForIssue("201") == nil {
		t.Fatalf("initial tasks = %d, want only 201", got)
	}

	stopCmd := &store.CommandEvent{
		ID: "cmd-stop-202", CommentID: "cmd-stop-202", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name,
		Repo: "orka-agents/orka", Kind: repositoryMonitorIssueKind, Number: 202, Intent: repositoryMonitorCommandIntentStop,
		Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now(),
	}
	if err := h.store.CreateCommandEvent(h.ctx, stopCmd); err != nil {
		t.Fatalf("CreateCommandEvent(stop) error = %v", err)
	}
	h.mu.Lock()
	h.issues["203"]["state"] = "closed"
	h.issues["204"]["labels"] = []map[string]string{}
	h.mu.Unlock()

	h.reconcileN(2)
	h.failIssueTask("201")
	h.reconcileN(8)

	if got := len(h.tasks()); got != 2 || h.findTaskForIssue("205") == nil {
		t.Fatalf("after dropping 202/203/204: tasks=%d, want only 201 and 205", got)
	}
	for _, blocked := range []struct {
		cmdID  string
		reason string
	}{
		{cmdID: "cmd-drop-203", reason: "target_not_open"},
		{cmdID: "cmd-drop-204", reason: repositoryMonitorSkipReasonMissingLabel},
	} {
		action, err := h.store.GetWorkAction(h.ctx, h.monitor.Namespace, store.RepositoryMonitorWorkActionID(blocked.cmdID, repositoryMonitorCommandIntentImplement))
		if err != nil || action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != blocked.reason {
			t.Fatalf("dropped action %s = %#v err=%v, want blocked/%s", blocked.cmdID, action, err, blocked.reason)
		}
	}
}

func TestRepositoryMonitorCommandReReadsIssueAndBlocksStaleSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}

	var mu sync.Mutex
	issueBody := "Original issue body"
	etag := `"v1"`
	var condRequests atomic.Int32
	var notModifiedCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := issueBody
		currentETag := etag
		mu.Unlock()
		if r.Header.Get("If-None-Match") != "" {
			condRequests.Add(1)
			if r.Header.Get("If-None-Match") == currentETag {
				notModifiedCount.Add(1)
				w.Header().Set("ETag", currentETag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", currentETag)
		payload, _ := json.Marshal(map[string]any{
			"number":     55,
			"title":      "Editable issue",
			"body":       body,
			"state":      "open",
			"updated_at": "2026-06-01T00:00:00Z",
			"html_url":   "https://github.com/orka-agents/orka/issues/55",
			"user":       map[string]any{"login": "alice"},
			"labels":     []any{},
		})
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)

	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("cmd-fresh-snapshot")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	reconciler := &RepositoryMonitorReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            monitorStore,
		ResultStore:      monitorStore,
		GitHubAPIBaseURL: server.URL,
	}

	initialRun := &store.MonitorRun{ID: "run-prime", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorIssueKind, TargetNumber: 55}
	if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, initialRun, "orka-agents", "orka"); err != nil {
		t.Fatalf("processIssueInventoryRun(prime) error = %v", err)
	}
	staleItem, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "55")
	if err != nil {
		t.Fatalf("GetMonitorItem(stale) error = %v", err)
	}
	staleDigest := staleItem.SnapshotDigest

	if _, _, _, err := reconciler.processIssueInventoryRun(ctx, monitor, initialRun, "orka-agents", "orka"); err != nil {
		t.Fatalf("processIssueInventoryRun(304) error = %v", err)
	}
	if notModifiedCount.Load() != 1 {
		t.Fatalf("304 count = %d, want 1 for unchanged ETag", notModifiedCount.Load())
	}

	mu.Lock()
	issueBody = "Updated issue body with critical acceptance criteria"
	etag = `"v2"`
	mu.Unlock()

	cmd := &store.CommandEvent{
		ID:                  "cmd-plan-after-edit",
		CommentID:           "cmd-plan-after-edit",
		MonitorNamespace:    monitor.Namespace,
		MonitorName:         monitor.Name,
		Repo:                "orka-agents/orka",
		Kind:                repositoryMonitorIssueKind,
		Number:              55,
		Intent:              repositoryMonitorCommandIntentPlan,
		IssueSnapshotDigest: staleDigest,
		Status:              repositoryMonitorCommandAccepted,
		CreatedAt:           time.Now(),
	}
	if err := monitorStore.CreateCommandEvent(ctx, cmd); err != nil {
		t.Fatalf("CreateCommandEvent() error = %v", err)
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	updatedItem, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "55")
	if err != nil {
		t.Fatalf("GetMonitorItem(updated) error = %v", err)
	}
	if updatedItem.SnapshotDigest == staleDigest || updatedItem.Body != "Updated issue body with critical acceptance criteria" {
		t.Fatalf("updated item = %+v, want the edited issue re-read", updatedItem)
	}
	if updatedItem.WorkflowPhase != repositoryMonitorIssuePhaseBlocked || updatedItem.SkipReason != "stale_command_snapshot" {
		t.Fatalf("updated item = %+v, want the command blocked on its stale snapshot", updatedItem)
	}
	updatedCmd, err := monitorStore.GetCommandEvent(ctx, monitor.Namespace, cmd.ID)
	if err != nil || updatedCmd.IssueSnapshotDigest != staleDigest {
		t.Fatalf("command snapshot digest = %q err=%v, want the authorized digest %q kept", updatedCmd.IssueSnapshotDigest, err, staleDigest)
	}
	var tasks corev1alpha1.TaskList
	if err := cl.List(ctx, &tasks); err != nil || len(tasks.Items) != 0 {
		t.Fatalf("tasks = %d err=%v, want none for a stale command", len(tasks.Items), err)
	}
	if condRequests.Load() < 2 {
		t.Fatalf("conditional If-None-Match requests = %d, want >= 2", condRequests.Load())
	}
}

func TestRepositoryMonitorPlanReuseOnUnchangedSnapshotAndInvalidationOnEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme() error = %v", err)
	}

	var mu sync.Mutex
	issueBody := "Initial specification for plan reuse"
	etag := `"plan-v1"`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := issueBody
		currentETag := etag
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/orka-agents/orka/issues/66":
			if r.Header.Get("If-None-Match") == currentETag {
				w.Header().Set("ETag", currentETag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", currentETag)
			payload, _ := json.Marshal(map[string]any{
				"number":     66,
				"title":      "Plan reuse issue",
				"body":       body,
				"state":      "open",
				"updated_at": "2026-06-01T00:00:00Z",
				"html_url":   "https://github.com/orka-agents/orka/issues/66",
				"user":       map[string]any{"login": "alice"},
				"labels":     []any{},
			})
			_, _ = w.Write(payload)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/orka-agents/orka/issues/66/comments":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":6601,"html_url":"https://github.com/orka-agents/orka/issues/66#issuecomment-6601"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	prEnabled := false
	monitor, secret := repositoryMonitorInventoryTestObjects("plan-reuse")
	monitor.Spec.Targets.PullRequests.Enabled = &prEnabled
	monitor.Spec.Targets.Issues.Enabled = true
	monitor.Spec.Agents.Planner = &corev1alpha1.AgentReference{Name: "planner"}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
		Build()
	reconciler := &RepositoryMonitorReconciler{
		Client:           cl,
		Scheme:           scheme,
		Store:            monitorStore,
		ResultStore:      monitorStore,
		GitHubAPIBaseURL: server.URL,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}

	submitPlan := func(id string, createdAt time.Time, forceContext string) {
		t.Helper()
		cmd := &store.CommandEvent{
			ID: id, CommentID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Repo: "orka-agents/orka", Kind: repositoryMonitorIssueKind, Number: 66,
			Intent: repositoryMonitorCommandIntentPlan, Status: repositoryMonitorCommandAccepted, CreatedAt: createdAt,
		}
		if err := monitorStore.CreateCommandEvent(ctx, cmd); err != nil {
			t.Fatalf("CreateCommandEvent(%s) error = %v", id, err)
		}
		if forceContext != "" {
			sanitized := SanitizeRepositoryMonitorCommandContext(forceContext)
			meta, _ := json.Marshal(RepositoryMonitorCommandContextMetadata(sanitized, "alice", "https://github.com/orka-agents/orka/issues/66#issuecomment-force"))
			if err := monitorStore.CreateWorkAction(ctx, &store.WorkAction{
				ID: store.RepositoryMonitorWorkActionID(id, repositoryMonitorCommandIntentPlan), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				CommandEventID: id, TargetKind: repositoryMonitorIssueKind, TargetNumber: 66,
				Intent: repositoryMonitorCommandIntentPlan, DesiredAction: repositoryMonitorCommandIntentPlan,
				Status: repositoryMonitorWorkActionStatusQueued, MetadataJSON: string(meta), CreatedAt: createdAt,
			}); err != nil {
				t.Fatalf("CreateWorkAction(%s) error = %v", id, err)
			}
		}
		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Reconcile(%s) error = %v", id, err)
		}
	}
	countTasks := func() int {
		t.Helper()
		var tasks corev1alpha1.TaskList
		if err := cl.List(ctx, &tasks); err != nil {
			t.Fatalf("List tasks error = %v", err)
		}
		return len(tasks.Items)
	}
	completeLatestPlan := func() string {
		t.Helper()
		item, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, "66")
		if err != nil || item.LastActionTaskName == "" {
			t.Fatalf("GetMonitorItem() = %+v err=%v", item, err)
		}
		planResult := fmt.Sprintf(`{"schemaVersion":"orka.issuePlan.v1","repo":"orka-agents/orka","issueNumber":66,"snapshotDigest":%q,"status":"ready","summary":"Reusable plan","acceptanceCriteria":[],"steps":["step 1"],"validationCommands":[],"allowedFiles":["README.md"],"risk":"low","categories":[]}`, item.SnapshotDigest)
		if err := monitorStore.SaveResult(ctx, monitor.Namespace, item.LastActionTaskName, []byte(planResult)); err != nil {
			t.Fatalf("SaveResult() error = %v", err)
		}
		markRepositoryMonitorTestTaskSucceeded(t, ctx, cl, item.LastActionTaskName)
		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("Reconcile(ingest) error = %v", err)
		}
		return item.LastActionTaskName
	}

	submitPlan("cmd-plan-1", time.Now().Add(-3*time.Minute), "")
	firstPlanTask := completeLatestPlan()

	submitPlan("cmd-plan-2", time.Now().Add(-2*time.Minute), "")
	if got := countTasks(); got != 1 {
		t.Fatalf("tasks after unchanged re-plan = %d, want 1", got)
	}
	action2, err := monitorStore.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID("cmd-plan-2", repositoryMonitorCommandIntentPlan))
	if err != nil || action2.Status != repositoryMonitorWorkActionStatusSucceeded || action2.TaskName != firstPlanTask {
		t.Fatalf("reused plan action = %#v err=%v, want succeeded referencing %q", action2, err, firstPlanTask)
	}

	submitPlan("cmd-plan-force", time.Now().Add(-time.Minute), "--force please replan")
	if got := countTasks(); got != 2 {
		t.Fatalf("tasks after forced re-plan = %d, want 2", got)
	}
	completeLatestPlan()

	mu.Lock()
	issueBody = "Revised specification requiring a brand new plan"
	etag = `"plan-v2"`
	mu.Unlock()
	submitPlan("cmd-plan-3", time.Now(), "")
	if got := countTasks(); got != 3 {
		t.Fatalf("tasks after edit re-plan = %d, want 3", got)
	}
}

func TestRepositoryMonitorCommandQueueKeepsFIFOAgainstAnOlderFreshRun(t *testing.T) {
	t.Parallel()
	h := newCommandQueueTestHarness(t, "cmd-queue-fifo-fresh", nil, map[string]map[string]any{
		"301": sampleOpenIssue(301, "Issue 301"),
		"302": sampleOpenIssue(302, "Issue 302"),
		"303": sampleOpenIssue(303, "Issue 303"),
	})
	baseTime := time.Now().Add(-time.Minute)
	h.enqueueImplement("cmd-fifo-301", 301, baseTime)
	h.enqueueImplement("cmd-fifo-302", 302, baseTime.Add(time.Second))
	h.reconcileN(4)
	if got := len(h.tasks()); got != 1 || h.findTaskForIssue("301") == nil {
		t.Fatalf("initial tasks = %d, want only issue 301 active", got)
	}
	h.assertQueued("cmd-fifo-302")

	h.enqueueImplement("cmd-fifo-303", 303, baseTime.Add(2*time.Second))
	if err := h.store.CreateMonitorRun(h.ctx, &store.MonitorRun{
		ID: repositoryMonitorCommandRunIDFromCommand("cmd-fifo-303"), MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name,
		Trigger: repositoryMonitorTriggerLabelCommand, TargetKind: repositoryMonitorIssueKind, TargetNumber: 303,
		CommandEventID: "cmd-fifo-303", Phase: repositoryMonitorRunPhaseQueued, StartedAt: baseTime.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateMonitorRun(303) error = %v", err)
	}
	h.failIssueTask("301")
	h.reconcileN(4)
	if h.findTaskForIssue("302") == nil || h.findTaskForIssue("303") != nil {
		t.Fatalf("tasks = %d, want the queued 302 to start before the newer 303", len(h.tasks()))
	}
	h.assertQueued("cmd-fifo-303")
}

func TestRepositoryMonitorCommandQueueDrainedCommandRoutedElsewhereDoesNotWedgeQueue(t *testing.T) {
	t.Parallel()
	h := newCommandQueueTestHarness(t, "cmd-queue-reroute", nil, map[string]map[string]any{
		"401": sampleOpenIssue(401, "Issue 401"),
		"402": sampleOpenIssue(402, "Issue 402"),
		"403": sampleOpenIssue(403, "Issue 403"),
	})
	baseTime := time.Now().Add(-time.Minute)
	h.enqueueImplement("cmd-reroute-401", 401, baseTime)
	h.enqueueImplement("cmd-reroute-402", 402, baseTime.Add(time.Second))
	h.reconcileN(4)
	h.assertQueued("cmd-reroute-402")

	var monitor corev1alpha1.RepositoryMonitor
	if err := h.client.Get(h.ctx, h.req.NamespacedName, &monitor); err != nil {
		t.Fatal(err)
	}
	requirePlan := true
	monitor.Spec.IssueWorkflow.Implementation.RequirePlan = &requirePlan
	if err := h.client.Update(h.ctx, &monitor); err != nil {
		t.Fatal(err)
	}
	h.failIssueTask("401")
	h.reconcileN(4)
	if h.findTaskForIssue("402") != nil {
		t.Fatal("issue 402 started an implementation without the plan it now requires")
	}
	action, err := h.store.GetWorkAction(h.ctx, h.monitor.Namespace, store.RepositoryMonitorWorkActionID("cmd-reroute-402", repositoryMonitorCommandIntentImplement))
	if err != nil {
		t.Fatal(err)
	}
	if action.Phase == repositoryMonitorImplementationBudgetQueuePhase {
		t.Fatalf("drained command 402 still marked %s; it would be drained again on every pass", action.Phase)
	}
	runBefore, err := h.store.GetMonitorRun(h.ctx, h.monitor.Namespace, repositoryMonitorCommandRunIDFromCommand("cmd-reroute-402"))
	if err != nil {
		t.Fatal(err)
	}
	h.reconcileN(3)
	runAfter, err := h.store.GetMonitorRun(h.ctx, h.monitor.Namespace, repositoryMonitorCommandRunIDFromCommand("cmd-reroute-402"))
	if err != nil {
		t.Fatal(err)
	}
	if !runAfter.StartedAt.Equal(runBefore.StartedAt) {
		t.Fatal("drained command 402 was re-queued again after it left the implementation path")
	}
}

func TestRepositoryMonitorCommandQueueStopBeatsDrainWhenSlotFrees(t *testing.T) {
	t.Parallel()
	h := newCommandQueueTestHarness(t, "cmd-queue-stop-race", nil, map[string]map[string]any{
		"501": sampleOpenIssue(501, "Issue 501"),
		"502": sampleOpenIssue(502, "Issue 502"),
	})
	baseTime := time.Now().Add(-time.Minute)
	h.enqueueImplement("cmd-race-501", 501, baseTime)
	h.enqueueImplement("cmd-race-502", 502, baseTime.Add(time.Second))
	h.reconcileN(4)
	h.assertQueued("cmd-race-502")

	h.failIssueTask("501")
	if err := h.store.CreateCommandEvent(h.ctx, &store.CommandEvent{
		ID: "cmd-race-stop-502", CommentID: "cmd-race-stop-502", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name,
		Repo: "orka-agents/orka", Kind: repositoryMonitorIssueKind, Number: 502, Intent: repositoryMonitorCommandIntentStop,
		Status: repositoryMonitorCommandAccepted, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h.reconcileN(6)
	if h.findTaskForIssue("502") != nil {
		t.Fatal("issue 502 started even though it was stopped before its turn")
	}
}

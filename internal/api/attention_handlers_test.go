/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/approvals"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/store/storetest"
	"github.com/orka-agents/orka/internal/taskwait"
)

const attentionFreeText = "FREE-TEXT-MUST-NOT-LEAK"

type attentionCountingEventStore struct {
	*storetest.FakeExecutionEventStore
	mu       sync.Mutex
	reads    map[string]int
	returned map[string]int
}

func (s *attentionCountingEventStore) ListExecutionEvents(ctx context.Context, filter store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	listed, err := s.FakeExecutionEventStore.ListExecutionEvents(ctx, filter)
	s.mu.Lock()
	s.reads[filter.StreamID]++
	s.returned[filter.StreamID] += len(listed)
	s.mu.Unlock()
	return listed, err
}

func (s *attentionCountingEventStore) returnedEvents(stream string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.returned[stream]
}

func (s *attentionCountingEventStore) readStreams() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	maps.Copy(out, s.reads)
	return out
}

type attentionFixture struct {
	t      *testing.T
	h      *Handlers
	app    *fiber.App
	events *attentionCountingEventStore
	clock  time.Time
	user   *UserInfo
	sarMu  sync.Mutex
	sars   []authorizationv1.ResourceAttributes
	sar    func(authorizationv1.ResourceAttributes) (bool, error)
}

type attentionFixtureOption func(*HandlersConfig)

func newAttentionFixture(t *testing.T, objects []client.Object, options ...attentionFixtureOption) *attentionFixture {
	t.Helper()
	f := &attentionFixture{t: t, clock: time.Now().UTC().Add(-2 * time.Hour)}
	f.events = &attentionCountingEventStore{
		FakeExecutionEventStore: storetest.NewFakeExecutionEventStoreWithClock(func() time.Time { return f.clock }),
		reads:                   map[string]int{},
		returned:                map[string]int{},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, gatewayv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		attrs := *review.Spec.ResourceAttributes
		f.sarMu.Lock()
		f.sars = append(f.sars, attrs)
		decide := f.sar
		f.sarMu.Unlock()
		allowed := true
		var err error
		if decide != nil {
			allowed, err = decide(attrs)
		}
		if err != nil {
			return true, nil, err
		}
		review.Status.Allowed = allowed
		return true, review, nil
	})
	cfg := HandlersConfig{Client: kube, KubeClient: clientset, ExecutionEventStore: f.events}
	for _, option := range options {
		option(&cfg)
	}
	f.h = NewHandlers(cfg)
	f.h.attentionApprovalReads = nil
	f.user = &UserInfo{Username: "alice", AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: "alice"}
	f.app = fiber.New()
	f.app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	f.app.Get("/api/v1/attention", f.h.authorizeExternalRoute("GET /api/v1/attention"), f.h.ListAttention)
	f.app.Get("/api/v1/approvals", f.h.authorizeExternalRoute("GET /api/v1/approvals"), f.h.ListPendingApprovals)
	return f
}

func withAttentionMonitorStore(t *testing.T, f **sql.DB) attentionFixtureOption {
	return func(cfg *HandlersConfig) {
		db, err := sqlite.NewDB(":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		*f = db
		cfg.RepositoryMonitorStore = testStorageClient(sqlite.NewStore(db, ":memory:"))
	}
}

func (f *attentionFixture) recordedSARs() []authorizationv1.ResourceAttributes {
	f.sarMu.Lock()
	defer f.sarMu.Unlock()
	return append([]authorizationv1.ResourceAttributes(nil), f.sars...)
}

func (f *attentionFixture) get(path string) (int, string) {
	f.t.Helper()
	resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, path, nil), testRequestConfig)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(f.t, err)
	return resp.StatusCode, string(body)
}

func (f *attentionFixture) list(path string) AttentionResponse {
	f.t.Helper()
	status, body := f.get(path)
	require.Equal(f.t, http.StatusOK, status, body)
	require.NotContains(f.t, body, attentionFreeText)
	var response AttentionResponse
	require.NoError(f.t, json.Unmarshal([]byte(body), &response))
	return response
}

func (f *attentionFixture) appendApproval(taskName string, payload map[string]any) {
	f.t.Helper()
	content, err := json.Marshal(payload)
	require.NoError(f.t, err)
	_, err = f.events.AppendExecutionEvent(context.Background(), &store.ExecutionEvent{
		Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: taskName, TaskName: taskName,
		Type: events.ExecutionEventTypeApprovalRequested, Summary: attentionFreeText, Content: content,
	})
	require.NoError(f.t, err)
	f.clock = f.clock.Add(time.Minute)
}

func (f *attentionFixture) appendDecision(taskName, approvalID, eventType string) {
	f.t.Helper()
	content, err := json.Marshal(map[string]string{"approvalID": approvalID})
	require.NoError(f.t, err)
	_, err = f.events.AppendExecutionEvent(context.Background(), &store.ExecutionEvent{
		Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: taskName, TaskName: taskName,
		Type: eventType, ToolCallID: approvalID, Content: content,
	})
	require.NoError(f.t, err)
}

func attentionTask(name, phase string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(time.Now().Add(-3 * time.Hour))},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhase(phase)},
	}
}

func attentionWaitingTask(name string) *corev1alpha1.Task {
	task := attentionTask(name, string(corev1alpha1.TaskPhaseRunning))
	task.Status.Conditions = []metav1.Condition{{
		Type: controller.ConditionTypeWaitingForApproval, Status: metav1.ConditionTrue, Reason: "ApprovalPending",
		Message: "waiting for approval " + attentionFreeText, LastTransitionTime: metav1.Now(),
	}}
	return task
}

func attentionParkedTask(name, approvalID string, deadline time.Time) *corev1alpha1.Task {
	task := attentionTask(name, string(corev1alpha1.TaskPhaseSucceeded))
	task.Status.Wait = &corev1alpha1.TaskWaitStatus{
		State: corev1alpha1.TaskWaitStateWaiting, Kind: corev1alpha1.TaskWaitKindApproval, References: []string{approvalID},
		Reason: attentionFreeText, Attempt: 1, PromptID: "prompt-1", RequestedAt: metav1.Now(), Deadline: metav1.NewTime(deadline),
	}
	return task
}

func attentionBrokeredTask(name string) (*corev1alpha1.Task, *approvals.CallBinding) {
	task := attentionTask(name, string(corev1alpha1.TaskPhaseRunning))
	task.Status.Execution = &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateRunning, Attempt: 1, PromptID: "prompt-1",
		RuntimeInstanceID: "instance-1", RuntimeSessionUID: "rs-uid", RuntimeSessionGeneration: 2,
		RuntimeSessionSupervisorBootID: "boot-1", ControllerEpoch: 3,
	}
	task.Status.Conditions = attentionWaitingTask(name).Status.Conditions
	binding := &approvals.CallBinding{
		TaskAttempt: 1, PromptID: "prompt-1", OperationIDDigest: "sha256:op", RuntimeSessionUID: "rs-uid", RuntimeSessionGeneration: 2,
		RuntimeInstanceIDDigest: store.CanonicalBytesDigest([]byte("instance-1")),
		SupervisorBootIDDigest:  store.CanonicalBytesDigest([]byte("boot-1")), ControllerEpoch: 3, RequestDigest: "sha256:req",
	}
	return task, binding
}

func attentionKinds(items []AttentionItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		id := item.Kind
		if item.Task != nil {
			id += "/" + item.Task.Name
		}
		if item.Monitor != nil {
			id += "/" + item.Monitor.Name
		}
		out = append(out, id)
	}
	return out
}

func TestAttentionScanAppendsEntriesUntilTheFirstFailedRead(t *testing.T) {
	task := attentionEntry{item: AttentionItem{ID: "task"}}
	first := attentionEntry{item: AttentionItem{ID: "first"}}
	second := attentionEntry{item: AttentionItem{ID: "second"}}
	failed := errors.New("approval read failed")
	pending := []attentionPending{
		{entry: task},
		{fetch: &attentionApprovalFetch{entries: []attentionEntry{task}}},
		{fetch: &attentionApprovalFetch{complete: true, entries: []attentionEntry{first, second}}},
		{fetch: &attentionApprovalFetch{err: failed}},
		{fetch: &attentionApprovalFetch{panicked: "later read"}},
	}
	var scan attentionScan
	require.ErrorIs(t, scan.appendPage(pending), failed)
	require.Equal(t, []attentionEntry{task, first, second}, scan.entries)
	require.True(t, scan.incomplete[attentionIncompleteApprovalEventLimit])
	require.PanicsWithValue(t, "later read", func() { _ = scan.appendPage(pending[4:]) })
}

func TestAttentionRanksSafeSummariesAndReadsOnlyCandidateStreams(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	parked := attentionParkedTask("parked", "parked-approval", now.Add(time.Hour))
	brokered, binding := attentionBrokeredTask("brokered")
	worker := attentionWaitingTask("worker")
	workerIdentifier := attentionWaitingTask("worker-identifier")
	expired := attentionWaitingTask("expired")
	decided := attentionWaitingTask("decided")
	quiet := attentionTask("quiet", string(corev1alpha1.TaskPhaseRunning))
	completed := attentionTask("completed-terminal", string(corev1alpha1.TaskPhaseSucceeded))
	completed.Status.Conditions = worker.Status.Conditions
	unknown := attentionTask("unknown", string(corev1alpha1.TaskPhaseFailed))
	unknown.Status.CompletionTime = &metav1.Time{Time: now.Add(-time.Hour)}
	unknown.Status.Execution = &corev1alpha1.TaskExecutionStatus{State: corev1alpha1.TaskExecutionStateOutcomeUnknown, Outcome: corev1alpha1.TaskExecutionOutcomeOutcomeUnknown}
	failed := attentionTask("failed", string(corev1alpha1.TaskPhaseFailed))
	failed.Status.CompletionTime = &metav1.Time{Time: now.Add(-30 * time.Minute)}
	failed.Status.Message = attentionFreeText
	oldFailed := attentionTask("old-failed", string(corev1alpha1.TaskPhaseFailed))
	oldFailed.Status.CompletionTime = &metav1.Time{Time: now.Add(-48 * time.Hour)}
	podWaiting := attentionTask("pod-waiting", string(corev1alpha1.TaskPhaseRunning))
	podWaiting.Status.Message = "pod waiting: ErrImagePull - " + attentionFreeText
	oddPod := attentionTask("odd-pod", string(corev1alpha1.TaskPhaseRunning))
	oddPod.Status.Message = "pod waiting: " + attentionFreeText
	otherNamespace := attentionWaitingTask("elsewhere")
	otherNamespace.Namespace = "other"

	f := newAttentionFixture(t, []client.Object{parked, brokered, worker, workerIdentifier, expired, decided, quiet, completed, unknown, failed, oldFailed, podWaiting, oddPod, otherNamespace})
	parkedEvent, _, err := taskwait.ParkedApprovalRequestEvent(parked, parked.Status.Wait)
	require.NoError(t, err)
	_, err = f.events.AppendExecutionEvent(context.Background(), parkedEvent)
	require.NoError(t, err)
	f.appendApproval("brokered", map[string]any{
		"approvalID": "brokered-approval", "taskUID": "uid-brokered", "action": "Execute deploy via ops", "targetTool": "ops",
		"targetArgsPreview": map[string]string{"secret": attentionFreeText}, "riskSummary": attentionFreeText, "severity": "warning",
		"expiresAt": now.Add(2 * time.Hour).Format(time.RFC3339), "binding": binding,
	})
	f.appendApproval("worker", map[string]any{
		"approvalID": "worker-approval", "taskUID": "uid-worker", "action": taskwait.ParkedApprovalAction, "targetTool": "github\u0000_pr",
		"riskSummary": attentionFreeText, "severity": attentionFreeText,
	})
	f.appendApproval("worker-identifier", map[string]any{
		"approvalID": "worker-identifier-approval", "taskUID": "uid-worker-identifier", "targetTool": attentionFreeText,
	})
	f.appendApproval("expired", map[string]any{"approvalID": "expired-approval", "action": "old", "expiresAt": now.Add(-time.Minute).Format(time.RFC3339)})
	f.appendApproval("decided", map[string]any{"approvalID": "decided-approval", "action": "done"})
	f.appendDecision("decided", "decided-approval", events.ExecutionEventTypeApprovalApproved)
	f.appendApproval("quiet", map[string]any{"approvalID": "quiet-approval", "action": "hidden"})
	f.appendApproval("completed-terminal", map[string]any{"approvalID": "terminal-approval", "action": "late"})

	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, []string{
		"approval/parked", "approval/brokered", "approval/worker", "approval/worker-identifier", "approval/expired",
		"outcomeUnknown/unknown", "failed/failed", "podWaiting/odd-pod", "podWaiting/pod-waiting",
	}, attentionKinds(response.Items))
	require.False(t, response.Incomplete)
	require.Equal(t, 9, response.Total)
	require.Equal(t, map[string]int{"approval": 5, "outcomeUnknown": 1, "failed": 1, "podWaiting": 2}, response.Counts)
	require.Equal(t, attentionSourceUnavailable, response.Sources.Monitors)
	require.Equal(t, attentionSourceIncluded, response.Sources.Approvals)
	require.NotNil(t, response.Since)

	parkedItem := response.Items[0].Approval
	require.Equal(t, AttentionApprovalSourceParked, parkedItem.Source)
	require.Equal(t, taskwait.ParkedApprovalAction, parkedItem.Action)
	require.Equal(t, "Agent sign-off requested", response.Items[0].Summary)
	require.NotNil(t, response.Items[0].Deadline)
	require.Equal(t, AttentionApprovalSourceBrokered, response.Items[1].Approval.Source)
	require.Equal(t, "warning", response.Items[1].Approval.Severity)
	require.Equal(t, AttentionApprovalSourceWorker, response.Items[2].Approval.Source)
	require.Empty(t, response.Items[1].Approval.Action, "argument-derived action labels are never returned")
	require.Equal(t, "ops", response.Items[1].Approval.TargetTool)
	require.Equal(t, "Approval requested for ops", response.Items[1].Summary)
	require.Empty(t, response.Items[2].Approval.TargetTool, "worker approval fields are written from the worker Pod and are not returned")
	require.Empty(t, response.Items[2].Approval.Action)
	require.Equal(t, "Approval requested", response.Items[2].Summary)
	require.Empty(t, response.Items[2].Approval.Severity, "unknown severities are dropped")
	require.Equal(t, "ErrImagePull", response.Items[8].Reason)
	require.Equal(t, attentionPodWaitingUnknown, response.Items[7].Reason)
	require.Equal(t, "expired-approval", response.Items[4].Approval.ID)
	require.Equal(t, AttentionApprovalSourceWorker, response.Items[4].Approval.Source)
	require.Nil(t, response.Items[4].Deadline)
	require.Nil(t, response.Items[4].Approval.ExpiresAt)
	for _, item := range response.Items[:5] {
		require.NotNil(t, item.Approval.CanApprove, item.ID)
		require.True(t, *item.Approval.CanApprove, item.ID)
		require.True(t, *item.Approval.CanDecline, item.ID)
	}

	reads := f.events.readStreams()
	for _, name := range []string{"parked", "brokered", "worker", "expired", "decided"} {
		require.Positive(t, reads[name], "candidate %s was not read", name)
	}
	for _, name := range []string{"quiet", "completed-terminal", "failed", "unknown", "pod-waiting", "elsewhere"} {
		require.Zero(t, reads[name], "non-candidate %s stream was read", name)
	}

	inbox := f.list("/api/v1/approvals?namespace=default&status=pending")
	require.Equal(t, []string{"approval/parked", "approval/brokered", "approval/worker", "approval/worker-identifier", "approval/expired"}, attentionKinds(inbox.Items))
	require.Nil(t, inbox.Since)
	require.Equal(t, attentionSourceNotRequired, inbox.Sources.Monitors)
}

func TestAttentionParkedApprovalNeedsArmedWait(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	armed := attentionParkedTask("armed", "armed-approval", now.Add(time.Hour))
	requested := attentionParkedTask("requested", "requested-approval", now.Add(time.Hour))
	requested.Status.Wait.State = corev1alpha1.TaskWaitStateRequested
	failedTurn := attentionParkedTask("failed-turn", "failed-turn-approval", now.Add(time.Hour))
	failedTurn.Status.Phase = corev1alpha1.TaskPhaseFailed
	failedTurn.Status.Wait.State = corev1alpha1.TaskWaitStateRequested
	pastDeadline := attentionParkedTask("past-deadline", "past-deadline-approval", now.Add(-time.Minute))
	resumed := attentionParkedTask("resumed", "resumed-approval", now.Add(time.Hour))
	resumed.Status.Wait.State = corev1alpha1.TaskWaitStateResumed
	deleting := attentionParkedTask("deleting", "deleting-approval", now.Add(time.Hour))
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	deleting.Finalizers = []string{"orka.ai/test"}

	f := newAttentionFixture(t, []client.Object{armed, requested, failedTurn, pastDeadline, resumed, deleting})
	for _, task := range []*corev1alpha1.Task{armed, requested, failedTurn, pastDeadline, resumed, deleting} {
		event, _, err := taskwait.ParkedApprovalRequestEvent(task, task.Status.Wait)
		require.NoError(t, err)
		_, err = f.events.AppendExecutionEvent(context.Background(), event)
		require.NoError(t, err)
	}
	response := f.list("/api/v1/approvals?namespace=default")
	require.Equal(t, []string{"approval/armed", "approval/requested"}, attentionKinds(response.Items))
	reads := f.events.readStreams()
	for _, name := range []string{"failed-turn", "resumed", "deleting"} {
		require.Zero(t, reads[name], "%s is not a candidate", name)
	}
}

func TestAttentionPaginationIsStableAndCursorIsBound(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	objects := make([]client.Object, 0, 5)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		task := attentionTask("failed-"+name, string(corev1alpha1.TaskPhaseFailed))
		offset := map[string]time.Duration{"a": 3, "b": 1, "c": 1, "d": 2, "e": 2}[name]
		task.Status.CompletionTime = &metav1.Time{Time: now.Add(-offset * time.Minute)}
		objects = append(objects, task)
	}
	f := newAttentionFixture(t, objects)

	full := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, []string{"failed/failed-a", "failed/failed-d", "failed/failed-e", "failed/failed-b", "failed/failed-c"}, attentionKinds(full.Items))
	require.Empty(t, full.Metadata.Continue)

	var paged []AttentionItem
	path := "/api/v1/attention?namespace=default&limit=2"
	pages := 0
	for {
		page := f.list(path)
		pages++
		require.Equal(t, 5, page.Total)
		paged = append(paged, page.Items...)
		if page.Metadata.Continue == "" {
			break
		}
		require.Len(t, page.Items, 2)
		path = "/api/v1/attention?namespace=default&limit=2&continue=" + url.QueryEscape(page.Metadata.Continue)
	}
	require.Equal(t, 3, pages)
	require.Equal(t, attentionKinds(full.Items), attentionKinds(paged))

	first := f.list("/api/v1/attention?namespace=default&limit=2")
	token := url.QueryEscape(first.Metadata.Continue)
	for _, path := range []string{
		"/api/v1/attention?namespace=default&continue=not-a-token",
		"/api/v1/attention?namespace=default&since=1h&continue=" + token,
		"/api/v1/approvals?namespace=default&continue=" + token,
		"/api/v1/attention?namespace=default&limit=0",
		"/api/v1/attention?namespace=default&limit=201",
		"/api/v1/attention?namespace=default&since=-1h",
		"/api/v1/attention?namespace=default&since=200h",
		"/api/v1/approvals?namespace=default&status=approved",
		"/api/v1/approvals?namespace=default&since=1h",
	} {
		status, body := f.get(path)
		require.Equal(t, http.StatusBadRequest, status, "%s: %s", path, body)
	}
	other := newAttentionFixture(t, nil)
	other.h.watchNamespace = ""
	status, _ := other.get("/api/v1/attention?namespace=other&continue=" + token)
	require.Equal(t, http.StatusBadRequest, status, "a cursor is bound to its namespace")

	narrow := f.list("/api/v1/attention?namespace=default&since=90s")
	require.Equal(t, []string{"failed/failed-b", "failed/failed-c"}, attentionKinds(narrow.Items))
}

func TestAttentionCursorWindowIsBounded(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	f := newAttentionFixture(t, nil)
	forged := func(since time.Time) string {
		return url.QueryEscape(encodeAttentionCursor(attentionCursor{
			Version: attentionCursorVersion, Scope: attentionScopeAttention, Namespace: "default",
			Since: since.UnixNano(), After: attentionSortKey{},
		}))
	}
	for name, since := range map[string]time.Time{
		"epoch":      time.Unix(0, 1),
		"past limit": now.Add(-attentionMaxSince - attentionCursorWindowGrace - time.Minute),
		"future":     now.Add(time.Hour),
	} {
		status, body := f.get("/api/v1/attention?namespace=default&continue=" + forged(since))
		require.Equal(t, http.StatusBadRequest, status, "%s: %s", name, body)
	}
	for name, since := range map[string]time.Time{
		"default window":          now.Add(-attentionDefaultSince),
		"limit, walk in progress": now.Add(-attentionMaxSince - time.Minute),
	} {
		status, body := f.get("/api/v1/attention?namespace=default&continue=" + forged(since))
		require.Equal(t, http.StatusOK, status, "%s: %s", name, body)
	}
}

func TestAttentionPaginatesPastLongApprovalIDs(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 3*attentionCursorMaxBytes)
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("long"), attentionWaitingTask("short")})
	f.appendApproval("long", map[string]any{"approvalID": long, "taskUID": "uid-long"})
	f.appendApproval("short", map[string]any{"approvalID": "short-approval", "taskUID": "uid-short"})

	seen := map[string]bool{}
	path := "/api/v1/approvals?namespace=default&status=pending&limit=1"
	for pages := 0; ; pages++ {
		require.Less(t, pages, 3)
		page := f.list(path)
		for _, item := range page.Items {
			seen[item.Approval.ID] = true
		}
		if page.Metadata.Continue == "" {
			break
		}
		require.LessOrEqual(t, len(page.Metadata.Continue), attentionCursorMaxBytes)
		path = "/api/v1/approvals?namespace=default&status=pending&limit=1&continue=" + url.QueryEscape(page.Metadata.Continue)
	}
	require.True(t, seen[long], "the item keeps the full approval ID for decisions")
	require.True(t, seen["short-approval"])
}

func TestAttentionRequesterOnlyApproveRule(t *testing.T) {
	t.Parallel()
	task := attentionWaitingTask("delegated")
	task.Spec.RequestedBy = &corev1alpha1.RequestedBy{Issuer: "https://issuer.example", Subject: "requester"}
	task.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2, Backend: corev1alpha1.AgentExecutionBackendRuntimePool, Agent: &corev1alpha1.AgentExecutionAgentRef{
		Identity: &corev1alpha1.AgentExecutionIdentityRef{ActsForRequester: true},
	}}
	plain := attentionWaitingTask("plain")
	f := newAttentionFixture(t, []client.Object{task, plain})
	f.appendApproval("delegated", map[string]any{"approvalID": "delegated-approval", "action": "write"})
	f.appendApproval("plain", map[string]any{"approvalID": "plain-approval", "action": "write"})

	capabilities := func() map[string][2]*bool {
		out := map[string][2]*bool{}
		for _, item := range f.list("/api/v1/approvals?namespace=default").Items {
			out[item.Task.Name] = [2]*bool{item.Approval.CanApprove, item.Approval.CanDecline}
		}
		return out
	}

	f.user = &UserInfo{Username: "bob", AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: "bob"}
	got := capabilities()
	require.False(t, *got["delegated"][0])
	require.True(t, *got["delegated"][1])
	require.True(t, *got["plain"][0])

	f.user = &UserInfo{Username: "requester", AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: "requester"}
	got = capabilities()
	require.True(t, *got["delegated"][0])
	require.True(t, *got["delegated"][1])

	f.user = &UserInfo{Username: "system:serviceaccount:default:ops", AuthType: AuthTypeTokenReview}
	got = capabilities()
	require.False(t, *got["delegated"][0])
	require.True(t, *got["delegated"][1])
	require.True(t, *got["plain"][0])
}

func TestAttentionTokenReviewAuthorization(t *testing.T) {
	t.Parallel()
	task := attentionWaitingTask("waiting")
	f := newAttentionFixture(t, []client.Object{task})
	f.appendApproval("waiting", map[string]any{"approvalID": "approval-1", "action": "write"})
	f.user = &UserInfo{Username: "system:serviceaccount:default:viewer", AuthType: AuthTypeTokenReview}

	t.Run("route denial reads nothing", func(t *testing.T) {
		f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) { return false, nil }
		for _, path := range []string{"/api/v1/attention?namespace=default", "/api/v1/approvals?namespace=default"} {
			before := f.events.readStreams()["waiting"]
			status, body := f.get(path)
			require.Equal(t, http.StatusForbidden, status, body)
			require.Equal(t, before, f.events.readStreams()["waiting"])
		}
	})

	t.Run("list without decision grants", func(t *testing.T) {
		f.sars = nil
		f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) {
			return attrs.Resource == "tasks" && attrs.Verb == "list", nil
		}
		item := f.list("/api/v1/approvals?namespace=default").Items[0]
		require.False(t, *item.Approval.CanApprove)
		require.False(t, *item.Approval.CanDecline)
		sars := f.recordedSARs()
		require.Equal(t, authorizationv1.ResourceAttributes{Namespace: "default", Verb: "list", Group: corev1alpha1.GroupVersion.Group, Resource: "tasks"}, sars[0])
		require.Equal(t, authorizationv1.ResourceAttributes{
			Namespace: "default", Verb: "update", Group: corev1alpha1.GroupVersion.Group, Resource: "tasks", Subresource: "approvals", Name: "waiting",
		}, sars[1], "decision hints use the decision route's named check")
	})

	t.Run("review errors are unknown", func(t *testing.T) {
		f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) {
			if attrs.Verb == "list" {
				return true, nil
			}
			return false, errors.New("authorizer unavailable")
		}
		item := f.list("/api/v1/approvals?namespace=default").Items[0]
		require.Nil(t, item.Approval.CanApprove)
		require.Nil(t, item.Approval.CanDecline)
	})

	t.Run("named grants allow both", func(t *testing.T) {
		f.sar = nil
		item := f.list("/api/v1/approvals?namespace=default").Items[0]
		require.True(t, *item.Approval.CanApprove)
		require.True(t, *item.Approval.CanDecline)
	})
}

func TestAttentionCapabilityChecksAreBounded(t *testing.T) {
	t.Parallel()
	objects := make([]client.Object, 0, 3)
	for _, name := range []string{"a", "b", "c"} {
		objects = append(objects, attentionWaitingTask("waiting-"+name))
	}
	f := newAttentionFixture(t, objects)
	f.h.attentionBounds.CapabilityTasks = 2
	for _, name := range []string{"a", "b", "c"} {
		f.appendApproval("waiting-"+name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}
	f.user = &UserInfo{Username: "system:serviceaccount:default:ops", AuthType: AuthTypeTokenReview}
	response := f.list("/api/v1/approvals?namespace=default")
	require.Len(t, response.Items, 3)
	require.True(t, *response.Items[0].Approval.CanApprove)
	require.True(t, *response.Items[1].Approval.CanApprove)
	require.Nil(t, response.Items[2].Approval.CanApprove, "past the review budget the hint is unknown")
	require.Nil(t, response.Items[2].Approval.CanDecline)
	require.Len(t, f.recordedSARs(), 1+2*2, "one route check and two named checks per Task in budget")
}

func TestAttentionContextTokenAuthorization(t *testing.T) {
	t.Parallel()
	mine := attentionWaitingTask("mine")
	theirs := attentionWaitingTask("theirs")
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	f := newAttentionFixture(t, []client.Object{mine, theirs}, func(cfg *HandlersConfig) { cfg.ContextTokenAuthorization = authz })
	f.appendApproval("mine", map[string]any{"approvalID": "mine-approval", "action": "write"})
	f.appendApproval("theirs", map[string]any{"approvalID": "theirs-approval", "action": "write"})
	token := func(scopes ...string) *UserInfo {
		return &UserInfo{AuthType: AuthTypeContextToken, Issuer: "https://tts.example", Subject: "agent", ContextToken: &ContextToken{
			Scopes: scopes, TransactionContext: map[string]any{"namespace": "default", "taskName": "mine"},
		}}
	}

	f.user = token(ContextTokenScopeTaskGet)
	status, body := f.get("/api/v1/attention?namespace=default")
	require.Equal(t, http.StatusForbidden, status, body)
	require.Empty(t, f.events.readStreams())

	f.user = token(ContextTokenScopeTaskList, ContextTokenScopeTaskGet)
	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, []string{"approval/mine"}, attentionKinds(response.Items))
	require.False(t, *response.Items[0].Approval.CanApprove, "no Task update scope")
	require.False(t, *response.Items[0].Approval.CanDecline)
	require.Zero(t, f.events.readStreams()["theirs"], "a Task outside the token context is never read")

	f.user = token(ContextTokenScopeTaskList)
	response = f.list("/api/v1/attention?namespace=default")
	require.Empty(t, response.Items, "approval detail needs the Task read scope")
	require.Zero(t, f.events.readStreams()["theirs"])

	f.user = token(ContextTokenScopeTaskList, ContextTokenScopeTaskGet, defaultTaskUpdateScope)
	response = f.list("/api/v1/attention?namespace=default")
	require.True(t, *response.Items[0].Approval.CanApprove)
	require.True(t, *response.Items[0].Approval.CanDecline)
}

func TestAttentionReportsPartialApprovalCoverage(t *testing.T) {
	t.Parallel()
	failed := attentionTask("failed", string(corev1alpha1.TaskPhaseFailed))
	failed.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	f := newAttentionFixture(t, []client.Object{failed, attentionWaitingTask("waiting")}, func(cfg *HandlersConfig) {
		cfg.ContextTokenAuthorization = authz
	})
	f.appendApproval("waiting", map[string]any{"approvalID": "waiting-approval", "action": "write"})
	f.user = &UserInfo{AuthType: AuthTypeContextToken, Issuer: "https://tts.example", Subject: "agent", ContextToken: &ContextToken{
		Scopes: []string{ContextTokenScopeTaskList}, TransactionContext: map[string]any{"namespace": "default"},
	}}

	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourcePartial, response.Sources.Approvals)
	require.Equal(t, []string{"failed/failed"}, attentionKinds(response.Items), "non-approval items are still returned")
	for _, item := range response.Items {
		require.Nil(t, item.Approval)
	}
	require.False(t, response.Incomplete, "an authorization skip is not a scan bound")
	require.Empty(t, f.events.readStreams(), "an unreadable Task's approval history is never read")

	_, body := f.get("/api/v1/attention?namespace=default")
	require.NotContains(t, body, "waiting-approval")

	inbox := f.list("/api/v1/approvals?namespace=default")
	require.Equal(t, attentionSourcePartial, inbox.Sources.Approvals)
	require.Empty(t, inbox.Items)

	f.user.ContextToken.Scopes = append(f.user.ContextToken.Scopes, ContextTokenScopeTaskGet)
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceIncluded, response.Sources.Approvals)
	require.Equal(t, []string{"approval/waiting", "failed/failed"}, attentionKinds(response.Items))

	f.user.ContextToken.Scopes = []string{ContextTokenScopeTaskList}
	f.h.executionEventStore = nil
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceUnavailable, response.Sources.Approvals, "unavailable takes precedence over partial")
}

func TestAttentionGatewayOwnedTasks(t *testing.T) {
	t.Parallel()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "ns-uid"}}
	gateway := &gatewayv1alpha1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "chat", UID: "gw-uid"}}
	owned := attentionWaitingTask("owned")
	owned.Spec.RequestedBy = &corev1alpha1.RequestedBy{Issuer: "gateway.orka.ai/default/ns-uid/chat/gw-uid", Subject: "user"}
	f := newAttentionFixture(t, []client.Object{namespace, gateway, owned})
	f.appendApproval("owned", map[string]any{"approvalID": "owned-approval", "action": "write"})
	f.user = &UserInfo{Username: "system:serviceaccount:default:ops", AuthType: AuthTypeTokenReview}

	f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) { return attrs.Resource != "gateways", nil }
	response := f.list("/api/v1/attention?namespace=default")
	require.Empty(t, response.Items)
	require.Zero(t, f.events.readStreams()["owned"], "an unreadable Gateway Task's stream is never read")

	f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) {
		return attrs.Resource != "gateways" || attrs.Verb == "get", nil
	}
	response = f.list("/api/v1/attention?namespace=default")
	require.Len(t, response.Items, 1)
	require.False(t, *response.Items[0].Approval.CanApprove, "deciding needs Gateway update")
	require.False(t, *response.Items[0].Approval.CanDecline)

	f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) {
		if attrs.Resource == "gateways" && attrs.Verb == "update" {
			return false, errors.New("access review unavailable")
		}
		return true, nil
	}
	response = f.list("/api/v1/attention?namespace=default")
	require.Len(t, response.Items, 1)
	require.Nil(t, response.Items[0].Approval.CanApprove, "a failed Gateway review is unknown, not a denial")
	require.Nil(t, response.Items[0].Approval.CanDecline)

	f.sar = nil
	response = f.list("/api/v1/attention?namespace=default")
	require.True(t, *response.Items[0].Approval.CanDecline)
}

func TestAttentionRejectsWrongNamespace(t *testing.T) {
	t.Parallel()
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("waiting")}, func(cfg *HandlersConfig) {
		cfg.EnforceNamespaceIsolation = true
	})
	f.user = &UserInfo{Username: "alice", AuthType: AuthTypeOIDC, Namespace: "team-a"}
	for _, path := range []string{"/api/v1/attention?namespace=default", "/api/v1/approvals?namespace=default"} {
		status, body := f.get(path)
		require.Equal(t, http.StatusForbidden, status, body)
	}
	require.Empty(t, f.events.readStreams())

	watched := newAttentionFixture(t, nil, func(cfg *HandlersConfig) { cfg.WatchNamespace = "default" })
	status, _ := watched.get("/api/v1/attention?namespace=other")
	require.Equal(t, http.StatusForbidden, status)
}

func TestAttentionReportsIncompleteScans(t *testing.T) {
	t.Parallel()
	objects := make([]client.Object, 0, 3)
	for _, name := range []string{"a", "b", "c"} {
		objects = append(objects, attentionWaitingTask("waiting-"+name))
	}
	f := newAttentionFixture(t, objects)
	for _, name := range []string{"a", "b", "c"} {
		f.appendApproval("waiting-"+name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}

	complete := f.list("/api/v1/approvals?namespace=default")
	require.False(t, complete.Incomplete)
	require.Len(t, complete.Items, 3)

	f.h.attentionBounds = attentionBounds{ApprovalCandidates: 2}
	response := f.list("/api/v1/approvals?namespace=default")
	require.True(t, response.Incomplete)
	require.Equal(t, []string{attentionIncompleteApprovalCandidateLimit}, response.IncompleteReasons)
	require.Len(t, response.Items, 2)

	f.h.attentionBounds = attentionBounds{TaskScan: 1}
	response = f.list("/api/v1/approvals?namespace=default")
	require.Equal(t, []string{attentionIncompleteTaskScanLimit}, response.IncompleteReasons)
	require.Len(t, response.Items, 1)

	f.appendApproval("waiting-a", map[string]any{"approvalID": "approval-a2", "action": "write"})
	f.h.attentionBounds = attentionBounds{ApprovalEvents: 1}
	response = f.list("/api/v1/approvals?namespace=default")
	require.Equal(t, []string{attentionIncompleteApprovalEventLimit}, response.IncompleteReasons)
	require.Equal(t, []string{"approval/waiting-b", "approval/waiting-c"}, attentionKinds(response.Items),
		"a stream past its bound is left out, never derived from a prefix")
}

func TestAttentionApprovalEventReadsStopAtBudget(t *testing.T) {
	t.Parallel()
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("busy")})
	for i := range 50 {
		f.appendApproval("busy", map[string]any{"approvalID": fmt.Sprintf("approval-%d", i), "action": "write"})
	}
	f.h.attentionBounds = attentionBounds{ApprovalEvents: 5}
	response := f.list("/api/v1/approvals?namespace=default")
	require.Equal(t, []string{attentionIncompleteApprovalEventLimit}, response.IncompleteReasons)
	require.Empty(t, response.Items)
	require.LessOrEqual(t, f.events.returnedEvents("busy"), 6)

	f.h.attentionBounds = attentionBounds{ApprovalEvents: 50}
	response = f.list("/api/v1/approvals?namespace=default")
	require.False(t, response.Incomplete, "a stream exactly at its budget is complete")
	require.Len(t, response.Items, 50)
}

func TestAttentionHonorsCancellation(t *testing.T) {
	t.Parallel()
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("waiting")})
	f.appendApproval("waiting", map[string]any{"approvalID": "approval-1", "action": "write"})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.SetContext(ctx)
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	app.Get("/api/v1/attention", f.h.ListAttention)
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/attention?namespace=default", nil))
	require.NoError(t, err)
	require.NotEqual(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, f.events.readStreams())
}

type attentionStreamReadStore struct {
	*attentionCountingEventStore
	read     func(stream string) error
	inflight atomic.Int32
	peak     atomic.Int32
}

func (s *attentionStreamReadStore) ListExecutionEvents(ctx context.Context, filter store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	current := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		peak := s.peak.Load()
		if current <= peak || s.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	if err := s.read(filter.StreamID); err != nil {
		return nil, err
	}
	return s.attentionCountingEventStore.ListExecutionEvents(ctx, filter)
}

func attentionWaitingFixture(t *testing.T, count int) (*attentionFixture, []string) {
	t.Helper()
	objects := make([]client.Object, 0, count)
	names := make([]string, 0, count)
	for i := range count {
		names = append(names, fmt.Sprintf("waiting-%02d", i))
		objects = append(objects, attentionWaitingTask(names[i]))
	}
	f := newAttentionFixture(t, objects)
	for _, name := range names {
		f.appendApproval(name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}
	return f, names
}

func TestAttentionReadsApprovalStreamsConcurrentlyWithinTheWorkerBound(t *testing.T) {
	t.Parallel()
	f, names := attentionWaitingFixture(t, 3*attentionApprovalFetchWorkers)
	reference := f.list("/api/v1/approvals?namespace=default")
	require.Len(t, reference.Items, len(names))

	full := make(chan struct{})
	var once sync.Once
	reads := &attentionStreamReadStore{attentionCountingEventStore: f.events}
	reads.read = func(string) error {
		if reads.inflight.Load() >= attentionApprovalFetchWorkers {
			once.Do(func() { close(full) })
		}
		select {
		case <-full:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("approval streams were read one at a time")
		}
	}
	f.h.executionEventStore = reads
	resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/approvals?namespace=default", nil),
		fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var concurrent AttentionResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&concurrent))
	require.Equal(t, attentionKinds(reference.Items), attentionKinds(concurrent.Items))
	require.EqualValues(t, attentionApprovalFetchWorkers, reads.peak.Load())
}

func TestAttentionReportsTheEarliestFailingApprovalStream(t *testing.T) {
	t.Parallel()
	f, names := attentionWaitingFixture(t, 4)
	laterFailed := make(chan struct{})
	reads := &attentionStreamReadStore{attentionCountingEventStore: f.events}
	reads.read = func(stream string) error {
		switch stream {
		case names[1]:
			select {
			case <-laterFailed:
			case <-time.After(500 * time.Millisecond):
			}
			return errors.New("the earlier stream failed last")
		case names[3]:
			defer close(laterFailed)
			return store.ErrUnavailable
		default:
			return nil
		}
	}
	f.h.executionEventStore = reads
	resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/approvals?namespace=default", nil),
		fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, "the failure of the first Task in scan order is the one reported")
}

func TestAttentionApprovalReadPanicStaysOnItsRequest(t *testing.T) {
	t.Parallel()
	f, names := attentionWaitingFixture(t, 4)
	reads := &attentionStreamReadStore{attentionCountingEventStore: f.events}
	reads.read = func(stream string) error {
		if stream == names[2] {
			panic("approval stream read panicked")
		}
		return nil
	}
	f.h.executionEventStore = reads
	app := fiber.New()
	app.Use(recover.New())
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	app.Get("/api/v1/approvals", f.h.ListPendingApprovals)
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/approvals?namespace=default", nil))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestAttentionMonitorItemsAreAuthorizedSeparately(t *testing.T) {
	t.Parallel()
	var db *sql.DB
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "repo"}}
	failed := attentionTask("failed", string(corev1alpha1.TaskPhaseFailed))
	failed.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	f := newAttentionFixture(t, []client.Object{monitor, failed}, withAttentionMonitorStore(t, &db))
	ctx := context.Background()
	for _, action := range []store.WorkAction{
		{ID: "blocked-new", MonitorNamespace: "default", MonitorName: "repo", TargetKind: "pull_request", TargetNumber: 7, DesiredAction: "review", Status: store.RepositoryMonitorWorkActionStatusBlocked, BlockedReason: "review_blocked", Error: attentionFreeText},
		{ID: "blocked-dup", MonitorNamespace: "default", MonitorName: "repo", TargetKind: "pull_request", TargetNumber: 7, DesiredAction: "repair", Status: store.RepositoryMonitorWorkActionStatusBlocked, BlockedReason: attentionFreeText},
		{ID: "blocked-old", MonitorNamespace: "default", MonitorName: "repo", TargetKind: "issue", TargetNumber: 3, DesiredAction: "triage", Status: store.RepositoryMonitorWorkActionStatusBlocked, BlockedReason: "command_blocked"},
		{ID: "blocked-orphan", MonitorNamespace: "default", MonitorName: "deleted", TargetKind: "issue", TargetNumber: 4, Status: store.RepositoryMonitorWorkActionStatusBlocked},
		{ID: "running", MonitorNamespace: "default", MonitorName: "repo", TargetKind: "issue", TargetNumber: 5, Status: store.RepositoryMonitorWorkActionStatusRunning},
	} {
		require.NoError(t, f.h.repositoryMonitorStore.CreateWorkAction(ctx, &action))
	}
	_, err := db.ExecContext(ctx, `UPDATE work_actions SET updated_at = ? WHERE id = 'blocked-dup'`, time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE work_actions SET updated_at = ? WHERE id = 'blocked-old'`, time.Now().UTC().Add(-48*time.Hour))
	require.NoError(t, err)

	f.user = &UserInfo{Username: "system:serviceaccount:default:ops", AuthType: AuthTypeTokenReview}
	f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) {
		return attrs.Resource != "monitorworkactions", nil
	}
	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceForbidden, response.Sources.Monitors)
	require.Equal(t, []string{"failed/failed"}, attentionKinds(response.Items))

	f.sar = nil
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceIncluded, response.Sources.Monitors)
	require.Equal(t, []string{"failed/failed", "monitorBlocked/repo"}, attentionKinds(response.Items))
	item := response.Items[1]
	require.Equal(t, "blocked-new", item.Monitor.ActionID)
	require.Equal(t, "review_blocked", item.Reason)
	require.Equal(t, "Monitor review blocked on pull_request #7", item.Summary)

	f.h.attentionBounds = attentionBounds{MonitorActions: 1}
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, []string{attentionIncompleteMonitorActionLimit}, response.IncompleteReasons)

	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	f.h.attentionBounds = attentionBounds{}
	f.h.contextTokenAuthorization = authz
	f.user = &UserInfo{AuthType: AuthTypeContextToken, ContextToken: &ContextToken{Scopes: []string{ContextTokenScopeTaskList, ContextTokenScopeTaskGet}}}
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceForbidden, response.Sources.Monitors, "monitor items need the monitor read scope")
	f.user.ContextToken.Scopes = append(f.user.ContextToken.Scopes, ContextTokenScopeMonitorsRead)
	response = f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceIncluded, response.Sources.Monitors)
	require.Contains(t, attentionKinds(response.Items), "monitorBlocked/repo")
}

func TestAttentionSafeIdentifiersAndCodes(t *testing.T) {
	t.Parallel()
	require.Equal(t, "github.create_pr", attentionSafeIdentifier(" github.create_pr "))
	require.Equal(t, "mcp:server/tool-1", attentionSafeIdentifier("mcp:server/tool-1"))
	require.Empty(t, attentionSafeIdentifier("delete everything now"))
	require.Empty(t, attentionSafeIdentifier("_hidden"))
	require.Empty(t, attentionSafeIdentifier("a\u200bb"))
	require.Empty(t, attentionSafeIdentifier(strings.Repeat("x", attentionIdentifierMaxBytes+1)))
	require.Empty(t, attentionSafeCode("Free text"))
	require.Equal(t, "run_signal_failed", attentionSafeCode("run_signal_failed"))
}

func TestAttentionWithoutEventStorage(t *testing.T) {
	t.Parallel()
	failed := attentionTask("failed", string(corev1alpha1.TaskPhaseFailed))
	failed.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	f := newAttentionFixture(t, []client.Object{failed, attentionWaitingTask("waiting")}, func(cfg *HandlersConfig) {
		cfg.ExecutionEventStore = nil
	})
	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, attentionSourceUnavailable, response.Sources.Approvals)
	require.Equal(t, []string{"failed/failed"}, attentionKinds(response.Items))
	status, body := f.get("/api/v1/approvals?namespace=default")
	require.Equal(t, http.StatusNotImplemented, status, body)
}

func TestAttentionOutcomeUnknownUsesLatestExecutionTransition(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	recent := attentionTask("recent-unknown", string(corev1alpha1.TaskPhaseFailed))
	recent.Status.CompletionTime = &metav1.Time{Time: now.Add(-48 * time.Hour)}
	recent.Status.Execution = &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateOutcomeUnknown, Outcome: corev1alpha1.TaskExecutionOutcomeOutcomeUnknown,
		LastTransitionTime: &metav1.Time{Time: now.Add(-10 * time.Minute)},
	}
	stale := attentionTask("stale-unknown", string(corev1alpha1.TaskPhaseFailed))
	stale.Status.CompletionTime = &metav1.Time{Time: now.Add(-48 * time.Hour)}
	stale.Status.Execution = &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateOutcomeUnknown, Outcome: corev1alpha1.TaskExecutionOutcomeOutcomeUnknown,
		LastTransitionTime: &metav1.Time{Time: now.Add(-47 * time.Hour)},
	}

	f := newAttentionFixture(t, []client.Object{recent, stale})
	response := f.list("/api/v1/attention?namespace=default")
	require.Equal(t, []string{"outcomeUnknown/recent-unknown"}, attentionKinds(response.Items))
}

func (f *attentionFixture) keepApprovalReads() *time.Time {
	now := time.Now()
	reads := newAttentionApprovalReadCache()
	reads.now = func() time.Time { return now }
	f.h.attentionApprovalReads = reads
	return &now
}

func TestAttentionApprovalReadsAreReusedUntilTheTaskChanges(t *testing.T) {
	t.Parallel()
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("decided"), attentionWaitingTask("expired"), attentionWaitingTask("waiting")})
	clock := f.keepApprovalReads()
	for _, name := range []string{"decided", "expired", "waiting"} {
		f.appendApproval(name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}
	all := []string{"approval/decided", "approval/expired", "approval/waiting"}

	require.Equal(t, all, attentionKinds(f.list("/api/v1/approvals?namespace=default").Items))
	require.Equal(t, map[string]int{"decided": 1, "expired": 1, "waiting": 1}, f.events.readStreams())
	require.Equal(t, all, attentionKinds(f.list("/api/v1/attention?namespace=default").Items))
	require.Equal(t, all[:2], attentionKinds(f.list("/api/v1/approvals?namespace=default&limit=2").Items))
	require.Equal(t, map[string]int{"decided": 1, "expired": 1, "waiting": 1}, f.events.readStreams(),
		"later pages and the other list reuse the first read")

	decide := fiber.New()
	decide.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	decide.Post("/api/v1/tasks/:id/approvals/:approvalID/decision", f.h.DecideTaskApproval)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/decided/approvals/approval-decided/decision?namespace=default",
		strings.NewReader(`{"decision":"decline"}`))
	request.Header.Set("Content-Type", "application/json")
	resp, err := decide.Test(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, map[string]int{"decided": 2, "expired": 1, "waiting": 1}, f.events.readStreams(), "the decision reads its own stream")
	require.Equal(t, all[1:], attentionKinds(f.list("/api/v1/approvals?namespace=default").Items),
		"a decision changes the Task, so its stream is read again at once")
	require.Equal(t, map[string]int{"decided": 3, "expired": 1, "waiting": 1}, f.events.readStreams())

	f.appendDecision("expired", "approval-expired", events.ExecutionEventTypeApprovalExpired)
	require.Equal(t, all[1:], attentionKinds(f.list("/api/v1/approvals?namespace=default").Items),
		"a change that leaves the Task untouched shows once the read is too old")
	*clock = clock.Add(attentionApprovalReadTTL)
	require.Equal(t, all[2:], attentionKinds(f.list("/api/v1/approvals?namespace=default").Items))
	require.Equal(t, map[string]int{"decided": 4, "expired": 2, "waiting": 2}, f.events.readStreams())
}

func TestAttentionApprovalReadsStayBehindEachCallersChecks(t *testing.T) {
	t.Parallel()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "ns-uid"}}
	gateway := &gatewayv1alpha1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "chat", UID: "gw-uid"}}
	owned := attentionWaitingTask("owned")
	owned.Spec.RequestedBy = &corev1alpha1.RequestedBy{Issuer: "gateway.orka.ai/default/ns-uid/chat/gw-uid", Subject: "user"}
	authz, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	f := newAttentionFixture(t, []client.Object{namespace, gateway, owned, attentionWaitingTask("mine"), attentionWaitingTask("theirs")},
		func(cfg *HandlersConfig) { cfg.ContextTokenAuthorization = authz })
	for _, name := range []string{"owned", "mine", "theirs"} {
		f.appendApproval(name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}
	admin := f.user
	scoped := &UserInfo{AuthType: AuthTypeContextToken, Issuer: "https://tts.example", Subject: "agent", ContextToken: &ContextToken{
		Scopes: []string{ContextTokenScopeTaskList, ContextTokenScopeTaskGet}, TransactionContext: map[string]any{"namespace": "default", "taskName": "mine"},
	}}
	listOnly := &UserInfo{AuthType: AuthTypeContextToken, Issuer: "https://tts.example", Subject: "agent", ContextToken: &ContextToken{
		Scopes: []string{ContextTokenScopeTaskList}, TransactionContext: map[string]any{"namespace": "default"},
	}}
	noGateway := &UserInfo{Username: "system:serviceaccount:default:ops", AuthType: AuthTypeTokenReview}
	f.sar = func(attrs authorizationv1.ResourceAttributes) (bool, error) { return attrs.Resource != "gateways", nil }
	callers := []*UserInfo{scoped, listOnly, noGateway}
	answer := func(user *UserInfo) AttentionResponse {
		f.user = user
		response := f.list("/api/v1/attention?namespace=default")
		response.GeneratedAt, response.Since = time.Time{}, nil
		return response
	}

	cold := make([]AttentionResponse, 0, len(callers))
	for _, caller := range callers {
		cold = append(cold, answer(caller))
	}
	require.Equal(t, []string{"approval/mine"}, attentionKinds(cold[0].Items))
	require.Empty(t, cold[1].Items)
	require.Equal(t, attentionSourcePartial, cold[1].Sources.Approvals)
	require.Equal(t, []string{"approval/mine", "approval/theirs"}, attentionKinds(cold[2].Items))

	f.keepApprovalReads()
	require.Equal(t, []string{"approval/owned", "approval/mine", "approval/theirs"}, attentionKinds(answer(admin).Items))
	warmed := f.events.readStreams()
	for i, caller := range callers {
		require.Equal(t, cold[i], answer(caller), "a caller sees what it saw before another caller's reads were kept")
	}
	require.Equal(t, warmed, f.events.readStreams(), "kept reads serve only the Tasks each caller passed its checks for")
}

func TestAttentionFailedApprovalReadsAreNotKept(t *testing.T) {
	t.Parallel()
	f, names := attentionWaitingFixture(t, 4)
	f.keepApprovalReads()
	var failing atomic.Value
	failing.Store("error")
	reads := &attentionStreamReadStore{attentionCountingEventStore: f.events}
	reads.read = func(stream string) error {
		if stream != names[2] {
			return nil
		}
		switch failing.Load() {
		case "error":
			return store.ErrUnavailable
		case "panic":
			panic("approval stream read panicked")
		}
		return nil
	}
	f.h.executionEventStore = reads
	app := fiber.New()
	app.Use(recover.New())
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	app.Get("/api/v1/approvals", f.h.ListPendingApprovals)
	answer := func() (int, int) {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/approvals?namespace=default", nil))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var response AttentionResponse
		_ = json.NewDecoder(resp.Body).Decode(&response)
		return resp.StatusCode, len(response.Items)
	}

	status, _ := answer()
	require.Equal(t, http.StatusServiceUnavailable, status)
	failing.Store("panic")
	status, _ = answer()
	require.Equal(t, http.StatusInternalServerError, status)
	require.Zero(t, f.events.readStreams()[names[2]])
	failing.Store("")
	status, items := answer()
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, len(names), items, "the stream that failed is read again, not answered from a kept failure")
	settled := f.events.readStreams()
	require.Equal(t, 1, settled[names[2]])
	status, items = answer()
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, len(names), items)
	require.Equal(t, settled, f.events.readStreams())

	cancelled := fiber.New()
	cancelled.Use(func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.SetContext(ctx)
		c.Locals(UserInfoContextKey, f.user)
		return c.Next()
	})
	cancelled.Get("/api/v1/approvals", f.h.ListPendingApprovals)
	resp, err := cancelled.Test(httptest.NewRequest(http.MethodGet, "/api/v1/approvals?namespace=default", nil))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.NotEqual(t, http.StatusOK, resp.StatusCode, "a cancelled request is not answered from kept reads")
}

func TestAttentionApprovalReadCacheIsBounded(t *testing.T) {
	t.Parallel()
	now := time.Now()
	reads := newAttentionApprovalReadCache()
	reads.now = func() time.Time { return now }
	reads.maxEntries = 2
	key := func(name string) attentionApprovalReadKey {
		return attentionApprovalReadKey{namespace: "default", name: name, uid: "uid-" + name, resourceVersion: "1", maxEvents: 10}
	}
	stream := func(content string) []store.ExecutionEvent {
		return []store.ExecutionEvent{{ID: content, Content: json.RawMessage(content)}}
	}
	kept := func(k attentionApprovalReadKey) bool {
		_, _, _, ok := reads.get(k)
		return ok
	}

	for _, name := range []string{"a", "b", "c"} {
		reads.put(key(name), stream(name), true, 0)
	}
	require.False(t, kept(key("a")), "the oldest read gives way to the entry bound")
	require.True(t, kept(key("b")))
	listed, complete, _, ok := reads.get(key("c"))
	require.True(t, ok)
	require.True(t, complete)
	require.Equal(t, stream("c"), listed)

	reads.put(key("c"), nil, false, 0)
	_, complete, _, ok = reads.get(key("c"))
	require.True(t, ok)
	require.False(t, complete, "a stream past its event budget is kept as incomplete")
	require.Len(t, reads.entries, 2)

	changed := key("c")
	changed.resourceVersion = "2"
	require.False(t, kept(changed), "a changed Task misses")
	wider := key("c")
	wider.maxEvents = 20
	require.False(t, kept(wider), "another event budget misses")
	unversioned := key("d")
	unversioned.resourceVersion = ""
	reads.put(unversioned, stream("d"), true, 0)
	require.False(t, kept(unversioned), "a Task without a resource version is not kept")

	reads.maxEntries = 10
	reads.maxBytes = reads.bytes + attentionApprovalReadBytes(stream("e"))
	reads.put(key("e"), stream("e"), true, 0)
	require.True(t, kept(key("b")))
	reads.put(key("f"), stream("f"), true, 0)
	require.False(t, kept(key("b")), "the oldest reads give way to the byte bound")
	require.True(t, kept(key("f")))
	require.LessOrEqual(t, reads.bytes, reads.maxBytes)
	reads.put(key("g"), stream(strings.Repeat("g", reads.maxBytes)), true, 0)
	require.False(t, kept(key("g")), "a read larger than the whole budget is not kept")
	require.True(t, kept(key("f")))

	now = now.Add(attentionApprovalReadTTL)
	require.False(t, kept(key("f")), "a read expires")
	require.Empty(t, reads.entries)
	require.Zero(t, reads.order.Len())
	require.Zero(t, reads.bytes)

	var off *attentionApprovalReadCache
	off.put(key("a"), stream("a"), true, 0)
	_, _, _, ok = off.get(key("a"))
	off.forget("default", "a")
	require.False(t, ok)
}

func TestAttentionConcurrentRefreshesShareApprovalReads(t *testing.T) {
	t.Parallel()
	f, names := attentionWaitingFixture(t, 3*attentionApprovalFetchWorkers)
	f.keepApprovalReads()
	reference := f.list("/api/v1/approvals?namespace=default")
	require.Len(t, reference.Items, len(names))

	const callers = 8
	failures := make(chan string, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			for _, path := range []string{"/api/v1/approvals?namespace=default", "/api/v1/attention?namespace=default&board=true"} {
				resp, err := f.app.Test(httptest.NewRequest(http.MethodGet, path, nil), fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
				if err != nil {
					failures <- err.Error()
					return
				}
				var response AttentionResponse
				err = json.NewDecoder(resp.Body).Decode(&response)
				_ = resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || len(response.Items) != len(names) {
					failures <- fmt.Sprintf("%s: status %d, %d items, %v", path, resp.StatusCode, len(response.Items), err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	for _, name := range names {
		require.Equal(t, 1, f.events.readStreams()[name], "%s is read once inside the window", name)
	}
}

func TestAttentionApprovalReadsAreForgottenWhenADecisionLands(t *testing.T) {
	t.Parallel()
	now := time.Now()
	reads := newAttentionApprovalReadCache()
	reads.now = func() time.Time { return now }
	key := func(namespace, name string) attentionApprovalReadKey {
		return attentionApprovalReadKey{namespace: namespace, name: name, uid: "uid-" + name, resourceVersion: "1", maxEvents: 10}
	}
	stream := []store.ExecutionEvent{{ID: "requested"}}
	_, _, generation, ok := reads.get(key("default", "decided"))
	require.False(t, ok)
	for _, k := range []attentionApprovalReadKey{key("default", "decided"), key("default", "other"), key("elsewhere", "decided")} {
		reads.put(k, stream, true, generation)
	}

	_, _, inFlight, ok := reads.get(key("default", "late"))
	require.False(t, ok)
	reads.forget("default", "decided")
	_, _, _, ok = reads.get(key("default", "decided"))
	require.False(t, ok, "a decided Task is read again even while the cache still holds its old resource version")
	_, _, _, ok = reads.get(key("default", "other"))
	require.True(t, ok)
	_, _, _, ok = reads.get(key("elsewhere", "decided"))
	require.True(t, ok, "a Task of the same name in another namespace is kept")

	reads.put(key("default", "late"), stream, true, inFlight)
	_, _, _, ok = reads.get(key("default", "late"))
	require.False(t, ok, "a read that started before the decision is not kept")
	_, _, current, _ := reads.get(key("default", "decided"))
	reads.put(key("default", "decided"), stream, true, current)
	_, _, _, ok = reads.get(key("default", "decided"))
	require.True(t, ok, "a read that started after the decision is kept")
}

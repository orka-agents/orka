/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/approvals"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/outboundaccess"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/store/storetest"
	"github.com/orka-agents/orka/internal/usage"
)

const (
	teammateTestSecret = "private-reply-text"
	teammateTestTurn   = "turn-task"
	teammateTestUID    = "turn-uid"
	teammateTestPlain  = "plain-task"
)

type fakeTeammateTurnVerifier struct {
	mu    sync.Mutex
	turns []TeammateTurn
	allow func(call int) (bool, error)
}

func (v *fakeTeammateTurnVerifier) VerifyTeammateTurnOwner(_ context.Context, caller *UserInfo, turn TeammateTurn) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.turns = append(v.turns, turn)
	if v.allow != nil {
		return v.allow(len(v.turns))
	}
	return caller.Subject == "alice", nil
}

func markTeammateTurn(task *corev1alpha1.Task) *corev1alpha1.Task {
	task.Labels = map[string]string{teammateTaskLabel: "helper"}
	task.Annotations = map[string]string{teammateEntryAnnotation: "entry-1"}
	task.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: teammateOwnerKind, Name: "helper", UID: "teammate-uid",
	}}
	return task
}

func teammateTestTask(name, uid string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: teammateTestSecret,
			AgentRef: &corev1alpha1.AgentReference{Name: "helper-agent"},
		},
		Status: corev1alpha1.TaskStatus{
			Phase: corev1alpha1.TaskPhaseRunning, Message: teammateTestSecret,
			ResultRef: &corev1alpha1.ResultReference{Available: true},
			Conditions: []metav1.Condition{{
				Type: controller.ConditionTypeWaitingForApproval, Status: metav1.ConditionTrue, Reason: "ApprovalPending",
				Message: teammateTestSecret, LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

type teammatePrivacyFixture struct {
	t        *testing.T
	h        *Handlers
	app      *fiber.App
	kube     client.Client
	events   *storetest.FakeExecutionEventStore
	verifier *fakeTeammateTurnVerifier
	caller   *UserInfo
}

func newTeammatePrivacyFixture(t *testing.T) *teammatePrivacyFixture {
	t.Helper()
	turn, plain := markTeammateTurn(teammateTestTask(teammateTestTurn, teammateTestUID)), teammateTestTask(teammateTestPlain, "plain-uid")
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	ss := testStorageClient(sqlite.NewStore(db, ":memory:"))
	f := &teammatePrivacyFixture{
		t: t, events: storetest.NewFakeExecutionEventStore(), verifier: &fakeTeammateTurnVerifier{}, app: fiber.New(),
		kube: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(turn, plain).Build(),
	}
	f.h = NewHandlers(HandlersConfig{
		Client: f.kube, SessionStore: ss, ResultStore: ss, ArtifactStore: ss, ExecutionEventStore: f.events, TeammateTurns: f.verifier,
	})
	f.app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, f.caller)
		return c.Next()
	})
	private := f.h.ahpTaskPrivate
	f.app.Get("/tasks", f.h.ListTasks)
	f.app.Get("/tasks/:id", private(f.h.GetTask))
	f.app.Delete("/tasks/:id", private(f.h.DeleteTask))
	f.app.Post("/tasks/:id/cancel", private(f.h.CancelTask))
	f.app.Get("/tasks/:id/logs", private(f.h.GetTaskLogs))
	f.app.Get("/tasks/:id/events", private(f.h.ListTaskEvents))
	f.app.Get("/tasks/:id/stream", private(f.h.StreamTaskEvents))
	f.app.Get("/tasks/:id/trace", private(f.h.GetTaskTrace))
	f.app.Get("/tasks/:id/approvals", private(f.h.ListTaskApprovals))
	f.app.Post("/tasks/:id/approvals/:approvalID/decision", private(f.h.DecideTaskApproval))
	f.app.Post("/tasks/:id/fork", private(f.h.ForkTask))
	f.app.Get("/tasks/:id/result", private(f.h.GetTaskResult))
	f.app.Get("/tasks/:id/plan", private(f.h.GetTaskPlan))
	f.app.Get("/tasks/:id/children", private(f.h.GetTaskChildren))
	f.app.Get("/tasks/:id/artifacts", private(f.h.ListTaskArtifacts))
	f.app.Get("/tasks/:id/artifacts/:filename", private(f.h.DownloadTaskArtifact))
	f.app.Get("/audit", f.h.ListAgentIdentityAudit)
	return f
}

func (f *teammatePrivacyFixture) call(method, path, body string) (int, string) {
	f.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := f.app.Test(request)
	require.NoError(f.t, err)
	defer response.Body.Close() //nolint:errcheck
	raw, err := io.ReadAll(response.Body)
	require.NoError(f.t, err)
	return response.StatusCode, string(raw)
}

func (f *teammatePrivacyFixture) record(task, eventType string, content map[string]any) {
	f.t.Helper()
	raw, err := json.Marshal(content)
	require.NoError(f.t, err)
	_, err = f.events.AppendExecutionEvent(f.t.Context(), &store.ExecutionEvent{
		Namespace: "default", StreamType: store.ExecutionEventStreamTypeTask, StreamID: task, TaskName: task,
		Type: eventType, Severity: events.ExecutionEventSeverityInfo, Summary: teammateTestSecret, Content: raw, ContentText: teammateTestSecret,
	})
	require.NoError(f.t, err)
}

func (f *teammatePrivacyFixture) requestApproval(task, uid string) {
	f.t.Helper()
	f.record(task, events.ExecutionEventTypeApprovalRequested, map[string]any{
		"approvalID": "approval-1", "taskUID": uid, "action": teammateTestSecret, "riskSummary": teammateTestSecret,
		"targetTool": "teammate_read", "targetArgsPreview": map[string]string{"query": teammateTestSecret},
	})
}

func teammateTestServiceAccount() *UserInfo {
	return &UserInfo{AuthType: AuthTypeTokenReview, Username: "system:serviceaccount:orka-system:operator", Issuer: "https://issuer.example", Subject: "alice"}
}

func teammateTestContextToken() *UserInfo {
	return &UserInfo{
		AuthType: AuthTypeContextToken, Issuer: "https://issuer.example", Subject: "alice", Username: "alice",
		ContextToken: &ContextToken{Issuer: "https://issuer.example", Subject: "alice"},
	}
}

func TestTeammateTurnSignalsHideWithoutProvingOwnership(t *testing.T) {
	t.Parallel()
	base := func(mutate func(*corev1alpha1.Task)) *corev1alpha1.Task {
		task := teammateTestTask("task", "uid")
		mutate(task)
		return task
	}
	owner := func(apiVersion, kind string) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: "helper", UID: "teammate-uid"}
	}
	for _, test := range []struct {
		name     string
		task     *corev1alpha1.Task
		turn     bool
		verified bool
	}{
		{name: "ordinary", task: base(func(*corev1alpha1.Task) {})},
		{name: "owner of another kind", task: base(func(task *corev1alpha1.Task) {
			task.OwnerReferences = []metav1.OwnerReference{owner("core.orka.ai/v1alpha1", "Agent")}
		})},
		{name: "same kind in another group", task: base(func(task *corev1alpha1.Task) {
			task.OwnerReferences = []metav1.OwnerReference{owner("other.example/v1", teammateOwnerKind)}
		})},
		{name: "label only", turn: true, task: base(func(task *corev1alpha1.Task) { task.Labels = map[string]string{teammateTaskLabel: ""} })},
		{name: "annotation only", turn: true, task: base(func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{teammateEntryAnnotation: "entry-1"}
		})},
		{name: "owner reference only", turn: true, task: base(func(task *corev1alpha1.Task) {
			task.OwnerReferences = []metav1.OwnerReference{owner("core.orka.ai/v1beta1", teammateOwnerKind)}
		})},
		{name: "two Teammate owners", turn: true, task: base(func(task *corev1alpha1.Task) {
			markTeammateTurn(task)
			task.OwnerReferences = append(task.OwnerReferences, owner("core.orka.ai/v1alpha1", teammateOwnerKind))
		})},
		{name: "unbound Task", turn: true, task: base(func(task *corev1alpha1.Task) {
			markTeammateTurn(task)
			task.UID = ""
		})},
		{name: "complete provenance", turn: true, verified: true, task: base(func(task *corev1alpha1.Task) { markTeammateTurn(task) })},
	} {
		t.Run(test.name, func(t *testing.T) {
			verifier := &fakeTeammateTurnVerifier{}
			h := &Handlers{teammateTurns: verifier}
			require.Equal(t, test.turn, teammateTurnTask(test.task))
			require.Equal(t, test.turn && !test.verified, h.teammateTaskHidden(t.Context(), oidcUser("alice"), test.task))
			if !test.verified {
				require.Empty(t, verifier.turns)
				return
			}
			require.Equal(t, []TeammateTurn{{
				Namespace: "default", TaskName: "task", TaskUID: "uid", TeammateName: "helper", TeammateUID: "teammate-uid", EntryID: "entry-1",
			}}, verifier.turns)
		})
	}
}

func TestTeammateTurnRoutesReturnNotFoundToEveryoneElse(t *testing.T) {
	t.Parallel()
	disabled := func(f *teammatePrivacyFixture) { f.h.teammateTurns = nil }
	failing := func(f *teammatePrivacyFixture) {
		f.verifier.allow = func(int) (bool, error) { return true, errors.New("store unavailable") }
	}
	for _, test := range []struct {
		name    string
		caller  *UserInfo
		prepare func(*teammatePrivacyFixture)
		asked   bool
	}{
		{name: "another person", caller: oidcUser("bob"), asked: true},
		{name: "service account with the owner's subject", caller: teammateTestServiceAccount()},
		{name: "context token with the owner's subject", caller: teammateTestContextToken()},
		{name: "person without an issuer", caller: &UserInfo{AuthType: AuthTypeOIDC, Subject: "alice"}},
		{name: "owner while Teammates are disabled", caller: oidcUser("alice"), prepare: disabled},
		{name: "owner while verification fails", caller: oidcUser("alice"), prepare: failing, asked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTeammatePrivacyFixture(t)
			f.requestApproval(teammateTestTurn, teammateTestUID)
			f.caller = test.caller
			if test.prepare != nil {
				test.prepare(f)
			}
			for _, route := range []struct{ method, path, body string }{
				{http.MethodGet, "", ""}, {http.MethodGet, "/logs", ""}, {http.MethodGet, "/events", ""}, {http.MethodGet, "/stream", ""},
				{http.MethodGet, "/trace", ""}, {http.MethodGet, "/approvals", ""}, {http.MethodGet, "/result", ""}, {http.MethodGet, "/plan", ""},
				{http.MethodGet, "/children", ""}, {http.MethodGet, "/artifacts", ""}, {http.MethodGet, "/artifacts/report.txt", ""},
				{http.MethodPost, "/approvals/approval-1/decision", `{"decision":"approve","reason":"because"}`},
				{http.MethodPost, "/cancel", `{"reason":"because"}`}, {http.MethodPost, "/fork", `{}`}, {http.MethodDelete, "", ""},
			} {
				status, body := f.call(route.method, "/tasks/"+teammateTestTurn+route.path, route.body)
				require.Equal(t, http.StatusNotFound, status, "%s %s: %s", route.method, route.path, body)
				require.NotContains(t, body, teammateTestSecret, route.path)
				require.NotContains(t, body, "eammate", route.path)
			}
			for _, view := range []string{"full", "summary"} {
				status, body := f.call(http.MethodGet, "/tasks?view="+view, "")
				require.Equal(t, http.StatusOK, status, body)
				require.NotContains(t, body, teammateTestTurn)
				require.Contains(t, body, teammateTestPlain)
			}
			status, body := f.call(http.MethodGet, "/tasks/"+teammateTestPlain, "")
			require.Equal(t, http.StatusOK, status, body)
			require.Contains(t, body, teammateTestSecret, "an ordinary Task is unchanged")
			require.Equal(t, test.asked, len(f.verifier.turns) > 0)

			current := &corev1alpha1.Task{}
			require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: teammateTestTurn}, current))
			require.NotContains(t, current.Annotations, labels.AnnotationCancelRequested)
			listed, err := approvals.ListEvents(t.Context(), f.events, "default", teammateTestTurn)
			require.NoError(t, err)
			require.Len(t, listed, 1, "a refused decision is not recorded")
		})
	}
}

func TestTeammateTurnOwnerSeesOnlyOperationalMetadata(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	f.caller = oidcUser("alice")
	status, body := f.call(http.MethodGet, "/tasks/"+teammateTestTurn, "")
	require.Equal(t, http.StatusOK, status, body)
	require.NotContains(t, body, teammateTestSecret)
	var task corev1alpha1.Task
	require.NoError(t, json.Unmarshal([]byte(body), &task))
	require.EqualValues(t, teammateTestUID, task.UID)
	require.Equal(t, corev1alpha1.TaskPhaseRunning, task.Status.Phase)
	require.Equal(t, "helper-agent", task.Spec.AgentRef.Name)
	require.Len(t, task.Status.Conditions, 1)
	require.Equal(t, "ApprovalPending", task.Status.Conditions[0].Reason)
	require.Nil(t, task.Status.ResultRef)

	for _, view := range []string{"full", "summary"} {
		status, body = f.call(http.MethodGet, "/tasks?search=turn&view="+view, "")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, teammateTestTurn)
		require.NotContains(t, body, teammateTestSecret)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/logs"}, {http.MethodGet, "/result"}, {http.MethodGet, "/plan"}, {http.MethodGet, "/trace"},
		{http.MethodGet, "/artifacts"}, {http.MethodGet, "/artifacts/report.txt"}, {http.MethodPost, "/fork"}, {http.MethodDelete, ""},
	} {
		status, body = f.call(route.method, "/tasks/"+teammateTestTurn+route.path, "")
		require.Equal(t, http.StatusForbidden, status, "%s %s: %s", route.method, route.path, body)
		require.Contains(t, body, "messages route")
	}
	current := &corev1alpha1.Task{}
	require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: teammateTestTurn}, current))
	require.Equal(t, teammateTestSecret, current.Spec.Prompt, "projection leaves the stored Task alone")
}

func TestTeammateTurnListsLeaveNoTraceInCountsSearchOrCursors(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	last := teammateTestTask("zz-last", "last-uid")
	require.NoError(t, f.kube.Create(t.Context(), last))
	total := func(caller *UserInfo) int {
		f.caller = caller
		status, body := f.call(http.MethodGet, "/tasks?view=counts", "")
		require.Equal(t, http.StatusOK, status, body)
		var response taskListCountsResponse
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		return response.Counts.Total
	}
	require.Equal(t, 3, total(oidcUser("alice")))
	require.Equal(t, 2, total(oidcUser("bob")))
	require.Equal(t, 2, total(teammateTestServiceAccount()))

	f.caller = oidcUser("bob")
	for _, query := range []string{"search=turn", "labelSelector=orka.ai%2Fteammate", "limit=0&search=turn"} {
		status, body := f.call(http.MethodGet, "/tasks?"+query, "")
		require.Equal(t, http.StatusOK, status, body)
		require.NotContains(t, body, teammateTestTurn, query)
	}
	for _, sortMode := range []string{taskListSortName, taskListSortNewest} {
		var names []string
		token := ""
		for range 4 {
			path := "/tasks?limit=1&sort=" + sortMode
			if token != "" {
				path += "&continue=" + token
			}
			status, body := f.call(http.MethodGet, path, "")
			require.Equal(t, http.StatusOK, status, body)
			var page struct {
				Items    []corev1alpha1.Task `json:"items"`
				Metadata ListMeta            `json:"metadata"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &page))
			for i := range page.Items {
				names = append(names, page.Items[i].Name)
			}
			if token = page.Metadata.Continue; token == "" {
				break
			}
			cursor, err := decodeTaskListCursor(token, sortMode, "default")
			require.NoError(t, err)
			require.NotEqual(t, teammateTestTurn, cursor.Name)
		}
		require.ElementsMatch(t, []string{teammateTestPlain, "zz-last"}, names, sortMode)
	}
}

func TestTeammateTurnEventsCarryOnlyStateAndCounters(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	configureShortTaskEventStream(f.h)
	for _, name := range []string{teammateTestTurn, teammateTestPlain} {
		f.record(name, events.ExecutionEventTypeModelRequestCompleted, map[string]any{
			"model": "model-a", "inputTokens": 5, "outputTokens": 7, "stopReason": teammateTestSecret, "text": teammateTestSecret,
		})
		f.record(name, events.ExecutionEventTypeTaskSucceeded, map[string]any{"result": teammateTestSecret})
	}
	f.caller = oidcUser("alice")
	status, body := f.call(http.MethodGet, "/tasks/"+teammateTestTurn+"/events", "")
	require.Equal(t, http.StatusOK, status, body)
	require.NotContains(t, body, teammateTestSecret)
	var listed ListExecutionEventsResponse
	require.NoError(t, json.Unmarshal([]byte(body), &listed))
	require.Len(t, listed.Events, 2)
	require.Equal(t, "model-a", listed.Events[0].Model)
	require.Equal(t, 5, listed.Events[0].InputTokens)
	require.Equal(t, 7, listed.Events[0].OutputTokens)

	stream := doStreamRequest(t, f.app, "/tasks/"+teammateTestTurn+"/stream?live=true")
	require.Contains(t, stream, events.ExecutionEventTypeTaskSucceeded)
	require.Contains(t, stream, "event: stream_complete")
	require.NotContains(t, stream, teammateTestSecret)

	for _, path := range []string{"/events", "/stream"} {
		require.Contains(t, doStreamRequest(t, f.app, "/tasks/"+teammateTestPlain+path), teammateTestSecret, "ordinary events are unchanged")
	}
}

func TestTeammateTurnStreamStopsWhenOwnershipIsRevoked(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	configureShortTaskEventStream(f.h)
	f.record(teammateTestTurn, events.ExecutionEventTypeTaskStarted, map[string]any{})
	f.caller = oidcUser("alice")
	f.verifier.allow = func(call int) (bool, error) { return call <= 2, nil }
	stream := doStreamRequest(t, f.app, "/tasks/"+teammateTestTurn+"/stream")
	require.NotContains(t, stream, "event: execution_event")
	require.Contains(t, stream, "event: stream_complete")
}

func TestTeammateTurnApprovalsOmitContentAndRefuseReasons(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	f.requestApproval(teammateTestTurn, teammateTestUID)
	f.requestApproval(teammateTestPlain, "plain-uid")
	f.caller = oidcUser("alice")
	status, body := f.call(http.MethodGet, "/tasks/"+teammateTestTurn+"/approvals", "")
	require.Equal(t, http.StatusOK, status, body)
	require.NotContains(t, body, teammateTestSecret)
	require.Contains(t, body, "teammate_read")
	status, body = f.call(http.MethodGet, "/tasks/"+teammateTestPlain+"/approvals", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, teammateTestSecret)

	path := "/approvals/approval-1/decision"
	status, body = f.call(http.MethodPost, "/tasks/"+teammateTestTurn+path, `{"decision":"approve","reason":"because"}`)
	require.Equal(t, http.StatusBadRequest, status, body)
	status, body = f.call(http.MethodPost, "/tasks/"+teammateTestTurn+path, `{"decision":"approve"}`)
	require.Equal(t, http.StatusOK, status, body)
	require.NotContains(t, body, teammateTestSecret)
	var decided approvals.Approval
	require.NoError(t, json.Unmarshal([]byte(body), &decided))
	require.Equal(t, approvals.StatusApproved, decided.Status)

	f.caller = oidcUser("bob")
	status, body = f.call(http.MethodPost, "/tasks/"+teammateTestPlain+path, `{"decision":"decline","reason":"not now"}`)
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, "not now", "ordinary approvals keep their reason")
}

func TestDecideTaskApprovalAsProtectsTeammateTurns(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		caller   *UserInfo
		disabled bool
		status   int
		want     string
	}{
		{name: "owner", caller: oidcUser("alice"), want: approvals.StatusApproved},
		{name: "another person", caller: oidcUser("bob"), status: fiber.StatusNotFound, want: approvals.StatusPending},
		{name: "context token with the owner's subject", caller: teammateTestContextToken(), status: fiber.StatusNotFound, want: approvals.StatusPending},
		{name: "owner while Teammates are disabled", caller: oidcUser("alice"), disabled: true, status: fiber.StatusNotFound, want: approvals.StatusPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPermissionApprovalFixture(t, approvals.KindPermission, time.Now().UTC().Add(time.Minute))
			current := &corev1alpha1.Task{}
			require.NoError(t, f.handlers.client.Get(t.Context(), client.ObjectKeyFromObject(f.task), current))
			markTeammateTurn(current).Annotations[labels.AnnotationRequestedBySource] = labels.RequestedBySourceAPI
			require.NoError(t, f.handlers.client.Update(t.Context(), current))
			if !test.disabled {
				f.handlers.teammateTurns = &fakeTeammateTurnVerifier{}
			}
			err := f.handlers.DecideTaskApprovalAs(t.Context(), test.caller, f.task.Namespace, f.task.Name, permissionApprovalTestID, true)
			if test.status == 0 {
				require.NoError(t, err)
			} else {
				requireFiberStatus(t, err, test.status)
			}
			require.Equal(t, test.want, f.status(t))
		})
	}
}

func TestTeammateTurnCancellationKeepsReasonsAndSessionsOut(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	f.caller = oidcUser("alice")
	turn, plain := markTeammateTurn(teammateTestTask(teammateTestTurn, teammateTestUID)), teammateTestTask(teammateTestPlain, "plain-uid")
	for _, task := range []*corev1alpha1.Task{turn, plain} {
		task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "team-session"}
	}
	f.app.Get("/selected", func(c fiber.Ctx) error {
		selected, err := f.h.authorizedSessionTasks(c, []corev1alpha1.Task{*turn, *plain}, "default", "team-session", false, "")
		if err != nil {
			return err
		}
		names := []string{}
		for _, task := range selected {
			names = append(names, task.Name)
		}
		return c.JSON(names)
	})
	status, body := f.call(http.MethodGet, "/selected", "")
	require.Equal(t, http.StatusOK, status, body)
	require.JSONEq(t, `["`+teammateTestPlain+`"]`, body)

	status, body = f.call(http.MethodPost, "/tasks/"+teammateTestTurn+"/cancel", `{"reason":"because"}`)
	require.Equal(t, http.StatusBadRequest, status, body)
	status, body = f.call(http.MethodPost, "/tasks/"+teammateTestTurn+"/cancel", "")
	require.Equal(t, http.StatusOK, status, body)
	current := &corev1alpha1.Task{}
	require.NoError(t, f.kube.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: teammateTestTurn}, current))
	require.Equal(t, teammateTurnCancelMessage, current.Annotations[labels.AnnotationCancelRequested])
}

func TestTeammateTurnChildrenAreFiltered(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	parent := map[string]string{labels.LabelParentTask: labels.SelectorValue(teammateTestPlain)}
	child, ordinary := markTeammateTurn(teammateTestTask("turn-child", "turn-child-uid")), teammateTestTask("ordinary-child", "ordinary-child-uid")
	child.Labels, ordinary.Labels = parent, parent
	require.NoError(t, f.kube.Create(t.Context(), child))
	require.NoError(t, f.kube.Create(t.Context(), ordinary))
	for _, test := range []struct {
		caller  *UserInfo
		visible bool
	}{{oidcUser("alice"), true}, {oidcUser("bob"), false}, {teammateTestServiceAccount(), false}} {
		f.caller = test.caller
		status, body := f.call(http.MethodGet, "/tasks/"+teammateTestPlain+"/children", "")
		require.Equal(t, http.StatusOK, status, body)
		var response struct {
			Items []corev1alpha1.Task `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		prompts := map[string]string{}
		for i := range response.Items {
			prompts[response.Items[i].Name] = response.Items[i].Spec.Prompt
		}
		want := map[string]string{"ordinary-child": teammateTestSecret}
		if test.visible {
			want["turn-child"] = ""
		}
		require.Equal(t, want, prompts)
	}
}

func TestTeammateTurnIdentityAuditIsOwnerOnly(t *testing.T) {
	t.Parallel()
	f := newTeammatePrivacyFixture(t)
	buffer := outboundaccess.NewAgentIdentityAuditBuffer(10)
	for _, uid := range []string{teammateTestUID, "plain-uid"} {
		buffer.Record(outboundaccess.AgentIdentityAuditRecord{
			Timestamp: time.Now().UTC(), Event: "agent_identity_use", Outcome: "issued", Mode: "Self",
			PolicyNamespace: "default", PolicyName: "policy", Tool: "tool", TaskUID: uid,
		})
	}
	f.h.agentIdentityAudit = buffer
	for _, test := range []struct {
		caller *UserInfo
		status int
	}{{oidcUser("alice"), http.StatusOK}, {oidcUser("bob"), http.StatusNotFound}, {teammateTestServiceAccount(), http.StatusNotFound}} {
		f.caller = test.caller
		status, body := f.call(http.MethodGet, "/audit?task="+teammateTestTurn, "")
		require.Equal(t, test.status, status, body)
		status, body = f.call(http.MethodGet, "/audit", "")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, "plain-uid")
		require.Equal(t, test.status == http.StatusOK, strings.Contains(body, teammateTestUID))
	}
}

func TestTeammateTurnAttentionIsOwnerOnly(t *testing.T) {
	t.Parallel()
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("plain"), markTeammateTurn(attentionWaitingTask("turn"))},
		func(cfg *HandlersConfig) { cfg.TeammateTurns = &fakeTeammateTurnVerifier{} })
	for _, name := range []string{"plain", "turn"} {
		f.appendApproval(name, map[string]any{"approvalID": "approval-" + name, "action": "write"})
	}
	for _, path := range []string{"/api/v1/attention?namespace=default", "/api/v1/approvals?namespace=default"} {
		f.user = oidcUser("alice")
		require.ElementsMatch(t, []string{"approval/plain", "approval/turn"}, attentionKinds(f.list(path).Items))
		f.user = oidcUser("bob")
		require.Equal(t, []string{"approval/plain"}, attentionKinds(f.list(path).Items))
	}
}

func TestExternalToolExecutorProtectsTeammateTurns(t *testing.T) {
	clientset, _ := externalToolReviews(t, func(authorizationv1.SubjectAccessReviewSpec) (runtime.Object, error) {
		return externalToolReview(true), nil
	})
	turn, plain := markTeammateTurn(teammateTestTask(teammateTestTurn, teammateTestUID)), teammateTestTask(teammateTestPlain, "plain-uid")
	turn.Namespace, plain.Namespace = externalToolNamespace, externalToolNamespace
	executor, backend, results, _ := newExternalToolExecutor(clientset, turn, plain)
	person := oidcUser("alice")
	person.Namespace = externalToolNamespace
	for _, caller := range []*UserInfo{externalToolUser(), person} {
		executor.userInfo = caller
		for _, tool := range []string{"check_task_progress", "fetch_task_output", "cancel_task"} {
			result := executeExternalTool(t, executor, tool, `{"name":"`+teammateTestTurn+`","namespace":"tool-target"}`)
			require.False(t, result.Success, "%s reached a Teammate turn", tool)
			require.NotContains(t, result.Error, teammateTestSecret)
		}
		result := executeExternalTool(t, executor, "list_tasks", `{"namespace":"tool-target"}`)
		data, err := json.Marshal(result.Data)
		require.NoError(t, err)
		require.True(t, result.Success, result.Error)
		require.NotContains(t, string(data), teammateTestTurn)
		require.Contains(t, string(data), teammateTestPlain)
	}
	require.Zero(t, backend.writes)
	require.Zero(t, results.reads)
}

func TestTeammateTurnUsageIsOwnerOnly(t *testing.T) {
	t.Parallel()
	data := usageLoadData(1)
	at := data.Works[0].StartedAt
	data.Tasks = append(data.Tasks, store.UsageTask{
		Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: teammateTestUID, TaskName: teammateTestTurn, Phase: "Succeeded", StartedAt: at,
	})
	data.Observations = append(data.Observations, store.UsageObservation{
		Namespace: "default", NamespaceUID: "namespace-uid", TaskUID: teammateTestUID, ID: "turn-call", CounterID: "turn-call",
		Scope: store.UsageScopeCall, Source: store.UsageSourceProvider, Model: "model", InputTokens: new(int64(7654)), OutputTokens: new(int64(0)),
		Complete: true, Status: store.UsageStatusCompleted, ObservedAt: at,
	})
	h := newUsageLoadHarness(&usageCountingStore{data: data})
	h.handlers.teammateTurns = &fakeTeammateTurnVerifier{}
	require.NoError(t, h.handlers.client.Create(t.Context(), markTeammateTurn(teammateTestTask(teammateTestTurn, teammateTestUID))))
	for caller, visible := range map[string]bool{"person:alice": true, "person:bob": false, usageHarnessOperator: false} {
		body := h.get(t, caller, "/usage?from=2000-01-01")

		detail := h.get(t, caller, "/usage/other/unassociated?from=2000-01-01")
		require.Equal(t, visible, usageReportHasNumber(t, detail, 7654), caller)
		require.Equal(t, visible, strings.Contains(detail, teammateTestUID), caller)
		require.Equal(t, visible, usageReportHasNumber(t, body, 7674), caller)
		if !visible {
			require.NotContains(t, body, teammateTestUID, caller)
		}
		var report usage.Report
		require.NoError(t, json.Unmarshal([]byte(body), &report))
		require.Len(t, report.Works, 1, "ordinary work stays visible")
	}
}

func TestTeammateStreamCallerKeepsTheVerifiedIdentity(t *testing.T) {
	t.Parallel()
	require.Nil(t, teammateStreamCaller(nil))
	for _, personal := range []bool{true, false} {
		request := &UserInfo{AuthType: AuthTypeOIDC, Issuer: testTeammateIssuer, Subject: testTeammateSubject}
		request.personalSignIn = personal
		want := *request
		caller := teammateStreamCaller(request)
		require.Equal(t, &want, caller)
		*request = UserInfo{}
		require.Equal(t, &want, caller)
	}
}

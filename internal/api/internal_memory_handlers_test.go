/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type internalMemoryRoute struct {
	method, path, body string
}

var internalMemoryRouteMatrix = []internalMemoryRoute{
	{http.MethodGet, "/internal/v1/memories/default", ""},
	{http.MethodPost, "/internal/v1/memories/default", `{"content":"written without review"}`},
	{http.MethodGet, "/internal/v1/memories/default/protected", ""},
	{http.MethodPut, "/internal/v1/memories/default/protected", `{"content":"edited without review"}`},
	{http.MethodDelete, "/internal/v1/memories/default/protected", ""},
	{http.MethodPost, "/internal/v1/memories/default/protected/disable", `{}`},
	{http.MethodPost, "/internal/v1/memories/default/protected/enable", `{}`},
	{http.MethodGet, "/internal/v1/memory-proposals/default", ""},
	{http.MethodPost, "/internal/v1/memory-proposals/default", `{"title":"proposed","content":"proposed"}`},
	{http.MethodGet, "/internal/v1/memory-proposals/default/protected", ""},
	{http.MethodPost, "/internal/v1/memory-proposals/default/protected/review", `{"status":"accepted"}`},
	{http.MethodPost, "/internal/v1/memory-proposals/default/protected/apply", `{}`},
	{http.MethodPost, "/internal/v1/memory-proposals/default/protected/archive", `{}`},
}

func TestInternalMemoryRoutesServeOnlyWorkerReadsAndProposals(t *testing.T) {
	t.Parallel()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	backing := testStorageClient(sqlite.NewStore(db, ":memory:"))
	server := NewServer(fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build(), nil, ServerConfig{
		MemoryStore: backing, MemoryProposalStore: backing,
	})
	var routes []string
	for _, route := range server.app.GetRoutes(true) {
		if route.Method == http.MethodHead {
			continue
		}
		if strings.HasPrefix(route.Path, "/internal/v1/memories") || strings.HasPrefix(route.Path, "/internal/v1/memory-proposals") {
			routes = append(routes, route.Method+" "+route.Path)
		}
	}
	slices.Sort(routes)
	require.Equal(t, []string{
		"GET /internal/v1/memories/:namespace",
		"POST /internal/v1/memory-proposals/:namespace",
	}, routes)
}

func TestInternalMemoryRoutesRefuseServiceAccountsThatAreNotTaskWorkers(t *testing.T) {
	t.Parallel()
	for name, user := range map[string]authenticationv1.UserInfo{
		"same-namespace ServiceAccount": {Username: "system:serviceaccount:default:viewer", UID: "viewer-uid"},
		"same-namespace ServiceAccount naming a Pod that does not exist": {
			Username: "system:serviceaccount:default:viewer", UID: "viewer-uid",
			Extra: map[string]authenticationv1.ExtraValue{
				"authentication.kubernetes.io/pod-name": {"missing"},
				"authentication.kubernetes.io/pod-uid":  {"missing-uid"},
			},
		},
		"other-namespace ServiceAccount": {Username: "system:serviceaccount:other:viewer", UID: "other-uid"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newExternalAuthorizationFixture(t)
			f.user = user
			before := f.changes(t)
			for _, route := range internalMemoryRouteMatrix {
				status, body := f.request(t, route.method, route.path, route.body)
				require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed}, status,
					"%s %s: %s", route.method, route.path, body)
				if route.method+" "+route.path == "GET /internal/v1/memories/default" ||
					route.method+" "+route.path == "POST /internal/v1/memory-proposals/default" {
					require.Equal(t, http.StatusForbidden, status, "%s %s: %s", route.method, route.path, body)
				}
			}
			require.Equal(t, before, f.changes(t), "no internal memory route changes the store")
			memory, err := f.store.GetMemory(t.Context(), "default", "protected")
			require.NoError(t, err)
			require.Equal(t, "protected-content", memory.Content)
			require.False(t, memory.Disabled)
			require.False(t, memory.Deleted)
			proposal, err := f.store.GetMemoryProposal(t.Context(), "default", "protected")
			require.NoError(t, err)
			require.Equal(t, "pending", proposal.Status)
		})
	}
}

type workerMemoryFixture struct {
	app   *fiber.App
	store *storageclient.Client
}

func newWorkerMemoryFixture(t *testing.T, caller *UserInfo, phase corev1alpha1.TaskPhase) workerMemoryFixture {
	t.Helper()
	scheme := internalCallerAuthScheme(t)
	taskA := internalCallerAuthTask()
	taskA.Spec = corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, AgentRef: &corev1alpha1.AgentReference{Name: "agent-a"}}
	taskA.Status.Phase = phase
	jobA := internalCallerAuthJob(taskA, "job-a", "job-uid")
	podA := internalCallerAuthPod(taskA, "pod-a", "pod-uid", jobA)
	taskB := internalCallerAuthTaskObject("task-b", "task-b-uid", "job-b", "", "")
	taskB.Spec.AgentRef = &corev1alpha1.AgentReference{Name: "agent-b"}
	jobB := internalCallerAuthJob(taskB, "job-b", "job-b-uid")
	podB := internalCallerAuthPod(taskB, "pod-b", "pod-b-uid", jobB)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(taskA, jobA, podA, taskB, jobB, podB).Build()
	db, err := sqlite.NewDB(":memory:")
	require.NoError(t, err)
	backing := testStorageClient(sqlite.NewStore(db, ":memory:"))
	require.NoError(t, backing.CreateMemory(t.Context(), &store.Memory{ID: "mem-a", Namespace: "default", Content: "reviewed note"}))
	h := NewInternalHandlers(backing, backing, backing, backing, backing, InternalHandlersConfig{Client: k8sClient, APIReader: k8sClient,
		MemoryStore: backing, MemoryProposalStore: backing})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, caller)
		return c.Next()
	})
	app.Get("/internal/v1/memories/:namespace", h.ListMemories)
	app.Post("/internal/v1/memory-proposals/:namespace", h.CreateMemoryProposal)
	return workerMemoryFixture{app: app, store: backing}
}

func (f workerMemoryFixture) request(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.app.Test(req, testRequestConfig)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(data)
}

func (f workerMemoryFixture) proposals(t *testing.T) []store.MemoryProposal {
	t.Helper()
	proposals, err := f.store.ListMemoryProposals(t.Context(), store.MemoryProposalFilter{Namespace: "default"})
	require.NoError(t, err)
	return proposals
}

func TestInternalMemoryRoutesServeTheCallingTaskWorker(t *testing.T) {
	t.Parallel()
	f := newWorkerMemoryFixture(t, internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseRunning)

	status, body := f.request(t, http.MethodGet, "/internal/v1/memories/default", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, "reviewed note")

	status, body = f.request(t, http.MethodPost, "/internal/v1/memory-proposals/default",
		`{"type":"memory","title":"Batch calls","description":"Tags: api","content":"Batch API calls.","patch":"diff","skillName":"batching"}`)
	require.Equal(t, http.StatusCreated, status, body)
	var created store.MemoryProposal
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	stored, err := f.store.GetMemoryProposal(t.Context(), "default", created.ID)
	require.NoError(t, err)
	require.Equal(t, "default", stored.Namespace)
	require.Equal(t, "task-a", stored.TaskName)
	require.Equal(t, "agent-a", stored.AgentName)
	require.Equal(t, "memory", stored.Type)
	require.Equal(t, "Batch calls", stored.Title)
	require.Equal(t, "Tags: api", stored.Description)
	require.Equal(t, "Batch API calls.", stored.Content)
	require.Equal(t, "diff", stored.Patch)
	require.Equal(t, "batching", stored.SkillName)
	require.Equal(t, "pending", stored.Status)
}

func TestInternalMemoryProposalRecordsTheCallingWorkersIdentity(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		caller                *UserInfo
		namedTask, namedAgent string
		wantTask, wantAgent   string
	}{
		"worker of task-a naming task-b": {internalCallerAuthWorkerUser("pod-a", "pod-uid"), "task-b", "agent-b", "task-a", "agent-a"},
		"worker of task-b naming task-a": {internalCallerAuthWorkerUser("pod-b", "pod-b-uid"), "task-a", "agent-a", "task-b", "agent-b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerMemoryFixture(t, tc.caller, corev1alpha1.TaskPhaseRunning)
			status, body := f.request(t, http.MethodPost, "/internal/v1/memory-proposals/default",
				`{"id":"chosen-id","namespace":"other","taskName":"`+tc.namedTask+`","agentName":"`+tc.namedAgent+`",`+
					`"title":"Named for another Task","content":"content","createdAt":"2001-01-01T00:00:00Z"}`)
			require.Equal(t, http.StatusCreated, status, body)
			proposals := f.proposals(t)
			require.Len(t, proposals, 1)
			require.NotEqual(t, "chosen-id", proposals[0].ID)
			require.Equal(t, "default", proposals[0].Namespace)
			require.Equal(t, tc.wantTask, proposals[0].TaskName)
			require.Equal(t, tc.wantAgent, proposals[0].AgentName)
			require.NotEqual(t, 2001, proposals[0].CreatedAt.Year())
		})
	}
}

func TestInternalMemoryRoutesRefuseCallersNotBoundToAnActiveTask(t *testing.T) {
	t.Parallel()
	saWithoutPod := &UserInfo{Username: "system:serviceaccount:default:worker", Namespace: "default", AuthType: AuthTypeTokenReview}
	oidcUser := &UserInfo{Username: "alice", Namespace: "default", AuthType: AuthTypeOIDC}
	staleWorker := internalCallerAuthWorkerUser("pod-a", "old-pod-uid")
	for name, tc := range map[string]struct {
		caller *UserInfo
		phase  corev1alpha1.TaskPhase
		path   string
	}{
		"ServiceAccount without a Pod":    {saWithoutPod, corev1alpha1.TaskPhaseRunning, "default"},
		"non-ServiceAccount identity":     {oidcUser, corev1alpha1.TaskPhaseRunning, "default"},
		"stale worker Pod UID":            {staleWorker, corev1alpha1.TaskPhaseRunning, "default"},
		"worker of a finished Task":       {internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseSucceeded, "default"},
		"worker naming another namespace": {internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseRunning, "other"},
		"no identity":                     {nil, corev1alpha1.TaskPhaseRunning, "default"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerMemoryFixture(t, tc.caller, tc.phase)
			status, body := f.request(t, http.MethodGet, "/internal/v1/memories/"+tc.path, "")
			require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, status, body)
			require.NotContains(t, body, "reviewed note")
			status, body = f.request(t, http.MethodPost, "/internal/v1/memory-proposals/"+tc.path, `{"title":"t","content":"c"}`)
			require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, status, body)
			require.Empty(t, f.proposals(t))
		})
	}
}

func TestInternalMemoryProposalRefusesARevokedWorker(t *testing.T) {
	t.Parallel()
	f := newWorkerMemoryFixture(t, internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseRunning)
	require.NoError(t, f.store.RevokeTaskJob(t.Context(), store.TaskJobIdentity{Namespace: "default", TaskUID: "task-uid", JobUID: "job-uid"}))
	status, body := f.request(t, http.MethodPost, "/internal/v1/memory-proposals/default", `{"title":"t","content":"c"}`)
	require.Equal(t, http.StatusForbidden, status, body)
	require.Empty(t, f.proposals(t))
}

func TestInternalListMemoriesRefusesARevokedWorker(t *testing.T) {
	t.Parallel()
	f := newWorkerMemoryFixture(t, internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseRunning)
	status, body := f.request(t, http.MethodGet, "/internal/v1/memories/default", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, "reviewed note")
	require.NoError(t, f.store.RevokeTaskJob(t.Context(), store.TaskJobIdentity{Namespace: "default", TaskUID: "task-uid", JobUID: "job-uid"}))
	status, body = f.request(t, http.MethodGet, "/internal/v1/memories/default", "")
	require.Equal(t, http.StatusForbidden, status, body)
	require.NotContains(t, body, "reviewed note")
}

func TestInternalMemoryProposalOnlyCarriesWorkerContent(t *testing.T) {
	t.Parallel()
	f := newWorkerMemoryFixture(t, internalCallerAuthWorkerUser("pod-a", "pod-uid"), corev1alpha1.TaskPhaseRunning)
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"retire type": {`{"type":"memory_retire","title":"t","targets":[{"memoryId":"mem-a","generation":1}]}`, http.StatusForbidden},
		"merge type folded": {`{"type":" Memory_Merge ","title":"t","content":"c",` +
			`"targets":[{"memoryId":"mem-a","generation":1},{"memoryId":"mem-b","generation":1}]}`, http.StatusForbidden},
		"supersede type without targets": {`{"type":"memory_supersede","title":"t","content":"c"}`, http.StatusForbidden},
		"memory with targets":            {`{"type":"memory","title":"t","targets":[{"memoryId":"mem-a","generation":1}]}`, http.StatusForbidden},
		"memory with sources":            {`{"type":"memory","title":"t","sources":[{"sessionName":"another-session"}]}`, http.StatusForbidden},
		"accepted status":                {`{"type":"memory","title":"t","status":"accepted"}`, http.StatusBadRequest},
		"reviewer set":                   {`{"type":"memory","title":"t","reviewer":"someone"}`, http.StatusBadRequest},
		"applied by set":                 {`{"type":"memory","title":"t","appliedBy":"someone"}`, http.StatusBadRequest},
		"missing title":                  {`{"type":"memory","content":"c"}`, http.StatusBadRequest},
		"invalid body":                   {`{`, http.StatusBadRequest},
	} {
		status, body := f.request(t, http.MethodPost, "/internal/v1/memory-proposals/default", tc.body)
		require.Equal(t, tc.status, status, "%s: %s", name, body)
	}
	require.Empty(t, f.proposals(t))
	memory, err := f.store.GetMemory(t.Context(), "default", "mem-a")
	require.NoError(t, err)
	require.False(t, memory.Disabled)
	require.False(t, memory.Deleted)
}

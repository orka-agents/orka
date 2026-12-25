package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type memoryGatewayEvents struct {
	store.GatewayEventStore
	events    map[store.GatewayTaskKey]store.GatewayEvent
	batchErr  error
	singleErr error
	single    atomic.Int32
	batches   atomic.Int32
	keys      atomic.Int32
}

func (s *memoryGatewayEvents) GetGatewayEventForTask(
	_ context.Context, namespace, taskName, taskUID string,
) (*store.GatewayEvent, error) {
	s.single.Add(1)
	if s.singleErr != nil {
		return nil, s.singleErr
	}
	event, ok := s.events[store.GatewayTaskKey{Namespace: namespace, TaskName: taskName, TaskUID: taskUID}]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &event, nil
}

func (s *memoryGatewayEvents) GetGatewayEvent(context.Context, string, string) (*store.GatewayEvent, error) {
	return nil, store.ErrNotFound
}

func (s *memoryGatewayEvents) ListGatewayEventsForTasks(
	_ context.Context, keys []store.GatewayTaskKey,
) ([]store.GatewayEvent, error) {
	s.batches.Add(1)
	s.keys.Add(int32(len(keys)))
	if s.batchErr != nil {
		return nil, s.batchErr
	}
	var found []store.GatewayEvent
	for _, key := range keys {
		if event, ok := s.events[key]; ok {
			found = append(found, event)
		}
	}
	return found, nil
}

func gatewayBatchTask(name string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer, Image: "busybox"},
	}
}

func durablyOwnedGatewayEvents() *memoryGatewayEvents {
	owned := store.GatewayEvent{
		ID: "gev-durable", Namespace: "default", NamespaceUID: "namespace-uid", GatewayName: "chat",
		GatewayUID: "gateway-uid", TaskName: "durable-gateway-task", TaskUID: "durable-gateway-task-uid",
	}
	return &memoryGatewayEvents{events: map[store.GatewayTaskKey]store.GatewayEvent{
		{Namespace: owned.Namespace, TaskName: owned.TaskName, TaskUID: owned.TaskUID}: owned,
	}}
}

func listTaskNamesWithoutGatewayScope(t *testing.T, events *memoryGatewayEvents) (int, []string) {
	t.Helper()
	return listTaskNamesAs(t, events, contextScopedTestUser(ContextTokenScopeTaskList))
}

func listTaskNamesAs(t *testing.T, events *memoryGatewayEvents, user *UserInfo) (int, []string) {
	t.Helper()
	objects := append(gatewayTaskIdentityObjects("gateway-uid"), []runtime.Object{
		gatewayBatchTask("ordinary-a"), gatewayBatchTask("ordinary-b"), gatewayBatchTask("durable-gateway-task"),
	}...)
	handlers, app := setupTestHandlersWithObjects(objects...)
	handlers.gatewayEventStore = events
	cfg, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	handlers.contextTokenAuthorization = cfg
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, user)
		return c.Next()
	})
	app.Get("/tasks", handlers.ListTasks)

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tasks?namespace=default&limit=0", nil), testRequestConfig)
	require.NoError(t, err)
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	var response struct {
		Items []corev1alpha1.Task `json:"items"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&response))
	var names []string
	for _, task := range response.Items {
		names = append(names, task.Name)
	}
	return resp.StatusCode, names
}

func TestListTasksReadsGatewayOwnershipInOneBatch(t *testing.T) {
	events := durablyOwnedGatewayEvents()
	status, names := listTaskNamesWithoutGatewayScope(t, events)
	require.Equal(t, http.StatusOK, status)
	require.ElementsMatch(t, []string{"ordinary-a", "ordinary-b"}, names,
		"a Task the gateway created stays hidden although only its durable record says so")
	require.EqualValues(t, 1, events.batches.Load())
	require.Zero(t, events.single.Load(), "no Task is looked up on its own")
}

func TestListTasksReadsGatewayOwnershipOnlyForTasksTheTokenAdmits(t *testing.T) {
	events := durablyOwnedGatewayEvents()
	user := contextScopedTestUser(ContextTokenScopeTaskList)
	user.ContextToken.TransactionContext = map[string]any{"taskType": string(corev1alpha1.TaskTypeAgent)}
	status, names := listTaskNamesAs(t, events, user)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, names)
	require.Zero(t, events.keys.Load(), "no ownership is read for a Task the token refuses")
	require.Zero(t, events.single.Load())
}

func TestListTasksFallsBackToSingleLookupsWhenTheBatchFails(t *testing.T) {
	events := durablyOwnedGatewayEvents()
	events.batchErr = errors.New("the adapter does not answer")
	status, names := listTaskNamesWithoutGatewayScope(t, events)
	require.Equal(t, http.StatusOK, status)
	require.ElementsMatch(t, []string{"ordinary-a", "ordinary-b"}, names)
	require.EqualValues(t, 3, events.single.Load(), "each Task is looked up on its own, as without the batch")

	events = durablyOwnedGatewayEvents()
	events.batchErr = store.ErrUnavailable
	events.singleErr = store.ErrUnavailable
	status, _ = listTaskNamesWithoutGatewayScope(t, events)
	require.Equal(t, http.StatusServiceUnavailable, status, "a Task whose ownership cannot be read is refused")
}

func TestAttentionReadsGatewayOwnershipInOneBatch(t *testing.T) {
	f := newAttentionFixture(t, []client.Object{attentionWaitingTask("first"), attentionWaitingTask("second")})
	events := &memoryGatewayEvents{}
	f.h.gatewayEventStore = events
	f.list("/api/v1/attention?namespace=default")
	require.EqualValues(t, 1, events.batches.Load())
	require.Zero(t, events.single.Load())
}

func TestAttentionReadsGatewayOwnershipOnlyWithinItsScanBudget(t *testing.T) {
	f := newAttentionFixture(t, []client.Object{
		attentionWaitingTask("first"), attentionWaitingTask("second"), attentionWaitingTask("third"),
	})
	events := &memoryGatewayEvents{}
	f.h.gatewayEventStore = events
	f.h.attentionBounds.TaskScan = 1
	f.list("/api/v1/attention?namespace=default")
	require.EqualValues(t, 1, events.keys.Load(), "only the Task the scan reaches has its ownership read")
}

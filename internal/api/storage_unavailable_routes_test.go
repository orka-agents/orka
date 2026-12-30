package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/storetest"
)

var errTestStoreUnavailable = fmt.Errorf("adapter: %w", store.ErrUnavailable)

type unavailableEventStore struct{ store.ExecutionEventStore }

func (unavailableEventStore) GetLatestExecutionEventSeq(context.Context, string, string, string) (int64, error) {
	return 0, errTestStoreUnavailable
}

func (unavailableEventStore) ListExecutionEvents(context.Context, store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	return nil, errTestStoreUnavailable
}

type unavailableGatewayEventStore struct{ store.GatewayEventStore }

func (unavailableGatewayEventStore) GetGatewayEventForTask(context.Context, string, string, string) (*store.GatewayEvent, error) {
	return nil, errTestStoreUnavailable
}

type unavailableReadStore struct {
	store.SessionStore
	store.PlanStore
	store.TaskDataAccessStore
}

func (unavailableReadStore) GetSessionType(context.Context, string, string) (string, error) {
	return "", errTestStoreUnavailable
}

func (unavailableReadStore) GetPlan(context.Context, string, string) (*store.PlanState, error) {
	return nil, errTestStoreUnavailable
}

func TestTaskRoutesAnswerRetryableWhileStorageIsUnavailable(t *testing.T) {
	t.Parallel()
	h, _ := setupTaskEventHandlers(t, unavailableEventStore{storetest.NewFakeExecutionEventStore()}, testTask("default", "task"))
	h.sessionStore = unavailableReadStore{}
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Get("/tasks/:id/trace", h.GetTaskTrace)
	app.Post("/tasks/:id/fork", h.ForkTask)
	app.Get("/tasks/:id/approvals", h.ListTaskApprovals)
	app.Post("/tasks/:id/approvals/:approvalID/decision", h.DecideTaskApproval)
	app.Post("/sessions/:id/cancel", h.CancelSession)

	for _, tt := range []struct{ method, path, body string }{
		{http.MethodGet, "/tasks/task/trace", ""},
		{http.MethodPost, "/tasks/task/fork", `{}`},
		{http.MethodGet, "/tasks/task/approvals", ""},
		{http.MethodPost, "/tasks/task/approvals/approval/decision", `{"decision":"approve"}`},
		{http.MethodPost, "/sessions/session/cancel", `{}`},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path+"?namespace=default", strings.NewReader(tt.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close() //nolint:errcheck
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
			require.Equal(t, serviceUnavailableRetryAfterSeconds, resp.Header.Get(fiber.HeaderRetryAfter))
		})
	}
}

func TestInternalPlanReadAnswersRetryableWhileStorageIsUnavailable(t *testing.T) {
	t.Parallel()
	h, app, ss := setupTestInternalHandlers()
	h.planStore = unavailableReadStore{PlanStore: ss, TaskDataAccessStore: ss}
	app.Get("/internal/v1/plans/:namespace/:taskName", h.GetPlan)
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/internal/v1/plans/default/my-task", nil))
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestTranscriptReadAnswersRetryableWhileGatewayOwnershipIsUnavailable(t *testing.T) {
	t.Parallel()
	h, app, _ := setupTestInternalHandlers()
	h.gatewayEventStore = unavailableGatewayEventStore{}
	app.Get("/internal/v1/sessions/:namespace/:name/transcript", h.GetSessionTranscript)
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/internal/v1/sessions/default/my-session/transcript", nil))
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

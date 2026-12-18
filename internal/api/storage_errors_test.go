package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

func TestStorageFailureMapsAdapterErrors(t *testing.T) {
	unserved := wire.UnservedFamilyError{Family: "MemoryStore", Method: "GetMemory"}
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	routes := map[string]struct {
		err     error
		status  int
		message string
	}{
		"/unavailable": {storageFailure(fmt.Errorf("get result: %w", store.ErrUnavailable), "failed to get result"),
			http.StatusServiceUnavailable, "storage is temporarily unavailable"},
		"/not-ready": {storageFailure(fmt.Errorf("get plan: %w", store.ErrNotReady), "failed to get plan"),
			http.StatusServiceUnavailable, "storage is temporarily unavailable"},
		"/unserved": {storageFailure(fmt.Errorf("get memory: %w", unserved), "failed to get memory"),
			http.StatusNotImplemented, "does not serve the MemoryStore family"},
		"/unserved-raw": {fmt.Errorf("list findings: %w", wire.UnservedFamilyError{Family: "SecurityFindingStore", Method: "ListFindings"}),
			http.StatusNotImplemented, "does not serve the SecurityFindingStore family"},
		"/unserved-memory": {memoryStoreError("get memory", "memory", unserved),
			http.StatusNotImplemented, "does not serve the MemoryStore family"},
		"/outcome-unknown": {storageFailure(fmt.Errorf("save: %w", store.ErrOutcomeUnknown), "failed to save"),
			http.StatusConflict, "do not retry"},
		"/other-failure": {storageFailure(errors.New("boom"), "failed to get result: boom"),
			http.StatusInternalServerError, "failed to get result: boom"},
		"/other-incompatible": {storageFailure(fmt.Errorf("describe: %w", storagev1.ErrIncompatible), "failed to describe"),
			http.StatusInternalServerError, "failed to describe"},
	}
	for path, test := range routes {
		app.Get(path, func(fiber.Ctx) error { return test.err })
	}
	for path, test := range routes {
		response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, test.status, response.StatusCode, path)
		require.Contains(t, string(body), test.message, path)
		if test.status == http.StatusServiceUnavailable {
			require.Equal(t, serviceUnavailableRetryAfterSeconds, response.Header.Get(fiber.HeaderRetryAfter), path)
		} else {
			require.Empty(t, response.Header.Get(fiber.HeaderRetryAfter), path)
		}
	}
}

func TestStorageErrorRetryHintsRequireKnownUncommittedOutcome(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	routes := map[string]struct {
		err    error
		status int
	}{
		"/outcome-unknown": {fmt.Errorf("save result: %w", store.ErrOutcomeUnknown), http.StatusConflict},
		"/not-ready":       {fmt.Errorf("save result: %w", store.ErrNotReady), http.StatusServiceUnavailable},
		"/unavailable":     {fmt.Errorf("save result: %w", store.ErrUnavailable), http.StatusServiceUnavailable},
		"/gateway-store":   {gatewayStoreHTTPError(fmt.Errorf("retry: %w", store.ErrOutcomeUnknown), "retry delivery"), http.StatusConflict},
		"/memory-create":   {memoryStoreError("create memory", "memory", store.ErrOutcomeUnknown), http.StatusConflict},
		"/proposal-create": {memoryStoreError("create proposal", "memory proposal", store.ErrOutcomeUnknown), http.StatusConflict},
		"/failure":         {errors.New("boom"), http.StatusInternalServerError},
	}
	for path, test := range routes {
		app.Get(path, func(fiber.Ctx) error { return test.err })
	}
	for path, test := range routes {
		response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, test.status, response.StatusCode, path)
		if test.status == http.StatusServiceUnavailable {
			require.Equal(t, serviceUnavailableRetryAfterSeconds, response.Header.Get(fiber.HeaderRetryAfter), path)
		} else {
			require.Empty(t, response.Header.Get(fiber.HeaderRetryAfter), path)
		}
		if test.status == http.StatusConflict {
			require.Contains(t, string(body), "outcome is unknown; do not retry this request", path)
		}
	}
}

func TestStorageFailureAfterCommitNeverAsksForARetry(t *testing.T) {
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	routes := map[string]struct {
		err     error
		status  int
		message string
	}{
		"/unavailable": {fmt.Errorf("update finding: %w", store.ErrUnavailable), http.StatusInternalServerError, "failed to update finding"},
		"/not-ready":   {fmt.Errorf("update finding: %w", store.ErrNotReady), http.StatusInternalServerError, "failed to update finding"},
		"/outcome-unknown": {fmt.Errorf("update finding: %w", store.ErrOutcomeUnknown),
			http.StatusConflict, "do not retry"},
		"/unserved": {fmt.Errorf("update finding: %w", wire.UnservedFamilyError{Family: "SecurityFindingStore", Method: "UpsertFinding"}),
			http.StatusNotImplemented, "does not serve the SecurityFindingStore family"},
		"/failure": {errors.New("boom"), http.StatusInternalServerError, "failed to update finding"},
	}
	for path, test := range routes {
		app.Get(path, func(fiber.Ctx) error { return storageFailureAfterCommit(test.err, "failed to update finding") })
	}
	for path, test := range routes {
		response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, test.status, response.StatusCode, path)
		require.Contains(t, string(body), test.message, path)
		require.NotContains(t, string(body), "retry the request", path)
		require.Empty(t, response.Header.Get(fiber.HeaderRetryAfter), path)
	}
}

type uncertainTaskDataAccessStore struct {
	store.TaskDataAccessStore
	calls int
}

func (s *uncertainTaskDataAccessStore) WithAuthorizedTaskDataAccess(
	context.Context, string, string,
	func(context.Context) ([]store.TaskJobIdentity, error), func(context.Context) error,
) error {
	s.calls++
	return errors.Join(store.ErrOutcomeUnknown, store.ErrTaskDataCleanupChanged)
}

func TestTaskDataUnknownOutcomeTakesPriorityOverCleanupRetry(t *testing.T) {
	t.Parallel()
	backing := &uncertainTaskDataAccessStore{}
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Get("/namespaces/:namespace/messages", func(c fiber.Ctx) error {
		return withInternalTaskData(c, backing, "", func(context.Context) error { return nil }, func(context.Context) error { return nil })
	})
	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/namespaces/tenant/messages", nil))
	require.NoError(t, err)
	defer response.Body.Close() //nolint:errcheck
	require.Equal(t, http.StatusConflict, response.StatusCode)
	require.Empty(t, response.Header.Get(fiber.HeaderRetryAfter))
	require.Equal(t, 1, backing.calls, "an uncertain operation must not be reauthorized and repeated")
}

type unacceptedEventStore struct {
	*storageclient.Client
}

func (unacceptedEventStore) AppendExecutionEvent(context.Context, *store.ExecutionEvent) (*store.ExecutionEvent, error) {
	return nil, fmt.Errorf("append: %w", store.ErrNotReady)
}

func TestInternalSubmitExecutionEventAnswersServiceUnavailableWhileStorageIsNotReady(t *testing.T) {
	t.Parallel()
	eventStore := unacceptedEventStore{Client: newInternalExecutionEventStore(t)}
	app := setupOwnedInternalExecutionEventApp(t, eventStore, "task-1", "worker-pod", "worker-pod-uid")
	resp := doJSONRequest(t, app, "/internal/v1/events/default/task/task-1", map[string]any{"type": events.ExecutionEventTypeTaskStarted})
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestMemoryStoreErrorAnswersServiceUnavailableWhileStorageIsNotReady(t *testing.T) {
	t.Parallel()
	err := memoryStoreError("create memory", "memory", fmt.Errorf("create: %w", store.ErrNotReady))
	fiberErr, ok := errors.AsType[*fiber.Error](err)
	require.True(t, ok)
	require.Equal(t, fiber.StatusServiceUnavailable, fiberErr.Code)
}

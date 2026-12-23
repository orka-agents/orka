package api

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/storetest"
)

type failingOnceEventStore struct {
	store.ExecutionEventStore
	failed atomic.Bool
}

func (s *failingOnceEventStore) ListExecutionEvents(ctx context.Context, filter store.ExecutionEventFilter) ([]store.ExecutionEvent, error) {
	if s.failed.CompareAndSwap(false, true) {
		return nil, errors.New("temporarily unavailable")
	}
	return s.ExecutionEventStore.ListExecutionEvents(ctx, filter)
}

func TestTaskEventStreamDeliversEventsAfterAFailedRead(t *testing.T) {
	t.Parallel()
	eventStore := &failingOnceEventStore{ExecutionEventStore: storetest.NewFakeExecutionEventStore()}
	appendTestTaskEvent(t, eventStore, "task-1", events.ExecutionEventTypeTaskStarted)
	appendTestTaskEvent(t, eventStore, "task-1", events.ExecutionEventTypeTaskSucceeded)
	h, app := setupTaskEventHandlers(t, eventStore, testTask("default", "task-1"))
	configureShortTaskEventStream(h)
	app.Get("/api/v1/tasks/:id/stream", h.StreamTaskEvents)
	body := doStreamRequest(t, app, "/api/v1/tasks/task-1/stream?namespace=default")
	require.True(t, eventStore.failed.Load())
	require.Equal(t, []int64{1, 2}, slices.Compact(sseIDs(body)))
}

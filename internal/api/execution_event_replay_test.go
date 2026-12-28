package api

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const (
	replayTaskPath    = "/api/v1/tasks/task-replay/stream"
	replaySessionPath = "/api/v1/sessions/session-replay/stream"
)

func newEventReplayServer(tb testing.TB, count int, poll time.Duration) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "events.db")
	db, err := sqlite.NewDB(path)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = db.Close() })
	eventStore := sqlite.NewStore(db, path)
	now := time.Now().UTC()
	require.NoError(tb, eventStore.CreateSession(tb.Context(), &store.SessionRecord{
		Namespace: "default", Name: "session-replay", SessionType: "task", CreatedAt: now, UpdatedAt: now,
	}))
	for start := 1; start <= count; start += 100 {
		batch := make([]store.ExecutionEventAppend, 0, 100)
		for seq := start; seq < start+100 && seq <= count; seq++ {
			kind := events.ExecutionEventTypeToolCallCompleted
			if seq == count {
				kind = events.ExecutionEventTypeTaskSucceeded
			}
			batch = append(batch, store.ExecutionEventAppend{DedupeKey: strconv.Itoa(seq), Event: &store.ExecutionEvent{
				Namespace: "default", StreamType: events.ExecutionEventStreamTypeTask, StreamID: "task-replay", TaskName: "task-replay",
				SessionName: "session-replay", Type: kind, Severity: events.ExecutionEventSeverityInfo, Summary: strings.Repeat("output ", 100),
			}})
		}
		_, err := eventStore.AppendExecutionEventsIfAbsent(tb.Context(), batch)
		require.NoError(tb, err)
	}
	kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(testTask("default", "task-replay")).Build()
	h := NewHandlers(HandlersConfig{Client: kube, APIReader: kube, ExecutionEventStore: eventStore, SessionStore: eventStore})
	h.eventStreamPollInterval = poll
	h.eventStreamHeartbeatEvery = 50 * time.Millisecond
	app := fiber.New()
	app.Get("/api/v1/tasks/:id/stream", h.StreamTaskEvents)
	app.Get("/api/v1/sessions/:id/stream", h.StreamSessionEvents)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	go func() { _ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	tb.Cleanup(func() { _ = app.ShutdownWithTimeout(3 * time.Second) })
	return "http://" + listener.Addr().String()
}

func readEventReplay(tb testing.TB, url string, after, last int64) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(tb.Context(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s?namespace=default&after=%d", url, after), nil)
	require.NoError(tb, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(tb, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(tb, http.StatusOK, resp.StatusCode)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 1<<20)
	next := after + 1
	for next <= last && scanner.Scan() {
		id, found := strings.CutPrefix(scanner.Text(), "id: ")
		if !found {
			continue
		}
		require.Equal(tb, strconv.FormatInt(next, 10), id, "events arrive once and in order")
		next++
	}
	require.Equal(tb, last+1, next, "the stream stopped before the whole backlog arrived: %v", scanner.Err())
}

func TestEventStreamsReplayTheBacklogWithoutWaitingForAPoll(t *testing.T) {
	t.Parallel()
	const count = 2*store.MaxExecutionEventLimit + 500
	url := newEventReplayServer(t, count, time.Hour)
	for _, path := range []string{replayTaskPath, replaySessionPath} {
		for _, after := range []int64{0, 700, store.MaxExecutionEventLimit + 500} {
			t.Run(fmt.Sprintf("%s after %d", path, after), func(t *testing.T) {
				readEventReplay(t, url+path, after, count)
			})
		}
	}
}

func BenchmarkEventStreamReplay(b *testing.B) {
	for _, path := range []string{replayTaskPath, replaySessionPath} {
		for _, count := range []int{500, 3000, 10000} {
			b.Run(fmt.Sprintf("%s/%d", strings.Split(path, "/")[3], count), func(b *testing.B) {
				url := newEventReplayServer(b, count, defaultEventStreamPollInterval)
				b.ReportAllocs()
				for b.Loop() {
					readEventReplay(b, url+path, 0, int64(count))
				}
			})
		}
	}
}

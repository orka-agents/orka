package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/liveevents"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/store"
)

const (
	defaultEventStreamPollInterval   = 2 * time.Second
	defaultEventStreamHeartbeatEvery = 15 * time.Second
)

func (h *Handlers) ListTaskEvents(c fiber.Ctx) error {
	started := time.Now()
	success := false
	defer func() {
		metrics.RecordExecutionEventList("task_api", success, time.Since(started).Seconds())
	}()
	taskName := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	task, err := h.taskAccess().loadReadable(c, "listTaskEvents", namespace, taskName)
	if err != nil {
		return err
	}
	if h.executionEventStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "execution event storage not enabled")
	}

	query, err := parseExecutionEventListQuery(c)
	if err != nil {
		return err
	}
	filter := store.ExecutionEventFilter{
		Namespace:  namespace,
		StreamType: events.ExecutionEventStreamTypeTask,
		StreamID:   taskName,
		EventTypes: query.eventTypes,
		AfterSeq:   query.afterSeq,
		Limit:      query.limit,
	}
	ctx := c.Context()
	eventStore := h.executionEventStore
	var latestSeq int64
	var latestErr error
	var latestPanic any
	var latest sync.WaitGroup
	latest.Go(func() {
		defer func() { latestPanic = recover() }()
		latestSeq, latestErr = eventStore.GetLatestExecutionEventSeq(ctx, namespace, events.ExecutionEventStreamTypeTask, taskName)
	})
	listed, err := eventStore.ListExecutionEvents(ctx, filter)
	latest.Wait()
	if latestPanic != nil {
		panic(latestPanic)
	}
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list execution events: %v", err))
	}
	if latestErr != nil {
		return storageFailure(latestErr, fmt.Sprintf("failed to get latest execution event sequence: %v", latestErr))
	}
	if len(listed) > 0 {
		latestSeq = max(latestSeq, listed[len(listed)-1].Seq)
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	response := NewListExecutionEventsResponse(namespace, events.ExecutionEventStreamTypeTask, taskName, query.afterSeq, latestSeq, listed)
	if teammateTurnTask(task) {
		for i := range listed {
			response.Events[i] = teammateTurnEventResponse(listed[i])
		}
	}
	success = true
	return c.JSON(response)
}

//nolint:gocyclo // Replay, reconnect, heartbeat, terminal, and post-terminal completion are one stream state machine.
func (h *Handlers) StreamTaskEvents(c fiber.Ctx) error {
	taskName := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	task, err := h.taskAccess().loadReadable(c, "streamTaskEvents", namespace, taskName)
	if err != nil {
		return err
	}
	taskUID := string(task.UID)
	if h.executionEventStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "execution event storage not enabled")
	}

	query, err := parseExecutionEventListQuery(c)
	if err != nil {
		return err
	}
	live, err := parseExecutionEventLiveQuery(c)
	if err != nil {
		return err
	}
	intervals := h.executionEventStreamIntervals()
	streamStore := h.executionEventStore
	namespace = strings.Clone(namespace)
	taskName = strings.Clone(taskName)
	liveEvents := h.liveEvents
	writeEvent := writeExecutionEventSSEFrame
	stillOwned := func() bool { return true }
	if teammateTurnTask(task) {
		live = false
		writeEvent = writeTeammateTurnEventSSEFrame
		requestCtx, caller := context.WithoutCancel(c.Context()), teammateStreamCaller(GetUserInfo(c))
		stillOwned = func() bool { return h.teammateTurnOwned(requestCtx, caller, task) }
	}

	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("X-Accel-Buffering", "no")

	return c.SendStreamWriter(func(w *bufio.Writer) {
		ctx, cancelStream := context.WithCancel(context.Background())
		defer cancelStream()
		done := metrics.RecordExecutionEventStreamOpen("task", query.afterSeq > 0)
		defer done()
		var liveC <-chan liveevents.Event
		if live && liveEvents != nil {
			subscription := liveEvents.Subscribe(namespace, taskName)
			defer subscription.Close()
			liveC = subscription.C()
		}
		lastSeq := query.afterSeq
		terminalScanSeq := query.afterSeq
		var pendingTerminal *store.ExecutionEvent
		if query.afterSeq > 0 {
			terminalEvent, found, err := terminalExecutionEventThroughCursor(ctx, streamStore, namespace, taskName, query.afterSeq)
			if err != nil {
				metrics.RecordExecutionEventStreamError("task", "list")
				log.Error(err, "failed to find prior terminal execution event for stream", "namespace", namespace, "task", taskName)
				return
			}
			if found {
				pendingTerminal = &terminalEvent
				terminalScanSeq = max(terminalScanSeq, terminalEvent.Seq)
			}
		}
		authorizedTaskCurrent := func() (bool, bool) {
			current, err := h.taskCurrentForEventStream(ctx, namespace, taskName, taskUID)
			if err != nil {
				metrics.RecordExecutionEventStreamError("task", "list")
				log.Error(err, "failed to get task for event stream", "namespace", namespace, "task", taskName)
				return false, false
			}
			return current && stillOwned(), true
		}
		writeAvailable := func() (more, open bool) {
			listed, err := streamStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
				Namespace:  namespace,
				StreamType: events.ExecutionEventStreamTypeTask,
				StreamID:   taskName,
				EventTypes: query.eventTypes,
				AfterSeq:   lastSeq,
				Limit:      store.MaxExecutionEventLimit,
			})
			if err != nil {
				metrics.RecordExecutionEventStreamError("task", "list")
				log.Error(err, "failed to list execution events for stream", "namespace", namespace, "task", taskName)
				return false, true
			}
			nextSeq, nextTerminal := advanceTaskEventCursor(listed, lastSeq, pendingTerminal)
			nextScanSeq := terminalScanSeq
			var discovered *store.ExecutionEvent
			if nextTerminal == nil && len(listed) < store.MaxExecutionEventLimit {
				terminalEvent, found, scannedThrough, err := terminalExecutionEventForCompletion(ctx, streamStore, namespace, taskName, terminalScanSeq)
				if err != nil {
					metrics.RecordExecutionEventStreamError("task", "list")
					log.Error(err, "failed to find terminal execution event for stream", "namespace", namespace, "task", taskName)
					return false, true
				}
				nextScanSeq = max(nextScanSeq, scannedThrough)
				if found {
					discovered = &terminalEvent
				}
			}
			current, ok := authorizedTaskCurrent()
			if !ok {
				return false, true
			}
			if !current {
				writeDeletedTaskStreamComplete(w, namespace, taskName, lastSeq)
				return false, false
			}
			for _, event := range listed {
				if !writeEvent(w, event) {
					metrics.RecordExecutionEventStreamError("task", "write")
					return false, false
				}
			}
			lastSeq = nextSeq
			pendingTerminal = nextTerminal
			terminalScanSeq = nextScanSeq
			if discovered != nil {
				shouldWriteDiscoveredTerminal := len(query.eventTypes) == 0 && discovered.Seq > lastSeq
				pendingTerminal = discovered
				if shouldWriteDiscoveredTerminal {
					if !writeEvent(w, *discovered) {
						metrics.RecordExecutionEventStreamError("task", "write")
						return false, false
					}
				}
				lastSeq = max(lastSeq, discovered.Seq)
			}
			terminal := false
			wroteComplete := false
			if pendingTerminal != nil && len(listed) < store.MaxExecutionEventLimit {
				terminal = true
				if !writeExecutionEventStreamCompleteSSEFrame(w, *pendingTerminal, lastSeq) {
					metrics.RecordExecutionEventStreamError("task", "write")
					return false, false
				}
				wroteComplete = true
			}
			if len(listed) > 0 || wroteComplete {
				if err := w.Flush(); err != nil {
					metrics.RecordExecutionEventStreamError("task", "write")
					return false, false
				}
			}
			return len(listed) == store.MaxExecutionEventLimit, !terminal
		}
		more, open := writeAvailable()
		if !open {
			return
		}

		followTaskEventStream(ctx, w, taskUID, liveC, intervals, more, writeAvailable)
	})
}

func eventBacklog(more bool) <-chan struct{} {
	if !more {
		return nil
	}
	ready := make(chan struct{})
	close(ready)
	return ready
}

func parseExecutionEventLiveQuery(c fiber.Ctx) (bool, error) {
	rawLive := strings.TrimSpace(c.Query("live", ""))
	if rawLive == "" {
		return false, nil
	}
	live, err := strconv.ParseBool(rawLive)
	if err != nil {
		return false, fiber.NewError(fiber.StatusBadRequest, "live must be a boolean")
	}
	return live, nil
}

type executionEventStreamIntervals struct {
	poll      time.Duration
	heartbeat time.Duration
}

func (h *Handlers) executionEventStreamIntervals() executionEventStreamIntervals {
	pollInterval := h.eventStreamPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultEventStreamPollInterval
	}
	heartbeatEvery := h.eventStreamHeartbeatEvery
	if heartbeatEvery <= 0 {
		heartbeatEvery = defaultEventStreamHeartbeatEvery
	}
	return executionEventStreamIntervals{poll: pollInterval, heartbeat: heartbeatEvery}
}

func advanceTaskEventCursor(
	listed []store.ExecutionEvent,
	lastSeq int64,
	pendingTerminal *store.ExecutionEvent,
) (int64, *store.ExecutionEvent) {
	nextSeq := lastSeq
	nextTerminal := pendingTerminal
	for _, event := range listed {
		if event.Seq > nextSeq {
			nextSeq = event.Seq
		}
		if nextTerminal == nil && events.IsTerminalTaskEventType(event.Type) {
			terminalCopy := event
			nextTerminal = &terminalCopy
		}
	}
	return nextSeq, nextTerminal
}

func writeDeletedTaskStreamComplete(w *bufio.Writer, namespace, taskName string, lastSeq int64) {
	taskDeleted := store.ExecutionEvent{
		Namespace:  namespace,
		StreamType: events.ExecutionEventStreamTypeTask,
		StreamID:   taskName,
		Seq:        lastSeq,
		Type:       "TaskDeleted",
		Severity:   events.ExecutionEventSeverityInfo,
		TaskName:   taskName,
		Summary:    "task deleted",
	}
	if !writeExecutionEventStreamCompleteSSEFrame(w, taskDeleted, lastSeq) || w.Flush() != nil {
		metrics.RecordExecutionEventStreamError("task", "write")
	}
}

func followTaskEventStream(
	ctx context.Context,
	w *bufio.Writer,
	taskUID string,
	liveC <-chan liveevents.Event,
	intervals executionEventStreamIntervals,
	more bool,
	writeAvailable func() (more, open bool),
) {
	open := true
	poll := time.NewTicker(intervals.poll)
	defer poll.Stop()
	heartbeat := time.NewTicker(intervals.heartbeat)
	defer heartbeat.Stop()
	for open {
		select {
		case <-ctx.Done():
			return
		case <-eventBacklog(more):
			more, open = writeAvailable()
		case event, ok := <-liveC:
			if ok && event.TaskUID != taskUID {
				continue
			}
			if !writeLiveExecutionEventSSEFrame(w, event, ok) {
				metrics.RecordExecutionEventStreamError("task", "write")
				return
			}
			if !ok {
				liveC = nil
			}
		case <-poll.C:
			more, open = writeAvailable()
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				metrics.RecordExecutionEventStreamError("task", "write")
				return
			}
			if err := w.Flush(); err != nil {
				metrics.RecordExecutionEventStreamError("task", "write")
				return
			}
		}
	}
}

type LiveExecutionEventResponse struct {
	TaskUID  string                `json:"taskUID,omitempty"`
	Runtime  *harnessv2.Event      `json:"runtime,omitempty"`
	Approval *LiveApprovalResponse `json:"approval,omitempty"`
}

type LiveApprovalResponse struct {
	ID         string                       `json:"id"`
	State      string                       `json:"state"`
	ToolCallID string                       `json:"toolCallID,omitempty"`
	ToolName   string                       `json:"toolName,omitempty"`
	Title      string                       `json:"title,omitempty"`
	Options    []harnessv2.PermissionOption `json:"options,omitempty"`
	ExpiresAt  *time.Time                   `json:"expiresAt,omitempty"`
	OptionID   string                       `json:"optionID,omitempty"`
}

func writeLiveExecutionEventSSEFrame(w *bufio.Writer, event liveevents.Event, open bool) bool {
	if !open {
		if _, err := fmt.Fprint(w, "event: live_lagged\ndata: {}\n\n"); err != nil {
			return false
		}
		return w.Flush() == nil
	}
	response := LiveExecutionEventResponse{TaskUID: event.TaskUID, Runtime: event.Runtime}
	if approval := event.Approval; approval != nil {
		response.Approval = &LiveApprovalResponse{
			ID: approval.ID, State: string(approval.State), ToolCallID: approval.ToolCallID, ToolName: approval.ToolName,
			Title: approval.Title, Options: approval.Options, OptionID: approval.OptionID,
		}
		if !approval.ExpiresAt.IsZero() {
			expires := approval.ExpiresAt
			response.Approval.ExpiresAt = &expires
		}
	}
	data, err := json.Marshal(response)
	if err != nil {
		return true
	}
	if _, err := fmt.Fprintf(w, "event: live\ndata: %s\n\n", data); err != nil {
		return false
	}
	return w.Flush() == nil
}

func (h *Handlers) ListSessionEvents(c fiber.Ctx) error {
	started := time.Now()
	success := false
	defer func() {
		metrics.RecordExecutionEventList("session_api", success, time.Since(started).Seconds())
	}()
	sessionName := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSessionEvents", h.contextTokenAuthorization.SessionReadScopes); err != nil {
		return err
	}
	if err := h.authorizeCoreResourceAction(c, "get", "sessions", namespace, sessionName); err != nil {
		return err
	}
	if err := h.ensureSessionReadable(c, namespace, sessionName); err != nil {
		return err
	}
	if h.executionEventStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "execution event storage not enabled")
	}

	query, err := parseExecutionEventListQuery(c)
	if err != nil {
		return err
	}
	listed, latestSeq, err := h.executionEventStore.ListSessionExecutionEvents(c.Context(), store.SessionExecutionEventFilter{
		Namespace:   namespace,
		SessionName: sessionName,
		EventTypes:  query.eventTypes,
		AfterSeq:    query.afterSeq,
		Limit:       query.limit,
	})
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list session execution events: %v", err))
	}

	success = true
	return c.JSON(NewListSessionExecutionEventsResponse(namespace, sessionName, query.afterSeq, latestSeq, listed))
}

func (h *Handlers) StreamSessionEvents(c fiber.Ctx) error {
	sessionName := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query("namespace", ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "streamSessionEvents", h.contextTokenAuthorization.SessionReadScopes); err != nil {
		return err
	}
	if err := h.authorizeCoreResourceAction(c, "get", "sessions", namespace, sessionName); err != nil {
		return err
	}
	if err := h.ensureSessionReadable(c, namespace, sessionName); err != nil {
		return err
	}
	if h.executionEventStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "execution event storage not enabled")
	}

	query, err := parseExecutionEventListQuery(c)
	if err != nil {
		return err
	}
	pollInterval := h.eventStreamPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultEventStreamPollInterval
	}
	heartbeatEvery := h.eventStreamHeartbeatEvery
	if heartbeatEvery <= 0 {
		heartbeatEvery = defaultEventStreamHeartbeatEvery
	}
	streamStore := h.executionEventStore
	namespace = strings.Clone(namespace)
	sessionName = strings.Clone(sessionName)

	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("X-Accel-Buffering", "no")

	return c.SendStreamWriter(func(w *bufio.Writer) {
		ctx, cancelStream := context.WithCancel(context.Background())
		defer cancelStream()
		done := metrics.RecordExecutionEventStreamOpen("session", query.afterSeq > 0)
		defer done()
		lastSeq := query.afterSeq
		writeAvailable := func() (more, open bool) {
			listed, _, err := streamStore.ListSessionExecutionEvents(ctx, store.SessionExecutionEventFilter{
				Namespace:   namespace,
				SessionName: sessionName,
				EventTypes:  query.eventTypes,
				AfterSeq:    lastSeq,
				Limit:       store.MaxExecutionEventLimit,
			})
			if err != nil {
				metrics.RecordExecutionEventStreamError("session", "list")
				log.Error(err, "failed to list execution events for session stream", "namespace", namespace, "session", sessionName)
				return false, true
			}
			for _, event := range listed {
				if event.SessionSeq > lastSeq {
					lastSeq = event.SessionSeq
				}
				if !writeSessionExecutionEventSSEFrame(w, event) {
					metrics.RecordExecutionEventStreamError("session", "write")
					return false, false
				}
			}
			if len(listed) > 0 {
				if err := w.Flush(); err != nil {
					metrics.RecordExecutionEventStreamError("session", "write")
					return false, false
				}
			}
			return len(listed) == store.MaxExecutionEventLimit, true
		}
		more, open := writeAvailable()
		if !open {
			return
		}

		poll := time.NewTicker(pollInterval)
		defer poll.Stop()
		heartbeat := time.NewTicker(heartbeatEvery)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-eventBacklog(more):
				if more, open = writeAvailable(); !open {
					return
				}
			case <-poll.C:
				if more, open = writeAvailable(); !open {
					return
				}
				if !h.writeSessionDeletedStreamComplete(ctx, w, namespace, sessionName, lastSeq) {
					return
				}
			case <-heartbeat.C:
				if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
					metrics.RecordExecutionEventStreamError("session", "write")
					return
				}
				if err := w.Flush(); err != nil {
					metrics.RecordExecutionEventStreamError("session", "write")
					return
				}
			}
		}
	})
}

type executionEventListQuery struct {
	afterSeq   int64
	limit      int
	eventTypes []string
}

func parseExecutionEventListQuery(c fiber.Ctx) (executionEventListQuery, error) {
	var query executionEventListQuery
	if rawAfter := strings.TrimSpace(c.Query("after", "")); rawAfter != "" {
		after, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || after < 0 {
			return query, fiber.NewError(fiber.StatusBadRequest, "after must be a non-negative integer")
		}
		query.afterSeq = after
	}
	if rawLimit := strings.TrimSpace(c.Query("limit", "")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 {
			return query, fiber.NewError(fiber.StatusBadRequest, "limit must be a positive integer")
		}
		query.limit = limit
	}

	values, err := url.ParseQuery(string(c.Request().URI().QueryString()))
	if err != nil {
		return query, fiber.NewError(fiber.StatusBadRequest, "invalid query string")
	}
	for _, typ := range values["type"] {
		typ = strings.TrimSpace(typ)
		if typ == "" {
			continue
		}
		if !events.IsValidExecutionEventType(typ) {
			return query, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("unsupported execution event type %q", typ))
		}
		query.eventTypes = append(query.eventTypes, typ)
	}
	return query, nil
}

func (h *Handlers) writeSessionDeletedStreamComplete(
	ctx context.Context,
	w *bufio.Writer,
	namespace string,
	sessionName string,
	lastSeq int64,
) bool {
	if h == nil || h.sessionStore == nil {
		return true
	}
	if _, err := transcriptSessionType(ctx, h.sessionStore, namespace, sessionName); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if !writeExecutionEventStreamCompleteFrame(w, lastSeq, "SessionDeleted") {
				metrics.RecordExecutionEventStreamError("session", "write")
				return false
			}
			if err := w.Flush(); err != nil {
				metrics.RecordExecutionEventStreamError("session", "write")
				return false
			}
			return false
		}
		log.Error(err, "failed to check session existence for event stream", "namespace", namespace, "session", sessionName)
	}
	return true
}

func sessionNameForTask(task *corev1alpha1.Task) string {
	if task == nil || task.Spec.SessionRef == nil {
		return ""
	}
	return strings.TrimSpace(task.Spec.SessionRef.Name)
}

func (h *Handlers) existingSessionNameForTask(ctx context.Context, namespace string, task *corev1alpha1.Task) (string, error) {
	var sessionStore store.SessionStore
	if h != nil {
		sessionStore = h.sessionStore
	}
	return executionEventSessionName(ctx, sessionStore, namespace, task)
}

func executionEventSessionName(ctx context.Context, sessionStore store.SessionStore, namespace string, task *corev1alpha1.Task) (string, error) {
	sessionName := sessionNameForTask(task)
	chatLabeled := false
	if sessionName == "" && task != nil {
		sessionName = strings.TrimSpace(task.Labels[labels.LabelChatSession])
		chatLabeled = sessionName != ""
	}
	if sessionName == "" {
		return "", nil
	}
	if sessionStore == nil {
		if chatLabeled {
			return "", nil
		}
		return sessionName, nil
	}
	sessionType, err := transcriptSessionType(ctx, sessionStore, namespace, sessionName)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	if chatLabeled && sessionType != store.SessionTypeChat {
		return "", nil
	}
	return sessionName, nil
}

func (h *Handlers) ensureSessionReadable(c fiber.Ctx, namespace, sessionName string) error {
	if h.sessionStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "session store not configured")
	}
	sessionType, err := transcriptSessionType(c.Context(), h.sessionStore, namespace, sessionName)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "session not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get session type: %v", err))
	}
	if sessionType == store.SessionTypeGateway {
		return fiber.NewError(fiber.StatusNotFound, "session not found")
	}
	return nil
}

func (h *Handlers) taskCurrentForEventStream(ctx context.Context, namespace, taskName, taskUID string) (bool, error) {
	reader := h.uncachedReader()
	if reader == nil {
		return false, fmt.Errorf("task reader is unavailable")
	}
	task := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Name: taskName, Namespace: namespace}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return string(task.UID) == taskUID, nil
}

func terminalExecutionEventThroughCursor(
	ctx context.Context,
	eventStore store.ExecutionEventStore,
	namespace string,
	taskName string,
	cursor int64,
) (store.ExecutionEvent, bool, error) {
	return newTaskTimelineReader(eventStore, namespace, taskName).terminalThroughCursor(ctx, cursor)
}

func terminalExecutionEventForCompletion(
	ctx context.Context,
	eventStore store.ExecutionEventStore,
	namespace string,
	taskName string,
	cursor int64,
) (store.ExecutionEvent, bool, int64, error) {
	return newTaskTimelineReader(eventStore, namespace, taskName).terminalForCompletion(ctx, cursor)
}

func writeExecutionEventSSEFrame(w *bufio.Writer, event store.ExecutionEvent) bool {
	return writeExecutionEventResponseSSEFrame(w, NewExecutionEventResponse(event))
}

func writeExecutionEventResponseSSEFrame(w *bufio.Writer, response ExecutionEventResponse) bool {
	data, err := json.Marshal(response)
	if err != nil {
		log.Error(err, "failed to marshal execution event for SSE", "eventID", response.ID)
		return true
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: execution_event\ndata: %s\n\n", response.Seq, data); err != nil {
		return false
	}
	return true
}

func writeSessionExecutionEventSSEFrame(w *bufio.Writer, event store.SessionExecutionEvent) bool {
	data, err := json.Marshal(NewSessionExecutionEventResponse(event))
	if err != nil {
		log.Error(err, "failed to marshal session execution event for SSE", "eventID", event.ID, "sessionSeq", event.SessionSeq)
		return true
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: execution_event\ndata: %s\n\n", event.SessionSeq, data); err != nil {
		return false
	}
	return true
}

func writeExecutionEventStreamCompleteSSEFrame(w *bufio.Writer, event store.ExecutionEvent, lastSeq int64) bool {
	return writeExecutionEventStreamCompleteFrame(w, max(lastSeq, event.Seq), event.Type)
}

func writeExecutionEventStreamCompleteFrame(w *bufio.Writer, lastSeq int64, eventType string) bool {
	data, err := json.Marshal(struct {
		LastSeq int64  `json:"lastSeq"`
		Type    string `json:"type"`
	}{
		LastSeq: lastSeq,
		Type:    eventType,
	})
	if err != nil {
		log.Error(err, "failed to marshal execution event stream completion", "eventType", eventType)
		return true
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: stream_complete\ndata: %s\n\n", lastSeq, data); err != nil {
		return false
	}
	return true
}

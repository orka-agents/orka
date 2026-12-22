/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/approvals"
	"github.com/orka-agents/orka/internal/controller"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/taskwait"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	AttentionKindApproval       = "approval"
	AttentionKindOutcomeUnknown = "outcomeUnknown"
	AttentionKindFailed         = "failed"
	AttentionKindPodWaiting     = "podWaiting"
	AttentionKindMonitorBlocked = "monitorBlocked"
)

const (
	AttentionApprovalSourceParked   = "parked"
	AttentionApprovalSourceBrokered = "brokered"
	AttentionApprovalSourceWorker   = "worker"
)

const (
	attentionSourceIncluded    = "included"
	attentionSourcePartial     = "partial"
	attentionSourceForbidden   = "forbidden"
	attentionSourceUnavailable = "unavailable"
	attentionSourceNotRequired = "notRequested"
)

const (
	attentionIncompleteTaskScanLimit          = "taskScanLimit"
	attentionIncompleteApprovalCandidateLimit = "approvalCandidateLimit"
	attentionIncompleteApprovalEventLimit     = "approvalEventLimit"
	attentionIncompleteMonitorActionLimit     = "monitorActionLimit"
)

const (
	attentionDefaultSince        = 24 * time.Hour
	attentionMaxSince            = 7 * 24 * time.Hour
	attentionCursorWindowGrace   = time.Hour
	attentionDefaultLimit        = 50
	attentionMaxLimit            = 200
	attentionTaskPageSize        = 500
	attentionMonitorPageSize     = 100
	attentionCursorMaxBytes      = 4096
	attentionCursorVersion       = 1
	attentionIdentifierMaxBytes  = 128
	attentionPodWaitingPrefix    = "pod waiting: "
	attentionPodWaitingUnknown   = "Unknown"
	attentionScopeAttention      = "attention"
	attentionScopeApprovals      = "approvals"
	attentionApprovalStatusQuery = "pending"

	attentionApprovalFetchWorkers = 8

	attentionBoardLimit = 2000

	attentionApprovalReadTTL           = 3 * time.Second
	attentionApprovalReadMaxEntries    = 2048
	attentionApprovalReadMaxBytes      = 32 << 20
	attentionApprovalReadOverheadBytes = 512
)

type attentionBounds struct {
	TaskScan           int
	ApprovalCandidates int
	ApprovalEvents     int
	MonitorActions     int
	CapabilityTasks    int
}

var defaultAttentionBounds = attentionBounds{
	TaskScan:           5000,
	ApprovalCandidates: 200,
	ApprovalEvents:     2 * store.MaxExecutionEventLimit,
	MonitorActions:     500,
	CapabilityTasks:    20,
}

func (h *Handlers) attentionLimits() attentionBounds {
	limits := h.attentionBounds
	limits.TaskScan = cmp.Or(limits.TaskScan, defaultAttentionBounds.TaskScan)
	limits.ApprovalCandidates = cmp.Or(limits.ApprovalCandidates, defaultAttentionBounds.ApprovalCandidates)
	limits.ApprovalEvents = cmp.Or(limits.ApprovalEvents, defaultAttentionBounds.ApprovalEvents)
	limits.MonitorActions = cmp.Or(limits.MonitorActions, defaultAttentionBounds.MonitorActions)
	limits.CapabilityTasks = cmp.Or(limits.CapabilityTasks, defaultAttentionBounds.CapabilityTasks)
	return limits
}

var attentionPodWaitingReasons = map[string]bool{
	"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true, "CreateContainerConfigError": true,
}

type AttentionResponse struct {
	Namespace         string            `json:"namespace"`
	GeneratedAt       time.Time         `json:"generatedAt"`
	Since             *time.Time        `json:"since,omitempty"`
	Items             []AttentionItem   `json:"items"`
	Total             int               `json:"total"`
	Counts            map[string]int    `json:"counts"`
	Incomplete        bool              `json:"incomplete"`
	IncompleteReasons []string          `json:"incompleteReasons,omitempty"`
	Sources           AttentionSources  `json:"sources"`
	Metadata          AttentionListMeta `json:"metadata"`
}

type AttentionSources struct {
	Approvals string `json:"approvals"`
	Monitors  string `json:"monitors"`
}

type AttentionListMeta struct {
	Continue string `json:"continue,omitempty"`
}

type AttentionItem struct {
	ID       string             `json:"id"`
	Kind     string             `json:"kind"`
	Rank     int                `json:"rank"`
	Since    time.Time          `json:"since"`
	Deadline *time.Time         `json:"deadline,omitempty"`
	Summary  string             `json:"summary"`
	Reason   string             `json:"reason,omitempty"`
	Task     *AttentionTaskRef  `json:"task,omitempty"`
	Approval *AttentionApproval `json:"approval,omitempty"`
	Monitor  *AttentionMonitor  `json:"monitor,omitempty"`
}

type AttentionTaskRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Phase     string `json:"phase,omitempty"`
}

type AttentionApproval struct {
	ID         string     `json:"id"`
	Source     string     `json:"source"`
	Action     string     `json:"action,omitempty"`
	TargetTool string     `json:"targetTool,omitempty"`
	Severity   string     `json:"severity,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	CanApprove *bool      `json:"canApprove"`
	CanDecline *bool      `json:"canDecline"`
}

type AttentionMonitor struct {
	Name          string `json:"name"`
	ActionID      string `json:"actionID"`
	TargetKind    string `json:"targetKind,omitempty"`
	TargetNumber  int64  `json:"targetNumber,omitempty"`
	DesiredAction string `json:"desiredAction,omitempty"`
	BlockedReason string `json:"blockedReason,omitempty"`
}

type attentionSortKey struct {
	Rank      int    `json:"r"`
	Deadline  int64  `json:"d"`
	Since     int64  `json:"s"`
	Namespace string `json:"ns"`
	Name      string `json:"n"`
	UID       string `json:"u"`
	ID        string `json:"i"`
}

func compareAttentionSortKeys(a, b attentionSortKey) int {
	return cmp.Or(
		cmp.Compare(a.Rank, b.Rank),
		cmp.Compare(a.Deadline, b.Deadline),
		cmp.Compare(a.Since, b.Since),
		cmp.Compare(a.Namespace, b.Namespace),
		cmp.Compare(a.Name, b.Name),
		cmp.Compare(a.UID, b.UID),
		cmp.Compare(a.ID, b.ID),
	)
}

type attentionCursor struct {
	Version   int              `json:"v"`
	Scope     string           `json:"sc"`
	Namespace string           `json:"ns"`
	Since     int64            `json:"t,omitempty"`
	After     attentionSortKey `json:"k"`
}

func encodeAttentionCursor(cursor attentionCursor) string {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeAttentionCursor(value, scope, namespace string) (*attentionCursor, error) {
	invalid := fiber.NewError(fiber.StatusBadRequest, "invalid continue token")
	if len(value) > attentionCursorMaxBytes {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	cursor := &attentionCursor{}
	if err := decoder.Decode(cursor); err != nil || decoder.More() {
		return nil, invalid
	}
	if cursor.Version != attentionCursorVersion || cursor.Scope != scope || cursor.Namespace != namespace {
		return nil, invalid
	}
	if scope == attentionScopeAttention && cursor.Since <= 0 {
		return nil, invalid
	}
	return cursor, nil
}

type attentionEntry struct {
	item AttentionItem
	key  attentionSortKey
	task *corev1alpha1.Task
}

type attentionScan struct {
	entries          []attentionEntry
	incomplete       map[string]bool
	monitors         string
	approvals        string
	approvalsSkipped bool
}

func (s *attentionScan) markIncomplete(reason string) {
	if s.incomplete == nil {
		s.incomplete = map[string]bool{}
	}
	s.incomplete[reason] = true
}

type attentionRequest struct {
	scope     string
	namespace string
	since     time.Time
	limit     int
	after     *attentionSortKey
	now       time.Time
}

func (h *Handlers) ListAttention(c fiber.Ctx) error {
	return h.serveAttention(c, attentionScopeAttention)
}

func (h *Handlers) ListPendingApprovals(c fiber.Ctx) error {
	if status := strings.TrimSpace(c.Query("status", attentionApprovalStatusQuery)); status != attentionApprovalStatusQuery {
		return fiber.NewError(fiber.StatusBadRequest, "status must be pending")
	}
	if h.executionEventStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "execution event storage not enabled")
	}
	return h.serveAttention(c, attentionScopeApprovals)
}

func (h *Handlers) serveAttention(c fiber.Ctx, scope string) error {
	action := "listAttention"
	if scope == attentionScopeApprovals {
		action = "listPendingApprovals"
	}
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, action, h.contextTokenAuthorization.TaskListScopes); err != nil {
		return err
	}
	req, err := parseAttentionRequest(c, scope, namespace, time.Now().UTC())
	if err != nil {
		return err
	}

	scan, err := h.scanAttention(c, action, req)
	if err != nil {
		return err
	}
	slices.SortFunc(scan.entries, func(a, b attentionEntry) int { return compareAttentionSortKeys(a.key, b.key) })

	counts := map[string]int{}
	for _, entry := range scan.entries {
		counts[entry.item.Kind]++
	}
	start := 0
	if req.after != nil {
		start, _ = slices.BinarySearchFunc(scan.entries, *req.after, func(entry attentionEntry, key attentionSortKey) int {
			return compareAttentionSortKeys(entry.key, key)
		})
		for start < len(scan.entries) && compareAttentionSortKeys(scan.entries[start].key, *req.after) <= 0 {
			start++
		}
	}
	end := min(start+req.limit, len(scan.entries))
	page := scan.entries[start:end]

	checker := newAttentionDecisionChecker(h, c)
	items := make([]AttentionItem, 0, len(page))
	for i := range page {
		entry := page[i]
		if entry.item.Approval != nil {
			entry.item.Approval.CanApprove, entry.item.Approval.CanDecline = checker.capabilities(entry.task)
		}
		items = append(items, entry.item)
	}

	response := AttentionResponse{
		Namespace:   namespace,
		GeneratedAt: req.now,
		Items:       items,
		Total:       len(scan.entries),
		Counts:      counts,
		Sources:     AttentionSources{Approvals: scan.approvals, Monitors: scan.monitors},
	}
	if scope == attentionScopeAttention {
		since := req.since
		response.Since = &since
	}
	for reason := range scan.incomplete {
		response.IncompleteReasons = append(response.IncompleteReasons, reason)
	}
	slices.Sort(response.IncompleteReasons)
	response.Incomplete = len(response.IncompleteReasons) > 0
	if end < len(scan.entries) && end > 0 {
		cursor := attentionCursor{Version: attentionCursorVersion, Scope: scope, Namespace: namespace, After: page[len(page)-1].key}
		if scope == attentionScopeAttention {
			cursor.Since = req.since.UnixNano()
		}
		response.Metadata.Continue = encodeAttentionCursor(cursor)
	}
	return c.JSON(response)
}

func parseAttentionRequest(c fiber.Ctx, scope, namespace string, now time.Time) (attentionRequest, error) {
	req := attentionRequest{scope: scope, namespace: namespace, limit: attentionDefaultLimit, now: now}
	rawLimit := strings.TrimSpace(c.Query("limit", ""))
	if rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > attentionMaxLimit {
			return req, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", attentionMaxLimit))
		}
		req.limit = limit
	}
	switch strings.TrimSpace(c.Query("board", "")) {
	case "", "false":
	case "true":
		if scope != attentionScopeAttention {
			return req, fiber.NewError(fiber.StatusBadRequest, "board is not supported for approvals")
		}
		if rawLimit != "" {
			return req, fiber.NewError(fiber.StatusBadRequest, "limit cannot be combined with board; the board sets its own page size")
		}
		req.limit = attentionBoardLimit
	default:
		return req, fiber.NewError(fiber.StatusBadRequest, "board must be true or false")
	}
	rawSince := strings.TrimSpace(c.Query("since", ""))
	if scope == attentionScopeApprovals && rawSince != "" {
		return req, fiber.NewError(fiber.StatusBadRequest, "since is not supported for approvals")
	}
	if token := strings.TrimSpace(c.Query("continue", "")); token != "" {
		if rawSince != "" {
			return req, fiber.NewError(fiber.StatusBadRequest, "since cannot be combined with continue; the window is carried by the token")
		}
		cursor, err := decodeAttentionCursor(token, scope, namespace)
		if err != nil {
			return req, err
		}
		req.after = &cursor.After
		if scope == attentionScopeAttention {
			since := time.Unix(0, cursor.Since).UTC()
			if since.After(now) || now.Sub(since) > attentionMaxSince+attentionCursorWindowGrace {
				return req, fiber.NewError(fiber.StatusBadRequest, "invalid continue token")
			}
			req.since = since
		}
		return req, nil
	}
	if scope != attentionScopeAttention {
		return req, nil
	}
	req.since = now.Add(-attentionDefaultSince)
	if rawSince != "" {
		since, err := parseAttentionSince(rawSince, now)
		if err != nil {
			return req, err
		}
		req.since = since
	}
	return req, nil
}

func parseAttentionSince(raw string, now time.Time) (time.Time, error) {
	invalid := fiber.NewError(fiber.StatusBadRequest,
		fmt.Sprintf("since must be a positive duration or RFC 3339 time within %s", attentionMaxSince))
	var since time.Time
	if duration, err := time.ParseDuration(raw); err == nil {
		if duration <= 0 || duration > attentionMaxSince {
			return time.Time{}, invalid
		}
		since = now.Add(-duration)
	} else if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		since = parsed.UTC()
		if since.After(now) || now.Sub(since) > attentionMaxSince {
			return time.Time{}, invalid
		}
	} else {
		return time.Time{}, invalid
	}
	return since, nil
}

func (h *Handlers) scanAttention(c fiber.Ctx, action string, req attentionRequest) (*attentionScan, error) {
	ctx := c.Context()
	limits := h.attentionLimits()
	scan := &attentionScan{monitors: attentionSourceNotRequired, approvals: attentionSourceIncluded}
	if h.executionEventStore == nil {
		scan.approvals = attentionSourceUnavailable
	}
	gatewayAuthorizations := map[gatewayTaskAuthorizationKey]bool{}
	approvalCandidates := 0
	scanned := 0
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tasks, err := h.listAttentionTasks(ctx, req.namespace, limits.TaskScan)
	if err != nil {
		return nil, err
	}
	for page := range slices.Chunk(tasks, attentionTaskPageSize) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		permitted, err := h.permitAttentionTasks(c, action, page, min(len(page), max(limits.TaskScan-scanned, 0)))
		if err != nil {
			return nil, err
		}
		var pending []attentionPending
		var fetches []*attentionApprovalFetch
		var pageErr error
		for i, task := range page {
			if scanned >= limits.TaskScan {
				scan.markIncomplete(attentionIncompleteTaskScanLimit)
				break
			}
			scanned++
			if pageErr = ctx.Err(); pageErr != nil {
				break
			}
			if !permitted[i] {
				continue
			}
			allowed, err := h.taskAccess().gatewayTaskReadableCached(c, action, task, gatewayAuthorizations)
			if err != nil {
				pageErr = err
				break
			}
			if !allowed {
				continue
			}
			if req.scope == attentionScopeAttention {
				if entry, ok := attentionTaskStateEntry(task, req.since); ok {
					pending = append(pending, attentionPending{entry: entry})
				}
			}
			if !attentionApprovalCandidate(task) {
				continue
			}
			readable, err := h.contextTokenAllowsTaskRead(c, action, task)
			if err != nil {
				pageErr = err
				break
			}
			if !readable {
				scan.approvalsSkipped = true
				continue
			}
			if approvalCandidates >= limits.ApprovalCandidates {
				scan.markIncomplete(attentionIncompleteApprovalCandidateLimit)
				continue
			}
			approvalCandidates++
			fetch := &attentionApprovalFetch{task: task}
			fetches = append(fetches, fetch)
			pending = append(pending, attentionPending{fetch: fetch})
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.fetchAttentionApprovals(ctx, fetches, req.now, limits.ApprovalEvents)
		if err := scan.appendPage(pending); err != nil {
			return nil, err
		}
		if pageErr != nil {
			return nil, pageErr
		}
		if scan.incomplete[attentionIncompleteTaskScanLimit] {
			break
		}
	}
	if scan.approvalsSkipped && scan.approvals == attentionSourceIncluded {
		scan.approvals = attentionSourcePartial
	}
	if req.scope == attentionScopeAttention {
		if err := h.scanAttentionMonitors(c, req, scan); err != nil {
			return nil, err
		}
	}
	return scan, nil
}

func (h *Handlers) listAttentionTasks(ctx context.Context, namespace string, scanLimit int) ([]*corev1alpha1.Task, error) {
	shared := &corev1alpha1.TaskList{}
	opts := &client.ListOptions{Namespace: namespace, UnsafeDisableDeepCopy: new(true)}
	if err := h.listPage(ctx, shared, opts, "tasks"); err != nil {
		return nil, err
	}
	order := make([]*corev1alpha1.Task, len(shared.Items))
	for i := range shared.Items {
		order[i] = &shared.Items[i]
	}
	slices.SortFunc(order, func(a, b *corev1alpha1.Task) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	if len(order) > scanLimit {
		order = order[:scanLimit+1]
	}
	copies := make([]corev1alpha1.Task, len(order))
	tasks := make([]*corev1alpha1.Task, len(order))
	for i, task := range order {
		task.DeepCopyInto(&copies[i])
		tasks[i] = &copies[i]
	}
	return tasks, nil
}

func (h *Handlers) permitAttentionTasks(c fiber.Ctx, action string, tasks []*corev1alpha1.Task, budget int) ([]bool, error) {
	permitted := make([]bool, budget)
	var candidates []*corev1alpha1.Task
	for i := range budget {
		if err := c.Context().Err(); err != nil {
			return nil, err
		}
		allowed, err := h.attentionTaskPermitted(c, action, tasks[i])
		if err != nil {
			return nil, err
		}
		permitted[i] = allowed
		if allowed {
			candidates = append(candidates, tasks[i])
		}
	}
	h.prefetchGatewayTaskEvents(c, candidates)
	return permitted, nil
}

func (h *Handlers) attentionTaskPermitted(c fiber.Ctx, action string, task *corev1alpha1.Task) (bool, error) {
	if ui := GetUserInfo(c); ahpTaskHidden(ui, task) || h.teammateTaskHidden(c.Context(), ui, task) {
		return false, nil
	}
	if !h.contextTokenAuthorization.Enabled() {
		return true, nil
	}
	return h.contextTokenAllowsLoadedTask(c, action, task)
}

func (h *Handlers) contextTokenAllowsTaskRead(c fiber.Ctx, action string, task *corev1alpha1.Task) (bool, error) {
	cfg := h.contextTokenAuthorization
	if !cfg.Enabled() {
		return true, nil
	}
	ui := GetUserInfo(c)
	if ui == nil || ui.AuthType != AuthTypeContextToken || ui.ContextToken == nil {
		return true, nil
	}
	failures := contextTokenTaskReadFailures(ui.ContextToken, cfg, task.Namespace, task.Name)
	if len(failures) == 0 {
		return true, nil
	}
	if cfg.enforcing() {
		return false, nil
	}
	return true, h.handleContextTokenAuthorizationFailures(ui.ContextToken, action, failures)
}

func attentionApprovalCandidate(task *corev1alpha1.Task) bool {
	if task == nil || !task.DeletionTimestamp.IsZero() {
		return false
	}
	if wait := task.Status.Wait; wait != nil && wait.Kind == corev1alpha1.TaskWaitKindApproval && len(wait.References) == 1 &&
		taskwait.AcceptsApprovalDecision(task, wait.References[0]) {
		return true
	}
	if task.Status.Phase.IsTerminal() {
		return false
	}
	if condition := meta.FindStatusCondition(task.Status.Conditions, controller.ConditionTypeWaitingForApproval); condition != nil &&
		condition.Status == metav1.ConditionTrue {
		return true
	}
	return strings.HasPrefix(task.Status.Message, "waiting for approval ")
}

type attentionPending struct {
	entry attentionEntry
	fetch *attentionApprovalFetch
}

type attentionApprovalFetch struct {
	task     *corev1alpha1.Task
	entries  []attentionEntry
	complete bool
	err      error
	panicked any
}

func (s *attentionScan) appendPage(pending []attentionPending) error {
	for _, item := range pending {
		fetch := item.fetch
		if fetch == nil {
			s.entries = append(s.entries, item.entry)
			continue
		}
		if fetch.panicked != nil {
			panic(fetch.panicked)
		}
		if fetch.err != nil {
			return fetch.err
		}
		if !fetch.complete {
			s.markIncomplete(attentionIncompleteApprovalEventLimit)
			continue
		}
		s.entries = append(s.entries, fetch.entries...)
	}
	return nil
}

func (h *Handlers) fetchAttentionApprovals(ctx context.Context, fetches []*attentionApprovalFetch, now time.Time, maxEvents int) {
	var failed atomic.Bool
	load := func(fetch *attentionApprovalFetch) {
		defer func() {
			if fetch.panicked = recover(); fetch.panicked != nil || fetch.err != nil {
				failed.Store(true)
			}
		}()
		fetch.entries, fetch.complete, fetch.err = h.attentionApprovalEntries(ctx, fetch.task, now, maxEvents)
	}
	queue := make(chan *attentionApprovalFetch)
	var workers sync.WaitGroup
	for range min(attentionApprovalFetchWorkers, len(fetches)) {
		workers.Go(func() {
			for fetch := range queue {
				load(fetch)
			}
		})
	}
	for _, fetch := range fetches {
		if failed.Load() {
			break
		}
		queue <- fetch
	}
	close(queue)
	workers.Wait()
}

func (h *Handlers) attentionApprovalEntries(ctx context.Context, task *corev1alpha1.Task, now time.Time, maxEvents int) ([]attentionEntry, bool, error) {
	if h.executionEventStore == nil {
		return nil, true, nil
	}
	listed, complete, err := h.readAttentionApprovalEvents(ctx, task, maxEvents)
	if err != nil {
		return nil, false, storageFailure(err, "failed to list approval events")
	}
	if !complete {
		return nil, false, nil
	}
	var entries []attentionEntry
	for _, approval := range deriveTaskApprovalState(filterTaskApprovalEvents(listed, task)) {
		source, decidable := attentionApprovalDecidable(task, approval, now)
		if !decidable {
			continue
		}
		entries = append(entries, attentionApprovalEntry(task, approval, source))
	}
	return entries, true, nil
}

func (h *Handlers) readAttentionApprovalEvents(ctx context.Context, task *corev1alpha1.Task, maxEvents int) ([]store.ExecutionEvent, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	key := attentionApprovalReadKey{
		namespace: task.Namespace, name: task.Name, uid: string(task.UID),
		resourceVersion: task.ResourceVersion, maxEvents: maxEvents,
	}
	listed, complete, generation, ok := h.attentionApprovalReads.get(key)
	if ok {
		return listed, complete, nil
	}
	listed, complete, err := h.listBoundedTaskApprovalEvents(ctx, task.Namespace, task.Name, maxEvents)
	if err != nil {
		return nil, false, err
	}
	h.attentionApprovalReads.put(key, listed, complete, generation)
	return listed, complete, nil
}

type attentionApprovalReadKey struct {
	namespace       string
	name            string
	uid             string
	resourceVersion string
	maxEvents       int
}

type attentionApprovalRead struct {
	key      attentionApprovalReadKey
	events   []store.ExecutionEvent
	complete bool
	bytes    int
	expires  time.Time
}

type attentionApprovalReadCache struct {
	ttl        time.Duration
	maxEntries int
	maxBytes   int
	now        func() time.Time

	mu         sync.Mutex
	entries    map[attentionApprovalReadKey]*list.Element
	order      *list.List
	bytes      int
	generation uint64
}

func newAttentionApprovalReadCache() *attentionApprovalReadCache {
	return &attentionApprovalReadCache{
		ttl: attentionApprovalReadTTL, maxEntries: attentionApprovalReadMaxEntries, maxBytes: attentionApprovalReadMaxBytes,
		now: time.Now, entries: map[attentionApprovalReadKey]*list.Element{}, order: list.New(),
	}
}

func (c *attentionApprovalReadCache) keeps(key attentionApprovalReadKey) bool {
	return c != nil && c.ttl > 0 && key.resourceVersion != ""
}

func (c *attentionApprovalReadCache) get(key attentionApprovalReadKey) ([]store.ExecutionEvent, bool, uint64, bool) {
	if !c.keeps(key) {
		return nil, false, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropExpired(c.now())
	element, ok := c.entries[key]
	if !ok {
		return nil, false, c.generation, false
	}
	read := element.Value.(*attentionApprovalRead)
	return read.events, read.complete, c.generation, true
}

func (c *attentionApprovalReadCache) put(key attentionApprovalReadKey, listed []store.ExecutionEvent, complete bool, generation uint64) {
	if !c.keeps(key) {
		return
	}
	read := &attentionApprovalRead{key: key, events: listed, complete: complete, bytes: attentionApprovalReadBytes(listed)}
	if read.bytes > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	now := c.now()
	read.expires = now.Add(c.ttl)
	c.dropExpired(now)
	if element, ok := c.entries[key]; ok {
		c.drop(element)
	}
	c.entries[key] = c.order.PushBack(read)
	c.bytes += read.bytes
	for len(c.entries) > c.maxEntries || c.bytes > c.maxBytes {
		c.drop(c.order.Front())
	}
}

func (c *attentionApprovalReadCache) forget(namespace, name string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	for element := c.order.Front(); element != nil; {
		next := element.Next()
		if key := element.Value.(*attentionApprovalRead).key; key.namespace == namespace && key.name == name {
			c.drop(element)
		}
		element = next
	}
}

func (c *attentionApprovalReadCache) dropExpired(now time.Time) {
	for element := c.order.Front(); element != nil; element = c.order.Front() {
		if element.Value.(*attentionApprovalRead).expires.After(now) {
			return
		}
		c.drop(element)
	}
}

func (c *attentionApprovalReadCache) drop(element *list.Element) {
	read := c.order.Remove(element).(*attentionApprovalRead)
	delete(c.entries, read.key)
	c.bytes -= read.bytes
}

func attentionApprovalReadBytes(listed []store.ExecutionEvent) int {
	size := attentionApprovalReadOverheadBytes
	for i := range listed {
		size += attentionApprovalReadOverheadBytes + len(listed[i].Summary) + len(listed[i].Content) + len(listed[i].ContentText)
	}
	return size
}

func (h *Handlers) listBoundedTaskApprovalEvents(ctx context.Context, namespace, taskName string, maxEvents int) ([]store.ExecutionEvent, bool, error) {
	reader := newTaskTimelineReader(h.executionEventStore, namespace, taskName)
	out := []store.ExecutionEvent{}
	var after int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		limit := min(store.MaxExecutionEventLimit, maxEvents-len(out)+1)
		batch, err := reader.list(ctx, after, limit, approvals.EventTypes())
		if err != nil {
			return nil, false, err
		}
		if len(batch) == 0 {
			return out, true, nil
		}
		if len(out)+len(batch) > maxEvents {
			return nil, false, nil
		}
		out = append(out, batch...)
		after = batch[len(batch)-1].Seq
		if len(batch) < limit {
			return out, true, nil
		}
	}
}

func attentionApprovalDecidable(task *corev1alpha1.Task, approval approvals.Approval, now time.Time) (string, bool) {
	if approval.Status != approvals.StatusPending || !task.DeletionTimestamp.IsZero() {
		return "", false
	}
	wait := task.Status.Wait
	parkedWait := wait != nil && wait.Kind == corev1alpha1.TaskWaitKindApproval && len(wait.References) == 1 && wait.References[0] == approval.ID
	switch {
	case approval.Binding != nil:
		if approval.ExpiresAt != nil && !now.Before(*approval.ExpiresAt) {
			return "", false
		}
		if validateV2ApprovalTask(approval, task) != nil || task.Status.Phase.IsTerminal() {
			return "", false
		}
		return AttentionApprovalSourceBrokered, true
	case parkedWait || approval.Action == taskwait.ParkedApprovalAction:
		if !taskwait.AcceptsApprovalDecision(task, approval.ID) {
			return "", false
		}
		if !wait.Deadline.IsZero() && !now.Before(wait.Deadline.Time) {
			return "", false
		}
		return AttentionApprovalSourceParked, true
	default:
		if task.Status.Phase.IsTerminal() {
			return "", false
		}
		return AttentionApprovalSourceWorker, true
	}
}

func attentionApprovalEntry(task *corev1alpha1.Task, approval approvals.Approval, source string) attentionEntry {
	action := ""
	tool := ""
	summary := "Approval requested"
	switch source {
	case AttentionApprovalSourceParked:
		action = taskwait.ParkedApprovalAction
		summary = "Agent sign-off requested"
	case AttentionApprovalSourceBrokered:
		if tool = attentionSafeIdentifier(approval.TargetTool); tool != "" {
			summary = "Approval requested for " + tool
		}
	}
	var expiresAt *time.Time
	if approval.ExpiresAt != nil && source != AttentionApprovalSourceWorker {
		value := approval.ExpiresAt.UTC()
		expiresAt = &value
	} else if wait := task.Status.Wait; source == AttentionApprovalSourceParked && wait != nil && !wait.Deadline.IsZero() {
		value := wait.Deadline.UTC()
		expiresAt = &value
	}
	item := AttentionItem{
		ID:       "approval:" + string(task.UID) + ":" + approval.ID,
		Kind:     AttentionKindApproval,
		Rank:     attentionRank(AttentionKindApproval),
		Since:    approval.CreatedAt.UTC(),
		Deadline: expiresAt,
		Summary:  summary,
		Task:     attentionTaskRef(task),
		Approval: &AttentionApproval{
			ID:         approval.ID,
			Source:     source,
			Action:     action,
			TargetTool: tool,
			Severity:   attentionSafeSeverity(approval.Severity),
			ExpiresAt:  expiresAt,
		},
	}
	return attentionEntry{item: item, key: attentionItemSortKey(item, task.Namespace, task.Name, string(task.UID)), task: task}
}

func attentionTaskStateEntry(task *corev1alpha1.Task, since time.Time) (attentionEntry, bool) {
	if task == nil || !task.DeletionTimestamp.IsZero() {
		return attentionEntry{}, false
	}
	var kind, summary, reason string
	var at time.Time
	switch {
	case attentionOutcomeUnknown(task):
		kind, summary = AttentionKindOutcomeUnknown, "Task outcome is unknown"
		at = attentionTaskEndedAt(task)
	case task.Status.Phase == corev1alpha1.TaskPhaseFailed:
		kind, summary = AttentionKindFailed, "Task failed"
		at = attentionTaskEndedAt(task)
	case task.Status.Phase == corev1alpha1.TaskPhaseRunning && strings.HasPrefix(task.Status.Message, attentionPodWaitingPrefix):
		kind = AttentionKindPodWaiting
		reason = attentionPodWaitingReason(task.Status.Message)
		summary = "Pod cannot start: " + reason
		at = task.CreationTimestamp.Time
		if task.Status.StartTime != nil {
			at = task.Status.StartTime.Time
		}
	default:
		return attentionEntry{}, false
	}
	if kind != AttentionKindPodWaiting && at.Before(since) {
		return attentionEntry{}, false
	}
	item := AttentionItem{
		ID:      kind + ":" + string(task.UID),
		Kind:    kind,
		Rank:    attentionRank(kind),
		Since:   at.UTC(),
		Summary: summary,
		Reason:  reason,
		Task:    attentionTaskRef(task),
	}
	return attentionEntry{item: item, key: attentionItemSortKey(item, task.Namespace, task.Name, string(task.UID))}, true
}

func attentionOutcomeUnknown(task *corev1alpha1.Task) bool {
	execution := task.Status.Execution
	return execution != nil && (execution.State == corev1alpha1.TaskExecutionStateOutcomeUnknown ||
		execution.Outcome == corev1alpha1.TaskExecutionOutcomeOutcomeUnknown)
}

func attentionTaskEndedAt(task *corev1alpha1.Task) time.Time {
	latest := task.CreationTimestamp.Time
	if task.Status.CompletionTime != nil {
		latest = task.Status.CompletionTime.Time
	} else {
		for _, condition := range task.Status.Conditions {
			if condition.LastTransitionTime.After(latest) {
				latest = condition.LastTransitionTime.Time
			}
		}
	}
	if attentionOutcomeUnknown(task) {
		if changed := task.Status.Execution.LastTransitionTime; changed != nil && changed.After(latest) {
			return changed.Time
		}
	}
	return latest
}

func attentionPodWaitingReason(message string) string {
	rest := strings.TrimPrefix(message, attentionPodWaitingPrefix)
	reason, _, _ := strings.Cut(rest, " ")
	if attentionPodWaitingReasons[reason] {
		return reason
	}
	return attentionPodWaitingUnknown
}

func attentionTaskRef(task *corev1alpha1.Task) *AttentionTaskRef {
	return &AttentionTaskRef{Namespace: task.Namespace, Name: task.Name, UID: string(task.UID), Phase: string(task.Status.Phase)}
}

func attentionRank(kind string) int {
	switch kind {
	case AttentionKindApproval:
		return 1
	case AttentionKindOutcomeUnknown:
		return 2
	case AttentionKindFailed:
		return 3
	case AttentionKindPodWaiting:
		return 4
	default:
		return 5
	}
}

func attentionItemSortKey(item AttentionItem, namespace, name, uid string) attentionSortKey {
	deadline := int64(math.MaxInt64)
	if item.Deadline != nil {
		deadline = item.Deadline.UnixNano()
	}
	return attentionSortKey{
		Rank: item.Rank, Deadline: deadline, Since: item.Since.UnixNano(),
		Namespace: namespace, Name: name, UID: uid, ID: attentionSortKeyID(item.ID),
	}
}

func attentionSortKeyID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func attentionSafeIdentifier(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > attentionIdentifierMaxBytes {
		return ""
	}
	for i, r := range value {
		alnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !alnum && (i == 0 || (r != '_' && r != '-' && r != '.' && r != ':' && r != '/')) {
			return ""
		}
	}
	return value
}

func attentionSafeSeverity(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "info", "warning", "critical":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}

func attentionSafeCode(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return ""
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return ""
		}
	}
	return value
}

func (h *Handlers) scanAttentionMonitors(c fiber.Ctx, req attentionRequest, scan *attentionScan) error {
	if h.repositoryMonitorStore == nil {
		scan.monitors = attentionSourceUnavailable
		return nil
	}
	allowed, err := h.attentionMonitorsAllowed(c, req.namespace)
	if err != nil {
		return err
	}
	if !allowed {
		scan.monitors = attentionSourceForbidden
		return nil
	}
	scan.monitors = attentionSourceIncluded
	ctx := c.Context()
	maxActions := h.attentionLimits().MonitorActions
	monitors := map[string]bool{}
	monitorAllowed := func(name string) (bool, error) {
		if allowed, ok := monitors[name]; ok {
			return allowed, nil
		}
		monitor := &corev1alpha1.RepositoryMonitor{}
		allowed := false
		if err := h.client.Get(ctx, client.ObjectKey{Namespace: req.namespace, Name: name}, monitor); err != nil {
			if !apierrors.IsNotFound(err) {
				return false, fiber.NewError(fiber.StatusInternalServerError, "failed to read repository monitor")
			}
		} else {
			allowed = h.contextTokenRepositoryMonitorAllowed(c, monitor)
		}
		monitors[name] = allowed
		return allowed, nil
	}
	type target struct {
		monitor, kind string
		number        int64
	}
	seen := map[target]bool{}
	scanned := 0
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		actions, next, err := h.repositoryMonitorStore.ListWorkActions(ctx, store.WorkActionFilter{
			Namespace: req.namespace,
			Status:    store.RepositoryMonitorWorkActionStatusBlocked,
			Limit:     attentionMonitorPageSize,
			Cursor:    cursor,
		})
		if err != nil {
			return storageFailure(err, "failed to list monitor workflow actions")
		}
		for i := range actions {
			action := &actions[i]
			if action.UpdatedAt.Before(req.since) {
				return nil
			}
			if scanned >= maxActions {
				scan.markIncomplete(attentionIncompleteMonitorActionLimit)
				return nil
			}
			scanned++
			if action.MonitorNamespace != req.namespace {
				continue
			}
			allowed, err := monitorAllowed(action.MonitorName)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
			key := target{monitor: action.MonitorName, kind: action.TargetKind, number: action.TargetNumber}
			if seen[key] {
				continue
			}
			seen[key] = true
			scan.entries = append(scan.entries, attentionMonitorEntry(action))
		}
		if next == "" || len(actions) == 0 {
			return nil
		}
		cursor = next
	}
}

func (h *Handlers) attentionMonitorsAllowed(c fiber.Ctx, namespace string) (bool, error) {
	ui := GetUserInfo(c)
	if ui != nil && ui.AuthType == AuthTypeTokenReview {
		for _, resource := range []string{usageMonitorResource, "monitorworkactions"} {
			allowed, err := kubernetesResourceActionAllowed(c.Context(), h.clientset, ui, namespace, "list",
				corev1alpha1.GroupVersion.Group, resource, "")
			if err != nil || !allowed {
				return false, nil
			}
		}
	}
	if err := h.authorizeContextTokenAction(c, "listAttentionMonitors", h.contextTokenAuthorization.MonitorReadScopes); err != nil {
		var fiberErr *fiber.Error
		if errors.As(err, &fiberErr) && fiberErr.Code == fiber.StatusForbidden {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func attentionMonitorEntry(action *store.WorkAction) attentionEntry {
	desired := attentionSafeCode(action.DesiredAction)
	summary := "Monitor action blocked"
	if desired != "" {
		summary = "Monitor " + desired + " blocked"
	}
	kind := attentionSafeCode(action.TargetKind)
	if kind != "" && action.TargetNumber > 0 {
		summary += fmt.Sprintf(" on %s #%d", kind, action.TargetNumber)
	}
	item := AttentionItem{
		ID:      "monitor:" + action.MonitorName + ":" + action.ID,
		Kind:    AttentionKindMonitorBlocked,
		Rank:    attentionRank(AttentionKindMonitorBlocked),
		Since:   action.UpdatedAt.UTC(),
		Summary: summary,
		Reason:  attentionSafeCode(action.BlockedReason),
		Monitor: &AttentionMonitor{
			Name:          action.MonitorName,
			ActionID:      action.ID,
			TargetKind:    kind,
			TargetNumber:  action.TargetNumber,
			DesiredAction: desired,
			BlockedReason: attentionSafeCode(action.BlockedReason),
		},
	}
	return attentionEntry{item: item, key: attentionItemSortKey(item, action.MonitorNamespace, action.MonitorName, "")}
}

type attentionDecisionChecker struct {
	h            *Handlers
	c            fiber.Ctx
	ui           *UserInfo
	scopeChecked bool
	scopeAllowed bool
	byTask       map[string]*bool
	gateways     map[gatewayTaskAuthorizationKey]*bool
	reviewed     int
	maxReviewed  int
}

func newAttentionDecisionChecker(h *Handlers, c fiber.Ctx) *attentionDecisionChecker {
	return &attentionDecisionChecker{
		h: h, c: c, ui: GetUserInfo(c), maxReviewed: h.attentionLimits().CapabilityTasks,
		byTask: map[string]*bool{}, gateways: map[gatewayTaskAuthorizationKey]*bool{},
	}
}

//go:fix inline

func (d *attentionDecisionChecker) capabilities(task *corev1alpha1.Task) (canApprove, canDecline *bool) {
	base := d.decide(task)
	if requireRequesterApprovesDelegatedWrite(task, d.ui) != nil {
		return new(false), base
	}
	return base, base
}

func (d *attentionDecisionChecker) decide(task *corev1alpha1.Task) *bool {
	if task == nil || !task.DeletionTimestamp.IsZero() {
		return new(false)
	}
	if !d.scopeChecked {
		d.scopeChecked = true
		d.scopeAllowed = d.h.authorizeContextTokenAction(d.c, "attentionDecideTaskApproval",
			d.h.contextTokenAuthorization.TaskUpdateScopes) == nil
	}
	if !d.scopeAllowed {
		return new(false)
	}
	key := string(task.UID) + "/" + task.Name
	if result, ok := d.byTask[key]; ok {
		return result
	}
	result := d.decideTask(task)
	d.byTask[key] = result
	return result
}

func (d *attentionDecisionChecker) decideTask(task *corev1alpha1.Task) *bool {
	access := d.h.taskAccess()
	identity, gatewayOwned, err := access.gatewayTaskIdentity(d.c, task)
	if err != nil {
		return nil
	}
	gatewayKey := gatewayTaskAuthorizationKey{
		GatewayNamespace: identity.GatewayNamespace, NamespaceUID: identity.NamespaceUID,
		GatewayName: identity.GatewayName, GatewayUID: identity.GatewayUID,
	}
	_, gatewayCached := d.gateways[gatewayKey]
	tokenReview := d.ui != nil && d.ui.AuthType == AuthTypeTokenReview
	if tokenReview || (gatewayOwned && !gatewayCached) {
		if d.reviewed >= d.maxReviewed {
			return nil
		}
		d.reviewed++
	}
	if tokenReview {
		policy := externalAPIPolicies["POST /api/v1/tasks/:id/approvals/:approvalID/decision"]
		for _, permission := range policy.permissions {
			name := ""
			if permission.nameParam != "" {
				name = task.Name
			}
			allowed, err := kubernetesResourceActionAllowed(d.c.Context(), d.h.clientset, d.ui, task.Namespace,
				permission.verb, permission.group, permission.resource, name)
			if err != nil {
				return nil
			}
			if !allowed {
				return new(false)
			}
		}
	}
	if !gatewayOwned {
		return new(true)
	}
	if result, ok := d.gateways[gatewayKey]; ok {
		return result
	}
	result := d.gatewayDecisionHint(access, task, identity)
	d.gateways[gatewayKey] = result
	return result
}

func (d *attentionDecisionChecker) gatewayDecisionHint(access taskAccess, task *corev1alpha1.Task, identity gatewayruntime.TaskOwnerIdentity) *bool {
	denial := func(err error) *bool {
		var fiberErr *fiber.Error
		if errors.As(err, &fiberErr) && (fiberErr.Code == fiber.StatusForbidden || fiberErr.Code == fiber.StatusNotFound) {
			return new(false)
		}
		return nil
	}
	if err := access.verifyCurrentGatewayTaskIdentity(d.c, task, identity); err != nil {
		return denial(err)
	}
	h := d.h
	for _, scopes := range [][]string{h.contextTokenAuthorization.GatewayOperateScopes, h.contextTokenAuthorization.GatewayReadScopes} {
		if err := h.authorizeContextTokenAction(d.c, "attentionDecideTaskApprovalGateway", scopes); err != nil {
			return denial(err)
		}
	}
	for _, verb := range []string{gatewayVerbGet, gatewayVerbUpdate} {
		allowed, err := kubernetesResourceActionAllowed(d.c.Context(), h.clientset, GetUserInfo(d.c), identity.GatewayNamespace,
			verb, gatewayv1alpha1.GroupVersion.Group, "gateways", identity.GatewayName)
		if err != nil {
			return nil
		}
		if !allowed {
			return new(false)
		}
	}
	return new(true)
}

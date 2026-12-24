package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/store"
)

const (
	taskListCursorPrefix = "orka1."

	taskListSortName   = "name"
	taskListSortNewest = "newest"

	taskListViewFull    = "full"
	taskListViewSummary = "summary"
	taskListViewCounts  = "counts"

	taskListGroupNeedsYou   = "needsYou"
	taskListGroupInProgress = "inProgress"
	taskListGroupFinished   = "finished"

	taskListMaxActiveWithin = 7 * 24 * time.Hour

	taskListMaxSearchLength = 256
	taskListMaxSearchTerms  = 8

	taskSummaryMessageLimit = 512

	errTaskListInvalidContinue = "invalid continue token for tasks; restart the list from the first page"
)

var taskListPhases = []corev1alpha1.TaskPhase{
	corev1alpha1.TaskPhasePending,
	corev1alpha1.TaskPhaseScheduled,
	corev1alpha1.TaskPhaseRunning,
	corev1alpha1.TaskPhaseFinalizing,
	corev1alpha1.TaskPhaseSucceeded,
	corev1alpha1.TaskPhaseFailed,
	corev1alpha1.TaskPhaseCancelled,
}

type taskListQuery struct {
	view   string
	sort   string
	phases map[corev1alpha1.TaskPhase]bool
	terms  []string
	active *bool
	group  string
	since  time.Time

	failedSince time.Time
}

func parseTaskListQuery(c fiber.Ctx) (*taskListQuery, error) {
	query := &taskListQuery{view: taskListViewFull, failedSince: time.Now().Add(-attentionDefaultSince)}
	switch view := strings.TrimSpace(c.Query("view", "")); view {
	case "", taskListViewFull:
	case taskListViewSummary, taskListViewCounts:
		query.view = view
	default:
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid view: expected full, summary, or counts")
	}
	switch sortMode := strings.TrimSpace(c.Query("sort", "")); sortMode {
	case "", taskListSortName, taskListSortNewest:
		query.sort = sortMode
	default:
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid sort: expected name or newest")
	}
	if raw := strings.TrimSpace(c.Query("phase", "")); raw != "" {
		query.phases = map[corev1alpha1.TaskPhase]bool{}
		for value := range strings.SplitSeq(raw, ",") {
			phase, ok := parseTaskListPhase(value)
			if !ok {
				return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid phase %q", strings.TrimSpace(value)))
			}
			query.phases[phase] = true
		}
	}
	if raw := strings.TrimSpace(c.Query("search", "")); raw != "" {
		if len(raw) > taskListMaxSearchLength {
			return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("search must be at most %d characters", taskListMaxSearchLength))
		}
		query.terms = strings.Fields(strings.ToLower(raw))
		if len(query.terms) > taskListMaxSearchTerms {
			return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("search must have at most %d terms", taskListMaxSearchTerms))
		}
	}
	if raw := strings.TrimSpace(c.Query("active", "")); raw != "" {
		active, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fiber.NewError(fiber.StatusBadRequest, "invalid active: expected true or false")
		}
		query.active = &active
	}
	switch group := strings.TrimSpace(c.Query("group", "")); group {
	case "", taskListGroupNeedsYou, taskListGroupInProgress, taskListGroupFinished:
		query.group = group
	default:
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid group: expected needsYou, inProgress, or finished")
	}
	if raw := strings.TrimSpace(c.Query("activeWithin", "")); raw != "" {
		window, err := time.ParseDuration(raw)
		if err != nil || window <= 0 || window > taskListMaxActiveWithin {
			return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("activeWithin must be a duration up to %s", taskListMaxActiveWithin))
		}
		query.since = time.Now().Add(-window)
	}
	return query, nil
}

func parseTaskListPhase(value string) (corev1alpha1.TaskPhase, bool) {
	value = strings.TrimSpace(value)
	for _, phase := range taskListPhases {
		if strings.EqualFold(value, string(phase)) {
			return phase, true
		}
	}
	return "", false
}

func (q *taskListQuery) sortMode() string {
	if q.sort == "" {
		return taskListSortName
	}
	return q.sort
}

func (q *taskListQuery) matches(task *corev1alpha1.Task) bool {
	phase := taskListPhase(task)
	if q.phases != nil && !q.phases[phase] {
		return false
	}
	if q.active != nil && taskListActive(task, phase) != *q.active {
		return false
	}
	if q.group != "" && taskListGroup(task, phase, q.failedSince) != q.group {
		return false
	}
	if !q.since.IsZero() && !taskListActiveSince(task, phase, q.since) {
		return false
	}
	if len(q.terms) == 0 {
		return true
	}
	agent := ""
	if task.Spec.AgentRef != nil {
		agent = strings.ToLower(task.Spec.AgentRef.Name)
	}
	name := strings.ToLower(task.Name)
	taskType := strings.ToLower(string(task.Spec.Type))
	phaseName := strings.ToLower(string(phase))
	for _, term := range q.terms {
		if !strings.Contains(name, term) && !strings.Contains(agent, term) &&
			!strings.HasPrefix(taskType, term) && !strings.HasPrefix(phaseName, term) {
			return false
		}
	}
	return true
}

func (q *taskListQuery) selectMatching(tasks []*corev1alpha1.Task) []*corev1alpha1.Task {
	if q.phases == nil && q.active == nil && q.group == "" && q.since.IsZero() && len(q.terms) == 0 {
		return tasks
	}
	matching := tasks[:0]
	for _, task := range tasks {
		if q.matches(task) {
			matching = append(matching, task)
		}
	}
	return matching
}

func taskListPhase(task *corev1alpha1.Task) corev1alpha1.TaskPhase {
	if task.Status.Phase == "" {
		return corev1alpha1.TaskPhasePending
	}
	return task.Status.Phase
}

func taskListActive(task *corev1alpha1.Task, phase corev1alpha1.TaskPhase) bool {
	if !phase.IsTerminal() {
		return true
	}
	if wait := task.Status.Wait; wait != nil && !wait.State.IsTerminal() {
		return true
	}
	return meta.IsStatusConditionTrue(task.Status.Conditions, corev1alpha1.TaskConditionWaitingForCapacity)
}

func taskListGroup(task *corev1alpha1.Task, phase corev1alpha1.TaskPhase, failedSince time.Time) string {
	switch {
	case phase == corev1alpha1.TaskPhaseFailed && !attentionTaskEndedAt(task).Before(failedSince),
		taskListAwaitsApproval(task, phase),
		phase == corev1alpha1.TaskPhaseRunning && strings.HasPrefix(task.Status.Message, attentionPodWaitingPrefix):
		return taskListGroupNeedsYou
	case phase.IsTerminal():
		return taskListGroupFinished
	default:
		return taskListGroupInProgress
	}
}

func taskListAwaitsApproval(task *corev1alpha1.Task, phase corev1alpha1.TaskPhase) bool {
	if !attentionApprovalCandidate(task) {
		return false
	}
	return !phase.IsTerminal() || task.Status.Wait.Deadline.IsZero() || time.Now().Before(task.Status.Wait.Deadline.Time)
}

func taskListActiveSince(task *corev1alpha1.Task, phase corev1alpha1.TaskPhase, since time.Time) bool {
	if !phase.IsTerminal() {
		return true
	}
	return task.Status.CompletionTime != nil && !task.Status.CompletionTime.Time.Before(since)
}

type taskListCursor struct {
	Sort      string `json:"s"`
	Scope     string `json:"ns"`
	Created   int64  `json:"t,omitempty"`
	Namespace string `json:"n"`
	Name      string `json:"k"`

	FailedSince int64 `json:"f,omitempty"`
}

func isTaskListCursor(token string) bool {
	return strings.HasPrefix(token, taskListCursorPrefix)
}

func encodeTaskListCursor(sortMode, scope string, failedSince time.Time, task *corev1alpha1.Task) string {
	cursor := taskListCursor{
		Sort: sortMode, Scope: scope, Namespace: task.Namespace, Name: task.Name, FailedSince: failedSince.UnixNano(),
	}
	if sortMode == taskListSortNewest {
		cursor.Created = task.CreationTimestamp.Unix()
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return taskListCursorPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func decodeTaskListCursor(token, sortMode, scope string) (*taskListCursor, error) {
	invalid := fiber.NewError(fiber.StatusBadRequest, errTaskListInvalidContinue)
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, taskListCursorPrefix))
	if err != nil {
		return nil, invalid
	}
	cursor := &taskListCursor{}
	if err := json.Unmarshal(raw, cursor); err != nil {
		return nil, invalid
	}
	if cursor.Sort != sortMode || cursor.Scope != scope || cursor.Name == "" {
		return nil, invalid
	}
	return cursor, nil
}

func (cursor *taskListCursor) before(task *corev1alpha1.Task) bool {
	if cursor.Sort == taskListSortNewest {
		if created := task.CreationTimestamp.Unix(); created != cursor.Created {
			return created < cursor.Created
		}
	}
	return compareTaskKeys(cursor.Namespace, cursor.Name, task.Namespace, task.Name) < 0
}

func compareTaskKeys(leftNamespace, leftName, rightNamespace, rightName string) int {
	if leftNamespace == rightNamespace {
		return strings.Compare(leftName, rightName)
	}
	return strings.Compare(leftNamespace+"/", rightNamespace+"/")
}

func compareTasksByName(left, right *corev1alpha1.Task) int {
	return compareTaskKeys(left.Namespace, left.Name, right.Namespace, right.Name)
}

func compareTasksNewestFirst(left, right *corev1alpha1.Task) int {
	if leftCreated, rightCreated := left.CreationTimestamp.Unix(), right.CreationTimestamp.Unix(); leftCreated != rightCreated {
		if leftCreated > rightCreated {
			return -1
		}
		return 1
	}
	return compareTasksByName(left, right)
}

func sortTaskList(tasks []*corev1alpha1.Task, sortMode string) {
	if sortMode == taskListSortNewest {
		slices.SortFunc(tasks, compareTasksNewestFirst)
		return
	}
	slices.SortFunc(tasks, compareTasksByName)
}

type taskListAccess struct {
	h                     *Handlers
	c                     fiber.Ctx
	gatewayAuthorizations map[gatewayTaskAuthorizationKey]bool
}

func (h *Handlers) newTaskListAccess(c fiber.Ctx) *taskListAccess {
	return &taskListAccess{h: h, c: c, gatewayAuthorizations: map[gatewayTaskAuthorizationKey]bool{}}
}

func (a *taskListAccess) readable(tasks []*corev1alpha1.Task) ([]*corev1alpha1.Task, error) {
	var candidates []*corev1alpha1.Task
	for _, task := range tasks {
		allowed := true
		if a.h.contextTokenAuthorization.Enabled() {
			var err error
			allowed, err = a.h.contextTokenAllowsLoadedTask(a.c, "listTasks", task)
			if err != nil {
				return nil, err
			}
		}
		if allowed && !ahpTaskHidden(GetUserInfo(a.c), task) {
			candidates = append(candidates, task)
		}
	}
	a.h.prefetchGatewayTaskEvents(a.c, candidates)
	readable := make([]*corev1alpha1.Task, 0, len(candidates))
	for _, task := range candidates {
		allowed, err := a.h.taskAccess().gatewayTaskReadableCached(a.c, "listTasks", task, a.gatewayAuthorizations)
		if err != nil {
			return nil, err
		}
		if allowed {
			readable = append(readable, task)
		}
	}
	return readable, nil
}

func (h *Handlers) contextTokenScopesLoadedTasks(c fiber.Ctx) bool {
	if !h.contextTokenAuthorization.Enabled() {
		return false
	}
	ui := GetUserInfo(c)
	return ui != nil && ui.AuthType == AuthTypeContextToken && ui.ContextToken != nil
}

func (h *Handlers) cachedTaskSnapshot(c fiber.Ctx, opts *client.ListOptions) ([]*corev1alpha1.Task, error) {
	listOpts := &client.ListOptions{Namespace: opts.Namespace, LabelSelector: opts.LabelSelector}
	if !h.contextTokenScopesLoadedTasks(c) {
		shared := true
		listOpts.UnsafeDisableDeepCopy = &shared
	}
	taskList := &corev1alpha1.TaskList{}
	if err := h.client.List(c.Context(), taskList, listOpts); err != nil {
		return nil, listPageError("tasks", err)
	}
	tasks := make([]*corev1alpha1.Task, len(taskList.Items))
	for i := range taskList.Items {
		tasks[i] = &taskList.Items[i]
	}
	return h.withoutHiddenTeammateTurns(c, tasks), nil
}

func (h *Handlers) listTasksFromReader(
	c fiber.Ctx, opts *client.ListOptions, query *taskListQuery, access *taskListAccess,
) ([]*corev1alpha1.Task, string, error) {
	ctx := c.Context()
	return collectAuthorizedPages(opts.Limit, opts.Continue, func(continueToken string, pageLimit int64) ([]*corev1alpha1.Task, string, error) {
		taskList := &corev1alpha1.TaskList{}
		pageOpts := *opts
		pageOpts.Continue = continueToken
		pageOpts.Limit = pageLimit
		if err := h.listPage(ctx, taskList, &pageOpts, "tasks"); err != nil {
			return nil, "", err
		}
		tasks := make([]*corev1alpha1.Task, len(taskList.Items))
		for i := range taskList.Items {
			tasks[i] = &taskList.Items[i]
		}
		readable, err := access.readable(query.selectMatching(h.withoutHiddenTeammateTurns(c, tasks)))
		if err != nil {
			return nil, "", err
		}
		return readable, taskList.Continue, nil
	})
}

func (h *Handlers) listTasksFromCache(
	c fiber.Ctx, opts *client.ListOptions, query *taskListQuery, access *taskListAccess,
) ([]*corev1alpha1.Task, string, error) {
	sortMode := query.sortMode()
	var cursor *taskListCursor
	if opts.Continue != "" {
		decoded, err := decodeTaskListCursor(opts.Continue, sortMode, opts.Namespace)
		if err != nil {
			return nil, "", err
		}
		cursor = decoded
		if cursor.FailedSince != 0 {
			query.failedSince = time.Unix(0, cursor.FailedSince)
		}
	}
	snapshot, err := h.cachedTaskSnapshot(c, opts)
	if err != nil {
		return nil, "", err
	}
	matching := query.selectMatching(snapshot)
	sortTaskList(matching, sortMode)
	start := 0
	if cursor != nil {
		start = sort.Search(len(matching), func(i int) bool { return cursor.before(matching[i]) })
	}
	tasks, next, err := collectAuthorizedPages(opts.Limit, strconv.Itoa(start), func(position string, pageLimit int64) ([]*corev1alpha1.Task, string, error) {
		offset, err := strconv.Atoi(position)
		if err != nil {
			return nil, "", fiber.NewError(fiber.StatusInternalServerError, "failed to list tasks: invalid snapshot position")
		}
		end := min(offset+int(pageLimit), len(matching))
		readable, err := access.readable(matching[offset:end])
		if err != nil {
			return nil, "", err
		}
		if end >= len(matching) {
			return readable, "", nil
		}
		return readable, strconv.Itoa(end), nil
	})
	if err != nil || next == "" {
		return tasks, "", err
	}
	end, err := strconv.Atoi(next)
	if err != nil || end < 1 || end > len(matching) {
		return nil, "", fiber.NewError(fiber.StatusInternalServerError, "failed to list tasks: invalid snapshot position")
	}
	return tasks, encodeTaskListCursor(sortMode, opts.Namespace, query.failedSince, matching[end-1]), nil
}

type taskListCounts struct {
	Total  int                            `json:"total"`
	Active int                            `json:"active"`
	Phases map[corev1alpha1.TaskPhase]int `json:"phases"`
	Groups map[string]int                 `json:"groups"`
}

type taskListCountsResponse struct {
	Items    []taskSummary  `json:"items"`
	Metadata ListMeta       `json:"metadata"`
	Counts   taskListCounts `json:"counts"`
}

func (h *Handlers) countTasks(
	c fiber.Ctx, opts *client.ListOptions, query *taskListQuery, access *taskListAccess,
) (*taskListCounts, error) {
	snapshot, err := h.cachedTaskSnapshot(c, opts)
	if err != nil {
		return nil, err
	}
	matching := query.selectMatching(snapshot)
	visible := make([]*corev1alpha1.Task, 0, len(matching))
	for start := 0; start < len(matching); start += store.MaxGatewayTaskKeys {
		if err := c.Context().Err(); err != nil {
			return nil, err
		}
		readable, err := access.readable(matching[start:min(start+store.MaxGatewayTaskKeys, len(matching))])
		if err != nil {
			return nil, err
		}
		visible = append(visible, readable...)
	}
	counts := &taskListCounts{Total: len(visible), Phases: map[corev1alpha1.TaskPhase]int{}, Groups: map[string]int{}}
	for _, task := range visible {
		phase := taskListPhase(task)
		counts.Phases[phase]++
		counts.Groups[taskListGroup(task, phase, query.failedSince)]++
		if taskListActive(task, phase) {
			counts.Active++
		}
	}
	return counts, nil
}

type taskSummary struct {
	Metadata taskSummaryMetadata `json:"metadata"`
	Spec     taskSummarySpec     `json:"spec"`
	Status   taskSummaryStatus   `json:"status"`
}

type taskSummaryMetadata struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               types.UID         `json:"uid,omitempty"`
	CreationTimestamp metav1.Time       `json:"creationTimestamp"`
	DeletionTimestamp *metav1.Time      `json:"deletionTimestamp,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
}

type taskSummarySpec struct {
	Type     corev1alpha1.TaskType        `json:"type"`
	AgentRef *corev1alpha1.AgentReference `json:"agentRef,omitempty"`
	Priority *int32                       `json:"priority,omitempty"`
	Schedule string                       `json:"schedule,omitempty"`
	Suspend  *bool                        `json:"suspend,omitempty"`
}

type taskSummaryStatus struct {
	Phase          corev1alpha1.TaskPhase `json:"phase,omitempty"`
	StartTime      *metav1.Time           `json:"startTime,omitempty"`
	CompletionTime *metav1.Time           `json:"completionTime,omitempty"`
	Message        string                 `json:"message,omitempty"`
	Conditions     []taskSummaryCondition `json:"conditions,omitempty"`
	Wait           *taskSummaryWait       `json:"wait,omitempty"`
	ChildTasks     []taskSummaryChild     `json:"childTasks,omitempty"`
}

type taskSummaryCondition struct {
	Type               string                 `json:"type"`
	Status             metav1.ConditionStatus `json:"status"`
	Reason             string                 `json:"reason,omitempty"`
	Message            string                 `json:"message,omitempty"`
	LastTransitionTime metav1.Time            `json:"lastTransitionTime"`
}

type taskSummaryWait struct {
	State      corev1alpha1.TaskWaitState `json:"state"`
	Kind       corev1alpha1.TaskWaitKind  `json:"kind"`
	References []string                   `json:"references,omitempty"`
	Deadline   metav1.Time                `json:"deadline"`
}

type taskSummaryChild struct {
	Name  string                 `json:"name"`
	Agent string                 `json:"agent"`
	Phase corev1alpha1.TaskPhase `json:"phase"`
}

func summarizeTask(task *corev1alpha1.Task) taskSummary {
	summary := taskSummary{
		Metadata: taskSummaryMetadata{
			Name:              task.Name,
			Namespace:         task.Namespace,
			UID:               task.UID,
			CreationTimestamp: task.CreationTimestamp,
			DeletionTimestamp: task.DeletionTimestamp,
			Labels:            task.Labels,
		},
		Spec: taskSummarySpec{
			Type:     task.Spec.Type,
			AgentRef: task.Spec.AgentRef,
			Priority: task.Spec.Priority,
			Schedule: task.Spec.Schedule,
			Suspend:  task.Spec.Suspend,
		},
		Status: taskSummaryStatus{
			Phase:          task.Status.Phase,
			StartTime:      task.Status.StartTime,
			CompletionTime: task.Status.CompletionTime,
			Message:        truncateTaskSummaryMessage(task.Status.Message),
		},
	}
	if len(task.Status.Conditions) > 0 {
		summary.Status.Conditions = make([]taskSummaryCondition, len(task.Status.Conditions))
		for i := range task.Status.Conditions {
			condition := &task.Status.Conditions[i]
			summary.Status.Conditions[i] = taskSummaryCondition{
				Type: condition.Type, Status: condition.Status, Reason: condition.Reason, LastTransitionTime: condition.LastTransitionTime,
			}
			if condition.Type == controller.ConditionTypeWaitingForApproval && condition.Status == metav1.ConditionTrue {
				summary.Status.Conditions[i].Message = truncateTaskSummaryMessage(condition.Message)
			}
		}
	}
	if wait := task.Status.Wait; wait != nil {
		summary.Status.Wait = &taskSummaryWait{State: wait.State, Kind: wait.Kind, References: wait.References, Deadline: wait.Deadline}
	}
	if len(task.Status.ChildTasks) > 0 {
		summary.Status.ChildTasks = make([]taskSummaryChild, len(task.Status.ChildTasks))
		for i := range task.Status.ChildTasks {
			child := &task.Status.ChildTasks[i]
			summary.Status.ChildTasks[i] = taskSummaryChild{Name: child.Name, Agent: child.Agent, Phase: child.Phase}
		}
	}
	return summary
}

func truncateTaskSummaryMessage(message string) string {
	if len(message) <= taskSummaryMessageLimit {
		return message
	}
	return strings.ToValidUTF8(message[:taskSummaryMessageLimit], "")
}

func renderTaskList(view string, tasks []*corev1alpha1.Task) any {
	if view == taskListViewSummary {
		items := make([]taskSummary, len(tasks))
		for i, task := range tasks {
			items[i] = summarizeTask(visibleTaskView(task))
		}
		return items
	}
	items := make([]corev1alpha1.Task, len(tasks))
	for i, task := range tasks {
		items[i] = *visibleTaskView(task)
		items[i].ManagedFields = nil
	}
	return items
}

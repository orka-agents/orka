package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

type taskCacheStub struct {
	client.Client
	tasks        []*corev1alpha1.Task
	lists        atomic.Int64
	sharedLists  atomic.Int64
	limitedLists atomic.Int64
}

func (c *taskCacheStub) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	if options.Continue != "" {
		return errors.New("continue list option is not supported by the cache")
	}
	c.lists.Add(1)
	if options.Limit > 0 {
		c.limitedLists.Add(1)
	}
	shared := options.UnsafeDisableDeepCopy != nil && *options.UnsafeDisableDeepCopy
	if shared {
		c.sharedLists.Add(1)
	}
	objects := make([]runtime.Object, 0, len(c.tasks))
	for _, task := range c.tasks {
		if options.Limit > 0 && int64(len(objects)) >= options.Limit {
			break
		}
		if !taskStubSelected(task, &options) {
			continue
		}
		if shared {
			objects = append(objects, task)
			continue
		}
		objects = append(objects, task.DeepCopyObject())
	}
	if err := meta.SetList(list, objects); err != nil {
		return err
	}
	list.SetContinue(cacheContinueUnsupported)
	return nil
}

type taskAPIServerStub struct {
	client.Reader
	tasks []*corev1alpha1.Task
	lists atomic.Int64
}

func (r *taskAPIServerStub) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	r.lists.Add(1)
	offset := 0
	if options.Continue != "" {
		parsed, err := strconv.Atoi(options.Continue)
		if err != nil {
			return fmt.Errorf("invalid continue token %q", options.Continue)
		}
		offset = parsed
	}
	objects := make([]runtime.Object, 0, options.Limit)
	next := ""
	for i := offset; i < len(r.tasks); i++ {
		if options.Limit > 0 && int64(len(objects)) >= options.Limit {
			next = strconv.Itoa(i)
			break
		}
		if taskStubSelected(r.tasks[i], &options) {
			objects = append(objects, r.tasks[i].DeepCopyObject())
		}
	}
	if err := meta.SetList(list, objects); err != nil {
		return err
	}
	list.SetContinue(next)
	return nil
}

func taskStubSelected(task *corev1alpha1.Task, options *client.ListOptions) bool {
	if options.Namespace != "" && task.Namespace != options.Namespace {
		return false
	}
	return options.LabelSelector == nil || options.LabelSelector.Matches(k8slabels.Set(task.Labels))
}

type taskListTestEnv struct {
	app    *fiber.App
	h      *Handlers
	cache  *taskCacheStub
	server *taskAPIServerStub
	caller *UserInfo
}

func newTaskListTestEnv(t *testing.T, withAPIReader bool, tasks ...*corev1alpha1.Task) *taskListTestEnv {
	t.Helper()
	sorted := append([]*corev1alpha1.Task(nil), tasks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	reversed := make([]*corev1alpha1.Task, len(sorted))
	for i, task := range sorted {
		reversed[len(sorted)-1-i] = task
	}
	env := &taskListTestEnv{cache: &taskCacheStub{tasks: reversed}, server: &taskAPIServerStub{tasks: sorted}}
	config := HandlersConfig{Client: env.cache}
	if withAPIReader {
		config.APIReader = env.server
	}
	env.h = NewHandlers(config)
	env.app = fiber.New()
	env.app.Use(func(c fiber.Ctx) error {
		if env.caller != nil {
			c.Locals(UserInfoContextKey, env.caller)
		}
		return c.Next()
	})
	env.app.Get("/tasks", env.h.ListTasks)
	return env
}

type taskListTestPage struct {
	status   int
	raw      string
	items    []map[string]any
	names    []string
	next     string
	counts   *taskListCounts
	errorMsg string
}

func (e *taskListTestEnv) get(t *testing.T, query string) taskListTestPage {
	t.Helper()
	target := "/tasks?namespace=default"
	if query != "" {
		target += "&" + query
	}
	resp, err := e.app.Test(httptest.NewRequest(http.MethodGet, target, nil), testRequestConfig)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	page := taskListTestPage{status: resp.StatusCode, raw: string(body)}
	if resp.StatusCode != http.StatusOK {
		page.errorMsg = string(body)
		return page
	}
	var decoded struct {
		Items    []map[string]any `json:"items"`
		Metadata ListMeta         `json:"metadata"`
		Counts   *taskListCounts  `json:"counts"`
	}
	require.NoError(t, json.Unmarshal(body, &decoded), string(body))
	require.NotNil(t, decoded.Items, "items must always be an array: %s", body)
	require.Nil(t, decoded.Metadata.RemainingItemCount)
	page.items, page.next, page.counts = decoded.Items, decoded.Metadata.Continue, decoded.Counts
	for _, item := range decoded.Items {
		metadata, _ := item["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		require.NotEmpty(t, name)
		page.names = append(page.names, name)
	}
	return page
}

func (e *taskListTestEnv) walk(t *testing.T, query string) [][]string {
	t.Helper()
	return e.walkFrom(t, query, "")
}

func (e *taskListTestEnv) walkFrom(t *testing.T, query, next string) [][]string {
	t.Helper()
	var pages [][]string
	for {
		target := query
		if next != "" {
			target += "&continue=" + url.QueryEscape(next)
		}
		page := e.get(t, target)
		require.Equal(t, http.StatusOK, page.status, page.errorMsg)
		pages = append(pages, page.names)
		if page.next == "" {
			return pages
		}
		require.Less(t, len(pages), 50, "continue tokens did not terminate")
		next = page.next
	}
}

func listTestTask(name string, mutate ...func(*corev1alpha1.Task)) *corev1alpha1.Task {
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeContainer, Image: "busybox"},
	}
	for _, apply := range mutate {
		apply(task)
	}
	return task
}

func listTestCreated(offset time.Duration) func(*corev1alpha1.Task) {
	return func(task *corev1alpha1.Task) {
		task.CreationTimestamp = metav1.NewTime(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).Add(offset))
	}
}

func listTestPhase(phase corev1alpha1.TaskPhase) func(*corev1alpha1.Task) {
	return func(task *corev1alpha1.Task) { task.Status.Phase = phase }
}

func listTestItems(count int) []*corev1alpha1.Task {
	tasks := make([]*corev1alpha1.Task, count)
	for i := range count {
		tasks[i] = listTestTask(fmt.Sprintf("item-%d", i))
	}
	return tasks
}

func TestListTasksPagesFromCacheInAPIServerOrder(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true, listTestItems(5)...)
	want := [][]string{{"item-0", "item-1"}, {"item-2", "item-3"}, {"item-4"}}

	require.Equal(t, want, env.walk(t, "limit=2"))
	require.Zero(t, env.server.lists.Load(), "a list without a continue token must not reach the API server")
	require.EqualValues(t, 3, env.cache.lists.Load())
	require.Zero(t, env.cache.limitedLists.Load(), "the cache truncates before sorting, so it must never be given a limit")

	require.Equal(t, want, env.walkFrom(t, "limit=2", "0"), "the API server path must list the same pages")
	require.EqualValues(t, 3, env.server.lists.Load())
	require.EqualValues(t, 3, env.cache.lists.Load(), "an API server continue token must stay on the API server")
}

func TestListTasksPagesFromCacheWithoutAPIReader(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, false, listTestItems(4)...)

	require.Equal(t, [][]string{{"item-0", "item-1"}, {"item-2", "item-3"}}, env.walk(t, "limit=2"))
	require.Zero(t, env.cache.limitedLists.Load())

	page := env.get(t, "limit=2&continue=2")
	require.Equal(t, http.StatusBadRequest, page.status, "an API server continue token cannot have been issued without an API reader")
}

func TestListTasksRejectsCursorsFromAnotherList(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true, listTestItems(4)...)
	byName := env.get(t, "limit=2").next
	newest := env.get(t, "limit=2&sort=newest").next
	require.True(t, strings.HasPrefix(byName, taskListCursorPrefix))
	require.True(t, strings.HasPrefix(newest, taskListCursorPrefix))
	otherNamespace := encodeTaskListCursor(taskListSortName, "other", time.Now(), listTestTask("item-1"))
	unnamed := taskListCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"s":"name","ns":"default"}`))

	for name, query := range map[string]string{
		"not base64":            "limit=2&continue=" + taskListCursorPrefix + "!!",
		"not json":              "limit=2&continue=" + taskListCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte("nope")),
		"no key":                "limit=2&continue=" + unnamed,
		"other sort":            "limit=2&continue=" + newest,
		"other sort, reversed":  "limit=2&sort=newest&continue=" + byName,
		"other namespace":       "limit=2&continue=" + otherNamespace,
		"api server and newest": "limit=2&sort=newest&continue=2",
		"counts":                "view=counts&continue=" + byName,
		"limit zero":            "limit=0&continue=" + byName,
	} {
		page := env.get(t, query)
		require.Equal(t, http.StatusBadRequest, page.status, name)
	}
	require.Zero(t, env.server.lists.Load(), "a rejected cursor must not reach the API server")
}

func TestListTasksNewestFirstUsesAKeysetCursor(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true,
		listTestTask("old", listTestCreated(0)),
		listTestTask("tie-b", listTestCreated(time.Hour)),
		listTestTask("tie-a", listTestCreated(time.Hour)),
		listTestTask("recent", listTestCreated(2*time.Hour)),
		listTestTask("newest", listTestCreated(3*time.Hour)),
	)
	require.Equal(t, [][]string{{"newest", "recent"}, {"tie-a", "tie-b"}, {"old"}}, env.walk(t, "limit=2&sort=newest"))
	require.Zero(t, env.server.lists.Load())

	first := env.get(t, "limit=2&sort=newest")
	require.Equal(t, []string{"newest", "recent"}, first.names)
	env.cache.tasks = append(env.cache.tasks, listTestTask("arrived", listTestCreated(4*time.Hour)))
	kept := env.cache.tasks[:0]
	for _, task := range env.cache.tasks {
		if task.Name != "recent" {
			kept = append(kept, task)
		}
	}
	env.cache.tasks = kept
	second := env.get(t, "limit=2&sort=newest&continue="+url.QueryEscape(first.next))
	require.Equal(t, []string{"tie-a", "tie-b"}, second.names,
		"a Task created or deleted between pages must not repeat or skip the Tasks after the cursor")
	require.Equal(t, []string{"arrived", "newest"}, env.get(t, "limit=2&sort=newest").names)
}

func TestListTasksSortsAnUnpagedList(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true,
		listTestTask("a", listTestCreated(0)), listTestTask("b", listTestCreated(2*time.Hour)), listTestTask("c", listTestCreated(time.Hour)),
	)
	require.Equal(t, []string{"b", "c", "a"}, env.get(t, "limit=0&sort=newest").names)
	require.Equal(t, []string{"a", "b", "c"}, env.get(t, "limit=0&sort=name").names)
	require.ElementsMatch(t, []string{"a", "b", "c"}, env.get(t, "limit=0").names)
	require.Zero(t, env.server.lists.Load())
}

func TestListTasksFilters(t *testing.T) {
	t.Parallel()
	waiting := func(kind corev1alpha1.TaskWaitKind, state corev1alpha1.TaskWaitState) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) {
			task.Status.Wait = &corev1alpha1.TaskWaitStatus{Kind: kind, State: state}
		}
	}
	agent := func(task *corev1alpha1.Task) { task.Spec.Type = corev1alpha1.TaskTypeAgent }
	env := newTaskListTestEnv(t, true,
		listTestTask("build-api", listTestPhase(corev1alpha1.TaskPhaseRunning)),
		listTestTask("build-ui", listTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		listTestTask("deploy", listTestPhase(corev1alpha1.TaskPhaseFailed), agent),
		listTestTask("fresh"),
		listTestTask("nightly", listTestPhase(corev1alpha1.TaskPhaseScheduled)),
		listTestTask("parked", listTestPhase(corev1alpha1.TaskPhaseSucceeded), agent, waiting(corev1alpha1.TaskWaitKindTasks, corev1alpha1.TaskWaitStateWaiting)),
		listTestTask("queued", listTestPhase(corev1alpha1.TaskPhaseFailed), func(task *corev1alpha1.Task) {
			task.Status.Conditions = []metav1.Condition{{Type: corev1alpha1.TaskConditionWaitingForCapacity, Status: metav1.ConditionTrue}}
		}),
		listTestTask("resumed", listTestPhase(corev1alpha1.TaskPhaseSucceeded), waiting(corev1alpha1.TaskWaitKindTimer, corev1alpha1.TaskWaitStateResumed)),
	)
	for query, want := range map[string][]string{
		"phase=Running":              {"build-api"},
		"phase=pending":              {"fresh"},
		"phase=Succeeded,Failed":     {"build-ui", "deploy", "parked", "queued", "resumed"},
		"phase=Scheduled,%20Running": {"build-api", "nightly"},
		"search=build":               {"build-api", "build-ui"},
		"search=BUILD%20succ":        {"build-ui"},
		"search=agent":               {"deploy", "parked"},
		"search=pend":                {"fresh"},
		"search=api%20succ":          nil,
		"active=true":                {"build-api", "fresh", "nightly", "parked", "queued"},
		"active=false":               {"build-ui", "deploy", "resumed"},
		"active=true&phase=Failed":   {"queued"},
		"labelSelector=missing":      nil,
	} {
		for _, paging := range []string{"limit=100", "limit=0&sort=name", "limit=100&continue=0"} {
			page := env.get(t, paging+"&"+query)
			require.Equal(t, http.StatusOK, page.status, "%s&%s: %s", paging, query, page.errorMsg)
			require.Equal(t, want, page.names, "%s&%s", paging, query)
		}
	}
	require.Equal(t, [][]string{{"build-api", "fresh"}, {"nightly", "parked"}, {"queued"}}, env.walk(t, "limit=2&active=true"))

	for _, query := range []string{
		"phase=Done", "phase=Running,", "active=maybe", "view=tiny", "sort=oldest",
		"search=" + strings.Repeat("a", taskListMaxSearchLength+1), "search=a%20b%20c%20d%20e%20f%20g%20h%20i",
	} {
		require.Equal(t, http.StatusBadRequest, env.get(t, query).status, query)
	}
}

func TestListTasksSummaryViewKeepsOnlyListFields(t *testing.T) {
	t.Parallel()
	priority := int32(7)
	suspend := true
	deadline := metav1.NewTime(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
	started := metav1.NewTime(time.Date(2026, 3, 1, 12, 5, 0, 0, time.UTC))
	task := listTestTask("summary", listTestCreated(0), listTestPhase(corev1alpha1.TaskPhaseSucceeded), func(task *corev1alpha1.Task) {
		task.Labels = map[string]string{"team": "core"}
		task.Annotations = map[string]string{"note": "private-annotation"}
		task.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "orka-controller"}}
		task.Spec = corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "the-secret-prompt", AgentRef: &corev1alpha1.AgentReference{Name: "coder"},
			Priority: &priority, Schedule: "0 * * * *", Suspend: &suspend,
		}
		task.Status.StartTime = &started
		task.Status.Message = strings.Repeat("m", taskSummaryMessageLimit-1) + "éé"
		task.Status.Conditions = []metav1.Condition{{
			Type: "WaitingForApproval", Status: metav1.ConditionTrue, Reason: "Parked", Message: "the-condition-message", LastTransitionTime: started,
		}}
		task.Status.Wait = &corev1alpha1.TaskWaitStatus{
			Kind: corev1alpha1.TaskWaitKindApproval, State: corev1alpha1.TaskWaitStateWaiting, References: []string{"approval-1"},
			Deadline: deadline, PromptID: "the-prompt-id",
		}
		task.Status.ChildTasks = []corev1alpha1.ChildTaskStatus{{Name: "child", Agent: "worker", Phase: corev1alpha1.TaskPhaseSucceeded, Result: "the-child-result"}}
	})
	env := newTaskListTestEnv(t, true, task)

	for _, paging := range []string{"limit=10", "limit=0", "limit=10&continue=0"} {
		page := env.get(t, paging+"&view=summary")
		require.Equal(t, http.StatusOK, page.status, page.errorMsg)
		require.Len(t, page.items, 1)
		want := map[string]any{
			"metadata": map[string]any{
				"name": "summary", "namespace": "default", "uid": "summary-uid", "creationTimestamp": "2026-03-01T12:00:00Z",
				"labels": map[string]any{"team": "core"},
			},
			"spec": map[string]any{
				"type": "agent", "agentRef": map[string]any{"name": "coder"}, "priority": float64(7), "schedule": "0 * * * *", "suspend": true,
			},
			"status": map[string]any{
				"phase": "Succeeded", "startTime": "2026-03-01T12:05:00Z", "message": strings.Repeat("m", taskSummaryMessageLimit-1),
				"conditions": []any{map[string]any{
					"type": "WaitingForApproval", "status": "True", "reason": "Parked", "message": "the-condition-message", "lastTransitionTime": "2026-03-01T12:05:00Z",
				}},
				"wait": map[string]any{
					"state": "Waiting", "kind": "Approval", "references": []any{"approval-1"}, "deadline": "2026-03-02T00:00:00Z",
				},
				"childTasks": []any{map[string]any{"name": "child", "agent": "worker", "phase": "Succeeded"}},
			},
		}
		require.Equal(t, want, page.items[0], paging)
	}

	full := env.get(t, "limit=10")
	require.Contains(t, full.raw, "the-secret-prompt")
	require.Contains(t, full.raw, "the-child-result")
	require.NotContains(t, full.raw, "managedFields")
	require.Equal(t, full.raw, env.get(t, "limit=10&view=full").raw)
}

func TestListTasksCounts(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true,
		listTestTask("a", listTestCreated(0), listTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		listTestTask("b", listTestCreated(time.Hour), listTestPhase(corev1alpha1.TaskPhaseSucceeded)),
		listTestTask("c", listTestCreated(2*time.Hour), listTestPhase(corev1alpha1.TaskPhaseFailed)),
		listTestTask("d", listTestCreated(3*time.Hour), listTestPhase(corev1alpha1.TaskPhaseRunning)),
		listTestTask("e", listTestCreated(4*time.Hour)),
		listTestTask("undated", listTestPhase(corev1alpha1.TaskPhaseRunning)),
	)
	page := env.get(t, "view=counts")
	require.Equal(t, http.StatusOK, page.status, page.errorMsg)
	require.Empty(t, page.items)
	require.Empty(t, page.next)
	require.NotNil(t, page.counts)
	require.Equal(t, 6, page.counts.Total)
	require.Equal(t, 3, page.counts.Active)
	require.Equal(t, map[corev1alpha1.TaskPhase]int{
		corev1alpha1.TaskPhaseSucceeded: 2, corev1alpha1.TaskPhaseFailed: 1, corev1alpha1.TaskPhaseRunning: 2, corev1alpha1.TaskPhasePending: 1,
	}, page.counts.Phases)
	require.Zero(t, env.server.lists.Load())
	require.Zero(t, env.cache.limitedLists.Load())

	filtered := env.get(t, "view=counts&phase=Succeeded,Failed&limit=1")
	require.Equal(t, 3, filtered.counts.Total)
	require.Zero(t, filtered.counts.Active)

	empty := newTaskListTestEnv(t, true).get(t, "view=counts")
	require.Equal(t, http.StatusOK, empty.status)
	require.Zero(t, empty.counts.Total)
	require.Empty(t, empty.counts.Phases)
	require.Contains(t, empty.raw, `"items":[]`)
	require.Contains(t, empty.raw, `"phases":{}`)
}

func TestListTasksGroupsMatchTheDashboard(t *testing.T) {
	t.Parallel()
	approval := func(state corev1alpha1.TaskWaitState, deadline time.Duration) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) {
			task.Status.Wait = &corev1alpha1.TaskWaitStatus{
				Kind: corev1alpha1.TaskWaitKindApproval, State: state, References: []string{"approval-1"},
				Deadline: metav1.NewTime(time.Now().Add(deadline)),
			}
		}
	}
	message := func(text string) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) { task.Status.Message = text }
	}
	condition := func(task *corev1alpha1.Task) {
		task.Status.Conditions = []metav1.Condition{{Type: "WaitingForApproval", Status: metav1.ConditionTrue}}
	}
	deleting := func(task *corev1alpha1.Task) {
		now := metav1.Now()
		task.DeletionTimestamp = &now
		task.Finalizers = []string{"orka.ai/test"}
	}
	coder := func(task *corev1alpha1.Task) { task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: "Night-Coder"} }
	ended := func(ago time.Duration) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) {
			at := metav1.NewTime(time.Now().Add(-ago))
			task.Status.CompletionTime = &at
		}
	}
	env := newTaskListTestEnv(t, true,
		listTestTask("cancelled", listTestPhase(corev1alpha1.TaskPhaseCancelled)),
		listTestTask("condition", listTestPhase(corev1alpha1.TaskPhaseRunning), condition),
		listTestTask("deleting", listTestPhase(corev1alpha1.TaskPhaseRunning), condition, deleting),
		listTestTask("done-condition", listTestPhase(corev1alpha1.TaskPhaseSucceeded), condition, ended(8*time.Hour)),
		listTestTask("expired", listTestPhase(corev1alpha1.TaskPhaseSucceeded), approval(corev1alpha1.TaskWaitStateWaiting, -time.Hour)),
		listTestTask("failed", listTestPhase(corev1alpha1.TaskPhaseFailed), coder, ended(time.Hour)),
		listTestTask("fresh"),
		listTestTask("message", listTestPhase(corev1alpha1.TaskPhaseRunning), message("waiting for approval a for b")),
		listTestTask("parked", listTestPhase(corev1alpha1.TaskPhaseSucceeded), approval(corev1alpha1.TaskWaitStateWaiting, time.Hour)),
		listTestTask("pod", listTestPhase(corev1alpha1.TaskPhaseRunning), message("pod waiting: ImagePullBackOff")),
		listTestTask("pod-done", listTestPhase(corev1alpha1.TaskPhaseSucceeded), message("pod waiting: ImagePullBackOff"), ended(time.Minute)),
	)
	for query, want := range map[string][]string{
		"group=needsYou":                  {"condition", "failed", "message", "parked", "pod"},
		"group=inProgress":                {"deleting", "fresh"},
		"group=finished":                  {"cancelled", "done-condition", "expired", "pod-done"},
		"group=needsYou&phase=Failed":     {"failed"},
		"search=coder":                    {"failed"},
		"search=night%20fail":             {"failed"},
		"activeWithin=6h":                 {"condition", "deleting", "failed", "fresh", "message", "pod", "pod-done"},
		"activeWithin=30m&group=finished": {"pod-done"},
	} {
		page := env.get(t, query)
		require.Equal(t, http.StatusOK, page.status, "%s: %s", query, page.errorMsg)
		require.Equal(t, want, page.names, query)
	}
	require.Equal(t, map[string]int{"needsYou": 5, "inProgress": 2, "finished": 4}, env.get(t, "view=counts").counts.Groups)
	for _, query := range []string{"group=other", "activeWithin=soon", "activeWithin=-1h", "activeWithin=200h"} {
		require.Equal(t, http.StatusBadRequest, env.get(t, query).status, query)
	}
}

func ahpTurnListTask(name, subject string) *corev1alpha1.Task {
	return listTestTask(name, func(task *corev1alpha1.Task) {
		task.Labels = map[string]string{labels.LabelAHPTurn: labels.LabelAHPTurnValue}
		task.Spec.RequestedBy = &corev1alpha1.RequestedBy{Issuer: "https://issuer.example", Subject: subject}
		task.Status.Phase = corev1alpha1.TaskPhaseRunning
	})
}

func TestListTasksFromCacheHidesTasksTheCallerCannotRead(t *testing.T) {
	t.Parallel()
	tasks := make([]*corev1alpha1.Task, 0, 8)
	for i := range 4 {
		tasks = append(tasks, ahpTurnListTask(fmt.Sprintf("turn-%d-alice", i), "alice"), listTestTask(fmt.Sprintf("turn-%d-shared", i)))
	}
	env := newTaskListTestEnv(t, true, tasks...)
	person := func(subject string) *UserInfo {
		return &UserInfo{AuthType: AuthTypeOIDC, Issuer: "https://issuer.example", Subject: subject, Username: subject, Namespace: "default"}
	}

	env.caller = person("bob")
	shared := [][]string{{"turn-0-shared", "turn-1-shared"}, {"turn-2-shared", "turn-3-shared"}}
	require.Equal(t, shared, env.walk(t, "limit=2"), "a page fills past hidden Tasks and the cursor resumes after the last Task scanned")
	require.Equal(t, shared, env.walk(t, "limit=2&view=summary"))
	require.Empty(t, env.get(t, "limit=10&phase=Running").names)
	counts := env.get(t, "view=counts").counts
	require.Equal(t, 4, counts.Total, "counts must not reveal Tasks the caller cannot list")
	require.Equal(t, map[corev1alpha1.TaskPhase]int{corev1alpha1.TaskPhasePending: 4}, counts.Phases)

	env.caller = person("alice")
	require.Len(t, env.get(t, "limit=100").names, 8)
	require.Equal(t, 8, env.get(t, "view=counts").counts.Total)
	require.Zero(t, env.server.lists.Load())
}

func gatewayListEnv(t *testing.T, user *UserInfo) (*fiber.App, *memoryGatewayEvents) {
	t.Helper()
	objects := append(gatewayTaskIdentityObjects("gateway-uid"), []runtime.Object{
		gatewayBatchTask("ordinary-a"), gatewayBatchTask("ordinary-b"), gatewayBatchTask("durable-gateway-task"),
	}...)
	handlers, app := setupTestHandlersWithObjects(objects...)
	events := durablyOwnedGatewayEvents()
	handlers.gatewayEventStore = events
	cfg, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	handlers.contextTokenAuthorization = cfg
	app.Use(func(c fiber.Ctx) error {
		c.Locals(UserInfoContextKey, user)
		return c.Next()
	})
	app.Get("/tasks", handlers.ListTasks)
	return app, events
}

func TestListTasksFromCacheKeepsGatewayOwnershipChecks(t *testing.T) {
	t.Parallel()
	decode := func(app *fiber.App, target string) (names []string, counts *taskListCounts) {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, target, nil))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var body struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			} `json:"items"`
			Counts *taskListCounts `json:"counts"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		for _, item := range body.Items {
			names = append(names, item.Metadata.Name)
		}
		return names, body.Counts
	}

	app, events := gatewayListEnv(t, contextScopedTestUser(ContextTokenScopeTaskList))
	for _, target := range []string{"/tasks?namespace=default&limit=10", "/tasks?namespace=default&limit=10&view=summary&sort=newest"} {
		names, _ := decode(app, target)
		require.ElementsMatch(t, []string{"ordinary-a", "ordinary-b"}, names,
			"%s: a Task the gateway created stays hidden although only its durable record says so", target)
	}
	require.EqualValues(t, 2, events.batches.Load(), "each page reads gateway ownership in one batch")
	require.Zero(t, events.single.Load())
	_, counts := decode(app, "/tasks?namespace=default&view=counts")
	require.Equal(t, 2, counts.Total)
	require.EqualValues(t, 3, events.batches.Load())
	require.Zero(t, events.single.Load())

	app, _ = gatewayListEnv(t, contextScopedTestUser(ContextTokenScopeTaskList, ContextScopeGatewaysRead))
	names, _ := decode(app, "/tasks?namespace=default&limit=10")
	require.Len(t, names, 3)
	_, counts = decode(app, "/tasks?namespace=default&view=counts")
	require.Equal(t, 3, counts.Total)
}

func TestListTasksNeverWritesThroughTheSharedCacheSnapshot(t *testing.T) {
	t.Parallel()
	tasks := make([]*corev1alpha1.Task, 0, 6)
	for i := range 6 {
		tasks = append(tasks, listTestTask(fmt.Sprintf("item-%d", i), listTestCreated(time.Duration(i)*time.Minute), func(task *corev1alpha1.Task) {
			task.Labels = map[string]string{"team": "core"}
			task.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "orka-controller"}}
			task.Status.Message = strings.Repeat("m", taskSummaryMessageLimit+10)
			task.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			task.Status.ChildTasks = []corev1alpha1.ChildTaskStatus{{Name: "child", Result: "kept"}}
		}))
	}
	env := newTaskListTestEnv(t, true, tasks...)
	pristine := make([]*corev1alpha1.Task, len(env.cache.tasks))
	for i, task := range env.cache.tasks {
		pristine[i] = task.DeepCopy()
	}

	for _, query := range []string{
		"limit=2", "limit=2&sort=newest", "limit=4&view=summary", "limit=3&phase=Pending&search=item", "view=counts", "limit=0&sort=newest",
	} {
		require.Equal(t, http.StatusOK, env.get(t, query).status, query)
	}
	require.EqualValues(t, 5, env.cache.sharedLists.Load(), "paged lists and counts read the cache without copying it")
	for i, task := range env.cache.tasks {
		require.True(t, apiequality.Semantic.DeepEqual(pristine[i], task), "cached Task %s was modified", task.Name)
	}

	cfg, err := NewContextTokenAuthorizationConfig(ContextTokenAuthorizationConfigOptions{Mode: ContextTokenAuthorizationModeEnforce})
	require.NoError(t, err)
	env.h.contextTokenAuthorization = cfg
	env.caller = contextScopedTestUser(ContextTokenScopeTaskList)
	env.cache.sharedLists.Store(0)
	require.Equal(t, http.StatusOK, env.get(t, "limit=2").status)
	require.Zero(t, env.cache.sharedLists.Load(), "a context token caller's Tasks pass through authorization code, so it gets its own copies")
}

func TestListTasksCountsReadGatewayOwnershipInBoundedBatches(t *testing.T) {
	t.Parallel()
	env := newTaskListTestEnv(t, true, listTestItems(store.MaxGatewayTaskKeys+3)...)
	events := &memoryGatewayEvents{}
	env.h.gatewayEventStore = events
	require.Equal(t, store.MaxGatewayTaskKeys+3, env.get(t, "view=counts").counts.Total)
	require.EqualValues(t, 2, events.batches.Load())
	require.EqualValues(t, store.MaxGatewayTaskKeys+3, events.keys.Load())
	require.Zero(t, events.single.Load())
}

func TestListTasksMovesOldFailuresToFinished(t *testing.T) {
	t.Parallel()
	ago := func(age time.Duration) metav1.Time { return metav1.NewTime(time.Now().Add(-age)) }
	created := func(age time.Duration) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) { task.CreationTimestamp = ago(age) }
	}
	ended := func(age time.Duration) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) {
			at := ago(age)
			task.Status.CompletionTime = &at
		}
	}
	transitioned := func(age time.Duration) func(*corev1alpha1.Task) {
		return func(task *corev1alpha1.Task) {
			task.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, LastTransitionTime: ago(age)}}
		}
	}
	failed := listTestPhase(corev1alpha1.TaskPhaseFailed)
	running := listTestPhase(corev1alpha1.TaskPhaseRunning)
	env := newTaskListTestEnv(t, true,
		listTestTask("approval", created(100*time.Hour), running, func(task *corev1alpha1.Task) {
			task.Status.Message = "waiting for approval a for b"
		}),
		listTestTask("failed-23h", created(90*time.Hour), failed, ended(23*time.Hour)),
		listTestTask("failed-25h", created(26*time.Hour), failed, ended(25*time.Hour)),
		listTestTask("long-running", created(200*time.Hour), failed, ended(time.Hour)),
		listTestTask("new-condition", created(80*time.Hour), failed, transitioned(time.Hour)),
		listTestTask("old-condition", created(70*time.Hour), failed, transitioned(30*time.Hour)),
		listTestTask("outcome-unknown", created(100*time.Hour), failed, ended(48*time.Hour), func(task *corev1alpha1.Task) {
			changed := ago(10 * time.Minute)
			task.Status.Execution = &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateOutcomeUnknown, LastTransitionTime: &changed,
			}
		}),
		listTestTask("parked", created(100*time.Hour), failed, ended(48*time.Hour), func(task *corev1alpha1.Task) {
			task.Status.Wait = &corev1alpha1.TaskWaitStatus{
				Kind: corev1alpha1.TaskWaitKindApproval, State: corev1alpha1.TaskWaitStateWaiting,
				References: []string{"approval-1"}, Deadline: metav1.NewTime(time.Now().Add(time.Hour)),
			}
		}),
		listTestTask("pod", created(100*time.Hour), running, func(task *corev1alpha1.Task) {
			task.Status.Message = "pod waiting: ImagePullBackOff"
		}),
	)

	needsYou := []string{"approval", "failed-23h", "long-running", "new-condition", "outcome-unknown", "parked", "pod"}
	finished := []string{"failed-25h", "old-condition"}
	require.Equal(t, needsYou, env.get(t, "group=needsYou").names)
	require.Equal(t, finished, env.get(t, "group=finished").names)
	require.Equal(t, map[string]int{"needsYou": len(needsYou), "finished": len(finished)}, env.get(t, "view=counts").counts.Groups)

	cursorFailedSince := func(token string) int64 {
		cursor, err := decodeTaskListCursor(token, taskListSortName, "default")
		require.NoError(t, err)
		return cursor.FailedSince
	}
	first := env.get(t, "group=needsYou&limit=2")
	require.WithinDuration(t, time.Now().Add(-attentionDefaultSince), time.Unix(0, cursorFailedSince(first.next)), time.Minute)
	second := env.get(t, "group=needsYou&limit=2&continue="+first.next)
	require.Equal(t, cursorFailedSince(first.next), cursorFailedSince(second.next))

	issuedEarlier := encodeTaskListCursor(taskListSortName, "default", time.Now().Add(-30*time.Hour), listTestTask("failed-23h"))
	require.Equal(t, []string{"failed-25h", "long-running", "new-condition", "outcome-unknown", "parked", "pod"},
		env.get(t, "group=needsYou&limit=10&continue="+issuedEarlier).names)
	require.Equal(t, []string{"old-condition"}, env.get(t, "group=finished&limit=10&continue="+issuedEarlier).names)

	withoutCutoff := taskListCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"s":"name","ns":"default","n":"default","k":"failed-23h"}`))
	require.Equal(t, []string{"long-running", "new-condition", "outcome-unknown", "parked", "pod"},
		env.get(t, "group=needsYou&limit=10&continue="+withoutCutoff).names)
}

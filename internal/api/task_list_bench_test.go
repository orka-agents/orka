package api

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	benchTaskCount     = 5000
	benchTaskNamespace = "default"
	benchWalkPageLimit = 100
	benchWalkMaxPages  = 20
)

func benchTaskPhase(i int) corev1alpha1.TaskPhase {
	switch bucket := i % 100; {
	case bucket < 60:
		return corev1alpha1.TaskPhaseSucceeded
	case bucket < 70:
		return corev1alpha1.TaskPhaseFailed
	case bucket < 75:
		return corev1alpha1.TaskPhaseCancelled
	case bucket < 90:
		return corev1alpha1.TaskPhaseRunning
	case bucket < 98:
		return corev1alpha1.TaskPhasePending
	default:
		return corev1alpha1.TaskPhaseScheduled
	}
}

func benchTask(i int, created time.Time) *corev1alpha1.Task {
	name := fmt.Sprintf("task-%05d", i)
	priority := int32(i % 10)
	started := metav1.NewTime(created.Add(5 * time.Second))
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         benchTaskNamespace,
			UID:               types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", i)),
			ResourceVersion:   strconv.Itoa(100000 + i),
			CreationTimestamp: metav1.NewTime(created),
			Labels: map[string]string{
				"orka.ai/source":      "dashboard",
				"orka.ai/transaction": fmt.Sprintf("tx-%05d", i/4),
				"team":                "platform",
			},
			Annotations: map[string]string{
				"orka.ai/requested-by": "user@example.com",
				"orka.ai/trace-id":     fmt.Sprintf("%032d", i),
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    "orka-controller",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: corev1alpha1.GroupVersion.String(),
				FieldsType: "FieldsV1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:status":{"f:phase":{},"f:message":{},"f:conditions":{},"f:startTime":{},"f:childTasks":{}}}`),
			}},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:     corev1alpha1.TaskTypeAgent,
			Prompt:   strings.Repeat("Investigate the failing integration test and open a fix. ", 12),
			AgentRef: &corev1alpha1.AgentReference{Name: fmt.Sprintf("agent-%d", i%8)},
			Priority: &priority,
		},
		Status: corev1alpha1.TaskStatus{
			Phase:     benchTaskPhase(i),
			StartTime: &started,
			Message:   "agent turn " + name + " settled after the runtime reported its outcome",
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Settled", Message: "the Task reached a settled state", LastTransitionTime: started},
				{Type: corev1alpha1.TaskConditionWaitingForCapacity, Status: metav1.ConditionFalse, Reason: corev1alpha1.TaskWaitingForCapacityReasonCapacityAvailable, LastTransitionTime: started},
			},
		},
	}
	if i%10 == 0 {
		for child := range 3 {
			task.Status.ChildTasks = append(task.Status.ChildTasks, corev1alpha1.ChildTaskStatus{
				Name:   fmt.Sprintf("%s-child-%d", name, child),
				Agent:  "worker",
				Phase:  corev1alpha1.TaskPhaseSucceeded,
				Result: strings.Repeat("child result line. ", 12),
			})
		}
	}
	return task
}

type benchTaskListEnv struct {
	app    *fiber.App
	cache  *taskCacheStub
	server *taskAPIServerStub
	events *memoryGatewayEvents
}

func newBenchTaskListEnv(tb testing.TB, count int) *benchTaskListEnv {
	tb.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sorted := make([]*corev1alpha1.Task, count)
	for i := range count {
		sorted[i] = benchTask(i, base.Add(time.Duration((i*7919)%count)*time.Minute))
	}
	shuffled := append([]*corev1alpha1.Task(nil), sorted...)
	rand.New(rand.NewSource(1)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	env := &benchTaskListEnv{
		cache:  &taskCacheStub{tasks: shuffled},
		server: &taskAPIServerStub{tasks: sorted},
		events: &memoryGatewayEvents{events: map[store.GatewayTaskKey]store.GatewayEvent{}},
	}
	handlers := NewHandlers(HandlersConfig{Client: env.cache, APIReader: env.server, GatewayEventStore: env.events})
	env.app = fiber.New()
	env.app.Get("/tasks", handlers.ListTasks)
	return env
}

type benchTaskListPage struct {
	next  string
	bytes int
}

func (e *benchTaskListEnv) get(tb testing.TB, target string) benchTaskListPage {
	tb.Helper()
	resp, err := e.app.Test(httptest.NewRequest(http.MethodGet, target, nil), fiber.TestConfig{Timeout: 0})
	if err != nil {
		tb.Fatalf("GET %s: %v", target, err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		tb.Fatalf("GET %s: read body: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		tb.Fatalf("GET %s: status %d: %s", target, resp.StatusCode, body)
	}
	var decoded struct {
		Metadata ListMeta `json:"metadata"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		tb.Fatalf("GET %s: decode: %v", target, err)
	}
	return benchTaskListPage{next: decoded.Metadata.Continue, bytes: len(body)}
}

func (e *benchTaskListEnv) fetch(tb testing.TB, target string) int {
	tb.Helper()
	resp, err := e.app.Test(httptest.NewRequest(http.MethodGet, target, nil), fiber.TestConfig{Timeout: 0})
	if err != nil {
		tb.Fatalf("GET %s: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		tb.Fatalf("GET %s: status %d", target, resp.StatusCode)
	}
	written, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		tb.Fatalf("GET %s: read body: %v", target, err)
	}
	return int(written)
}

func (e *benchTaskListEnv) walk(tb testing.TB, target string, maxPages int) (pages, bytes int) {
	tb.Helper()
	next := ""
	for pages < maxPages {
		url := target
		if next != "" {
			url += "&continue=" + next
		}
		page := e.get(tb, url)
		pages++
		bytes += page.bytes
		next = page.next
		if next == "" {
			break
		}
	}
	return pages, bytes
}

func (e *benchTaskListEnv) deepPageTarget(tb testing.TB, target string, skipPages int) string {
	tb.Helper()
	next := ""
	for range skipPages {
		url := target
		if next != "" {
			url += "&continue=" + next
		}
		next = e.get(tb, url).next
		if next == "" {
			tb.Fatalf("GET %s ended before page %d", target, skipPages)
		}
	}
	return target + "&continue=" + next
}

func (e *benchTaskListEnv) resetCounters() {
	e.cache.lists.Store(0)
	e.server.lists.Store(0)
	e.events.batches.Store(0)
	e.events.keys.Store(0)
}

func (e *benchTaskListEnv) report(b *testing.B, requests, bytes int) {
	b.Helper()
	runs := float64(b.N)
	b.ReportMetric(float64(requests)/runs, "requests/op")
	b.ReportMetric(float64(bytes)/runs, "resp-bytes/op")
	b.ReportMetric(float64(e.server.lists.Load())/runs, "apiserver-lists/op")
	b.ReportMetric(float64(e.cache.lists.Load())/runs, "cache-lists/op")
	b.ReportMetric(float64(e.events.batches.Load())/runs, "store-batches/op")
	b.ReportMetric(float64(e.events.keys.Load())/runs, "store-keys/op")
}

func benchmarkTaskListRequest(b *testing.B, env *benchTaskListEnv, target string) {
	b.Helper()
	env.fetch(b, target)
	env.resetCounters()
	b.ReportAllocs()
	b.ResetTimer()
	bytes := 0
	for range b.N {
		bytes += env.fetch(b, target)
	}
	b.StopTimer()
	env.report(b, b.N, bytes)
}

func benchmarkTaskListRefresh(b *testing.B, env *benchTaskListEnv, refresh func() (requests, bytes int)) {
	b.Helper()
	refresh()
	env.resetCounters()
	b.ReportAllocs()
	b.ResetTimer()
	requests, bytes := 0, 0
	for range b.N {
		calls, size := refresh()
		requests += calls
		bytes += size
	}
	b.StopTimer()
	env.report(b, requests, bytes)
}

func BenchmarkTaskListPage(b *testing.B) {
	env := newBenchTaskListEnv(b, benchTaskCount)
	base := "/tasks?namespace=" + benchTaskNamespace + "&limit=100"
	legacyDeep := base + "&continue=4500"
	for _, variant := range []struct {
		name  string
		query string
	}{
		{name: "full", query: base},
		{name: "summary", query: base + "&view=summary"},
		{name: "summary-newest", query: base + "&view=summary&sort=newest"},
	} {
		b.Run(variant.name+"/first", func(b *testing.B) { benchmarkTaskListRequest(b, env, variant.query) })
		b.Run(variant.name+"/deep", func(b *testing.B) { benchmarkTaskListRequest(b, env, env.deepPageTarget(b, variant.query, 45)) })
	}
	b.Run("apiserver-token/deep", func(b *testing.B) { benchmarkTaskListRequest(b, env, legacyDeep) })
	b.Run("summary-newest-running/first", func(b *testing.B) {
		benchmarkTaskListRequest(b, env, "/tasks?namespace="+benchTaskNamespace+"&limit=20&view=summary&sort=newest&phase=Running")
	})
	b.Run("counts", func(b *testing.B) {
		benchmarkTaskListRequest(b, env, "/tasks?namespace="+benchTaskNamespace+"&view=counts")
	})
}

func BenchmarkTaskListRefresh(b *testing.B) {
	env := newBenchTaskListEnv(b, benchTaskCount)
	prefix := "/tasks?namespace=" + benchTaskNamespace
	b.Run("walk-full-pages", func(b *testing.B) {
		target := prefix + "&limit=" + strconv.Itoa(benchWalkPageLimit)
		benchmarkTaskListRefresh(b, env, func() (int, int) {
			return env.walk(b, target, benchWalkMaxPages)
		})
	})
	pages := func(name string, queries ...string) {
		b.Run(name, func(b *testing.B) {
			benchmarkTaskListRefresh(b, env, func() (int, int) {
				size := 0
				for _, query := range queries {
					size += env.fetch(b, prefix+query)
				}
				return len(queries), size
			})
		})
	}
	newest := "&view=summary&sort=newest"
	pages("tasks-page", "&view=counts", "&limit=25&view=full&sort=newest&group=needsYou",
		"&limit=25"+newest+"&group=inProgress", "&limit=10"+newest+"&group=finished")
	pages("tasks-page-one-group", "&view=counts", "&limit=50"+newest+"&group=finished")
	b.Run("phase-board", func(b *testing.B) {
		targets := make([]string, 0, 1+len(taskListPhases))
		targets = append(targets, prefix+"&view=counts")
		for _, phase := range taskListPhases {
			targets = append(targets, prefix+"&limit=20&view=summary&sort=newest&phase="+string(phase))
		}
		benchmarkTaskListRefresh(b, env, func() (int, int) {
			size := 0
			for _, target := range targets {
				size += env.fetch(b, target)
			}
			return len(targets), size
		})
	})
	b.Run("attention-board", func(b *testing.B) {
		active := prefix + "&limit=500&view=summary&sort=newest&active=true"
		settled := prefix + "&limit=50&view=summary&sort=newest&active=false"
		benchmarkTaskListRefresh(b, env, func() (int, int) {
			pages, size := env.walk(b, active, benchWalkMaxPages)
			return pages + 1, size + env.fetch(b, settled)
		})
	})
	b.Run("home", func(b *testing.B) {
		charted := prefix + "&limit=500" + newest + "&activeWithin=6h"
		benchmarkTaskListRefresh(b, env, func() (int, int) {
			requests, size := env.walk(b, charted, 4)
			for _, query := range []string{"&view=counts", "&limit=5" + newest, "&limit=50" + newest + "&group=needsYou"} {
				size += env.fetch(b, prefix+query)
				requests++
			}
			return requests, size
		})
	})
}

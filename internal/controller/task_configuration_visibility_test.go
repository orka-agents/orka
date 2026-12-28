package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestUnusableCustomToolFailsTheAgentTaskWithItsReason(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		mutate func(*corev1alpha1.ToolSpec)
		want   string
	}{
		"no brokered class": {func(spec *corev1alpha1.ToolSpec) { spec.BrokeredToolClass = "" }, "does not declare brokeredToolClass"},
		"remote MCP": {func(spec *corev1alpha1.ToolSpec) {
			spec.HTTP, spec.MCP = nil, &corev1alpha1.MCPToolServer{Remote: &corev1alpha1.RemoteMCPServer{URL: "https://mcp.example"}}
		}, `tool "custom_tool": remote MCP tools are supported only by native AI Tasks`},
		"description too long": {func(spec *corev1alpha1.ToolSpec) { spec.Description = strings.Repeat("d", 5000) }, `tool "custom_tool": `},
		"timeout too long": {func(spec *corev1alpha1.ToolSpec) {
			spec.HTTP.Timeout = &metav1.Duration{Duration: maxACPExternalEffectCallDuration + time.Second}
		}, "exceeds the maximum brokered consequential call duration"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tool := &corev1alpha1.Tool{
				ObjectMeta: metav1.ObjectMeta{Name: "custom_tool", Namespace: "default", UID: "tool-uid", Generation: 1},
				Spec: corev1alpha1.ToolSpec{
					Description: "custom tool", BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassWrite,
					HTTP: &corev1alpha1.HTTPExecution{URL: "https://tools.example/invoke", Method: "POST"},
				},
			}
			test.mutate(&tool.Spec)
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "agent-task", Namespace: "default", UID: "task-uid"},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAgent, Prompt: "work",
					AgentRuntime: &corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{tool.Name}},
				},
				Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
			}
			agent := &corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", UID: "agent-uid", Generation: 1},
				Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeOpencode, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2)}, Model: &corev1alpha1.ModelConfig{Name: "openai/gpt-5", ContextWindow: new(int32(100000)), MaxTokens: new(int32(4096))}},
			}
			r := newUnitReconciler(newTestScheme(), task, tool)
			plan, err := PlanACPRuntime(task, agent, ACPRuntimeImages{Opencode: "docker.io/example/opencode@sha256:" + strings.Repeat("a", 64)})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.resolveExecutionCandidateMCPConfiguration(ctx, r.Client, task, agent, plan.Profile)
			if err == nil {
				t.Fatal("an unusable Tool was accepted")
			}
			if _, err := r.handleAgentExecutionCandidateFailure(ctx, task, err); err != nil {
				t.Fatal(err)
			}
			stored := &corev1alpha1.Task{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(task), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != corev1alpha1.TaskPhaseFailed || !strings.Contains(stored.Status.Message, test.want) {
				t.Fatalf("Task status = %s %q, want Failed with %q", stored.Status.Phase, stored.Status.Message, test.want)
			}
		})
	}
}

func TestAITaskNeedsItsAgentSystemPromptConfigMap(t *testing.T) {
	t.Parallel()
	const prompt = "never deploy"
	outage := apierrors.NewServiceUnavailable("temporary dependency failure")
	roleMap := func(key string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "role", Namespace: "default"}, Data: map[string]string{key: prompt}}
	}
	for name, test := range map[string]struct {
		configMap   *corev1.ConfigMap
		outage      error
		taskPrompt  string
		consolidate bool
		wantPhase   corev1alpha1.TaskPhase
		wantText    string
		wantPrompt  string
	}{
		"available":                       {configMap: roleMap("prompt"), wantPhase: corev1alpha1.TaskPhaseRunning, wantPrompt: prompt},
		"missing ConfigMap":               {wantPhase: corev1alpha1.TaskPhaseFailed, wantText: `ConfigMap "role"`},
		"missing key":                     {configMap: roleMap("other"), wantPhase: corev1alpha1.TaskPhaseFailed, wantText: `does not contain key "prompt"`},
		"temporary read error":            {configMap: roleMap("prompt"), outage: outage, wantPhase: corev1alpha1.TaskPhasePending},
		"memory consolidation ignores it": {consolidate: true, wantPhase: corev1alpha1.TaskPhaseRunning},
		"Task prompt wins":                {taskPrompt: "task role", wantPhase: corev1alpha1.TaskPhaseRunning, wantPrompt: "task role"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: "default", UID: "task-uid", Generation: 1},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAI, Prompt: "test prompt", AI: &corev1alpha1.AISpec{SystemPrompt: test.taskPrompt},
				},
				Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
			}
			agent := &corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default", UID: "agent-uid", Generation: 1},
				Spec: corev1alpha1.AgentSpec{SystemPrompt: &corev1alpha1.PromptSource{
					ConfigMapRef: &corev1alpha1.ConfigMapKeySelector{Name: "role", Key: "prompt"},
				}},
			}
			if test.consolidate {
				task.Spec.AI.MemoryConsolidation = &corev1alpha1.MemoryConsolidationSpec{}
			}
			objects := []client.Object{task, agent}
			if test.configMap != nil {
				objects = append(objects, test.configMap)
			}
			r := newUnitReconciler(newTestScheme(), objects...)
			r.APIReader = r.Client
			if test.outage != nil {
				r.APIReader = failingAISoulReader{Reader: r.Client, err: test.outage}
			}

			if _, err := r.createTaskJob(ctx, task, agent, nil); !errors.Is(err, test.outage) {
				t.Fatalf("createTaskJob() error = %v, want %v", err, test.outage)
			}
			stored := &corev1alpha1.Task{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(task), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != test.wantPhase || !strings.Contains(stored.Status.Message, test.wantText) {
				t.Fatalf("Task status = %s %q, want %s with %q", stored.Status.Phase, stored.Status.Message, test.wantPhase, test.wantText)
			}
			jobs := &batchv1.JobList{}
			if err := r.List(ctx, jobs); err != nil {
				t.Fatal(err)
			}
			if started := len(jobs.Items) > 0; started != (test.wantPhase == corev1alpha1.TaskPhaseRunning) {
				t.Fatalf("Job started = %t in phase %s", started, test.wantPhase)
			}
			for _, job := range jobs.Items {
				for _, variable := range job.Spec.Template.Spec.Containers[0].Env {
					if variable.Name == workerenv.AISystemPrompt && variable.Value != test.wantPrompt {
						t.Fatalf("system prompt = %q, want %q", variable.Value, test.wantPrompt)
					}
				}
			}
		})
	}
}

func invalidTimeZoneTask(phase corev1alpha1.TaskPhase) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default", CreationTimestamp: metav1.NewTime(time.Now())},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeContainer, Schedule: "0 9 1 1 *", TimeZone: new("America/New_Yrok"),
		},
		Status: corev1alpha1.TaskStatus{Phase: phase, Message: "Scheduled with cron: 0 9 1 1 *"},
	}
}

func TestNewScheduledTaskFailsOnAnInvalidTimeZone(t *testing.T) {
	t.Parallel()
	for zone, want := range map[string]string{
		"America/New_Yrok": "invalid time zone: unknown time zone America/New_Yrok",
		"Local":            `invalid time zone: "Local" is not an IANA time zone`,
	} {
		task := invalidTimeZoneTask(corev1alpha1.TaskPhasePending)
		task.Spec.TimeZone = &zone
		r := newUnitReconciler(newTestScheme(), task)
		if _, err := r.handleScheduledTask(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		stored := &corev1alpha1.Task{}
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.Phase != corev1alpha1.TaskPhaseFailed || !strings.Contains(stored.Status.Message, want) {
			t.Fatalf("status = %s %q, want Failed with %q", stored.Status.Phase, stored.Status.Message, want)
		}
	}
}

func TestExistingScheduleWithAnInvalidTimeZoneKeepsRunningAndWarns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	task := invalidTimeZoneTask(corev1alpha1.TaskPhaseScheduled)
	r := newUnitReconciler(newTestScheme(), task)
	recorder := r.Recorder.(*record.FakeRecorder)
	if result, err := r.handleScheduled(ctx, task); err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("handleScheduled() = %v, %v", result, err)
	}
	stored := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), stored); err != nil {
		t.Fatal(err)
	}
	if next := stored.Status.NextScheduleTime; stored.Status.Phase != corev1alpha1.TaskPhaseScheduled || next == nil || next.UTC().Hour() != 9 {
		t.Fatalf("status = %s next %v, want Scheduled for 09:00 UTC", stored.Status.Phase, stored.Status.NextScheduleTime)
	}
	if len(recorder.Events) != 1 {
		t.Fatalf("events = %d, want one warning", len(recorder.Events))
	}
	if got := <-recorder.Events; !strings.Contains(got, "InvalidTimeZone") || !strings.Contains(got, "America/New_Yrok") {
		t.Fatalf("event = %q", got)
	}
	stored.Spec.TimeZone = new("America/New_York")
	if _, err := r.handleScheduled(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if len(recorder.Events) != 0 || stored.Status.NextScheduleTime.UTC().Hour() != 14 {
		t.Fatalf("after the fix: events = %d next %v", len(recorder.Events), stored.Status.NextScheduleTime)
	}
}

func TestMissingSystemPromptRetiresAnUnrecordedJob(t *testing.T) {
	t.Parallel()
	for _, owned := range []bool{true, false} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) { checkMissingSystemPromptWithJob(t, owned) })
	}
}

func checkMissingSystemPromptWithJob(t *testing.T, owned bool) {
	t.Helper()
	ctx := context.Background()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "t", Namespace: "default", UID: "task-uid", Generation: 1},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI, Prompt: "test prompt"},
		Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default", UID: "agent-uid", Generation: 1},
		Spec: corev1alpha1.AgentSpec{SystemPrompt: &corev1alpha1.PromptSource{
			ConfigMapRef: &corev1alpha1.ConfigMapKeySelector{Name: "role", Key: "prompt"},
		}},
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: buildTaskJobName(task), Namespace: task.Namespace, UID: "job-uid"}}
	if owned {
		if err := controllerutil.SetControllerReference(task, job, newTestScheme()); err != nil {
			t.Fatal(err)
		}
	}
	r := newUnitReconciler(newTestScheme(), task, agent, job)
	r.APIReader = r.Client
	if _, err := r.createTaskJob(ctx, task, agent, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); apierrors.IsNotFound(err) != owned {
		t.Fatalf("Job lookup = %v, want it removed only when the Task owns it", err)
	}
	stored := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), stored); err != nil {
		t.Fatal(err)
	}
	if !owned && (stored.Status.Phase != corev1alpha1.TaskPhaseFailed || !strings.Contains(stored.Status.Message, `ConfigMap "role"`)) {
		t.Fatalf("Task status = %s %q, want Failed with the missing ConfigMap", stored.Status.Phase, stored.Status.Message)
	}
}

func TestTaskWaitContinuationKeepsTheReviewerNote(t *testing.T) {
	for name, test := range map[string]struct{ eventType, note, want string }{
		"note starting with approval": {
			events.ExecutionEventTypeApprovalApproved, "approval only covers staging, not production",
			"Your sign-off request was approved by alice. Reviewer note: approval only covers staging, not production",
		},
		"no note": {events.ExecutionEventTypeApprovalApproved, "", "Your sign-off request was approved by alice."},
		"declined": {
			events.ExecutionEventTypeApprovalDeclined, "approval needs a rollback plan",
			"Your sign-off request was declined by alice. Reviewer note: approval needs a rollback plan",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTaskWaitHarness(t, parkedTestTask(corev1alpha1.TaskWaitKindApproval, corev1alpha1.TaskPhaseSucceeded))
			h.settle("parked")
			parked := h.task("parked")
			h.decide(parked, test.eventType, "alice", test.note)
			h.settle("parked")
			continuation := h.task(h.task("parked").Status.Wait.ContinuationTaskName)
			if !strings.Contains(continuation.Spec.Prompt, test.want) {
				t.Fatalf("continuation prompt lacks %q: %s", test.want, continuation.Spec.Prompt)
			}
			if test.note == "" && strings.Contains(continuation.Spec.Prompt, "Reviewer note") {
				t.Fatalf("continuation invents a note: %s", continuation.Spec.Prompt)
			}
		})
	}
}

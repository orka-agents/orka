package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

const longWaitMaximum = "10m0s"

func brokeredLongWaitFixture(t *testing.T) (*WaitForTasksTool, client.Client, *corev1alpha1.Task, context.Context) {
	t.Helper()
	parent := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: "review", Namespace: brokerTestNamespace, UID: types.UID("review-uid"),
	}}
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "validation", Namespace: brokerTestNamespace, UID: types.UID("validation-uid"),
			Labels: map[string]string{labels.LabelParentTask: labels.SelectorValue(parent.Name)},
			Annotations: map[string]string{
				labels.AnnotationParentTaskName: parent.Name,
				labels.AnnotationParentTaskUID:  string(parent.UID),
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(parent, corev1alpha1.GroupVersion.WithKind("Task")),
			},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
	}
	k8sClient := newFakeClient(parent, child)
	registry := NewRegistry()
	if err := RegisterBrokeredCoordinationTools(registry, k8sClient); err != nil {
		t.Fatal(err)
	}
	registered, ok := registry.Get(waitForTasksToolName)
	if !ok {
		t.Fatal("brokered wait tool is missing")
	}
	ctx := WithToolContext(t.Context(), &ToolContext{
		Brokered: true, Namespace: brokerTestNamespace, TaskID: parent.Name, TaskUID: string(parent.UID),
		TaskProvenanceProtected: true, RuntimeProviderKind: "codex",
	})
	previous := waitForTasksPollInterval
	waitForTasksPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { waitForTasksPollInterval = previous })
	return registered.(*WaitForTasksTool), k8sClient, child, ctx
}

func TestBrokeredWaitAllowsTenMinutesAndCapsLongerRequests(t *testing.T) {
	tool, _, _, ctx := brokeredLongWaitFixture(t)
	toolCtx := GetToolContext(ctx)
	for _, tt := range []struct {
		requested string
		want      time.Duration
	}{
		{"", 10 * time.Minute},
		{"30s", 30 * time.Second},
		{"5m", 5 * time.Minute},
		{"10m", 10 * time.Minute},
		{"11m", 10 * time.Minute},
		{"1h", 10 * time.Minute},
	} {
		got, err := tool.resolveTimeout(toolCtx, tt.requested)
		if err != nil {
			t.Fatalf("resolveTimeout(%q): %v", tt.requested, err)
		}
		if got != tt.want {
			t.Errorf("resolveTimeout(%q) = %s, want %s", tt.requested, got, tt.want)
		}
	}
	if _, err := tool.resolveTimeout(toolCtx, "soon"); err == nil {
		t.Fatal("resolveTimeout accepted an unparsable duration")
	}
}

func TestBrokeredWaitStaysShortWhereTheClientTimeoutIsNotRaised(t *testing.T) {
	tool, _, _, ctx := brokeredLongWaitFixture(t)
	for _, kind := range []string{"copilot", "foundry", ""} {
		toolCtx := *GetToolContext(ctx)
		toolCtx.RuntimeProviderKind = kind
		for _, requested := range []string{"", "10m", "1h"} {
			got, err := tool.resolveTimeout(&toolCtx, requested)
			if err != nil {
				t.Fatal(err)
			}
			if got != 30*time.Second {
				t.Errorf("resolveTimeout(provider %q, %q) = %s, want 30s", kind, requested, got)
			}
		}
	}
	for _, lost := range []*ToolContext{nil, {Brokered: true}} {
		got, err := tool.resolveTimeout(lost, "10m")
		if err != nil || got != 30*time.Second {
			t.Errorf("resolveTimeout without a provider kind (%+v) = %s, %v, want 30s", lost, got, err)
		}
	}
	for _, kind := range []string{"codex", "claude", "opencode", "agentkit"} {
		toolCtx := *GetToolContext(ctx)
		toolCtx.RuntimeProviderKind = kind
		got, err := tool.resolveTimeout(&toolCtx, "10m")
		if err != nil || got != 10*time.Minute {
			t.Errorf("resolveTimeout(provider %q) = %s, %v, want 10m", kind, got, err)
		}
	}
}

func TestBrokeredWaitSchemaAdvertisesMaximum(t *testing.T) {
	tool, _, _, _ := brokeredLongWaitFixture(t)
	var schema struct {
		Properties map[string]struct {
			Description string `json:"description"`
			Default     string `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Parameters(), &schema); err != nil {
		t.Fatal(err)
	}
	timeout := schema.Properties["timeout"]
	if timeout.Default != longWaitMaximum {
		t.Fatalf("advertised default = %q, want %q", timeout.Default, longWaitMaximum)
	}
	for _, want := range []string{"default and maximum: " + longWaitMaximum, "as soon as every task is terminal"} {
		if !strings.Contains(timeout.Description, want) {
			t.Errorf("timeout description = %q, want containing %q", timeout.Description, want)
		}
	}
}

func TestBrokeredLongWaitReturnsWhenChildCompletes(t *testing.T) {
	tool, k8sClient, child, ctx := brokeredLongWaitFixture(t)
	updated := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		child.Status.Phase = corev1alpha1.TaskPhaseSucceeded
		updated <- k8sClient.Status().Update(context.WithoutCancel(ctx), child)
	}()
	boundedCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	started := time.Now()
	result, err := tool.Execute(boundedCtx, json.RawMessage(`{"tasks":["validation"],"timeout":"10m"}`))
	if updateErr := <-updated; updateErr != nil {
		t.Fatal(updateErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("long wait took %s after the child finished", elapsed)
	}
	var got WaitForTasksResult
	if err := json.Unmarshal([]byte(result), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Completed || len(got.Results) != 1 || got.Results[0].Phase != string(corev1alpha1.TaskPhaseSucceeded) {
		t.Fatalf("long wait result = %+v, want a completed Succeeded child", got)
	}
}

func TestBrokeredLongWaitEndsWhenContextIsCancelled(t *testing.T) {
	tool, _, _, ctx := brokeredLongWaitFixture(t)
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	_, err := tool.Execute(cancelCtx, json.RawMessage(`{"tasks":["validation"],"timeout":"10m"}`))
	if err == nil || cancelCtx.Err() == nil {
		t.Fatalf("cancelled wait returned err = %v, want the context error", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("cancelled wait took %s to end", elapsed)
	}
}

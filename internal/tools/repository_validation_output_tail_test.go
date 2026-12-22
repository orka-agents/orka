package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/workers/common"
)

func TestRunValidationToolBindsMonitorOutputTailForTheRun(t *testing.T) {
	monitor, parent := runValidationFixtures()
	monitor.Spec.Validation.OutputTailBytes = new(int32(1024))
	k8sClient := newFakeClient(monitor, parent)
	bindingStore := newRunValidationBindingStore()
	tool := NewRunValidationTool(k8sClient)
	ctx := WithToolContext(context.Background(), &ToolContext{
		Brokered:                     true,
		Namespace:                    parent.Namespace,
		TaskID:                       parent.Name,
		TaskUID:                      string(parent.UID),
		RepositoryValidationBindings: bindingStore,
	})
	seedRepositoryValidationReviewBindingForTest(t, ctx, bindingStore, parent, monitor)

	result, err := tool.Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
	if err != nil || !parseRunValidationResult(t, result).Success {
		t.Fatalf("Execute() = (%s, %v), want success", result, err)
	}
	validationName := RepositoryValidationTaskName(parent)
	binding, err := FindRepositoryValidationCommandBinding(ctx, bindingStore, parent.Namespace, validationName)
	if err != nil || binding == nil || binding.OutputTailBytes != 1024 {
		t.Fatalf("binding = %#v (%v), want output tail 1024", binding, err)
	}

	current := &corev1alpha1.RepositoryMonitor{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(monitor), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Validation.OutputTailBytes = new(int32(4096))
	if err := k8sClient.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	result, err = tool.Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
	if err != nil || !parseRunValidationResult(t, result).Success {
		t.Fatalf("retried Execute() after monitor edit = (%s, %v), want success", result, err)
	}
	binding, err = FindRepositoryValidationCommandBinding(ctx, bindingStore, parent.Namespace, validationName)
	if err != nil || binding == nil || binding.OutputTailBytes != 1024 {
		t.Fatalf("binding after monitor edit = %#v (%v), want the run's original output tail 1024", binding, err)
	}
}

func TestWaitForTasksReturnsRedactedValidationOutputTailToReviewer(t *testing.T) {
	monitor, parent := runValidationFixtures()
	monitor.Spec.Validation.OutputTailBytes = new(int32(512))
	validationTask := buildRepositoryValidationTask(parent, monitor, runValidationTestImage, runValidationTestHeadSHA)
	validationTask.Annotations[labels.AnnotationRepositoryValidationCommandDigest] = RepositoryValidationCommandDigest("make lint")
	validationTask.Status.Phase = corev1alpha1.TaskPhaseFailed
	validationTask.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	bindingStore := newRunValidationBindingStore()
	bindingEvent, err := RepositoryValidationCommandBindingEvent(parent, monitor, validationTask, runValidationTestImage, runValidationTestHeadSHA, "make lint")
	if err != nil {
		t.Fatal(err)
	}
	if err := bindingStore.CreateMonitorEvent(context.Background(), bindingEvent); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(monitor, parent, validationTask).Build()
	tail, err := common.FormatStructuredResult(&common.StructuredResult{
		Summary: "Last 512 bytes of validation output (untrusted, redacted):\nworkers/publisher/dockerfile_test.go:13:1: File is not properly formatted (gofmt)\nAuthorization: Bearer leaked-token-value\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithToolContext(context.Background(), &ToolContext{
		Brokered:                     true,
		Namespace:                    parent.Namespace,
		TaskID:                       parent.Name,
		TaskUID:                      string(parent.UID),
		RepositoryValidationBindings: bindingStore,
		ResultStore:                  newFakeWaitResultStore(map[string]string{validationTask.Name: string(tail)}),
	})

	result, err := NewWaitForTasksTool(fakeClient).Execute(ctx, json.RawMessage(fmt.Sprintf(`{"tasks":[%q],"timeout":"1ms"}`, validationTask.Name)))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var waitResult WaitForTasksResult
	if err := json.Unmarshal([]byte(result), &waitResult); err != nil {
		t.Fatal(err)
	}
	if len(waitResult.Results) != 1 {
		t.Fatalf("results = %#v, want the validation child", waitResult.Results)
	}
	got := waitResult.Results[0].Result
	if !strings.Contains(got, "untrusted, redacted") || !strings.Contains(got, "dockerfile_test.go:13:1") || strings.Contains(got, "leaked-token-value") {
		t.Fatalf("validation child result = %q, want the labelled failing file and line with the credential redacted", got)
	}
}

func TestRepositoryValidationCommandBindingOutputTailDefaultsAndBounds(t *testing.T) {
	monitor, parent := runValidationFixtures()
	validationTask := buildRepositoryValidationTask(parent, monitor, runValidationTestImage, runValidationTestHeadSHA)
	validationTask.Annotations[labels.AnnotationRepositoryValidationCommandDigest] = RepositoryValidationCommandDigest("go test ./...")
	event, err := RepositoryValidationCommandBindingEvent(parent, monitor, validationTask, runValidationTestImage, runValidationTestHeadSHA, "go test ./...")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(event.MetadataJSON, "outputTailBytes") {
		t.Fatalf("binding metadata = %s, want no output tail field when the option is off", event.MetadataJSON)
	}
	ctx := context.Background()
	legacyStore := newRunValidationBindingStore()
	if err := legacyStore.CreateMonitorEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	binding, err := FindRepositoryValidationCommandBinding(ctx, legacyStore, parent.Namespace, validationTask.Name)
	if err != nil || binding == nil || binding.OutputTailBytes != 0 {
		t.Fatalf("binding without the field = %#v (%v), want output tail 0", binding, err)
	}

	for _, invalid := range []string{`-1`, `4097`} {
		tampered := *event
		tampered.MetadataJSON = strings.TrimSuffix(event.MetadataJSON, "}") + `,"outputTailBytes":` + invalid + `}`
		tamperedStore := newRunValidationBindingStore()
		if err := tamperedStore.CreateMonitorEvent(ctx, &tampered); err != nil {
			t.Fatal(err)
		}
		if _, err := FindRepositoryValidationCommandBinding(ctx, tamperedStore, parent.Namespace, validationTask.Name); !IsRepositoryValidationCommandBindingInvalid(err) {
			t.Fatalf("binding with output tail %s error = %v, want invalid binding", invalid, err)
		}
	}

	monitor.Spec.Validation.OutputTailBytes = new(int32(9000))
	if got := RepositoryValidationOutputTailBytes(monitor); got != 4096 {
		t.Fatalf("RepositoryValidationOutputTailBytes(9000) = %d, want the 4096 cap", got)
	}
}

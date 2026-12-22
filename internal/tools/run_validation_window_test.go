/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func runValidationWindowFixtures(t *testing.T, validationTimeout string, elapsed time.Duration) (*corev1alpha1.RepositoryMonitor, *corev1alpha1.Task) {
	t.Helper()
	monitor, parent := runValidationFixtures()
	parent.Spec.Timeout = &metav1.Duration{Duration: 2 * time.Hour}
	created := metav1.NewTime(time.Now().Add(-elapsed))
	parent.CreationTimestamp = created
	parent.Status.StartTime = &created
	if validationTimeout != "" {
		parent.Annotations[labels.AnnotationRepositoryValidationSettings] = frozenValidationSettings(t, validationSettingsSpec(nil, nil, validationTimeout))
	}
	return monitor, parent
}

func executeRunValidationForWindowTest(t *testing.T, monitor *corev1alpha1.RepositoryMonitor, parent *corev1alpha1.Task) (ChatToolResult, int) {
	t.Helper()
	k8sClient := newFakeClient(monitor, parent)
	bindingStore := newRunValidationBindingStore()
	ctx := WithToolContext(context.Background(), &ToolContext{
		Brokered: true, Namespace: parent.Namespace, TaskID: parent.Name, TaskUID: string(parent.UID),
		RepositoryValidationBindings: bindingStore,
	})
	seedRepositoryValidationReviewBindingForTest(t, ctx, bindingStore, parent, monitor)
	result, err := NewRunValidationTool(k8sClient).Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var tasks corev1alpha1.TaskList
	if err := k8sClient.List(ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	return parseRunValidationResult(t, result), len(tasks.Items)
}

func TestRunValidationToolReservesReviewTimeToReport(t *testing.T) {
	tests := []struct {
		name              string
		validationTimeout string
		elapsed           time.Duration
		wantRefused       bool
	}{
		{name: "90m validation with plenty of time left", validationTimeout: "90m", elapsed: 10 * time.Minute},
		{name: "90m validation just inside the margin", validationTimeout: "90m", elapsed: 24 * time.Minute},
		{name: "90m validation just outside the margin", validationTimeout: "90m", elapsed: 26 * time.Minute, wantRefused: true},
		{name: "90m validation after the review is nearly over", validationTimeout: "90m", elapsed: 100 * time.Minute, wantRefused: true},
		{name: "default validation inside the margin", elapsed: 69 * time.Minute},
		{name: "default validation outside the margin", elapsed: 71 * time.Minute, wantRefused: true},
		{name: "review already past its deadline", validationTimeout: "1m", elapsed: 3 * time.Hour, wantRefused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			monitor, parent := runValidationWindowFixtures(t, tt.validationTimeout, tt.elapsed)

			parsed, tasks := executeRunValidationForWindowTest(t, monitor, parent)

			if tt.wantRefused {
				if parsed.Success || parsed.ErrorType != runValidationWindowErrorType || !strings.Contains(parsed.Error, "left") {
					t.Fatalf("Execute() = %#v, want %s naming the time left", parsed, runValidationWindowErrorType)
				}
				if tasks != 1 {
					t.Fatalf("Task count = %d, want no validation Task for a review without enough time", tasks)
				}
				return
			}
			if !parsed.Success || tasks != 2 {
				t.Fatalf("Execute() = %#v with %d Tasks, want the validation Task created", parsed, tasks)
			}
		})
	}
}

func TestRunValidationToolWindowMeasuresFromCreationNotStart(t *testing.T) {
	monitor, parent := runValidationWindowFixtures(t, "90m", 30*time.Minute)
	started := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	parent.Status.StartTime = &started

	parsed, tasks := executeRunValidationForWindowTest(t, monitor, parent)

	if parsed.Success || parsed.ErrorType != runValidationWindowErrorType || tasks != 1 {
		t.Fatalf("Execute() = %#v with %d Tasks, want a review that queued for 25 minutes measured from its creation", parsed, tasks)
	}
}

func TestRunValidationToolWindowHonoursChainDeadline(t *testing.T) {
	monitor, parent := runValidationWindowFixtures(t, "90m", 10*time.Minute)
	parent.Annotations[labels.AnnotationContinuationChainDeadline] = time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)

	parsed, tasks := executeRunValidationForWindowTest(t, monitor, parent)

	if parsed.Success || parsed.ErrorType != runValidationWindowErrorType || tasks != 1 {
		t.Fatalf("Execute() = %#v with %d Tasks, want the continuation chain deadline to bound the window", parsed, tasks)
	}
}

func TestRunValidationToolWindowFailsClosedWithoutCreationTime(t *testing.T) {
	monitor, parent := runValidationWindowFixtures(t, "90m", 0)
	started := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	parent.CreationTimestamp = metav1.Time{}
	parent.Status.StartTime = &started

	parsed, tasks := executeRunValidationForWindowTest(t, monitor, parent)

	if parsed.Success || parsed.ErrorType != runValidationWindowErrorType || !strings.Contains(parsed.Error, "unknown") || tasks != 1 {
		t.Fatalf("Execute() = %#v with %d Tasks, want a review without a creation time refused even though its start time is recent", parsed, tasks)
	}
}

func TestRunValidationToolReusesExistingValidationTaskAfterWindowCloses(t *testing.T) {
	monitor, parent := runValidationWindowFixtures(t, "90m", 10*time.Minute)
	k8sClient := newFakeClient(monitor, parent)
	bindingStore := newRunValidationBindingStore()
	ctx := WithToolContext(context.Background(), &ToolContext{
		Brokered: true, Namespace: parent.Namespace, TaskID: parent.Name, TaskUID: string(parent.UID),
		RepositoryValidationBindings: bindingStore,
	})
	seedRepositoryValidationReviewBindingForTest(t, ctx, bindingStore, parent, monitor)
	tool := NewRunValidationTool(k8sClient)
	first, err := tool.Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
	if err != nil || !parseRunValidationResult(t, first).Success {
		t.Fatalf("first Execute() = %q, %v, want the validation Task created", first, err)
	}

	current := &corev1alpha1.Task{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: parent.Namespace, Name: parent.Name}, current); err != nil {
		t.Fatal(err)
	}
	current.Annotations[labels.AnnotationContinuationChainDeadline] = time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	if err := k8sClient.Update(ctx, current); err != nil {
		t.Fatal(err)
	}

	second, err := tool.Execute(ctx, json.RawMessage(`{"command":"go test ./..."}`))
	if err != nil || !parseRunValidationResult(t, second).Success {
		t.Fatalf("second Execute() = %q, %v, want the existing validation Task reused", second, err)
	}
}

func TestRepositoryValidationFitsReviewWindow(t *testing.T) {
	now := time.Now()
	started := metav1.NewTime(now.Add(-30 * time.Minute))
	unbounded := &corev1alpha1.Task{}
	if _, fits := repositoryValidationFitsReviewWindow(unbounded, 90*time.Minute, now); !fits {
		t.Fatal("a review without a timeout has no window to exceed")
	}
	noCreation := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Timeout: &metav1.Duration{Duration: 2 * time.Hour}}}
	if _, fits := repositoryValidationFitsReviewWindow(noCreation, time.Minute, now); fits {
		t.Fatal("a bounded review without a creation time must not fit")
	}
	bounded := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Timeout: &metav1.Duration{Duration: 2 * time.Hour}}}
	bounded.CreationTimestamp = started
	remaining, fits := repositoryValidationFitsReviewWindow(bounded, 90*time.Minute, now)
	if remaining != 90*time.Minute || fits {
		t.Fatalf("remaining, fits = %s, %v, want 1h30m and a refusal because the report margin does not fit", remaining, fits)
	}
	if _, fits := repositoryValidationFitsReviewWindow(bounded, 90*time.Minute-RepositoryValidationReportMargin, now); !fits {
		t.Fatal("validation that leaves exactly the report margin must fit")
	}
}

func TestRunValidationWindowRefusalIsRecordedAsTypedReason(t *testing.T) {
	result := `{"success":false,"errorType":"` + runValidationWindowErrorType + `"}`
	code, reason, ok := RunValidationRefusalFromResult(json.RawMessage(result))
	if !ok || code != runValidationWindowErrorType || !strings.Contains(reason, "time left") {
		t.Fatalf("RunValidationRefusalFromResult() = %q, %q, %v, want a typed refusal reason", code, reason, ok)
	}
}

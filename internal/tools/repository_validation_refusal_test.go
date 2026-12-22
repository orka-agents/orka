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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

type memoryRefusalStore struct {
	events []store.MonitorEvent
}

func (s *memoryRefusalStore) CreateMonitorEvent(_ context.Context, event *store.MonitorEvent) error {
	for _, existing := range s.events {
		if existing.ID == event.ID {
			return store.ErrConflict
		}
	}
	s.events = append(s.events, *event)
	return nil
}

func (s *memoryRefusalStore) ListMonitorEvents(_ context.Context, filter store.MonitorEventFilter) ([]store.MonitorEvent, string, error) {
	var out []store.MonitorEvent
	for _, event := range s.events {
		if (filter.ID == "" || event.ID == filter.ID) && (filter.EventType == "" || event.EventType == filter.EventType) &&
			(filter.Namespace == "" || event.MonitorNamespace == filter.Namespace) {
			out = append(out, event)
		}
	}
	return out, "", nil
}

func refusalTestReviewTask(createdBy string) *corev1alpha1.Task {
	return &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: "review", Namespace: "default", UID: "review-uid",
		Labels: map[string]string{labels.LabelCreatedBy: createdBy},
		Annotations: map[string]string{
			labels.AnnotationRepositoryMonitorName: "monitor", labels.AnnotationMonitorRunID: "run-1",
			labels.AnnotationMonitorItemKind: "pull_request", labels.AnnotationMonitorItemNumber: "3",
			labels.AnnotationMonitorHeadSHA: "abc123",
		},
	}}
}

func TestRecordRepositoryValidationRefusalKeepsTheFirstBoundedRefusal(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := refusalTestReviewTask(repositoryValidationCreatedBy)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build()
	refusals := &memoryRefusalStore{}
	ctx := context.Background()
	reason := "first refusal token=ghp_abcdefghijklmnopqrstuvwxyz0123456789 " + strings.Repeat("x", 2*RepositoryValidationRefusalMaxReason)
	if err := RecordRepositoryValidationRefusal(ctx, refusals, reader, task.Namespace, task.Name, string(task.UID), "Not A Code!", reason); err != nil {
		t.Fatal(err)
	}
	if err := RecordRepositoryValidationRefusal(ctx, refusals, reader, task.Namespace, task.Name, string(task.UID), "broker_prompt_inactive", "second"); err != nil {
		t.Fatalf("duplicate refusal error = %v", err)
	}
	refusal, err := FindRepositoryValidationRefusal(ctx, refusals, task.Namespace, RepositoryValidationTaskName(task), string(task.UID))
	if err != nil || refusal == nil {
		t.Fatalf("refusal = %#v err = %v", refusal, err)
	}
	if refusal.Code != repositoryValidationRefusalFallback || !strings.HasPrefix(refusal.Reason, "first refusal") ||
		len(refusal.Reason) > RepositoryValidationRefusalMaxReason || strings.Contains(refusal.Reason, "ghp_") {
		t.Fatalf("refusal = %#v, want the first refusal with a bounded, redacted reason", refusal)
	}
	if other, err := FindRepositoryValidationRefusal(ctx, refusals, task.Namespace, RepositoryValidationTaskName(task), "other-uid"); err != nil || other != nil {
		t.Fatalf("refusal for another review UID = %#v err = %v", other, err)
	}
}

func TestRecordRepositoryValidationRefusalSkipsTasksOutsideRepositoryMonitorReviews(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := refusalTestReviewTask("someone-else")
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build()
	refusals := &memoryRefusalStore{}
	if err := RecordRepositoryValidationRefusal(context.Background(), refusals, reader, task.Namespace, task.Name, string(task.UID), "broker_prompt_inactive", "refused"); err != nil {
		t.Fatal(err)
	}
	if err := RecordRepositoryValidationRefusal(context.Background(), refusals, reader, task.Namespace, task.Name, "stale-uid", "broker_prompt_inactive", "refused"); err != nil {
		t.Fatal(err)
	}
	if len(refusals.events) != 0 {
		t.Fatalf("recorded refusals for a non-review task: %#v", refusals.events)
	}
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestRunValidationRefusalFromResultUsesTheToolErrorType(t *testing.T) {
	code, reason, ok := RunValidationRefusalFromResult([]byte(`{"success":false,"error":"the validation command Secret does not match this review","errorType":"validation_task_conflict"}`))
	if !ok || code != "validation_task_conflict" || !strings.Contains(reason, "already bound") {
		t.Fatalf("refusal = (%q, %q, %v)", code, reason, ok)
	}
	private := `tasks.orka.ai is forbidden: User "system:serviceaccount:orka-system:orka-controller" cannot create resource "tasks"`
	code, reason, ok = RunValidationRefusalFromResult([]byte(`{"success":false,"error":` + strconvQuote(private) + `,"errorType":"permission_denied"}`))
	if !ok || code != "permission_denied" || strings.Contains(reason, "serviceaccount") || strings.Contains(reason, "orka-system") {
		t.Fatalf("refusal = (%q, %q, %v), want a fixed reason without the API server diagnostic", code, reason, ok)
	}
	if code, _, ok := RunValidationRefusalFromResult([]byte(`{"isError":true,"code":"invalid_arguments","error":"arguments must be a JSON object"}`)); !ok || code != "invalid_arguments" {
		t.Fatalf("registry argument refusal = (%q, %v), want invalid_arguments recorded", code, ok)
	}
	for _, result := range []string{
		`{"success":false,"error":"private diagnostic","errorType":"novel_type"}`,
		`{"isError":true,"code":"tool_outcome_unknown","error":"The tool may have run. Do not repeat it automatically."}`,
		`not json`,
	} {
		if code, reason, ok := RunValidationRefusalFromResult([]byte(result)); ok {
			t.Fatalf("result %s counted as a refusal (%q, %q)", result, code, reason)
		}
	}
}

package repairbudget

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestClassifyPreStartFailure(t *testing.T) {
	const genericDiagnostic = "repair Task failed ACP planning before admission"
	tests := []struct {
		name string
		edit func(*corev1alpha1.TaskStatus)
		want string
	}{
		{name: "Codex refusal", want: codexNativeToolRefusal},
		{name: "unknown message", edit: func(status *corev1alpha1.TaskStatus) { status.Execution.Message = "private details" }, want: genericDiagnostic},
		{name: "invalid workspace", edit: func(status *corev1alpha1.TaskStatus) { status.Execution.Reason = "InvalidWorkspace" }, want: genericDiagnostic},
		{name: "ambiguous failure", edit: func(status *corev1alpha1.TaskStatus) { status.Execution = nil }},
		{name: "started", edit: func(status *corev1alpha1.TaskStatus) { now := metav1.Now(); status.StartTime = &now }},
		{name: "pending", edit: func(status *corev1alpha1.TaskStatus) { status.Phase = corev1alpha1.TaskPhasePending }},
		{name: "cancelled", edit: func(status *corev1alpha1.TaskStatus) { status.Phase = corev1alpha1.TaskPhaseCancelled }},
		{name: "succeeded", edit: func(status *corev1alpha1.TaskStatus) { status.Phase = corev1alpha1.TaskPhaseSucceeded }},
		{name: "bound", edit: func(status *corev1alpha1.TaskStatus) {
			status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{}
		}, want: codexNativeToolRefusal},
		{name: "attempted", edit: func(status *corev1alpha1.TaskStatus) { status.Execution.Attempt = 1 }},
		{name: "runtime pool", edit: func(status *corev1alpha1.TaskStatus) { status.Execution.RuntimePoolUID = "pool" }},
		{name: "job created", edit: func(status *corev1alpha1.TaskStatus) { status.JobName = "job" }},
		{name: "publication evidence", edit: func(status *corev1alpha1.TaskStatus) { status.Delivery.PublicationID = "publication" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status := corev1alpha1.TaskStatus{
				Phase: corev1alpha1.TaskPhaseFailed,
				Execution: &corev1alpha1.TaskExecutionStatus{
					State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
					Reason: "InvalidRuntimeProfile", Message: codexNativeToolRefusal,
				},
				Delivery: &corev1alpha1.TaskDeliveryStatus{
					State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
				},
			}
			if test.edit != nil {
				test.edit(&status)
			}
			wantReason := ""
			if test.want != "" {
				wantReason = PreStartFailureReason
			}
			reason, diagnostic := ClassifyPreStartFailure(status)
			if reason != wantReason || diagnostic != test.want {
				t.Fatalf("ClassifyPreStartFailure = (%q, %q), want (%q, %q)", reason, diagnostic, wantReason, test.want)
			}
		})
	}
}

func TestClassifyPreStartFailureSessionConflicts(t *testing.T) {
	failed := func(reason string, edit func(*corev1alpha1.TaskStatus)) corev1alpha1.TaskStatus {
		status := corev1alpha1.TaskStatus{
			Phase: corev1alpha1.TaskPhaseFailed, Attempts: 1,
			Execution: &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
				Attempt: 1, PromptID: "prompt-1", Reason: corev1alpha1.TaskExecutionReason(reason), Message: "private details",
			},
		}
		if edit != nil {
			edit(&status)
		}
		return status
	}
	tests := []struct {
		name   string
		status corev1alpha1.TaskStatus
		want   bool
	}{
		{name: "baseline moved", status: failed(ReasonSessionBaselineMoved, nil), want: true},
		{name: "configuration mismatch", status: failed(ReasonSessionConfigurationMismatch, nil), want: true},
		{name: "not requested delivery", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) {
			status.Delivery = &corev1alpha1.TaskDeliveryStatus{
				State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
			}
		}), want: true},
		{name: "prompt failed", status: failed("PromptFailed", nil)},
		{name: "workspace unsupported", status: failed("WorkspaceUnsupported", nil)},
		{name: "retried", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) { status.Attempts = 2 })},
		{name: "started", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) {
			started := metav1.Now()
			status.StartTime = &started
		})},
		{name: "started configuration mismatch", status: failed(ReasonSessionConfigurationMismatch, func(status *corev1alpha1.TaskStatus) {
			started := metav1.Now()
			status.StartTime = &started
		})},
		{name: "job created", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) { status.JobName = "job" })},
		{name: "result", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) {
			status.ResultRef = &corev1alpha1.ResultReference{}
		})},
		{name: "publication evidence", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) {
			status.Delivery = &corev1alpha1.TaskDeliveryStatus{PublicationID: "publication"}
		})},
		{name: "cancelled", status: failed(ReasonSessionBaselineMoved, func(status *corev1alpha1.TaskStatus) {
			status.Phase = corev1alpha1.TaskPhaseCancelled
		})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reason, diagnostic := ClassifyPreStartFailure(test.status)
			if test.want && (reason != PreStartFailureReason || diagnostic == "") {
				t.Fatalf("ClassifyPreStartFailure = (%q, %q), want a pre-start failure", reason, diagnostic)
			}
			if !test.want && reason != "" {
				t.Fatalf("ClassifyPreStartFailure = (%q, %q), want a charged failure", reason, diagnostic)
			}
		})
	}
}

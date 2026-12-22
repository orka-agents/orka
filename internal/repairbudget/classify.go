package repairbudget

import (
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const PreStartFailureReason = "repair_task_pre_start_failure"

const (
	ReasonWorkspaceMergeRejected       = "WorkspaceMergeRejected"
	ReasonSessionBaselineMoved         = "SessionBaselineMoved"
	ReasonSessionConfigurationMismatch = "SessionConfigurationMismatch"
)

const InfrastructureFailureReasonPrefix = "repair_task_infrastructure_failure:"

const (
	InfrastructureClassRuntimeLost         = "runtime_lost"
	InfrastructureClassWorkspaceFailed     = "workspace_failed"
	InfrastructureClassCredentialBlocked   = "credential_blocked"
	InfrastructureClassIdentityUnavailable = "identity_unavailable"
)

const codexNativeToolRefusal = "codex ACP runtime cannot exactly enforce provider-native tool restrictions"

func ClassifyPreStartFailure(status corev1alpha1.TaskStatus) (reason, diagnostic string) {
	if diagnostic := sessionConflictDiagnostic(status); diagnostic != "" {
		return PreStartFailureReason, diagnostic
	}
	if status.Phase != corev1alpha1.TaskPhaseFailed || hasTaskExecutionEvidence(status) ||
		!unadmittedExecution(status.Execution) || !unrequestedDelivery(status.Delivery) {
		return "", ""
	}
	if status.Execution.Reason == "InvalidRuntimeProfile" && status.Execution.Message == codexNativeToolRefusal {
		return PreStartFailureReason, codexNativeToolRefusal
	}
	return PreStartFailureReason, "repair Task failed ACP planning before admission"
}

func sessionConflictDiagnostic(status corev1alpha1.TaskStatus) string {
	execution := status.Execution
	if status.Phase != corev1alpha1.TaskPhaseFailed || execution == nil ||
		execution.State != corev1alpha1.TaskExecutionStateFailed || execution.Outcome != corev1alpha1.TaskExecutionOutcomeFailed ||
		status.StartTime != nil || status.Attempts > 1 || execution.Attempt > 1 || status.Iteration != 0 ||
		status.JobName != "" || status.JobUID != "" || status.ExecutionOutcome != nil || status.ResultRef != nil ||
		status.ExecutionWorkspace != nil || len(status.ConnectionBindings) > 0 || len(status.ChildTasks) > 0 || status.Wait != nil ||
		!unrequestedDelivery(status.Delivery) {
		return ""
	}
	switch string(execution.Reason) {
	case string(corev1alpha1.TaskExecutionReasonPublicationCapabilityUnavailable):
		if execution.Attempt == 1 && execution.PromptID != "" && execution.RuntimeSessionUID == "" {
			return "repair Task lacked a required publication capability before the prompt"
		}
	case ReasonWorkspaceMergeRejected:
		return "repair Task failed merge workspace validation before the prompt"
	case ReasonSessionBaselineMoved:
		return "repair Task found the pull request branch moved before the runtime started"
	case ReasonSessionConfigurationMismatch:
		return "repair Task Session no longer matches the repairer Agent configuration"
	}
	return ""
}

func hasTaskExecutionEvidence(status corev1alpha1.TaskStatus) bool {
	return status.StartTime != nil || status.Attempts != 0 || status.Iteration != 0 ||
		status.JobName != "" || status.JobUID != "" ||
		status.ExecutionOutcome != nil || status.ResultRef != nil || status.ExecutionWorkspace != nil ||
		len(status.ConnectionBindings) > 0 || len(status.ChildTasks) > 0 || status.Wait != nil
}

func unadmittedExecution(execution *corev1alpha1.TaskExecutionStatus) bool {
	if execution == nil {
		return false
	}
	if execution.Reason != "InvalidRuntimeProfile" && execution.Reason != "InvalidWorkspace" &&
		execution.Reason != corev1alpha1.TaskExecutionReasonPublicationCapabilityUnavailable {
		return false
	}
	return *execution == (corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateFailed, Outcome: corev1alpha1.TaskExecutionOutcomeFailed,
		Reason: execution.Reason, Message: execution.Message, LastTransitionTime: execution.LastTransitionTime,
	})
}

func unrequestedDelivery(delivery *corev1alpha1.TaskDeliveryStatus) bool {
	return delivery == nil || *delivery == (corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateNotRequested, Outcome: corev1alpha1.TaskDeliveryOutcomeNotRequested,
		LastTransitionTime: delivery.LastTransitionTime,
	})
}

func InfrastructureFailureReason(class string) string {
	return InfrastructureFailureReasonPrefix + class
}

func InfrastructureFailureClass(lastError string) string {
	class, ok := strings.CutPrefix(lastError, InfrastructureFailureReasonPrefix)
	if !ok || !knownInfrastructureClass(class) {
		return ""
	}
	return class
}

func knownInfrastructureClass(class string) bool {
	switch class {
	case InfrastructureClassRuntimeLost, InfrastructureClassWorkspaceFailed,
		InfrastructureClassCredentialBlocked, InfrastructureClassIdentityUnavailable:
		return true
	}
	return false
}

func HasUnknownExecutionOutcome(status corev1alpha1.TaskStatus) bool {
	execution := status.Execution
	return execution != nil && (execution.State == corev1alpha1.TaskExecutionStateOutcomeUnknown ||
		execution.Outcome == corev1alpha1.TaskExecutionOutcomeOutcomeUnknown)
}

func ClassifyInfrastructureFailure(status corev1alpha1.TaskStatus) string {
	if status.Phase != corev1alpha1.TaskPhaseFailed || HasUnknownExecutionOutcome(status) {
		return ""
	}
	if delivery := status.Delivery; delivery != nil && delivery.State == corev1alpha1.TaskDeliveryStateCredentialBlocked &&
		delivery.Outcome == corev1alpha1.TaskDeliveryOutcomeCredentialBlocked {
		return InfrastructureClassCredentialBlocked
	}
	execution := status.Execution
	if execution == nil || !unrequestedDelivery(status.Delivery) {
		return ""
	}
	if execution.State != corev1alpha1.TaskExecutionStateFailed || execution.Outcome != corev1alpha1.TaskExecutionOutcomeFailed {
		return ""
	}
	switch string(execution.Reason) {
	case string(corev1alpha1.TaskExecutionReasonRuntimeLost):
		return InfrastructureClassRuntimeLost
	case "WorkspaceFailed":
		return InfrastructureClassWorkspaceFailed
	case "CredentialBlocked":
		return InfrastructureClassCredentialBlocked
	case "IdentityUnavailable":
		return InfrastructureClassIdentityUnavailable
	}
	return ""
}

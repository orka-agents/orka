package controller

import (
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestTaskDispatchabilityFollowsImmutableContract(t *testing.T) {
	t.Parallel()
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent}}
	if taskDispatchableByACP(task) {
		t.Fatal("unbound agent Task must not be dispatchable")
	}

	task.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{
		ContractVersion: corev1alpha1.AgentRuntimeContractVersion("orka.harness.v1"),
	}
	if taskDispatchableByACP(task) {
		t.Fatal("harness-v1 binding must not dispatch")
	}

	task.Status.AgentExecutionBinding.ContractVersion = corev1alpha1.AgentRuntimeContractHarnessV2
	if !taskDispatchableByACP(task) {
		t.Fatal("harness-v2 binding selected the wrong dispatcher")
	}

	task.Spec.Type = corev1alpha1.TaskTypeContainer
	if taskDispatchableByACP(task) {
		t.Fatal("non-agent Task must not be dispatched by an agent harness")
	}
}

package controller

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestCompletedRetiredACPTaskStillRejectsUnvalidatedRestoredBinding(t *testing.T) {
	t.Parallel()
	task, attempt := promptAttemptReclaimFinalizerFixture(t)
	task.DeletionTimestamp = nil
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	binding := testACPExecuteBindingForDispatcher()
	binding.Task.UID = types.UID("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	task.Status.AgentExecutionBinding = binding
	if !acpTaskHasUnvalidatedSourceIdentity(task) || !meta.IsStatusConditionTrue(task.Status.Conditions, conditionTypeACPArtifactsRetired) {
		t.Fatal("fixture is not a retired Task with an unvalidated restored identity")
	}
	controlStore := &promptAttemptReclaimControlStore{attempt: attempt}
	retirer := &recordingIdentityRetirer{}
	reconciler := &TaskReconciler{DurableControlStore: controlStore, ACPArtifactRetirer: retirer}

	result, err := reconciler.handleCompleted(context.Background(), task)
	if err != nil || result.RequeueAfter != 30*time.Second {
		t.Fatalf("retired Task with an unvalidated restored binding = %v, %v, want a 30s readiness hold", result, err)
	}
	if len(retirer.calls) != 0 || len(controlStore.getAttemptIDs) != 0 {
		t.Fatalf("unvalidated restored binding reached retirement: retire=%v attempts=%v", retirer.calls, controlStore.getAttemptIDs)
	}
}

func TestCompletedRetiredACPTaskSkipsArtifactReadiness(t *testing.T) {
	t.Parallel()
	task, attempt := promptAttemptReclaimFinalizerFixture(t)
	task.DeletionTimestamp = nil
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	if acpTaskHasUnvalidatedSourceIdentity(task) || !meta.IsStatusConditionTrue(task.Status.Conditions, conditionTypeACPArtifactsRetired) {
		t.Fatal("fixture is not a retired Task with a validated identity")
	}
	controlStore := &promptAttemptReclaimControlStore{attempt: attempt}
	retirer := &recordingIdentityRetirer{}
	reconciler := &TaskReconciler{DurableControlStore: controlStore, ACPArtifactRetirer: retirer}

	result, err := reconciler.handleCompleted(context.Background(), task)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("retired Task = %v, %v, want completion without a readiness hold", result, err)
	}
	if len(retirer.calls) != 0 || len(controlStore.getAttemptIDs) != 0 {
		t.Fatalf("retired Task re-read readiness: retire=%v attempts=%v", retirer.calls, controlStore.getAttemptIDs)
	}
}

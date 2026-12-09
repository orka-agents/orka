package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func staleRecoveryTestTask(uid string, epoch int64) corev1alpha1.Task {
	return corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-system", Name: uid, UID: types.UID(uid)},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
		Status: corev1alpha1.TaskStatus{
			AgentExecutionBinding: &corev1alpha1.AgentExecutionBinding{ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2},
			Execution:             &corev1alpha1.TaskExecutionStatus{ControllerEpoch: epoch},
		},
	}
}

func staleRecoveryNames(tasks []*corev1alpha1.Task) []string {
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		names = append(names, task.Name)
	}
	return names
}

func TestStaleRecoveryBacksOffTasksThatKeepFailing(t *testing.T) {
	dispatcher := &ACPDispatcher{}
	fence := store.ControllerEpochFence{Epoch: 60}
	tasks := []corev1alpha1.Task{
		staleRecoveryTestTask("blocked", 54), staleRecoveryTestTask("recoverable", 59), staleRecoveryTestTask("current", 60),
	}
	now := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	if got := staleRecoveryNames(dispatcher.staleRecoveryCandidates(tasks, fence, now)); len(got) != 2 || got[0] != "blocked" || got[1] != "recoverable" {
		t.Fatalf("first candidates = %v, want both stale tasks", got)
	}
	dispatcher.recordStaleRecoveryAttempt("blocked", true, now)
	dispatcher.recordStaleRecoveryAttempt("recoverable", false, now)

	wantDelay := acpStaleRecoveryInitialBackoff
	for attempt := range 8 {
		early := now.Add(wantDelay - time.Millisecond)
		if got := staleRecoveryNames(dispatcher.staleRecoveryCandidates(tasks, fence, early)); len(got) != 1 || got[0] != "recoverable" {
			t.Fatalf("attempt %d candidates before the backoff ends = %v, want only the task that did not fail", attempt, got)
		}
		now = now.Add(wantDelay)
		if got := staleRecoveryNames(dispatcher.staleRecoveryCandidates(tasks, fence, now)); len(got) != 2 {
			t.Fatalf("attempt %d candidates after the backoff = %v, want the blocked task retried", attempt, got)
		}
		dispatcher.recordStaleRecoveryAttempt("blocked", true, now)
		wantDelay = min(2*wantDelay, acpStaleRecoveryMaxBackoff)
	}
	if wantDelay != acpStaleRecoveryMaxBackoff {
		t.Fatalf("backoff reached %s, want the %s cap", wantDelay, acpStaleRecoveryMaxBackoff)
	}

	dispatcher.recordStaleRecoveryAttempt("blocked", false, now)
	if got := staleRecoveryNames(dispatcher.staleRecoveryCandidates(tasks, fence, now)); len(got) != 2 {
		t.Fatalf("candidates after a successful recovery = %v, want the task eligible at once", got)
	}
}

func TestStaleRecoveryForgetsTasksThatAreNoLongerStale(t *testing.T) {
	dispatcher := &ACPDispatcher{}
	fence := store.ControllerEpochFence{Epoch: 60}
	now := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	dispatcher.recordStaleRecoveryAttempt("gone", true, now)
	dispatcher.recordStaleRecoveryAttempt("advanced", true, now)
	tasks := []corev1alpha1.Task{staleRecoveryTestTask("advanced", 60), staleRecoveryTestTask("blocked", 54)}
	dispatcher.recordStaleRecoveryAttempt("blocked", true, now)
	if got := dispatcher.staleRecoveryCandidates(tasks, fence, now); len(got) != 0 {
		t.Fatalf("candidates = %v, want none while the blocked task backs off", staleRecoveryNames(got))
	}
	if _, kept := dispatcher.staleRecoveryRetries["blocked"]; !kept || len(dispatcher.staleRecoveryRetries) != 1 {
		t.Fatalf("retries = %v, want only the still-stale task remembered", dispatcher.staleRecoveryRetries)
	}
}

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestRuntimePoolPodFailureReportsStuckContainers(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]bool{
		"CreateContainerError":       true,
		"CreateContainerConfigError": true,
		"RegistryUnavailable":        true,
		"ImagePullBackOff":           true,
		"CrashLoopBackOff":           true,
		"ContainerCreating":          false,
		"PodInitializing":            false,
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			pods := []corev1.Pod{{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: runtimeField, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
			}}}}}
			got, message, failed := runtimePoolPodFailure(pods)
			if failed != want {
				t.Fatalf("runtimePoolPodFailure() = %q, %q, %t; want failed = %t", got, message, failed, want)
			}
			if want && (got != corev1alpha1.RuntimePoolReasonRolloutFailed || message != "runtime container failed: "+reason) {
				t.Fatalf("runtimePoolPodFailure() = %q, %q", got, message)
			}
		})
	}
}

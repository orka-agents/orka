/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestRuntimePoolDefaultConstants(t *testing.T) {
	if DefaultRuntimePoolDesiredReplicas != 0 {
		t.Fatalf("DefaultRuntimePoolDesiredReplicas = %d, want 0", DefaultRuntimePoolDesiredReplicas)
	}
	if DefaultRuntimePoolMaxResidentSessions != 10 {
		t.Fatalf("DefaultRuntimePoolMaxResidentSessions = %d, want 10", DefaultRuntimePoolMaxResidentSessions)
	}
	if DefaultRuntimePoolMaxRunningPrompts != 4 {
		t.Fatalf("DefaultRuntimePoolMaxRunningPrompts = %d, want 4", DefaultRuntimePoolMaxRunningPrompts)
	}
	if DefaultRuntimePoolColdStartTimeoutSeconds != 120 {
		t.Fatalf("DefaultRuntimePoolColdStartTimeoutSeconds = %d, want 120", DefaultRuntimePoolColdStartTimeoutSeconds)
	}
}

func TestRuntimePoolLifecycleConstants(t *testing.T) {
	tests := []struct {
		got  RuntimePoolLifecycle
		want string
	}{
		{RuntimePoolLifecycleStopped, "Stopped"},
		{RuntimePoolLifecycleStarting, "Starting"},
		{RuntimePoolLifecycleServing, "Serving"},
		{RuntimePoolLifecycleDraining, "Draining"},
		{RuntimePoolLifecycleQuiescent, "Quiescent"},
		{RuntimePoolLifecycleStopping, "Stopping"},
		{RuntimePoolLifecycleDegraded, "Degraded"},
		{RuntimePoolLifecycleAmbiguous, "Ambiguous"},
	}
	for _, tt := range tests {
		if string(tt.got) != tt.want {
			t.Errorf("RuntimePoolLifecycle = %q, want %q", tt.got, tt.want)
		}
	}
}

func TestRuntimePoolRegisteredWithScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	obj, err := scheme.New(GroupVersion.WithKind("RuntimePool"))
	if err != nil {
		t.Fatalf("scheme.New(RuntimePool): %v", err)
	}
	if _, ok := obj.(*RuntimePool); !ok {
		t.Fatalf("scheme.New(RuntimePool) returned %T", obj)
	}
}

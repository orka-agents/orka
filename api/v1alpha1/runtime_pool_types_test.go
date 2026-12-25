/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"testing"
)

func TestRuntimePoolDefaultConstants(t *testing.T) {
	if DefaultRuntimePoolMaxResidentSessions != 10 {
		t.Fatalf("DefaultRuntimePoolMaxResidentSessions = %d, want 10", DefaultRuntimePoolMaxResidentSessions)
	}
	if DefaultRuntimePoolMaxRunningPrompts != 4 {
		t.Fatalf("DefaultRuntimePoolMaxRunningPrompts = %d, want 4", DefaultRuntimePoolMaxRunningPrompts)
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

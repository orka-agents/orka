/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"maps"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func validatedToolStatus(generation int64) corev1alpha1.ToolStatus {
	return corev1alpha1.ToolStatus{Conditions: []metav1.Condition{{
		Type: corev1alpha1.ToolConditionAvailable, Status: metav1.ConditionTrue,
		Reason: "EndpointReachable", ObservedGeneration: generation,
	}}}
}

func TestLoadCustomToolsOmitsToolsWithoutCurrentValidation(t *testing.T) {
	invalid := validatedToolStatus(3)
	invalid.Conditions[0].Status = metav1.ConditionFalse
	invalid.Conditions[0].Reason = corev1alpha1.ToolReasonInvalidConfiguration
	tool := func(name string, status corev1alpha1.ToolStatus) client.Object {
		return &corev1alpha1.Tool{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", Generation: 3}, Status: status}
	}
	objects := []client.Object{
		tool("invalid", invalid),
		tool("stale", validatedToolStatus(2)),
		tool("unobserved", corev1alpha1.ToolStatus{}),
		tool("current", validatedToolStatus(3)),
	}
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(objects...).Build()

	loaded, err := loadCustomTools(t.Context(), c, "team", []string{"invalid", "stale", "unobserved", "current"})
	if err != nil {
		t.Fatalf("loadCustomTools() error = %v", err)
	}
	if len(loaded) != 1 || loaded["current"] == nil {
		t.Fatalf("loadCustomTools() = %v, want only the currently validated Tool", slices.Collect(maps.Keys(loaded)))
	}
}

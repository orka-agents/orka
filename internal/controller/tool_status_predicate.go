package controller

import (
	"maps"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func toolStatusOnlyUpdatePredicate() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		oldTool, okOld := e.ObjectOld.(*corev1alpha1.Tool)
		newTool, okNew := e.ObjectNew.(*corev1alpha1.Tool)
		if !okOld || !okNew || newTool.Spec.MCP != nil || oldTool.ResourceVersion == newTool.ResourceVersion {
			return true
		}
		return oldTool.UID != newTool.UID || oldTool.Generation != newTool.Generation ||
			!oldTool.DeletionTimestamp.Equal(newTool.DeletionTimestamp) ||
			!slices.Equal(oldTool.Finalizers, newTool.Finalizers) ||
			!maps.Equal(oldTool.Annotations, newTool.Annotations) || !maps.Equal(oldTool.Labels, newTool.Labels)
	}}
}

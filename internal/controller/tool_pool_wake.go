package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func (r *ToolReconciler) requestsForSubstrateActorPool(ctx context.Context, object client.Object) []reconcile.Request {
	pool, ok := object.(*corev1alpha1.SubstrateActorPool)
	if !ok || pool == nil {
		return nil
	}
	var options []client.ListOption
	if r.EnforceNamespaceIsolation {
		options = append(options, client.InNamespace(pool.Namespace))
	}
	tools := &corev1alpha1.ToolList{}
	if err := r.List(ctx, tools, options...); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Tools for a SubstrateActorPool change", "pool", pool.Name)
		return nil
	}
	var requests []reconcile.Request
	for i := range tools.Items {
		tool := &tools.Items[i]
		if tool.Spec.MCP == nil || tool.Spec.MCP.SubstrateActor == nil {
			continue
		}
		name, namespace := substrateActorPoolReference(tool.Spec.MCP.SubstrateActor.PoolRef, tool.Namespace)
		if name == pool.Name && namespace == pool.Namespace {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tool.Namespace, Name: tool.Name}})
		}
	}
	return requests
}

func substrateActorPoolToolWakePredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPool, okOld := e.ObjectOld.(*corev1alpha1.SubstrateActorPool)
			newPool, okNew := e.ObjectNew.(*corev1alpha1.SubstrateActorPool)
			if !okOld || !okNew {
				return false
			}
			becameReady := oldPool.Status.Phase != newPool.Status.Phase &&
				newPool.Status.Phase == corev1alpha1.SubstrateActorPoolPhaseReady
			return becameReady ||
				oldPool.UID != newPool.UID ||
				oldPool.Generation != newPool.Generation ||
				oldPool.Status.TemplateUID != newPool.Status.TemplateUID
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

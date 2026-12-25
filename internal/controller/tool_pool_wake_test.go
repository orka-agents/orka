package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestSubstrateActorPoolToolWakePredicate(t *testing.T) {
	ready := &corev1alpha1.SubstrateActorPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", UID: "first", Generation: 2, ResourceVersion: "1"},
		Status: corev1alpha1.SubstrateActorPoolStatus{
			Phase: corev1alpha1.SubstrateActorPoolPhaseReady, TemplateUID: "template", ObservedGeneration: 2,
		},
	}
	with := func(mutate func(*corev1alpha1.SubstrateActorPool)) *corev1alpha1.SubstrateActorPool {
		changed := ready.DeepCopy()
		mutate(changed)
		return changed
	}
	failed := with(func(p *corev1alpha1.SubstrateActorPool) { p.Status.Phase = corev1alpha1.SubstrateActorPoolPhaseFailed })
	unpinned := with(func(p *corev1alpha1.SubstrateActorPool) { p.Status = corev1alpha1.SubstrateActorPoolStatus{} })
	pinned := with(func(p *corev1alpha1.SubstrateActorPool) { p.Status.Phase = "" })
	wakes := substrateActorPoolToolWakePredicate()
	for name, test := range map[string]struct {
		oldPool, newPool *corev1alpha1.SubstrateActorPool
		want             bool
	}{
		"resync":              {ready, ready, false},
		"template UID pinned": {unpinned, pinned, true},
		"became Ready":        {pinned, ready, true},
		"recovered":           {failed, ready, true},
		"failed":              {ready, failed, false},
		"scaled":              {ready, with(func(p *corev1alpha1.SubstrateActorPool) { p.Generation++ }), true},
		"recreated":           {ready, with(func(p *corev1alpha1.SubstrateActorPool) { p.UID = "second" }), true},
		"density refreshed": {ready, with(func(p *corev1alpha1.SubstrateActorPool) {
			p.ResourceVersion = "2"
			p.Status.ActorCount, p.Status.WorkerCount, p.Status.ActorsPerWorker = 9, 3, "3.00"
			p.Status.Message = "refreshed"
			p.Status.Conditions = []metav1.Condition{{Type: conditionReasonReady, LastTransitionTime: metav1.NewTime(time.Unix(1, 0))}}
		}), false},
		"finalizer added": {ready, with(func(p *corev1alpha1.SubstrateActorPool) { p.Finalizers = []string{substrateActorPoolFinalizer} }), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := wakes.Update(event.UpdateEvent{ObjectOld: test.oldPool, ObjectNew: test.newPool}); got != test.want {
				t.Fatalf("Update() = %t, want %t", got, test.want)
			}
		})
	}
	if !wakes.Create(event.CreateEvent{Object: ready}) || !wakes.Delete(event.DeleteEvent{Object: ready}) {
		t.Fatal("creating or deleting a pool must wake its Tools")
	}
}

func TestRequestsForSubstrateActorPoolRespectsNamespaceIsolation(t *testing.T) {
	pool := poolWakePool("pools", "shared", 1)
	tool := func(namespace, name string, ref *corev1alpha1.SubstrateActorPoolReference) *corev1alpha1.Tool {
		return &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: corev1alpha1.ToolSpec{MCP: &corev1alpha1.MCPToolServer{
				SubstrateActor: &corev1alpha1.SubstrateMCPActor{TemplateRef: pool.Spec.TemplateRef, PoolRef: ref},
			}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(
		tool("pools", "implicit-namespace", &corev1alpha1.SubstrateActorPoolReference{Name: "shared"}),
		tool("pools", "padded", &corev1alpha1.SubstrateActorPoolReference{Name: " shared ", Namespace: " pools "}),
		tool("pools", "other-pool", &corev1alpha1.SubstrateActorPoolReference{Name: "other"}),
		tool("pools", "unpooled", nil),
		tool("tenant", "same-name-pool", &corev1alpha1.SubstrateActorPoolReference{Name: "shared"}),
		tool("tenant", "cross-namespace", &corev1alpha1.SubstrateActorPoolReference{Name: "shared", Namespace: "pools"}),
		&corev1alpha1.Tool{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "http"}, Spec: corev1alpha1.ToolSpec{HTTP: &corev1alpha1.HTTPExecution{}}},
	).Build()
	for _, test := range []struct {
		isolated bool
		want     []client.ObjectKey
	}{
		{false, []client.ObjectKey{{Namespace: "pools", Name: "implicit-namespace"}, {Namespace: "pools", Name: "padded"}, {Namespace: "tenant", Name: "cross-namespace"}}},
		{true, []client.ObjectKey{{Namespace: "pools", Name: "implicit-namespace"}, {Namespace: "pools", Name: "padded"}}},
	} {
		r := &ToolReconciler{Client: c, EnforceNamespaceIsolation: test.isolated}
		var got []client.ObjectKey
		for _, request := range r.requestsForSubstrateActorPool(context.Background(), pool) {
			got = append(got, request.NamespacedName)
		}
		slices.SortFunc(got, func(a, b client.ObjectKey) int {
			return slices.Compare([]string{a.Namespace, a.Name}, []string{b.Namespace, b.Name})
		})
		if !slices.Equal(got, test.want) {
			t.Errorf("isolation %t: requests = %v, want %v", test.isolated, got, test.want)
		}
	}
}

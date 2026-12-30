package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workspace"
)

func TestSubstrateActorPoolReconcilerWritesStatusOnlyWhenItChanges(t *testing.T) {
	t.Parallel()
	scheme := newSubstrateActorPoolTestScheme(t)
	pool := &corev1alpha1.SubstrateActorPool{
		ObjectMeta: metav1.ObjectMeta{Name: "codex-pool", Namespace: "default", Finalizers: []string{substrateActorPoolFinalizer}},
		Spec: corev1alpha1.SubstrateActorPoolSpec{
			TemplateRef: corev1alpha1.WorkspaceTemplateReference{Name: "codex", Namespace: "ate-demo"}, TargetActors: 3,
		},
		Status: corev1alpha1.SubstrateActorPoolStatus{TemplateUID: "template-uid"},
	}
	writes := 0
	executor := &recordingSubstratePoolExecutor{density: workspace.Density{WorkerCount: 1, ActorCount: 3, ActorsPerWorker: "3.00"}}
	reconciler := &SubstrateActorPoolReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pool).WithObjects(pool).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, options ...client.SubResourceUpdateOption) error {
					writes++
					return c.SubResource(name).Update(ctx, object, options...)
				},
			}).Build(),
		Scheme:                   scheme,
		SubstrateMCPToolsEnabled: true,
		SubstrateExecutorFactory: func(SubstrateConfig) (SubstratePoolExecutor, error) { return executor, nil },
		SubstrateTemplateValidator: func(_ context.Context, request *ExecutionWorkspaceRequest) error {
			request.TemplateUID = "template-uid"
			return nil
		},
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
	reconcile := func(wantWrites int, wantActors int32) {
		t.Helper()
		result, err := reconciler.Reconcile(t.Context(), request)
		if err != nil || result.RequeueAfter != substrateActorPoolRequeue {
			t.Fatalf("Reconcile() = %+v, %v; want the periodic requeue", result, err)
		}
		got := &corev1alpha1.SubstrateActorPool{}
		if err := reconciler.Get(t.Context(), request.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		if writes != wantWrites || got.Status.ActorCount != wantActors {
			t.Fatalf("status writes = %d, actors = %d; want %d and %d", writes, got.Status.ActorCount, wantWrites, wantActors)
		}
	}
	reconcile(1, 3)
	reconcile(1, 3)
	executor.density.ActorCount = 2
	reconcile(2, 2)
}

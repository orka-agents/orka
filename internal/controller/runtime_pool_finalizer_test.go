package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestRuntimePoolCreatesNoDeploymentWithoutItsFinalizer(t *testing.T) {
	t.Parallel()
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), &fakeRuntimePoolSupervisorClient{}, pool)
	runtimePoolTestSyncBootEpoch(t, r)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := object.(*corev1alpha1.RuntimePool); ok {
				return errors.New("API server unavailable")
			}
			return c.Patch(ctx, object, patch, opts...)
		},
	})
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
	require.Error(t, err)
	deployments := &appsv1.DeploymentList{}
	require.NoError(t, r.List(t.Context(), deployments))
	require.Empty(t, deployments.Items)
}

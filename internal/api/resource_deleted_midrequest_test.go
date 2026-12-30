package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestResourceWritesReportAnObjectDeletedMidRequestAsNotFound(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	meta := metav1.ObjectMeta{Name: "gone", Namespace: "default"}
	deleted := func(obj client.Object) error {
		return apierrors.NewNotFound(schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "objects"}, obj.GetName())
	}
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&corev1alpha1.Provider{ObjectMeta: meta},
			&corev1alpha1.Tool{ObjectMeta: meta},
			&corev1alpha1.SubstrateActorPool{ObjectMeta: meta},
			&corev1alpha1.AgentRuntime{ObjectMeta: meta},
		).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
				return deleted(obj)
			},
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				return deleted(obj)
			},
		}).
		Build()
	handlers := NewHandlers(HandlersConfig{Client: kubeClient})
	app := fiber.New()
	app.Delete("/providers/:name", handlers.DeleteProvider)
	app.Delete("/tools/:name", handlers.DeleteTool)
	app.Delete("/substrate-actor-pools/:name", handlers.DeleteSubstrateActorPool)
	app.Put("/substrate-actor-pools/:name", handlers.UpdateSubstrateActorPool)
	app.Put("/agent-runtimes/:name", handlers.UpdateAgentRuntime)

	for _, tt := range []struct{ method, path string }{
		{http.MethodDelete, "/providers/gone"},
		{http.MethodDelete, "/tools/gone"},
		{http.MethodDelete, "/substrate-actor-pools/gone"},
		{http.MethodPut, "/substrate-actor-pools/gone"},
		{http.MethodPut, "/agent-runtimes/gone"},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			resp := testJSONRequest(t, app, tt.method, tt.path, map[string]any{"spec": map[string]any{}})
			defer resp.Body.Close() //nolint:errcheck
			require.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
}

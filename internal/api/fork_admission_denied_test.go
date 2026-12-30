package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store/storetest"
)

func TestForkTaskReportsAnAdmissionDenialAsABadRequest(t *testing.T) {
	t.Parallel()
	h, _ := setupTaskEventHandlers(t, storetest.NewFakeExecutionEventStore(), testTask("default", "source"))
	h.client = interceptor.NewClient(h.client.(client.WithWatch), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "tasks"}, obj.GetName(),
				errors.New(`admission webhook "orka-admission.orka.ai" denied the request: the Agent requires a workspace`))
		},
	})
	app := fiber.New()
	app.Post("/tasks/:id/fork", h.ForkTask)
	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/tasks/source/fork?namespace=default", nil))
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	require.Contains(t, string(body), "the Agent requires a workspace")
}

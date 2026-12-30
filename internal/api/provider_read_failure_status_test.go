package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestAFailedProviderReadIsReportedAsAServerError(t *testing.T) {
	t.Parallel()
	failed := false
	kubeClient := fake.NewClientBuilder().WithScheme(newScheme()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1alpha1.Provider); ok && failed {
				return context.DeadlineExceeded
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	config := DefaultChatConfig()
	resolver := NewProviderResolver(kubeClient, config)
	openAI := NewOpenAICompatHandler(kubeClient, nil, "default", false, config, resolver, nil)
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Post("/chat", newTestChatHandler(t, kubeClient, newTestSessionStore(t), newTestResultStore(t), config).HandleChat)
	app.Post("/anthropic", NewAnthropicCompatHandler(kubeClient, nil, "default", false, config, resolver, nil).HandleMessages)
	app.Post("/completions", openAI.HandleChatCompletions)
	app.Post("/responses", openAI.HandleResponses)

	for _, tt := range []struct{ path, body, wantType string }{
		{"/chat", `{"message":"hello","namespace":"default"}`, ""},
		{"/anthropic", `{"model":"gpt-4o","max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`, "api_error"},
		{"/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`, responsesServerError},
		{"/responses", `{"model":"gpt-4o","store":false,"input":"hello"}`, responsesServerError},
	} {
		for _, read := range []struct {
			failed   bool
			status   int
			wantType string
		}{
			{failed: true, status: http.StatusServiceUnavailable, wantType: tt.wantType},
			{failed: false, status: http.StatusBadRequest, wantType: OAIErrorTypeInvalidRequest},
		} {
			failed = read.failed
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req)
			require.NoError(t, err)
			var body struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
			require.NoError(t, resp.Body.Close())
			require.Equal(t, read.status, resp.StatusCode, "%s: %s", tt.path, body.Error.Message)
			require.Contains(t, body.Error.Message, "failed to resolve provider")
			if tt.wantType != "" {
				require.Equal(t, read.wantType, body.Error.Type, tt.path)
			}
		}
	}
}

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/llm"
)

type modelRecordingProvider struct {
	chatMockProvider
	models []string
}

func (p *modelRecordingProvider) Complete(_ context.Context, req *llm.CompletionRequest) (*llm.CompletionResponse, error) {
	p.models = append(p.models, req.Model)
	return &llm.CompletionResponse{Content: "done"}, nil
}

func TestHandleChatModelWithoutProvider(t *testing.T) {
	const providerType = "test-chat-model"
	provider := &modelRecordingProvider{chatMockProvider: chatMockProvider{name: providerType}}
	llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) { return provider, nil })
	client := fake.NewClientBuilder().WithScheme(newTestScheme()).
		WithRuntimeObjects(providerCRD("default", "default", providerType, "default-model")...).Build()
	handler := newTestChatHandler(t, client, newTestSessionStore(t), newTestResultStore(t), DefaultChatConfig())
	app := fiber.New()
	app.Post("/api/v1/chat", handler.HandleChat)

	for _, body := range []string{`{"message":"hello","model":"requested-model"}`, `{"message":"hello"}`} {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/chat", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		response, err := app.Test(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
	}
	require.Equal(t, []string{"requested-model", "default-model"}, provider.models)
}

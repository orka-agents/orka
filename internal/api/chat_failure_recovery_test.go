package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/llm"
	"github.com/orka-agents/orka/internal/store"
)

type failingTranscriptStore struct {
	store.SessionStore
	store.SessionTurnCommitter
	err error
}

func (s *failingTranscriptStore) LoadTranscript(ctx context.Context, namespace, name string, limit int) ([]store.SessionMessage, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.SessionStore.LoadTranscript(ctx, namespace, name, limit)
}

func TestHandleChatCanRetryTheSameSessionAfterAFailure(t *testing.T) {
	const providerType, sessionID = "chat-failure-recovery", "retried-session"
	for _, failing := range []string{"provider lookup", "agent listing", "transcript load", "completion"} {
		t.Run(failing, func(t *testing.T) {
			provider := &chatMockProvider{name: providerType}
			llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) { return provider, nil })
			unavailable := errors.New("temporarily unavailable")
			failGet, failList := failing == "provider lookup", failing == "agent listing"
			kube := fake.NewClientBuilder().WithScheme(newTestScheme()).
				WithRuntimeObjects(providerCRD(defaultNamespace, defaultNamespace, providerType, "test-model")...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
						if _, ok := object.(*corev1alpha1.Provider); ok && failGet {
							return unavailable
						}
						return c.Get(ctx, key, object, options...)
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
						if _, ok := list.(*corev1alpha1.AgentList); ok && failList {
							return unavailable
						}
						return c.List(ctx, list, options...)
					},
				}).Build()
			base := newTestSessionStore(t)
			committer, ok := base.(store.SessionTurnCommitter)
			require.True(t, ok)
			sessions := &failingTranscriptStore{SessionStore: base, SessionTurnCommitter: committer}
			switch failing {
			case "transcript load":
				sessions.err = unavailable
			case "completion":
				provider.err = &llm.ProviderError{Provider: providerType, StatusCode: http.StatusBadRequest, Message: "rejected"}
			}
			config := DefaultChatConfig()
			config.Provider = defaultNamespace
			config.MaxConcurrent = 1
			app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
			app.Post("/chat", newTestChatHandler(t, kube, sessions, newTestResultStore(t), config).HandleChat)
			post := func() int {
				body, err := json.Marshal(ChatRequest{Message: "hello", SessionID: sessionID, Namespace: defaultNamespace})
				require.NoError(t, err)
				request := httptest.NewRequest(http.MethodPost, "/chat", bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Accept", "application/json")
				response, err := app.Test(request)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				return response.StatusCode
			}

			require.GreaterOrEqual(t, post(), http.StatusBadRequest)
			_, err := sessions.GetSession(t.Context(), defaultNamespace, sessionID)
			require.ErrorIs(t, err, store.ErrNotFound)

			failGet, failList, sessions.err, provider.err = false, false, nil, nil
			require.Equal(t, http.StatusOK, post())
		})
	}
}

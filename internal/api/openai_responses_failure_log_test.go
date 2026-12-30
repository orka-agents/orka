package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/llm"
)

func TestResponsesProviderFailuresAreLoggedButNotReturned(t *testing.T) {
	t.Parallel()
	failedChunk := make(chan llm.StreamChunk, 1)
	failedChunk <- llm.StreamChunk{Error: errors.New("cause-stream-chunk")}
	for cause, tt := range map[string]struct {
		provider *oaiMockProvider
		stream   bool
	}{
		"cause-complete":     {provider: &oaiMockProvider{err: errors.New("cause-complete")}},
		"cause-stream-open":  {provider: &oaiMockProvider{streamErr: errors.New("cause-stream-open")}, stream: true},
		"cause-stream-chunk": {provider: &oaiMockProvider{streamCh: failedChunk}, stream: true},
	} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			logged := captureLogs(t)
			providerType := "responses-log-" + cause
			llm.RegisterProvider(providerType, func(llm.ProviderConfig) (llm.Provider, error) { return tt.provider, nil })
			h, app := setupTestOpenAIHandler(providerCRD("fixture", "default", providerType, "test-model")...)
			app.Post("/openai/v1/responses", h.HandleResponses)
			req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(
				fmt.Sprintf(`{"model":"fixture/test-model","store":false,"stream":%t,"input":"hello"}`, tt.stream)))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			req.Header.Set("X-Orka-Tools", "disabled")
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
			require.NoError(t, err)
			defer resp.Body.Close() //nolint:errcheck
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), "provider failed to produce a valid Responses completion")
			require.NotContains(t, string(body), cause)
			require.Contains(t, logged(), cause)
		})
	}
}

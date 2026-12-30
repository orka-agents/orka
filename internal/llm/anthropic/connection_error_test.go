package anthropic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/orka-agents/orka/internal/llm"
)

func callProvider(ctx context.Context, provider *Provider, stream bool) error {
	req := &llm.CompletionRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}
	if !stream {
		_, err := provider.Complete(ctx, req)
		return err
	}
	chunks, err := provider.Stream(ctx, req)
	for chunk := range chunks {
		err = errors.Join(err, chunk.Error)
	}
	return err
}

func TestUnreachableEndpointIsRetryable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	provider, err := NewProvider(llm.ProviderConfig{APIKey: "test-key", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for name, stream := range map[string]bool{"complete": false, "stream": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := callProvider(t.Context(), provider, stream)
			if pe, ok := errors.AsType[*llm.ProviderError](err); !ok || pe.StatusCode != http.StatusBadGateway || !llm.ShouldRetry(err) {
				t.Errorf("error = %v, retry = %t; want a retryable 502", err, llm.ShouldRetry(err))
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := callProvider(ctx, provider, stream); err != nil && llm.ShouldRetry(err) {
				t.Errorf("cancelled request error = %v; want it not retried", err)
			}
		})
	}
}

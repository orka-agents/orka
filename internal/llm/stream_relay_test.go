package llm

import (
	"context"
	"testing"
	"testing/synctest"
)

type endlessStreamProvider struct{ retryMockProvider }

func (p *endlessStreamProvider) Stream(ctx context.Context, _ *CompletionRequest) (<-chan StreamChunk, error) {
	ch := make(chan StreamChunk)
	go func() {
		defer close(ch)
		for {
			select {
			case ch <- StreamChunk{Content: "x"}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func TestStreamWrappersStopWhenTheReaderLeaves(t *testing.T) {
	inner := &endlessStreamProvider{retryMockProvider{name: "endless"}}
	for name, provider := range map[string]Provider{
		"retry": NewRetryProvider(inner),
		"fallback": NewFallbackProvider(
			FallbackEntry{CooldownKey: "primary", Provider: inner}, nil, NewCooldownTracker()),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				ch, err := provider.Stream(ctx, &CompletionRequest{Model: "m"})
				if err != nil {
					t.Fatalf("Stream() error = %v", err)
				}
				if chunk := <-ch; chunk.Content != "x" {
					t.Fatalf("first chunk = %+v", chunk)
				}
				synctest.Wait()
				cancel()
				synctest.Wait()
			})
		})
	}
}

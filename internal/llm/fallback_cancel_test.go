package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

type cancelledStreamProvider struct {
	retryMockProvider
	cancel  context.CancelFunc
	openErr bool
}

func (p *cancelledStreamProvider) Stream(ctx context.Context, _ *CompletionRequest) (<-chan StreamChunk, error) {
	p.cancel()
	if p.openErr {
		return nil, ctx.Err()
	}
	ch := make(chan StreamChunk, 1)
	ch <- StreamChunk{Error: ctx.Err(), Done: true}
	close(ch)
	return ch, nil
}

func TestFallbackProviderStreamStopsWhenTheRequestIsCancelled(t *testing.T) {
	for name, openErr := range map[string]bool{"open error": true, "first chunk error": false} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = WithUsageRecorder(ctx, func(ctx context.Context, _ store.UsageObservation) error { return ctx.Err() })
			fallback := &retryMockProvider{name: "fallback"}
			provider := NewFallbackProvider(
				FallbackEntry{CooldownKey: "primary", Provider: &cancelledStreamProvider{cancel: cancel, openErr: openErr}},
				[]FallbackEntry{{CooldownKey: "fallback", Provider: &usageProvider{Provider: fallback}}},
				NewCooldownTracker(),
			)
			ch, err := provider.Stream(ctx, &CompletionRequest{Model: "m"})
			if err == nil {
				err = (<-ch).Error
			}
			if !errors.Is(err, context.Canceled) || IsUsagePersistenceError(err) {
				t.Fatalf("error = %v, usage persistence = %t; want the cancellation", err, IsUsagePersistenceError(err))
			}
			if fallback.streamCallCount != 0 {
				t.Fatal("a cancelled request reached the fallback provider")
			}
		})
	}
}

package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

type FallbackEntry struct {
	Provider Provider
	Model    string
}

type FallbackProvider struct {
	primary   Provider
	fallbacks []FallbackEntry
	tracker   *CooldownTracker
}

func NewFallbackProvider(primary Provider, fallbacks []FallbackEntry, tracker *CooldownTracker) *FallbackProvider {
	if tracker == nil {
		tracker = NewCooldownTracker()
	}
	return &FallbackProvider{
		primary:   primary,
		fallbacks: fallbacks,
		tracker:   tracker,
	}
}

func (f *FallbackProvider) Name() string {
	return fmt.Sprintf("fallback(%s)", f.primary.Name())
}

func (f *FallbackProvider) TelemetryProviderName() string {
	return ProviderTelemetryName(f.primary)
}

func (f *FallbackProvider) candidates() []FallbackEntry {
	candidates := make([]FallbackEntry, 0, 1+len(f.fallbacks))
	if !f.tracker.IsCoolingDown(f.primary.Name()) {
		candidates = append(candidates, FallbackEntry{Provider: f.primary})
	}
	for _, fb := range f.fallbacks {
		if !f.tracker.IsCoolingDown(fb.Provider.Name()) {
			candidates = append(candidates, fb)
		}
	}
	if len(candidates) == 0 {
		candidates = append(candidates, FallbackEntry{Provider: f.shortestCooldown()})
	}
	return candidates
}

func (f *FallbackProvider) Complete(ctx context.Context, req *CompletionRequest) (*CompletionResponse, error) {
	logger := log.FromContext(ctx)

	var lastErr error
	for _, c := range f.candidates() {
		callReq := req
		if c.Model != "" {
			clone := *req
			clone.Model = c.Model
			callReq = &clone
		}

		resp, err := c.Provider.Complete(ctx, callReq)
		if err == nil {
			if resp != nil && strings.TrimSpace(resp.Provider) == "" {
				resp.Provider = ProviderTelemetryName(c.Provider)
			}
			f.tracker.Reset(c.Provider.Name())
			return resp, nil
		}

		lastErr = err
		logger.Info("provider failed, trying fallback",
			"provider", c.Provider.Name(), "error", err)

		var pe *ProviderError
		if errors.As(err, &pe) && pe.StatusCode == 429 {
			f.tracker.MarkCooldown(c.Provider.Name())
		}

		if !ShouldFallback(err) && !ShouldRetry(err) {
			return nil, err
		}
	}

	return nil, fmt.Errorf("all providers failed: %w", lastErr)
}

func (f *FallbackProvider) Stream(ctx context.Context, req *CompletionRequest) (<-chan StreamChunk, error) {
	logger := log.FromContext(ctx)

	var lastErr error
	for _, c := range f.candidates() {
		callReq := req
		if c.Model != "" {
			clone := *req
			clone.Model = c.Model
			callReq = &clone
		}

		innerCh, err := c.Provider.Stream(ctx, callReq)
		if err != nil {
			if IsUsagePersistenceError(err) {
				return nil, err
			}
			lastErr = err
			logger.Info("provider stream failed, trying fallback",
				"provider", c.Provider.Name(), "error", err)
			continue
		}

		firstChunk, ok := firstStreamResult(innerCh)
		if !ok {
			ch := make(chan StreamChunk)
			close(ch)
			return ch, nil
		}

		if firstChunk.Error != nil {
			lastErr = firstChunk.Error
			for range innerCh {
			}
			if IsUsagePersistenceError(firstChunk.Error) {
				ch := make(chan StreamChunk, 1)
				ch <- firstChunk
				close(ch)
				return ch, nil
			}

			var pe *ProviderError
			if errors.As(firstChunk.Error, &pe) && pe.StatusCode == 429 {
				f.tracker.MarkCooldown(c.Provider.Name())
			}

			logger.Info("provider stream error on first chunk, trying fallback",
				"provider", c.Provider.Name(), "error", firstChunk.Error)
			continue
		}

		f.tracker.Reset(c.Provider.Name())
		providerName := ProviderTelemetryName(c.Provider)
		modelName := requestModel(callReq)
		outCh := make(chan StreamChunk)
		go func() {
			defer close(outCh)
			outCh <- withStreamTelemetry(firstChunk, providerName, modelName)
			for chunk := range innerCh {
				outCh <- withStreamTelemetry(chunk, providerName, modelName)
			}
		}()
		return outCh, nil
	}

	ch := make(chan StreamChunk, 1)
	if lastErr != nil {
		ch <- StreamChunk{Error: fmt.Errorf("all providers failed: %w", lastErr), Done: true}
	}
	close(ch)
	return ch, nil
}

func firstStreamResult(ch <-chan StreamChunk) (StreamChunk, bool) {
	for chunk := range ch {
		if chunk.Content != "" || chunk.ToolCall != nil || chunk.Done || chunk.Error != nil {
			return chunk, true
		}
	}
	return StreamChunk{}, false
}

func withStreamTelemetry(chunk StreamChunk, providerName, modelName string) StreamChunk {
	if strings.TrimSpace(chunk.Provider) == "" {
		chunk.Provider = providerName
	}
	if strings.TrimSpace(chunk.Model) == "" {
		chunk.Model = modelName
	}
	return chunk
}

func (f *FallbackProvider) shortestCooldown() Provider {
	shortest := f.primary
	shortestDur := f.tracker.CooldownRemaining(f.primary.Name())

	for _, fb := range f.fallbacks {
		dur := f.tracker.CooldownRemaining(fb.Provider.Name())
		if dur < shortestDur {
			shortestDur = dur
			shortest = fb.Provider
		}
	}
	return shortest
}

var _ Provider = (*FallbackProvider)(nil)
var _ TelemetryIdentity = (*FallbackProvider)(nil)

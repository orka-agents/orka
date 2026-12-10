package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

type usageStreamProvider struct {
	Provider
	upstream <-chan StreamChunk
}

func (usageStreamProvider) Name() string { return "fixture" }

func (p usageStreamProvider) Stream(context.Context, *CompletionRequest) (<-chan StreamChunk, error) {
	return p.upstream, nil
}

func TestUsageStreamDeferredFinishWriteLogging(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancel       bool
		rejectFinish bool
		wantStatus   string
	}{
		{name: "upstream close/write succeeds", wantStatus: store.UsageStatusFailed},
		{name: "upstream close/write fails", rejectFinish: true, wantStatus: store.UsageStatusFailed},
		{name: "caller cancellation/write succeeds", cancel: true, wantStatus: store.UsageStatusCancelled},
		{name: "caller cancellation/write fails", cancel: true, rejectFinish: true, wantStatus: store.UsageStatusCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			observations := make([]store.UsageObservation, 0, 2)
			ctx = WithUsageRecorder(ctx, func(_ context.Context, observation store.UsageObservation) error {
				observations = append(observations, observation)
				if tc.rejectFinish && observation.Status != store.UsageStatusStarted {
					return errors.New("recorder fixture error")
				}
				return nil
			})
			upstream := make(chan StreamChunk)
			provider := &usageProvider{Provider: usageStreamProvider{upstream: upstream}}
			out, err := provider.Stream(ctx, &CompletionRequest{Model: "requested-model"})
			require.NoError(t, err)
			if tc.cancel {
				cancel()
			} else {
				close(upstream)
			}
			select {
			case _, ok := <-out:
				require.False(t, ok, "stream forwarded an unexpected chunk")
			case <-time.After(5 * time.Second):
				t.Fatal("stream did not close")
			}

			require.Len(t, observations, 2)
			start, finish := observations[0], observations[1]
			require.Equal(t, store.UsageStatusStarted, start.Status)
			require.NotEmpty(t, start.CounterID)
			require.Equal(t, start.CounterID, finish.CounterID)
			require.Equal(t, start.CounterID+"/finish", finish.ID)
			require.Equal(t, tc.wantStatus, finish.Status)

			if !tc.rejectFinish {
				require.Zero(t, logs.Len())
				return
			}
			var event map[string]string
			require.NoError(t, json.Unmarshal(logs.Bytes(), &event), "expected exactly one log event")
			delete(event, slog.TimeKey)
			require.Equal(t, map[string]string{
				slog.LevelKey:   slog.LevelError.String(),
				slog.MessageKey: "persist deferred model stream usage finish",
				"counter_id":    finish.CounterID,
				"status":        tc.wantStatus,
			}, event)
		})
	}
}

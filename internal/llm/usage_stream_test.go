package llm

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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
		finishErr    error
		wantStatus   string
		wantTimedOut bool
	}{
		{name: "upstream close/write succeeds", wantStatus: store.UsageStatusFailed},
		{name: "upstream close/write fails", finishErr: errors.New("recorder fixture error"), wantStatus: store.UsageStatusFailed},
		{name: "upstream close/write times out", finishErr: context.DeadlineExceeded, wantStatus: store.UsageStatusFailed, wantTimedOut: true},
		{name: "caller cancellation/write succeeds", cancel: true, wantStatus: store.UsageStatusCancelled},
		{name: "caller cancellation/write fails", cancel: true, finishErr: errors.New("recorder fixture error"), wantStatus: store.UsageStatusCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs []map[string]any
			ctx := logf.IntoContext(t.Context(), funcr.NewJSON(func(obj string) {
				event := map[string]any{}
				if err := json.Unmarshal([]byte(obj), &event); err != nil {
					t.Error(err)
				}
				logs = append(logs, event)
			}, funcr.Options{}))

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			observations := make([]store.UsageObservation, 0, 2)
			ctx = WithUsageRecorder(ctx, func(_ context.Context, observation store.UsageObservation) error {
				observations = append(observations, observation)
				if observation.Status != store.UsageStatusStarted {
					return tc.finishErr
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

			if tc.finishErr == nil {
				require.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			require.Equal(t, map[string]any{
				"logger":     "",
				"msg":        "persist deferred model stream usage finish",
				"error":      nil,
				"counter_id": finish.CounterID,
				"status":     tc.wantStatus,
				"timedOut":   tc.wantTimedOut,
			}, logs[0])
		})
	}
}

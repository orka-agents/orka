package usage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

func TestExecutionEventObservationRefusesMalformedUsageInAnyCase(t *testing.T) {
	attributed := store.UsageAttribution{TaskUID: "task-uid"}
	for _, content := range []string{`{"usage":"not an object"}`, `{"USAGE":"not an object"}`, `{"Usage":7}`} {
		event := store.ExecutionEvent{
			Namespace: "tenant", StreamType: events.ExecutionEventStreamTypeTask, StreamID: "task", TaskName: "task",
			Type: events.ExecutionEventTypeModelUsageUpdated, Content: []byte(content), CreatedAt: time.Now().UTC(),
		}
		_, err := ExecutionEventObservation(event, attributed)
		require.ErrorIs(t, err, store.ErrValidation, content)

		observation, err := ExecutionEventObservation(event, store.UsageAttribution{})
		require.NoError(t, err, content)
		require.Nil(t, observation, content)
	}
}

func TestExecutionEventObservationRequiresProviderAttemptTotals(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
		want  string
	}{
		{"inputTokens", 0, store.UsageSourceProvider},
		{"inputTokens", nil, store.UsageSourceAgent},
		{"outputTokens", nil, store.UsageSourceAgent},
		{"usageReported", false, store.UsageSourceAgent},
		{"usageSource", store.UsageSourceAgent, store.UsageSourceAgent},
		{"usageScope", store.UsageScopeSession, store.UsageSourceAgent},
	} {
		fields := map[string]any{
			"harnessV2":   map[string]any{"taskUID": "task-uid", "promptID": "prompt", "sequence": 1},
			"usageSource": store.UsageSourceProvider, "usageScope": store.UsageScopeAttempt,
			"usageReported": true, "inputTokens": 1, "outputTokens": 0,
		}
		fields[tc.field] = tc.value
		content, err := json.Marshal(fields)
		require.NoError(t, err)
		observed, err := ExecutionEventObservation(store.ExecutionEvent{
			Namespace: "tenant", Type: events.ExecutionEventTypeModelUsageUpdated,
			Content: content, CreatedAt: time.Now().UTC(),
		}, store.UsageAttribution{})
		require.NoError(t, err)
		require.NotNil(t, observed)
		require.Equal(t, tc.want, observed.Observation.Source, "%s = %v", tc.field, tc.value)
	}
}

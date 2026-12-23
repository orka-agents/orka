package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type monitorWakeupEventListerFunc func(context.Context, MonitorEventFilter) ([]MonitorEvent, string, error)

func (list monitorWakeupEventListerFunc) ListMonitorEvents(ctx context.Context, filter MonitorEventFilter) ([]MonitorEvent, string, error) {
	return list(ctx, filter)
}

func TestRepositoryMonitorRunDormantWakeup(t *testing.T) {
	t.Parallel()
	wakeup := time.Date(2026, 1, 1, 12, 0, 0, 123456789, time.UTC)
	for _, test := range []struct {
		name, trigger, phase string
		now, eventWakeup     time.Time
		wantLookup, dormant  bool
	}{
		{name: "matching", trigger: "command", phase: "queued", now: wakeup.Add(-time.Second), eventWakeup: wakeup, wantLookup: true, dormant: true},
		{name: "stale", trigger: "command", phase: "queued", now: wakeup.Add(-time.Second), eventWakeup: wakeup.Add(-time.Minute), wantLookup: true},
		{name: "ordinary retry", trigger: "schedule", phase: "queued", now: wakeup.Add(-time.Second), wantLookup: true},
		{name: "due", trigger: "command", phase: "queued", now: wakeup, eventWakeup: wakeup},
		{name: "settle", trigger: "settle", phase: "queued", now: wakeup.Add(-time.Second), dormant: true},
		{name: "running", trigger: "settle", phase: "running", now: wakeup.Add(-time.Second)},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := MonitorRun{ID: "run", MonitorNamespace: "demo", MonitorName: "monitor", Trigger: test.trigger, Phase: test.phase, StartedAt: wakeup}
			lookedUp := false
			events := monitorWakeupEventListerFunc(func(_ context.Context, filter MonitorEventFilter) ([]MonitorEvent, string, error) {
				lookedUp = true
				require.Equal(t, MonitorEventFilter{Namespace: "demo", MonitorName: "monitor", RunID: "run", EventType: MonitorRepairClaimHandoffEvent, Limit: 1}, filter)
				if test.eventWakeup.IsZero() {
					return nil, "", nil
				}
				metadata := fmt.Sprintf(`{%q:%q}`, MonitorRepairClaimHandoffWakeupField, test.eventWakeup.Format(time.RFC3339Nano))
				return []MonitorEvent{{MetadataJSON: metadata}}, "", nil
			})
			dormant, err := MonitorRunIsDormantWakeup(t.Context(), events, run, test.now)
			require.NoError(t, err)
			require.Equal(t, test.dormant, dormant)
			require.Equal(t, test.wantLookup, lookedUp)
		})
	}
}

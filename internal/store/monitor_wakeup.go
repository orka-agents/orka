package store

import (
	"context"
	"encoding/json"
	"time"
)

const (
	MonitorRepairClaimHandoffEvent       = "repair_claim_handoff_pending"
	MonitorRepairClaimHandoffWakeupField = "wakeupAt"
)

type monitorWakeupEventLister interface {
	ListMonitorEvents(context.Context, MonitorEventFilter) ([]MonitorEvent, string, error)
}

func MonitorRunIsDormantWakeup(ctx context.Context, events monitorWakeupEventLister, run MonitorRun, now time.Time) (bool, error) {
	if !run.StartedAt.After(now) {
		return false, nil
	}
	return MonitorRunIsWakeup(ctx, events, run)
}

func MonitorRunIsWakeup(ctx context.Context, events monitorWakeupEventLister, run MonitorRun) (bool, error) {
	if run.Phase != "queued" {
		return false, nil
	}
	if run.Trigger == "settle" {
		return true, nil
	}
	latest, _, err := events.ListMonitorEvents(ctx, MonitorEventFilter{
		Namespace: run.MonitorNamespace, MonitorName: run.MonitorName, RunID: run.ID,
		EventType: MonitorRepairClaimHandoffEvent, Limit: 1,
	})
	if err != nil || len(latest) == 0 {
		return false, err
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal([]byte(latest[0].MetadataJSON), &metadata); err != nil {
		return false, nil
	}
	var wakeup time.Time
	if err := json.Unmarshal(metadata[MonitorRepairClaimHandoffWakeupField], &wakeup); err != nil {
		return false, nil
	}
	return run.StartedAt.Equal(wakeup), nil
}

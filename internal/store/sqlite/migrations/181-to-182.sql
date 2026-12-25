CREATE INDEX idx_monitor_runs_phase ON monitor_runs(monitor_namespace, monitor_name, phase, started_at DESC, id DESC);
CREATE INDEX idx_monitor_events_item ON monitor_events(monitor_namespace, monitor_name, item_kind, item_number, event_type, created_at DESC, id DESC);
CREATE INDEX idx_monitor_events_run ON monitor_events(monitor_namespace, monitor_name, run_id, event_type, created_at DESC, id DESC);

package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

const (
	commandEventMaxPendingPerMonitor = 20
	commandEventMaxPendingPerAuthor  = 5
	commandEventMaxPerAuthorWindow   = 10
	commandEventMaxPerTargetWindow   = 20
	commandEventAdmissionWindow      = time.Hour
)

const (
	commandEventSourceComment   = "github_comment"
	commandEventIntentStop      = "stop"
	commandEventStatusRecording = "recording"
	commandEventStatusAccepted  = "accepted"
)

const commandEventUsageSQL = `SELECT
	 COUNT(*) FILTER (WHERE status IN ('recording', 'accepted')),
	 COUNT(*) FILTER (WHERE status IN ('recording', 'accepted') AND author = ?3 COLLATE NOCASE),
	 COUNT(*) FILTER (WHERE created_at > ?4 AND author = ?3 COLLATE NOCASE),
	 COUNT(*) FILTER (WHERE created_at > ?4 AND kind = ?5 AND number = ?6)
	FROM command_events
	WHERE monitor_namespace = ?1 AND monitor_name = ?2 AND source = ?7 AND intent <> ?8
	 AND status IN ('recording', 'accepted', 'processed', 'completed')`

func commandEventConsumesCapacity(event *store.CommandEvent) bool {
	return event.Source == commandEventSourceComment && event.Intent != commandEventIntentStop &&
		(event.Status == commandEventStatusRecording || event.Status == commandEventStatusAccepted)
}

func (s *Store) insertCommandEventWithinCapacity(ctx context.Context, event *store.CommandEvent) error {
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertCommandEvent(ctx, tx, event); err != nil {
		return err
	}
	if err := requireCommandEventCapacity(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func requireCommandEventCapacity(ctx context.Context, tx taskDataExecutor, inserted *store.CommandEvent) error {
	var monitorPending, authorPending, authorRecent, targetRecent int
	if err := tx.QueryRowContext(ctx, commandEventUsageSQL,
		inserted.MonitorNamespace, inserted.MonitorName, inserted.Author,
		inserted.CreatedAt.Add(-commandEventAdmissionWindow), inserted.Kind, inserted.Number,
		commandEventSourceComment, commandEventIntentStop,
	).Scan(&monitorPending, &authorPending, &authorRecent, &targetRecent); err != nil {
		return fmt.Errorf("count repository monitor commands: %w", err)
	}
	for _, limit := range []struct {
		name      string
		used, max int
	}{
		{"author pending command", authorPending, commandEventMaxPendingPerAuthor},
		{"author hourly command", authorRecent, commandEventMaxPerAuthorWindow},
		{"target hourly command", targetRecent, commandEventMaxPerTargetWindow},
		{"pending command", monitorPending, commandEventMaxPendingPerMonitor},
	} {
		if limit.used > limit.max {
			return fmt.Errorf("%w: repository monitor %s limit reached", store.ErrCapacity, limit.name)
		}
	}
	return nil
}

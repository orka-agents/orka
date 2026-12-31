package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

const (
	monitorHistoryNamespace = "ns"
	monitorHistoryName      = "monitor"
)

func seedMonitorHistory(tb testing.TB, db *sql.DB, runs int) {
	tb.Helper()
	tx, err := db.Begin()
	require.NoError(tb, err)
	defer func() { _ = tx.Rollback() }()
	runStatement, err := tx.Prepare(`INSERT INTO monitor_runs
		(id, monitor_namespace, monitor_name, trigger, target_kind, phase, started_at)
		VALUES (?, ?, ?, 'workflow', 'pull_request', 'succeeded', ?)`)
	require.NoError(tb, err)
	eventStatement, err := tx.Prepare(`INSERT INTO monitor_events
		(id, monitor_namespace, monitor_name, run_id, event_type, summary, created_at)
		VALUES (?, ?, ?, ?, ?, 'Repository monitor run completed', ?)`)
	require.NoError(tb, err)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i := range runs {
		at := start.Add(time.Duration(i) * 30 * time.Second)
		runID := fmt.Sprintf("run-%08d", i)
		_, err := runStatement.Exec(runID, monitorHistoryNamespace, monitorHistoryName, at)
		require.NoError(tb, err)
		for _, eventType := range []string{"run_started", "run_succeeded"} {
			_, err := eventStatement.Exec(runID+eventType, monitorHistoryNamespace, monitorHistoryName, runID, eventType, at)
			require.NoError(tb, err)
		}
	}
	require.NoError(tb, tx.Commit())
}

func monitorHistoryPlan(t *testing.T, db *sql.DB, query *monitorQuery, orderBy string) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query.sql.String()+" ORDER BY "+orderBy+" LIMIT 1 OFFSET 0", query.args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(plan, "\n")
}

func TestMonitorHistoryLookupsUseIndexes(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	for _, test := range []struct {
		name, selectSQL, orderBy, index string
		filter                          func(*monitorQuery)
	}{
		{"events by pull request and type", monitorEventSelectSQL(), "created_at DESC, id DESC", "idx_monitor_events_item", func(q *monitorQuery) {
			monitorFilter(q, "item_kind", "pull_request")
			monitorFilter(q, "item_number", int64(7))
			monitorFilter(q, "event_type", "item_skipped")
		}},
		{"events by run and type", monitorEventSelectSQL(), "created_at DESC, id DESC", "idx_monitor_events_run", func(q *monitorQuery) {
			monitorFilter(q, "run_id", "run-1")
			monitorFilter(q, "event_type", "run_started")
		}},
		{"oldest runs by phase", monitorRunSelectSQL(), "started_at ASC, id ASC", "idx_monitor_runs_phase", func(q *monitorQuery) {
			monitorFilter(q, "phase", "queued")
		}},
		{"newest runs by phase", monitorRunSelectSQL(), "started_at DESC, id DESC", "idx_monitor_runs_phase", func(q *monitorQuery) {
			monitorFilter(q, "phase", "failed")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := newMonitorQuery(test.selectSQL, monitorHistoryNamespace)
			monitorFilter(q, "monitor_name", monitorHistoryName)
			test.filter(q)
			plan := monitorHistoryPlan(t, s.db, q, test.orderBy)
			require.Contains(t, plan, "USING INDEX "+test.index)
			require.NotContains(t, plan, "TEMP B-TREE")
		})
	}
}

func TestMonitorHistoryIndexUpgradeFromVersion14(t *testing.T) {
	t.Parallel()
	path, db := schemaVersion12StoreDB(t)
	_, err := db.Exec(migration179To180 + migration180To181 + "; PRAGMA user_version = 14")
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.Equal(t, schema181, schemaFingerprint(schema))
	seedMonitorHistory(t, db, 20)
	before := applicationRows(t, db)
	require.NoError(t, db.Close())

	for range 2 {
		s, err := OpenLockedStore(path)
		require.NoError(t, err)
		state := readVersion1StoreState(t, s.db, path)
		require.Equal(t, SchemaVersion, state.version)
		require.Equal(t, schema182, state.fingerprint)
		require.Equal(t, before, applicationRows(t, s.db))
		runs, _, err := s.ListMonitorRuns(t.Context(), store.MonitorRunFilter{
			Namespace: monitorHistoryNamespace, MonitorName: monitorHistoryName, Phase: "succeeded", OldestFirst: true, Limit: 2,
		})
		require.NoError(t, err)
		require.Len(t, runs, 2)
		require.Equal(t, "run-00000000", runs[0].ID)
		require.Equal(t, "run-00000001", runs[1].ID)
		checkSQLiteIntegrity(t, s.db)
		require.NoError(t, s.close())
	}
	require.Len(t, migrationBackups(t, path), 1)
}

func BenchmarkMonitorHistoryLookups(b *testing.B) {
	path := b.TempDir() + "/monitor-history.db"
	db, err := NewDB(path)
	require.NoError(b, err)
	b.Cleanup(func() { _ = db.Close() })
	s := NewStore(db, path)
	seedMonitorHistory(b, db, 2880)
	ctx := context.Background()
	for name, lookup := range map[string]func() error{
		"events-by-item": func() error {
			_, _, err := s.ListMonitorEvents(ctx, store.MonitorEventFilter{
				Namespace: monitorHistoryNamespace, MonitorName: monitorHistoryName,
				ItemKind: "pull_request", ItemNumber: 7, EventType: "item_skipped", Limit: 1,
			})
			return err
		},
		"runs-by-phase": func() error {
			_, _, err := s.ListMonitorRuns(ctx, store.MonitorRunFilter{
				Namespace: monitorHistoryNamespace, MonitorName: monitorHistoryName, Phase: "queued", OldestFirst: true, Limit: 200,
			})
			return err
		},
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if err := lookup(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

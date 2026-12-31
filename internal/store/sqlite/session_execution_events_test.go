package sqlite

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

type sessionEventRow struct {
	seq int64
	id  string
	typ string
}

func insertSessionEventRow(t testing.TB, s *Store, session string, position int, sessionSeq int64, typ string) sessionEventRow {
	t.Helper()
	id := fmt.Sprintf("%s-%d", session, position)
	result, err := s.db.Exec(`INSERT INTO execution_events
		(id, namespace, stream_type, stream_id, seq, session_seq, type, session_name, content_json)
		VALUES (?, 'default', 'task', ?, ?, ?, ?, ?, '{"text":"output"}')`,
		id, session, position, sessionSeq, typ, session)
	require.NoError(t, err)
	if sessionSeq == 0 {
		sessionSeq, err = result.LastInsertId()
		require.NoError(t, err)
	}
	return sessionEventRow{seq: sessionSeq, id: id, typ: typ}
}

func TestListSessionExecutionEventsMatchesFullScan(t *testing.T) {
	t.Parallel()
	s := setupDiskStore(t)
	random := rand.New(rand.NewSource(3))
	types := []string{
		events.ExecutionEventTypeToolCallStarted, events.ExecutionEventTypeToolCallCompleted, events.ExecutionEventTypeTaskFailed,
	}
	for dataset := range 30 {
		session := fmt.Sprintf("session-%d", dataset)
		unnumbered := random.Intn(12) * (dataset % 3)
		var model []sessionEventRow
		for position := range unnumbered + random.Intn(40) {
			sessionSeq := int64(0)
			if position >= unnumbered {
				sessionSeq = int64(dataset*1000 + position + 5000)
			}
			model = append(model, insertSessionEventRow(t, s, session, position+1, sessionSeq, types[random.Intn(len(types))]))
		}
		for range 20 {
			filter := store.SessionExecutionEventFilter{Namespace: "default", SessionName: session, Limit: 1 + random.Intn(20)}
			if len(model) > 0 && random.Intn(3) > 0 {
				filter.AfterSeq = model[random.Intn(len(model))].seq - int64(random.Intn(2))
			}
			if random.Intn(2) == 0 {
				filter.EventTypes = types[:1+random.Intn(2)]
			}
			want, wantLatest := []string{}, int64(0)
			for _, row := range model {
				wantLatest = max(wantLatest, row.seq)
				if row.seq > filter.AfterSeq && len(want) < filter.Limit &&
					(len(filter.EventTypes) == 0 || slices.Contains(filter.EventTypes, row.typ)) {
					want = append(want, fmt.Sprintf("%d/%s", row.seq, row.id))
				}
			}
			listed, latest, err := s.ListSessionExecutionEvents(t.Context(), filter)
			require.NoError(t, err)
			got := []string{}
			for _, event := range listed {
				got = append(got, fmt.Sprintf("%d/%s", event.SessionSeq, event.ID))
			}
			require.Equal(t, want, got, "%+v", filter)
			require.Equal(t, wantLatest, latest)
		}
	}
}

func TestSessionExecutionEventQueriesSeekPastTheCursor(t *testing.T) {
	t.Parallel()
	s := setupDiskStore(t)
	filter := store.SessionExecutionEventFilter{Namespace: "default", SessionName: "session", AfterSeq: 10, Limit: 5}
	listQuery, listArgs := sessionExecutionEventsQuery(filter)
	filter.EventTypes = []string{events.ExecutionEventTypeToolCallStarted}
	typedQuery, typedArgs := sessionExecutionEventsQuery(filter)
	for _, test := range []struct {
		name, query string
		args        []any
		seeks       []string
	}{
		{"list", listQuery, listArgs, []string{"session_seq>?", "session_seq=? AND rowid>?"}},
		{"typed list", typedQuery, typedArgs, []string{"session_seq>?", "session_seq=? AND rowid>?"}},
		{"latest", latestSessionExecutionEventSeqSQL, []any{"default", "session"}, []string{"session_seq>?", "session_seq=?"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+test.query, test.args...)
			require.NoError(t, err)
			defer rows.Close() //nolint:errcheck
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
			}
			require.NoError(t, rows.Err())
			joined := strings.Join(plan, "\n")
			for _, seek := range test.seeks {
				require.Contains(t, joined, "(namespace=? AND session_name=? AND "+seek+")")
			}
			require.NotContains(t, joined, "(namespace=? AND session_name=?)")
			require.NotContains(t, joined, "SCAN execution_events")
		})
	}
}

func BenchmarkListSessionExecutionEventsTail(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("events=%d", count), func(b *testing.B) {
			db, err := NewDB(b.TempDir() + "/events.db")
			require.NoError(b, err)
			s := NewStore(db, "")
			b.Cleanup(func() { _ = s.Close() })
			_, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
				INSERT INTO execution_events(id, namespace, stream_type, stream_id, seq, session_seq, type, session_name, content_json)
				SELECT 'event-' || i, 'default', 'task', 'task', i, i, 'ToolCallCompleted', 'session', json_object('text', hex(zeroblob(250))) FROM n`, count)
			require.NoError(b, err)
			filter := store.SessionExecutionEventFilter{Namespace: "default", SessionName: "session", AfterSeq: int64(count)}
			for b.Loop() {
				_, latest, err := s.ListSessionExecutionEvents(context.Background(), filter)
				require.NoError(b, err)
				require.Equal(b, int64(count), latest)
			}
		})
	}
}

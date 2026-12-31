package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func searchTranscriptByRowNumber(ctx context.Context, s *Store, filter store.TranscriptSearchFilter) ([]store.TranscriptSearchResult, error) {
	if strings.TrimSpace(filter.Namespace) == "" {
		return nil, store.ValidationErrorf("namespace is required")
	}

	var query strings.Builder
	var args []any
	if len(filter.HistoryBounds) > 0 {
		encodedBounds, err := json.Marshal(filter.HistoryBounds)
		if err != nil {
			return nil, fmt.Errorf("encode transcript history bounds: %w", err)
		}
		query.WriteString(`WITH history_bounds AS (
			SELECT key AS bound_id,
				json_extract(value, '$.sessionName') AS session_name,
				json_extract(value, '$.maxMessages') AS max_messages,
				json_extract(value, '$.throughMessageId') AS through_message_id
			FROM json_each(?)
		), bounded_history AS (
			SELECT bound.bound_id, history.id,
				ROW_NUMBER() OVER (
					PARTITION BY bound.bound_id ORDER BY history.sort_order DESC, history.id DESC
				) AS history_position
			FROM history_bounds AS bound
			JOIN session_messages AS history
				ON history.namespace = ? AND history.session_name = bound.session_name
			WHERE bound.through_message_id = '' OR history.sort_order <= (
				SELECT cutoff.sort_order FROM session_messages AS cutoff
				WHERE cutoff.namespace = history.namespace AND cutoff.session_name = history.session_name
					AND cutoff.message_id = bound.through_message_id
			)
		) `)
		args = append(args, string(encodedBounds), filter.Namespace)
	}
	query.WriteString(`SELECT message.id, message.message_id, message.session_name, message.role,
		COALESCE(message.name, ''), message.content, message.created_at
		FROM session_messages AS message
		JOIN sessions AS session ON session.namespace = message.namespace AND session.name = message.session_name
		WHERE message.namespace = ? AND session.session_type <> ? AND message.content <> ''`)
	args = append(args, filter.Namespace, store.SessionTypeGateway)
	if len(filter.HistoryBounds) > 0 {
		query.WriteString(` AND NOT EXISTS (
			SELECT 1 FROM history_bounds AS bound
			WHERE bound.session_name = message.session_name AND NOT EXISTS (
				SELECT 1 FROM bounded_history AS permitted
				WHERE permitted.bound_id = bound.bound_id AND permitted.id = message.id
					AND (bound.max_messages <= 0 OR permitted.history_position <= bound.max_messages)
			)
		)`)
	}

	searchTerm := strings.TrimSpace(filter.Query)
	searchTerms := transcriptSearchTerms(searchTerm)
	for _, term := range searchTerms {
		query.WriteString(` AND ` + containsSQL("message.content"))
		args = append(args, foldASCII(term))
	}
	if filter.SessionName != "" {
		query.WriteString(` AND message.session_name = ?`)
		args = append(args, filter.SessionName)
	}
	sessionNames := compactStrings(filter.SessionNames)
	if len(sessionNames) > 0 {
		encodedSessionNames, err := json.Marshal(sessionNames)
		if err != nil {
			return nil, fmt.Errorf("encode transcript session filter: %w", err)
		}
		query.WriteString(` AND message.session_name IN (SELECT value FROM json_each(?))`)
		args = append(args, string(encodedSessionNames))
	}
	if filter.ExcludeSessionName != "" {
		query.WriteString(` AND message.session_name <> ?`)
		args = append(args, filter.ExcludeSessionName)
	}
	roles := compactStrings(filter.Roles)
	if len(roles) > 0 {
		placeholders := make([]string, 0, len(roles))
		for _, role := range roles {
			placeholders = append(placeholders, "?")
			args = append(args, role)
		}
		query.WriteString(` AND message.role IN (` + strings.Join(placeholders, ",") + `)`)
	}

	query.WriteString(` ORDER BY message.created_at DESC, message.id DESC LIMIT ?`)
	args = append(args, boundedLimit(filter.Limit, defaultTranscriptLimit, maxTranscriptLimit))

	rows, err := s.taskDataExecutor(ctx).QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	snippetLen := boundedLimit(filter.MaxSnippetLength, defaultTranscriptSnippetLen, maxTranscriptSnippetLen)
	snippetTerm := searchTerm
	if len(searchTerms) > 0 {
		snippetTerm = searchTerms[0]
	}
	var results []store.TranscriptSearchResult
	for rows.Next() {
		var result store.TranscriptSearchResult
		var content string
		if err := rows.Scan(&result.MessageID, &result.StableMessageID, &result.SessionName, &result.Role, &result.Name, &content, &result.CreatedAt); err != nil {
			return nil, err
		}
		result.Snippet = buildSnippet(content, snippetTerm, snippetLen)
		results = append(results, result)
	}
	return results, rows.Err()
}

func seedTranscriptMessage(tb testing.TB, q taskDataExecutor, session, id string, order int, role, content string, created time.Time) {
	tb.Helper()
	_, err := q.ExecContext(tb.Context(), `INSERT INTO session_messages
		(namespace, session_name, message_id, sort_order, role, content, created_at) VALUES ('default', ?, ?, ?, ?, ?, ?)`,
		session, id, order, role, content, created)
	require.NoError(tb, err)
}

func TestSearchTranscriptWindowsMatchRowNumberSearch(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewSource(1))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	matched := 0
	for range 40 {
		s := setupTestStore(t)
		sessions := []string{"s0", "s1", "s2", "S3", "gateway", "absent"}
		for _, name := range sessions[:5] {
			sessionType := "task"
			if name == "gateway" {
				sessionType = store.SessionTypeGateway
			}
			require.NoError(t, s.CreateSession(t.Context(), &store.SessionRecord{Namespace: "default", Name: name, SessionType: sessionType}))
			for i, order := range random.Perm(random.Intn(12)) {
				if random.Intn(8) == 0 {
					order = -1
				}
				seedTranscriptMessage(t, s.db, name, fmt.Sprintf("%s-%d", name, i), order+1, []string{"user", "assistant"}[random.Intn(2)],
					[]string{"needle one", "NEEDLE two", "other", ""}[random.Intn(4)], base.Add(time.Duration(random.Intn(6))*time.Second))
			}
		}
		for range 60 {
			filter := store.TranscriptSearchFilter{Namespace: "default", Query: "needle", Limit: 1 + random.Intn(12)}
			switch random.Intn(3) {
			case 0:
				filter.SessionName = sessions[random.Intn(len(sessions))]
			case 1:
				for _, i := range random.Perm(len(sessions))[:1+random.Intn(len(sessions))] {
					filter.SessionNames = append(filter.SessionNames, sessions[i])
				}
			}
			if random.Intn(4) == 0 {
				filter.ExcludeSessionName = "s1"
			}
			if random.Intn(4) == 0 {
				filter.Roles = []string{"assistant"}
			}
			for range 1 + random.Intn(5) {
				bound := store.TranscriptSearchHistoryBound{SessionName: sessions[random.Intn(len(sessions))], MaxMessages: random.Intn(7)}
				if random.Intn(3) == 0 {
					bound.ThroughMessageID = fmt.Sprintf("%s-%d", sessions[random.Intn(3)], random.Intn(10))
				}
				filter.HistoryBounds = append(filter.HistoryBounds, bound)
			}
			want, err := searchTranscriptByRowNumber(t.Context(), s, filter)
			require.NoError(t, err)
			got, err := s.SearchTranscript(t.Context(), filter)
			require.NoError(t, err)
			require.Equal(t, want, got, "%+v", filter)
			matched += len(want)
		}
	}
	require.Greater(t, matched, 1000)
}

type planRecorder struct {
	taskDataExecutor
	tb   testing.TB
	plan []string
}

func (r *planRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := r.taskDataExecutor.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(r.tb, err)
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(r.tb, rows.Scan(&id, &parent, &unused, &detail))
		r.plan = append(r.plan, detail)
	}
	require.NoError(r.tb, rows.Close())
	return r.taskDataExecutor.QueryContext(ctx, query, args...)
}

func TestSearchTranscriptSeeksToHistoryWindow(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	filter := seedTranscriptSearch(t, s, 2, 100)
	recorder := &planRecorder{taskDataExecutor: s.db, tb: t}
	results, err := searchTranscript(t.Context(), recorder, filter)
	require.NoError(t, err)
	require.Len(t, results, 10)
	require.Contains(t, strings.Join(recorder.plan, "\n"),
		"SEARCH message USING INDEX idx_session_messages_sort_order (namespace=? AND session_name=? AND sort_order>? AND sort_order<?)")
}

func seedTranscriptSearch(tb testing.TB, s *Store, sessions, messages int) store.TranscriptSearchFilter {
	tb.Helper()
	filter := store.TranscriptSearchFilter{Namespace: "default", Query: "needle", Limit: 10}
	tx, err := s.db.Begin()
	require.NoError(tb, err)
	defer func() { _ = tx.Rollback() }()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	content := "needle " + strings.Repeat("A sentence about the change under review. ", 10)
	for i := range sessions {
		name := fmt.Sprintf("session-%03d", i)
		_, err := tx.Exec(`INSERT INTO sessions(namespace, name) VALUES ('default', ?)`, name)
		require.NoError(tb, err)
		for order := 1; order <= messages; order++ {
			seedTranscriptMessage(tb, tx, name, fmt.Sprintf("%s-%d", name, order), order, "user", content, base.Add(time.Duration(order)*time.Second))
		}
		filter.SessionNames = append(filter.SessionNames, name)
		filter.HistoryBounds = append(filter.HistoryBounds, store.TranscriptSearchHistoryBound{SessionName: name, MaxMessages: 50})
	}
	require.NoError(tb, tx.Commit())
	return filter
}

func BenchmarkSearchTranscriptHistoryBounds(b *testing.B) {
	for _, size := range []struct{ sessions, messages int }{{1, 10}, {1, 100}, {1, 1000}, {1, 10000}, {10, 100}, {10, 1000}} {
		path := filepath.Join(b.TempDir(), "transcript.db")
		db, err := NewDB(path)
		require.NoError(b, err)
		s := NewStore(db, path)
		filter := seedTranscriptSearch(b, s, size.sessions, size.messages)
		for _, search := range []struct {
			name string
			run  func(context.Context, store.TranscriptSearchFilter) ([]store.TranscriptSearchResult, error)
		}{
			{"rownumber", func(ctx context.Context, f store.TranscriptSearchFilter) ([]store.TranscriptSearchResult, error) {
				return searchTranscriptByRowNumber(ctx, s, f)
			}},
			{"window", s.SearchTranscript},
		} {
			b.Run(fmt.Sprintf("sessions=%d/messages=%d/%s", size.sessions, size.messages, search.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					results, err := search.run(b.Context(), filter)
					if err != nil || len(results) != 10 {
						b.Fatalf("search returned %d results: %v", len(results), err)
					}
				}
			})
		}
		require.NoError(b, s.Close())
	}
}

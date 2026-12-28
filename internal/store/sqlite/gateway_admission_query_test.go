package sqlite

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func TestRetainedGatewayMessageLookupUsesMessageIDIndex(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+retainedGatewayMessageSQL, "default", "gateway:gev-one:user")
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(details, "\n"),
		"idx_session_messages_namespace_message_id (namespace=? AND message_id=?)")
}

func BenchmarkAdmitGatewayEventByNamespaceMessages(b *testing.B) {
	for _, messages := range []int{100, 6_000, 60_000} {
		b.Run(strconv.Itoa(messages), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "gateway.db")
			db, err := NewDB(path)
			require.NoError(b, err)
			b.Cleanup(func() { _ = db.Close() })
			s := NewStore(db, path)
			seedGatewayAdmissionMessages(b, s, messages)
			now := time.Now().UTC().Truncate(time.Second)
			b.ReportAllocs()
			admitted := 0
			for b.Loop() {
				event := testGatewayEvent(now, strconv.Itoa(admitted))
				event.SessionName = fmt.Sprintf("incoming-%d", admitted)
				_, created, err := s.AdmitGatewayEvent(b.Context(), store.GatewayEventAdmission{
					Event: event, AppendUserMessage: true, PendingLimit: 100,
				})
				if err != nil || !created {
					b.Fatalf("AdmitGatewayEvent() created = %v, error = %v", created, err)
				}
				admitted++
			}
		})
	}
}

func seedGatewayAdmissionMessages(b *testing.B, s *Store, messages int) {
	b.Helper()
	const perSession = 100
	tx, err := s.db.BeginTx(b.Context(), nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	content := strings.Repeat("stored message ", 40)
	for i := range messages {
		name := fmt.Sprintf("stored-%d", i/perSession)
		if i%perSession == 0 {
			_, err = tx.ExecContext(b.Context(), `INSERT INTO sessions
				(namespace, name, session_type, message_count, created_at, updated_at)
				VALUES ('default', ?, 'gateway', ?, ?, ?)`, name, perSession, now, now)
			require.NoError(b, err)
		}
		_, err = tx.ExecContext(b.Context(), `INSERT INTO session_messages
			(namespace, session_name, message_id, sort_order, role, content, created_at)
			VALUES ('default', ?, ?, ?, 'user', ?, ?)`,
			name, fmt.Sprintf("gateway:stored-%d:user", i), (i%perSession+1)*2, content, now)
		require.NoError(b, err)
	}
	require.NoError(b, tx.Commit())
}

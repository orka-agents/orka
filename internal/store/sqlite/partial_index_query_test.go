package sqlite

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func queryPlan(t *testing.T, s *Store, query string) string {
	t.Helper()
	args := make([]any, strings.Count(query, "?"))
	for i := range args {
		args[i] = "scope"
	}
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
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
	return strings.Join(details, "\n")
}

func TestPointLookupsUseTheirPartialIndexes(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	const byMessageID = "idx_session_messages_message_id (namespace=? AND session_name=? AND message_id=?)"
	for name, tt := range map[string]struct{ query, index string }{
		"transcript boundary":     {sessionMessageOrderSQL, byMessageID},
		"replayed message":        {storedSessionMessageSQL, byMessageID},
		"delivered message":       {sessionMessageMetadataSQL, byMessageID},
		"delivered metadata":      {updateSessionMessageMetadataSQL, byMessageID},
		"suppressed message":      {suppressedSessionMessageSQL, byMessageID},
		"next message order":      {lastSessionMessageOrderSQL, "idx_session_messages_sort_order (namespace=? AND session_name=? AND sort_order>?)"},
		"completed session by ID": {sessionCleanupCompletionsByUIDSQL, "idx_session_cleanup_completions_uid (session_uid=?)"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, queryPlan(t, s, tt.query), tt.index)
		})
	}
}

func TestGatewayDeliveryClaimReadsOnlyUnsettledPredecessors(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	plan := queryPlan(t, s, claimableGatewayDeliverySQL)
	require.Contains(t, plan, "SEARCH earlier USING INDEX idx_gateway_deliveries_send (state=?)")
}

func TestUsageReportFindsTasksThroughTheirWork(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	plan := queryPlan(t, s, usageCohortQuery)
	require.Contains(t, plan, "idx_usage_tasks_work (namespace=? AND <expr>=?)")
	require.Contains(t, plan, "idx_usage_tasks_pr (namespace=? AND <expr>=? AND <expr>=?)")
}

func TestUsageReportListsLinkedPullRequestsOnce(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	require.NotContains(t, queryPlan(t, s, usageCohortQuery), "CORRELATED LIST SUBQUERY")
}

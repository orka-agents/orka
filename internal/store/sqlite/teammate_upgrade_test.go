package sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func addTeammateTables(t *testing.T, rows map[string][]string) {
	t.Helper()
	for _, name := range []string{"teammate_generations", "teammate_claims", "teammate_conversations", "teammate_epochs", "teammate_entries", "teammate_messages", "teammate_stages", "teammate_receipts"} {
		require.NotContains(t, rows, name)
		rows[name] = nil
	}
}

func TestTeammateLayout(t *testing.T) {
	s := setupTestStore(t)
	schema, err := readSchema(s.db)
	require.NoError(t, err)
	require.Equal(t, schema182, schemaFingerprint(schema))
}

func TestTeammateUpgradeFromVersion10(t *testing.T) {
	path, db := schemaVersion9StoreDB(t, datasetOriginNew, true, "installation", true)
	_, err := db.Exec(migration176To177 + "; PRAGMA user_version = 10")
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.Equal(t, schema177, schemaFingerprint(schema))
	before := applicationRows(t, db)
	addTeammateTables(t, before)
	binding, err := readDatasetBinding(t.Context(), db)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	for range 2 {
		s, err := OpenLockedStore(path)
		require.NoError(t, err)
		state := readVersion1StoreState(t, s.db, path)
		require.Equal(t, SchemaVersion, state.version)
		require.Equal(t, schema182, state.fingerprint)
		current, err := readDatasetBinding(t.Context(), s.db)
		require.NoError(t, err)
		require.Equal(t, binding, current)
		require.Equal(t, before, applicationRows(t, s.db))
		require.NoError(t, s.close())
	}
	require.Len(t, migrationBackups(t, path), 1)
}

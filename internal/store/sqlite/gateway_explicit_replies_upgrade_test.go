package sqlite

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func schemaVersion11StoreDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path, db := schemaVersion9StoreDB(t, datasetOriginNew, true, "installation", true)
	_, err := db.Exec(migration176To177 + migration177To178 + "; PRAGMA user_version = 11")
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.Equal(t, "c8e0849352a409bf1da31182bd41896c213073928103d1425b7492168bea0394", schemaFingerprint(schema))
	_, err = db.Exec(`INSERT INTO gateway_events (
		id, namespace, gateway_uid, gateway_name, external_event_id, protocol_version, event_type, state,
		account_id, context_id, sender_id, next_attempt_at, received_at, expires_at, created_at, updated_at
	) VALUES ('gev-old', 'ns', 'gateway-uid', 'chat', 'external-old', 'orka.gateway.v1', 'text', 'TaskCreated',
		'acct', 'context', 'sender', '2026-01-01 00:00:00+00:00', '2026-01-01 00:00:00+00:00',
		'2026-01-02 00:00:00+00:00', '2026-01-01 00:00:00+00:00', '2026-01-01 00:00:00+00:00')`)
	require.NoError(t, err)
	return path, db
}

func TestGatewayExplicitRepliesUpgradeFromVersion11(t *testing.T) {
	t.Parallel()
	path, db := schemaVersion11StoreDB(t)
	identity, err := readDataset(db)
	require.NoError(t, err)
	binding, err := readDatasetBinding(t.Context(), db)
	require.NoError(t, err)
	before := applicationRows(t, db)
	delete(before, "gateway_events")
	require.NoError(t, db.Close())

	for range 2 {
		s, err := OpenLockedStore(path)
		require.NoError(t, err)
		state := readVersion1StoreState(t, s.db, path)
		require.Equal(t, SchemaVersion, state.version)
		require.Equal(t, schema182, state.fingerprint)
		upgraded, err := readDataset(s.db)
		require.NoError(t, err)
		require.Equal(t, identity, upgraded)
		current, err := readDatasetBinding(t.Context(), s.db)
		require.NoError(t, err)
		require.Equal(t, binding, current)
		after := applicationRows(t, s.db)
		require.Len(t, after["gateway_events"], 1)
		delete(after, "gateway_events")
		require.Equal(t, before, after)
		event, err := s.GetGatewayEvent(t.Context(), "ns", "gev-old")
		require.NoError(t, err)
		require.Equal(t, store.GatewayEventTaskCreated, event.State)
		require.False(t, event.ExplicitRepliesOnly, "an event admitted before the upgrade keeps delivering its result")
		require.Empty(t, event.RoomLinkDigest)
		checkSQLiteIntegrity(t, s.db)
		require.NoError(t, s.close())
	}
	require.Len(t, migrationBackups(t, path), 1)
}

func TestGatewayExplicitRepliesUpgradeFailureRollsBack(t *testing.T) {
	t.Parallel()
	_, db := schemaVersion11StoreDB(t)
	beforeSchema := storedSchemaSQL(t, db)
	beforeRows := applicationRows(t, db)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	steps := versionUpgrades()
	first := slices.IndexFunc(steps, func(step versionUpgrade) bool { return step.from == 11 })
	require.GreaterOrEqual(t, first, 0)
	steps[first].sql += `; SELECT no_such_function()`
	require.ErrorContains(t, runVersionUpgrades(t.Context(), conn, 11, schema178, steps[first:]), "no_such_function")
	require.NoError(t, conn.Close())
	version, err := readSchemaVersion(db)
	require.NoError(t, err)
	require.Equal(t, 11, version)
	require.Equal(t, beforeSchema, storedSchemaSQL(t, db))
	require.Equal(t, beforeRows, applicationRows(t, db))
}

func TestGatewayExplicitRepliesMigrationMatchesFreshLayout(t *testing.T) {
	t.Parallel()
	_, db := schemaVersion11StoreDB(t)
	_, err := db.Exec(migration178To179 + migration179To180 + migration180To181 + migration181To182)
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.NoError(t, validateSchema(schema, currentSchemaStatements()))
	_, err = db.Exec(`UPDATE gateway_events SET explicit_replies_only = 2`)
	require.Error(t, err)
}

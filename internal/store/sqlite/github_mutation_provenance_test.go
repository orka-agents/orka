package sqlite

import (
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

const testMutationProvenance = `{"version":1,"source":"test"}`

func provenancedMutation(id, provenance string) *store.GitHubMutationRecord {
	return &store.GitHubMutationRecord{
		ID: id, MonitorNamespace: "ns", MonitorName: "monitor", Operation: "comment", Status: "pending",
		CreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), ProvenanceJSON: provenance,
	}
}

func TestGitHubMutationProvenanceIsSetOnlyAtCreation(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	for id, provenance := range map[string]string{"pinned": testMutationProvenance, "plain": ""} {
		require.NoError(t, s.CreateGitHubMutationRecord(ctx, provenancedMutation(id, provenance)))
		for status, attempted := range map[string]string{
			"omitted": "", "changed": `{"version":2}`, "kept": provenance,
		} {
			update := provenancedMutation(id, attempted)
			update.Status = status
			require.NoError(t, s.UpdateGitHubMutationRecord(ctx, update))
			require.Equal(t, provenance, update.ProvenanceJSON, "the caller's record carries the stored provenance")
			got, err := s.GetGitHubMutationRecord(ctx, "ns", id)
			require.NoError(t, err)
			require.Equal(t, status, got.Status)
			require.Equal(t, provenance, got.ProvenanceJSON)
		}
		require.ErrorIs(t, s.CreateGitHubMutationRecord(ctx, provenancedMutation(id, "replacement")), store.ErrConflict)
	}
	listed, _, err := s.ListGitHubMutationRecords(ctx, store.GitHubMutationRecordFilter{Namespace: "ns"})
	require.NoError(t, err)
	stored := map[string]string{}
	for _, record := range listed {
		stored[record.ID] = record.ProvenanceJSON
	}
	require.Equal(t, map[string]string{"pinned": testMutationProvenance, "plain": ""}, stored)

	missing := provenancedMutation("missing", testMutationProvenance)
	require.ErrorIs(t, s.UpdateGitHubMutationRecord(ctx, missing), store.ErrNotFound)
}

func TestGitHubMutationProvenanceReplaysFromReceipts(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	dataset := advanceTestEpoch(t, s, testWriteFence)
	create := provenancedMutation("mutation", testMutationProvenance)
	createCtx, _ := testEnvelope(t, t.Context(), dataset, "CreateGitHubMutationRecord", time.Now().UTC(), create)
	update := provenancedMutation("mutation", "")
	update.Status = testPhaseSucceeded
	updateCtx, _ := testEnvelope(t, t.Context(), dataset, "UpdateGitHubMutationRecord", time.Now().UTC(), update)
	for range 2 {
		created := *create
		require.NoError(t, s.CreateGitHubMutationRecord(createCtx, &created))
		require.Equal(t, testMutationProvenance, created.ProvenanceJSON)
	}
	for range 2 {
		updated := *update
		require.NoError(t, s.UpdateGitHubMutationRecord(updateCtx, &updated))
		require.Equal(t, testMutationProvenance, updated.ProvenanceJSON)
	}
}

func TestGitHubMutationReceiptRecordedBeforeProvenanceStillReplays(t *testing.T) {
	t.Parallel()
	encoded, err := marshalReceiptValue(resultPair[noResult, store.GitHubMutationRecord]{
		Second: *provenancedMutation("mutation", testMutationProvenance),
	})
	require.NoError(t, err)
	var pair map[string]map[string]any
	require.NoError(t, json.Unmarshal(encoded, &pair))
	require.Contains(t, pair["Second"], "ProvenanceJSON")
	delete(pair["Second"], "ProvenanceJSON")
	earlier, err := json.Marshal(pair)
	require.NoError(t, err)

	var decoded resultPair[noResult, store.GitHubMutationRecord]
	require.NoError(t, unmarshalReceiptValue(earlier, &decoded))
	require.Equal(t, *provenancedMutation("mutation", ""), decoded.Second)

	delete(pair["Second"], "Operation")
	damaged, err := json.Marshal(pair)
	require.NoError(t, err)
	require.Error(t, unmarshalReceiptValue(damaged, &decoded), "a receipt missing any other field is refused")
}

func schemaVersion12StoreDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path, db := schemaVersion11StoreDB(t)
	_, err := db.Exec(migration178To179 + "; PRAGMA user_version = 12")
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.Equal(t, "04760a4bc5330bec13363a6f5b9f05019cc67982d2ece25fe844c01d0305e42c", schemaFingerprint(schema))
	_, err = db.Exec(`INSERT INTO github_mutation_records (
		id, monitor_namespace, monitor_name, operation, request_digest, status, created_at
	) VALUES ('mutation-old', 'ns', 'monitor', 'comment', 'sha256:old', 'pending', '2026-01-01 00:00:00+00:00')`)
	require.NoError(t, err)
	return path, db
}

func TestGitHubMutationProvenanceUpgradeFromVersion12(t *testing.T) {
	t.Parallel()
	path, db := schemaVersion12StoreDB(t)
	identity, err := readDataset(db)
	require.NoError(t, err)
	binding, err := readDatasetBinding(t.Context(), db)
	require.NoError(t, err)
	before := applicationRows(t, db)
	delete(before, "github_mutation_records")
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
		require.Len(t, after["github_mutation_records"], 1)
		delete(after, "github_mutation_records")
		require.Equal(t, before, after)
		record, err := s.GetGitHubMutationRecord(t.Context(), "ns", "mutation-old")
		require.NoError(t, err)
		require.Equal(t, "sha256:old", record.RequestDigest)
		require.Empty(t, record.ProvenanceJSON, "a record created before the upgrade has no provenance")
		record.ProvenanceJSON = testMutationProvenance
		require.NoError(t, s.UpdateGitHubMutationRecord(t.Context(), record))
		require.Empty(t, record.ProvenanceJSON, "an update cannot add provenance to an earlier record")
		checkSQLiteIntegrity(t, s.db)
		require.NoError(t, s.close())
	}
	require.Len(t, migrationBackups(t, path), 1)
}

func TestGitHubMutationProvenanceUpgradeFailureRollsBack(t *testing.T) {
	t.Parallel()
	_, db := schemaVersion12StoreDB(t)
	beforeSchema := storedSchemaSQL(t, db)
	beforeRows := applicationRows(t, db)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	steps := versionUpgrades()
	first := slices.IndexFunc(steps, func(step versionUpgrade) bool { return step.from == 12 })
	require.GreaterOrEqual(t, first, 0)
	steps[first].sql += `; SELECT no_such_function()`
	require.ErrorContains(t, runVersionUpgrades(t.Context(), conn, 12, schema179, steps[first:]), "no_such_function")
	require.NoError(t, conn.Close())
	version, err := readSchemaVersion(db)
	require.NoError(t, err)
	require.Equal(t, 12, version)
	require.Equal(t, beforeSchema, storedSchemaSQL(t, db))
	require.Equal(t, beforeRows, applicationRows(t, db))
}

func TestGitHubMutationProvenanceMigrationMatchesFreshLayout(t *testing.T) {
	t.Parallel()
	_, db := schemaVersion12StoreDB(t)
	_, err := db.Exec(migration179To180 + migration180To181 + migration181To182)
	require.NoError(t, err)
	schema, err := readSchema(db)
	require.NoError(t, err)
	require.NoError(t, validateSchema(schema, currentSchemaStatements()))
	require.Equal(t, schema182, schemaFingerprint(schema))
}

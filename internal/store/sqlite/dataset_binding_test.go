package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func embeddedBindRequest(dataset string) storagev1.BindDatasetRequest {
	return storagev1.BindDatasetRequest{
		DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 1,
		KeyFingerprint: "hmac-sha256:key", Mode: storagev1.BindEmbedded,
	}
}

func lockedTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := OpenLockedStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func describeDataset(t *testing.T, s *Store) string {
	t.Helper()
	info, err := s.Describe(t.Context())
	require.NoError(t, err)
	return info.DatasetID
}

func TestDatasetBindingEmbeddedNeedsTheProcessLock(t *testing.T) {
	t.Parallel()
	unlocked := setupDiskStore(t)
	_, err := unlocked.BindDataset(t.Context(), embeddedBindRequest(describeDataset(t, unlocked)))
	require.ErrorIs(t, err, store.ErrValidation)
	_, err = unlocked.GetDatasetBinding(t.Context(), describeDataset(t, unlocked))
	require.ErrorIs(t, err, store.ErrNotFound)

	for name, prepare := range map[string]func(t *testing.T) *Store{
		"new": func(t *testing.T) *Store {
			s, _ := lockedTestStore(t)
			return s
		},
		"completed": func(t *testing.T) *Store {
			s, _ := lockedTestStore(t)
			activateTestKey(t, s)
			return s
		},
		"holding records": func(t *testing.T) *Store {
			s, _ := lockedTestStore(t)
			require.NoError(t, s.SaveResult(t.Context(), "ns", "task", []byte("retained")))
			return s
		},
		"adopted": func(t *testing.T) *Store {
			path, db := historicalSchemaDB(t, "abd2c040")
			seedMigrationRecords(t, db, path)
			require.NoError(t, db.Close())
			s, err := OpenLockedStore(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := prepare(t)
			dataset := describeDataset(t, s)
			bound, err := s.BindDataset(t.Context(), embeddedBindRequest(dataset))
			require.NoError(t, err)
			require.Equal(t, "installation-a", bound.InstallationID)
			require.Equal(t, storagev1.DatasetBound, bound.State)
		})
	}
}

func TestDatasetBindingFreshRefusesAnAdoptedDataset(t *testing.T) {
	t.Parallel()
	path, db := historicalSchemaDB(t, "abd2c040")
	require.NoError(t, db.Close())
	s, err := OpenLockedStore(path)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	info, err := s.DatasetInfo()
	require.NoError(t, err)
	require.False(t, info.CanBootstrapSnapshotKey)
	request := embeddedBindRequest(info.ID)
	request.Mode = storagev1.BindFresh
	_, err = s.BindDataset(t.Context(), request)
	var conflict storagev1.BindingConflictError
	require.ErrorAs(t, err, &conflict)
	require.Contains(t, conflict.Reason, "adopted")
	require.Nil(t, conflict.Binding)
}

func TestDatasetBindingIsSynchronizedAndSurvivesReopen(t *testing.T) {
	t.Parallel()
	s, path := lockedTestStore(t)
	dataset := describeDataset(t, s)
	bound, err := s.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.NoError(t, err)

	raw, err := sql.Open("sqlite", "file:"+path+"?immutable=1")
	require.NoError(t, err)
	var installation, state string
	var generation int64
	require.NoError(t, raw.QueryRow(`SELECT installation_id, binding_state, switch_generation FROM store_dataset`).Scan(
		&installation, &state, &generation))
	require.NoError(t, raw.Close())
	require.Equal(t, "installation-a", installation)
	require.Equal(t, "bound", state)
	require.EqualValues(t, 1, generation)

	require.NoError(t, s.Close())
	reopened, err := OpenLockedStore(path)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	stored, err := reopened.GetDatasetBinding(t.Context(), dataset)
	require.NoError(t, err)
	require.Equal(t, bound, stored)
	repeat, err := reopened.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.NoError(t, err)
	require.Equal(t, bound, repeat)
}

func TestDatasetBindingRefusesMirrorSync(t *testing.T) {
	t.Parallel()
	s, _ := lockedTestStore(t)
	dataset := describeDataset(t, s)
	epoch := store.ControllerEpoch{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "holder",
		RequestDigest: store.CanonicalBytesDigest([]byte("holder")), Version: 1,
		AcquiredAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	_, err := s.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.NoError(t, err)
	require.ErrorIs(t, s.SyncControllerEpochMirror(t.Context(), epoch), store.ErrFenced)
	_, err = s.GetControllerEpochMirror(t.Context(), store.DefaultControllerEpochName)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestDatasetBindingRefusesAnEnclosingTransaction(t *testing.T) {
	t.Parallel()
	s, _ := lockedTestStore(t)
	dataset := describeDataset(t, s)
	err := s.withTaskDataTransaction(t.Context(), func(ctx context.Context) error {
		_, err := s.BindDataset(ctx, embeddedBindRequest(dataset))
		require.ErrorIs(t, err, store.ErrValidation)
		_, err = s.DetachDatasetBinding(ctx, storagev1.DetachDatasetRequest{
			DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 2,
		})
		require.ErrorIs(t, err, store.ErrValidation)
		_, err = s.UpdateBindingKeyFingerprint(ctx, storagev1.UpdateBindingKeyRequest{
			DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 1,
			KeyFingerprint: "hmac-sha256:other",
		})
		require.ErrorIs(t, err, store.ErrValidation)
		require.ErrorIs(t, s.CompleteDatasetBootstrap(ctx, dataset), store.ErrValidation)
		return nil
	})
	require.NoError(t, err)
	_, err = s.GetDatasetBinding(t.Context(), dataset)
	require.ErrorIs(t, err, store.ErrNotFound)
	info, err := s.DatasetInfo()
	require.NoError(t, err)
	require.True(t, info.CanBootstrapSnapshotKey, "the refused completion recorded nothing")
}

func TestDatasetBindingCompleteBootstrapEndsKeyMinting(t *testing.T) {
	t.Parallel()
	s, path := lockedTestStore(t)
	dataset := describeDataset(t, s)
	require.NoError(t, s.CompleteDatasetBootstrap(t.Context(), dataset))
	info, err := s.DatasetInfo()
	require.NoError(t, err)
	require.False(t, info.CanBootstrapSnapshotKey)
	requireCheckpointedDataset(t, path, dataset, true)
}

func readCheckpointedBinding(t *testing.T, path string) (string, string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?immutable=1")
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	var installation, state string
	require.NoError(t, raw.QueryRow(`SELECT installation_id, binding_state FROM store_dataset`).Scan(&installation, &state))
	return installation, state
}

func TestDatasetBindingSynchronizationFailureIsAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	s := setupDiskStore(t)
	s.ownsProcessLock = true
	dataset := describeDataset(t, s)
	reader, err := sql.Open("sqlite", s.dbPath)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	hold := func() *sql.Tx {
		t.Helper()
		tx, err := reader.Begin()
		require.NoError(t, err)
		var installation string
		require.NoError(t, tx.QueryRow(`SELECT installation_id FROM store_dataset`).Scan(&installation))
		return tx
	}
	_, err = s.db.Exec(`PRAGMA busy_timeout=20`)
	require.NoError(t, err)

	snapshot := hold()
	_, err = s.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.NotErrorIs(t, err, storagev1.ErrConflict)
	stored, err := s.GetDatasetBinding(t.Context(), dataset)
	require.NoError(t, err, "the binding committed")
	require.Equal(t, "installation-a", stored.InstallationID)
	installation, _ := readCheckpointedBinding(t, s.dbPath)
	require.Empty(t, installation, "the binding has not reached the main database file")
	require.NoError(t, snapshot.Rollback())

	repeat, err := s.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.NoError(t, err, "the identical request replays the binding")
	require.Equal(t, stored, repeat)
	installation, state := readCheckpointedBinding(t, s.dbPath)
	require.Equal(t, "installation-a", installation)
	require.Equal(t, "bound", state)

	snapshot = hold()
	_, err = s.DetachDatasetBinding(t.Context(), storagev1.DetachDatasetRequest{
		DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 2,
	})
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.NoError(t, snapshot.Rollback())

	snapshot = hold()
	require.ErrorIs(t, s.CompleteDatasetBootstrap(t.Context(), dataset), storagev1.ErrOutcomeUnknown)
	requireCheckpointedDataset(t, s.dbPath, dataset, false)
	require.NoError(t, snapshot.Rollback())
	require.NoError(t, s.CompleteDatasetBootstrap(t.Context(), dataset))
	requireCheckpointedDataset(t, s.dbPath, dataset, true)
	_, state = readCheckpointedBinding(t, s.dbPath)
	require.Equal(t, "detached", state, "the later synchronization also carried the earlier detach")
}

func TestDatasetBindingRefusesAnIncompatibleDataset(t *testing.T) {
	t.Parallel()
	s, _ := lockedTestStore(t)
	dataset := describeDataset(t, s)
	_, err := s.BindDataset(t.Context(), embeddedBindRequest(dataset))
	require.NoError(t, err)
	before, err := s.GetDatasetBinding(t.Context(), dataset)
	require.NoError(t, err)

	s.writeState = func() storagev1.DatasetState { return storagev1.DatasetIncompatible }
	_, err = s.GetDatasetBinding(t.Context(), dataset)
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	rebind := embeddedBindRequest(dataset)
	rebind.Mode = storagev1.BindRebind
	rebind.SwitchGeneration = 2
	_, err = s.BindDataset(t.Context(), rebind)
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	_, err = s.DetachDatasetBinding(t.Context(), storagev1.DetachDatasetRequest{
		DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 2,
	})
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	_, err = s.UpdateBindingKeyFingerprint(t.Context(), storagev1.UpdateBindingKeyRequest{
		DatasetID: dataset, InstallationID: "installation-a", RecordUID: "record-a", SwitchGeneration: 1,
		PreviousKeyFingerprint: "hmac-sha256:key", KeyFingerprint: "hmac-sha256:other",
	})
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.ErrorIs(t, s.CompleteDatasetBootstrap(t.Context(), dataset), storagev1.ErrIncompatible)

	s.writeState = nil
	after, err := s.GetDatasetBinding(t.Context(), dataset)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused call changed the binding")
	info, err := s.DatasetInfo()
	require.NoError(t, err)
	require.True(t, info.CanBootstrapSnapshotKey, "a refused completion recorded nothing")
}

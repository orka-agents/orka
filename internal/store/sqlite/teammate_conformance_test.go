package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/storagetest"
)

func TestSQLiteTeammateInboxConformance(t *testing.T) {
	storagetest.RunTeammateInbox(t, func(t *testing.T) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence) {
		s := setupTestStore(t)
		advanceTestEpoch(t, s, testWriteFence)
		return s, testWriteFence
	})
}

func TestSQLiteTeammateEventConformance(t *testing.T) {
	open := func(t *testing.T, path string, fence storagev1.ControllerEpochFence) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence) {
		s, err := OpenLockedStore(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		advanceTestEpoch(t, s, fence)
		return s, fence
	}
	storagetest.RunTeammateEvents(t, func(t *testing.T) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence) {
		return open(t, filepath.Join(t.TempDir(), "teammates.db"), testWriteFence)
	}, func(t *testing.T, opened storagev1.TeammateInboxStore, fence storagev1.ControllerEpochFence) (storagev1.TeammateInboxStore, storagev1.ControllerEpochFence) {
		s := opened.(*Store)
		require.NoError(t, s.Close())
		fence.Epoch++
		fence.HolderID = fmt.Sprintf("controller-%d", fence.Epoch)
		return open(t, s.dbPath, fence)
	})
}

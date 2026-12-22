package sqlite

import (
	"testing"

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

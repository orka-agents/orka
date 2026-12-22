package sqlite_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestSQLiteAdvertisesTeammateEventsWithTheInbox(t *testing.T) {
	info, err := openConformanceStore(t).Describe(t.Context())
	require.NoError(t, err)
	require.Contains(t, info.Capabilities, storagev1.TeammateInboxCapability)
	require.Contains(t, info.Capabilities, storagev1.TeammateEventsCapability)
	require.Equal(t, storagev1.ContractRevision, info.ContractRevision)
}

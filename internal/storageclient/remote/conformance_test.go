package remote_test

import (
	"testing"

	"github.com/orka-agents/orka/internal/storageclient/remote"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/storagetest"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

type throughAdapter struct {
	*wire.Client
	inProcess
}

type inProcess struct {
	storagev1.StateProvider
}

func adapterConnection(t *testing.T) (storagev1.StateProvider, *remote.Connection) {
	t.Helper()
	store, adapter := serveSQLite(t)
	return store, open(t, partial(adapter.Options()))
}

func TestStateProviderConformanceThroughAdapter(t *testing.T) {
	storagetest.RunState(t, func(t *testing.T) storagev1.StateProvider {
		store, connection := adapterConnection(t)
		return throughAdapter{Client: connection.Provider().Client, inProcess: inProcess{StateProvider: store}}
	}, storagetest.Parallel(), storagetest.RecomputesRequestDigests(wiretest.Methods()...))
}

func TestArtifactProviderConformanceThroughAdapter(t *testing.T) {
	storagetest.RunArtifacts(t, func(t *testing.T) storagev1.ArtifactProvider {
		_, connection := adapterConnection(t)
		return connection.Provider()
	}, storagetest.Parallel(), storagetest.RecomputesRequestDigests(wiretest.ArtifactsMethods()...))
}

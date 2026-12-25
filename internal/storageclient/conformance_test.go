package storageclient_test

import (
	"context"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/storagetest"
)

func newEmbeddedClient(t *testing.T) *storageclient.Client {
	t.Helper()
	backend := openSQLite(t)
	backend.RequireWriteEnvelopes()
	client, err := storageclient.New(storageclient.Options{
		State: backend, Artifacts: backend, Embedded: backend,
		Fences: patientFences{&storageclienttest.FollowDataset{Dataset: backend}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type patientFences struct{ storageclient.FenceSource }

func (f patientFences) WriteFence(ctx context.Context, contract string) (string, storagev1.ControllerEpochFence, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	return f.FenceSource.WriteFence(ctx, contract)
}

func TestClientStateConformance(t *testing.T) {
	storagetest.RunState(t, func(t *testing.T) storagev1.StateProvider {
		return newEmbeddedClient(t)
	}, storagetest.Parallel(), storagetest.ProviderAttachesEnvelopes())
}

func TestClientArtifactConformance(t *testing.T) {
	storagetest.RunArtifacts(t, func(t *testing.T) storagev1.ArtifactProvider {
		return newEmbeddedClient(t)
	}, storagetest.Parallel(), storagetest.ProviderAttachesEnvelopes())
}

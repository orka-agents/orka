package wire_test

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

type countlessSnapshots struct {
	storagepb.UnimplementedExecutionSnapshotsServer
}

func (countlessSnapshots) CountAgentExecutionSnapshotReferences(ctx context.Context, _ *storagepb.CountAgentExecutionSnapshotReferencesRequest) (*storagepb.CountAgentExecutionSnapshotReferencesResponse, error) {
	header := metadata.Pairs(wire.HeaderContract, storagev1.ContractVersion, wire.HeaderRevision, "1", wire.HeaderDataset, testDataset)
	if err := grpc.SetHeader(ctx, header); err != nil {
		return nil, err
	}
	return &storagepb.CountAgentExecutionSnapshotReferencesResponse{}, nil
}

func TestClientRefusesAResponseThatOmitsItsResult(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	storagepb.RegisterExecutionSnapshotsServer(server, countlessSnapshots{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client := wire.NewClient(dialInsecure(t, listener.Addr().String()), wire.ClientConfig{Dataset: testDataset})

	_, err = client.CountAgentExecutionSnapshotReferences(t.Context(), storagev1.AgentExecutionSnapshotKey{TaskUID: "task-uid", Digest: "digest"})
	require.ErrorIs(t, err, storagev1.ErrIncompatible, "a response without counts is not zero references")
}

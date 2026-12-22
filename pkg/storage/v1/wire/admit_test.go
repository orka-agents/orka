package wire

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type describeOnly struct {
	storagev1.ArtifactProvider
	dataset string
}

func (p describeOnly) Describe(context.Context) (storagev1.ProviderInfo, error) {
	return storagev1.ProviderInfo{DatasetID: p.dataset, Contracts: []string{storagev1.ArtifactsContract},
		Limits: storagev1.ProviderLimits{MaxArtifactBytes: storagev1.MaxArtifactBytes}}, nil
}

func TestAdmittedCallsAnswerForTheDatasetTheyWereCheckedAgainst(t *testing.T) {
	server, err := NewServer(ServerConfig{Artifacts: describeOnly{dataset: "dataset-a"}})
	require.NoError(t, err)
	require.NoError(t, server.Refresh(t.Context()))
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(HeaderContract, storagev1.ContractVersion,
		HeaderRevision, "2", HeaderDataset, "dataset-a"))

	_, release, served, err := server.admit(ctx, &methodDeleteArtifacts)
	require.NoError(t, err)
	defer release()
	server.publish(ctx, server.describeSeq.Add(1), "", 0, "the providers disagree", time.Now(), false)
	require.Empty(t, server.DatasetID())
	require.Equal(t, []string{"dataset-a"}, server.responseHeader(served).Get(HeaderDataset))
	require.Empty(t, server.responseHeader("").Get(HeaderDataset), "a refused call names the live dataset")
}

func TestAFreshDescriptionVouchesOnlyForItsOwnDataset(t *testing.T) {
	server, err := NewServer(ServerConfig{Artifacts: describeOnly{dataset: "dataset-a"}, DescriptionMaxAge: time.Hour})
	require.NoError(t, err)
	server.datasetID.Store(new("dataset-a"))
	server.described.Store(&description{dataset: "dataset-b", at: time.Now()})
	require.False(t, server.freshDescriptionOf("dataset-a"), "a read for the dataset loaded earlier describes again")
	require.True(t, server.freshDescriptionOf("dataset-b"))
}

func TestAReadAdmittedOnAFreshDescriptionAnswersForThatDescriptionsDataset(t *testing.T) {
	server, err := NewServer(ServerConfig{Artifacts: describeOnly{dataset: "dataset-c"}, DescriptionMaxAge: time.Hour})
	require.NoError(t, err)
	server.datasetID.Store(new("dataset-a"))
	server.described.Store(&description{dataset: "dataset-b", at: time.Now()})
	header := metadata.Pairs(HeaderContract, storagev1.ContractVersion, HeaderRevision, "2", HeaderDataset, "dataset-b")

	served, err := server.servingDataset(t.Context(), &methodListArtifacts, header)
	require.NoError(t, err)
	require.Equal(t, "dataset-b", served)
	require.NoError(t, server.checkDataset(t.Context(), &methodListArtifacts, header, served, nil))
}

func TestAFailureThatFinishesAfterANewerSuccessStillRefusesOlderReads(t *testing.T) {
	for _, tt := range []struct {
		name string
		fail func(ctx context.Context, server *Server, seq uint64)
	}{
		{name: "a describe that fails", fail: func(_ context.Context, server *Server, seq uint64) { server.expire(seq) }},
		{name: "providers that disagree", fail: func(ctx context.Context, server *Server, seq uint64) {
			server.publish(ctx, seq, "", 0, "the providers disagree", time.Now(), false)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, err := NewServer(ServerConfig{Artifacts: describeOnly{dataset: "dataset-a"}, DescriptionMaxAge: time.Hour})
			require.NoError(t, err)
			server.publish(t.Context(), 3, "dataset-a", 0, "", time.Now(), false)
			tt.fail(t.Context(), server, 2)

			require.True(t, server.failedSince(1), "a read whose description started before the failed one is refused")
			require.False(t, server.failedSince(3), "a read whose description started after it is admitted")
			require.Equal(t, "dataset-a", server.DatasetID(), "the newer successful description stands")
			require.True(t, server.freshDescriptionOf("dataset-a"))
		})
	}
}

package remote_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/remote/remotetest"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

type teammateAdapterStore struct {
	*sqlite.Store
	advertised bool
}

func (s *teammateAdapterStore) Describe(ctx context.Context) (storagev1.ProviderInfo, error) {
	info, err := s.Store.Describe(ctx)
	info.Capabilities = slices.DeleteFunc(slices.Clone(info.Capabilities), func(capability string) bool {
		return capability == storagev1.TeammateInboxCapability
	})
	if s.advertised {
		info.Capabilities = append(info.Capabilities, storagev1.TeammateInboxCapability)
	}
	return info, err
}

func (*teammateAdapterStore) ReconcileTeammateClaim(_ context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	return storagev1.TeammateClaim{UID: request.UID, State: "Held"}, nil
}

func (*teammateAdapterStore) AdmitTeammateInput(context.Context, storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	return storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"}, nil
}

func (*teammateAdapterStore) ListTeammateMessages(context.Context, storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	return storagev1.TeammatePage{Messages: []storagev1.TeammateMessage{{ID: "message-1", Text: "hello"}}}, nil
}

func (*teammateAdapterStore) AdvanceTeammateTurn(context.Context, storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	return storagev1.TeammateTurn{}, storagev1.ErrNotFound
}

func TestConnectionNegotiatesTheTeammateInbox(t *testing.T) {
	for _, advertised := range []bool{true, false} {
		served := &teammateAdapterStore{Store: remotetest.OpenSQLite(t), advertised: advertised}
		adapter := remotetest.Serve(t, remotetest.Config{State: served, Artifacts: served})
		connection := open(t, partial(adapter.Options()))
		require.Equal(t, advertised, connection.Serves(wire.TeammateInboxFamily))
		require.Equal(t, wire.UnservedFamilies(0), connection.UnservedFamilies(), "the optional inbox never makes a wire partial")

		provider := connection.Provider()
		client, err := storageclient.New(storageclient.Options{
			State: provider, Artifacts: provider, Embedded: provider, PartialWire: true,
		})
		require.NoError(t, err)
		page, err := client.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{})
		if !advertised {
			require.ErrorIs(t, err, storagev1.ErrIncompatible)
			require.ErrorIs(t, client.TeammateInboxReady(t.Context()), storagev1.ErrIncompatible)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "hello", page.Messages[0].Text)
		require.NoError(t, client.TeammateInboxReady(t.Context()))
	}
}

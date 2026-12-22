package storageclient_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type teammateBackend struct {
	*sqlite.Store
	advertised bool
	scopes     []storagev1.TeammateScope
	enveloped  bool
}

func (b *teammateBackend) Describe(ctx context.Context) (storagev1.ProviderInfo, error) {
	info, err := b.Store.Describe(ctx)
	info.Capabilities = slices.DeleteFunc(slices.Clone(info.Capabilities), func(capability string) bool {
		return capability == storagev1.TeammateInboxCapability
	})
	if b.advertised {
		info.Capabilities = append(info.Capabilities, storagev1.TeammateInboxCapability)
	}
	return info, err
}

func (b *teammateBackend) record(ctx context.Context, scope storagev1.TeammateScope) {
	_, enveloped := storagev1.WriteEnvelopeFrom(ctx)
	b.enveloped = b.enveloped || enveloped
	b.scopes = append(b.scopes, scope)
}

func (b *teammateBackend) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	b.record(ctx, request.TeammateScope)
	return storagev1.TeammateClaim{UID: request.UID}, nil
}

func (b *teammateBackend) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	b.record(ctx, input.TeammateScope)
	return storagev1.TeammateReceipt{EntryID: "entry-1"}, nil
}

func (b *teammateBackend) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	b.record(ctx, request.TeammateScope)
	return storagev1.TeammatePage{Next: "message-1"}, nil
}

func (b *teammateBackend) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	b.record(ctx, request.TeammateScope)
	return storagev1.TeammateTurn{EntryID: "entry-1"}, nil
}

type unnegotiatedTeammateBackend struct {
	*teammateBackend
}

func (unnegotiatedTeammateBackend) TeammateInboxAvailable() bool { return false }

func requireTeammatesRefused(t *testing.T, client *storageclient.Client, want error) {
	t.Helper()
	require.ErrorIs(t, client.TeammateInboxReady(t.Context()), want)
	_, err := client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{Action: "inspect"})
	require.ErrorIs(t, err, want)
	_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{})
	require.ErrorIs(t, err, want)
	_, err = client.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{})
	require.ErrorIs(t, err, want)
	_, err = client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{Action: "claim"})
	require.ErrorIs(t, err, want)
}

func TestTeammateInboxFailsClosedWithoutTheCapability(t *testing.T) {
	t.Run("methods are missing", func(t *testing.T) {
		client := storageclienttest.NewEmbedded(t, wrappedStore{EmbeddedStore: &teammateBackend{Store: openSQLite(t), advertised: true}})
		requireTeammatesRefused(t, client, storagev1.ErrIncompatible)
		require.NoError(t, client.SaveResult(t.Context(), "tenant", "task", []byte("result")), "mandatory families keep working")
	})
	t.Run("capability is missing", func(t *testing.T) {
		backend := &teammateBackend{Store: openSQLite(t)}
		requireTeammatesRefused(t, storageclienttest.NewEmbedded(t, backend), storagev1.ErrIncompatible)
		require.Empty(t, backend.scopes)
	})
	t.Run("negotiation failed", func(t *testing.T) {
		backend := &teammateBackend{Store: openSQLite(t), advertised: true}
		requireTeammatesRefused(t, storageclienttest.NewEmbedded(t, unnegotiatedTeammateBackend{backend}), storagev1.ErrIncompatible)
		require.Empty(t, backend.scopes)
	})
	t.Run("capability is lost", func(t *testing.T) {
		backend := &teammateBackend{Store: openSQLite(t), advertised: true}
		client := storageclienttest.NewEmbedded(t, backend)
		require.NoError(t, client.TeammateInboxReady(t.Context()))
		backend.advertised = false
		requireTeammatesRefused(t, client, storagev1.ErrIncompatible)
		require.Empty(t, backend.scopes)
	})
}

func TestTeammateMutationsRunUnderTheControllerFence(t *testing.T) {
	backend := &teammateBackend{Store: openSQLite(t), advertised: true}
	client := storageclienttest.NewEmbedded(t, backend)
	current := storagev1.ControllerEpochFence{
		Name: storagev1.DefaultControllerEpochName, Epoch: 1, HolderID: storageclienttest.Holder,
	}
	earlier := storagev1.ControllerEpochFence{Name: storagev1.DefaultControllerEpochName, Epoch: 7, HolderID: "another-holder"}
	scope := storagev1.TeammateScope{Namespace: "tenant", UID: "uid-1", Issuer: "issuer", Subject: "subject", Generation: 3}
	fenced, supplied := scope, scope
	fenced.Fence, supplied.Fence = current, earlier

	_, err := client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{TeammateScope: scope, Action: "activate"})
	require.NoError(t, err)
	_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{TeammateScope: scope, Kind: "message"})
	require.NoError(t, err)
	_, err = client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{TeammateScope: supplied, Action: "claim"})
	require.NoError(t, err)
	_, err = client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{TeammateScope: scope, Action: "inspect"})
	require.NoError(t, err)
	_, err = client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{TeammateScope: scope, Action: "inspect"})
	require.NoError(t, err)
	_, err = client.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{TeammateScope: scope})
	require.NoError(t, err)

	require.Equal(t, []storagev1.TeammateScope{fenced, fenced, supplied, scope, scope, scope}, backend.scopes,
		"an unset fence is filled, a supplied fence is the provider's to judge, and reads carry none")
	require.False(t, backend.enveloped, "private content never reaches a generic operation receipt")
}

func TestTeammateMutationsWaitForAnOpenFence(t *testing.T) {
	backend := &teammateBackend{Store: openSQLite(t), advertised: true}
	client, err := storageclient.New(storageclient.Options{State: backend, Artifacts: backend, Embedded: backend})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err = client.AdmitTeammateInput(ctx, storagev1.TeammateInput{})
	require.ErrorIs(t, err, storagev1.ErrNotReady)
	require.Empty(t, backend.scopes)
	_, err = client.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{})
	require.NoError(t, err, "a read needs no controller fence")
}

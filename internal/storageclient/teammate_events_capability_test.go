package storageclient_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type teammateEventsBackend struct {
	*teammateBackend
	capabilities []string
	kinds        []string
}

func (b *teammateEventsBackend) Describe(ctx context.Context) (storagev1.ProviderInfo, error) {
	info, err := b.Store.Describe(ctx)
	info.Capabilities = slices.Clone(b.capabilities)
	return info, err
}

func (b *teammateEventsBackend) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	b.kinds = append(b.kinds, input.Kind)
	return b.teammateBackend.AdmitTeammateInput(ctx, input)
}

type unnegotiatedTeammateEventsBackend struct {
	*teammateEventsBackend
}

func (unnegotiatedTeammateEventsBackend) TeammateInboxAvailable() bool { return true }

func (unnegotiatedTeammateEventsBackend) TeammateEventsAvailable() bool { return false }

func newTeammateEventsBackend(t *testing.T, capabilities ...string) *teammateEventsBackend {
	t.Helper()
	return &teammateEventsBackend{teammateBackend: &teammateBackend{Store: openSQLite(t)}, capabilities: capabilities}
}

func TestTeammateEventsRequireBothCapabilities(t *testing.T) {
	backend := newTeammateEventsBackend(t, storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := storageclienttest.NewEmbedded(t, backend)
	event := storagev1.TeammateInput{Kind: storagev1.TeammateInputKindEvent, Key: "event-key", Text: "fixed"}

	require.NoError(t, client.TeammateEventsReady(t.Context()))
	receipt, err := client.AdmitTeammateInput(t.Context(), event)
	require.NoError(t, err)
	require.Equal(t, "entry-1", receipt.EntryID)
	require.Len(t, backend.scopes, 1)
	require.Equal(t, storageclienttest.Holder, backend.scopes[0].Fence.HolderID, "an event runs under the controller fence")
	require.False(t, backend.enveloped)

	backend.capabilities = []string{storagev1.TeammateInboxCapability}
	require.NoError(t, client.TeammateInboxReady(t.Context()))
	err = client.TeammateEventsReady(t.Context())
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.ErrorContains(t, err, storagev1.TeammateEventsCapability)
	_, err = client.AdmitTeammateInput(t.Context(), event)
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	for _, kind := range []string{"message", "wake"} {
		_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: kind})
		require.NoError(t, err, "an older provider keeps its existing kinds")
	}

	backend.capabilities = []string{storagev1.TeammateEventsCapability}
	err = client.TeammateEventsReady(t.Context())
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.ErrorContains(t, err, storagev1.TeammateInboxCapability)
	_, err = client.AdmitTeammateInput(t.Context(), event)
	require.ErrorIs(t, err, storagev1.ErrIncompatible)

	require.Equal(t, []string{storagev1.TeammateInputKindEvent, "message", "wake"}, backend.kinds)
}

func TestTeammateEventsRespectTheNegotiatedConnection(t *testing.T) {
	backend := newTeammateEventsBackend(t, storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := storageclienttest.NewEmbedded(t, unnegotiatedTeammateEventsBackend{backend})
	require.NoError(t, client.TeammateInboxReady(t.Context()))
	require.ErrorIs(t, client.TeammateEventsReady(t.Context()), storagev1.ErrIncompatible)
	_, err := client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: storagev1.TeammateInputKindEvent})
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.Empty(t, backend.kinds)
	_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: "message"})
	require.NoError(t, err)
}

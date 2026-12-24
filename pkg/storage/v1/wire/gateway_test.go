package wire_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func TestGatewayReplyPinsCrossTheWire(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	for name, event := range map[string]storagev1.GatewayEvent{
		"default": {ID: "event-1", Namespace: "n"},
		"pinned":  {ID: "event-1", Namespace: "n", ExplicitRepliesOnly: true, RoomLinkDigest: "sha256:room-link"},
	} {
		t.Run(name, func(t *testing.T) {
			requirePins := func(got storagev1.GatewayEvent) {
				t.Helper()
				require.Equal(t, event.ExplicitRepliesOnly, got.ExplicitRepliesOnly)
				require.Equal(t, event.RoomLinkDigest, got.RoomLinkDigest)
			}
			admission := storagev1.GatewayEventAdmission{Event: event, PendingLimit: 1}
			provider.set("AdmitGatewayEvent", []any{&event, true}, nil)
			ctx := storagev1.WithWriteEnvelope(t.Context(), testEnvelope(t, "AdmitGatewayEvent", admission))
			admitted, created, err := client.AdmitGatewayEvent(ctx, admission)
			require.NoError(t, err)
			require.True(t, created)
			requirePins(*admitted)
			calls := provider.callsTo("AdmitGatewayEvent")
			requirePins(calls[len(calls)-1].args[0].(storagev1.GatewayEventAdmission).Event)

			provider.set("GetGatewayEventForTask", []any{&event}, nil)
			linked, err := client.GetGatewayEventForTask(t.Context(), "n", "task", "task-uid")
			require.NoError(t, err)
			requirePins(*linked)

			provider.set("ListGatewayEvents", []any{[]storagev1.GatewayEvent{event}}, nil)
			listed, err := client.ListGatewayEvents(t.Context(), storagev1.GatewayEventFilter{Namespace: "n"})
			require.NoError(t, err)
			require.Len(t, listed, 1)
			requirePins(listed[0])
		})
	}
}

func TestSuppressedGatewayProjectionReturnsNoDelivery(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	var none *storagev1.GatewayDelivery
	provider.set("ProjectGatewayTerminal", []any{none, false}, nil)
	projection := storagev1.GatewayTerminalProjection{
		EventID: "event-1", CompletedAt: time.Date(2026, 12, 22, 1, 2, 3, 4, time.UTC),
		Message:  storagev1.SessionMessage{ID: "message-1", Role: "assistant", Content: "working notes"},
		Delivery: storagev1.GatewayDelivery{ID: "delivery-1", Namespace: "n", EventID: "event-1"},
	}
	delivering := testEnvelope(t, "ProjectGatewayTerminal", projection)
	projection.SuppressDelivery = true

	_, _, err := client.ProjectGatewayTerminal(storagev1.WithWriteEnvelope(t.Context(), delivering), projection)
	require.ErrorIs(t, err, storagev1.ErrValidation, "the digest covers the suppression")
	require.Empty(t, provider.callsTo("ProjectGatewayTerminal"))

	ctx := storagev1.WithWriteEnvelope(t.Context(), testEnvelope(t, "ProjectGatewayTerminal", projection))
	delivery, created, err := client.ProjectGatewayTerminal(ctx, projection)
	require.NoError(t, err)
	require.False(t, created)
	require.Nil(t, delivery)
	calls := provider.callsTo("ProjectGatewayTerminal")
	require.Len(t, calls, 1)
	received := calls[0].args[0].(storagev1.GatewayTerminalProjection)
	require.True(t, received.SuppressDelivery)
	require.Equal(t, "n", received.Delivery.Namespace, "the delivery still identifies the event")
}

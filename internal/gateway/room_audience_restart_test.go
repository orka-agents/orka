package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

func TestRoomAudienceIsVerifiedAfterTimeoutAndRestart(t *testing.T) {
	for _, tt := range []struct {
		name      string
		accepted  int
		drift     func(*audienceTestAdapter)
		wantState store.GatewayDeliveryState
		wantError string
		wantSends int
	}{
		{"audience unchanged", 0, func(*audienceTestAdapter) {}, store.GatewayDeliveryDelivered, "", 1},
		{"reader joins", 0, (*audienceTestAdapter).join, store.GatewayDeliveryDeadLettered, audienceTestUnconfirmed, 0},
		{"audience unreadable", 0, func(a *audienceTestAdapter) { a.unreadable = true }, store.GatewayDeliveryRetryScheduled, audienceTestUnconfirmed, 0},
		{"receipt replayed after reader joins", 1, (*audienceTestAdapter).join, store.GatewayDeliveryDelivered, "", 1},
		{"receipt replayed while unreadable", 1, func(a *audienceTestAdapter) { a.unreadable = true }, store.GatewayDeliveryDelivered, "", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			restart, f, _ := newRoomRestartFixture(t)
			room := &audienceTestAdapter{
				pinned:       []string{"user-1", "user-2"},
				members:      []string{"user-1", "user-2"},
				rejectNext:   tt.accepted == 0,
				loseResponse: true,
				receipts:     map[string]protocol.DeliveryResponse{},
			}
			restart.adapterClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response, err := room.RoundTrip(request)
				if err != nil {
					return nil, context.DeadlineExceeded
				}
				return response, nil
			})}
			f.service.HTTPClient = restart.adapterClient
			id := f.queue(t, protocol.DeliveryKindMessage)

			row := restart.attempt(t, id)
			require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
			require.Equal(t, "adapter request failed", row.LastError)
			require.Equal(t, 1, row.AttemptCount)
			require.Len(t, room.sends, tt.accepted)

			restart.restart(t)
			f.service = f.mount(t, f.link)
			tt.drift(room)
			row = restart.attempt(t, id)
			require.Equal(t, tt.wantState, row.State)
			require.Equal(t, tt.wantError, row.LastError)
			require.Equal(t, 2, row.AttemptCount)
			require.Equal(t, 2-tt.accepted, room.checks)
			wantProvider := ""
			if tt.wantSends == 1 {
				wantProvider = "room:" + id
			}
			require.Equal(t, wantProvider, row.ProviderMessageID)

			require.NoError(t, f.db.SaveResult(ctx, f.task.Namespace, f.task.Name, []byte(explicitRepliesPrivateResult)))
			f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
			require.NoError(t, f.service.ProjectTerminals(ctx))
			restart.requireSuppressedFinal(t)
			require.Empty(t, restart.session(t).ActiveTask)
			require.Empty(t, restart.session(t).ActiveTaskUID)
			if tt.wantState != store.GatewayDeliveryRetryScheduled {
				require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)
			}

			rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, id, rows[0].ID)
			require.Len(t, room.requests, 2)
			require.Equal(t, room.requests[0], room.requests[1])
			require.Equal(t, id, room.requests[0].DeliveryID)
			require.Equal(t, id, room.requests[0].IdempotencyID)
			require.Equal(t, protocol.DeliveryKindMessage, room.requests[0].Kind)
			require.Equal(t, "checked update", room.requests[0].Text)
			require.Len(t, room.sends, tt.wantSends)
			require.Empty(t, f.adapter.Deliveries())
		})
	}
}

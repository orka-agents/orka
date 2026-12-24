package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

func TestRoomStaleControllerTimeoutKeepsPeerSettlement(t *testing.T) {
	ctx := t.Context()
	_, f, _ := newRoomRestartFixture(t)
	room := &audienceTestAdapter{
		pinned:   []string{"user-1", "user-2"},
		members:  []string{"user-1", "user-2"},
		receipts: map[string]protocol.DeliveryResponse{},
	}
	id := f.queue(t, protocol.DeliveryKindMessage)
	queued, err := f.db.GetGatewayDelivery(ctx, "default", id)
	require.NoError(t, err)

	peer := f.mount(t, f.link)
	require.NotEqual(t, f.service.Owner, peer.Owner)
	peer.HTTPClient = &http.Client{Transport: room}
	due := queued.NextAttemptAt.Add(time.Second)
	leaseEnd := due.Add(f.service.Config.ClaimLease)
	f.service.DeliveryStore = fixedClaimTimeStore{f.db, due}
	peer.DeliveryStore = fixedClaimTimeStore{f.db, leaseEnd.Add(time.Second)}

	var inFlight, settled *store.GatewayDelivery
	var inFlightErr, peerErr, settledErr error
	var sendsBeforePeer, receiptsBeforePeer int
	f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response, err := room.RoundTrip(request)
		if err != nil {
			return nil, err
		}
		sendsBeforePeer, receiptsBeforePeer = len(room.sends), len(room.receipts)
		inFlight, inFlightErr = f.db.GetGatewayDelivery(ctx, "default", id)
		peerErr = peer.DeliverOnce(ctx)
		settled, settledErr = f.db.GetGatewayDelivery(ctx, "default", id)
		return nil, errors.Join(context.DeadlineExceeded, response.Body.Close())
	})}
	require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrConflict)

	require.NoError(t, inFlightErr)
	require.Equal(t, store.GatewayDeliverySending, inFlight.State)
	require.Equal(t, f.service.Owner, inFlight.ClaimOwner)
	require.Equal(t, 1, inFlight.AttemptCount)
	require.Equal(t, 1, sendsBeforePeer)
	require.Equal(t, 1, receiptsBeforePeer)

	require.NoError(t, peerErr)
	require.NoError(t, settledErr)
	require.Equal(t, store.GatewayDeliveryDelivered, settled.State)
	require.Equal(t, "room:"+id, settled.ProviderMessageID)
	require.Equal(t, 2, settled.AttemptCount)
	require.Empty(t, settled.ClaimOwner)
	require.Nil(t, settled.ClaimUntil)
	require.Empty(t, settled.LastError)

	retryAt := leaseEnd.Add(time.Hour)
	require.True(t, retryAt.Before(settled.ExpiresAt))
	for _, controller := range []*Service{f.service, peer} {
		controller.DeliveryStore = fixedClaimTimeStore{f.db, retryAt}
		require.ErrorIs(t, controller.DeliverOnce(ctx), store.ErrNotFound)
	}
	rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
	require.NoError(t, err)
	require.Equal(t, []store.GatewayDelivery{*settled}, rows)

	require.Len(t, room.requests, 2)
	require.Equal(t, room.requests[0], room.requests[1])
	require.Equal(t, id, room.requests[0].DeliveryID)
	require.Equal(t, id, room.requests[0].IdempotencyID)
	require.Equal(t, 1, room.checks)
	require.Len(t, room.sends, 1)
	require.Len(t, room.receipts, 1)
}

func TestRoomCompetingControllersReplayTimedOutDeliveryOnce(t *testing.T) {
	for _, tt := range []struct {
		name         string
		accepted     bool
		leaseExpired bool
		wantAttempts int
		wantChecks   int
	}{
		{"accepted before timeout/lease held", true, false, 2, 1},
		{"accepted before timeout/lease expired", true, true, 3, 1},
		{"not accepted before timeout/lease held", false, false, 2, 2},
		{"not accepted before timeout/lease expired", false, true, 3, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			restart, f, _ := newRoomRestartFixture(t)
			room := &audienceTestAdapter{
				pinned:       []string{"user-1", "user-2"},
				members:      []string{"user-1", "user-2"},
				rejectNext:   !tt.accepted,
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
			timedOut := restart.attempt(t, id)
			require.Equal(t, store.GatewayDeliveryRetryScheduled, timedOut.State)
			require.Equal(t, 1, timedOut.AttemptCount)
			require.Empty(t, timedOut.ProviderMessageID)

			restart.restart(t)
			f.service = f.mount(t, f.link)
			peer := f.mount(t, f.link)
			require.NotEqual(t, f.service.Owner, peer.Owner)

			due := timedOut.NextAttemptAt.Add(time.Second)
			leaseEnd := due.Add(f.service.Config.ClaimLease)
			f.service.DeliveryStore = fixedClaimTimeStore{f.db, due}
			peer.DeliveryStore = fixedClaimTimeStore{f.db, leaseEnd.Add(-time.Second)}
			if tt.leaseExpired {
				peer.DeliveryStore = fixedClaimTimeStore{f.db, leaseEnd.Add(time.Second)}
			}

			var peerErr, readErr error
			var contested *store.GatewayDelivery
			f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				peerErr = peer.DeliverOnce(ctx)
				contested, readErr = f.db.GetGatewayDelivery(ctx, "default", id)
				return restart.adapterClient.Transport.RoundTrip(request)
			})}
			require.NoError(t, f.service.DeliverOnce(ctx))
			require.NoError(t, readErr)
			settled, err := f.db.GetGatewayDelivery(ctx, "default", id)
			require.NoError(t, err)
			if tt.leaseExpired {
				require.NoError(t, peerErr)
				require.Equal(t, contested, settled)
			} else {
				require.ErrorIs(t, peerErr, store.ErrNotFound)
				require.Equal(t, store.GatewayDeliverySending, contested.State)
				require.Equal(t, f.service.Owner, contested.ClaimOwner)
			}
			require.Equal(t, store.GatewayDeliveryDelivered, settled.State)
			require.Equal(t, "room:"+id, settled.ProviderMessageID)
			require.Equal(t, tt.wantAttempts, settled.AttemptCount)
			require.Empty(t, settled.ClaimOwner)
			require.Empty(t, settled.LastError)

			require.NoError(t, f.db.SaveResult(ctx, f.task.Namespace, f.task.Name, []byte(explicitRepliesPrivateResult)))
			f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
			for _, controller := range []*Service{f.service, peer} {
				require.NoError(t, controller.ProjectTerminals(ctx))
				controller.DeliveryStore = fixedClaimTimeStore{f.db, leaseEnd.Add(time.Hour)}
				require.ErrorIs(t, controller.DeliverOnce(ctx), store.ErrNotFound)
			}
			restart.requireSuppressedFinal(t)

			rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, *settled, rows[0])
			require.Len(t, room.requests, tt.wantAttempts)
			for _, request := range room.requests {
				require.Equal(t, room.requests[0], request)
			}
			require.Equal(t, id, room.requests[0].DeliveryID)
			require.Equal(t, id, room.requests[0].IdempotencyID)
			require.Equal(t, "checked update", room.requests[0].Text)
			require.Equal(t, tt.wantChecks, room.checks)
			require.Len(t, room.sends, 1)
			require.Len(t, room.receipts, 1)
			encoded, err := json.Marshal([]any{rows, room.requests})
			require.NoError(t, err)
			require.NotContains(t, string(encoded), explicitRepliesPrivateResult)
		})
	}
}

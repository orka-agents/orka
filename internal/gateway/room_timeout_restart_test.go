package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

func TestRoomVerificationLostAfterTimeoutAndRestart(t *testing.T) {
	for _, tt := range []struct {
		name      string
		lose      func(*gatewayv1alpha1.Gateway)
		wantState store.GatewayDeliveryState
		wantError string
		permanent bool
	}{
		{
			name: "verified audience withdrawn",
			lose: func(g *gatewayv1alpha1.Gateway) {
				g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
			},
			wantState: store.GatewayDeliveryDeadLettered, wantError: replyDenied,
		},
		{
			name:      "capabilities unobserved",
			lose:      func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedCapabilities = nil },
			wantState: store.GatewayDeliveryDeadLettered, wantError: replyDenied,
		},
		{
			name:      "contract version unverified",
			lose:      func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedCapabilities.ContractVersion = "unverified" },
			wantState: store.GatewayDeliveryRetryScheduled, wantError: replyDenied,
		},
		{
			name: "reply gate removed",
			lose: func(g *gatewayv1alpha1.Gateway) {
				g.Spec.ReplyGate = ""
				g.Generation++
				g.Status.ObservedGeneration = g.Generation
				g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
			},
			wantState: store.GatewayDeliveryDeadLettered, wantError: "Gateway generation changed", permanent: true,
		},
	} {
		for _, accepted := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: "/not accepted", true: "/accepted"}[accepted], func(t *testing.T) {
				ctx := t.Context()
				restart, f, _ := newRoomRestartFixture(t)
				room := &audienceTestAdapter{
					pinned:     []string{"user-1", "user-2"},
					members:    []string{"user-1", "user-2"},
					rejectNext: !accepted,
					receipts:   map[string]protocol.DeliveryResponse{},
				}
				wantSends := 0
				if accepted {
					wantSends = 1
				}
				observed := &gatewayv1alpha1.Gateway{}
				require.NoError(t, f.service.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "chat"}, observed))
				id := f.queue(t, protocol.DeliveryKindMessage)

				var expired error
				f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					response, err := room.RoundTrip(request)
					if err != nil {
						return nil, err
					}
					<-request.Context().Done()
					expired = request.Context().Err()
					return nil, errors.Join(expired, response.Body.Close())
				})}
				deliveryTimeout := f.service.Config.DeliveryTimeout
				f.service.Config.DeliveryTimeout = 50 * time.Millisecond
				row := restart.attempt(t, id)
				require.ErrorIs(t, expired, context.DeadlineExceeded)
				require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
				require.Equal(t, "adapter request failed", row.LastError)
				require.Empty(t, row.ProviderMessageID)
				require.Len(t, room.requests, 1)
				require.Len(t, room.sends, wantSends)

				f.service.Config.DeliveryTimeout = deliveryTimeout
				restart.adapterClient = &http.Client{Transport: room}
				restart.restart(t)
				f.service = f.mount(t, f.link)
				room.join()
				updateMessageGateway(t, f.service, tt.lose)

				row = restart.attempt(t, id)
				require.Equal(t, tt.wantState, row.State)
				require.Equal(t, tt.wantError, row.LastError)
				require.Equal(t, 2, row.AttemptCount)
				require.Empty(t, row.ProviderMessageID)
				require.Len(t, room.requests, 1)
				require.Equal(t, 1, room.checks)

				_, err := f.service.EnqueueTaskMessage(
					ctx, f.task.Namespace, f.task.Name, string(f.task.UID), "fallback", explicitRepliesPrivateResult,
				)
				require.Error(t, err)
				require.NoError(t, f.db.SaveResult(ctx, f.task.Namespace, f.task.Name, []byte(explicitRepliesPrivateResult)))
				f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
				require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
				require.NoError(t, f.service.ProjectTerminals(ctx))
				restart.requireSuppressedFinal(t)
				require.Empty(t, restart.session(t).ActiveTaskUID)

				wantState, wantError, wantProvider := store.GatewayDeliveryDeadLettered, audienceTestUnconfirmed, ""
				wantRequests, wantChecks := 2, 2
				if accepted {
					wantState, wantError, wantProvider = store.GatewayDeliveryDelivered, "", "room:"+id
					wantChecks = 1
				}
				if tt.permanent {
					wantState, wantError, wantProvider = tt.wantState, tt.wantError, ""
					wantRequests, wantChecks = 1, 1
				} else {
					updateMessageGateway(t, f.service, func(g *gatewayv1alpha1.Gateway) {
						g.Status.ObservedCapabilities = observed.Status.ObservedCapabilities
					})
				}
				if row.State == store.GatewayDeliveryDeadLettered {
					retried, err := f.service.RetryDelivery(ctx, "default", id)
					require.NoError(t, err)
					require.Equal(t, id, retried.ID)
				}
				row = restart.attempt(t, id)
				require.Equal(t, wantState, row.State)
				require.Equal(t, wantError, row.LastError)
				require.Equal(t, wantProvider, row.ProviderMessageID)
				require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)

				rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
				require.NoError(t, err)
				require.Equal(t, []store.GatewayDelivery{*row}, rows)
				require.Len(t, room.requests, wantRequests)
				require.Equal(t, wantChecks, room.checks)
				require.Len(t, room.sends, wantSends)
				require.Empty(t, f.adapter.Deliveries())
				for _, request := range room.requests {
					require.Equal(t, room.requests[0], request)
				}
				require.Equal(t, id, room.requests[0].DeliveryID)
				require.Equal(t, id, room.requests[0].IdempotencyID)
				require.Equal(t, "checked update", room.requests[0].Text)
				require.Equal(t, checkedDeliveryTestGateValue, room.requests[0].Metadata[checkedDeliveryTestGateKey])
				encoded, err := json.Marshal([]any{rows, room.requests})
				require.NoError(t, err)
				require.NotContains(t, string(encoded), explicitRepliesPrivateResult)
			})
		}
	}
}

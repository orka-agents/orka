package sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func TestFrozenEmptyToolPolicyCrossesTheWire(t *testing.T) {
	ctx := t.Context()
	s := setupTestStore(t)
	dataset := advanceTestEpoch(t, s, testWriteFence)
	provider := wiretest.State(t, s)
	now := time.Now().UTC()
	event := testGatewayEvent(now, "wire-deny-all")

	admission := storagev1.GatewayEventAdmission{Event: event, AppendUserMessage: true, PendingLimit: 100}
	admitCtx, _ := testEnvelope(t, ctx, dataset, "AdmitGatewayEvent", now, admission)
	_, created, err := provider.AdmitGatewayEvent(admitCtx, admission)
	require.NoError(t, err)
	require.True(t, created)
	claimCtx, _ := testEnvelope(t, ctx, dataset, "ClaimNextGatewayEvent", now, event.Namespace, "owner", now, time.Minute)
	_, err = provider.ClaimNextGatewayEvent(claimCtx, event.Namespace, "owner", now, time.Minute)
	require.NoError(t, err)

	freeze := func(allowedTools []string) (*storagev1.GatewayEvent, error) {
		freezeCtx, _ := testEnvelope(t, ctx, dataset, "FreezeGatewayEventTaskRuntimeAllowedTools",
			now, event.Namespace, event.ID, "owner", allowedTools, now)
		return provider.FreezeGatewayEventTaskRuntimeAllowedTools(freezeCtx, event.Namespace, event.ID, "owner", allowedTools, now)
	}
	frozen, err := freeze([]string{})
	require.NoError(t, err)
	require.True(t, frozen.TaskPolicyFrozen)
	require.Empty(t, frozen.TaskAllowedTools)
	_, err = freeze([]string{})
	require.NoError(t, err, "freezing the same empty policy again is accepted")
	_, err = freeze([]string{"tool"})
	require.ErrorIs(t, err, storagev1.ErrConflict, "the first frozen tool policy wins")

	stored, err := provider.GetGatewayEvent(ctx, event.Namespace, event.ID)
	require.NoError(t, err)
	require.True(t, stored.TaskPolicyFrozen)
	require.Empty(t, stored.TaskAllowedTools)
}

func TestGatewayEventFiltersCrossTheWire(t *testing.T) {
	ctx := t.Context()
	s := setupTestStore(t)
	dataset := advanceTestEpoch(t, s, testWriteFence)
	provider := wiretest.State(t, s)
	now := time.Now().UTC()
	head, next := testGatewayEvent(now, "filter-head"), testGatewayEvent(now.Add(time.Second), "filter-next")
	for _, event := range []storagev1.GatewayEvent{head, next} {
		admission := storagev1.GatewayEventAdmission{Event: event, AppendUserMessage: true, PendingLimit: 100}
		admitCtx, _ := testEnvelope(t, ctx, dataset, "AdmitGatewayEvent", now, admission)
		_, _, err := provider.AdmitGatewayEvent(admitCtx, admission)
		require.NoError(t, err)
	}
	listed := func(filter storagev1.GatewayEventFilter) []string {
		t.Helper()
		overWire, err := provider.ListGatewayEvents(ctx, filter)
		require.NoError(t, err)
		inProcess, err := s.ListGatewayEvents(ctx, filter)
		require.NoError(t, err)
		require.Equal(t, inProcess, overWire)
		ids := make([]string, 0, len(overWire))
		for _, event := range overWire {
			ids = append(ids, event.ID)
		}
		return ids
	}
	headOnly := storagev1.GatewayEventFilter{Namespace: head.Namespace, SessionHeadOnly: true}
	missing := storagev1.GatewayEventFilter{Namespace: head.Namespace, MissingDelivery: true}
	require.Equal(t, []string{head.ID}, listed(headOnly))
	require.Equal(t, []string{next.ID, head.ID}, listed(missing))

	deliveryID := "gdl-" + head.ID
	projection := storagev1.GatewayExpiryProjection{
		EventID: head.ID, Reason: "expired", CompletedAt: now,
		Delivery: storagev1.GatewayDelivery{
			ID: deliveryID, IdempotencyID: deliveryID, Namespace: head.Namespace,
			NamespaceUID: head.NamespaceUID, GatewayUID: head.GatewayUID, GatewayGeneration: head.GatewayGeneration,
			GatewayName: head.GatewayName, BindingName: head.BindingName, EventID: head.ID,
			SessionName: head.SessionName, Kind: "error", AccountID: head.AccountID, ContextID: head.ContextID,
			ReplyTarget: head.ReplyTarget, Text: "expired", ExpiresAt: now.Add(time.Hour),
		},
	}
	expireCtx, _ := testEnvelope(t, ctx, dataset, "ExpireGatewayEventWithDelivery", now, projection)
	_, created, err := provider.ExpireGatewayEventWithDelivery(expireCtx, projection)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, []string{next.ID, head.ID}, listed(headOnly))
	require.Equal(t, []string{next.ID}, listed(missing))
	require.Equal(t, []string{next.ID}, listed(storagev1.GatewayEventFilter{
		Namespace: head.Namespace, SessionHeadOnly: true, MissingDelivery: true,
	}))
}

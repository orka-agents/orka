package storagetest

import (
	"strings"
	"testing"
	"time"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func sizedOutboxProjection(id string, payloadBytes int) *storagev1.OutboxProjection {
	return outboxProjection(id, `"`+strings.Repeat("a", payloadBytes-2)+`"`, controlBaseTime)
}

const claimWorker = "worker-a"

func leasedClaimBytes(projection storagev1.OutboxProjection, fence storagev1.ControllerEpochFence) int {
	projection.State = storagev1.OutboxProjectionDelivering
	projection.LeaseOwner = claimWorker
	projection.ControllerEpochName = fence.Name
	return storagev1.OutboxProjectionClaimBytes(projection)
}

func boundedClaim(fence storagev1.ControllerEpochFence, limit int) storagev1.ClaimOutboxProjectionsRequest {
	return storagev1.ClaimOutboxProjectionsRequest{
		Fence: fence, WorkerID: claimWorker, Limit: limit, LeaseDuration: time.Minute, Now: controlBaseTime,
	}
}

func claimedIDs(projections []storagev1.OutboxProjection) []string {
	ids := make([]string, 0, len(projections))
	for _, projection := range projections {
		ids = append(ids, projection.ID)
	}
	return ids
}

func runOutboxClaimBounds(t *testing.T, newProvider StateFactory) {
	t.Run("an oversize payload is refused on enqueue", func(t *testing.T) {
		provider := newProvider(t)
		fence := syncEpoch(t, provider, 1, "owner-a")
		_, err := provider.EnqueueOutboxProjectionRecord(t.Context(),
			sizedOutboxProjection("too-large", storagev1.MaxOutboxPayloadBytes+1), fence)
		require.ErrorIs(t, err, storagev1.ErrTooLarge)
		_, err = provider.GetOutboxProjection(t.Context(), "too-large")
		require.ErrorIs(t, err, storagev1.ErrNotFound, "a refused enqueue stores nothing")
		requireBacklog(t, provider, 0)

		largest, err := provider.EnqueueOutboxProjectionRecord(t.Context(),
			sizedOutboxProjection("largest", storagev1.MaxOutboxPayloadBytes), fence)
		require.NoError(t, err, "a payload of exactly the limit is stored")
		require.Len(t, largest.Payload, storagev1.MaxOutboxPayloadBytes)
	})

	t.Run("a claim limit outside 1 to MaxOutboxClaim is refused", func(t *testing.T) {
		provider := newProvider(t)
		fence := syncEpoch(t, provider, 1, "owner-a")
		_, err := provider.EnqueueOutboxProjectionRecord(t.Context(), outboxProjection("due", `{"n":1}`, controlBaseTime), fence)
		require.NoError(t, err)
		for _, limit := range []int{-1, storagev1.MaxOutboxClaim + 1} {
			_, err := provider.ClaimOutboxProjectionRecords(t.Context(), boundedClaim(fence, limit))
			require.ErrorIs(t, err, storagev1.ErrValidation, "limit %d", limit)
		}
		stored, err := provider.GetOutboxProjection(t.Context(), "due")
		require.NoError(t, err)
		require.Equal(t, storagev1.OutboxProjectionPending, stored.State, "a refused claim leases nothing")

		claimed, err := provider.ClaimOutboxProjectionRecords(t.Context(), boundedClaim(fence, 0))
		require.NoError(t, err, "a zero limit selects MaxOutboxClaim")
		require.Equal(t, []string{"due"}, claimedIDs(claimed))
	})

	t.Run("a claim stops at its byte budget and a maximal record is claimed alone", func(t *testing.T) {
		for _, over := range []int{0, 1} {
			provider := newProvider(t)
			fence := syncEpoch(t, provider, 1, "owner-a")
			ctx := t.Context()

			first, err := provider.EnqueueOutboxProjectionRecord(ctx, sizedOutboxProjection("a-first", storagev1.MaxOutboxPayloadBytes), fence)
			require.NoError(t, err)
			second, err := provider.EnqueueOutboxProjectionRecord(ctx, sizedOutboxProjection("b-second", storagev1.MaxOutboxPayloadBytes), fence)
			require.NoError(t, err)
			used := leasedClaimBytes(*first, fence) + leasedClaimBytes(*second, fence)
			probe := sizedOutboxProjection("c-third", 2)
			probe.State = storagev1.OutboxProjectionPending
			probe.ControllerEpochName = fence.Name
			overhead := leasedClaimBytes(*probe, fence) - 2
			thirdPayload := storagev1.MaxOutboxClaimBytes - used - overhead + over
			require.LessOrEqual(t, thirdPayload, storagev1.MaxOutboxPayloadBytes)
			third, err := provider.EnqueueOutboxProjectionRecord(ctx, sizedOutboxProjection("c-third", thirdPayload), fence)
			require.NoError(t, err)
			require.Equal(t, storagev1.MaxOutboxClaimBytes+over, used+leasedClaimBytes(*third, fence))

			claimed, err := provider.ClaimOutboxProjectionRecords(ctx, boundedClaim(fence, 10))
			require.NoError(t, err)
			if over == 0 {
				require.Equal(t, []string{"a-first", "b-second", "c-third"}, claimedIDs(claimed), "a claim of exactly the budget fits")
				continue
			}
			require.Equal(t, []string{"a-first", "b-second"}, claimedIDs(claimed), "the claim stops before the record past the budget")
			stored, err := provider.GetOutboxProjection(ctx, "c-third")
			require.NoError(t, err)
			require.Equal(t, storagev1.OutboxProjectionPending, stored.State, "a record past the budget is not leased")

			next, err := provider.ClaimOutboxProjectionRecords(ctx, boundedClaim(fence, 10))
			require.NoError(t, err)
			require.Equal(t, []string{"c-third"}, claimedIDs(next), "the next claim takes the remaining record")
		}

		provider := newProvider(t)
		fence := syncEpoch(t, provider, 1, "owner-a")
		maximal := sizedOutboxProjection("maximal", storagev1.MaxOutboxPayloadBytes)
		maximal.ID = strings.Repeat("m", storagev1.MaxControlIdentifierBytes)
		maximal.AggregateID = strings.Repeat("g", storagev1.MaxControlIdentifierBytes)
		_, err := provider.EnqueueOutboxProjectionRecord(t.Context(), maximal, fence)
		require.NoError(t, err)
		claimed, err := provider.ClaimOutboxProjectionRecords(t.Context(), boundedClaim(fence, 1))
		require.NoError(t, err)
		require.Len(t, claimed, 1, "a record at every bound is still claimable")
		require.Equal(t, maximal.Payload, claimed[0].Payload)
	})
}

package v1

import (
	"context"
)

const MaxOutboxPayloadBytes = maxControlPayloadBytes

const MaxOutboxClaim = 500

const MaxOutboxClaimBytes = 12 << 20

const MaxControlReasonBytes = maxControlReasonBytes

func OutboxClaimLimit(limit int) (int, error) {
	switch {
	case limit == 0:
		return MaxOutboxClaim, nil
	case limit < 0 || limit > MaxOutboxClaim:
		return 0, ValidationErrorf("outbox claim limit must be between 1 and %d", MaxOutboxClaim)
	default:
		return limit, nil
	}
}

func OutboxProjectionClaimBytes(projection OutboxProjection) int {
	return len(projection.Payload) + len(projection.LastError) + len(projection.ID) +
		len(projection.AggregateKind) + len(projection.AggregateID) + len(projection.ProjectionKind) +
		len(projection.PayloadDigest) + len(projection.State) + len(projection.LeaseOwner) +
		len(projection.DeliveryDigest) + len(projection.LastOperationID) + len(projection.LastOperationDigest) +
		len(projection.ControllerEpochName)
}

type OutboxPersistenceStore interface {
	EnqueueOutboxProjectionRecord(ctx context.Context, projection *OutboxProjection, fence ControllerEpochFence) (*OutboxProjection, error)
	GetOutboxProjection(ctx context.Context, id string) (*OutboxProjection, error)
	ClaimOutboxProjectionRecords(ctx context.Context, request ClaimOutboxProjectionsRequest) ([]OutboxProjection, error)
	CompleteOutboxProjectionRecord(ctx context.Context, request CompleteOutboxProjectionRequest) (*OutboxProjection, error)
}

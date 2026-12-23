package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/orka-agents/orka/internal/store"
)

const (
	gatewayDeliverySuppressedMetadataKey = "deliverySuppressed"
	gatewayDeliverySuppressedValue       = "true"
)

func validateGatewayTerminalSuppression(event *store.GatewayEvent, projection *store.GatewayTerminalProjection) error {
	final := projection.Delivery.Kind == gatewayDeliveryKindFinal
	if projection.SuppressDelivery {
		if !event.ExplicitRepliesOnly {
			return store.ValidationErrorf("gateway terminal projection cannot suppress delivery for an event that is not pinned to explicit replies")
		}
		if !final {
			return store.ValidationErrorf("gateway terminal projection can suppress only a successful result")
		}
		return nil
	}
	if final && event.ExplicitRepliesOnly {
		return store.ConflictErrorf("gateway event is pinned to explicit replies, so its result cannot be delivered")
	}
	return nil
}

func replayGatewayTerminalTx(
	ctx context.Context, tx *sql.Tx, event *store.GatewayEvent, projection *store.GatewayTerminalProjection,
) (*store.GatewayDelivery, error) {
	if projection.SuppressDelivery {
		if event.DeliveryID != "" {
			return nil, store.ErrDuplicateMismatch
		}
		return nil, checkSuppressedGatewayMessageTx(ctx, tx, event, &projection.Message)
	}
	if event.ExplicitRepliesOnly && event.DeliveryID == "" {
		return nil, store.ErrDuplicateMismatch
	}
	return getGatewayDeliveryByEventQuery(ctx, tx, event.Namespace, event.ID)
}

func suppressedGatewayMessageMetadata(metadata map[string]string) map[string]string {
	suppressed := cloneStringMap(metadata)
	delete(suppressed, "deliveryId")
	delete(suppressed, "providerMessageId")
	suppressed[gatewayDeliverySuppressedMetadataKey] = gatewayDeliverySuppressedValue
	return suppressed
}

func checkSuppressedGatewayMessageTx(
	ctx context.Context, tx *sql.Tx, event *store.GatewayEvent, message *store.SessionMessage,
) error {
	var role, content, metadataJSON string
	err := tx.QueryRowContext(ctx, `SELECT role, content, metadata_json FROM session_messages
		WHERE namespace = ? AND session_name = ? AND message_id = ?`,
		event.Namespace, event.SessionName, message.ID,
	).Scan(&role, &content, &metadataJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrDuplicateMismatch
	}
	if err != nil {
		return err
	}
	metadata := map[string]string{}
	if err := unmarshalStringMap(metadataJSON, &metadata); err != nil {
		return err
	}
	if role != message.Role || content != message.Content ||
		metadata[gatewayDeliverySuppressedMetadataKey] != gatewayDeliverySuppressedValue {
		return store.ErrDuplicateMismatch
	}
	return nil
}

func refuseHiddenGatewayDeliveryTx(ctx context.Context, tx *sql.Tx, delivery *store.GatewayDelivery) error {
	if delivery.Kind == gatewayDeliveryKindMessage {
		return nil
	}
	var explicitRepliesOnly bool
	var state store.GatewayEventState
	var deliveryID string
	err := tx.QueryRowContext(ctx, `SELECT explicit_replies_only, state, delivery_id FROM gateway_events
		WHERE namespace = ? AND id = ?`, delivery.Namespace, delivery.EventID).Scan(&explicitRepliesOnly, &state, &deliveryID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !explicitRepliesOnly {
		return nil
	}
	if delivery.Kind == gatewayDeliveryKindFinal {
		return store.ConflictErrorf("gateway event is pinned to explicit replies, so its result cannot be delivered")
	}
	if state == store.GatewayEventCompleted && deliveryID == "" {
		return store.ConflictErrorf("gateway event completed without a terminal delivery")
	}
	return nil
}

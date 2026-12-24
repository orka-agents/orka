package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

const (
	gatewayRoomSenderPendingLimit = 2
	gatewayRoomSenderWindowLimit  = 12
	gatewayRoomSenderWindow       = 5 * time.Minute
)

func enforceGatewayRoomSenderLimitsTx(
	ctx context.Context,
	tx *sql.Tx,
	event *store.GatewayEvent,
	appendUserMessage bool,
	now time.Time,
) error {
	if !appendUserMessage || event.RoomLinkDigest == "" {
		return nil
	}
	var pending, admitted int
	if err := tx.QueryRowContext(ctx, `SELECT
			COUNT(CASE WHEN state IN (?, ?, ?, ?) THEN 1 END),
			COUNT(CASE WHEN created_at > ? THEN 1 END)
		FROM gateway_events
		WHERE namespace = ? AND gateway_uid = ? AND account_id = ? AND context_id = ? AND sender_id = ?
		  AND transcript_order > 0`,
		store.GatewayEventAccepted, store.GatewayEventQueued,
		store.GatewayEventDispatching, store.GatewayEventTaskCreated,
		now.UTC().Add(-gatewayRoomSenderWindow),
		event.Namespace, event.GatewayUID, event.AccountID, event.ContextID, event.SenderID,
	).Scan(&pending, &admitted); err != nil {
		return err
	}
	if pending >= gatewayRoomSenderPendingLimit || admitted >= gatewayRoomSenderWindowLimit {
		return store.ErrCapacity
	}
	return nil
}

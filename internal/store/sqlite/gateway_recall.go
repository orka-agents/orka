package sqlite

import (
	"context"
	"slices"

	"github.com/orka-agents/orka/internal/store"
)

const (
	gatewayEventSourceType         = "gateway-event"
	gatewayPostedMessageSourceType = "gateway-delivery"
)

const gatewayPostedMessagesSQL = `SELECT delivery.id, delivery.event_id, delivery.text, delivery.delivered_at
	FROM gateway_events cutoff
	CROSS JOIN gateway_events event ON event.namespace = cutoff.namespace AND event.session_name = cutoff.session_name
	  AND event.room_link_digest = cutoff.room_link_digest
	CROSS JOIN gateway_deliveries delivery ON delivery.namespace = event.namespace AND delivery.event_id = event.id
	WHERE cutoff.namespace = ? AND cutoff.session_name = ? AND cutoff.id = ? AND cutoff.transcript_order = ?
	  AND cutoff.explicit_replies_only = 1 AND cutoff.room_link_digest <> ''
	  AND event.transcript_order BETWEEN ? AND ? AND event.explicit_replies_only = 1
	  AND delivery.session_name = event.session_name AND delivery.kind = ? AND delivery.state = ?
	  AND delivery.delivered_at IS NOT NULL
	ORDER BY event.transcript_order DESC, delivery.created_at DESC, delivery.id DESC LIMIT ?`

func loadConversationFrom(
	ctx context.Context,
	q taskDataExecutor,
	namespace, name string,
	throughOrder int64,
	maxMessages int,
) ([]store.SessionMessage, error) {
	messages, err := loadTranscriptFrom(ctx, q, namespace, name, throughOrder, maxMessages)
	if err != nil {
		return nil, err
	}
	if throughOrder <= 0 || len(messages) == 0 {
		return messages, nil
	}
	cutoff := messages[len(messages)-1]
	if cutoff.Order != throughOrder || !isGatewayUserMessage(&cutoff) {
		return messages, nil
	}
	var firstOrder, lastOrder int64
	for i := range messages {
		if !gatewayQuestionBefore(&messages[i], throughOrder) {
			continue
		}
		if firstOrder == 0 {
			firstOrder = messages[i].Order
		}
		lastOrder = messages[i].Order
	}
	if firstOrder == 0 {
		return messages, nil
	}
	posted, err := loadGatewayPostedMessages(ctx, q, namespace, name, &cutoff, firstOrder, lastOrder, maxMessages)
	if err != nil || len(posted) == 0 {
		return messages, err
	}
	conversation := make([]store.SessionMessage, 0, len(messages)+len(posted))
	for i := range messages {
		conversation = append(conversation, messages[i])
		if !gatewayQuestionBefore(&messages[i], throughOrder) {
			continue
		}
		for _, post := range posted[messages[i].SourceRef] {
			post.Order = messages[i].Order + 1
			conversation = append(conversation, post)
		}
	}
	if maxMessages > 0 && len(conversation) > maxMessages {
		conversation = conversation[len(conversation)-maxMessages:]
	}
	return conversation, nil
}

func isGatewayUserMessage(message *store.SessionMessage) bool {
	return message.Role == "user" && message.SourceType == gatewayEventSourceType && message.Order > 0 &&
		message.ID == gatewayUserMessageID(message.SourceRef)
}

func gatewayQuestionBefore(message *store.SessionMessage, throughOrder int64) bool {
	return isGatewayUserMessage(message) && message.Order < throughOrder
}

func loadGatewayPostedMessages(
	ctx context.Context,
	q taskDataExecutor,
	namespace, name string,
	cutoff *store.SessionMessage,
	firstOrder, lastOrder int64,
	maxMessages int,
) (posted map[string][]store.SessionMessage, err error) {
	limit := maxMessages
	if limit <= 0 {
		limit = -1
	}
	rows, err := q.QueryContext(ctx, gatewayPostedMessagesSQL,
		namespace, name, cutoff.SourceRef, cutoff.Order, firstOrder, lastOrder,
		gatewayDeliveryKindMessage, store.GatewayDeliveryDelivered, limit)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			posted, err = nil, closeErr
		}
	}()
	posted = map[string][]store.SessionMessage{}
	for rows.Next() {
		post := store.SessionMessage{Role: "assistant", SourceType: gatewayPostedMessageSourceType}
		var eventID string
		if err := rows.Scan(&post.SourceRef, &eventID, &post.Content, &post.Timestamp); err != nil {
			return nil, err
		}
		post.ID = "gateway:" + eventID + ":message:" + post.SourceRef
		posted[eventID] = append(posted[eventID], post)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, posts := range posted {
		slices.Reverse(posts)
	}
	return posted, nil
}

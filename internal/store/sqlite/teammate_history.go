package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const teammateHistoryMembership = ` FROM teammate_messages m JOIN teammate_entries e
	ON e.namespace = m.namespace AND e.teammate_uid = m.teammate_uid AND e.entry_id = m.entry_id
	WHERE m.namespace = ?1 AND m.teammate_uid = ?2 AND (m.message_id = ?3 OR (
		e.state = 'Completed' AND e.completed_sequence <= ?4 AND e.outcome IN ('Succeeded', 'Failed', 'Interrupted')))`

func validateTeammateHistoryRequest(request storagev1.TeammateTurnRequest) error {
	if request.PageSize < 0 || request.PageSize > teammateMaxPageMessages {
		return store.ValidationErrorf("teammate history page size must be between 1 and %d", teammateMaxPageMessages)
	}
	if request.Outcome != "" || request.SoulDigest != "" || request.CharterDigest != "" || request.LeaseDuration != 0 {
		return store.ValidationErrorf("teammate history accepts only turn metadata and a page")
	}
	if err := store.ValidateControlIdentifier("teammate Task name", request.TaskName); err != nil {
		return err
	}
	if err := store.ValidateControlIdentifier("teammate Task UID", request.TaskUID); err != nil {
		return err
	}
	if err := store.ValidateControlIdentifier("teammate attempt ID", request.AttemptID); err != nil {
		return err
	}
	if request.After == "" {
		return nil
	}
	return store.ValidateControlIdentifier("teammate history cursor", request.After)
}

func (e teammateEntry) requireReadable(
	claim teammateClaimRecord, request storagev1.TeammateTurnRequest, now time.Time,
) error {
	if err := e.matches(request); err != nil {
		return err
	}
	if e.state != teammateEntryRunning {
		return store.ConflictErrorf("teammate turn has no running attempt")
	}
	if claim.state != teammateClaimHeld || claim.stopGeneration != e.stopGeneration {
		return store.ConflictErrorf("teammate turn has been stopped")
	}
	if now.UnixNano() >= e.leaseUntil {
		return store.ConflictErrorf("teammate turn lease expired")
	}
	return nil
}

func (s *Store) readTeammateHistory(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	limit := request.PageSize
	if limit == 0 {
		limit = teammateDefaultPageMessages
	}
	var turn storagev1.TeammateTurn
	err := s.readSnapshot(ctx, func(q taskDataExecutor) error {
		if err := requireNotDetached(ctx, q); err != nil {
			return err
		}
		if err := requireControllerEpoch(ctx, q, request.Fence); err != nil {
			return err
		}
		t := s.newTeammateTx(q, request.TeammateScope)
		claim, err := t.claim(ctx)
		if err != nil {
			return err
		}
		if err := claim.matches(request.TeammateScope); err != nil {
			return err
		}
		entry, err := t.entry(ctx, request.EntryID)
		if err != nil {
			return err
		}
		if err := entry.requireReadable(claim, request, t.now); err != nil {
			return err
		}
		turn, err = t.history(ctx, entry, request.After, limit)
		return err
	})
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	return turn, nil
}

func (t teammateTx) history(
	ctx context.Context, entry teammateEntry, cursor string, limit int,
) (storagev1.TeammateTurn, error) {
	turn := entry.turn()
	var after int64
	if cursor == "" {
		journal, err := t.journal(ctx, entry)
		if err != nil {
			return storagev1.TeammateTurn{}, err
		}
		if journal != nil {
			turn.Messages = append(turn.Messages, *journal)
		}
	} else {
		err := t.queryRow(ctx, `SELECT m.message_order`+teammateHistoryMembership+` AND m.message_id = ?5`,
			entry.inputID, entry.replayBoundary, cursor).Scan(&after)
		if errors.Is(err, sql.ErrNoRows) {
			return storagev1.TeammateTurn{}, storagev1.ErrTeammateCursorExpired
		}
		if err != nil {
			return storagev1.TeammateTurn{}, fmt.Errorf("read teammate history cursor: %w", err)
		}
	}
	messages, next, err := t.historyPage(ctx, entry, after, limit)
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	turn.Messages, turn.Next = append(turn.Messages, messages...), next
	return turn, nil
}

func (t teammateTx) historyPage(
	ctx context.Context, entry teammateEntry, after int64, limit int,
) ([]storagev1.TeammateMessage, string, error) {
	rows, err := t.queryRows(ctx, `SELECT m.message_id, m.entry_id, m.message_order, m.epoch, m.kind, m.role, m.body, m.created_at_ns`+
		teammateHistoryMembership+` AND m.message_order > ?5 ORDER BY m.message_order LIMIT ?6`,
		entry.inputID, entry.replayBoundary, after, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("read teammate history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var messages []storagev1.TeammateMessage
	size := 0
	for rows.Next() {
		var message storagev1.TeammateMessage
		var createdAt int64
		if err := rows.Scan(&message.ID, &message.EntryID, &message.Order, &message.Epoch, &message.Kind, &message.Role,
			&message.Text, &createdAt); err != nil {
			return nil, "", fmt.Errorf("scan teammate history: %w", err)
		}
		size += len(message.Text)
		if count := len(messages); count == limit || count > 0 && size > teammateMaxPageBytes {
			return messages, messages[count-1].ID, nil
		}
		message.CreatedAt = time.Unix(0, createdAt).UTC()
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate teammate history: %w", err)
	}
	return messages, "", nil
}

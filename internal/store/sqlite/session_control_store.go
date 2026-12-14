package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/orka-agents/orka/internal/store"
)

const (
	sessionTurnAggregateKind     = "SessionTurn"
	sessionTurnRoleAssistant     = "assistant"
	sessionTurnRoleOutcomeMarker = "system"
	sessionControlFieldNamespace = "session namespace"
	sessionControlFieldName      = "session name"
	sessionControlFieldUID       = "session UID"
)

func (s *Store) GetSessionTurn(ctx context.Context, id string) (*store.SessionTurn, error) {
	id = strings.TrimSpace(id)
	if err := store.ValidateControlIdentifier("session turn ID", id); err != nil {
		return nil, err
	}
	turn, err := getSessionTurn(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	return &turn, nil
}

func getSessionTurn(ctx context.Context, q controlQueryRower, id string) (store.SessionTurn, error) {
	var turn store.SessionTurn
	var receiptJSON []byte
	var finalizedAt, projectionAvailableAt sql.NullTime
	var nativeDigest sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT id, session_uid, lease_generation, task_uid, attempt, prompt_id, prompt_attempt_id,
		        request_digest, user_prompt, state, terminal_kind, terminal_content, finalization_digest,
		        publication_id, publication_receipt, projection_id, projection_kind, projection_digest,
		        projection_available_at, controller_epoch_name, controller_epoch,
		        version, created_at, finalized_at, updated_at,
		        (SELECT capture_digest FROM native_session_finalizations WHERE turn_id = session_turns.id)
		 FROM session_turns WHERE id = ?`, id,
	).Scan(
		&turn.ID, &turn.Key.SessionUID, &turn.Key.LeaseGeneration, &turn.Key.TaskUID,
		&turn.Key.Attempt, &turn.Key.PromptID, &turn.PromptAttemptID, &turn.RequestDigest,
		&turn.UserPrompt, &turn.State, &turn.TerminalKind, &turn.TerminalContent,
		&turn.FinalizationDigest, &turn.PublicationID, &receiptJSON, &turn.ProjectionID,
		&turn.ProjectionKind, &turn.ProjectionDigest, &projectionAvailableAt, &turn.ControllerEpochName,
		&turn.ControllerEpoch, &turn.Version, &turn.CreatedAt, &finalizedAt, &turn.UpdatedAt, &nativeDigest,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.SessionTurn{}, store.ErrNotFound
	}
	if err != nil {
		return store.SessionTurn{}, fmt.Errorf("get session turn: %w", err)
	}
	if controlJSONPresent(receiptJSON) {
		turn.PublicationReceipt = &store.PublicationReceipt{}
		if err := unmarshalOptionalControlJSON(receiptJSON, turn.PublicationReceipt); err != nil {
			return store.SessionTurn{}, fmt.Errorf("decode session turn publication receipt: %w", err)
		}
	}
	if finalizedAt.Valid {
		value := finalizedAt.Time
		turn.FinalizedAt = &value
	}
	if projectionAvailableAt.Valid {
		turn.ProjectionAvailableAt = projectionAvailableAt.Time
	}
	turn.NativeSessionDigest = nativeDigest.String
	return turn, nil
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/orka-agents/orka/internal/store"
)

func resolveGatewaySessionNameTx(ctx context.Context, tx *sql.Tx, event *store.GatewayEvent) (string, error) {
	name := event.SessionName
	for {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM session_cleanup_intents WHERE namespace = ? AND session_name = ?
		)`, event.Namespace, name).Scan(&pending); err != nil {
			return "", err
		}
		if pending {
			return "", store.ErrGatewaySessionCleanupPending
		}

		completion, err := getSessionCleanupCompletionTx(ctx, tx, event.Namespace, name)
		if errors.Is(err, store.ErrNotFound) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
		operationID, operationDigest := store.GatewaySessionCleanupOperation(
			event.Namespace, name, completion.SessionUID, event.GatewayUID, event.BindingUID,
		)
		if completion.OperationID != operationID || completion.OperationDigest != operationDigest {
			return "", store.ConflictErrorf("session %s/%s was reclaimed by another owner or cleanup operation", event.Namespace, name)
		}
		var sessionExists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM sessions WHERE namespace = ? AND name = ?
		)`, event.Namespace, name).Scan(&sessionExists); err != nil {
			return "", err
		}
		if sessionExists {
			return "", store.ConflictErrorf("reclaimed Gateway session %s/%s still exists", event.Namespace, name)
		}
		name = store.GatewaySessionSuccessorName(event.Namespace, event.SessionName, completion.OperationDigest)
	}
}

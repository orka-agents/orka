package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

const (
	defaultOutboxClaimLimit = 50
	maxOutboxClaimLimit     = 500
)

type controlQueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func requireControllerEpoch(ctx context.Context, q controlQueryRower, fence store.ControllerEpochFence) error {
	fence, err := store.NormalizeEpochFence(fence)
	if err != nil {
		return err
	}
	var epoch int64
	var holder string
	err = q.QueryRowContext(ctx,
		`SELECT epoch, holder_id FROM controller_epochs WHERE name = ?`,
		fence.Name,
	).Scan(&epoch, &holder)
	if errors.Is(err, sql.ErrNoRows) {
		return store.FencedErrorf("controller epoch %q does not exist", fence.Name)
	}
	if err != nil {
		return err
	}
	if epoch != fence.Epoch || holder != fence.HolderID {
		return store.FencedErrorf("controller epoch fence %s/%d/%s does not match current %d/%s", fence.Name, fence.Epoch, fence.HolderID, epoch, holder)
	}
	return nil
}

func marshalOptionalControlJSON(value any) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if reflected.IsNil() {
			return nil, nil
		}
	default:
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func unmarshalOptionalControlJSON(data []byte, value any) error {
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, value)
}

func controlJSONPresent(data []byte) bool {
	trimmed := strings.TrimSpace(string(data))
	return trimmed != "" && trimmed != "null"
}

func rowsAffectedExactlyOne(result sql.Result, what string) error {
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return store.ConflictErrorf("stale %s mutation", what)
	}
	return nil
}

func nullTimeValue(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}

var _ store.DurableControlStore = (*Store)(nil)

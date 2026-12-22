package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateKindEvent    = "event"
	teammateChannelEvent = "event"
)

func validateTeammateEvent(input storagev1.TeammateInput) error {
	if err := store.ValidateControlIdentifier("teammate event key", input.Key); err != nil {
		return err
	}
	if strings.TrimSpace(input.Text) == "" {
		return store.ValidationErrorf("teammate event text is required")
	}
	if input.EventActiveUntil.IsZero() {
		return store.ValidationErrorf("teammate event requires a subscription expiry")
	}
	if !input.ScheduledAt.IsZero() {
		return store.ValidationErrorf("teammate event must not name a schedule time")
	}
	return nil
}

func (t teammateTx) admitEvent(ctx context.Context, claim teammateClaimRecord, activeUntil time.Time) error {
	if !t.now.Before(activeUntil) {
		return store.ConflictErrorf("teammate event subscription expired")
	}
	if claim.state == teammateClaimSuspended {
		return store.ConflictErrorf("teammate is suspended")
	}
	refused, err := t.wakePressure(ctx, claim)
	if err != nil {
		return err
	}
	switch refused {
	case "":
		return nil
	case teammateSkippedWaiting:
		return fmt.Errorf("%w: a teammate wake is already waiting", store.ErrCapacity)
	default:
		return fmt.Errorf("%w: teammate wake limit reached", store.ErrCapacity)
	}
}

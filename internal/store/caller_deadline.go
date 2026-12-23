package store

import (
	"context"
	"time"
)

type strictCallerDeadlineKey struct{}

func WithStrictCallerDeadline(ctx context.Context) context.Context {
	return context.WithValue(ctx, strictCallerDeadlineKey{}, true)
}

func StrictCallerDeadline(ctx context.Context) bool {
	strict, _ := ctx.Value(strictCallerDeadlineKey{}).(bool)
	return strict
}

func CallerDeadlineError(ctx context.Context) error {
	if !StrictCallerDeadline(ctx) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

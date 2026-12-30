package workspace

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSubstrateControlErrorClassifiesEveryHandledCode(t *testing.T) {
	t.Parallel()
	if err := substrateControlError("get actor", nil); err != nil {
		t.Fatalf("substrateControlError(nil) = %v", err)
	}
	for name, tc := range map[string]struct {
		err       error
		kind      ErrorKind
		retryable bool
	}{
		"not found":           {status.Error(codes.NotFound, "gone"), ErrorKindNotFound, false},
		"already exists":      {status.Error(codes.AlreadyExists, "taken"), ErrorKindAlreadyExists, false},
		"invalid argument":    {status.Error(codes.InvalidArgument, "bad"), ErrorKindInvalidArgument, false},
		"failed precondition": {status.Error(codes.FailedPrecondition, "busy"), ErrorKindFailedPrecondition, false},
		"deadline exceeded":   {status.Error(codes.DeadlineExceeded, "slow"), ErrorKindTimeout, true},
		"canceled":            {status.Error(codes.Canceled, "stopped"), ErrorKindCanceled, true},
		"unavailable":         {status.Error(codes.Unavailable, "down"), ErrorKindUnknown, true},
		"context deadline":    {context.DeadlineExceeded, ErrorKindTimeout, true},
		"context canceled":    {context.Canceled, ErrorKindCanceled, true},
		"not a gRPC status":   {errors.New("broken pipe"), ErrorKindUnknown, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := substrateControlError("get actor", tc.err)
			classified, ok := errors.AsType[*Error](err)
			if !ok || !IsKind(err, tc.kind) || classified.Retryable != tc.retryable || !errors.Is(err, tc.err) {
				t.Fatalf("substrateControlError() = %#v, want kind %q, retryable %t and the original cause", err, tc.kind, tc.retryable)
			}
		})
	}
}

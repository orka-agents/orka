package publisher

import (
	"context"
	"errors"
	"testing"
)

func TestVerifyCancelledOnTheLastAttemptCanBeRepeated(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	publisher := newTestPublisher(t)
	absent := RemoteRef{Absent: true}
	prepared, err := publisher.Prepare(t.Context(), fixture.prepareRequest("publication-verify-cancel", "prepare", absent))
	if err != nil {
		t.Fatal(err)
	}
	claim := branchClaim(fixture.target, absent)
	if _, err := publisher.Publish(t.Context(), publishRequest(prepared, "publish", claim)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	publisher.observeFault = func(ctx context.Context, _ Repository, _ string) error {
		cancel()
		return ctx.Err()
	}
	request := verifyRequest(prepared, "verify", claim)
	if _, err := publisher.Verify(ctx, request); !errors.Is(err, context.Canceled) || errors.Is(err, ErrVerificationUnknown) {
		t.Fatalf("cancelled Verify error = %v, want only the cancellation", err)
	}
	publisher.observeFault = nil
	receipt, err := publisher.Verify(t.Context(), request)
	if err != nil || receipt.Outcome != VerifiedExact {
		t.Fatalf("repeated Verify = %#v, %v; want the published commit verified", receipt, err)
	}
}

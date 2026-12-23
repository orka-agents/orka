package controller

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

const testBrokeredEffectCommittedResult = "committed"

func TestRunACPExternalEffectWithRetryRetainsLeaseAcrossTransientFailure(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-retry.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.prepare", Namespace: "default", AggregateID: "task-1", OperationID: "workspace-prepare-prompt-1",
	}
	request := map[string]string{"source": "immutable"}
	attempts := 0

	result, err := runACPExternalEffectWithRetryPolicy(
		context.Background(), dispatcher, fence, identity, request, time.Millisecond,
		externalEffectCallTimeout(identity),
		func(context.Context) (string, error) {
			attempts++
			if attempts == 1 {
				return "", &publisherservice.ClientError{
					StatusCode: http.StatusBadGateway,
					Response: publisherservice.ErrorResponse{
						Code: "scm_failure", Message: "Git operation failed", Retryable: true,
					},
				}
			}
			return "prepared", nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "prepared" || attempts != 2 {
		t.Fatalf("retry result = %q after %d attempts, want prepared after 2", result, attempts)
	}
	effectID, err := identity.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	effect, err := controlStore.GetExternalEffect(context.Background(), effectID)
	if err != nil {
		t.Fatal(err)
	}
	if effect.State != store.ExternalEffectSucceeded || effect.Attempts != 1 {
		t.Fatalf("external effect = state %s attempts %d, want Succeeded with one lease claim", effect.State, effect.Attempts)
	}
}

func TestRunACPExternalEffectWithRetryStopsWithinLeaseBudget(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-budget.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.resolve", Namespace: "default", AggregateID: "task-budget", OperationID: "workspace-resolve-budget",
	}
	attempts := 0
	started := time.Now()

	_, err := runACPExternalEffectWithRetryPolicy(
		context.Background(), dispatcher, fence, identity, map[string]string{"source": "immutable"},
		time.Millisecond, 25*time.Millisecond,
		func(context.Context) (string, error) {
			attempts++
			return "", errors.New("publisher response could not be classified")
		},
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retry budget error = %v, want context deadline exceeded", err)
	}
	if attempts < 2 {
		t.Fatalf("retry attempts = %d, want multiple attempts before the budget expired", attempts)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("retry budget expired after %s, want a prompt bounded return", elapsed)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunACPExternalEffectWithRetryRejectsSuccessAfterBudgetExpiry(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-late-success.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.prepare", Namespace: "default", AggregateID: "task-late", OperationID: "workspace-prepare-late",
	}

	result, err := runACPExternalEffectWithRetryPolicy(
		context.Background(), dispatcher, fence, identity, map[string]string{"source": "immutable"},
		time.Millisecond, 5*time.Millisecond,
		func(context.Context) (string, error) {
			time.Sleep(20 * time.Millisecond)
			return "late-success", nil
		},
	)
	if result != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late result = %q, error = %v; want no result and context deadline exceeded", result, err)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

type undeliveredDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c undeliveredDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func TestRunACPExternalEffectWithRetryRejectsSuccessAfterUndeliveredDeadline(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-undelivered-deadline.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.prepare", Namespace: "default", AggregateID: "task-undelivered", OperationID: "workspace-prepare-undelivered",
	}
	ctx := undeliveredDeadlineContext{Context: context.Background(), deadline: time.Now().Add(50 * time.Millisecond)}

	calls := 0
	result, err := runACPExternalEffectWithRetryPolicy(
		ctx, dispatcher, fence, identity, map[string]string{"source": "immutable"},
		time.Millisecond, time.Minute,
		func(callCtx context.Context) (string, error) {
			calls++
			deadline, ok := callCtx.Deadline()
			if !ok {
				t.Fatal("call context has no deadline")
			}
			time.Sleep(time.Until(deadline) + time.Millisecond)
			if err := callCtx.Err(); err != nil {
				t.Fatalf("call context error = %v; want the deadline to pass without cancellation", err)
			}
			return "late-success", nil
		},
	)
	if result != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late result = %q, error = %v; want no result and context deadline exceeded", result, err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d; want 1", calls)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunExternalEffectRejectsSuccessReturnedAfterCallDeadline(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-late-call.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: "default", AggregateID: "session-late", OperationID: "mcp-call-late",
	}
	result, replayed, err := RunExternalEffect(
		context.Background(), controlStore, fence, identity, map[string]string{"call": "custom"},
		time.Millisecond, ExternalEffectRetryable,

		func(context.Context) (string, error) {
			time.Sleep(20 * time.Millisecond)
			return testBrokeredEffectCommittedResult, nil
		})

	if result != "" || replayed || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late call result = %q replayed=%v error = %v; want no result and deadline exceeded", result, replayed, err)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunExternalEffectRejectsSuccessReturnedAfterUndeliveredCallDeadline(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-undelivered-call-deadline.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: "default", AggregateID: "session-undelivered", OperationID: "mcp-call-undelivered",
	}
	ctx := undeliveredDeadlineContext{Context: context.Background(), deadline: time.Now().Add(50 * time.Millisecond)}

	result, replayed, err := RunExternalEffect(
		ctx, controlStore, fence, identity, map[string]string{"call": "custom"},
		time.Minute, ExternalEffectRetryable,

		func(callCtx context.Context) (string, error) {
			deadline, ok := callCtx.Deadline()
			if !ok {
				t.Fatal("call context has no deadline")
			}
			time.Sleep(time.Until(deadline) + time.Millisecond)
			if err := callCtx.Err(); err != nil {
				t.Fatalf("call context error = %v; want the deadline to pass without cancellation", err)
			}
			return testBrokeredEffectCommittedResult, nil
		})

	if result != "" || replayed || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late call result = %q replayed=%v error = %v; want no result and deadline exceeded", result, replayed, err)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunACPExternalEffectWithRetryStopsOnCallerCancellation(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-cancel.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.resolve", Namespace: "default", AggregateID: "task-cancel", OperationID: "workspace-resolve-cancel",
	}
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0

	_, err := runACPExternalEffectWithRetryPolicy(
		ctx, dispatcher, fence, identity, map[string]string{"source": "immutable"},
		time.Second, time.Second,
		func(context.Context) (string, error) {
			attempts++
			cancel()
			return "", errors.New("transient publisher failure")
		},
	)
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("cancelled retry = attempts %d error %v, want one attempt and context cancellation", attempts, err)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunACPExternalEffectWithRetryDoesNotRetryNonRetryableResponse(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-nonretryable.db"),
	)
	defer closeStore()
	dispatcher := &ACPDispatcher{Store: controlStore}
	identity := store.ExternalEffectIdentity{
		Kind: "workspace.resolve", Namespace: "default", AggregateID: "task-rejected", OperationID: "workspace-resolve-rejected",
	}
	attempts := 0

	_, err := runACPExternalEffectWithRetryPolicy(
		context.Background(), dispatcher, fence, identity, map[string]string{"source": "invalid"},
		time.Millisecond, 50*time.Millisecond,
		func(context.Context) (string, error) {
			attempts++
			return "", &publisherservice.ClientError{
				StatusCode: http.StatusBadRequest,
				Response: publisherservice.ErrorResponse{
					Code: "invalid_request", Message: "request is invalid", Retryable: false,
				},
			}
		},
	)
	if err == nil || attempts != 1 {
		t.Fatalf("non-retryable result = attempts %d error %v, want one failed attempt", attempts, err)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunExternalEffectBoundsCallToLeaseAccountableDuration(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-call-bound.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: "default", AggregateID: "session-bound", OperationID: "mcp-call-bound",
	}
	start := time.Now()
	var deadline time.Time
	var hasDeadline bool

	result, err := runExternalEffect(
		context.Background(), controlStore, fence, identity, map[string]string{"call": "custom"},
		func(ctx context.Context) (string, error) {
			deadline, hasDeadline = ctx.Deadline()
			return testBrokeredEffectCommittedResult, nil
		},
	)
	if err != nil || result != testBrokeredEffectCommittedResult {
		t.Fatalf("bounded call = %q error %v, want committed success", result, err)
	}
	if !hasDeadline {
		t.Fatal("external-effect call context has no deadline; a call must not outlive its ledger lease")
	}
	if deadline.After(start.Add(maxACPExternalEffectCallDuration + time.Second)) {
		t.Fatalf(
			"external-effect call deadline = %s after start, want at most the lease-accountable %s",
			deadline.Sub(start), maxACPExternalEffectCallDuration,
		)
	}
	if maxACPExternalEffectCallDuration >= acpExternalEffectLease {
		t.Fatalf(
			"call bound %s does not leave settlement margin inside the %s lease",
			maxACPExternalEffectCallDuration, acpExternalEffectLease,
		)
	}
}

func TestRunExternalEffectSizesPublisherLeaseFromConfiguredPublishTimeout(t *testing.T) {
	t.Setenv(envACPPublisherEffectTimeout, "10m")
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-publisher-timeout.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "publisher.publish", Namespace: "default", AggregateID: "publication-1", OperationID: "publish-configured-timeout",
	}
	effectID, err := identity.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var deadline time.Time
	var hasDeadline bool
	var leaseExpiresAt *time.Time

	result, err := runExternalEffect(
		context.Background(), controlStore, fence, identity, map[string]string{"artifact": "immutable"},
		func(ctx context.Context) (string, error) {
			deadline, hasDeadline = ctx.Deadline()
			inFlight, getErr := controlStore.GetExternalEffect(ctx, effectID)
			if getErr != nil {
				return "", getErr
			}
			leaseExpiresAt = inFlight.LeaseExpiresAt
			return "published", nil
		},
	)
	if err != nil || result != "published" {
		t.Fatalf("publisher effect = %q error %v, want published success", result, err)
	}
	if !hasDeadline {
		t.Fatal("publisher external-effect call context has no deadline")
	}
	if deadline.Before(start.Add(9 * time.Minute)) {
		t.Fatalf(
			"publisher call deadline = %s after start, want the configured 10m publish timeout instead of the %s clamp",
			deadline.Sub(start), maxACPExternalEffectCallDuration,
		)
	}
	if leaseExpiresAt == nil {
		t.Fatal("in-flight publisher effect has no lease expiry")
	}
	if leaseExpiresAt.Before(deadline) {
		t.Fatalf(
			"publisher lease expires at %s before the call deadline %s; an effect must never outlive its lease",
			leaseExpiresAt, deadline,
		)
	}
}

func TestRunExternalEffectKeepsBrokeredClampWhenPublisherTimeoutConfigured(t *testing.T) {
	t.Setenv(envACPPublisherEffectTimeout, "10m")
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-brokered-clamp.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: "default", AggregateID: "session-clamp", OperationID: "mcp-call-clamp",
	}
	start := time.Now()
	var deadline time.Time

	if _, err := runExternalEffect(
		context.Background(), controlStore, fence, identity, map[string]string{"call": "custom"},
		func(ctx context.Context) (string, error) {
			deadline, _ = ctx.Deadline()
			return testBrokeredEffectCommittedResult, nil
		},
	); err != nil {
		t.Fatal(err)
	}
	if deadline.After(start.Add(maxACPExternalEffectCallDuration + time.Second)) {
		t.Fatalf(
			"brokered call deadline = %s after start, want the fixed %s clamp regardless of the publisher timeout",
			deadline.Sub(start), maxACPExternalEffectCallDuration,
		)
	}
}

func TestPublicationSettlementWindowBudgetsSequentialPublisherStages(t *testing.T) {
	t.Setenv(envACPPublisherEffectTimeout, "")
	wantDefault := maxSequentialPublisherSettlementStages*(maxACPExternalEffectCallDuration+externalEffectLeaseSettlementMargin) + externalEffectLeaseSettlementMargin
	if got := publicationSettlementWindow(); got != wantDefault || got != 16*time.Minute {
		t.Fatalf("publicationSettlementWindow() = %s, want 3 x (4m + 1m) + 1m = %s", got, wantDefault)
	}

	t.Setenv(envACPPublisherEffectTimeout, "10m")
	if got := publicationSettlementWindow(); got != 34*time.Minute {
		t.Fatalf("publicationSettlementWindow() = %s, want 3 x (10m + 1m) + 1m = 34m", got)
	}
}

func TestExternalEffectCallTimeoutFallsBackOnInvalidConfiguration(t *testing.T) {
	publisherIdentity := store.ExternalEffectIdentity{Kind: "workspace.prepare"}
	for _, value := range []string{"", "not-a-duration", "-1m", "0"} {
		t.Setenv(envACPPublisherEffectTimeout, value)
		if got := externalEffectCallTimeout(publisherIdentity); got != maxACPExternalEffectCallDuration {
			t.Fatalf("externalEffectCallTimeout(%q) = %s, want default %s", value, got, maxACPExternalEffectCallDuration)
		}
	}
}

func assertInFlightExternalEffectWithOneLease(
	t *testing.T,
	controlStore store.ExternalEffectStore,
	identity store.ExternalEffectIdentity,
) {
	t.Helper()
	effectID, err := identity.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	effect, err := controlStore.GetExternalEffect(context.Background(), effectID)
	if err != nil {
		t.Fatal(err)
	}
	if effect.State != store.ExternalEffectInFlight || effect.Attempts != 1 {
		t.Fatalf("external effect = state %s attempts %d, want InFlight with one lease claim", effect.State, effect.Attempts)
	}
}

const acpExternalEffectLease = maxACPExternalEffectCallDuration + externalEffectLeaseSettlementMargin

func TestRunExternalEffectOnceNeverRunsAStartedEffectAgain(t *testing.T) {
	controlStore, fence, closeStore := newACPSessionTestStore(
		t, filepath.Join(t.TempDir(), "external-effect-once.db"),
	)
	defer closeStore()
	identity := store.ExternalEffectIdentity{
		Kind: "acp-mcp-tool", Namespace: "default", AggregateID: "session-once", OperationID: "mcp-call-once",
	}
	request := map[string]string{"call": "forwarded-write"}
	delivered := errors.New("delivered, but the result was lost")
	if _, _, err := RunExternalEffect(context.Background(), controlStore, fence, identity, request, externalEffectCallTimeout(identity), ExternalEffectAtMostOnce,
		func(context.Context) (string, error) { return "", delivered }); !errors.Is(err, delivered) {
		t.Fatalf("first delivery error = %v", err)
	}
	calls := 0
	_, _, err := RunExternalEffect(context.Background(), controlStore, fence, identity, request, externalEffectCallTimeout(identity), ExternalEffectAtMostOnce,
		func(context.Context) (string, error) { calls++; return testBrokeredEffectCommittedResult, nil })

	if !errors.Is(err, errExternalEffectAlreadyStarted) || calls != 0 {
		t.Fatalf("redelivery error = %v, calls = %d; want a refusal without a call", err, calls)
	}
	assertInFlightExternalEffectWithOneLease(t, controlStore, identity)
}

func TestRunACPExternalEffectWithRetryHonorsPublisherDelayWithinBudget(t *testing.T) {
	t.Parallel()
	control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "comment-retry.db"))
	defer closeStore()
	d := &ACPDispatcher{Store: control}
	identity := store.ExternalEffectIdentity{Kind: ACPCommentEffectKind, Namespace: "default", AggregateID: "brief", OperationID: "limited"}
	calls := 0
	_, err := runACPExternalEffectWithRetryPolicy(t.Context(), d, fence, identity, "request", time.Millisecond, 50*time.Millisecond, func(context.Context) (string, error) {
		calls++
		return "", &publisherservice.ClientError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Hour}
	})
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("retry budget: calls=%d err=%v", calls, err)
	}
	assertInFlightExternalEffectWithOneLease(t, control, identity)
}

type externalEffectRetryStore struct {
	store.DurableControlStore
	getEpoch func(context.Context, string) (*store.ControllerEpoch, error)
}

func (s externalEffectRetryStore) GetControllerEpoch(ctx context.Context, name string) (*store.ControllerEpoch, error) {
	return s.getEpoch(ctx, name)
}

func TestRunACPExternalEffectWithRetryChecksOwnershipAfterBackoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		holder     string
		readErr    error
		cancelRead bool
		want       error
	}{
		{name: "first call succeeds"},
		{name: "same holder new epoch", holder: "controller-test", want: store.ErrConflict},
		{name: "new holder", holder: "successor", want: store.ErrConflict},
		{name: "read failed", readErr: store.ErrNotReady, want: store.ErrNotReady},
		{name: "cancelled during read", cancelRead: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "retry.db"))
			defer closeStore()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, reads := 0, 0
			wrapped := externalEffectRetryStore{DurableControlStore: control, getEpoch: func(ctx context.Context, name string) (*store.ControllerEpoch, error) {
				reads++
				if tc.readErr != nil {
					return nil, tc.readErr
				}
				current, err := control.GetControllerEpoch(ctx, name)
				if tc.cancelRead {
					cancel()
				}
				return current, err
			}}
			identity := store.ExternalEffectIdentity{Kind: ACPCommentEffectKind, Namespace: "default", AggregateID: "task", OperationID: "comment"}
			_, err := runACPExternalEffectWithRetryPolicy(ctx, &ACPDispatcher{Store: wrapped}, fence, identity, "brief", time.Millisecond, time.Second, func(context.Context) (string, error) {
				calls++
				if tc.want == nil || calls > 1 {
					return "posted", nil
				}
				if tc.holder != "" {
					advanceACPSessionTestEpoch(t, control, tc.holder)
				}
				return "", &publisherservice.ClientError{StatusCode: http.StatusTooManyRequests}
			})
			if !errors.Is(err, tc.want) || calls != 1 {
				t.Fatalf("calls = %d, err = %v, want one call and %v", calls, err, tc.want)
			}
			if tc.want == nil {
				if reads != 0 {
					t.Fatalf("first call added %d epoch reads", reads)
				}
				return
			}
			if reads != 1 {
				t.Fatalf("retry used %d epoch reads, want one", reads)
			}
			assertInFlightExternalEffectWithOneLease(t, control, identity)
		})
	}
}

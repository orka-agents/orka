package kube

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type deadlineOutbox struct {
	store.OutboxPersistenceStore
	claim func(context.Context) error
}

func (o deadlineOutbox) ClaimOutboxProjectionRecords(ctx context.Context, _ store.ClaimOutboxProjectionsRequest) ([]store.OutboxProjection, error) {
	return nil, o.claim(ctx)
}

func TestExclusiveMutationDeadline(t *testing.T) {
	for _, scenario := range []string{"stalled-update", "late", "caller", "cancelled", "expired", "blocked", "callback", "hold"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExclusiveDeadline(t, scenario)
			})
		})
	}
}

func checkExclusiveDeadline(t *testing.T, scenario string) {
	f := newInterlockFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if scenario == "caller" {
		shorter, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		ctx = shorter
	}
	delay := 3 * time.Second
	if scenario == "expired" {
		delay = interlockWorkLimit
	}
	if scenario == "callback" {
		delay = interlockWorkLimit - time.Second
	}
	var sent time.Time
	var done <-chan struct{}
	checkDeadline := func(active context.Context) {
		t.Helper()
		deadline, ok := active.Deadline()
		require.True(t, ok)
		want := sent.Add(interlockWorkLimit)
		if earlier, ok := ctx.Deadline(); ok && earlier.Before(want) {
			want = earlier
		}
		require.Equal(t, want, deadline)
	}
	check := func(active context.Context) error {
		done = active.Done()
		checkDeadline(active)
		if scenario == "blocked" {
			<-active.Done()
			return active.Err()
		}
		return nil
	}
	f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
		Update: func(c context.Context, raw client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			l, ok := obj.(*coordinationv1.Lease)
			if !ok || l.Annotations[annotationMutationToken] == "" {
				return raw.Update(c, obj, opts...)
			}
			sent = time.Now()
			checkDeadline(c)
			err := raw.Update(c, obj, opts...)
			if scenario == "stalled-update" && err == nil {
				<-c.Done()
				return c.Err()
			}
			time.Sleep(delay)
			if scenario == "cancelled" {
				cancel()
			}
			return err
		},
		SubResourceUpdate: func(c context.Context, raw client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if scenario == "hold" && !sent.IsZero() {
				require.NoError(t, check(c))
			}
			return raw.SubResource(sub).Update(c, obj, opts...)
		},
	})
	f.s.outbox = deadlineOutbox{claim: check}
	var err error
	switch scenario {
	case "callback":
		err = f.s.WithControllerEpochMutation(ctx, f.fence, check)
	case "hold":
		_, err = f.s.HoldStorage(ctx, f.fence, testStorageHold("deadline"))
	default:
		_, err = f.s.ClaimOutboxProjections(ctx, store.ClaimOutboxProjectionsRequest{Fence: f.fence})
	}
	switch scenario {
	case "expired", "blocked", "stalled-update":
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case "cancelled":
		require.ErrorIs(t, err, context.Canceled)

	default:
		require.NoError(t, err)
	}
	if scenario == "expired" || scenario == "cancelled" || scenario == "stalled-update" {
		require.Nil(t, done)
	} else {
		select {
		case <-done:
		default:
			t.Fatal("work context still active after release")
		}
	}
	require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
	require.True(t, f.s.epochMutations.TryAcquire(1))
	f.s.epochMutations.Release(1)
}

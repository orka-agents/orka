package kube

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func (f interlockFixture) contender(t *testing.T) *Store {
	t.Helper()
	s, err := New(f.raw, testControlNamespace, WithAPIReader(f.raw))
	require.NoError(t, err)
	return s
}

func TestEpochRequestBoundToAuthority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		c := f.contender(t)
		ctx := t.Context()
		previous := f.step(t)
		key := c.requestKey(f.fence.Name)
		req := &coordinationv1.Lease{}
		cas := store.ControllerEpochCAS{ExpectedVersion: 1, ExpectedEpoch: 1, NewEpoch: 2, HolderID: f.fence.HolderID, RequestDigest: testDigest("restart")}
		for _, delta := range []string{"version", "epoch", "step", "holder"} {
			invalid := cas
			switch delta {
			case "version":
				invalid.ExpectedVersion++
			case "epoch":
				invalid.ExpectedEpoch++
			case "step":
				invalid.NewEpoch++
			case "holder":
				invalid.HolderID = ""
			}
			_, err := c.CompareAndSwapControllerEpoch(ctx, invalid)
			require.Error(t, err)
			require.True(t, apierrors.IsNotFound(f.raw.Get(ctx, key, req)))
		}
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "restart", 2)
		require.True(t, apierrors.IsNotFound(f.raw.Get(ctx, key, req)))
		_, err := c.CompareAndSwapControllerEpoch(ctx, cas)
		require.ErrorIs(t, err, store.ErrControllerEpochMutationContention)
		require.NoError(t, f.raw.Get(ctx, key, req))
		l := f.lease(t)
		require.True(t, targetsEpoch(req, l))
		require.Equal(t, previous, l.ResourceVersion)
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "restart", 1)
		after := &coordinationv1.Lease{}
		require.NoError(t, f.raw.Get(ctx, key, after))
		require.Equal(t, req.ResourceVersion, after.ResourceVersion)
		l.UID = "another-authority"
		require.False(t, targetsEpoch(req, l))
		l = f.lease(t)
		l.Annotations[annotationControllerEpoch] = "2"
		require.False(t, targetsEpoch(req, l))
		time.Sleep(requestProbeInterval)
		done := make(chan error, 1)
		go func() {
			_, snap, err := f.s.requireRecordMutation(ctx, f.fence, mutationRecord{promptAttemptNamePrefix, "next"})
			if err == nil {
				f.s.releaseControllerEpochMutation(snap)
			}
			done <- err
		}()
		synctest.Wait()
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		next, err := c.CompareAndSwapControllerEpoch(ctx, cas)
		require.NoError(t, err)
		require.Equal(t, int64(2), next.Epoch)
		require.ErrorIs(t, <-done, store.ErrConflict)
		require.True(t, apierrors.IsNotFound(f.raw.Get(ctx, key, after)))
	})
}

func TestEpochRequestReplacementSurvivesOldCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		a, b := f.contender(t), f.contender(t)
		ctx := t.Context()
		f.step(t)
		a.RequestControllerEpochHandoff(ctx, f.fence.Name, "first", 1)
		b.RequestControllerEpochHandoff(ctx, f.fence.Name, "second", 1)
		key := a.requestKey(f.fence.Name)
		a.clearHandoff(ctx, f.lease(t))
		req := &coordinationv1.Lease{}
		require.NoError(t, f.raw.Get(ctx, key, req))
		require.Equal(t, "second", req.Annotations[requestBy])
		require.NoError(t, f.raw.Delete(ctx, req))
		time.Sleep(requestRenewInterval)
		a.RequestControllerEpochHandoff(ctx, f.fence.Name, "third", 1)
		b.clearHandoff(ctx, f.lease(t))
		fresh := &coordinationv1.Lease{}
		require.NoError(t, f.raw.Get(ctx, key, fresh))
		require.NotEqual(t, req.UID, fresh.UID)
		require.Equal(t, "third", fresh.Annotations[requestBy])
	})
}

func TestEpochRequestAbandonmentAndRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		ctx := t.Context()
		c := f.contender(t)
		l := f.lease(t)
		check := func(want bool) {
			waiting, err := f.s.requestWaiting(ctx, f.fence.Name, l)
			require.NoError(t, err)
			require.Equal(t, want, waiting)
		}
		check(false)
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "successor", 1)
		time.Sleep(requestProbeInterval)
		check(true)
		time.Sleep(requestLifetime - time.Millisecond)
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "successor", 1)
		check(true)
		time.Sleep(requestLifetime - time.Millisecond)
		check(true)
		time.Sleep(time.Millisecond)
		check(false)
		time.Sleep(requestProbeInterval)
		check(false)
		f.step(t)
		require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(ctx))
	})
}

func TestEpochRequestCannotDowngradeNewerEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		ctx := t.Context()
		stale := f.lease(t)
		epoch, err := controllerEpochFromLease(f.fence.Name, stale)
		require.NoError(t, err)
		c := f.contender(t)
		change := store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "second", RequestDigest: testDigest("second")}
		_, err = c.CompareAndSwapControllerEpoch(ctx, change)
		require.NoError(t, err)
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "third", 2)
		f.s.requestHandoff(ctx, stale, epoch, "stale")
		req := &coordinationv1.Lease{}
		require.NoError(t, f.raw.Get(ctx, c.requestKey(epoch.Name), req))
		require.Equal(t, "third", req.Annotations[requestBy])
		require.True(t, targetsEpoch(req, f.lease(t)))
	})
}

func TestEpochRequestReadFailureReleasesParkedLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		previous := f.step(t)
		time.Sleep(requestProbeInterval)
		unavailable := errors.New("test request read failure")
		f.s.reader = interceptor.NewClient(f.raw, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key == f.s.requestKey(f.fence.Name) {
					return unavailable
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		_, _, err := f.s.requireRecordMutation(t.Context(), f.fence, mutationRecord{promptAttemptNamePrefix, "a"})
		require.ErrorIs(t, err, unavailable)
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		f.s.reader = f.raw
		require.NotEqual(t, previous, f.step(t))
		require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(t.Context()))
	})
}

func TestEpochRequestStalledLeaseBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		c := f.contender(t)
		ctx := t.Context()
		_, snapshot, err := f.s.requireControllerEpoch(ctx, f.fence)
		require.NoError(t, err)
		defer f.s.releaseControllerEpochMutation(snapshot)
		before := f.lease(t)
		change := store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "next", RequestDigest: testDigest("next")}
		writes := 0
		previous := ""
		key := c.requestKey(f.fence.Name)
		for waited := time.Duration(0); waited < interlockLifetime; waited += requestRenewInterval {
			_, err := c.CompareAndSwapControllerEpoch(ctx, change)
			require.ErrorIs(t, err, store.ErrControllerEpochMutationContention)
			req := &coordinationv1.Lease{}
			require.NoError(t, f.raw.Get(ctx, key, req))
			require.True(t, targetsEpoch(req, before))
			if previous != req.ResourceVersion {
				writes++
				previous = req.ResourceVersion
			}
			time.Sleep(requestRenewInterval)
		}
		require.Equal(t, before.ResourceVersion, f.lease(t).ResourceVersion)
		next, err := c.CompareAndSwapControllerEpoch(ctx, change)
		require.NoError(t, err)
		require.Equal(t, int64(2), next.Epoch)
		require.True(t, apierrors.IsNotFound(f.raw.Get(ctx, key, &coordinationv1.Lease{})))
		require.Positive(t, writes)
		require.LessOrEqual(t, writes, 14)
	})
}

func TestEpochRequestResumesAfterDeletionOrProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		c := f.contender(t)
		ctx := t.Context()
		key := c.requestKey(f.fence.Name)
		send := func() *coordinationv1.Lease {
			c.RequestControllerEpochHandoff(ctx, f.fence.Name, "next", 1)
			req := &coordinationv1.Lease{}
			require.NoError(t, f.raw.Get(ctx, key, req))
			return req
		}
		first := send()
		time.Sleep(requestRenewInterval)
		second := send()
		require.NotEqual(t, first.ResourceVersion, second.ResourceVersion)
		time.Sleep(interlockReuseLimit + requestLifetime)
		quiet := send()
		require.Equal(t, second.ResourceVersion, quiet.ResourceVersion)
		require.NoError(t, f.raw.Delete(ctx, quiet))
		time.Sleep(interlockReuseLimit)
		repaired := send()
		require.NotEqual(t, quiet.UID, repaired.UID)
		time.Sleep(interlockReuseLimit + requestLifetime)
		require.Equal(t, repaired.ResourceVersion, send().ResourceVersion)
		l := f.lease(t)
		l.Annotations["core.orka.ai/test"] = "updated"
		require.NoError(t, f.raw.Update(ctx, l))
		time.Sleep(requestRenewInterval)
		renewed := send()
		require.NotEqual(t, repaired.ResourceVersion, renewed.ResourceVersion)
		time.Sleep(requestRenewInterval)
		require.NotEqual(t, renewed.ResourceVersion, send().ResourceVersion)
	})
}

func TestEpochRequestExpiredBeforeFirstProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		c := f.contender(t)
		l := f.lease(t)
		ctx := t.Context()
		c.RequestControllerEpochHandoff(ctx, f.fence.Name, "successor", 1)
		f.s.requests.nextProbe = time.Now()
		time.Sleep(time.Hour)
		waiting, err := f.s.requestWaiting(ctx, f.fence.Name, l)
		require.NoError(t, err)
		require.False(t, waiting)
	})
}

func TestEpochRequestUnavailableWithoutReuse(t *testing.T) {
	f := newInterlockFixture(t)
	f.s.interlock.enabled = false
	f.s.requests.nextProbe = time.Now()
	var probed bool
	f.s.reader = interceptor.NewClient(f.raw, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key == f.s.requestKey(f.fence.Name) {
				probed = true
				return errors.New("request read failed")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	f.step(t)
	require.True(t, probed)
	require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
}

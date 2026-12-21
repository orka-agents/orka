package kube

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type interlockFixture struct {
	s     *Store
	raw   client.WithWatch
	fence store.ControllerEpochFence
}

func newInterlockFixture(t *testing.T) interlockFixture {
	t.Helper()
	_, raw, fence := newTestStoreWithEpoch(t)
	s, err := New(raw, testControlNamespace, WithAPIReader(raw), WithControllerEpochInterlockHold(true))
	require.NoError(t, err)
	return interlockFixture{s: s, raw: raw.(client.WithWatch), fence: fence}
}

func (f interlockFixture) lease(t *testing.T) *coordinationv1.Lease {
	t.Helper()
	l := &coordinationv1.Lease{}
	require.NoError(t, f.raw.Get(t.Context(), client.ObjectKey{Namespace: testControlNamespace, Name: controllerEpochLeaseName(f.fence.Name)}, l))
	return l
}

func (f interlockFixture) step(t *testing.T) string {
	t.Helper()
	ctx, snapshot, err := f.s.requireRecordMutation(t.Context(), f.fence, mutationRecord{promptAttemptNamePrefix, "a"})
	require.NoError(t, err)
	defer f.s.releaseControllerEpochMutation(snapshot)
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.LessOrEqual(t, time.Until(deadline), epochMutationWorkTimeout)
	require.LessOrEqual(t, deadline.Sub(snapshot.writtenAt), interlockWorkLimit)
	return snapshot.LeaseResourceVersion
}

func TestInterlockNeedsExplicitAPIReader(t *testing.T) {
	_, raw, _ := newTestStoreWithEpoch(t)
	_, err := New(raw, testControlNamespace, WithControllerEpochInterlockHold(true))
	require.ErrorContains(t, err, "uncached Kubernetes API reader")
	_, err = New(raw, testControlNamespace, WithControllerEpochInterlockHold(false))
	require.NoError(t, err)
	_, err = New(raw, testControlNamespace, WithControllerEpochInterlockHold(true), WithAPIReader(raw))
	require.NoError(t, err)
}

func TestInterlockIdleAndAbsoluteRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		version := f.step(t)
		for range 12 {
			time.Sleep(400 * time.Millisecond)
			require.Equal(t, version, f.step(t))
		}
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		next := f.step(t)
		require.NotEqual(t, version, next)
		time.Sleep(interlockIdle - time.Millisecond)
		require.Equal(t, next, f.step(t))
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Equal(t, next, f.lease(t).ResourceVersion)
		time.Sleep(interlockIdle)
		synctest.Wait()
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
	})
}

func TestInterlockRevalidatesAuthorityAndHold(t *testing.T) {
	for _, tc := range []string{"version", "replacement", "mirror", "hold", "expiry", "exclusive", "shutdown"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newInterlockFixture(t)
				ctx := t.Context()
				previous := f.step(t)
				l := f.lease(t)
				object := &corev1alpha1.ControllerEpoch{}
				require.NoError(t, f.raw.Get(ctx, client.ObjectKey{Namespace: testControlNamespace, Name: controllerEpochObjectName(f.fence.Name)}, object))
				var want error
				switch tc {
				case "version":
					l.Annotations["core.orka.ai/test"] = "modified"
					require.NoError(t, f.raw.Update(ctx, l))
				case "replacement":
					require.NoError(t, f.raw.Delete(ctx, l))
					l.ResourceVersion, l.UID = "", ""
					require.NoError(t, f.raw.Create(ctx, l))
					want = store.ErrConflict
				case "mirror":
					object.Status.HolderID = "changed"
					require.NoError(t, f.raw.Status().Update(ctx, object))
					_, _, err := f.s.requireRecordMutation(ctx, f.fence, mutationRecord{promptAttemptNamePrefix, "b"})
					require.ErrorContains(t, err, "conflicts with authoritative Lease holder")
					require.NotErrorIs(t, err, store.ErrControllerEpochMutationContention)
					require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
					return
				case "hold":
					_, err := f.s.HoldStorage(ctx, f.fence, testStorageHold("pause"))
					require.NoError(t, err)
					want = store.ErrStorageRecoveryRequired
				case "expiry":
					f.s.interlock.parked.snapshot.writtenAt = time.Now().Add(-interlockReuseLimit)
				case "exclusive":
					require.NoError(t, f.s.WithControllerEpochMutation(ctx, f.fence, func(context.Context) error {
						require.NotEqual(t, previous, f.lease(t).ResourceVersion)
						return nil
					}))
					require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
				case "shutdown":
					require.NoError(t, f.s.StopControllerEpochInterlock(ctx))
					require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
				}
				if want != nil {
					_, _, err := f.s.requireRecordMutation(ctx, f.fence, mutationRecord{promptAttemptNamePrefix, "b"})
					require.ErrorIs(t, err, want)
					if tc == "replacement" {
						require.Equal(t, l.ResourceVersion, f.lease(t).ResourceVersion)
					}
					return
				}
				require.NotEqual(t, previous, f.step(t))
				if tc == "shutdown" {
					require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
				}
				require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(ctx))
			})
		})
	}
}

func TestInterlockLostReleaseCannotClearNextLease(t *testing.T) {
	for _, applied := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newInterlockFixture(t)
			ctx := t.Context()
			prior := f.step(t)
			var uncertain *coordinationv1.Lease
			f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if l, ok := obj.(*coordinationv1.Lease); ok && l.Annotations[annotationMutationToken] == "" && uncertain == nil {
						uncertain = l.DeepCopy()
						if applied {
							if err := c.Update(ctx, obj, opts...); err != nil {
								return err
							}
						}
						return context.DeadlineExceeded
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			require.ErrorIs(t, f.s.ReleaseHeldControllerEpochInterlock(ctx), context.DeadlineExceeded)
			require.NotNil(t, uncertain)
			require.Positive(t, f.s.interlock.parked.retry)
			next := f.step(t)
			require.NotEqual(t, prior, next)
			require.True(t, apierrors.IsConflict(f.raw.Update(ctx, uncertain)))
			time.Sleep(150 * time.Millisecond)
			synctest.Wait()
			require.Equal(t, next, f.lease(t).ResourceVersion)
			require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(ctx))
		})
	}
}

func TestInterlockBackgroundRemovalAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		ctx := t.Context()
		var failed atomic.Bool
		f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if l, ok := obj.(*coordinationv1.Lease); ok && l.Annotations[annotationMutationToken] == "" && failed.CompareAndSwap(false, true) {
					return errors.New("lost connection")
				}
				return c.Update(ctx, obj, opts...)
			},
		})
		first := f.step(t)
		time.Sleep(interlockIdle)
		synctest.Wait()
		require.True(t, failed.Load())
		require.Equal(t, first, f.lease(t).ResourceVersion)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		_, active, err := f.s.requireRecordMutation(ctx, f.fence, mutationRecord{promptAttemptNamePrefix, "active"})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- f.s.StopControllerEpochInterlock(ctx) }()
		synctest.Wait()
		require.True(t, f.s.interlock.stopping.Load())
		require.Equal(t, active.LeaseResourceVersion, f.lease(t).ResourceVersion)
		f.s.releaseControllerEpochMutation(active)
		require.NoError(t, <-done)
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
	})
}

func TestInterlockCancelledParticipantDisablesReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		require.NoError(t, f.s.epochMutations.Acquire(t.Context(), 1))
		participants := make(chan epochSnapshot, 2)
		failures := make(chan error, 2)
		for _, id := range []string{"one", "two"} {
			go func() {
				call := t.Context()
				if id == "one" {
					call = ctx
				}
				_, snap, err := f.s.requireRecordMutation(call, f.fence, mutationRecord{promptAttemptNamePrefix, id})
				if err != nil {
					failures <- err
					return
				}
				participants <- snap
			}()
		}
		synctest.Wait()
		f.s.epochMutations.Release(1)
		synctest.Wait()
		require.Empty(t, failures)
		require.Len(t, participants, 2)
		first, last := <-participants, <-participants
		require.Equal(t, first.LeaseResourceVersion, last.LeaseResourceVersion)
		cancel()
		f.s.releaseControllerEpochMutation(first)
		require.Equal(t, first.LeaseResourceVersion, f.lease(t).ResourceVersion)
		f.s.releaseControllerEpochMutation(last)
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
	})
}

func TestSingleMutationDeadlineWithoutReuse(t *testing.T) {
	f := newInterlockFixture(t)
	f.s.interlock.enabled = false
	f.step(t)
	require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
}

func TestInterlockLostAcquisitionResponse(t *testing.T) {
	for _, outcome := range []string{"applied", "replaced", "unapplied", "late", "during-release"} {
		t.Run(outcome, func(t *testing.T) {
			f := newInterlockFixture(t)
			original := f.lease(t)
			var attempted bool
			var delayed *coordinationv1.Lease
			f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					l, ok := obj.(*coordinationv1.Lease)
					if ok && attempted && outcome == "during-release" && l.Annotations[annotationMutationToken] == "" {
						replacement := l.DeepCopy()
						replacement.Annotations[annotationMutationToken] = "another-writer"
						require.NoError(t, c.Update(ctx, replacement, opts...))
					}
					if !ok || attempted || l.Annotations[annotationMutationToken] == "" {
						return c.Update(ctx, obj, opts...)
					}
					attempted = true
					if outcome == "late" {
						delayed = l.DeepCopy()
					} else if outcome != "unapplied" {
						server := l.DeepCopy()
						require.NoError(t, c.Update(ctx, server, opts...))
						if outcome == "replaced" {
							server.Annotations[annotationMutationToken] = "another-writer"
							require.NoError(t, c.Update(ctx, server, opts...))
						}
					}
					return context.DeadlineExceeded
				},
			})
			_, _, err := f.s.requireRecordMutation(t.Context(), f.fence, mutationRecord{promptAttemptNamePrefix, "a"})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.True(t, attempted)
			current := f.lease(t)
			if outcome == "replaced" || outcome == "during-release" {
				require.Equal(t, "another-writer", current.Annotations[annotationMutationToken])
				return
			}
			if outcome == "unapplied" {
				require.Equal(t, original.ResourceVersion, current.ResourceVersion)
			}
			require.Empty(t, current.Annotations[annotationMutationToken])
			if delayed != nil {
				require.NoError(t, f.raw.Update(t.Context(), delayed))
			}
			f.step(t)
			require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(t.Context()))
		})
	}
}

func TestInterlockLateAcquisitions(t *testing.T) {
	for _, mode := range []string{"next", "stop", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newInterlockFixture(t)
				var attempts []*coordinationv1.Lease
				f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						l := obj.(*coordinationv1.Lease)
						attempts = append(attempts, l.DeepCopy())
						return context.DeadlineExceeded
					},
				})
				for range 2 {
					_, _, err := f.s.requireRecordMutation(t.Context(), f.fence, mutationRecord{promptAttemptNamePrefix, "a"})
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				require.Len(t, attempts, 2)
				f.s.client = f.raw
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if mode == "timeout" {
					require.ErrorIs(t, f.s.StopControllerEpochInterlock(ctx), context.DeadlineExceeded)
					return
				}
				require.NoError(t, f.raw.Update(ctx, attempts[0]))
				if mode == "next" {
					f.step(t)
				}
				require.NoError(t, f.s.StopControllerEpochInterlock(ctx))
				require.Empty(t, f.s.interlock.uncertain)
				require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
			})
		})
	}
}

func TestInterlockIdleDeadlineWhileSlotHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		version := f.step(t)
		require.NoError(t, f.s.epochMutations.Acquire(t.Context(), 1))
		time.Sleep(interlockIdle)
		_, err := f.s.tryMutation(t.Context(), f.fence, batchedEpochMutation)
		f.s.epochMutations.Release(1)
		require.ErrorIs(t, err, store.ErrControllerEpochMutationContention)
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		require.NotEqual(t, version, f.step(t))
		require.NoError(t, f.s.ReleaseHeldControllerEpochInterlock(t.Context()))
	})
}

func TestAdmissionRejectsExpiredQueue(t *testing.T) {
	ctx := t.Context()
	wait, cancel := context.WithCancel(ctx)
	cancel()
	for _, permits := range []chan struct{}{nil, make(chan struct{}, 1)} {
		group := &epochMutationBatch{permits: permits, deadline: time.Now().Add(time.Minute)}
		group.remaining.Store(1)
		_, _, err := new(Store).admitMutation(ctx, wait, group)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, group.remaining.Load())
		require.Empty(t, permits)
	}
}

func TestStrictEpochReleaseUsesRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInterlockFixture(t)
		ctx, cancel := context.WithTimeout(store.WithStrictCallerDeadline(t.Context()), time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		var calls atomic.Int32
		f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if l, ok := obj.(*coordinationv1.Lease); ok && l.Annotations[annotationMutationToken] == "" && calls.Add(1) == 1 {
					got, _ := ctx.Deadline()
					require.True(t, got.Equal(deadline))
					<-ctx.Done()
					return ctx.Err()
				}
				return c.Update(ctx, obj, opts...)
			},
		})
		require.NoError(t, f.s.WithControllerEpochMutation(ctx, f.fence, func(context.Context) error {
			time.Sleep(900 * time.Millisecond)
			return nil
		}))
		require.True(t, time.Now().Equal(deadline))
		require.NotEmpty(t, f.lease(t).Annotations[annotationMutationToken])
		require.True(t, f.s.epochMutations.TryAcquire(1))
		f.s.epochMutations.Release(1)
		require.NoError(t, f.s.WithControllerEpochMutation(t.Context(), f.fence, func(context.Context) error { return nil }))
		require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
	})
}

func TestStrictEpochBatchLastParticipantControlsRelease(t *testing.T) {
	for _, strictLast := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newInterlockFixture(t)
			ctx, cancel := context.WithCancel(store.WithStrictCallerDeadline(t.Context()))
			defer cancel()
			require.NoError(t, f.s.epochMutations.Acquire(t.Context(), 1))
			acquire := func(call context.Context, id string) <-chan epochSnapshot {
				ch := make(chan epochSnapshot, 1)
				go func() {
					_, snapshot, err := f.s.requireRecordMutation(call, f.fence, mutationRecord{promptAttemptNamePrefix, id})
					if err != nil {
						t.Error(err)
					}
					ch <- snapshot
				}()
				synctest.Wait()
				return ch
			}
			leader := acquire(ctx, "leader")
			follower := acquire(t.Context(), "follower")
			f.s.epochMutations.Release(1)
			first, last := <-leader, <-follower
			require.Same(t, first.batch, last.batch)
			if strictLast {
				first, last = last, first
			}
			cancel()
			f.s.releaseControllerEpochMutation(first)
			require.NotEmpty(t, f.lease(t).Annotations[annotationMutationToken])
			f.s.releaseControllerEpochMutation(last)
			if strictLast {
				time.Sleep(150 * time.Millisecond)
				synctest.Wait()
			}
			require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
		})
	}
}

func TestStrictEpochLostAcquisitionAtCancellation(t *testing.T) {
	for _, mode := range []string{"idle", "late", "replaced", "unapplied"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newInterlockFixture(t)
				var pending *coordinationv1.Lease
				ctx, cancel := context.WithCancel(store.WithStrictCallerDeadline(t.Context()))
				defer cancel()
				attempted := false
				f.s.client = interceptor.NewClient(f.raw, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if l, ok := obj.(*coordinationv1.Lease); ok && !attempted && l.Annotations[annotationMutationToken] != "" {
							attempted = true
							pending = l.DeepCopy()
							if mode == "idle" || mode == "replaced" {
								require.NoError(t, c.Update(ctx, pending, opts...))
							}
							cancel()
							return context.DeadlineExceeded
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				require.Error(t, f.s.WithControllerEpochMutation(ctx, f.fence, func(context.Context) error { t.Fatal("unexpected mutation"); return nil }))

				if mode == "replaced" {
					pending.Annotations[annotationMutationToken] = "successor"
					require.NoError(t, f.raw.Update(t.Context(), pending))
				}
				if mode == "late" {
					time.Sleep(150 * time.Millisecond)
					synctest.Wait()
					require.NoError(t, f.raw.Update(t.Context(), pending))
				}
				if mode == "unapplied" {
					time.Sleep(interlockLifetime + interlockReleaseTimeout)
				}
				time.Sleep(400 * time.Millisecond)
				synctest.Wait()
				require.True(t, f.s.epochMutations.TryAcquire(1))
				defer f.s.epochMutations.Release(1)
				require.Empty(t, f.s.interlock.uncertain)
				require.False(t, f.s.interlock.drainScheduled)
				if mode == "replaced" {
					require.Equal(t, "successor", f.lease(t).Annotations[annotationMutationToken])
				} else {
					require.Empty(t, f.lease(t).Annotations[annotationMutationToken])
				}
			})
		})
	}
}

func TestInterlockDrainIndependentLeases(t *testing.T) {
	f := newInterlockFixture(t)
	original := f.lease(t)
	committed := original.DeepCopy()
	committed.Name += "-second"
	committed.ResourceVersion = ""
	committed.UID = "second"
	require.NoError(t, f.raw.Create(t.Context(), committed))
	lost := func(lease *coordinationv1.Lease, id string) epochSnapshot {
		return epochSnapshot{MutationLease: lease.DeepCopy(), Epoch: f.fence.Epoch, HolderID: f.fence.HolderID, MutationToken: id, LocalMutationSlot: true, writtenAt: time.Now()}
	}
	f.s.interlock.uncertain = map[string]epochSnapshot{
		"pending": lost(original, "pending"),
		"applied": lost(committed, "applied"),
	}
	committed.Annotations[annotationMutationToken] = "applied"
	require.NoError(t, f.raw.Update(t.Context(), committed))
	require.ErrorIs(t, f.s.drainAcquisitions(t.Context()), store.ErrControllerEpochMutationContention)
	require.Len(t, f.s.interlock.uncertain, 1)
	require.Contains(t, f.s.interlock.uncertain, "pending")
	observed := &coordinationv1.Lease{}
	require.NoError(t, f.raw.Get(t.Context(), client.ObjectKeyFromObject(committed), observed))
	require.Empty(t, observed.Annotations[annotationMutationToken])
}

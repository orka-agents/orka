package kube

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestMutationListChecksEachIDInScope(t *testing.T) {
	t.Parallel()
	s, raw := newTestStore(t)
	require.NoError(t, WithWatchNamespace("tenant-a")(s))
	for _, item := range [][4]string{
		{"tenant-a", "one", "ok", "ok"},
		{"tenant-b", "two", "ok", "ok"},
		{"tenant-a", "other-label", "ok", "ambiguous"},
		{"tenant-a", "three", "ambiguous", "ambiguous"},
		{"tenant-a", "four", "ambiguous", "ambiguous"},
		{"tenant-a", "wrong-label", "missing", "ok"},
	} {
		obj := &corev1alpha1.PromptAttempt{
			ObjectMeta: metav1.ObjectMeta{Namespace: item[0], Name: item[1], Labels: controlLabels(item[3])},
			Spec:       corev1alpha1.PromptAttemptSpec{ID: item[2]},
		}
		require.NoError(t, raw.Create(t.Context(), obj))
	}
	var calls int
	s.reader = interceptor.NewClient(raw.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			calls++
			return c.List(ctx, list, opts...)
		},
	})
	var reads mutationList[*corev1alpha1.PromptAttemptList]
	for _, id := range []string{"ok", "ambiguous", "missing"} {
		reads.add(id)
	}
	first, err := s.lookupPromptAttempt(t.Context(), "ok", &reads)
	require.NoError(t, err)
	require.Equal(t, "one", first.Name)
	_, err = s.lookupPromptAttempt(t.Context(), "ambiguous", &reads)
	require.ErrorIs(t, err, store.ErrConflict)
	_, err = s.lookupPromptAttempt(t.Context(), "missing", &reads)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, 1, calls)
}

func TestMutationListCancellation(t *testing.T) {
	t.Parallel()
	s, raw := newTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	var calls atomic.Int32
	s.reader = interceptor.NewClient(raw.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if calls.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			return c.List(ctx, list, opts...)
		},
	})
	var reads mutationList[*corev1alpha1.PromptAttemptList]
	for _, id := range []string{"one", "two", "three"} {
		reads.add(id)
	}
	owner, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := s.lookupPromptAttempt(owner, "one", &reads); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stopped, abort := context.WithCancel(ctx)
	abort()
	_, err := s.lookupPromptAttempt(stopped, "two", &reads)
	require.ErrorIs(t, err, context.Canceled)
	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	_, err = s.lookupPromptAttempt(ctx, "three", &reads)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, int32(2), calls.Load())
}

func TestMutationBatchMixedRecords(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"none", "acquire", "release"} {
		t.Run(fault, func(t *testing.T) {
			s, c, fence := newTestStoreWithEpoch(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			mutations := make([]func() error, 0, 4)
			effects := make([]*store.ExternalEffect, 0, 2)
			sessions := make([]*store.SessionControl, 0, 2)
			for i := range 2 {
				id := fmt.Sprintf("member-%d", i)
				control, err := s.CreateSessionControl(ctx, &store.SessionControl{
					Namespace: "tenant-a", SessionName: id, SessionUID: id, RequestDigest: testDigest(id),
				}, fence)
				require.NoError(t, err)
				sessions = append(sessions, control)
				req := approvalDiscoveryRequest(fence)
				req.Identity.OperationID = id
				effect, err := s.ReserveExternalEffect(ctx, req)
				require.NoError(t, err)
				effects = append(effects, effect)
				mutations = append(mutations, func() error {
					_, err := s.AcquireSessionMutationLease(ctx, store.AcquireSessionMutationLeaseRequest{
						Namespace: control.Namespace, SessionName: control.SessionName, SessionUID: control.SessionUID,
						Fence: fence, ExpectedVersion: control.Version, ExpectedLeaseGeneration: control.LeaseGeneration,
						TaskUID: id, Attempt: 1, PromptID: id, RequestDigest: testDigest(id), AcquiredAt: testNow,
						Lineage: testSessionLineageClaim(control),
					})
					return err
				}, func() error {
					expires := testNow.Add(time.Minute)
					_, err := s.TransitionExternalEffect(ctx, store.ExternalEffectTransition{
						ID: effect.ID, Fence: fence, ExpectedVersion: 1, ExpectedState: store.ExternalEffectPending,
						NewState: store.ExternalEffectInFlight, RequestDigest: effect.RequestDigest, LeaseOwner: id,
						LeaseExpiresAt: &expires, UpdatedAt: testNow,
					})
					return err
				})
			}
			var tokens, lists atomic.Int32
			lost := errors.New("lost lease update reply")
			s.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
					if err := c.Update(ctx, o, opts...); err != nil {
						return err
					}
					if l, ok := o.(*coordinationv1.Lease); ok && l.Name == controllerEpochLeaseName(fence.Name) {
						if l.Annotations[annotationMutationToken] != "" {
							tokens.Add(1)
							if fault == "acquire" {
								return lost
							}
						} else if fault == "release" {
							return lost
						}
					}
					return nil
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1alpha1.ExternalEffectList); ok {
						lists.Add(1)
					}
					return c.List(ctx, list, opts...)
				},
			})
			s.reader = s.client
			require.NoError(t, s.epochMutations.Acquire(ctx, 1))
			unlock := sync.OnceFunc(func() { s.epochMutations.Release(1) })
			defer unlock()
			results := make(chan error, len(mutations))
			for _, mutate := range mutations {
				go func() { results <- mutate() }()
			}
			waitForMutationBatch(t, s, len(mutations))
			unlock()
			for range mutations {
				err := <-results
				if fault == "acquire" {
					require.ErrorIs(t, err, lost)
				} else {
					require.NoError(t, err)
				}
			}
			require.Equal(t, int32(1), tokens.Load())
			if fault == "acquire" {
				require.Zero(t, lists.Load())
			} else {
				require.Equal(t, int32(1), lists.Load())
			}
			successor, err := New(c, testControlNamespace)
			require.NoError(t, err)
			_, err = successor.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{
				ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "successor", RequestDigest: testDigest("takeover"),
			})
			if fault == "acquire" {
				require.ErrorIs(t, err, store.ErrConflict)
			} else {
				require.NoError(t, err)
			}
			for i, control := range sessions {
				got, err := s.GetSessionControl(ctx, control.Namespace, control.SessionName)
				require.NoError(t, err)
				effect, err := s.GetExternalEffectByIdentity(ctx, effects[i].Identity)
				require.NoError(t, err)
				if fault == "acquire" {
					require.Nil(t, got.Lease)
					require.Equal(t, store.ExternalEffectPending, effect.State)
				} else {
					require.NotNil(t, got.Lease)
					require.Equal(t, control.SessionUID, got.Lease.TaskUID)
					require.Equal(t, store.ExternalEffectInFlight, effect.State)
					require.Equal(t, control.SessionUID, effect.LeaseOwner)
				}
			}
		})
	}
}

func TestCommittedSessionReadsStartAfterEachCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, raw := newTestStore(t)
		var scans atomic.Int32
		ready, release := make(chan struct{}), make(chan struct{})
		s.reader = interceptor.NewClient(raw.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				err := c.List(ctx, list, opts...)
				if scans.Add(1) == 1 {
					close(ready)
					<-release
				}
				return err
			},
		})
		var inventory sessionInventory
		read := func(ctx context.Context, uid string) <-chan error {
			done := make(chan error, 1)
			go func() {
				obj, err := s.readCommittedSession(ctx, uid, &inventory)
				if err == nil && obj.Spec.SessionUID != uid {
					err = fmt.Errorf("wrong Session UID %q", obj.Spec.SessionUID)
				}
				done <- err
			}()
			return done
		}
		first := read(t.Context(), "first")
		<-ready
		wait, stop := context.WithCancel(t.Context())
		canceled := read(wait, "missing")
		synctest.Wait()
		stop()
		require.ErrorIs(t, <-canceled, context.Canceled)
		after := make([]<-chan error, 0, 2)
		for _, id := range []string{"first", "second"} {
			obj := &corev1alpha1.RuntimeSessionControl{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: id}}
			obj.Spec.SessionUID = id
			require.NoError(t, raw.Create(t.Context(), obj))
			after = append(after, read(t.Context(), id))
		}
		synctest.Wait()
		require.Equal(t, int32(1), scans.Load())
		close(release)
		require.ErrorIs(t, <-first, store.ErrNotFound)
		for _, done := range after {
			require.NoError(t, <-done)
		}
		require.Equal(t, int32(2), scans.Load())
		require.NoError(t, <-read(t.Context(), "second"))
		require.Equal(t, int32(3), scans.Load())
	})
}

package kube

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestControllerEpochLiveResponses(t *testing.T) {
	raw, other := handoffClients(t)
	for _, scenario := range []string{"acquire", "release", "takeover", "no-holder-probes", "no-successor-request"} {
		t.Run(scenario, func(t *testing.T) {
			checkLiveEpochResponse(t, raw, other, scenario)
		})
	}
}
func checkLiveEpochResponse(t *testing.T, raw, other client.WithWatch, scenario string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "epoch-"}}
	require.NoError(t, raw.Create(ctx, ns))
	holder := raw
	missedProbe := false
	if scenario == "no-holder-probes" {
		holder = interceptor.NewClient(raw, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if strings.HasPrefix(key.Name, epochRequestPrefix) {
				missedProbe = true
				return apierrors.NewNotFound(coordinationv1.Resource("leases"), key.Name)
			}
			return c.Get(ctx, key, o, opts...)
		}})
	}
	s, err := New(holder, ns.Name, WithAPIReader(holder), WithWatchNamespace(ns.Name), WithControllerEpochInterlockHold(scenario != "no-holder-probes"))
	require.NoError(t, err)
	next, err := New(other, ns.Name, WithAPIReader(other), WithWatchNamespace(ns.Name))
	require.NoError(t, err)
	epoch, err := s.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{NewEpoch: 1, HolderID: "leader", RequestDigest: testDigest("epoch")})
	require.NoError(t, err)
	fence := store.ControllerEpochFence{Name: epoch.Name, Epoch: 1, HolderID: "leader"}
	key := client.ObjectKey{Namespace: ns.Name, Name: controllerEpochLeaseName(epoch.Name)}
	observe := func() *coordinationv1.Lease {
		l := &coordinationv1.Lease{}
		require.NoError(t, other.Get(ctx, key, l))
		return l
	}
	change := store.ControllerEpochCAS{ExpectedEpoch: 1, ExpectedVersion: 1, NewEpoch: 2, HolderID: "successor", RequestDigest: testDigest("switch")}
	var lost bool
	hook := interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if !lost && client.ObjectKeyFromObject(obj) == key {
			a := obj.GetAnnotations()
			token := a[annotationMutationToken]
			if (scenario == "acquire" && token != "") || (scenario == "release" && token == "") || (scenario == "takeover" && a[annotationControllerEpoch] == "2") {
				if err := c.Update(ctx, obj.DeepCopyObject().(client.Object), opts...); err != nil {
					return err
				}
				lost = true
				return context.DeadlineExceeded
			}
		}
		return c.Update(ctx, obj, opts...)
	}}
	s.client = interceptor.NewClient(holder, hook)
	if scenario == "acquire" {
		err = s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { t.Fatal("ran after lost acquisition"); return nil })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, lost)
		require.Empty(t, observe().Annotations[annotationMutationToken])
		return
	}
	droppedRequest := false
	if scenario == "no-successor-request" {
		hook.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if strings.HasPrefix(obj.GetName(), epochRequestPrefix) {
				droppedRequest = true
				return context.DeadlineExceeded
			}
			return c.Create(ctx, obj, opts...)
		}
	}
	next.client = interceptor.NewClient(other, hook)
	work, snapshot, err := s.requireRecordMutation(ctx, fence, mutationRecord{promptAttemptNamePrefix, "a"})
	require.NoError(t, err)
	func() {
		defer s.releaseControllerEpochMutation(snapshot)
		l := observe()
		require.NotEmpty(t, l.Annotations[annotationMutationToken])
		_, err = next.CompareAndSwapControllerEpoch(ctx, change)
		require.ErrorIs(t, err, store.ErrControllerEpochMutationContention)
		if scenario == "no-holder-probes" || scenario == "no-successor-request" {
			err = other.Get(ctx, s.requestKey(epoch.Name), &coordinationv1.Lease{})
			if scenario == "no-holder-probes" {
				require.NoError(t, err)
			} else {
				require.True(t, apierrors.IsNotFound(err))
			}
			s.requests.nextProbe = time.Now().Add(-requestProbeInterval)
			waiting, probeErr := s.requestWaiting(ctx, epoch.Name, l)
			require.NoError(t, probeErr)
			require.False(t, waiting)
			require.Equal(t, scenario == "no-holder-probes", missedProbe)
			require.Equal(t, scenario == "no-successor-request", droppedRequest)
		}
		require.NoError(t, work.Err())
	}()
	require.NoError(t, s.StopControllerEpochInterlock(ctx))
	require.Empty(t, observe().Annotations[annotationMutationToken])
	if scenario == "takeover" {
		_, err = next.CompareAndSwapControllerEpoch(ctx, change)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "2", observe().Annotations[annotationControllerEpoch])
	}
	require.Equal(t, scenario == "release" || scenario == "takeover", lost)
	current, err := next.CompareAndSwapControllerEpoch(ctx, change)
	require.NoError(t, err)
	require.Equal(t, int64(2), current.Epoch)
	err = s.WithControllerEpochMutation(ctx, fence, func(context.Context) error { t.Fatal("admitted stale writer"); return nil })
	require.ErrorIs(t, err, store.ErrConflict)
	require.NoError(t, next.WithControllerEpochMutation(ctx, store.ControllerEpochFence{Name: epoch.Name, Epoch: 2, HolderID: "successor"}, func(work context.Context) error { return work.Err() }))
}

package controller

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
)

func TestControllerEpochManagerBoundsMutationRetries(t *testing.T) {
	for _, scenario := range []string{"active mutation", "ordinary conflict"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conflict := store.ErrConflict
				if scenario == "active mutation" {
					conflict = errors.Join(conflict, store.ErrControllerEpochMutationContention)
				}
				authority := &crashRecoveryUnavailableEpochStore{
					ControllerEpochStore: newRetainedIntentEpochStore(epochConflictLeavesPredecessor),
					casError:             conflict,
				}
				probe := &crashRecoveryEpochStore{ControllerEpochStore: authority}
				manager := NewControllerEpochManager(probe, controllerEpochTestTakeoverHolder)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(6*time.Second, cancel)
				defer timer.Stop()
				start := time.Now()
				require.ErrorIs(t, manager.Start(ctx), context.Canceled)
				require.Equal(t, 6*time.Second, time.Since(start))
				require.Greater(t, len(probe.attemptedAt), 33)
				for i := 1; i < len(probe.attemptedAt); i++ {
					want := time.Duration(i) * 10 * time.Millisecond
					if scenario == "active mutation" && i <= 32 {
						want = min(want, 40*time.Millisecond)
					}
					require.Equal(t, want, probe.attemptedAt[i].Sub(probe.attemptedAt[i-1]), "retry %d", i)
					require.Equal(t, probe.changes[0], probe.changes[i])
				}
			})
		})
	}
}

type changingLeaseProbe struct {
	store.ControllerEpochStore
	requested []int64
	cause     error
}

func (p *changingLeaseProbe) GetControllerEpoch(ctx context.Context, name string) (*store.ControllerEpoch, error) {
	if len(p.requested) < 3 {
		return nil, p.cause
	}
	return p.ControllerEpochStore.GetControllerEpoch(ctx, name)
}

func (p *changingLeaseProbe) RequestControllerEpochHandoff(_ context.Context, _, _ string, expected int64) {
	p.requested = append(p.requested, expected)
}

func TestControllerEpochReadRetriesOnlyMutationConflicts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		authority, _ := newKubernetesControllerEpochAuthority(t)
		current := advanceKubernetesControllerEpoch(t, t.Context(), authority, 1)
		for _, expected := range []int64{0, 1} {
			probe := &changingLeaseProbe{ControllerEpochStore: authority, cause: store.ErrControllerEpochMutationContention}
			m := NewControllerEpochManager(probe, "next")
			epoch, err := m.readForAcquisition(t.Context(), expected)
			require.NoError(t, err)
			require.Equal(t, current, epoch)
			require.Equal(t, []int64{expected, expected, expected}, probe.requested)
		}
		for _, cause := range []error{store.ErrValidation, store.ErrConflict, context.Canceled} {
			probe := &changingLeaseProbe{ControllerEpochStore: authority, cause: cause}
			_, err := NewControllerEpochManager(probe, "next").readForAcquisition(t.Context(), 0)
			require.ErrorIs(t, err, cause)
			require.Empty(t, probe.requested)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		probe := &changingLeaseProbe{ControllerEpochStore: authority, cause: store.ErrControllerEpochMutationContention}
		_, err := NewControllerEpochManager(probe, "next").readForAcquisition(ctx, 1)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []int64{1, 1}, probe.requested)
	})
}

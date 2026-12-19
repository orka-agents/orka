package kube

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/orka-agents/orka/internal/store"
	coordinationv1 "k8s.io/api/coordination/v1"
)

const (
	interlockIdle           = 500 * time.Millisecond
	interlockReuseLimit     = 5 * time.Second
	interlockLifetime       = 2 * time.Minute
	interlockWorkLimit      = interlockLifetime / 2
	interlockReleaseTimeout = 5 * time.Second
)

func WithControllerEpochInterlockHold(enabled bool) Option {
	return func(s *Store) error {
		s.interlock.enabled = enabled
		return nil
	}
}

type epochInterlock struct {
	parked    *parkedMutation
	uncertain *epochSnapshot
	stopping  atomic.Bool
	enabled   bool
}

type parkedMutation struct {
	snapshot epochSnapshot
	timer    *time.Timer
	retry    time.Duration
}

func (s *Store) canPark(snapshot epochSnapshot) bool {
	return snapshot.reusable && snapshot.LocalMutationSlot && !s.interlock.stopping.Load() &&
		time.Since(snapshot.writtenAt) < interlockReuseLimit
}

func (s *Store) canReuse(held *parkedMutation, fence store.ControllerEpochFence, lease *coordinationv1.Lease, expires time.Time) bool {
	previous := held.snapshot
	return held.retry == 0 && s.canPark(previous) && previous.fence() == fence &&
		previous.MutationLease.UID == lease.UID && previous.LeaseResourceVersion == lease.ResourceVersion &&
		lease.Annotations[annotationMutationToken] == previous.MutationToken &&
		expires.After(time.Now().Add(interlockWorkLimit))
}

func (s *Store) takeParked() *parkedMutation {
	p := s.interlock.parked
	if p != nil {
		p.timer.Stop()
		s.interlock.parked = nil
	}
	return p
}

func (s *Store) park(snapshot epochSnapshot, retry time.Duration) {
	p := &parkedMutation{snapshot: snapshot, retry: retry}
	delay := retry
	if delay == 0 {
		delay = min(interlockIdle, interlockReuseLimit-time.Since(snapshot.writtenAt))
	}
	s.interlock.parked = p
	p.timer = time.AfterFunc(delay, func() {
		if err := s.epochMutations.Acquire(context.Background(), 1); err != nil {
			return
		}
		defer s.epochMutations.Release(1)
		if s.interlock.parked == p {
			_ = s.releaseParked(context.Background())
		}
	})
}

func (s *Store) releaseParked(ctx context.Context) error {
	p := s.takeParked()
	if p == nil {
		return nil
	}
	return s.removeOrRetry(ctx, p.snapshot, p.retry)
}

func (s *Store) removeOrRetry(ctx context.Context, snapshot epochSnapshot, delay time.Duration) error {
	release, cancel := context.WithTimeout(ctx, interlockReleaseTimeout)
	defer cancel()
	err := s.removeMutationToken(release, snapshot)
	if err != nil && snapshot.LocalMutationSlot && time.Since(snapshot.writtenAt) < interlockLifetime {
		s.park(snapshot, max(100*time.Millisecond, min(2*delay, interlockReleaseTimeout)))
	}
	return err
}

func (s *Store) ReleaseHeldControllerEpochInterlock(ctx context.Context) error {
	if s.epochMutations == nil {
		return nil
	}
	if err := s.epochMutations.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.epochMutations.Release(1)
	return s.releaseParked(ctx)
}

func (s *Store) StopControllerEpochInterlock(ctx context.Context) error {
	s.interlock.stopping.Store(true)
	for {
		err := s.ReleaseHeldControllerEpochInterlock(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

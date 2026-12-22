package kube

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/orka-agents/orka/internal/store"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	maxUnresolvedAcquisitions = 256
	interlockIdle             = 500 * time.Millisecond
	interlockReuseLimit       = 5 * time.Second
	interlockLifetime         = 2 * time.Minute
	interlockWorkLimit        = interlockLifetime / 2
	interlockReleaseTimeout   = 5 * time.Second
)

func WithControllerEpochInterlockHold(enabled bool) Option {
	return func(s *Store) error {
		s.interlock.enabled = enabled
		return nil
	}
}

type epochInterlock struct {
	parked         *parkedMutation
	uncertain      map[string]epochSnapshot
	drainScheduled bool
	stopping       atomic.Bool
	enabled        bool
}

type parkedMutation struct {
	snapshot  epochSnapshot
	idleUntil time.Time
	timer     *time.Timer
	retry     time.Duration
}

func (s *Store) canPark(snapshot epochSnapshot) bool {
	return snapshot.reusable && snapshot.LocalMutationSlot && !s.interlock.stopping.Load() &&
		time.Since(snapshot.writtenAt) < interlockReuseLimit
}

func (s *Store) canReuse(held *parkedMutation, fence store.ControllerEpochFence, lease *coordinationv1.Lease, expires time.Time) bool {
	previous := held.snapshot
	return held.retry == 0 && time.Now().Before(held.idleUntil) && s.canPark(previous) && previous.fence() == fence &&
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
		p.idleUntil = time.Now().Add(delay)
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
	if err := s.releaseParked(ctx); err != nil {
		return err
	}
	if s.interlock.stopping.Load() {
		return s.drainAcquisitions(ctx)
	}
	return nil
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
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (i *epochInterlock) resolveAcquisitions(lease *coordinationv1.Lease) (epochSnapshot, bool) {
	var match epochSnapshot
	for id, lost := range i.uncertain {
		if time.Since(lost.writtenAt) >= interlockLifetime {
			delete(i.uncertain, id)
			continue
		}
		original := lost.MutationLease
		if original.Name != lease.Name || original.Namespace != lease.Namespace {
			continue
		}
		if lease.UID == original.UID && lease.ResourceVersion == original.ResourceVersion {
			continue
		}
		delete(i.uncertain, id)
		if lease.UID == original.UID && lease.Annotations[annotationMutationToken] == id {
			lost.MutationLease = lease
			match = lost
		}
	}
	return match, match.MutationLease != nil
}

func (s *Store) drainAcquisitions(ctx context.Context) error {
	keys := make(map[client.ObjectKey]struct{})
	for _, lost := range s.interlock.uncertain {
		keys[client.ObjectKeyFromObject(lost.MutationLease)] = struct{}{}
	}
	var readErr error
	for key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		lease := &coordinationv1.Lease{}
		err := s.readClient().Get(ctx, key, lease)
		if apierrors.IsNotFound(err) {
			for id, lost := range s.interlock.uncertain {
				if client.ObjectKeyFromObject(lost.MutationLease) == key {
					delete(s.interlock.uncertain, id)
				}
			}
			continue
		}
		if err != nil {
			readErr = err
			continue
		}
		if match, ok := s.interlock.resolveAcquisitions(lease); ok {
			if err := s.removeOrRetry(ctx, match, 0); err != nil {
				return err
			}
		}
	}
	if readErr != nil {
		return readErr
	}
	if len(s.interlock.uncertain) > 0 {
		return store.ErrControllerEpochMutationContention
	}
	return nil
}

func (s *Store) scheduleAcquisitionDrain(delay time.Duration) {
	if s.interlock.drainScheduled || len(s.interlock.uncertain) == 0 {
		return
	}
	s.interlock.drainScheduled = true
	time.AfterFunc(delay, func() {
		if err := s.epochMutations.Acquire(context.Background(), 1); err != nil {
			return
		}
		defer s.epochMutations.Release(1)
		s.interlock.drainScheduled = false
		for id, lost := range s.interlock.uncertain {
			if time.Since(lost.writtenAt) >= interlockLifetime {
				delete(s.interlock.uncertain, id)
			}
		}
		if s.interlock.parked == nil && len(s.interlock.uncertain) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), interlockReleaseTimeout)
			defer cancel()
			_ = s.drainAcquisitions(ctx)
		}
		s.scheduleAcquisitionDrain(min(delay*2, interlockReleaseTimeout))
	})
}

package kube

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	epochMutationQueueTimeout = 30 * time.Second
	epochMutationBurst        = 800 * time.Millisecond
	epochHandoffWindow        = store.ControllerEpochHandoffWindow
	maxEpochMutationBatch     = 256
	maxConcurrentMutations    = 32
	epochMutationWorkTimeout  = 20 * time.Second
)

type epochMutationMode uint8

const (
	exclusiveEpochMutation epochMutationMode = iota
	batchedEpochMutation
	recoveryEpochMutation
)

type epochHandoff struct {
	started  time.Time
	released time.Time
}

type epochMutationBatches struct {
	mu      sync.Mutex
	pending *epochMutationBatch
}

type mutationRecord struct {
	kind string
	id   string
}

type epochMutationBatch struct {
	afterCommit  sessionInventory
	permits      chan struct{}
	deadline     time.Time
	sessions     mutationRead[*corev1alpha1.RuntimeSessionControlList]
	prompts      mutationList[*corev1alpha1.PromptAttemptList]
	effects      mutationList[*corev1alpha1.ExternalEffectList]
	publications mutationList[*corev1alpha1.PublicationList]
	fence        store.ControllerEpochFence
	keys         map[mutationRecord]struct{}
	remaining    atomic.Int32
	cancelled    atomic.Bool
	ready        chan struct{}
	snapshot     epochSnapshot
	err          error
}

func (b *epochMutationBatches) join(fence store.ControllerEpochFence, keys ...mutationRecord) (*epochMutationBatch, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	group := b.pending
	leader := group == nil || group.fence != fence || !group.disjoint(keys)
	if leader {
		group = &epochMutationBatch{fence: fence, keys: make(map[mutationRecord]struct{}), ready: make(chan struct{})}
		b.pending = group
	}
	for _, key := range keys {
		group.keys[key] = struct{}{}
	}
	group.remaining.Add(1)
	return group, leader
}

func (group *epochMutationBatch) disjoint(keys []mutationRecord) bool {
	if len(group.keys)+len(keys) > maxEpochMutationBatch {
		return false
	}
	for _, key := range keys {
		if _, exists := group.keys[key]; exists {
			return false
		}
	}
	return true
}

func (b *epochMutationBatches) seal(group *epochMutationBatch) {
	b.mu.Lock()
	if b.pending == group {
		b.pending = nil
	}
	b.mu.Unlock()
	if group.err == nil {
		group.deadline = time.Now().Add(epochMutationWorkTimeout)
		if written := group.snapshot.writtenAt; !written.IsZero() && group.deadline.After(written.Add(interlockWorkLimit)) {
			group.deadline = written.Add(interlockWorkLimit)
		}
	}
	if group.err == nil && group.remaining.Load() > 1 {
		group.prepareReads()
	}
	close(group.ready)
}

func (group *epochMutationBatch) prepareReads() {
	if group.remaining.Load() > maxConcurrentMutations {
		group.permits = make(chan struct{}, maxConcurrentMutations)
	}
	for key := range group.keys {
		switch key.kind {
		case runtimeSessionNamePrefix:
			if group.sessions.done == nil {
				group.sessions.done = make(chan struct{})
			}
		case promptAttemptNamePrefix:
			group.prompts.add(key.id)
		case publicationNamePrefix:
			group.publications.add(key.id)
		case externalEffectNamePrefix:
			group.effects.add(key.id)
		}
	}
}

func (s *Store) requireRecordMutation(ctx context.Context, fence store.ControllerEpochFence, key mutationRecord) (context.Context, epochSnapshot, error) {
	return s.requireMutationBatch(ctx, fence, &s.mutationBatches, key)
}

func (s *Store) requireMutationBatch(ctx context.Context, fence store.ControllerEpochFence, batches *epochMutationBatches, keys ...mutationRecord) (context.Context, epochSnapshot, error) {
	normalized, err := store.NormalizeEpochFence(fence)
	if err != nil {
		return ctx, epochSnapshot{}, err
	}
	wait, cancel := context.WithTimeout(ctx, epochMutationQueueTimeout)
	defer cancel()
	for {
		if err := wait.Err(); err != nil {
			return ctx, epochSnapshot{}, err
		}
		group, leader := batches.join(normalized, keys...)
		if leader {
			_, group.snapshot, group.err = s.lockControllerEpochMutation(wait, normalized, batchedEpochMutation)
			batches.seal(group)
		} else {
			select {
			case <-group.ready:
			case <-wait.Done():
				s.leaveMutationBatch(ctx, group)
				return ctx, epochSnapshot{}, wait.Err()
			}
		}
		if group.err != nil {
			s.leaveMutationBatch(ctx, group)
			if !leader && (errors.Is(group.err, context.Canceled) || errors.Is(group.err, context.DeadlineExceeded)) {
				continue
			}
			return ctx, epochSnapshot{}, group.err
		}
		if err := wait.Err(); err != nil {
			s.leaveMutationBatch(ctx, group)
			return ctx, epochSnapshot{}, err
		}
		return s.admitMutation(ctx, wait, group)
	}
}

func (s *Store) admitMutation(ctx, wait context.Context, group *epochMutationBatch) (context.Context, epochSnapshot, error) {
	snapshot := group.snapshot
	snapshot.batch = group
	snapshot.releaseCtx = epochReleaseContext(ctx)
	active, cancel := context.WithDeadline(ctx, group.deadline)
	if group.permits != nil {
		select {
		case group.permits <- struct{}{}:
		case <-wait.Done():
			cancel()
			s.leaveMutationBatch(ctx, group)
			return ctx, epochSnapshot{}, wait.Err()
		case <-active.Done():
			cancel()
			s.leaveMutationBatch(ctx, group)
			return ctx, epochSnapshot{}, active.Err()
		}
	}
	snapshot.cancel = func() {
		if active.Err() != nil {
			group.cancelled.Store(true)
		}
		cancel()
	}
	if err := wait.Err(); err != nil {
		s.releaseControllerEpochMutation(snapshot)
		return ctx, epochSnapshot{}, err
	}
	if !time.Now().Before(group.deadline) {
		s.releaseControllerEpochMutation(snapshot)
		return ctx, epochSnapshot{}, context.DeadlineExceeded
	}
	if err := active.Err(); err != nil {
		s.releaseControllerEpochMutation(snapshot)
		return ctx, epochSnapshot{}, err
	}
	return active, snapshot, nil
}

func (s *Store) leaveMutationBatch(ctx context.Context, group *epochMutationBatch) {
	if group.remaining.Add(-1) == 0 && group.err == nil {
		snapshot := group.snapshot
		snapshot.releaseCtx = epochReleaseContext(ctx)
		if group.cancelled.Load() {
			snapshot.reusable = false
		}
		s.releaseControllerEpochMutation(snapshot)
	}
}

func (snapshot epochSnapshot) fence() store.ControllerEpochFence {
	return store.ControllerEpochFence{Name: snapshot.Name, Epoch: snapshot.Epoch, HolderID: snapshot.HolderID}
}

func (s *Store) acquireMutationSlot(ctx context.Context, mode epochMutationMode) error {
	if err := s.epochMutations.Acquire(ctx, 1); err != nil {
		return err
	}
	if mode == batchedEpochMutation && !s.interlock.enabled {
		if err := s.handoff.wait(ctx); err != nil {
			s.epochMutations.Release(1)
			return err
		}
	}
	return nil
}

func (s *Store) releaseMutationSlot() {
	s.handoff.released = time.Now()
	s.epochMutations.Release(1)
}

func (p *epochHandoff) wait(ctx context.Context) error {
	now := time.Now()
	remaining := epochHandoffWindow - now.Sub(p.released)
	if p.started.IsZero() || remaining <= 0 {
		p.started = now
		return nil
	}
	if now.Sub(p.started) < epochMutationBurst {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		p.started = time.Now()
		return ctx.Err()
	}
}

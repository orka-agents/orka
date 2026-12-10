package controller

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	acpDeletionStageReady            = "deletion-ready"
	acpDeletionCleanupAttemptTimeout = time.Minute
	acpDeletionFailureBaseDelay      = time.Second
	acpDeletionFailureMaxDelay       = 10 * time.Minute
	acpDeletionHoldMaxDelay          = 30 * time.Second
	acpDeletionRetryEntryTTL         = 2 * acpDeletionFailureMaxDelay
)

type acpDeletionOutcome struct {
	stage     string
	hold      string
	holdDelay time.Duration
	err       error
}

func (o acpDeletionOutcome) blocked() bool {
	return o.stage != ""
}

func (o acpDeletionOutcome) signature() string {
	if o.err != nil {
		return o.stage + "\x00error\x00" + o.err.Error()
	}
	return o.stage + "\x00hold\x00" + o.hold
}

type acpDeletionEvidence struct {
	generation      int64
	resourceVersion string
	epoch           int64
	attemptVersion  int64
	attemptState    string
}

type acpDeletionRetryEntry struct {
	signature string
	evidence  acpDeletionEvidence
	count     int
	nextAt    time.Time
	seenAt    time.Time
}

type acpDeletionRetryDecision struct {
	delay       time.Duration
	returnError bool
	log         bool
	count       int
}

type acpDeletionRetryState struct {
	mu      sync.Mutex
	entries map[types.UID]*acpDeletionRetryEntry
	now     func() time.Time
}

func (s *acpDeletionRetryState) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *acpDeletionRetryState) prune(now time.Time) {
	for key, entry := range s.entries {
		if now.Sub(entry.seenAt) > acpDeletionRetryEntryTTL {
			delete(s.entries, key)
		}
	}
}

func (s *acpDeletionRetryState) pending(uid types.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	s.prune(now)
	entry, ok := s.entries[uid]
	return ok && entry.nextAt.After(now)
}

func (s *acpDeletionRetryState) tracked(uid types.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.clock())
	_, ok := s.entries[uid]
	return ok
}

func (s *acpDeletionRetryState) wait(uid types.UID, evidence acpDeletionEvidence) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	s.prune(now)
	entry, ok := s.entries[uid]
	if !ok {
		return 0
	}
	if entry.evidence != evidence {
		delete(s.entries, uid)
		return 0
	}
	remaining := entry.nextAt.Sub(now)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

func (s *acpDeletionRetryState) forget(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, uid)
}

func (s *acpDeletionRetryState) record(uid types.UID, outcome acpDeletionOutcome, evidence acpDeletionEvidence) acpDeletionRetryDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if s.entries == nil {
		s.entries = make(map[types.UID]*acpDeletionRetryEntry)
	}
	s.prune(now)
	signature := outcome.signature()
	entry, ok := s.entries[uid]
	distinct := !ok || entry.signature != signature || entry.evidence != evidence
	if distinct {
		entry = &acpDeletionRetryEntry{signature: signature, evidence: evidence}
		s.entries[uid] = entry
	}
	entry.count++
	entry.seenAt = now
	decision := acpDeletionRetryDecision{count: entry.count}
	switch {
	case outcome.err == nil:
		decision.delay = acpDeletionGrowingDelay(outcome.holdDelay, acpDeletionHoldMaxDelay, entry.count)
	case entry.count == 1:
		decision.returnError = true
	default:
		decision.delay = acpDeletionGrowingDelay(acpDeletionFailureBaseDelay, acpDeletionFailureMaxDelay, entry.count-1)
		decision.log = entry.count == 2
	}
	entry.nextAt = now
	if outcome.err != nil {
		entry.nextAt = now.Add(decision.delay)
	}
	return decision
}

func acpDeletionGrowingDelay(base, maximum time.Duration, count int) time.Duration {
	if base <= 0 {
		base = acpDeletionFailureBaseDelay
	}
	delay := base
	for i := 1; i < count && delay < maximum; i++ {
		delay *= 2
	}
	return min(delay, maximum)
}

func (r *TaskReconciler) acpDeletionEvidence(ctx context.Context, task *corev1alpha1.Task, readAttempt bool) acpDeletionEvidence {
	evidence := acpDeletionEvidence{generation: task.Generation, resourceVersion: task.ResourceVersion}
	if current, ok := r.ControllerEpochManager.Current(); ok {
		evidence.epoch = current.Epoch
	}
	if !readAttempt || r.DurableControlStore == nil || task.Spec.Type != corev1alpha1.TaskTypeAgent ||
		task.Status.Execution == nil || task.Status.Execution.Attempt < 1 {
		return evidence
	}
	attemptID, err := promptAttemptIDFromTaskUID(task, acpTaskControlUID(task))
	if err != nil {
		return evidence
	}
	readCtx, cancel := context.WithTimeout(ctx, acpDeletionCleanupAttemptTimeout)
	defer cancel()
	attempt, err := r.DurableControlStore.GetPromptAttempt(readCtx, attemptID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		evidence.attemptState = "absent"
	case err != nil:
		evidence.attemptState = "unreadable"
	case attempt != nil:
		evidence.attemptVersion = attempt.Version
		evidence.attemptState = string(attempt.ExecutionState) + "/" + string(attempt.DeliveryState)
	}
	return evidence
}

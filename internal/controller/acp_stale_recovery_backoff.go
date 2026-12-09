package controller

import (
	"time"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	acpStaleRecoveryInitialBackoff = 2 * time.Second
	acpStaleRecoveryMaxBackoff     = time.Minute
)

type acpStaleRecoveryRetry struct {
	delay     time.Duration
	notBefore time.Time
}

func (d *ACPDispatcher) staleRecoveryCandidates(
	tasks []corev1alpha1.Task, fence store.ControllerEpochFence, now time.Time,
) []*corev1alpha1.Task {
	stale := make([]*corev1alpha1.Task, 0)
	live := make(map[types.UID]struct{})
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range tasks {
		task := &tasks[i]
		if !taskDispatchableByACP(task) || task.Status.Execution == nil || terminalTaskAwaitsRecordAcknowledgement(task) ||
			(task.Status.Execution.ControllerEpoch >= fence.Epoch && !acpTaskHasUnvalidatedSourceIdentity(task)) {
			continue
		}
		live[task.UID] = struct{}{}
		if retry, backingOff := d.staleRecoveryRetries[task.UID]; backingOff && now.Before(retry.notBefore) {
			continue
		}
		stale = append(stale, task.DeepCopy())
	}
	for uid := range d.staleRecoveryRetries {
		if _, ok := live[uid]; !ok {
			delete(d.staleRecoveryRetries, uid)
		}
	}
	return stale
}

func (d *ACPDispatcher) staleRecoveryInitialBackoff() time.Duration {
	if d.Interval > 0 && d.Interval < acpStaleRecoveryInitialBackoff {
		return d.Interval
	}
	return acpStaleRecoveryInitialBackoff
}

func (d *ACPDispatcher) recordStaleRecoveryAttempt(uid types.UID, failed bool, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !failed {
		delete(d.staleRecoveryRetries, uid)
		return
	}
	delay := min(max(2*d.staleRecoveryRetries[uid].delay, d.staleRecoveryInitialBackoff()), acpStaleRecoveryMaxBackoff)
	if d.staleRecoveryRetries == nil {
		d.staleRecoveryRetries = make(map[types.UID]acpStaleRecoveryRetry)
	}
	d.staleRecoveryRetries[uid] = acpStaleRecoveryRetry{delay: delay, notBefore: now.Add(delay)}
}

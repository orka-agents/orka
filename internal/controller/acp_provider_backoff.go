/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	v2eventjournal "github.com/orka-agents/orka/internal/harness/v2/eventjournal"
	"github.com/orka-agents/orka/internal/metrics"
)

const (
	acpProviderRateLimitCode = harnessv2.ProviderRateLimitedCode

	acpProviderBackoffMinRetryAfter = time.Duration(harnessv2.ProviderBackoffMinRetryAfterSeconds) * time.Second
	acpProviderBackoffMaxRetryAfter = time.Duration(harnessv2.MaxFailedRetryAfterSeconds) * time.Second
	acpProviderBackoffMaxEntries    = 256
)

type acpProviderBackoff struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func acpProviderBackoffKey(pool *corev1alpha1.RuntimePool) string {
	if pool == nil {
		return ""
	}
	kind, model := strings.TrimSpace(pool.Spec.Runtime.Profile.ProviderKind), strings.TrimSpace(pool.Spec.Runtime.Profile.Model)
	if kind == "" || model == "" {
		return ""
	}
	return kind + "/" + model
}

func (b *acpProviderBackoff) start(key string, retryAfter time.Duration, now time.Time) (time.Time, bool) {
	if key == "" || retryAfter < acpProviderBackoffMinRetryAfter {
		return time.Time{}, false
	}
	retryAfter = min(retryAfter, acpProviderBackoffMaxRetryAfter)
	deadline := now.Add(retryAfter)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = make(map[string]time.Time)
	}
	for existing, expires := range b.until {
		if !expires.After(now) {
			delete(b.until, existing)
		}
	}
	if current, ok := b.until[key]; ok && !current.Before(deadline) {
		return current, false
	}
	if _, ok := b.until[key]; !ok && len(b.until) >= acpProviderBackoffMaxEntries {
		return time.Time{}, false
	}
	b.until[key] = deadline
	return deadline, true
}

func (b *acpProviderBackoff) blocked(key string, now time.Time) bool {
	return !b.deadline(key, now).IsZero()
}

func (b *acpProviderBackoff) deadline(key string, now time.Time) time.Time {
	if key == "" {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	deadline, ok := b.until[key]
	if !ok {
		return time.Time{}
	}
	if !deadline.After(now) {
		delete(b.until, key)
		return time.Time{}
	}
	return deadline
}

func acpPromptFailureClassification(terminal harnessv2.Event) (corev1alpha1.TaskExecutionReason, string, time.Duration) {
	if terminal.Type != harnessv2.EventFailed || terminal.Failed == nil || terminal.Failed.Code != acpProviderRateLimitCode {
		return acpPromptFailedReason, acpPromptFailedMessage, 0
	}
	return acpProviderRateLimitedFailure(terminal.Failed.RetryAfterSeconds)
}

func acpProviderRateLimitedFailure(retryAfterSeconds int64) (corev1alpha1.TaskExecutionReason, string, time.Duration) {
	retryAfterSeconds = min(max(retryAfterSeconds, 0), harnessv2.MaxFailedRetryAfterSeconds)
	message := acpProviderRateLimitedMessage
	if retryAfterSeconds > 0 {
		message = fmt.Sprintf("%s (retry after %ds)", message, retryAfterSeconds)
	}
	return corev1alpha1.TaskExecutionReasonProviderRateLimited, message, time.Duration(retryAfterSeconds) * time.Second
}

const acpProviderRateLimitedMessage = "rate limited by provider"

func (b *acpProviderBackoff) active(now time.Time) map[string]time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.until) == 0 {
		return nil
	}
	active := make(map[string]time.Time, len(b.until))
	for key, deadline := range b.until {
		if deadline.After(now) {
			active[key] = deadline
		} else {
			delete(b.until, key)
		}
	}
	return active
}

func (d *ACPDispatcher) startProviderBackoff(ctx context.Context, task *corev1alpha1.Task, pool *corev1alpha1.RuntimePool, terminal harnessv2.Event) {
	_, _, retryAfter := acpPromptFailureClassification(terminal)
	key := acpProviderBackoffKey(pool)
	deadline, started := d.providerBackoff.start(key, retryAfter, time.Now())
	if !started {
		return
	}
	metrics.ACPProviderRateLimitBackoffsTotal.WithLabelValues(pool.Spec.Runtime.Profile.ProviderKind).Inc()
	logf.FromContext(ctx).Info(
		"ACP provider rate limited; holding new prompts for the provider until the retry-after expires",
		"namespace", task.Namespace, "task", task.Name, "provider", key,
		"retryAfter", retryAfter.String(), "until", deadline.UTC().Format(time.RFC3339),
	)
}

var errACPProviderBackoff = errors.New("ACP provider is rate limited")

func (d *ACPDispatcher) reconcileProviderWaits(ctx context.Context, queued []*corev1alpha1.Task) map[types.NamespacedName]bool {
	active := len(d.providerBackoff.active(time.Now())) > 0
	type poolLookup struct {
		provider string
		err      error
	}
	pools := make(map[types.NamespacedName]poolLookup)
	deferred := make(map[types.NamespacedName]bool)
	for _, task := range queued {
		poolName := strings.TrimSpace(task.Status.Execution.RuntimePoolName)
		waiting := task.Status.Execution.Reason == corev1alpha1.TaskExecutionReasonWaitingForProvider
		if poolName == "" || (!active && !waiting) {
			continue
		}
		poolKey := types.NamespacedName{Namespace: task.Namespace, Name: poolName}
		lookup, found := pools[poolKey]
		if !found {
			pool := &corev1alpha1.RuntimePool{}
			if err := d.Client.Get(ctx, poolKey, pool); err == nil {
				lookup.provider = acpProviderBackoffKey(pool)
			} else {
				lookup.err = client.IgnoreNotFound(err)
			}
			pools[poolKey] = lookup
			if lookup.err != nil {
				deferred[poolKey] = true
				logf.FromContext(ctx).Error(lookup.err, "resolve RuntimePool for provider rate-limit backoff", "pool", poolKey)
			}
		}
		if lookup.err != nil {
			continue
		}
		if deadline := d.providerBackoff.deadline(lookup.provider, time.Now()); !deadline.IsZero() {
			deferred[poolKey] = true
			d.holdForProviderBackoff(ctx, task, lookup.provider, deadline)
		} else if waiting {
			if err := d.patchExecution(ctx, task, func(status *corev1alpha1.TaskExecutionStatus) {
				if acpProviderWaitState(status.State) && status.Reason == corev1alpha1.TaskExecutionReasonWaitingForProvider {
					status.Reason, status.Message = "", ""
				}
			}); err != nil {
				logf.FromContext(ctx).Error(err, "clear the provider rate-limit hold", "task", task.Name)
			}
		}
	}
	return deferred
}

func acpProviderWaitState(state corev1alpha1.TaskExecutionState) bool {
	return state == corev1alpha1.TaskExecutionStateQueued || state == corev1alpha1.TaskExecutionStateReserved
}

func (d *ACPDispatcher) holdForProviderBackoff(
	ctx context.Context,
	task *corev1alpha1.Task,
	key string,
	deadline time.Time,
) {
	if task.Status.Execution != nil && task.Status.Execution.Reason == corev1alpha1.TaskExecutionReasonWaitingForProvider {
		return
	}
	changed := false
	if err := d.patchExecution(ctx, task, func(status *corev1alpha1.TaskExecutionStatus) {
		changed = acpProviderWaitState(status.State) && status.Reason != corev1alpha1.TaskExecutionReasonWaitingForProvider
		if changed {
			status.Reason = corev1alpha1.TaskExecutionReasonWaitingForProvider
			status.Message = acpProviderRateLimitHoldMessage
		}
	}); err != nil {
		logf.FromContext(ctx).Error(err, "record the provider rate-limit hold on the ACP task", "namespace", task.Namespace, "task", task.Name)
		return
	}
	if !changed {
		return
	}
	provider, _, _ := strings.Cut(key, "/")
	metrics.ACPProviderRateLimitHeldTasksTotal.WithLabelValues(provider).Inc()
	logf.FromContext(ctx).Info(
		"ACP task held until the provider rate limit clears",
		"namespace", task.Namespace, "task", task.Name, "provider", key, "until", deadline.UTC().Format(time.RFC3339),
	)

}

const acpProviderRateLimitHoldMessage = "waiting for the provider rate limit to clear"

func evidenceFailedEvent(evidence *v2eventjournal.PromptTerminalEvidence) harnessv2.Event {
	event := harnessv2.Event{Type: evidence.TerminalEvent}
	if evidence.TerminalEvent == harnessv2.EventFailed && evidence.ProviderRateLimited {
		event.Failed = &harnessv2.FailedEvent{
			Code: acpProviderRateLimitCode, RetryAfterSeconds: evidence.FailureRetryAfterSeconds,
		}
	}
	return event
}

func failedSettlementEvent(settlement harnessv2.PromptSettlement) harnessv2.Event {
	event := harnessv2.Event{Type: settlement.TerminalEvent}
	if settlement.TerminalEvent == harnessv2.EventFailed && settlement.ProviderRateLimit != nil {
		event.Failed = &harnessv2.FailedEvent{
			Code: acpProviderRateLimitCode, RetryAfterSeconds: settlement.ProviderRateLimit.RetryAfterSeconds,
		}
	}
	return event
}

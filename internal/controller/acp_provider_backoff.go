/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	v2eventjournal "github.com/orka-agents/orka/internal/harness/v2/eventjournal"
	"github.com/orka-agents/orka/internal/metrics"
)

const (
	acpProviderRateLimitCode = "provider_rate_limited"

	acpProviderBackoffMinRetryAfter = 30 * time.Second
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
	if key == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	deadline, ok := b.until[key]
	if !ok {
		return false
	}
	if !deadline.After(now) {
		delete(b.until, key)
		return false
	}
	return true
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

func (d *ACPDispatcher) providerBackoffPoolKeys(ctx context.Context, blocked map[string]time.Time) map[types.NamespacedName]string {
	if len(blocked) == 0 {
		return nil
	}
	var pools corev1alpha1.RuntimePoolList
	if err := d.Client.List(ctx, &pools); err != nil {
		logf.FromContext(ctx).Error(err, "list RuntimePools for the provider rate-limit backoff")
		return nil
	}
	keys := make(map[types.NamespacedName]string, len(pools.Items))
	for i := range pools.Items {
		pool := &pools.Items[i]
		if key := acpProviderBackoffKey(pool); key != "" {
			if _, held := blocked[key]; held {
				keys[types.NamespacedName{Namespace: pool.Namespace, Name: pool.Name}] = key
			}
		}
	}
	return keys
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
	provider, _, _ := strings.Cut(key, "/")
	metrics.ACPProviderRateLimitHeldTasksTotal.WithLabelValues(provider).Inc()
	logf.FromContext(ctx).Info(
		"ACP task held until the provider rate limit clears",
		"namespace", task.Namespace, "task", task.Name, "provider", key, "until", deadline.UTC().Format(time.RFC3339),
	)
	if err := d.patchExecution(ctx, task, func(status *corev1alpha1.TaskExecutionStatus) {
		if status.State != corev1alpha1.TaskExecutionStateQueued {
			return
		}
		status.Reason = corev1alpha1.TaskExecutionReasonWaitingForProvider
		status.Message = acpProviderRateLimitHoldMessage
	}); err != nil {
		logf.FromContext(ctx).Error(err, "record the provider rate-limit hold on the ACP task", "namespace", task.Namespace, "task", task.Name)
	}
}

const acpProviderRateLimitHoldMessage = "waiting for the provider rate limit to clear"

func evidenceFailedEvent(evidence *v2eventjournal.PromptTerminalEvidence) harnessv2.Event {
	event := harnessv2.Event{Type: evidence.TerminalEvent}
	if evidence.TerminalEvent == harnessv2.EventFailed && evidence.FailureCode == acpProviderRateLimitCode {
		event.Failed = &harnessv2.FailedEvent{
			Code: evidence.FailureCode, RetryAfterSeconds: evidence.FailureRetryAfterSeconds,
		}
	}
	return event
}

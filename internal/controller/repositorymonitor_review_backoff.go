package controller

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorSkipReasonReviewBackoff          = "review_backoff"
	repositoryMonitorSkipReasonReviewFailedRepeatedly = "review_failed_repeatedly"
	repositoryMonitorReviewFailedRepeatedlyEvent      = "review_failed_repeatedly"

	repositoryMonitorDefaultMaxFailedAttempts       = 3
	repositoryMonitorMaxFailedAttemptsLimit         = 20
	repositoryMonitorDefaultFailedAttemptBackoff    = time.Minute
	repositoryMonitorDefaultMaxFailedAttemptBackoff = time.Hour
	repositoryMonitorFailedAttemptBackoffLimit      = 168 * time.Hour
	repositoryMonitorFailedAttemptJitterDivisor     = 4
	repositoryMonitorReviewResetEventPageSize       = 50
	repositoryMonitorReviewResetEventPages          = 4
	repositoryMonitorReviewResetCommandLookup       = 10
)

type repositoryMonitorReviewFailureState struct {
	Failures      int
	MaxAttempts   int
	LastFailureAt time.Time
	NextAttemptAt time.Time
}

func (s repositoryMonitorReviewFailureState) exhausted() bool {
	return s.Failures > 0 && s.Failures >= s.MaxAttempts
}

func (s repositoryMonitorReviewFailureState) backingOff(now time.Time) bool {
	return s.Failures > 0 && !s.exhausted() && now.Before(s.NextAttemptAt)
}

func repositoryMonitorReviewMaxFailedAttempts(spec corev1alpha1.RepositoryMonitorSpec) int {
	limit := spec.Review.MaxFailedAttempts
	if limit == nil || *limit < 1 || *limit > repositoryMonitorMaxFailedAttemptsLimit {
		return repositoryMonitorDefaultMaxFailedAttempts
	}
	return int(*limit)
}

func repositoryMonitorReviewFailedAttemptBackoffBounds(spec corev1alpha1.RepositoryMonitorSpec) (time.Duration, time.Duration) {
	base := repositoryMonitorDefaultFailedAttemptBackoff
	if value := spec.Review.FailedAttemptBackoff; value != nil && value.Duration > 0 && value.Duration <= repositoryMonitorFailedAttemptBackoffLimit {
		base = value.Duration
	}
	ceiling := repositoryMonitorDefaultMaxFailedAttemptBackoff
	if value := spec.Review.MaxFailedAttemptBackoff; value != nil && value.Duration > 0 && value.Duration <= repositoryMonitorFailedAttemptBackoffLimit {
		ceiling = value.Duration
	}
	if ceiling < base {
		return repositoryMonitorDefaultFailedAttemptBackoff, repositoryMonitorDefaultMaxFailedAttemptBackoff
	}
	return base, ceiling
}

func repositoryMonitorReviewFailedAttemptDelay(spec corev1alpha1.RepositoryMonitorSpec, failures int, seed string) time.Duration {
	if failures < 1 {
		return 0
	}
	base, ceiling := repositoryMonitorReviewFailedAttemptBackoffBounds(spec)
	delay := base
	for i := 1; i < failures && delay < ceiling; i++ {
		if delay > ceiling/2 {
			delay = ceiling
			break
		}
		delay *= 2
	}
	delay = min(delay, ceiling)
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	jitter := time.Duration(hash.Sum64() % uint64(delay/repositoryMonitorFailedAttemptJitterDivisor+1))
	if jitter > ceiling-delay {
		return ceiling - jitter
	}
	return delay + jitter
}

func repositoryMonitorReviewFailureStateFromRecords(spec corev1alpha1.RepositoryMonitorSpec, records []store.ReviewRecord, resetAt time.Time) repositoryMonitorReviewFailureState {
	state := repositoryMonitorReviewFailureState{MaxAttempts: repositoryMonitorReviewMaxFailedAttempts(spec)}
	seed := ""
	for i := range records {
		record := &records[i]
		if strings.TrimSpace(record.Verdict) != repositoryMonitorReviewVerdictFailed {
			break
		}
		if !resetAt.IsZero() && !record.CreatedAt.After(resetAt) {
			break
		}
		if state.Failures == 0 {
			state.LastFailureAt = record.CreatedAt
			seed = record.ID
		}
		state.Failures++
		if state.Failures >= state.MaxAttempts {
			break
		}
	}
	if state.Failures > 0 {
		state.NextAttemptAt = state.LastFailureAt.Add(repositoryMonitorReviewFailedAttemptDelay(spec, state.Failures, seed))
	}
	return state
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewFailureStateFor(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, headSHA string) (repositoryMonitorReviewFailureState, error) {
	maxAttempts := repositoryMonitorReviewMaxFailedAttempts(monitor.Spec)
	if r.Store == nil || strings.TrimSpace(headSHA) == "" {
		return repositoryMonitorReviewFailureState{MaxAttempts: maxAttempts}, nil
	}
	records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Kind:        repositoryMonitorPullRequestKind,
		Number:      number,
		HeadSHA:     headSHA,
		Limit:       maxAttempts,
	})
	if err != nil {
		return repositoryMonitorReviewFailureState{}, err
	}
	if len(records) == 0 || strings.TrimSpace(records[0].Verdict) != repositoryMonitorReviewVerdictFailed {
		return repositoryMonitorReviewFailureState{MaxAttempts: maxAttempts}, nil
	}
	resetAt, err := r.repositoryMonitorReviewFailureResetAt(ctx, monitor, number, headSHA)
	if err != nil {
		return repositoryMonitorReviewFailureState{}, err
	}
	return repositoryMonitorReviewFailureStateFromRecords(monitor.Spec, records, resetAt), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewFailureResetAt(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, headSHA string) (time.Time, error) {
	var resetAt time.Time
	for _, status := range []string{repositoryMonitorCommandAccepted, repositoryMonitorCommandProcessed, repositoryMonitorCommandCompleted} {
		commands, _, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			Kind:        repositoryMonitorPullRequestKind,
			Number:      number,
			Intent:      repositoryMonitorCommandIntentReview,
			Status:      status,
			Limit:       repositoryMonitorReviewResetCommandLookup,
		})
		if err != nil {
			return time.Time{}, err
		}
		for i := range commands {
			if repositoryMonitorCommandResetsReviewFailures(&commands[i]) {
				if commands[i].CreatedAt.After(resetAt) {
					resetAt = commands[i].CreatedAt
				}
				break
			}
		}
	}
	requestReset, found, err := r.repositoryMonitorRequestedReviewResetAt(ctx, monitor, number, headSHA)
	if err != nil {
		return time.Time{}, err
	}
	if found && requestReset.After(resetAt) {
		resetAt = requestReset
	}
	return resetAt, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRequestedReviewResetAt(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, headSHA string) (time.Time, bool, error) {
	if r.Store == nil || strings.TrimSpace(headSHA) == "" {
		return time.Time{}, false, nil
	}
	cursor := ""
	for range repositoryMonitorReviewResetEventPages {
		events, next, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			ItemKind:    repositoryMonitorPullRequestKind,
			ItemNumber:  number,
			EventType:   repositoryMonitorEventReviewFailuresReset,
			Limit:       repositoryMonitorReviewResetEventPageSize,
			Cursor:      cursor,
		})
		if err != nil {
			return time.Time{}, false, err
		}
		for i := range events {
			if events[i].ItemSHA == headSHA {
				return events[i].CreatedAt, true, nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	return time.Time{}, false, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewFailedRepeatedlyAnnounced(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, headSHA string, lastFailureAt time.Time) (bool, error) {
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		ItemKind:    repositoryMonitorPullRequestKind,
		ItemNumber:  number,
		EventType:   repositoryMonitorReviewFailedRepeatedlyEvent,
		Limit:       1,
	})
	if err != nil {
		return false, err
	}
	return len(events) > 0 && events[0].ItemSHA == headSHA && !events[0].CreatedAt.Before(lastFailureAt), nil
}

func repositoryMonitorCommandResetsReviewFailures(command *store.CommandEvent) bool {
	if command.Source == repositoryMonitorControllerPolicySource {
		return false
	}
	switch command.Status {
	case repositoryMonitorCommandAccepted, repositoryMonitorCommandProcessed, repositoryMonitorCommandCompleted:
		return true
	default:
		return false
	}
}

func repositoryMonitorReviewFailureSkipReason(state repositoryMonitorReviewFailureState, now time.Time) string {
	switch {
	case state.exhausted():
		return repositoryMonitorSkipReasonReviewFailedRepeatedly
	case state.backingOff(now):
		return repositoryMonitorSkipReasonReviewBackoff
	default:
		return ""
	}
}

func repositoryMonitorReviewFailureReadiness(state repositoryMonitorReviewFailureState, now time.Time) (string, string, bool) {
	switch {
	case state.exhausted():
		return repositoryMonitorStatusFailure, fmt.Sprintf("Review failed %d times on this commit. Push a new commit or send a review command to retry.", state.Failures), true
	case state.backingOff(now):
		return repositoryMonitorStatusPending, fmt.Sprintf("Review failed %d time(s); retrying after %s.", state.Failures, state.NextAttemptAt.UTC().Format("15:04 UTC")), true
	default:
		return "", "", false
	}
}

type repositoryMonitorRepairFailureState struct {
	ConsecutiveFailures          int
	InfrastructureFailures       int
	MaxAttempts                  int
	MaxInfrastructureFailures    int
	LastFailureAt                time.Time
	LastFailureWasInfrastructure bool
	NextAttemptAt                time.Time
}

func (s repositoryMonitorRepairFailureState) totalFailures() int {
	return s.ConsecutiveFailures + s.InfrastructureFailures
}

func (s repositoryMonitorRepairFailureState) parked() bool {
	return (s.ConsecutiveFailures > 0 && s.ConsecutiveFailures >= s.MaxAttempts) ||
		(s.InfrastructureFailures > 0 && s.InfrastructureFailures >= s.MaxInfrastructureFailures)
}

func (s repositoryMonitorRepairFailureState) parkedDetail(headSHA string) string {
	if s.ConsecutiveFailures > 0 && s.ConsecutiveFailures >= s.MaxAttempts {
		return fmt.Sprintf("repairs parked after %d consecutive failures on head %s; push a new commit or send an explicit repair command to retry", s.ConsecutiveFailures, headSHA)
	}
	return fmt.Sprintf("repairs parked after %d consecutive infrastructure failures on head %s; push a new commit or send an explicit repair command to retry", s.InfrastructureFailures, headSHA)
}

func (s repositoryMonitorRepairFailureState) backingOff(now time.Time) bool {
	return s.totalFailures() > 0 && !s.parked() && now.Before(s.NextAttemptAt)
}

func repositoryMonitorRepairMaxFailedAttempts(spec corev1alpha1.RepositoryMonitorSpec) int {
	return repositoryMonitorRepairDefaultMaxRetryableFailures
}

func repositoryMonitorRepairFailedAttemptDelay(spec corev1alpha1.RepositoryMonitorSpec, failures int, seed string) time.Duration {
	if failures < 1 {
		return 0
	}
	base, ceiling := repositoryMonitorReviewFailedAttemptBackoffBounds(spec)
	if base <= 0 {
		base = repositoryMonitorRepairDefaultBaseBackoff
	}
	if ceiling < base {
		ceiling = repositoryMonitorRepairDefaultMaxBackoff
	}
	delay := base
	for i := 1; i < failures && delay < ceiling; i++ {
		if delay > ceiling/2 {
			delay = ceiling
			break
		}
		delay *= 2
	}
	delay = min(delay, ceiling)
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	jitter := time.Duration(hash.Sum64() % uint64(delay/repositoryMonitorFailedAttemptJitterDivisor+1))
	if jitter > ceiling-delay {
		return ceiling - jitter
	}
	return delay + jitter
}

func repositoryMonitorRepairFailureStateFromJobs(
	spec corev1alpha1.RepositoryMonitorSpec,
	jobs []store.RepairJob,
	currentHeadSHA string,
	currentJobID string,
	resetAt time.Time,
) repositoryMonitorRepairFailureState {
	state := repositoryMonitorRepairFailureState{
		MaxAttempts:               repositoryMonitorRepairMaxFailedAttempts(spec),
		MaxInfrastructureFailures: repositoryMonitorRepairDefaultMaxInfrastructureFailures,
	}
	currentHeadSHA = strings.TrimSpace(currentHeadSHA)
	jobs = slices.Clone(jobs)
	slices.SortStableFunc(jobs, func(a, b store.RepairJob) int {
		return repositoryMonitorRepairJobSettledAt(&b).Compare(repositoryMonitorRepairJobSettledAt(&a))
	})
	seed := ""
	for i := range jobs {
		job := &jobs[i]
		if strings.TrimSpace(currentJobID) != "" && job.ID == currentJobID {
			continue
		}
		if currentHeadSHA != "" && strings.TrimSpace(job.HeadSHA) != currentHeadSHA {
			continue
		}
		ts := repositoryMonitorRepairJobSettledAt(job)
		if !resetAt.IsZero() && !ts.After(resetAt) {
			break
		}
		switch strings.TrimSpace(job.Phase) {
		case repositoryMonitorRepairPhaseSucceeded:
			return finalizeRepositoryMonitorRepairFailureState(spec, state, seed)
		case repositoryMonitorRepairPhaseFailed:
		default:
			continue
		}
		if job.LastError == repositoryMonitorIssueSkipStoppedByCommand || job.LastError == repairbudget.PreStartFailureReason {
			continue
		}
		if state.totalFailures() == 0 {
			state.LastFailureAt = ts
			seed = job.ID
			state.LastFailureWasInfrastructure = repairbudget.InfrastructureFailureClass(job.LastError) != ""
		}
		if repairbudget.InfrastructureFailureClass(job.LastError) != "" {
			state.InfrastructureFailures++
		} else {
			state.ConsecutiveFailures++
		}
		if state.parked() {
			break
		}
	}
	return finalizeRepositoryMonitorRepairFailureState(spec, state, seed)
}

func repositoryMonitorRepairJobSettledAt(job *store.RepairJob) time.Time {
	if job.CompletedAt != nil && !job.CompletedAt.IsZero() {
		return *job.CompletedAt
	}
	if !job.UpdatedAt.IsZero() {
		return job.UpdatedAt
	}
	return job.CreatedAt
}

func finalizeRepositoryMonitorRepairFailureState(spec corev1alpha1.RepositoryMonitorSpec, state repositoryMonitorRepairFailureState, seed string) repositoryMonitorRepairFailureState {
	if state.totalFailures() > 0 && !state.LastFailureAt.IsZero() {
		failures := state.ConsecutiveFailures
		if state.LastFailureWasInfrastructure {
			failures = state.InfrastructureFailures
		}
		state.NextAttemptAt = state.LastFailureAt.Add(repositoryMonitorRepairFailedAttemptDelay(spec, failures, seed))
	}
	return state
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorMutationStatusSuperseded = "superseded"
	repositoryMonitorMutationRetryHorizon     = 24 * time.Hour
	repositoryMonitorMutationRetryMaxBackoff  = 6 * time.Hour
	repositoryMonitorMutationRetryGroupLimit  = 10
	repositoryMonitorMutationRetryBudget      = time.Minute

	repositoryMonitorRunFailureGitHubRateLimited = "github_rate_limited"
)

type repositoryMonitorMutationRetryPass struct {
	reconciler *RepositoryMonitorReconciler
	monitor    *corev1alpha1.RepositoryMonitor
	now        time.Time
	retried    int
	stopped    bool
	errs       []error
	nextRetry  time.Duration
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorAbandonedMutations(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) time.Duration {
	if r == nil || r.Store == nil || monitor == nil {
		return 0
	}
	now := time.Now()
	if !r.claimRepositoryMonitorMutationRetry(monitor, now) {
		return 0
	}
	pass := &repositoryMonitorMutationRetryPass{reconciler: r, monitor: monitor, now: now}
	if err := r.retryRepositoryMonitorIssueStatusComments(ctx, pass); err != nil {
		pass.errs = append(pass.errs, err)
	}
	if err := r.retryRepositoryMonitorExternalThreadMutations(ctx, pass); err != nil {
		pass.errs = append(pass.errs, err)
	}
	r.stampRepositoryMonitorMutationRetry(monitor, time.Now())
	if err := errors.Join(pass.errs...); err != nil {
		fields := append([]any{"repositoryMonitor", monitor.Name, "state", repositoryMonitorRunFailureState(err)}, repositoryMonitorSafeErrorFields(err)...)
		log.FromContext(ctx).WithName("repositorymonitor").Info("could not retry unsettled GitHub mutations", fields...)
	}
	return pass.nextRetry
}

func repositoryMonitorMutationRetryKey(monitor *corev1alpha1.RepositoryMonitor) string {
	return monitor.Namespace + "/" + monitor.Name
}

func (r *RepositoryMonitorReconciler) claimRepositoryMonitorMutationRetry(monitor *corev1alpha1.RepositoryMonitor, now time.Time) bool {
	key := repositoryMonitorMutationRetryKey(monitor)
	r.mutationRetryMu.Lock()
	defer r.mutationRetryMu.Unlock()
	if last, ok := r.mutationRetryAt[key]; ok && now.Sub(last) < repositoryMonitorMutationGraceWindow(r) {
		return false
	}
	if r.mutationRetryAt == nil {
		r.mutationRetryAt = map[string]time.Time{}
	}
	r.mutationRetryAt[key] = now
	for groupKey, attempted := range r.mutationRetryGroupAt {
		if now.Sub(attempted) > repositoryMonitorMutationRetryHorizon {
			delete(r.mutationRetryGroupAt, groupKey)
		}
	}
	return true
}

func (r *RepositoryMonitorReconciler) stampRepositoryMonitorMutationRetry(monitor *corev1alpha1.RepositoryMonitor, now time.Time) {
	r.mutationRetryMu.Lock()
	defer r.mutationRetryMu.Unlock()
	r.mutationRetryAt[repositoryMonitorMutationRetryKey(monitor)] = now
}

func (r *RepositoryMonitorReconciler) repositoryMonitorMutationGroupAttempt(groupKey string) time.Time {
	r.mutationRetryMu.Lock()
	defer r.mutationRetryMu.Unlock()
	return r.mutationRetryGroupAt[groupKey]
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorMutationGroupAttempt(groupKey string, attempted time.Time, settled bool) {
	r.mutationRetryMu.Lock()
	defer r.mutationRetryMu.Unlock()
	if settled {
		delete(r.mutationRetryGroupAt, groupKey)
		return
	}
	if r.mutationRetryGroupAt == nil {
		r.mutationRetryGroupAt = map[string]time.Time{}
	}
	r.mutationRetryGroupAt[groupKey] = attempted
}

func (p *repositoryMonitorMutationRetryPass) retryGroups(ctx context.Context, kind string, groups [][]store.GitHubMutationRecord, key func(*store.GitHubMutationRecord) string, retry func(context.Context, []store.GitHubMutationRecord) error) {
	grace := repositoryMonitorMutationGraceWindow(p.reconciler)
	for _, group := range groups {
		if p.stopped || p.retried >= repositoryMonitorMutationRetryGroupLimit || time.Since(p.now) >= repositoryMonitorMutationRetryBudget {
			p.retryAfter(grace)
			return
		}
		groupKey := strings.Join([]string{repositoryMonitorMutationRetryKey(p.monitor), kind, key(&group[0])}, "|")
		if wait := repositoryMonitorMutationRetryWait(p.reconciler, group, p.reconciler.repositoryMonitorMutationGroupAttempt(groupKey), p.now); wait > 0 {
			p.retryAfter(wait)
			continue
		}
		p.retried++
		attempted := time.Now()
		err := retry(ctx, group)
		p.reconciler.recordRepositoryMonitorMutationGroupAttempt(groupKey, attempted, err == nil)
		if err == nil {
			continue
		}
		p.retryAfter(grace)
		p.errs = append(p.errs, fmt.Errorf("%s %s: %w", kind, key(&group[0]), err))
		if repositoryMonitorGitHubUnavailable(err) {
			p.stopped = true
		}
	}
}

func (p *repositoryMonitorMutationRetryPass) retryAfter(wait time.Duration) {
	wait = max(wait, repositoryMonitorMutationGraceWindow(p.reconciler))
	if p.nextRetry == 0 || wait < p.nextRetry {
		p.nextRetry = wait
	}
}

func repositoryMonitorGitHubUnavailable(err error) bool {
	if errors.Is(err, errRepositoryMonitorMutationInFlight) {
		return false
	}
	if gqlErr, ok := errors.AsType[*repositoryMonitorGraphQLError](err); ok && gqlErr.rateLimited() {
		return true
	}
	switch repositoryMonitorRunFailureState(err) {
	case repositoryMonitorRunRetryScheduled, repositoryMonitorRunFailureGitHubRateLimited:
		return true
	default:
		return false
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRetryableMutations(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, targetKind string, operations []string, keep func(*store.GitHubMutationRecord) bool, now time.Time) ([]store.GitHubMutationRecord, error) {
	var rows []store.GitHubMutationRecord
	for _, operation := range operations {
		for _, status := range []string{repositoryMonitorAutomergeStateStarted, repositoryMonitorRunPhaseFailed} {
			filter := store.GitHubMutationRecordFilter{
				Namespace:   monitor.Namespace,
				MonitorName: monitor.Name,
				Operation:   operation,
				TargetKind:  targetKind,
				Status:      status,
				Limit:       repositoryMonitorMutationHistoryLimit,
			}
			for range repositoryMonitorMutationHistoryMaxPages {
				page, next, err := r.Store.ListGitHubMutationRecords(ctx, filter)
				if err != nil {
					return nil, err
				}
				expired := false
				for i := range page {
					if now.Sub(page[i].CreatedAt) > repositoryMonitorMutationRetryHorizon {
						expired = true
						continue
					}
					if repositoryMonitorMutationRetryable(r, &page[i], now) && keep(&page[i]) {
						rows = append(rows, page[i])
					}
				}
				if next == "" || expired {
					break
				}
				filter.Cursor = next
			}
		}
	}
	return rows, nil
}

func repositoryMonitorMutationRetryable(r *RepositoryMonitorReconciler, row *store.GitHubMutationRecord, now time.Time) bool {
	if row.PendingAt == nil {
		return false
	}
	return row.Status != repositoryMonitorAutomergeStateStarted || !repositoryMonitorMutationAttemptInFlight(r, row, now)
}

func repositoryMonitorGroupMutations(rows []store.GitHubMutationRecord, key func(*store.GitHubMutationRecord) string) [][]store.GitHubMutationRecord {
	index := map[string]int{}
	var groups [][]store.GitHubMutationRecord
	for i := range rows {
		groupKey := key(&rows[i])
		position, ok := index[groupKey]
		if !ok {
			position = len(groups)
			index[groupKey] = position
			groups = append(groups, nil)
		}
		groups[position] = append(groups[position], rows[i])
	}
	return groups
}

func repositoryMonitorMutationRetryWait(r *RepositoryMonitorReconciler, rows []store.GitHubMutationRecord, lastRetry, now time.Time) time.Duration {
	var first time.Time
	last := lastRetry
	for i := range rows {
		attempted := rows[i].CreatedAt
		if rows[i].PendingAt != nil {
			attempted = *rows[i].PendingAt
		}
		if first.IsZero() || rows[i].CreatedAt.Before(first) {
			first = rows[i].CreatedAt
		}
		if attempted.After(last) {
			last = attempted
		}
	}
	backoff := min(max(repositoryMonitorMutationGraceWindow(r), last.Sub(first)), repositoryMonitorMutationRetryMaxBackoff)
	return max(backoff-now.Sub(last), 0)
}

func (r *RepositoryMonitorReconciler) supersedeRepositoryMonitorMutations(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, rows []store.GitHubMutationRecord) error {
	now := time.Now()
	for i := range rows {
		current, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, rows[i].ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case current.Status == repositoryMonitorRunPhaseFailed:
		case current.Status == repositoryMonitorAutomergeStateStarted && !repositoryMonitorMutationAttemptInFlight(r, current, now):
		default:
			continue
		}
		current.Status = repositoryMonitorMutationStatusSuperseded
		if err := r.updateRepositoryMonitorGitHubMutation(ctx, monitor, current); err != nil {
			return err
		}
	}
	return nil
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorIssueStatusComments(ctx context.Context, pass *repositoryMonitorMutationRetryPass) error {
	if _, err := r.repositoryMonitorForgeToken(ctx, pass.monitor); err != nil {
		return nil
	}
	rows, err := r.repositoryMonitorRetryableMutations(ctx, pass.monitor, repositoryMonitorIssueKind, []string{repositoryMonitorIssueStatusCreateOperation, repositoryMonitorIssueStatusUpdateOperation}, func(row *store.GitHubMutationRecord) bool {
		return row.Reason == repositoryMonitorIssueStatusCommentReason
	}, pass.now)
	if err != nil {
		return err
	}
	issueKey := func(row *store.GitHubMutationRecord) string { return "#" + strconv.FormatInt(row.TargetNumber, 10) }
	pass.retryGroups(ctx, "issue status comment", repositoryMonitorGroupMutations(rows, issueKey), issueKey, func(ctx context.Context, group []store.GitHubMutationRecord) error {
		return r.retryRepositoryMonitorIssueStatusComment(ctx, pass.monitor, group)
	})
	return nil
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorIssueStatusComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, rows []store.GitHubMutationRecord) error {
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, strconv.FormatInt(rows[0].TargetNumber, 10))
	if errors.Is(err, store.ErrNotFound) {
		return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
	}
	if err != nil {
		return err
	}
	if budgetRecord := repositoryMonitorIssueBudgetStatusRecord(item); budgetRecord != nil {
		for _, row := range rows {
			if row.CommandEventID != budgetRecord.CommandEventID {
				continue
			}
			if err := r.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, budgetRecord); err != nil {
				return err
			}
			return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
		}
	}
	record, err := r.repositoryMonitorIssueStatusActionRecord(ctx, monitor, item)
	if err != nil {
		return err
	}
	switch {
	case record != nil:
		err = r.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, record)
	case strings.TrimSpace(item.StatusCommentID) == "":
		err = r.recoverAbandonedRepositoryMonitorIssueStatusComment(ctx, monitor, item)
	}
	if err != nil {
		return err
	}
	return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorIssueStatusActionRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (*store.ActionRecord, error) {
	if strings.TrimSpace(item.LastActionID) == "" {
		return nil, nil
	}
	record, err := r.Store.GetActionRecord(ctx, monitor.Namespace, item.LastActionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !repositoryMonitorIssueActionUpdatesStatusComment(record.ActionKind, item.WorkflowPhase) {
		return nil, nil
	}
	return record, nil
}

func (r *RepositoryMonitorReconciler) recoverAbandonedRepositoryMonitorIssueStatusComment(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) error {
	token, err := r.repositoryMonitorForgeToken(ctx, monitor)
	if err != nil {
		return err
	}
	owner, repository, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		return err
	}
	if err := r.recoverRepositoryMonitorIssueStatusCommentID(ctx, monitor, item, token, owner, repository); err != nil {
		return err
	}
	if strings.TrimSpace(item.StatusCommentID) == "" {
		return nil
	}
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorExternalThreadMutations(ctx context.Context, pass *repositoryMonitorMutationRetryPass) error {
	if !repositoryMonitorExternalCommentsEnabled(pass.monitor) {
		return nil
	}
	rows, err := r.repositoryMonitorRetryableMutations(ctx, pass.monitor, repositoryMonitorPullRequestKind, []string{repositoryMonitorExternalReplyOperation, repositoryMonitorExternalResolveOperation}, func(*store.GitHubMutationRecord) bool { return true }, pass.now)
	if err != nil {
		return err
	}
	repairKey := func(row *store.GitHubMutationRecord) string {
		return "#" + strings.Join([]string{strconv.FormatInt(row.TargetNumber, 10), row.TargetSHA, row.ExternalID}, "|")
	}
	pass.retryGroups(ctx, "pull request review thread", repositoryMonitorGroupMutations(rows, repairKey), repairKey, func(ctx context.Context, group []store.GitHubMutationRecord) error {
		return r.retryRepositoryMonitorExternalThreadGroup(ctx, pass.monitor, group)
	})
	return nil
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorExternalThreadGroup(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, rows []store.GitHubMutationRecord) error {
	job, err := r.repositoryMonitorRepairJobForExternalMutation(ctx, monitor, &rows[0])
	if err != nil {
		return err
	}
	if job == nil {
		return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
	}
	task, err := r.repositoryMonitorOriginalRepairTask(ctx, monitor, job)
	if err != nil {
		return err
	}
	if task == nil {
		return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
	}
	if promptThreads := repositoryMonitorExternalReplyPromptThreads(monitor, job, task); len(promptThreads) > 0 {
		if err := r.replyExternalReviewThreadsAfterRepair(ctx, monitor, job, task, promptThreads, false); err != nil {
			return err
		}
	}
	return r.supersedeRepositoryMonitorMutations(ctx, monitor, rows)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorOriginalRepairTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob) (*corev1alpha1.Task, error) {
	var task corev1alpha1.Task
	if err := r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: job.TaskName}, &task); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	push, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, repositoryMonitorRepairPushMutationID(job.ID))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !repositoryMonitorRepairTaskIsOriginal(push, &task) {
		return nil, nil
	}
	return &task, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairJobForExternalMutation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, row *store.GitHubMutationRecord) (*store.RepairJob, error) {
	filter := store.RepairJobFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		PRNumber:    row.TargetNumber,
		Intent:      repositoryMonitorCommandIntentFix,
		Phase:       repositoryMonitorRepairPhaseSucceeded,
		Limit:       repositoryMonitorMutationHistoryLimit,
	}
	for range repositoryMonitorMutationHistoryMaxPages {
		jobs, next, err := r.Store.ListRepairJobs(ctx, filter)
		if err != nil {
			return nil, err
		}
		for i := range jobs {
			if jobs[i].HeadSHA == row.TargetSHA && jobs[i].PushedSHA == row.ExternalID && strings.TrimSpace(jobs[i].TaskName) != "" {
				return &jobs[i], nil
			}
		}
		if next == "" {
			return nil, nil
		}
		filter.Cursor = next
	}
	return nil, errRepositoryMonitorMutationHistoryTruncated
}

package controller

import (
	"context"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func (r *RepositoryMonitorReconciler) applyRepositoryMonitorRepairPush(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, commandID string, item *store.MonitorItem) error {
	preserve := false
	if repositoryMonitorReviewOnRepairPush(monitor, job, item) {
		preserve = r.verifiedRepositoryMonitorRepairReview(ctx, monitor, job, commandID, item)
		current, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, item.Kind, item.ItemKey)
		if err != nil || current == nil || *current != *item {
			return err
		}
		if preserve && item.RepairState != "" {
			return nil
		}
	}
	if !preserve {
		repositoryMonitorResetItemAfterRepairPush(item)
	}
	item.RepairState = job.Phase
	return r.Store.UpsertMonitorItem(ctx, item)
}

func repositoryMonitorReviewOnRepairPush(monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, item *store.MonitorItem) bool {
	if item.LastReviewedHeadSHA != job.PushedSHA || item.LastReviewID == "" || !repositoryMonitorRepairTargetMatches(job, item) {
		return false
	}
	if !monitor.Spec.Repair.Enabled || monitor.Spec.Review.Exhaustive || repositoryMonitorReviewRequestersConfigured(monitor.Spec) ||
		job.Intent != repositoryMonitorCommandIntentFix || job.Source != repositoryMonitorControllerPolicySource ||
		job.CreatedAt.IsZero() || job.CompletedAt == nil || job.MonitorNamespace != monitor.Namespace || job.MonitorName != monitor.Name {
		return false
	}
	if item.MonitorNamespace != monitor.Namespace || item.MonitorName != monitor.Name || item.Number != job.PRNumber ||
		item.Kind != repositoryMonitorPullRequestKind || item.State != repositoryMonitorItemStateOpen || item.Draft ||
		(item.SkipReason != "" && item.SkipReason != repositoryMonitorSkipReasonReviewed) ||
		(item.LastVerdict != repositoryMonitorReviewVerdictPassed && item.LastVerdict != repositoryMonitorReviewVerdictNeedsChanges) {
		return false
	}
	return true
}

func repositoryMonitorRepairTargetMatches(job *store.RepairJob, item *store.MonitorItem) bool {
	return job.Phase == repositoryMonitorRepairPhaseSucceeded && job.HeadSHA != job.PushedSHA && item.HeadSHA == job.PushedSHA &&
		job.Branch != "" && job.Branch == item.HeadBranch && job.BaseBranch != "" && job.BaseBranch == item.BaseBranch &&
		job.BaseSHA == item.BaseSHA && isRepositoryMonitorCommitSHA(job.HeadSHA) &&
		isRepositoryMonitorCommitSHA(job.PushedSHA) && isRepositoryMonitorCommitSHA(job.BaseSHA)
}

func repositoryMonitorRepairReviewCurrent(monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, item *store.MonitorItem, record *store.ReviewRecord) bool {
	if record.ID != item.LastReviewID || record.TaskNamespace != monitor.Namespace || record.TaskName == "" ||
		record.MonitorName != monitor.Name || record.MonitorNamespace != monitor.Namespace || record.Kind != item.Kind || record.Number != item.Number ||
		record.HeadSHA != item.HeadSHA || record.Verdict != item.LastVerdict || !record.CreatedAt.After(job.CreatedAt) || record.CreatedAt.After(*job.CompletedAt) {
		return false
	}
	if ttl := monitor.Spec.Review.StaleReviewTTL; ttl != nil && ttl.Duration > 0 && job.CompletedAt.Sub(record.CreatedAt) >= ttl.Duration {
		return false
	}
	return repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, record) &&
		(record.ValidationStatus == repositoryMonitorValidationStatusPassed ||
			(record.ValidationImage == "" && record.ValidationStatus == repositoryMonitorValidationStatusNotRun))
}

func (r *RepositoryMonitorReconciler) verifiedRepositoryMonitorRepairReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, commandID string, item *store.MonitorItem) bool {
	owner, repo, err := repositoryMonitorOwnerRepository(monitor)
	if err != nil || !strings.EqualFold(job.Repo, owner+"/"+repo) {
		return false
	}
	command, err := r.Store.GetCommandEvent(ctx, monitor.Namespace, commandID)
	if err != nil || command.MonitorNamespace != monitor.Namespace || command.MonitorName != monitor.Name ||
		command.MonitorGeneration != monitor.Generation || !strings.EqualFold(command.Repo, job.Repo) || command.Kind != item.Kind ||
		command.HeadSHA != job.HeadSHA || command.Number != job.PRNumber || command.Source != job.Source || command.Intent != job.Intent {
		return false
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if err != nil || !repositoryMonitorRepairReviewCurrent(monitor, job, item, record) {
		return false
	}
	return r.repositoryMonitorRepairReviewLaunchMatches(ctx, monitor, job, item, record, owner, repo)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairReviewLaunchMatches(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, item *store.MonitorItem, record *store.ReviewRecord, owner, repo string) bool {
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: item.Kind, ItemNumber: item.Number,
		EventType: repositoryMonitorReviewSelectedEvent, Limit: 1,
	})
	if err != nil || len(events) != 1 || !events[0].CreatedAt.After(job.CreatedAt) || events[0].CreatedAt.After(record.CreatedAt) {
		return false
	}
	pr := repositoryMonitorPullRequest{
		Number: item.Number, HeadSHA: item.HeadSHA, HeadBranch: item.HeadBranch, HeadRepo: job.Repo,
		BaseSHA: item.BaseSHA, BaseBranch: item.BaseBranch, Author: item.Author,
	}
	original, comparison, err := decodeRepositoryMonitorReviewSelection(monitor, pr, &events[0])
	if err != nil || comparison != repositoryMonitorReviewComparison(pr) || repositoryMonitorReviewTaskName(monitor, original, pr) != record.TaskName {
		return false
	}
	run, err := r.Store.GetMonitorRun(ctx, monitor.Namespace, original.ID)
	if err != nil || !repositoryMonitorAutomaticReviewPoll(run) || run.MonitorName != monitor.Name ||
		run.MonitorNamespace != monitor.Namespace || run.Phase != repositoryMonitorRunPhaseSucceeded || run.TargetSHA != original.TargetSHA || run.TargetNumber != original.TargetNumber {
		return false
	}
	_, task, err := r.recordedRepositoryMonitorReview(ctx, monitor, original, owner, repo, pr)
	if err != nil || task == nil || !task.DeletionTimestamp.IsZero() || task.Status.Phase != corev1alpha1.TaskPhaseSucceeded || repositoryMonitorReviewRecordID(task) != record.ID {
		return false
	}
	return repositoryMonitorRepairReviewContextMatches(task, job)
}

func repositoryMonitorRepairReviewContextMatches(task *corev1alpha1.Task, job *store.RepairJob) bool {
	if task.Annotations[repositoryMonitorAnnotationReviewMode] != repositoryMonitorReviewModeIncremental {
		return false
	}
	full, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
	if !ok || full.BaseSHA != job.BaseSHA || full.HeadSHA != job.PushedSHA || full.PRNumber != job.PRNumber ||
		!strings.EqualFold(full.Repo, job.Repo) || full.ContextUnavailable != "" || full.Truncated.Files {
		return false
	}
	delta, ok := repositoryMonitorReviewPromptDelta(task.Spec.Prompt)
	return ok && delta.BaseSHA == job.HeadSHA && delta.HeadSHA == job.PushedSHA && delta.PRNumber == job.PRNumber &&
		strings.EqualFold(delta.Repo, job.Repo) && delta.ContextUnavailable == "" && !delta.Truncated.Files
}

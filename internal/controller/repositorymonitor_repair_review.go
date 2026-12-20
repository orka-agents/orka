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
	pr := repositoryMonitorPullRequest{
		Number: item.Number, HeadSHA: item.HeadSHA, HeadBranch: item.HeadBranch, HeadRepo: job.Repo,
		BaseSHA: item.BaseSHA, BaseBranch: item.BaseBranch, Author: item.Author,
	}
	original, selectedAt := r.latestRepositoryMonitorReviewSelection(ctx, monitor, pr, record.TaskName)
	if original == nil || !selectedAt.After(job.CreatedAt) || selectedAt.After(record.CreatedAt) {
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
	return r.repositoryMonitorRepairReviewContextMatches(ctx, task, job)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairReviewContextMatches(ctx context.Context, task *corev1alpha1.Task, job *store.RepairJob) bool {
	full, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
	if !ok || full.BaseSHA != job.BaseSHA || full.HeadSHA != job.PushedSHA || full.PRNumber != job.PRNumber ||
		!strings.EqualFold(full.Repo, job.Repo) || full.ContextUnavailable != "" || full.Truncated.Files {
		return false
	}
	if task.Annotations[repositoryMonitorAnnotationReviewMode] == repositoryMonitorReviewModeFull {
		plan, valid := repositoryMonitorReviewPromptPlan(task.Spec.Prompt)
		if !valid || !plan.Rescan || plan.Mode != repositoryMonitorReviewModeFull || plan.Base != task.Annotations[repositoryMonitorAnnotationReviewBase] ||
			!repositoryMonitorCompleteRescan(full) {
			return false
		}
		prior, err := r.Store.GetReviewRecord(ctx, job.MonitorNamespace, plan.Base)
		return err == nil && prior != nil && prior.MonitorName == job.MonitorName && prior.Kind == repositoryMonitorPullRequestKind &&
			prior.Number == job.PRNumber && prior.HeadSHA == job.HeadSHA
	}
	if task.Annotations[repositoryMonitorAnnotationReviewMode] != repositoryMonitorReviewModeIncremental {
		return false
	}
	delta, ok := repositoryMonitorReviewPromptDelta(task.Spec.Prompt)
	return ok && delta.BaseSHA == job.HeadSHA && delta.HeadSHA == job.PushedSHA && delta.PRNumber == job.PRNumber &&
		strings.EqualFold(delta.Repo, job.Repo) && delta.ContextUnavailable == "" && !delta.Truncated.Files
}

func repositoryMonitorCompleteRescan(full repositoryMonitorReviewContext) bool {
	if full.ContextUnavailable != "" || full.Truncated.Files || full.ChangedFileCount != len(full.Files) || (full.Truncated.Bytes && len(full.Files) == 0) {
		return false
	}
	for _, file := range full.Files {
		if file.PatchOmitted == repositoryMonitorReviewContextPatchIncremental || (file.PatchOmitted == "" && file.Patch == "") {
			return false
		}
	}
	return !repositoryMonitorReviewContextMarkUnreviewableOmissions(full).Truncated.Files
}

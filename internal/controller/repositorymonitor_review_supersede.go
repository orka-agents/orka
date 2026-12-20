package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	repositoryMonitorReviewVerdictSuperseded  = "superseded"
	repositoryMonitorReviewSupersededEvent    = "review_superseded"
	repositoryMonitorReviewSupersededMessage  = "review cancelled: the pull request head changed before the review finished"
	repositoryMonitorSupersessionPendingLabel = labels.LabelReviewSupersessionPending
	repositoryMonitorSupersessionHead         = labels.AnnotationReviewSupersessionHead
	repositoryMonitorSupersessionRun          = labels.AnnotationReviewSupersessionRun
	repositoryMonitorSupersessionRecovered    = labels.AnnotationReviewSupersessionRecovered
	repositoryMonitorSupersessionCleanupWake  = labels.AnnotationReviewSupersessionCleanupWake
	repositoryMonitorSupersessionTrigger      = "supersession"
	repositoryMonitorSupersessionPaused       = "supersession_paused"
)

var (
	errRepositoryMonitorHeadChanged         = errors.New("pull request changed before review recovery")
	errRepositoryMonitorSupersessionStopped = errors.New("replacement review paused by stop command")
)

type repositoryMonitorSupersessionOutcome int

const (
	repositoryMonitorSupersessionUnchanged repositoryMonitorSupersessionOutcome = iota
	repositoryMonitorSupersessionSkip
	repositoryMonitorSupersessionRecorded
)

func (r *RepositoryMonitorReconciler) supersedeRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository, token string, pr repositoryMonitorPullRequest, existing, item *store.MonitorItem) (repositoryMonitorSupersessionOutcome, error) {
	if run.CommandEventID != "" || existing == nil || strings.TrimSpace(existing.LastReviewID) == "" || strings.TrimSpace(pr.HeadSHA) == "" {
		return repositoryMonitorSupersessionUnchanged, nil
	}
	reader := uncachedReader(r.APIReader, r.Client)
	reviewTask, err := r.supersededRepositoryMonitorReviewTask(ctx, monitor, existing, pr)
	if err != nil || reviewTask == nil {
		return repositoryMonitorSupersessionUnchanged, err
	}
	if !repositoryMonitorReviewsEveryPush(monitor.Spec, pr) {
		earlier, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, pr.Number)
		if err != nil || earlier != nil {
			return repositoryMonitorSupersessionUnchanged, err
		}
	}
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, pr.Number)
	if err != nil {
		return repositoryMonitorSupersessionUnchanged, err
	}
	if current.State != repositoryMonitorItemStateOpen || current.HeadSHA != pr.HeadSHA {
		return repositoryMonitorSupersessionSkip, nil
	}
	request := &repositoryMonitorSupersessionRequest{head: pr.HeadSHA, run: run.ID, monitorUID: string(monitor.UID)}
	requested, err := r.requestRepositoryMonitorTaskCancellation(ctx, reader, reviewTask, request)
	if err != nil || !requested {
		return repositoryMonitorSupersessionUnchanged, err
	}
	if _, err := r.settleSupersededRepositoryMonitorValidationTask(ctx, reader, monitor, reviewTask); err != nil {
		log.FromContext(ctx).Error(err, "failed to cancel superseded validation", "review", reviewTask.Name)
	}
	return repositoryMonitorSupersessionRecorded, r.recordRepositoryMonitorSupersession(ctx, monitor, item, reviewTask, pr.Number)
}

type repositoryMonitorSupersessionRequest struct {
	trackCompletion bool
	head            string
	run             string
	monitorUID      string
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorSupersession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, number int64) error {
	head := task.Annotations[repositoryMonitorSupersessionHead]
	oldHead := task.Annotations[labels.AnnotationMonitorHeadSHA]
	eventID := "mevt-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(repositoryMonitorReviewSupersededEvent+"/"+task.Namespace+"/"+task.Name+"/"+string(task.UID))).String()
	summary := fmt.Sprintf("Pull request #%d review of %s superseded by head %s", number, oldHead, head)
	if oldHead == head {
		summary = fmt.Sprintf("Pull request #%d review of %s retired after its binding changed", number, head)
	}
	err := r.createMonitorEventWithID(ctx, eventID, monitor, task.Annotations[repositoryMonitorSupersessionRun], repositoryMonitorPullRequestKind, number, head, repositoryMonitorReviewSupersededEvent, summary, map[string]any{
		eventTaskNameField: task.Name,
		"supersededHead":   oldHead,
		eventHeadSHAField:  head,
	})
	if err != nil {
		return err
	}
	if item == nil || item.LastReviewID != task.Name {
		return nil
	}
	item.LastReviewID = ""
	item.LastVerdict = repositoryMonitorReviewVerdictSuperseded
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) reconcileRepositoryMonitorSupersessions(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) bool {
	logger := log.FromContext(ctx)
	var tasks corev1alpha1.TaskList
	if err := r.List(ctx, &tasks, crclient.InNamespace(monitor.Namespace), crclient.MatchingLabels{repositoryMonitorSupersessionPendingLabel: string(monitor.UID)}); err != nil {
		logger.Error(err, "failed to list superseded review tasks")
		return true
	}
	pending := false
	for i := range tasks.Items {
		task := &tasks.Items[i]
		settled, err := r.reconcileRepositoryMonitorSupersession(ctx, monitor, task)
		if err != nil {
			logger.Error(err, "failed to reconcile superseded review task", "review", task.Name)
		}
		pending = pending || err != nil || !settled
	}
	return pending
}

func (r *RepositoryMonitorReconciler) reconcileRepositoryMonitorSupersession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task) (bool, error) {
	number, err := strconv.ParseInt(task.Annotations[labels.AnnotationMonitorItemNumber], 10, 64)
	if err != nil || number <= 0 || task.Annotations[repositoryMonitorSupersessionHead] == "" ||
		validateRepositoryMonitorReviewTaskItemBinding(task, monitor, repositoryMonitorPullRequestKind, number) != nil {
		return true, nil
	}
	if !repositoryMonitorReviewRetired(task.Annotations) {
		return r.reconcileRepositoryMonitorDeferredReview(ctx, monitor, task, number)
	}
	recovered := task.Annotations[repositoryMonitorSupersessionRecovered] == booleanTrueValue
	if !recovered {
		recovered, err = r.recoverRepositoryMonitorSupersession(ctx, monitor, task, number)
		if err != nil {
			return false, err
		}
	}
	reader := uncachedReader(r.APIReader, r.Client)
	settled, err := r.settleSupersededRepositoryMonitorValidationTask(ctx, reader, monitor, task)
	if err != nil || !settled || !task.Status.Phase.IsTerminal() {
		return false, err
	}
	cleaned, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, &store.ReviewRecord{})
	if err != nil || !cleaned || !recovered {
		return false, err
	}
	base := task.DeepCopy()
	task.Annotations[repositoryMonitorSupersessionRecovered] = booleanTrueValue
	delete(task.Labels, repositoryMonitorSupersessionPendingLabel)
	return true, crclient.IgnoreNotFound(r.Patch(ctx, task, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})))
}

func (r *RepositoryMonitorReconciler) recoverRepositoryMonitorSupersession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, number int64) (bool, error) {
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, strconv.FormatInt(number, 10))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	if err := r.recordRepositoryMonitorSupersession(ctx, monitor, item, task, number); err != nil {
		return false, err
	}
	return r.ensureRepositoryMonitorReplacementRun(ctx, monitor, item, task, number)
}

func (r *RepositoryMonitorReconciler) confirmRepositoryMonitorReviewDeferral(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, owner, repository, token string, pr repositoryMonitorPullRequest) error {
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, pr.Number)
	if err != nil {
		return err
	}
	if current.State != repositoryMonitorItemStateOpen || current.HeadSHA != pr.HeadSHA || current.BaseBranch != pr.BaseBranch {
		return errRepositoryMonitorHeadChanged
	}
	return r.deferRepositoryMonitorReviewForHead(ctx, monitor, task, pr.HeadSHA)
}

func (r *RepositoryMonitorReconciler) deferRepositoryMonitorReviewForHead(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, head string) error {
	reader := uncachedReader(r.APIReader, r.Client)
	key := crclient.ObjectKeyFromObject(task)
	resource := corev1alpha1.GroupVersion.WithResource("tasks").GroupResource()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current corev1alpha1.Task
		if err := reader.Get(ctx, key, &current); err != nil {
			if apierrors.IsNotFound(err) {
				return apierrors.NewConflict(resource, key.Name, err)
			}
			return err
		}
		if current.UID != task.UID || repositoryMonitorReviewRetired(current.Annotations) {
			return apierrors.NewConflict(resource, key.Name, errors.New("retained review changed while deferring a new head"))
		}
		if current.Annotations[repositoryMonitorSupersessionHead] == head && current.Labels[repositoryMonitorSupersessionPendingLabel] == string(monitor.UID) {
			return nil
		}
		base := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[repositoryMonitorSupersessionHead] = head
		if current.Labels == nil {
			current.Labels = map[string]string{}
		}
		current.Labels[repositoryMonitorSupersessionPendingLabel] = string(monitor.UID)
		err := r.Patch(ctx, &current, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{}))
		if apierrors.IsNotFound(err) {
			return apierrors.NewConflict(resource, key.Name, err)
		}
		return err
	})
}

func (r *RepositoryMonitorReconciler) reconcileRepositoryMonitorDeferredReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, number int64) (bool, error) {
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, strconv.FormatInt(number, 10))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	if item != nil && item.LastReviewID == task.Name {
		if item.LastVerdict == repositoryMonitorVerdictSkipped && item.SkipReason != "" && item.SkipReason == item.CIState && repositoryMonitorItemReferencesReviewTask(item) {
			item.LastVerdict = repositoryMonitorRunPhaseQueued
			item.SkipReason = ""
			return false, r.Store.UpsertMonitorItem(ctx, item)
		}
		_, released, err := r.releaseHaltedRepositoryMonitorReview(ctx, monitor, task, item)
		if err != nil || !released {
			return false, err
		}
		if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
			return false, err
		}
	}
	settled, err := r.ensureRepositoryMonitorReplacementRun(ctx, monitor, item, task, number)
	if err != nil || !settled {
		return false, err
	}
	base := task.DeepCopy()
	delete(task.Annotations, repositoryMonitorSupersessionHead)
	delete(task.Labels, repositoryMonitorSupersessionPendingLabel)
	return true, crclient.IgnoreNotFound(r.Patch(ctx, task, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})))
}

func (r *RepositoryMonitorReconciler) releaseHaltedRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, item *store.MonitorItem) (halted, released bool, err error) {
	if !task.Status.Phase.IsTerminal() {
		return false, false, nil
	}
	halted, err = r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview)
	if err != nil || !halted {
		return halted, false, err
	}
	cleaned, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, &store.ReviewRecord{})
	if err != nil || !cleaned {
		return true, false, err
	}
	item.LastReviewID = ""
	item.LastVerdict = ""
	return true, true, nil
}

func (r *RepositoryMonitorReconciler) ensureRepositoryMonitorReplacementRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, number int64) (bool, error) {
	if item != nil && item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
		return false, nil
	}
	head := task.Annotations[repositoryMonitorSupersessionHead]
	if replaced, err := r.repositoryMonitorSupersessionHasReplacement(ctx, monitor, item, head); err != nil || replaced {
		return replaced, err
	}
	id := "supersession-" + repositoryMonitorShortHash(string(monitor.UID)+"/"+task.Name+"/"+string(task.UID)+"/"+head)
	for _, runID := range []string{task.Annotations[repositoryMonitorSupersessionRun], id} {
		if task.Name == repositoryMonitorReviewTaskName(monitor, &store.MonitorRun{ID: runID}, repositoryMonitorPullRequest{Number: number, HeadSHA: head}) {
			continue
		}
		if adopted, err := r.adoptRepositoryMonitorSupersessionReview(ctx, monitor, item, number, head, runID); err != nil || adopted {
			return adopted, err
		}
	}
	existing, err := r.Store.GetMonitorRun(ctx, monitor.Namespace, id)
	if !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return false, err
		}
		return r.resumeRepositoryMonitorSupersessionRun(ctx, existing)
	}
	filter := store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: head, Phase: repositoryMonitorRunPhaseQueued, Limit: 50}
	for {
		runs, next, err := r.Store.ListMonitorRuns(ctx, filter)
		if err != nil {
			return false, err
		}
		for _, run := range runs {
			if run.CommandEventID == "" {
				return false, nil
			}
		}
		if next == "" {
			break
		}
		filter.Cursor = next
	}
	err = r.Store.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: repositoryMonitorSupersessionTrigger,
		TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: head,
		Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now(),
	})
	if !store.IsDuplicateCreate(err) {
		return false, err
	}
	existing, err = r.Store.GetMonitorRun(ctx, monitor.Namespace, id)
	if err != nil {
		return false, err
	}
	return r.resumeRepositoryMonitorSupersessionRun(ctx, existing)
}

func (r *RepositoryMonitorReconciler) resumeRepositoryMonitorSupersessionRun(ctx context.Context, run *store.MonitorRun) (bool, error) {
	switch run.Phase {
	case repositoryMonitorRunPhaseSucceeded:
		if run.Trigger != repositoryMonitorSupersessionPaused {
			return true, nil
		}
		run.Trigger = repositoryMonitorSupersessionTrigger
	case repositoryMonitorRunPhaseFailed:
		if !repositoryMonitorRunErrorNeedsOutcomeVerification(run.Error) && !strings.HasSuffix(run.Error, errRepositoryMonitorSupersessionStopped.Error()) {
			return true, nil
		}
	default:
		return false, nil
	}
	run.Phase = repositoryMonitorRunPhaseQueued
	run.StartedAt = time.Now()
	run.CompletedAt = nil
	run.Error = ""
	run.SelectedCount, run.CreatedTaskCount, run.SkippedCount = 0, 0, 0
	return false, r.Store.UpdateMonitorRun(ctx, run)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSupersessionHasReplacement(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, head string) (bool, error) {
	if item == nil {
		return false, nil
	}
	if fresh, err := r.repositoryMonitorReviewedHeadFresh(ctx, monitor, item, head); err != nil || fresh {
		return fresh, err
	}
	if item.LastVerdict != repositoryMonitorRunPhaseQueued || item.LastReviewID == "" {
		return false, nil
	}
	var task corev1alpha1.Task
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}, &task); err != nil {
		return false, crclient.IgnoreNotFound(err)
	}
	return task.Annotations[labels.AnnotationMonitorHeadSHA] == head &&
		validateRepositoryMonitorReviewTaskItemBinding(&task, monitor, repositoryMonitorPullRequestKind, item.Number) == nil, nil
}

func (r *RepositoryMonitorReconciler) adoptRepositoryMonitorSupersessionReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, number int64, head, runID string) (bool, error) {
	if runID == "" || item == nil || repositoryMonitorItemReferencesReviewTask(item) {
		return false, nil
	}
	run := &store.MonitorRun{ID: runID}
	pr := repositoryMonitorPullRequest{Number: number, HeadSHA: head}
	key := types.NamespacedName{Namespace: monitor.Namespace, Name: repositoryMonitorReviewTaskName(monitor, run, pr)}
	var task corev1alpha1.Task
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, key, &task); err != nil {
		return false, crclient.IgnoreNotFound(err)
	}
	owner, repository, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		return false, err
	}
	if !task.DeletionTimestamp.IsZero() || task.Annotations[labels.AnnotationMonitorReviewCreated] != booleanTrueValue ||
		validateRepositoryMonitorReviewTaskRunBinding(&task, monitor, run, owner+"/"+repository, pr) != nil {
		return false, nil
	}
	if repositoryMonitorReviewRetired(task.Annotations) {
		return task.Annotations[repositoryMonitorSupersessionHead] != "", nil
	}
	if _, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorReviewRecordID(&task)); !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	current, err := r.finalizeRepositoryMonitorReplacementBinding(ctx, monitor, &task, owner, repository, pr)
	if err != nil || current == nil {
		return err == nil, err
	}
	usageWorkID, err := r.prepareMonitorUsageWork(ctx, monitor, owner+"/"+repository, repositoryMonitorPullRequestKind, number)
	if err != nil {
		return false, err
	}
	if err := r.retainMonitorUsageTask(ctx, &task, usageWorkID, repositoryMonitorCommandIntentReview, number); err != nil {
		return false, err
	}
	if err := r.recordRepositoryMonitorReviewLaunch(ctx, monitor, run, *current, task.Name, false, &task); err != nil {
		return false, err
	}
	item = repositoryMonitorItemFromPullRequest(monitor, *current, item)
	item.LastReviewID = task.Name
	item.LastVerdict = repositoryMonitorRunPhaseQueued
	if reason := repositoryMonitorPullRequestSkipReason(monitor.Spec, *current, nil, monitor.Spec.Targets.PullRequests.IncludeDrafts, 0, 1, nil); repositoryMonitorReviewTemporarilyHeld(reason) {
		item.SkipReason = reason
	}
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return false, err
	}
	return true, nil
}

func (r *RepositoryMonitorReconciler) finalizeRepositoryMonitorReplacementBinding(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, owner, repository string, pr repositoryMonitorPullRequest) (*repositoryMonitorPullRequest, error) {
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return nil, err
	}
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, pr.Number)
	if err != nil {
		return nil, err
	}
	authorized := repositoryMonitorReviewTaskAuthorization(monitor, owner, repository, *current)
	if repositoryMonitorPullRequestInScope(monitor, *current) && current.HeadSHA == pr.HeadSHA && repositoryMonitorReviewAuthorizationMatches(task, monitor, authorized) {
		matches, err := r.repositoryMonitorReplacementComparisonMatches(ctx, monitor, task, *current)
		if err != nil {
			return nil, err
		}
		if !matches {
			return nil, r.retireRepositoryMonitorReplacement(ctx, monitor, task, current.HeadSHA)
		}
		err = r.finalizeRepositoryMonitorReviewTaskBinding(ctx, monitor, task, authorized)
		if !tools.IsRepositoryValidationCommandBindingInvalid(err) {
			return current, err
		}
	}
	return nil, r.retireRepositoryMonitorReplacement(ctx, monitor, task, firstNonEmptyString(current.HeadSHA, pr.HeadSHA))
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReplacementComparisonMatches(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, pr repositoryMonitorPullRequest) (bool, error) {
	filter := store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: task.Annotations[labels.AnnotationMonitorRunID],
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, EventType: repositoryMonitorReviewSelectedEvent, Limit: 50,
	}
	found := false
	for {
		events, next, err := r.Store.ListMonitorEvents(ctx, filter)
		if err != nil {
			return false, err
		}
		for i := range events {
			if events[i].ItemSHA != pr.HeadSHA {
				continue
			}
			run, comparison, err := decodeRepositoryMonitorReviewSelection(monitor, pr, &events[i])
			if err != nil || repositoryMonitorReviewTaskName(monitor, run, pr) != task.Name {
				return false, nil
			}
			if found || comparison != repositoryMonitorReviewComparison(pr) {
				return false, nil
			}
			found = true
		}
		if next == "" {
			return found, nil
		}
		filter.Cursor = next
	}
}

func (r *RepositoryMonitorReconciler) retireRepositoryMonitorReplacement(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, head string) error {
	request := &repositoryMonitorSupersessionRequest{trackCompletion: true, head: head, run: task.Annotations[labels.AnnotationMonitorRunID], monitorUID: string(monitor.UID)}
	requested, err := r.requestRepositoryMonitorTaskCancellation(ctx, uncachedReader(r.APIReader, r.Client), task, request)
	if err != nil {
		return err
	}
	if !requested {
		return errRepositoryMonitorHeadChanged
	}
	return nil
}

func (r *RepositoryMonitorReconciler) supersededRepositoryMonitorReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, existing *store.MonitorItem, pr repositoryMonitorPullRequest) (*corev1alpha1.Task, error) {
	if !repositoryMonitorItemReferencesReviewTask(existing) {
		return nil, nil
	}
	task := &corev1alpha1.Task{}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: existing.LastReviewID}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	taskHead := strings.TrimSpace(task.Annotations[labels.AnnotationMonitorHeadSHA])
	if taskHead == "" || taskHead == pr.HeadSHA || !metav1.IsControlledBy(task, monitor) ||
		validateRepositoryMonitorReviewTaskItemBinding(task, monitor, repositoryMonitorPullRequestKind, pr.Number) != nil {
		return nil, nil
	}
	if strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationCommandID]) != "" ||
		strings.TrimSpace(task.Annotations[labels.AnnotationMonitorReviewLabelRequest]) != "" {
		return nil, nil
	}
	if task.Status.Phase.IsTerminal() && !repositoryMonitorReviewRetired(task.Annotations) {
		return nil, nil
	}
	return task, nil
}

func repositoryMonitorItemReferencesReviewTask(item *store.MonitorItem) bool {
	if item == nil || item.LastReviewID == "" {
		return false
	}
	if item.LastVerdict == repositoryMonitorRunPhaseQueued {
		return true
	}
	if item.LastVerdict != repositoryMonitorVerdictSkipped || item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
		return false
	}
	return repositoryMonitorReviewTemporarilyHeld(item.SkipReason) ||
		(item.SkipReason != "" && item.SkipReason == item.CIState && strings.HasPrefix(item.LastReviewID, "monrev-"))
}

type repositoryMonitorValidationParent struct {
	key     types.NamespacedName
	uid     types.UID
	monitor string
}

func (r *RepositoryMonitorReconciler) reactivateRepositoryMonitorSupersessionCleanup(ctx context.Context, request repositoryMonitorValidationParent) (ctrl.Result, error) {
	var task corev1alpha1.Task
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, request.key, &task); err != nil {
		return ctrl.Result{}, crclient.IgnoreNotFound(err)
	}
	owner := metav1.GetControllerOfNoCopy(&task)
	if task.UID != request.uid || owner == nil || owner.Kind != repositoryMonitorResourceKind || owner.APIVersion != corev1alpha1.GroupVersion.String() ||
		owner.Name != request.monitor || !repositoryMonitorReviewRetired(task.Annotations) ||
		task.Annotations[repositoryMonitorSupersessionHead] == "" || strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationImage]) == "" {
		return ctrl.Result{}, nil
	}
	base := task.DeepCopy()
	if task.Labels == nil {
		task.Labels = map[string]string{}
	}
	task.Labels[repositoryMonitorSupersessionPendingLabel] = string(owner.UID)
	task.Annotations[repositoryMonitorSupersessionCleanupWake] = uuid.NewString()
	return ctrl.Result{}, crclient.IgnoreNotFound(r.Patch(ctx, &task, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})))
}

func (r *RepositoryMonitorReconciler) settleSupersededRepositoryMonitorValidationTask(ctx context.Context, reader crclient.Reader, monitor *corev1alpha1.RepositoryMonitor, review *corev1alpha1.Task) (bool, error) {
	if strings.TrimSpace(review.Annotations[labels.AnnotationRepositoryValidationImage]) == "" {
		return true, nil
	}
	name := tools.RepositoryValidationTaskName(review)
	if name == "" {
		return true, nil
	}
	validation := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: review.Namespace, Name: name}, validation); err != nil {
		return apierrors.IsNotFound(err), crclient.IgnoreNotFound(err)
	}
	if validateRepositoryMonitorValidationCleanupIdentity(monitor, review, validation) != nil || validation.Status.Phase.IsTerminal() || !validation.DeletionTimestamp.IsZero() {
		return true, nil
	}
	_, err := r.requestRepositoryMonitorTaskCancellation(ctx, reader, validation, nil)
	return false, err
}

func (r *RepositoryMonitorReconciler) requestRepositoryMonitorTaskCancellation(ctx context.Context, reader crclient.Reader, task *corev1alpha1.Task, supersession *repositoryMonitorSupersessionRequest) (bool, error) {
	key := crclient.ObjectKeyFromObject(task)
	requested := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		requested = false
		current := &corev1alpha1.Task{}
		if err := reader.Get(ctx, key, current); err != nil {
			return crclient.IgnoreNotFound(err)
		}
		if current.UID != task.UID || !current.DeletionTimestamp.IsZero() {
			return nil
		}
		message, alreadyRequested := current.Annotations[labels.AnnotationCancelRequested]
		tracking := supersession != nil && supersession.trackCompletion
		if alreadyRequested && message != repositoryMonitorReviewSupersededMessage && !tracking {
			return nil
		}
		if alreadyRequested && (supersession == nil || current.Annotations[repositoryMonitorSupersessionHead] != "" && current.Annotations[repositoryMonitorSupersessionRun] != "") {
			requested = true
			*task = *current
			return nil
		}
		canCancel := repositoryMonitorTaskAcceptsCancellation(current)
		if !alreadyRequested && !canCancel && !tracking {
			return nil
		}
		base := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		if canCancel && !alreadyRequested {
			current.Annotations[labels.AnnotationCancelRequested] = repositoryMonitorReviewSupersededMessage
		}
		if supersession != nil {
			current.Annotations[repositoryMonitorSupersessionHead] = supersession.head
			current.Annotations[repositoryMonitorSupersessionRun] = supersession.run
			if current.Labels == nil {
				current.Labels = map[string]string{}
			}
			current.Labels[repositoryMonitorSupersessionPendingLabel] = supersession.monitorUID
		}
		if err := r.Patch(ctx, current, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})); err != nil {
			return crclient.IgnoreNotFound(err)
		}
		requested = true
		*task = *current
		return nil
	})
	return requested, err
}

func repositoryMonitorTaskAcceptsCancellation(task *corev1alpha1.Task) bool {
	if strings.TrimSpace(task.Spec.Schedule) != "" {
		return false
	}
	phase := task.Status.Phase
	return phase == "" || phase == corev1alpha1.TaskPhasePending || phase == corev1alpha1.TaskPhaseRunning
}

func repositoryMonitorReviewRetired(annotations map[string]string) bool {
	return annotations[labels.AnnotationCancelRequested] == repositoryMonitorReviewSupersededMessage ||
		(annotations[repositoryMonitorSupersessionRun] != "" && annotations[repositoryMonitorSupersessionHead] != "")
}

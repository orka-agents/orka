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
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	repositoryMonitorReviewVerdictSuperseded  = "superseded"
	repositoryMonitorReviewSupersededEvent    = "review_superseded"
	repositoryMonitorReviewSupersededMessage  = "review cancelled: the pull request head changed before the review finished"
	repositoryMonitorSupersessionPendingLabel = "orka.ai/review-supersession-pending"
	repositoryMonitorSupersessionHead         = "orka.ai/review-supersession-head"
	repositoryMonitorSupersessionRun          = "orka.ai/review-supersession-run"
	repositoryMonitorSupersessionTracking     = "orka.ai/review-supersession-tracking"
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
	reviewTask, err := r.supersededRepositoryMonitorReviewTask(ctx, reader, monitor, existing, pr)
	if err != nil || reviewTask == nil {
		return repositoryMonitorSupersessionUnchanged, err
	}
	if carried, err := r.repositoryMonitorReviewCarriesForward(ctx, monitor, pr, reviewTask); err != nil || carried {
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
	head       string
	run        string
	monitorUID string
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorSupersession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, number int64) error {
	head := task.Annotations[repositoryMonitorSupersessionHead]
	oldHead := task.Annotations[labels.AnnotationMonitorHeadSHA]
	eventID := "mevt-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(repositoryMonitorReviewSupersededEvent+"/"+task.Namespace+"/"+task.Name+"/"+string(task.UID))).String()
	err := r.createMonitorEventWithID(ctx, eventID, monitor, task.Annotations[repositoryMonitorSupersessionRun], repositoryMonitorPullRequestKind, number, head, repositoryMonitorReviewSupersededEvent, fmt.Sprintf("Pull request #%d review of %s: cancellation requested after the head changed to %s", number, oldHead, head), map[string]any{
		eventTaskNameField: task.Name,
		"supersededHead":   oldHead,
		eventHeadSHAField:  head,
	})
	if err != nil && !errors.Is(err, store.ErrConflict) {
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
	if err != nil || number <= 0 || task.Annotations[labels.AnnotationCancelRequested] != repositoryMonitorReviewSupersededMessage || task.Annotations[repositoryMonitorSupersessionHead] == "" ||
		validateRepositoryMonitorReviewTaskItemBinding(task, monitor, repositoryMonitorPullRequestKind, number) != nil {
		return true, nil
	}
	tracking := task.Annotations[repositoryMonitorSupersessionTracking] == "true"
	if !tracking {
		if err := r.recoverRepositoryMonitorSupersession(ctx, monitor, task, number); err != nil {
			return false, err
		}
	}
	reader := uncachedReader(r.APIReader, r.Client)
	settled, err := r.settleSupersededRepositoryMonitorValidationTask(ctx, reader, monitor, task)
	if err != nil || !settled || !task.Status.Phase.IsTerminal() {
		return false, err
	}
	cleaned, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, &store.ReviewRecord{})
	if err != nil || !cleaned || tracking {
		return cleaned, err
	}
	base := task.DeepCopy()
	if strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationImage]) != "" {
		task.Annotations[repositoryMonitorSupersessionTracking] = "true"
	} else {
		delete(task.Labels, repositoryMonitorSupersessionPendingLabel)
	}
	return true, crclient.IgnoreNotFound(r.Patch(ctx, task, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})))
}

func (r *RepositoryMonitorReconciler) recoverRepositoryMonitorSupersession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, number int64) error {
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, strconv.FormatInt(number, 10))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := r.recordRepositoryMonitorSupersession(ctx, monitor, item, task, number); err != nil {
		return err
	}
	head := task.Annotations[repositoryMonitorSupersessionHead]
	if item != nil && (item.LastReviewedHeadSHA == head || (item.HeadSHA == head && item.LastReviewID != "")) {
		return nil
	}
	filter := store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: head, Phase: repositoryMonitorRunPhaseQueued, Limit: 50}
	for {
		runs, next, err := r.Store.ListMonitorRuns(ctx, filter)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.CommandEventID == "" {
				return nil
			}
		}
		if next == "" {
			break
		}
		filter.Cursor = next
	}
	id := "supersession-" + repositoryMonitorShortHash(string(monitor.UID)+"/"+task.Name+"/"+string(task.UID)+"/"+head)
	return ignoreRepositoryMonitorSupersessionRunConflict(r.Store.CreateMonitorRun(ctx, &store.MonitorRun{
		ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "supersession",
		TargetKind: repositoryMonitorPullRequestKind, TargetNumber: number, TargetSHA: head,
		Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now(),
	}))
}

func ignoreRepositoryMonitorSupersessionRunConflict(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return nil
	}
	return err
}

func (r *RepositoryMonitorReconciler) supersededRepositoryMonitorReviewTask(ctx context.Context, reader crclient.Reader, monitor *corev1alpha1.RepositoryMonitor, existing *store.MonitorItem, pr repositoryMonitorPullRequest) (*corev1alpha1.Task, error) {
	task := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: existing.LastReviewID}, task); err != nil {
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
	if task.Status.Phase.IsTerminal() && task.Annotations[labels.AnnotationCancelRequested] != repositoryMonitorReviewSupersededMessage {
		return nil, nil
	}
	return task, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewCarriesForward(_ context.Context, _ *corev1alpha1.RepositoryMonitor, _ repositoryMonitorPullRequest, _ *corev1alpha1.Task) (bool, error) {
	return false, nil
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
		if alreadyRequested && message != repositoryMonitorReviewSupersededMessage {
			return nil
		}
		if alreadyRequested && (supersession == nil || current.Annotations[repositoryMonitorSupersessionHead] != "") {
			requested = true
			*task = *current
			return nil
		}
		if !alreadyRequested && !repositoryMonitorTaskAcceptsCancellation(current) {
			return nil
		}
		base := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[labels.AnnotationCancelRequested] = repositoryMonitorReviewSupersededMessage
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

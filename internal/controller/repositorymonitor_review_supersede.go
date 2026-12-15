package controller

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	repositoryMonitorReviewVerdictSuperseded = "superseded"
	repositoryMonitorReviewSupersededEvent   = "review_superseded"
	repositoryMonitorReviewSupersededMessage = "review cancelled: the pull request head changed before the review finished"
)

func (r *RepositoryMonitorReconciler) supersedeRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository, token string, pr repositoryMonitorPullRequest, existing, item *store.MonitorItem) error {
	if existing == nil || item == nil || existing.LastVerdict != repositoryMonitorRunPhaseQueued || strings.TrimSpace(existing.LastReviewID) == "" || strings.TrimSpace(pr.HeadSHA) == "" {
		return nil
	}
	reader := uncachedReader(r.APIReader, r.Client)
	reviewTask, err := r.supersededRepositoryMonitorReviewTask(ctx, reader, monitor, existing, pr)
	if err != nil || reviewTask == nil {
		return err
	}
	if carried, err := r.repositoryMonitorReviewCarriesForward(ctx, monitor, pr, reviewTask); err != nil || carried {
		return err
	}
	if !repositoryMonitorReviewsEveryPush(monitor.Spec, pr) {
		earlier, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, pr.Number)
		if err != nil || earlier != nil {
			return err
		}
	}
	current, err := r.fetchRepositoryMonitorPullRequest(ctx, owner, repository, token, pr.Number)
	if err != nil {
		return err
	}
	if current.State != repositoryMonitorItemStateOpen || current.HeadSHA != pr.HeadSHA {
		return nil
	}
	cancelled, err := r.requestRepositoryMonitorTaskCancellation(ctx, reader, reviewTask)
	if err != nil || !cancelled {
		return err
	}
	if err := r.requestRepositoryMonitorValidationCancellation(ctx, reader, monitor, reviewTask); err != nil {
		return err
	}
	supersededHead := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA])
	item.LastReviewID = ""
	item.LastVerdict = repositoryMonitorReviewVerdictSuperseded
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return err
	}
	return r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewSupersededEvent, fmt.Sprintf("Pull request #%d review of %s cancelled: the head changed to %s", pr.Number, supersededHead, pr.HeadSHA), map[string]any{
		eventTaskNameField: reviewTask.Name,
		"supersededHead":   supersededHead,
		eventHeadSHAField:  pr.HeadSHA,
	})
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

func (r *RepositoryMonitorReconciler) requestRepositoryMonitorValidationCancellation(ctx context.Context, reader crclient.Reader, monitor *corev1alpha1.RepositoryMonitor, review *corev1alpha1.Task) error {
	if strings.TrimSpace(review.Annotations[labels.AnnotationRepositoryValidationImage]) == "" {
		return nil
	}
	name := tools.RepositoryValidationTaskName(review)
	if name == "" {
		return nil
	}
	validation := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: review.Namespace, Name: name}, validation); err != nil {
		return crclient.IgnoreNotFound(err)
	}
	if validateRepositoryMonitorValidationCleanupIdentity(monitor, review, validation) != nil {
		return nil
	}
	_, err := r.requestRepositoryMonitorTaskCancellation(ctx, reader, validation)
	return err
}

func (r *RepositoryMonitorReconciler) requestRepositoryMonitorTaskCancellation(ctx context.Context, reader crclient.Reader, task *corev1alpha1.Task) (bool, error) {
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
		if message, ok := current.Annotations[labels.AnnotationCancelRequested]; ok {
			requested = message == repositoryMonitorReviewSupersededMessage
			return nil
		}
		if current.Status.Phase.IsTerminal() {
			return nil
		}
		base := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[labels.AnnotationCancelRequested] = repositoryMonitorReviewSupersededMessage
		if err := r.Patch(ctx, current, crclient.MergeFromWithOptions(base, crclient.MergeFromWithOptimisticLock{})); err != nil {
			return crclient.IgnoreNotFound(err)
		}
		requested = true
		return nil
	})
	return requested, err
}

package controller

import (
	"context"
	"errors"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type repositoryMonitorSessionDeleter interface {
	DeleteSession(ctx context.Context, namespace, name string) error
}

type repositoryMonitorSessionCleanupCompletions interface {
	GetSessionCleanupCompletion(ctx context.Context, namespace, name string) (*store.SessionCleanupCompletion, error)
}

func (r *RepositoryMonitorReconciler) sweepIssuePublicationSessions(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) error {
	if r.SessionDeleter == nil || r.DurableControlStore == nil || monitor.UID == "" || monitor.Spec.Agents.Repairer != nil {
		return nil
	}
	repo := repositoryMonitorCanonicalRepo(monitor)
	if repo == "" {
		return nil
	}
	repositoryID := "github.com/" + strings.ToLower(repo)
	filter := store.ImplementationJobFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorIssuePhasePROpened, Limit: 100,
	}
	for {
		jobs, next, err := r.Store.ListImplementationJobs(ctx, filter)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if !strings.EqualFold(job.Repo, repo) {
				continue
			}
			if err := r.cleanupIssuePublicationSession(ctx, monitor, job, repositoryID); err != nil &&
				!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotReady) {
				log.FromContext(ctx).Error(err, "failed to clean up issue publication Session", "job", job.ID)
			}
		}
		if next == "" {
			return nil
		}
		filter.Cursor = next
	}
}

func (r *RepositoryMonitorReconciler) cleanupIssuePublicationSession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job store.ImplementationJob, repositoryID string) error {
	ref, err := canonicalWorkspaceBranchRef(job.Branch)
	if err != nil {
		return nil
	}
	taskName := firstNonEmptyString(job.MutationTaskName, job.TaskName)
	if taskName == "" {
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	task := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: taskName}, task); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !issuePublicationTaskOwnedByMonitor(task, monitor) {
		return nil
	}
	branch, _, ok := repositoryMonitorACPDeliveryReceipt(task)
	if !ok || branch != job.Branch {
		return nil
	}
	sessionName := repositoryMonitorPublicationSessionName(monitor, branch)
	if task.Spec.SessionRef == nil || task.Spec.SessionRef.Name != sessionName {
		return nil
	}
	publication, err := r.DurableControlStore.GetPublication(ctx, task.Status.Delivery.PublicationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if publication.ID != task.Status.Delivery.PublicationID || publication.Namespace != monitor.Namespace ||
		publication.TaskUID != string(task.UID) || publication.SessionUID == "" ||
		publication.State != store.PublicationVerifiedExact || publication.TargetRepositoryID != repositoryID || publication.TargetRef != ref {
		return nil
	}
	return r.cleanupBoundIssuePublicationSession(ctx, monitor.Namespace, sessionName, publication.SessionUID)
}

func issuePublicationTaskOwnedByMonitor(task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) bool {
	owner := metav1.GetControllerOf(task)
	return task.Namespace == monitor.Namespace && task.UID != "" && owner != nil && owner.UID == monitor.UID &&
		owner.Name == monitor.Name && owner.Kind == "RepositoryMonitor" && owner.APIVersion == corev1alpha1.GroupVersion.String()
}

func (r *RepositoryMonitorReconciler) cleanupBoundIssuePublicationSession(ctx context.Context, namespace, name, uid string) error {
	control, err := r.DurableControlStore.GetSessionControl(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return r.verifyIssuePublicationSessionCleanup(ctx, namespace, name, uid)
	}
	if err != nil {
		return err
	}
	if control.Namespace != namespace || control.SessionName != name || control.SessionUID != uid {
		return nil
	}
	return r.SessionDeleter.DeleteSession(ctx, namespace, name)
}

func (r *RepositoryMonitorReconciler) verifyIssuePublicationSessionCleanup(ctx context.Context, namespace, name, uid string) error {
	if r.SessionCleanupCompletions == nil {
		return store.ErrNotReady
	}
	completion, err := r.SessionCleanupCompletions.GetSessionCleanupCompletion(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrNotReady
	}
	if err != nil {
		return err
	}
	if completion.Namespace != namespace || completion.SessionName != name || completion.SessionUID != uid {
		return store.ErrNotReady
	}
	return nil
}

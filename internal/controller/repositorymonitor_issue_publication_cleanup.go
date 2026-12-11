package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const repositoryMonitorIssuePublicationCleanupPageSize = 50

var errRepositoryMonitorBranchClaimHandoffPending = errors.New("publication branch claim has not been released to the repair Session")

type repositoryMonitorSessionDeleter interface {
	DeleteSession(ctx context.Context, namespace, name string) error
}

type repositoryMonitorSessionCleanupCompletions interface {
	GetSessionCleanupCompletion(ctx context.Context, namespace, name string) (*store.SessionCleanupCompletion, error)
}

type issuePublicationCleanupProgress struct {
	mu       sync.Mutex
	monitors map[types.UID]*issuePublicationCleanupCursor
}

type issuePublicationCleanupCursor struct {
	cursor string
	done   map[string]struct{}
}

func (p *issuePublicationCleanupProgress) forMonitor(uid types.UID) *issuePublicationCleanupCursor {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.monitors == nil {
		p.monitors = map[types.UID]*issuePublicationCleanupCursor{}
	}
	state := p.monitors[uid]
	if state == nil {
		state = &issuePublicationCleanupCursor{done: map[string]struct{}{}}
		p.monitors[uid] = state
	}
	return state
}

func repositoryMonitorImplementationSessionName(monitor *corev1alpha1.RepositoryMonitor, branch string) string {
	return repositoryMonitorBoundedDNSName(fmt.Sprintf("monimpl-%s-%s", monitor.Name, repositoryMonitorShortHash(branch)), 63)
}

func repositoryMonitorRetiredRepairSessionName(monitor *corev1alpha1.RepositoryMonitor, sessionKey string) string {
	return repositoryMonitorBoundedDNSName(fmt.Sprintf("monrepair-%s-%s", monitor.Name, repositoryMonitorShortHash(sessionKey)), 63)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairSessionName(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, sessionKey string) (string, error) {
	name := repositoryMonitorPublicationSessionName(monitor, sessionKey)
	if r.SessionCleanupCompletions == nil {
		return name, nil
	}
	completion, err := r.SessionCleanupCompletions.GetSessionCleanupCompletion(ctx, monitor.Namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return name, nil
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(completion.SessionUID) == "" {
		return name, nil
	}
	return repositoryMonitorRetiredRepairSessionName(monitor, sessionKey), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairBranchClaimReleased(ctx context.Context, namespace string, workspace *corev1alpha1.WorkspaceConfig, sessionName string) error {
	if r.DurableControlStore == nil {
		return nil
	}
	target, err := workspacePublicationRepository(workspace)
	if err != nil {
		return err
	}
	id, err := store.CanonicalBranchClaimID(target.ID, "refs/heads/"+strings.TrimPrefix(strings.TrimSpace(workspace.PushBranch), "refs/heads/"))
	if err != nil {
		return err
	}
	claim, err := r.DurableControlStore.GetBranchClaim(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if claim.OwnerKind == store.BranchClaimOwnerSession && claim.Availability == store.BranchClaimAvailable {
		control, err := r.DurableControlStore.GetSessionControl(ctx, namespace, sessionName)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && control.Namespace == namespace && control.SessionName == sessionName && control.SessionUID == claim.OwnerUID {
			return nil
		}
	}
	return fmt.Errorf("%w: branch %s", errRepositoryMonitorBranchClaimHandoffPending, workspace.PushBranch)
}

func (r *RepositoryMonitorReconciler) sweepIssuePublicationSessions(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) error {
	if r.SessionDeleter == nil || r.DurableControlStore == nil || monitor.UID == "" {
		return nil
	}
	repo := repositoryMonitorCanonicalRepo(monitor)
	if repo == "" {
		return nil
	}
	repositoryID := "github.com/" + strings.ToLower(repo)
	progress := r.issuePublicationCleanup.forMonitor(monitor.UID)
	first, err := r.sweepIssuePublicationSessionPage(ctx, monitor, progress, repo, repositoryID, "")
	if err != nil {
		return err
	}
	if progress.cursor == "" {
		progress.cursor = first
		return nil
	}
	next, err := r.sweepIssuePublicationSessionPage(ctx, monitor, progress, repo, repositoryID, progress.cursor)
	if err != nil {
		progress.cursor = ""
		return err
	}
	progress.cursor = next
	return nil
}

func (r *RepositoryMonitorReconciler) sweepIssuePublicationSessionPage(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, progress *issuePublicationCleanupCursor, repo, repositoryID, cursor string) (string, error) {
	jobs, next, err := r.Store.ListImplementationJobs(ctx, store.ImplementationJobFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorIssuePhasePROpened,
		Limit: repositoryMonitorIssuePublicationCleanupPageSize, Cursor: cursor,
	})
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		if _, ok := progress.done[job.ID]; ok {
			continue
		}
		if !strings.EqualFold(job.Repo, repo) {
			progress.done[job.ID] = struct{}{}
			continue
		}
		done, err := r.cleanupIssuePublicationSession(ctx, monitor, job, repositoryID)
		if err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotReady) {
			log.FromContext(ctx).Error(err, "failed to clean up issue publication Session", "job", job.ID)
		}
		if done {
			progress.done[job.ID] = struct{}{}
		}
	}
	return next, nil
}

func (r *RepositoryMonitorReconciler) cleanupIssuePublicationSession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job store.ImplementationJob, repositoryID string) (bool, error) {
	ref, err := canonicalWorkspaceBranchRef(job.Branch)
	if err != nil {
		return true, nil
	}
	taskName := firstNonEmptyString(job.MutationTaskName, job.TaskName)
	if taskName == "" {
		return true, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	task := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: taskName}, task); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !issuePublicationTaskOwnedByMonitor(task, monitor) {
		return true, nil
	}
	branch, _, ok := repositoryMonitorACPDeliveryReceipt(task)
	if !ok || branch != job.Branch || task.Spec.SessionRef == nil {
		return true, nil
	}
	sessionName := task.Spec.SessionRef.Name
	switch sessionName {
	case repositoryMonitorImplementationSessionName(monitor, branch):
	case repositoryMonitorPublicationSessionName(monitor, branch):
		if monitor.Spec.Agents.Repairer != nil {
			return true, nil
		}
	default:
		return true, nil
	}
	publication, err := r.DurableControlStore.GetPublication(ctx, task.Status.Delivery.PublicationID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if publication.ID != task.Status.Delivery.PublicationID || publication.Namespace != monitor.Namespace ||
		publication.TaskUID != string(task.UID) || publication.SessionUID == "" ||
		publication.State != store.PublicationVerifiedExact || publication.TargetRepositoryID != repositoryID || publication.TargetRef != ref {
		return true, nil
	}
	return r.cleanupBoundIssuePublicationSession(ctx, monitor.Namespace, sessionName, publication.SessionUID)
}

func issuePublicationTaskOwnedByMonitor(task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) bool {
	owner := metav1.GetControllerOf(task)
	return task.Namespace == monitor.Namespace && task.UID != "" && owner != nil && owner.UID == monitor.UID &&
		owner.Name == monitor.Name && owner.Kind == "RepositoryMonitor" && owner.APIVersion == corev1alpha1.GroupVersion.String()
}

func (r *RepositoryMonitorReconciler) cleanupBoundIssuePublicationSession(ctx context.Context, namespace, name, uid string) (bool, error) {
	control, err := r.DurableControlStore.GetSessionControl(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		if err := r.verifyIssuePublicationSessionCleanup(ctx, namespace, name, uid); err != nil {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if control.Namespace != namespace || control.SessionName != name || control.SessionUID != uid {
		return true, nil
	}
	if err := r.SessionDeleter.DeleteSession(ctx, namespace, name); err != nil {
		return false, err
	}
	if err := r.verifyIssuePublicationSessionCleanup(ctx, namespace, name, uid); err != nil {
		return false, nil
	}
	return true, nil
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

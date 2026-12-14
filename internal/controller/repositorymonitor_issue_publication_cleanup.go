package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	repositoryMonitorIssuePublicationCleanupPageSize = 50
	repositoryMonitorClaimHandoffRetryDelay          = 30 * time.Second
	repositoryMonitorClaimHandoffMaxWaits            = 120
	repositoryMonitorClaimHandoffEvent               = store.MonitorRepairClaimHandoffEvent
)

var (
	errRepositoryMonitorBranchClaimHandoffPending = errors.New("publication branch claim has not been released to the repair Session")
	errRepositoryMonitorClaimHandoffExpired       = errors.New("claim_handoff_expired")
)

const (
	repositoryMonitorReasonRepairClaimHandoffPending = "RepairClaimHandoffPending"
	repositoryMonitorRepairSessionGenerations        = 64
)

type repositoryMonitorSessionDeleter interface {
	DeleteSession(ctx context.Context, namespace, name string) error
}

type repositoryMonitorSessionCleanupCompletions interface {
	GetSessionCleanupCompletion(ctx context.Context, namespace, name string) (*store.SessionCleanupCompletion, error)
	HasSessionCleanupIntent(ctx context.Context, namespace, name string) (bool, error)
}

type issuePublicationCleanupOutcome int

const (
	issuePublicationCleanupPending issuePublicationCleanupOutcome = iota
	issuePublicationCleanupCompleted
	issuePublicationCleanupSkipped
)

type issuePublicationCleanupProgress struct {
	mu       sync.Mutex
	monitors map[types.UID]*issuePublicationCleanupCursor
}

type issuePublicationCleanupCursor struct {
	cursor     string
	generation int64
	completed  map[string]struct{}
	skipped    map[string]struct{}
}

func (p *issuePublicationCleanupProgress) forMonitor(uid types.UID) *issuePublicationCleanupCursor {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.monitors == nil {
		p.monitors = map[types.UID]*issuePublicationCleanupCursor{}
	}
	state := p.monitors[uid]
	if state == nil {
		state = &issuePublicationCleanupCursor{completed: map[string]struct{}{}, skipped: map[string]struct{}{}}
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

func repositoryMonitorRepairSessionNames(monitor *corev1alpha1.RepositoryMonitor, sessionKey string) []string {
	names := make([]string, 0, repositoryMonitorRepairSessionGenerations)
	names = append(names, repositoryMonitorPublicationSessionName(monitor, sessionKey), repositoryMonitorRetiredRepairSessionName(monitor, sessionKey))
	for generation := len(names); generation < repositoryMonitorRepairSessionGenerations; generation++ {
		names = append(names, repositoryMonitorRetiredRepairSessionName(monitor, fmt.Sprintf("generation %d %s", generation, sessionKey)))
	}
	return names
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairSessionName(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, sessionKey string) (string, error) {
	names := repositoryMonitorRepairSessionNames(monitor, sessionKey)
	if r.SessionCleanupCompletions == nil {
		return names[0], nil
	}
	for i, name := range names {
		retired, err := r.repositoryMonitorRepairSessionNameRetired(ctx, monitor.Namespace, name)
		if err != nil {
			if i == 0 {
				return name, err
			}
			return "", err
		}
		if !retired {
			return name, nil
		}
	}
	return "", fmt.Errorf("%w: repair Session names for %s are retired", store.ErrConflict, sessionKey)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairSessionNameRetired(ctx context.Context, namespace, name string) (bool, error) {
	pending, err := r.SessionCleanupCompletions.HasSessionCleanupIntent(ctx, namespace, name)
	if err != nil {
		return false, err
	}
	if pending {
		return false, fmt.Errorf("%w: Session %s/%s cleanup is in progress", errRepositoryMonitorBranchClaimHandoffPending, namespace, name)
	}
	completion, err := r.SessionCleanupCompletions.GetSessionCleanupCompletion(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(completion.SessionUID) != "", nil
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
	if progress.generation != monitor.Generation {
		progress.generation = monitor.Generation
		progress.skipped = map[string]struct{}{}
	}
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
		if _, ok := progress.completed[job.ID]; ok {
			continue
		}
		if _, ok := progress.skipped[job.ID]; ok {
			continue
		}
		if !strings.EqualFold(job.Repo, repo) {
			progress.skipped[job.ID] = struct{}{}
			continue
		}
		outcome, err := r.cleanupIssuePublicationSession(ctx, monitor, job, repositoryID)
		if err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotReady) {
			log.FromContext(ctx).Error(err, "failed to clean up issue publication Session", "job", job.ID)
		}
		switch outcome {
		case issuePublicationCleanupCompleted:
			progress.completed[job.ID] = struct{}{}
		case issuePublicationCleanupSkipped:
			progress.skipped[job.ID] = struct{}{}
		case issuePublicationCleanupPending:
		}
	}
	return next, nil
}

func (r *RepositoryMonitorReconciler) cleanupIssuePublicationSession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job store.ImplementationJob, repositoryID string) (issuePublicationCleanupOutcome, error) {
	ref, err := canonicalWorkspaceBranchRef(job.Branch)
	if err != nil {
		return issuePublicationCleanupSkipped, nil
	}
	taskName := firstNonEmptyString(job.MutationTaskName, job.TaskName)
	if taskName == "" {
		return issuePublicationCleanupSkipped, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	task := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: taskName}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return issuePublicationCleanupSkipped, nil
		}
		return issuePublicationCleanupPending, err
	}
	if !issuePublicationTaskOwnedByMonitor(task, monitor) {
		return issuePublicationCleanupSkipped, nil
	}
	branch, _, ok := repositoryMonitorACPDeliveryReceipt(task)
	if !ok || branch != job.Branch || task.Spec.SessionRef == nil {
		return issuePublicationCleanupSkipped, nil
	}
	sessionName := task.Spec.SessionRef.Name
	switch sessionName {
	case repositoryMonitorImplementationSessionName(monitor, branch):
	case repositoryMonitorPublicationSessionName(monitor, branch):
		if monitor.Spec.Agents.Repairer != nil {
			return issuePublicationCleanupSkipped, nil
		}
	default:
		return issuePublicationCleanupSkipped, nil
	}
	publication, err := r.DurableControlStore.GetPublication(ctx, task.Status.Delivery.PublicationID)
	if errors.Is(err, store.ErrNotFound) {
		return issuePublicationCleanupSkipped, nil
	}
	if err != nil {
		return issuePublicationCleanupPending, err
	}
	if publication.ID != task.Status.Delivery.PublicationID || publication.Namespace != monitor.Namespace ||
		publication.TaskUID != string(task.UID) || publication.SessionUID == "" ||
		publication.State != store.PublicationVerifiedExact || publication.TargetRepositoryID != repositoryID || publication.TargetRef != ref {
		return issuePublicationCleanupSkipped, nil
	}
	return r.cleanupBoundIssuePublicationSession(ctx, monitor.Namespace, sessionName, publication.SessionUID)
}

func issuePublicationTaskOwnedByMonitor(task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) bool {
	owner := metav1.GetControllerOf(task)
	return task.Namespace == monitor.Namespace && task.UID != "" && owner != nil && owner.UID == monitor.UID &&
		owner.Name == monitor.Name && owner.Kind == "RepositoryMonitor" && owner.APIVersion == corev1alpha1.GroupVersion.String()
}

func (r *RepositoryMonitorReconciler) cleanupBoundIssuePublicationSession(ctx context.Context, namespace, name, uid string) (issuePublicationCleanupOutcome, error) {
	control, err := r.DurableControlStore.GetSessionControl(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		if err := r.verifyIssuePublicationSessionCleanup(ctx, namespace, name, uid); err != nil {
			return issuePublicationCleanupPending, err
		}
		return issuePublicationCleanupCompleted, nil
	}
	if err != nil {
		return issuePublicationCleanupPending, err
	}
	if control.Namespace != namespace || control.SessionName != name || control.SessionUID != uid {
		return issuePublicationCleanupSkipped, nil
	}
	if err := r.SessionDeleter.DeleteSession(ctx, namespace, name); err != nil {
		return issuePublicationCleanupPending, err
	}
	if err := r.verifyIssuePublicationSessionCleanup(ctx, namespace, name, uid); err != nil {
		return issuePublicationCleanupPending, nil
	}
	return issuePublicationCleanupCompleted, nil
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

func (r *RepositoryMonitorReconciler) deferRepositoryMonitorClaimHandoff(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, cause error) (time.Duration, bool, error) {
	waits, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorClaimHandoffEvent, Limit: repositoryMonitorClaimHandoffMaxWaits,
	})
	if err != nil {
		return 0, false, err
	}
	if len(waits) >= repositoryMonitorClaimHandoffMaxWaits {
		return 0, false, nil
	}
	delay := r.claimHandoffRetryDelay
	if delay <= 0 {
		delay = repositoryMonitorClaimHandoffRetryDelay
	}
	wakeup := time.Now().Add(delay).UTC().Truncate(time.Millisecond)
	if err := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorClaimHandoffEvent, repositoryScanConditionMessage(cause.Error(), "repair is waiting for the implementation branch claim"), map[string]any{store.MonitorRepairClaimHandoffWakeupField: wakeup}); err != nil {
		return 0, false, err
	}
	run.Phase = repositoryMonitorRunPhaseQueued
	run.StartedAt = wakeup
	run.CompletedAt = nil
	run.Error = ""
	if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
		return 0, false, err
	}
	r.claimHandoffDeferred.Store(run.ID, struct{}{})
	return delay, true, nil
}

func repositoryMonitorClaimHandoffExpired(cause error) error {
	return fmt.Errorf("%w: %w", errRepositoryMonitorClaimHandoffExpired, cause)
}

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
	repositoryMonitorRepairSessionWaitMaxDelay       = 5 * time.Minute
	repositoryMonitorRunStartedEvent                 = "run_started"
	repositoryMonitorClaimHandoffMaxWaits            = 120
	repositoryMonitorClaimHandoffEvent               = store.MonitorRepairClaimHandoffEvent
)

var (
	errRepositoryMonitorBranchClaimHandoffPending = errors.New("publication branch claim has not been released to the repair Session")
	errRepositoryMonitorClaimHandoffExpired       = errors.New("claim_handoff_expired")
	errRepositoryMonitorRepairSessionTaskPending  = errors.New("repair Session is still referenced by a live Task")
)

const (
	repositoryMonitorReasonRepairClaimHandoffPending = "RepairClaimHandoffPending"
	repositoryMonitorReasonRepairSessionTaskPending  = "RepairSessionTaskPending"
	repositoryMonitorRepairSessionGenerations        = 64
)

type repositoryMonitorClaimHandoff struct {
	claim  store.BranchClaim
	branch string
}

func (handoff *repositoryMonitorClaimHandoff) Error() string {
	return fmt.Sprintf("%s: branch %s", errRepositoryMonitorBranchClaimHandoffPending, handoff.branch)
}

func (handoff *repositoryMonitorClaimHandoff) Unwrap() error {
	return errRepositoryMonitorBranchClaimHandoffPending
}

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

type issuePublicationActivity struct {
	loaded       bool
	activeRefs   map[string]struct{}
	liveSessions map[string]struct{}
	liveUIDs     map[string]struct{}
}

func issuePublicationActivityKey(repositoryID, ref string) string {
	return strings.ToLower(repositoryID) + "\x00" + ref
}

func (a *issuePublicationActivity) busy(repositoryID, ref, sessionName, uid string) bool {
	if _, ok := a.activeRefs[issuePublicationActivityKey(repositoryID, ref)]; ok {
		return true
	}
	if _, ok := a.liveSessions[sessionName]; ok {
		return true
	}
	_, ok := a.liveUIDs[uid]
	return ok
}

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
	return &repositoryMonitorClaimHandoff{claim: *claim, branch: workspace.PushBranch}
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
	activity := &issuePublicationActivity{}
	first, err := r.sweepIssuePublicationSessionPage(ctx, monitor, progress, activity, repo, repositoryID, "")
	if err != nil {
		return err
	}
	if progress.cursor == "" {
		progress.cursor = first
		return nil
	}
	next, err := r.sweepIssuePublicationSessionPage(ctx, monitor, progress, activity, repo, repositoryID, progress.cursor)
	if err != nil {
		progress.cursor = ""
		return err
	}
	progress.cursor = next
	return nil
}

func (r *RepositoryMonitorReconciler) sweepIssuePublicationSessionPage(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, progress *issuePublicationCleanupCursor, activity *issuePublicationActivity, repo, repositoryID, cursor string) (string, error) {
	jobs, next, err := r.Store.ListImplementationJobs(ctx, store.ImplementationJobFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Phases: []string{repositoryMonitorIssuePhasePROpened, repositoryMonitorIssuePhaseBlocked},
		Limit: repositoryMonitorIssuePublicationCleanupPageSize, Cursor: cursor,
	})
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		if job.Phase != repositoryMonitorIssuePhasePROpened && job.Phase != repositoryMonitorIssuePhaseBlocked {
			continue
		}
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
		outcome, err := r.cleanupIssuePublicationSession(ctx, monitor, activity, job, repositoryID)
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

func (r *RepositoryMonitorReconciler) cleanupIssuePublicationSession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, activity *issuePublicationActivity, job store.ImplementationJob, repositoryID string) (issuePublicationCleanupOutcome, error) {
	ref, err := canonicalWorkspaceBranchRef(job.Branch)
	if err != nil {
		return issuePublicationCleanupSkipped, nil
	}
	task, err := r.issuePublicationJobTask(ctx, job, repositoryID, ref)
	if err != nil || task == nil {
		return issuePublicationCleanupPending, err
	}
	if !issuePublicationTaskOwnedByMonitor(task, monitor) {
		return issuePublicationCleanupSkipped, nil
	}
	sessionName := taskSessionName(task)
	switch sessionName {
	case repositoryMonitorImplementationSessionName(monitor, job.Branch):
	case repositoryMonitorPublicationSessionName(monitor, job.Branch):
		if monitor.Spec.Agents.Repairer != nil {
			return issuePublicationCleanupSkipped, nil
		}
	default:
		return issuePublicationCleanupSkipped, nil
	}
	if !task.Status.Phase.IsTerminal() {
		return issuePublicationCleanupPending, nil
	}
	uid, err := r.issuePublicationExactSessionUID(ctx, task, repositoryID, ref)
	if err != nil {
		return issuePublicationCleanupPending, err
	}
	if uid == "" {
		uid, err = r.issuePublicationClaimSessionUID(ctx, task, repositoryID, ref)
		if errors.Is(err, store.ErrNotFound) {
			uid, err = issuePublicationTaskSessionUID(task), nil
			if uid == "" {
				return issuePublicationCleanupSkipped, nil
			}
		}
		if err != nil || uid == "" {
			return issuePublicationCleanupPending, err
		}
	}
	if err := r.loadIssuePublicationActivity(ctx, monitor, activity); err != nil {
		return issuePublicationCleanupPending, err
	}
	if activity.busy(repositoryID, ref, sessionName, uid) {
		return issuePublicationCleanupPending, nil
	}
	return r.cleanupBoundIssuePublicationSession(ctx, monitor.Namespace, sessionName, uid)
}

func (r *RepositoryMonitorReconciler) issuePublicationReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *RepositoryMonitorReconciler) issuePublicationJobTask(ctx context.Context, job store.ImplementationJob, repositoryID, ref string) (*corev1alpha1.Task, error) {
	reader := r.issuePublicationReader()
	for _, name := range []string{job.MutationTaskName, job.TaskName} {
		if name == "" {
			continue
		}
		task := &corev1alpha1.Task{}
		err := reader.Get(ctx, client.ObjectKey{Namespace: job.MonitorNamespace, Name: name}, task)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if issuePublicationTaskMatchesBranch(task, repositoryID, ref) {
			return task, nil
		}
	}
	return nil, nil
}

func issuePublicationTaskMatchesBranch(task *corev1alpha1.Task, repositoryID, ref string) bool {
	if task.Spec.Workspace == nil || task.Spec.Workspace.Intent != corev1alpha1.WorkspaceIntentWrite || taskSessionName(task) == "" {
		return false
	}
	target, err := workspacePublicationRepository(task.Spec.Workspace)
	if err != nil || target.ID != repositoryID {
		return false
	}
	taskRef, err := canonicalWorkspaceBranchRef(task.Spec.Workspace.PushBranch)
	return err == nil && taskRef == ref
}

func issuePublicationTaskSessionUID(task *corev1alpha1.Task) string {
	if task.Status.Execution == nil {
		return ""
	}
	return task.Status.Execution.RuntimeSessionUID
}

func issuePublicationMatchesTask(publication *store.Publication, task *corev1alpha1.Task, id, repositoryID, ref string) bool {
	return publication.ID == id && publication.Namespace == task.Namespace && publication.TaskUID == string(task.UID) &&
		publication.SessionUID != "" && publication.TargetRepositoryID == repositoryID && publication.TargetRef == ref
}

func (r *RepositoryMonitorReconciler) issuePublicationExactSessionUID(ctx context.Context, task *corev1alpha1.Task, repositoryID, ref string) (string, error) {
	branch, _, ok := repositoryMonitorACPDeliveryReceipt(task)
	if !ok || "refs/heads/"+branch != ref {
		return "", nil
	}
	id := task.Status.Delivery.PublicationID
	publication, err := r.DurableControlStore.GetPublication(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if publication.State == store.PublicationVerifiedExact && issuePublicationMatchesTask(publication, task, id, repositoryID, ref) {
		return publication.SessionUID, nil
	}
	return "", nil
}

func (r *RepositoryMonitorReconciler) issuePublicationTaskMatchesClaim(ctx context.Context, task *corev1alpha1.Task, claim *store.BranchClaim) (bool, error) {
	if issuePublicationTaskSessionUID(task) == claim.OwnerUID {
		return true, nil
	}
	if task.Status.Execution == nil || task.Status.Execution.Attempt == 0 || task.Status.Execution.PromptID == "" {
		return false, nil
	}
	id := publicationID(task)
	publication, err := r.DurableControlStore.GetPublication(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return issuePublicationMatchesTask(publication, task, id, claim.RepositoryID, claim.Ref) && publication.SessionUID == claim.OwnerUID &&
		publication.BranchClaimID == claim.ID && publication.BranchClaimGeneration == claim.Generation, nil
}

func (r *RepositoryMonitorReconciler) issuePublicationClaimSessionUID(ctx context.Context, task *corev1alpha1.Task, repositoryID, ref string) (string, error) {
	claimID, err := store.CanonicalBranchClaimID(repositoryID, ref)
	if err != nil {
		return "", err
	}
	claim, err := r.DurableControlStore.GetBranchClaim(ctx, claimID)
	if err != nil {
		return "", err
	}
	if claim.ID != claimID || claim.RepositoryID != repositoryID || claim.Ref != ref ||
		claim.OwnerKind != store.BranchClaimOwnerSession || claim.OwnerUID == "" {
		return "", nil
	}
	matches, err := r.issuePublicationTaskMatchesClaim(ctx, task, claim)
	if err != nil || !matches {
		return "", err
	}
	return claim.OwnerUID, nil
}

func (r *RepositoryMonitorReconciler) loadIssuePublicationActivity(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, activity *issuePublicationActivity) error {
	if activity.loaded {
		return nil
	}
	refs := map[string]struct{}{}
	filter := store.ImplementationJobFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Limit: repositoryMonitorIssuePublicationCleanupPageSize,
		Phases: []string{
			repositoryMonitorIssuePhaseImplementationQueued,
			repositoryMonitorIssuePhaseImplementing,
			repositoryMonitorIssuePhasePatchReady,
			repositoryMonitorIssuePhaseMutationQueued,
			repositoryMonitorIssuePhaseMutatingToPR,
		},
	}
	for {
		jobs, next, err := r.Store.ListImplementationJobs(ctx, filter)
		if err != nil {
			return err
		}
		for _, candidate := range jobs {
			if !repositoryMonitorImplementationJobActive(candidate.Phase) {
				continue
			}
			if candidateRef, err := canonicalWorkspaceBranchRef(candidate.Branch); err == nil {
				refs[issuePublicationActivityKey("github.com/"+candidate.Repo, candidateRef)] = struct{}{}
			}
		}
		if next == "" {
			break
		}
		filter.Cursor = next
	}
	sessions, uids := map[string]struct{}{}, map[string]struct{}{}
	reader := r.issuePublicationReader()
	for cursor := ""; ; {
		var tasks corev1alpha1.TaskList
		if err := reader.List(ctx, &tasks, client.InNamespace(monitor.Namespace), client.Limit(repositoryMonitorIssuePublicationCleanupPageSize), client.Continue(cursor)); err != nil {
			return err
		}
		for i := range tasks.Items {
			task := &tasks.Items[i]
			if task.Status.Phase.IsTerminal() {
				continue
			}
			name := taskSessionName(task)
			if name != "" {
				sessions[name] = struct{}{}
			}
			if workspace := task.Spec.Workspace; name == "" && workspace != nil && strings.TrimSpace(workspace.PushBranch) != "" {
				target, targetErr := workspacePublicationRepository(workspace)
				pushRef, refErr := canonicalWorkspaceBranchRef(workspace.PushBranch)
				if targetErr == nil && refErr == nil {
					refs[issuePublicationActivityKey(target.ID, pushRef)] = struct{}{}
				}
			}
			if uid := issuePublicationTaskSessionUID(task); uid != "" {
				uids[uid] = struct{}{}
			}
		}
		cursor = tasks.Continue
		if cursor == "" {
			break
		}
	}
	activity.activeRefs, activity.liveSessions, activity.liveUIDs, activity.loaded = refs, sessions, uids, true
	return nil
}

func issuePublicationTaskOwnedByMonitor(task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor) bool {
	owner := metav1.GetControllerOf(task)
	return task.Namespace == monitor.Namespace && task.UID != "" && monitor.UID != "" && owner != nil && owner.UID == monitor.UID &&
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
	delay, wakeup := r.repositoryMonitorRepairRunWakeup()
	if err := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorClaimHandoffEvent, repositoryScanConditionMessage(cause.Error(), "repair is waiting for the implementation branch claim"), map[string]any{store.MonitorRepairClaimHandoffWakeupField: wakeup, repositoryMonitorEventOccurredAtField: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		return 0, false, err
	}
	if err := r.deferRepositoryMonitorRepairRun(ctx, run, repositoryMonitorRunPhaseQueued, wakeup); err != nil {
		return 0, false, err
	}
	r.repairRunDeferred.Store(run.ID, repositoryMonitorReasonRepairClaimHandoffPending)
	return delay, true, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairRunWakeup() (time.Duration, time.Time) {
	delay := r.claimHandoffRetryDelay
	if delay <= 0 {
		delay = repositoryMonitorClaimHandoffRetryDelay
	}
	return delay, time.Now().Add(delay).UTC().Truncate(time.Millisecond)
}

func (r *RepositoryMonitorReconciler) deferRepositoryMonitorRepairRun(ctx context.Context, run *store.MonitorRun, phase string, wakeup time.Time) error {
	run.Phase = phase
	run.StartedAt = wakeup
	run.CompletedAt = nil
	run.Error = ""
	return r.Store.UpdateMonitorRun(ctx, run)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorClaimHandoffExpired(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, cause error) error {
	expired := fmt.Errorf("%w: %w", errRepositoryMonitorClaimHandoffExpired, cause)
	handoff, ok := errors.AsType[*repositoryMonitorClaimHandoff](cause)
	if !ok {
		return fmt.Errorf("%w; claim holder unresolved", expired)
	}
	claim := &handoff.claim
	if claim.OwnerKind == store.BranchClaimOwnerSession && claim.OwnerUID != "" {
		if session, phase := r.issuePublicationClaimHolder(ctx, monitor, claim); session != "" {
			return fmt.Errorf("%w; holding Session %s/%s (implementation job phase %s)", expired, monitor.Namespace, session, phase)
		}
	}
	return fmt.Errorf("%w; claim holder unresolved (owner kind %q, UID %q)", expired, claim.OwnerKind, claim.OwnerUID)
}

func (r *RepositoryMonitorReconciler) issuePublicationClaimHolder(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, claim *store.BranchClaim) (string, string) {
	filter := store.ImplementationJobFilter{Namespace: monitor.Namespace, Limit: repositoryMonitorIssuePublicationCleanupPageSize}
	for {
		jobs, next, err := r.Store.ListImplementationJobs(ctx, filter)
		if err != nil {
			return "", ""
		}
		for _, job := range jobs {
			if name := r.issuePublicationJobClaimSession(ctx, monitor, job, claim); name != "" {
				return name, job.Phase
			}
		}
		if next == "" {
			return "", ""
		}
		filter.Cursor = next
	}
}

func (r *RepositoryMonitorReconciler) issuePublicationJobClaimSession(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job store.ImplementationJob, claim *store.BranchClaim) string {
	ref, err := canonicalWorkspaceBranchRef(job.Branch)
	if err != nil || job.MonitorNamespace != monitor.Namespace || ref != claim.Ref || !strings.EqualFold("github.com/"+job.Repo, claim.RepositoryID) || job.Phase == "" {
		return ""
	}
	task, err := r.issuePublicationJobTask(ctx, job, claim.RepositoryID, ref)
	if err != nil || task == nil {
		return ""
	}
	if job.MonitorName != monitor.Name {
		monitor = &corev1alpha1.RepositoryMonitor{}
		if err := r.issuePublicationReader().Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: job.MonitorName}, monitor); err != nil {
			return ""
		}
	}
	if !issuePublicationTaskOwnedByMonitor(task, monitor) {
		return ""
	}
	name := taskSessionName(task)
	control, err := r.DurableControlStore.GetSessionControl(ctx, task.Namespace, name)
	if err != nil || control.Namespace != task.Namespace || control.SessionName != name || control.SessionUID != claim.OwnerUID {
		return ""
	}
	if uid, err := r.issuePublicationExactSessionUID(ctx, task, claim.RepositoryID, ref); err == nil && uid == claim.OwnerUID {
		return name
	}
	if matches, err := r.issuePublicationTaskMatchesClaim(ctx, task, claim); err == nil && matches {
		return name
	}
	return ""
}

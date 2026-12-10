package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	repositoryMonitorReviewDesiredAction            = "review"
	repositoryMonitorReviewActionKind               = "pr_review"
	repositoryMonitorReviewTaskAttachedEvent        = "review_task_attached"
	repositoryMonitorReviewTaskMissingReason        = "review_task_missing"
	repositoryMonitorReviewSupersededReason         = "review_superseded"
	repositoryMonitorDetachedReviewActionLookup     = 50
	repositoryMonitorDetachedReviewActionPages      = 20
	repositoryMonitorStandingReviewLookup           = 25
	repositoryMonitorRereviewFailureReasonMaxLength = 32
)

func repositoryMonitorItemTracksReviewTask(item *store.MonitorItem, taskName string) bool {
	return item != nil && item.LastVerdict == repositoryMonitorRunPhaseQueued && strings.TrimSpace(taskName) != "" && item.LastReviewID == taskName
}

func repositoryMonitorItemTracksOtherReviewTask(item *store.MonitorItem, taskName string) bool {
	return item != nil && item.LastVerdict == repositoryMonitorRunPhaseQueued && strings.TrimSpace(item.LastReviewID) != "" && item.LastReviewID != taskName
}

func repositoryMonitorItemHasStandingReview(item *store.MonitorItem, headSHA string) bool {
	headSHA = strings.TrimSpace(headSHA)
	return item != nil && headSHA != "" && item.HeadSHA == headSHA && item.LastReviewedHeadSHA == headSHA
}

func (r *RepositoryMonitorReconciler) repositoryMonitorItemReviewRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (*store.ReviewRecord, error) {
	if id := strings.TrimSpace(item.LastReviewID); id != "" {
		record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, id)
		if err != nil && !errorsIsStoreNotFound(err) {
			return nil, err
		}
		if err == nil && record.MonitorName == monitor.Name && record.Kind == repositoryMonitorPullRequestKind && record.Number == item.Number && record.HeadSHA == item.LastReviewedHeadSHA {
			return record, nil
		}
	}
	return nil, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorStandingReviewRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (*store.ReviewRecord, error) {
	record, err := r.repositoryMonitorItemReviewRecord(ctx, monitor, item)
	if err != nil {
		return nil, err
	}
	if record != nil && repositoryMonitorReviewRecordMarksHeadFresh(record) && repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, record) {
		return record, nil
	}
	cursor := ""
	for {
		records, next, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			Kind:        repositoryMonitorPullRequestKind,
			Number:      item.Number,
			HeadSHA:     item.LastReviewedHeadSHA,
			Limit:       repositoryMonitorStandingReviewLookup,
			Cursor:      cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range records {
			if repositoryMonitorReviewRecordMarksHeadFresh(&records[i]) && repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, &records[i]) {
				return &records[i], nil
			}
		}
		if next == "" || next == cursor {
			break
		}
		cursor = next
	}
	return nil, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewTaskIngestible(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, taskName string) (bool, error) {
	var task corev1alpha1.Task
	if err := r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: taskName}, &task); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	halted, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview)
	return err == nil && !halted, err
}

func repositoryMonitorReviewRecordExpired(monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord, now time.Time) bool {
	ttl := monitor.Spec.Review.StaleReviewTTL
	return ttl != nil && ttl.Duration > 0 && (record.CreatedAt.IsZero() || now.Sub(record.CreatedAt) >= ttl.Duration)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCurrentStandingReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, headSHA string, now time.Time) (*store.ReviewRecord, error) {
	if !repositoryMonitorItemHasStandingReview(item, headSHA) {
		return nil, nil
	}
	standing, err := r.repositoryMonitorStandingReviewRecord(ctx, monitor, item)
	if err != nil || standing == nil || repositoryMonitorReviewRecordExpired(monitor, standing, now) {
		return nil, err
	}
	return standing, nil
}

func (r *RepositoryMonitorReconciler) keepRepositoryMonitorStandingReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord) (bool, error) {
	if record == nil || record.Verdict != repositoryMonitorReviewVerdictFailed {
		return false, nil
	}
	standing, err := r.repositoryMonitorCurrentStandingReview(ctx, monitor, item, record.HeadSHA, time.Now())
	if err != nil || standing == nil {
		return false, err
	}
	item.LastReviewID = standing.ID
	item.LastVerdict = standing.Verdict
	item.SkipReason = ""
	return true, r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorDetachedReviewSuperseded(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, record *store.ReviewRecord) (bool, error) {
	if repositoryMonitorItemTracksReviewTask(item, task.Name) {
		return false, nil
	}
	if repositoryMonitorItemTracksOtherReviewTask(item, task.Name) || record.HeadSHA != item.HeadSHA || !repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, record) {
		return true, nil
	}
	if record.ID != "" && item.LastReviewID == record.ID {
		return false, nil
	}
	if !repositoryMonitorReviewRecordMarksHeadFresh(record) {
		return true, nil
	}
	if !repositoryMonitorItemHasStandingReview(item, record.HeadSHA) {
		return false, nil
	}
	standing, err := r.repositoryMonitorStandingReviewRecord(ctx, monitor, item)
	if err != nil || standing == nil || standing.ID == record.ID {
		return false, err
	}
	return !repositoryMonitorReviewRecordExpired(monitor, standing, time.Now()) ||
		(!record.CreatedAt.IsZero() && standing.CreatedAt.After(record.CreatedAt)), nil
}

func (r *RepositoryMonitorReconciler) settleSupersededRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, record *store.ReviewRecord) (bool, error) {
	settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
	if err != nil || !settled {
		return false, err
	}
	if _, err := r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, task, item.Number, record.HeadSHA, repositoryMonitorWorkActionStatusBlocked, record.Verdict, repositoryMonitorReviewSupersededReason); err != nil {
		return false, err
	}
	return true, r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "review_result_superseded", fmt.Sprintf("Pull request #%d review result superseded", item.Number), map[string]any{
		eventTaskNameField: task.Name,
		eventVerdictField:  record.Verdict,
		eventReasonField:   repositoryMonitorReviewSupersededReason,
	})
}

func (r *RepositoryMonitorReconciler) applyRepositoryMonitorRejectedReviewToItem(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, record *store.ReviewRecord, reason string) (bool, error) {
	if !repositoryMonitorItemTracksReviewTask(item, task.Name) {
		return false, nil
	}
	if kept, err := r.keepRepositoryMonitorStandingReview(ctx, monitor, item, record); err != nil || kept {
		return false, err
	}
	return true, r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, reason)
}

func repositoryMonitorRejectedReviewWorkActionStatus(verdict string) string {
	if verdict == repositoryMonitorReviewVerdictFailed {
		return repositoryMonitorWorkActionStatusFailed
	}
	return repositoryMonitorWorkActionStatusBlocked
}

func (r *RepositoryMonitorReconciler) settleStoppedRepositoryMonitorReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task) (bool, error) {
	settled, err := r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, task, item.Number, expectedRepositoryMonitorReviewHeadSHA(item, task), repositoryMonitorWorkActionStatusCancelled, repositoryMonitorWorkActionStatusCancelled, repositoryMonitorIssueSkipStoppedByCommand)
	return settled > 0, err
}

func (r *RepositoryMonitorReconciler) settleRepositoryMonitorReviewTaskWorkActions(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task, number int64, headSHA, status, phase, reason string) (int, error) {
	commandIDs := []string{}
	seen := map[string]struct{}{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		commandIDs = append(commandIDs, id)
	}
	if status != repositoryMonitorWorkActionStatusCancelled {
		add(task.Annotations[repositoryMonitorIssueAnnotationCommandID])
	}
	actions, err := r.listActiveRepositoryMonitorReviewActions(ctx, store.WorkActionFilter{
		Namespace:     monitor.Namespace,
		MonitorName:   monitor.Name,
		TargetKind:    repositoryMonitorPullRequestKind,
		TargetNumber:  number,
		DesiredAction: repositoryMonitorReviewDesiredAction,
		TaskName:      task.Name,
	})
	if err != nil {
		return 0, err
	}
	for i := range actions {
		add(actions[i].CommandEventID)
	}
	for _, id := range commandIDs {
		if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, &store.CommandEvent{ID: id, Intent: repositoryMonitorCommandIntentReview}, repositoryMonitorPullRequestKind, number, headSHA, "", repositoryMonitorReviewActionKind, status, phase, task.Name, reason); err != nil {
			return 0, err
		}
	}
	return len(commandIDs), nil
}

func (r *RepositoryMonitorReconciler) listActiveRepositoryMonitorReviewActions(ctx context.Context, filter store.WorkActionFilter) ([]store.WorkAction, error) {
	var actions []store.WorkAction
	filter.Limit = repositoryMonitorDetachedReviewActionLookup
	for _, status := range store.RepositoryMonitorWorkActionActiveStatuses() {
		filter.Status = status
		filter.Cursor = ""
		for range repositoryMonitorDetachedReviewActionPages {
			page, next, err := r.Store.ListWorkActions(ctx, filter)
			if err != nil {
				return nil, err
			}
			actions = append(actions, page...)
			if next == "" || next == filter.Cursor {
				break
			}
			filter.Cursor = next
		}
	}
	return actions, nil
}

func (r *RepositoryMonitorReconciler) ingestDetachedRepositoryMonitorReviewTasks(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, error) {
	actions, err := r.listActiveRepositoryMonitorReviewActions(ctx, store.WorkActionFilter{
		Namespace:     monitor.Namespace,
		MonitorName:   monitor.Name,
		TargetKind:    repositoryMonitorPullRequestKind,
		DesiredAction: repositoryMonitorReviewDesiredAction,
	})
	if err != nil {
		return false, err
	}
	ingested := false
	visited := map[string]struct{}{}
	for i := range actions {
		taskName := strings.TrimSpace(actions[i].TaskName)
		if taskName == "" {
			continue
		}
		if _, ok := visited[taskName]; ok {
			continue
		}
		visited[taskName] = struct{}{}
		item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, fmt.Sprintf("%d", actions[i].TargetNumber))
		if err != nil {
			if errorsIsStoreNotFound(err) {
				continue
			}
			return ingested, err
		}
		if repositoryMonitorItemTracksReviewTask(item, taskName) {
			continue
		}
		var task corev1alpha1.Task
		if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: taskName}, &task); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return ingested, err
			}
			missing := &corev1alpha1.Task{}
			missing.Name = taskName
			if _, err := r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, missing, actions[i].TargetNumber, actions[i].TargetSHA, repositoryMonitorWorkActionStatusFailed, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewTaskMissingReason); err != nil {
				return ingested, err
			}
			ingested = true
			continue
		}
		if !task.Status.Phase.IsTerminal() {
			continue
		}
		handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, &task)
		if err != nil {
			return ingested, err
		}
		ingested = ingested || handled
	}
	return ingested, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorInFlightReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, pr repositoryMonitorPullRequest) (string, error) {
	if item == nil || item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand || item.LastVerdict != repositoryMonitorRunPhaseQueued || strings.TrimSpace(item.LastReviewID) == "" || strings.TrimSpace(pr.HeadSHA) == "" {
		return "", nil
	}
	var task corev1alpha1.Task
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}, &task); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if task.Status.Phase.IsTerminal() {
		return "", nil
	}
	if !metav1.IsControlledBy(&task, monitor) || task.Annotations[labels.AnnotationMonitorItemNumber] != strconv.FormatInt(pr.Number, 10) {
		return "", nil
	}
	if expectedRepositoryMonitorReviewHeadSHA(item, &task) != pr.HeadSHA {
		return "", nil
	}
	if halted, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview); err != nil || halted {
		return "", err
	}
	return task.Name, nil
}

func (r *RepositoryMonitorReconciler) attachRepositoryMonitorReviewCommand(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, pr repositoryMonitorPullRequest, taskName string) error {
	if err := r.recordRepositoryMonitorAttachedReviewAction(ctx, monitor, run, command, pr, taskName); err != nil {
		return err
	}
	return r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewTaskAttachedEvent, fmt.Sprintf("Pull request #%d review command attached to the running review task", pr.Number), map[string]any{eventTaskNameField: taskName, commandEventIDField: command.ID})
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorAttachedReviewAction(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, pr repositoryMonitorPullRequest, taskName string) error {
	id := store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorReviewDesiredAction)
	if _, err := r.Store.GetWorkAction(ctx, monitor.Namespace, id); err == nil {
		return r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, "", repositoryMonitorReviewActionKind, repositoryMonitorWorkActionStatusRunning, "review_attached", taskName, "")
	} else if !errorsIsStoreNotFound(err) {
		return err
	}
	err := r.Store.CreateWorkAction(ctx, &store.WorkAction{
		ID:                id,
		MonitorNamespace:  monitor.Namespace,
		MonitorName:       monitor.Name,
		RunID:             runID(run),
		CommandEventID:    command.ID,
		MonitorGeneration: monitor.Generation,
		TargetKind:        repositoryMonitorPullRequestKind,
		TargetNumber:      pr.Number,
		TargetSHA:         pr.HeadSHA,
		Intent:            command.Intent,
		DesiredAction:     repositoryMonitorReviewDesiredAction,
		IdempotencyKey:    command.IdempotencyKey,
		Status:            repositoryMonitorWorkActionStatusRunning,
		Phase:             "review_attached",
		TaskName:          taskName,
		CreatedAt:         time.Now(),
	})
	if err != nil && !store.IsDuplicateCreate(err) {
		return err
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRereviewFailureNote(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, item *store.MonitorItem, now time.Time) (string, error) {
	if item == nil || item.LastVerdict == repositoryMonitorRunPhaseQueued {
		return "", nil
	}
	if current, err := r.repositoryMonitorStandingReviewCurrent(ctx, monitor, item, pr.HeadSHA, now); err != nil || !current {
		return "", err
	}
	state, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, pr.Number, pr.HeadSHA)
	if err != nil || state.Failures == 0 {
		return "", err
	}
	reason, err := r.repositoryMonitorLatestFailedReviewReason(ctx, monitor, pr)
	if err != nil {
		return "", err
	}
	if state.exhausted() {
		return fmt.Sprintf("Re-review failed %d times (%s); the earlier review stands.", state.Failures, reason), nil
	}
	if state.backingOff(now) {
		return fmt.Sprintf("Re-review failed (%s); retrying after %s; the earlier review stands.", reason, state.NextAttemptAt.UTC().Format("15:04 UTC")), nil
	}
	return fmt.Sprintf("Re-review failed (%s); retry is due; the earlier review stands.", reason), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorLatestFailedReviewReason(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (string, error) {
	actions, _, err := r.Store.ListWorkActions(ctx, store.WorkActionFilter{
		Namespace:     monitor.Namespace,
		MonitorName:   monitor.Name,
		TargetKind:    repositoryMonitorPullRequestKind,
		TargetNumber:  pr.Number,
		TargetSHA:     pr.HeadSHA,
		DesiredAction: repositoryMonitorReviewDesiredAction,
		Status:        repositoryMonitorWorkActionStatusFailed,
		Limit:         1,
	})
	if err != nil {
		return "", err
	}
	reason := repositoryMonitorReviewSkipReasonFailed
	if len(actions) > 0 && strings.TrimSpace(actions[0].Error) != "" {
		reason = strings.TrimSpace(actions[0].Error)
	}
	return boundedString(reason, repositoryMonitorRereviewFailureReasonMaxLength), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorStandingReviewCurrent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, headSHA string, now time.Time) (bool, error) {
	standing, err := r.repositoryMonitorCurrentStandingReview(ctx, monitor, item, headSHA, now)
	return standing != nil, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorUnreviewedHeadFailureReadiness(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, item *store.MonitorItem) (string, string, bool, error) {
	now := time.Now()
	if current, err := r.repositoryMonitorStandingReviewCurrent(ctx, monitor, item, pr.HeadSHA, now); err != nil || current {
		return "", "", false, err
	}
	failureState, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, pr.Number, pr.HeadSHA)
	if err != nil {
		return "", "", false, err
	}
	status, description, ok := repositoryMonitorReviewFailureReadiness(failureState, now)
	return status, description, ok, nil
}

func repositoryMonitorReadinessDescriptionWithNote(status, description, note string) string {
	if note != "" {
		combined := repositoryMonitorNormalizeReadinessDescription(description + " " + note)
		if utf8.RuneCountInString(combined) <= repositoryMonitorReadinessDescriptionLimit {
			return combined
		}
		if status == repositoryMonitorStatusSuccess && repositoryMonitorNormalizeReadinessDescription(note) != "" {
			description = note
		}
	}
	return repositoryMonitorReadinessDescription(description)
}

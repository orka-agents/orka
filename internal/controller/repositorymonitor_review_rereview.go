package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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
	repositoryMonitorReviewIngestedEvent            = "review_result_ingested"
	repositoryMonitorReviewSupersededEvent          = "review_result_superseded"
	repositoryMonitorReviewFailureReasonEvent       = "review_result_rejected"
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

func (r *RepositoryMonitorReconciler) repositoryMonitorStandingRecordByID(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, id string) (*store.ReviewRecord, error) {
	if id == "" {
		return nil, nil
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, id)
	if errorsIsStoreNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record.MonitorName != monitor.Name || record.Kind != repositoryMonitorPullRequestKind || record.Number != item.Number || record.HeadSHA != item.LastReviewedHeadSHA {
		return nil, nil
	}
	if discarded, err := r.repositoryMonitorReviewAttemptEvent(ctx, record, repositoryMonitorReviewSupersededEvent); err != nil || discarded != nil {
		return nil, err
	}
	if eligible, err := r.repositoryMonitorReviewRecordFreshnessEligible(ctx, monitor, record); err != nil || !eligible {
		return nil, err
	}
	return record, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorStandingReviewRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (*store.ReviewRecord, error) {
	if item == nil || item.LastReviewedHeadSHA == "" {
		return nil, nil
	}
	if monitor.Spec.Review.Publish.Enabled {
		if record, err := r.repositoryMonitorPublishedStandingReview(ctx, monitor, item); err != nil || record != nil {
			return record, err
		}
	}
	if item.LastVerdict != repositoryMonitorRunPhaseQueued {
		if record, err := r.repositoryMonitorStandingRecordByID(ctx, monitor, item, item.LastReviewID); err != nil || record != nil {
			return record, err
		}
	}
	if record, err := r.repositoryMonitorPublishedStandingReview(ctx, monitor, item); err != nil || record != nil {
		return record, err
	}
	filter := store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind,
		ItemNumber: item.Number, EventType: repositoryMonitorReviewIngestedEvent, Limit: repositoryMonitorStandingReviewLookup,
	}
	for {
		events, next, err := r.Store.ListMonitorEvents(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, event := range events {
			if event.ItemSHA != item.LastReviewedHeadSHA {
				continue
			}
			var metadata map[string]any
			if err := json.Unmarshal([]byte(event.MetadataJSON), &metadata); err != nil {
				return nil, err
			}
			id, _ := metadata[eventReviewIDField].(string)
			if record, err := r.repositoryMonitorStandingRecordByID(ctx, monitor, item, id); err != nil || record != nil {
				return record, err
			}
		}
		if next == "" || next == filter.Cursor {
			return nil, nil
		}
		filter.Cursor = next
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorPublishedStandingReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (*store.ReviewRecord, error) {
	published, err := r.repositoryMonitorSucceededReviewPublishRecord(ctx, monitor, item, item.LastReviewedHeadSHA)
	if err != nil || published == nil {
		return nil, err
	}
	shownID, _, err := r.repositoryMonitorShownReviewRecordID(ctx, monitor, item, published)
	if err != nil {
		return nil, err
	}
	return r.repositoryMonitorStandingRecordByID(ctx, monitor, item, shownID)
}

func repositoryMonitorReviewAttemptEventID(recordID, eventType string) string {
	return "mevt-" + strings.TrimPrefix(repositoryMonitorBodyDigest(eventType+":"+recordID), "sha256:")
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewAttemptEvent(ctx context.Context, record *store.ReviewRecord, eventType string) (*store.MonitorEvent, error) {
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: record.MonitorNamespace, ID: repositoryMonitorReviewAttemptEventID(record.ID, eventType), Limit: 1,
	})
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorReviewAttemptEvent(ctx context.Context, record *store.ReviewRecord, eventType, summary string, metadata map[string]any) error {
	details, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	err = r.Store.CreateMonitorEvent(ctx, &store.MonitorEvent{
		ID: repositoryMonitorReviewAttemptEventID(record.ID, eventType), MonitorNamespace: record.MonitorNamespace,
		MonitorName: record.MonitorName, ItemKind: record.Kind, ItemNumber: record.Number, ItemSHA: record.HeadSHA,
		EventType: eventType, Actor: controllerNameValue, Summary: summary, MetadataJSON: string(details),
	})
	if store.IsDuplicateCreate(err) {
		return nil
	}
	return err
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorReviewHistory(ctx context.Context, filter store.ReviewRecordFilter) ([]store.ReviewRecord, string, error) {
	limit := filter.Limit
	accepted := make([]store.ReviewRecord, 0, limit)
	for {
		filter.Limit = limit - len(accepted)
		records, next, err := r.Store.ListReviewRecords(ctx, filter)
		if err != nil {
			return nil, "", err
		}
		for i := range records {
			discarded, err := r.repositoryMonitorReviewAttemptEvent(ctx, &records[i], repositoryMonitorReviewSupersededEvent)
			if err != nil {
				return nil, "", err
			}
			if discarded == nil {
				accepted = append(accepted, records[i])
			}
		}
		if len(accepted) >= limit || next == "" || next == filter.Cursor {
			return accepted, next, nil
		}
		filter.Cursor = next
	}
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
	fresh, err := r.repositoryMonitorStandingRecordFresh(ctx, monitor, standing)
	if err != nil || !fresh {
		return nil, err
	}
	return standing, nil
}

func (r *RepositoryMonitorReconciler) keepRepositoryMonitorStandingReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord) (bool, error) {
	if record == nil || (record.Verdict != repositoryMonitorReviewVerdictFailed && record.Verdict != repositoryMonitorVerdictSkipped) {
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
	fresh, err := r.repositoryMonitorStandingRecordFresh(ctx, monitor, record)
	if err != nil {
		return false, err
	}
	if !fresh {
		if !repositoryMonitorValidationRetryableAfterRepair(record.ValidationStatus) || !repositoryMonitorReviewVerdictMarksHeadFresh(record.Verdict) || strings.TrimSpace(record.ValidationImage) == "" {
			return true, nil
		}
		job, err := r.repositoryMonitorRepairJobForValidation(ctx, monitor, record.Number, record.HeadSHA)
		if err != nil {
			return false, err
		}
		if job == nil || (!record.CreatedAt.IsZero() && record.CreatedAt.Before(*job.CompletedAt)) {
			return true, nil
		}
	}
	if !repositoryMonitorItemHasStandingReview(item, record.HeadSHA) {
		return false, nil
	}
	standing, err := r.repositoryMonitorStandingReviewRecord(ctx, monitor, item)
	if err != nil || standing == nil || standing.ID == record.ID {
		return false, err
	}
	if fresh, err := r.repositoryMonitorStandingRecordFresh(ctx, monitor, standing); err != nil || !fresh {
		return false, err
	}
	return !repositoryMonitorReviewRecordExpired(monitor, standing, time.Now()) ||
		(!record.CreatedAt.IsZero() && standing.CreatedAt.After(record.CreatedAt)), nil
}

func (r *RepositoryMonitorReconciler) settleSupersededRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, record *store.ReviewRecord) (bool, error) {
	if err := r.recordRepositoryMonitorReviewAttemptEvent(ctx, record, repositoryMonitorReviewSupersededEvent, fmt.Sprintf("Pull request #%d review result superseded", item.Number), map[string]any{
		eventReviewIDField: record.ID,
		eventTaskNameField: task.Name,
		eventVerdictField:  record.Verdict,
		eventReasonField:   repositoryMonitorReviewSupersededReason,
	}); err != nil {
		return false, err
	}
	settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
	if err != nil || !settled {
		return false, err
	}
	_, err = r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, task, item.Number, record.HeadSHA, repositoryMonitorWorkActionStatusBlocked, record.Verdict, repositoryMonitorReviewSupersededReason)
	return err == nil, err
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
	detached := item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand && repositoryMonitorItemTracksReviewTask(item, task.Name)
	if detached {
		if err := r.discardRepositoryMonitorTrackedReview(ctx, monitor, item); err != nil {
			return false, err
		}
		if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
			return false, err
		}
	}
	settled, err := r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, task, item.Number, expectedRepositoryMonitorReviewHeadSHA(item, task), repositoryMonitorWorkActionStatusCancelled, repositoryMonitorWorkActionStatusCancelled, repositoryMonitorIssueSkipStoppedByCommand)
	return detached || settled > 0, err
}

func (r *RepositoryMonitorReconciler) discardRepositoryMonitorTrackedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) error {
	if !repositoryMonitorItemTracksReviewTask(item, item.LastReviewID) {
		return nil
	}
	task := &corev1alpha1.Task{}
	task.Namespace, task.Name = monitor.Namespace, item.LastReviewID
	record := &store.ReviewRecord{
		ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: item.Number, HeadSHA: item.HeadSHA,
	}
	if err := r.recordRepositoryMonitorReviewAttemptEvent(ctx, record, repositoryMonitorReviewSupersededEvent, repositoryMonitorIssueSkipStoppedByCommand, map[string]any{eventTaskNameField: task.Name, eventReasonField: repositoryMonitorIssueSkipStoppedByCommand}); err != nil {
		return err
	}
	return r.restoreRepositoryMonitorStandingVerdict(ctx, monitor, item)
}

func (r *RepositoryMonitorReconciler) restoreRepositoryMonitorStandingVerdict(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) error {
	standing, err := r.repositoryMonitorCurrentStandingReview(ctx, monitor, item, item.HeadSHA, time.Now())
	if err != nil {
		return err
	}
	if standing != nil {
		item.LastReviewID, item.LastVerdict = standing.ID, standing.Verdict
	} else {
		item.LastReviewID, item.LastVerdict, item.LastReviewedHeadSHA, item.AutomergeState = "", "", "", ""
	}
	return nil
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
		seen := map[string]struct{}{}
		for {
			page, next, err := r.Store.ListWorkActions(ctx, filter)
			if err != nil {
				return nil, err
			}
			actions = append(actions, page...)
			if _, repeated := seen[next]; next == "" || repeated {
				break
			}
			seen[next] = struct{}{}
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
		if err != nil && !errorsIsStoreNotFound(err) {
			return ingested, err
		}
		var task corev1alpha1.Task
		if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: taskName}, &task); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return ingested, err
			}
			if err := r.settleMissingRepositoryMonitorReviewTask(ctx, monitor, item, taskName, actions[i].TargetNumber, actions[i].TargetSHA); err != nil {
				return ingested, err
			}
			ingested = true
			continue
		}
		if item == nil || repositoryMonitorItemTracksReviewTask(item, taskName) || !task.Status.Phase.IsTerminal() {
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

func (r *RepositoryMonitorReconciler) settleMissingRepositoryMonitorReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, taskName string, number int64, headSHA string) error {
	missing := &corev1alpha1.Task{}
	missing.Name = taskName
	if _, err := r.settleRepositoryMonitorReviewTaskWorkActions(ctx, monitor, missing, number, headSHA, repositoryMonitorWorkActionStatusFailed, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewTaskMissingReason); err != nil {
		return err
	}
	if !repositoryMonitorItemTracksReviewTask(item, taskName) {
		return nil
	}
	if err := r.restoreRepositoryMonitorStandingVerdict(ctx, monitor, item); err != nil {
		return err
	}
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorInFlightReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, pr repositoryMonitorPullRequest) (string, error) {
	if item == nil || item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand || strings.TrimSpace(pr.HeadSHA) == "" {
		return "", nil
	}
	reader := uncachedReader(r.APIReader, r.Client)
	if repositoryMonitorItemTracksReviewTask(item, item.LastReviewID) {
		var task corev1alpha1.Task
		err := reader.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}, &task)
		if client.IgnoreNotFound(err) != nil {
			return "", err
		}
		if err == nil {
			if active, err := r.repositoryMonitorReviewTaskActiveForHead(ctx, monitor, pr, &task); err != nil || active {
				return task.Name, err
			}
		}
	}
	var tasks corev1alpha1.TaskList
	if err := reader.List(ctx, &tasks, client.InNamespace(monitor.Namespace), client.MatchingLabels{
		labels.LabelRepositoryMonitor: labels.SelectorValue(monitor.Name),
		labels.LabelGitHubTarget:      labels.SelectorValue(repositoryMonitorPullRequestKind),
		labels.LabelGitHubNumber:      labels.SelectorValue(strconv.FormatInt(pr.Number, 10)),
		labels.LabelCreatedBy:         repositoryMonitorTaskCreatedBy,
	}); err != nil {
		return "", err
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if active, err := r.repositoryMonitorReviewTaskActiveForHead(ctx, monitor, pr, task); err != nil || active {
			return task.Name, err
		}
	}
	return "", nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewTaskActiveForHead(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, task *corev1alpha1.Task) (bool, error) {
	if task.Labels[labels.LabelPurpose] != "" || task.Annotations[labels.AnnotationAgentReadOnly] != booleanTrueValue ||
		task.Status.Phase.IsTerminal() || !task.DeletionTimestamp.IsZero() || strings.TrimSpace(task.Annotations[labels.AnnotationMonitorHeadSHA]) != pr.HeadSHA ||
		!repositoryMonitorReviewTaskMatchesValidation(monitor, task) ||
		validateRepositoryMonitorReviewTaskItemBinding(task, monitor, repositoryMonitorPullRequestKind, pr.Number) != nil {
		return false, nil
	}
	if discarded, err := r.repositoryMonitorReviewAttemptEvent(ctx, &store.ReviewRecord{ID: repositoryMonitorReviewRecordID(task), MonitorNamespace: monitor.Namespace}, repositoryMonitorReviewSupersededEvent); err != nil || discarded != nil {
		return false, err
	}
	halted, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview)
	return !halted, err
}

func repositoryMonitorReviewTaskMatchesValidation(monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task) bool {
	image := strings.TrimSpace(monitor.Spec.Validation.Image)
	if strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationImage]) != image {
		return false
	}
	if image == "" {
		return true
	}
	frozen := tools.DefaultRepositoryValidationSettings()
	if encoded, ok := task.Annotations[labels.AnnotationRepositoryValidationSettings]; ok {
		var err error
		frozen, err = tools.DecodeRepositoryValidationSettings(encoded)
		if err != nil {
			return false
		}
	}
	return apiequality.Semantic.DeepEqual(frozen, tools.EffectiveRepositoryValidationSettings(monitor.Spec.Validation))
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
	reason := boundedString(firstNonEmptyString(state.LastFailureReason, repositoryMonitorReviewSkipReasonFailed), repositoryMonitorRereviewFailureReasonMaxLength)
	if state.exhausted() {
		return fmt.Sprintf("Re-review failed %d times (%s); the earlier review stands.", state.Failures, reason), nil
	}
	if state.backingOff(now) {
		return fmt.Sprintf("Re-review failed (%s); retrying after %s; the earlier review stands.", reason, state.NextAttemptAt.UTC().Format("15:04 UTC")), nil
	}
	return fmt.Sprintf("Re-review failed (%s); retry is due; the earlier review stands.", reason), nil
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

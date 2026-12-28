package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

const (
	repositoryMonitorReviewCreatedEvent  = "review_task_created"
	repositoryMonitorReviewSelectedEvent = "item_selected"
)

var errRepositoryMonitorReviewPolicyChanged = errors.New("review no longer matches the monitor authorization")

type repositoryMonitorReviewLaunch struct {
	task                *corev1alpha1.Task
	createdAt           time.Time
	recoverFull         bool
	retryWithoutReceipt bool
}

func (l *repositoryMonitorReviewLaunch) record(task *corev1alpha1.Task, created bool) {
	if l == nil {
		return
	}
	l.task = task
	if !task.CreationTimestamp.IsZero() {
		l.createdAt = task.CreationTimestamp.UTC()
	} else if created {
		l.createdAt = time.Now().UTC()
	}
}

func (r *RepositoryMonitorReconciler) dispatchRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository, token string, pr repositoryMonitorPullRequest, existing *store.MonitorItem, labelRequest string, watermark int64, allowCarry bool) (string, bool, *store.ReviewRecord, error) {
	var launch repositoryMonitorReviewLaunch
	var selected *store.MonitorRun
	for {
		candidate, retry, err := r.selectRepositoryMonitorReviewRun(ctx, monitor, run, owner+"/"+repository, pr, existing)
		if err != nil {
			return "", false, nil, err
		}
		selected = candidate
		if !retry {
			break
		}
		name, recorded, err := r.recordedRepositoryMonitorReview(ctx, monitor, selected, owner, repository, pr)
		if errors.Is(err, errRepositoryMonitorReviewPolicyChanged) {
			if err := r.retireRepositoryMonitorReplacement(ctx, monitor, recorded, pr.HeadSHA); err != nil {
				return "", false, nil, err
			}
			continue
		}
		if err != nil || name != "" {
			return name, false, nil, err
		}
		launch.retryWithoutReceipt = true
		if allowCarry {
			key := types.NamespacedName{Namespace: monitor.Namespace, Name: repositoryMonitorReviewTaskName(monitor, selected, pr)}
			var task corev1alpha1.Task
			if err := uncachedReader(r.APIReader, r.Client).Get(ctx, key, &task); err == nil {
				mode := task.Annotations[repositoryMonitorAnnotationReviewMode]
				launch.recoverFull = mode == ""
				allowCarry = mode == repositoryMonitorReviewModeCarriedForward && strings.TrimSpace(monitor.Spec.Validation.Image) != ""
			} else if !apierrors.IsNotFound(err) {
				return "", false, nil, err
			}
		}
		break
	}
	name, created, carried, err := r.createRepositoryMonitorReviewTaskOrCarry(ctx, monitor, selected, owner, repository, token, pr, "", labelRequest, watermark, &launch, allowCarry)
	if err != nil || carried != nil {
		return name, created, carried, err
	}
	return name, created, nil, r.recordRepositoryMonitorReviewLaunch(ctx, monitor, selected, pr, name, created, launch.task)
}

func (r *RepositoryMonitorReconciler) selectRepositoryMonitorReviewRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, repo string, pr repositoryMonitorPullRequest, existing *store.MonitorItem) (*store.MonitorRun, bool, error) {
	previous := ""
	if existing != nil {
		previous = existing.LastReviewID
		if strings.HasPrefix(previous, "monrev-") {
			previous = repositoryMonitorReviewRecordIDForTask(monitor.Namespace, previous)
		}
	}
	comparison := repositoryMonitorReviewComparison(pr)
	for {
		id := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewSelectedEvent, "review", string(monitor.UID), repo, previous)
		event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
			ID:               id,
			MonitorNamespace: monitor.Namespace,
			MonitorName:      monitor.Name,
			RunID:            run.ID,
			ItemKind:         repositoryMonitorPullRequestKind,
			ItemNumber:       pr.Number,
			ItemSHA:          pr.HeadSHA,
			EventType:        repositoryMonitorReviewSelectedEvent,
			Actor:            controllerNameValue,
			Summary:          fmt.Sprintf("Pull request #%d selected for review", pr.Number),
			Metadata: map[string]any{
				eventTaskNameField: repositoryMonitorReviewTaskName(monitor, run, pr),
				"targetNumber":     run.TargetNumber,
				"targetSHA":        run.TargetSHA,
				"comparison":       comparison,
			},
		})
		if err != nil {
			return nil, false, err
		}
		if err := r.Store.CreateMonitorEvent(ctx, event); !store.IsDuplicateCreate(err) {
			return run, false, err
		}
		original, saved, err := r.repositoryMonitorReviewSelection(ctx, monitor, pr, id)
		if err != nil {
			return nil, false, err
		}
		if saved == comparison {
			var task corev1alpha1.Task
			key := types.NamespacedName{Namespace: monitor.Namespace, Name: repositoryMonitorReviewTaskName(monitor, original, pr)}
			err = uncachedReader(r.APIReader, r.Client).Get(ctx, key, &task)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, false, err
			}
			if err != nil || !repositoryMonitorReviewRetired(task.Annotations) {
				return original, true, nil
			}
		}
		if original.ID == run.ID {
			return nil, false, fmt.Errorf("pull request #%d changed during review run %s", pr.Number, run.ID)
		}
		previous = id
	}
}

func repositoryMonitorReviewComparison(pr repositoryMonitorPullRequest) string {
	fields, _ := json.Marshal([]string{pr.BaseBranch, pr.BaseSHA, strings.ToLower(pr.HeadRepo), pr.HeadBranch, pr.HeadSHA, strings.ToLower(pr.Author)})
	return repositoryMonitorBodyDigest(string(fields))
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewSelection(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, id string) (*store.MonitorRun, string, error) {
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: id,
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, EventType: repositoryMonitorReviewSelectedEvent, Limit: 1,
	})
	if err != nil {
		return nil, "", err
	}
	if len(events) != 1 || events[0].ID != id {
		return nil, "", fmt.Errorf("missing or invalid review selection %s", id)
	}
	return decodeRepositoryMonitorReviewSelection(monitor, pr, &events[0])
}

func decodeRepositoryMonitorReviewSelection(monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, event *store.MonitorEvent) (*store.MonitorRun, string, error) {
	id := event.ID
	if id == "" || event.MonitorNamespace != monitor.Namespace || event.MonitorName != monitor.Name ||
		event.ItemKind != repositoryMonitorPullRequestKind || event.ItemNumber != pr.Number || event.ItemSHA != pr.HeadSHA ||
		event.EventType != repositoryMonitorReviewSelectedEvent || event.Actor != controllerNameValue || strings.TrimSpace(event.RunID) == "" {
		return nil, "", fmt.Errorf("missing or invalid review selection %s", id)
	}
	var selected struct {
		Comparison   string `json:"comparison"`
		TaskName     string `json:"taskName"`
		TargetNumber int64  `json:"targetNumber"`
		TargetSHA    string `json:"targetSHA"`
	}
	if err := json.Unmarshal([]byte(event.MetadataJSON), &selected); err != nil {
		return nil, "", fmt.Errorf("decode review selection %s: %w", id, err)
	}
	original := &store.MonitorRun{ID: event.RunID, TargetNumber: selected.TargetNumber, TargetSHA: selected.TargetSHA}
	if selected.TaskName != repositoryMonitorReviewTaskName(monitor, original, pr) ||
		(original.TargetNumber != 0 && original.TargetNumber != pr.Number) ||
		(original.TargetSHA != "" && original.TargetSHA != pr.HeadSHA) {
		return nil, "", fmt.Errorf("review selection %s does not match the pull request", id)
	}
	return original, selected.Comparison, nil
}

func (r *RepositoryMonitorReconciler) latestRepositoryMonitorReviewSelection(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, name string) (*store.MonitorRun, time.Time) {
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number,
		EventType: repositoryMonitorReviewSelectedEvent, Limit: 1,
	})
	if err != nil || len(events) != 1 {
		return nil, time.Time{}
	}
	run, comparison, err := decodeRepositoryMonitorReviewSelection(monitor, pr, &events[0])
	if err != nil || comparison != repositoryMonitorReviewComparison(pr) || repositoryMonitorReviewTaskName(monitor, run, pr) != name {
		return nil, time.Time{}
	}
	return run, events[0].CreatedAt
}

func (r *RepositoryMonitorReconciler) saveRepositoryMonitorCIBlockedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem) error {
	if item.LastVerdict == repositoryMonitorRunPhaseQueued && item.LastReviewID != "" {
		keep := r.repositoryMonitorQueuedReviewMatches(ctx, monitor, owner, repo, pr, item.LastReviewID)
		current, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, item.ItemKey)
		if err != nil || current == nil {
			return err
		}
		if current.LastReviewID != item.LastReviewID || current.LastVerdict != item.LastVerdict ||
			current.State != repositoryMonitorItemStateOpen || current.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
			return nil
		}
		if keep && repositoryMonitorPendingReviewCandidate(current, pr) && current.BaseSHA == pr.BaseSHA &&
			current.HeadBranch == pr.HeadBranch && current.BaseBranch == pr.BaseBranch && strings.EqualFold(current.Author, pr.Author) {
			current.CIState = item.CIState
			return r.Store.UpsertMonitorItem(ctx, current)
		}
	}
	item.LastVerdict = repositoryMonitorVerdictSkipped
	item.SkipReason = item.CIState
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorQueuedReviewMatches(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, name string) bool {
	run, _ := r.latestRepositoryMonitorReviewSelection(ctx, monitor, pr, name)
	if run == nil {
		return false
	}
	_, task, err := r.recordedRepositoryMonitorReview(ctx, monitor, run, owner, repo, pr)
	return err == nil && task != nil && task.DeletionTimestamp.IsZero() &&
		(!task.Status.Phase.IsTerminal() || task.Status.Phase == corev1alpha1.TaskPhaseSucceeded)
}

func repositoryMonitorReviewTaskDigest(task *corev1alpha1.Task) (string, error) {
	if task == nil || task.UID == "" {
		return "", nil
	}
	taskLabels, annotations := repositoryMonitorReviewTaskMetadata(task)
	encoded, err := json.Marshal([]any{task.UID, task.Name, task.Namespace, task.OwnerReferences, taskLabels, annotations, task.Spec})
	if err != nil {
		return "", err
	}
	return repositoryMonitorBodyDigest(string(encoded)), nil
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorReviewLaunch(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, name string, created bool, task *corev1alpha1.Task) error {
	metadata := map[string]any{eventTaskNameField: name, acpSessionOutcomeCreated: created}
	if task != nil && task.Annotations[labels.AnnotationMonitorReviewLabelRequest] != "" {
		metadata["labelRequest"] = task.Annotations[labels.AnnotationMonitorReviewLabelRequest]
	}
	digest, err := repositoryMonitorReviewTaskDigest(task)
	if err != nil {
		return err
	}
	if digest != "" {
		metadata["taskDigest"] = digest
	}
	return r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewCreatedEvent, fmt.Sprintf("Pull request #%d review task queued", pr.Number), metadata)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorLaunchMatchesLabel(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, name, key string) (bool, error) {
	filter := store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, EventType: repositoryMonitorReviewCreatedEvent, Limit: 50}
	for {
		events, next, err := r.Store.ListMonitorEvents(ctx, filter)
		if err != nil {
			return false, err
		}
		for i := range events {
			event := &events[i]
			if event.ItemSHA != pr.HeadSHA || event.Actor != controllerNameValue || event.RunID == "" || event.ID != store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewCreatedEvent, event.RunID, name) {
				continue
			}
			var receipt struct {
				TaskName     string `json:"taskName"`
				LabelRequest string `json:"labelRequest"`
			}
			if err := json.Unmarshal([]byte(event.MetadataJSON), &receipt); err != nil {
				return false, err
			}
			return receipt.TaskName == name && receipt.LabelRequest == key, nil
		}
		if next == "" {
			return false, nil
		}
		filter.Cursor = next
	}
}

func (r *RepositoryMonitorReconciler) recordedRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository string, pr repositoryMonitorPullRequest) (string, *corev1alpha1.Task, error) {
	name := repositoryMonitorReviewTaskName(monitor, run, pr)
	id := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorReviewCreatedEvent, run.ID, name)
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: id, RunID: run.ID,
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, EventType: repositoryMonitorReviewCreatedEvent, Limit: 1,
	})
	if err != nil || len(events) == 0 {
		return "", nil, err
	}
	var receipt struct {
		TaskName   string `json:"taskName"`
		TaskDigest string `json:"taskDigest"`
	}
	if len(events) != 1 || events[0].ID != id || events[0].ItemSHA != pr.HeadSHA || events[0].Actor != controllerNameValue ||
		json.Unmarshal([]byte(events[0].MetadataJSON), &receipt) != nil || receipt.TaskName != name {
		return "", nil, fmt.Errorf("invalid review creation event %s", id)
	}
	if receipt.TaskDigest == "" {
		return "", nil, nil
	}
	var task corev1alpha1.Task
	err = uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: name}, &task)
	if apierrors.IsNotFound(err) {
		return name, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if err := validateRepositoryMonitorReviewTaskRunBinding(&task, monitor, run, owner+"/"+repository, pr); err != nil {
		return "", nil, err
	}
	digest, err := repositoryMonitorReviewTaskDigest(&task)
	if err != nil {
		return "", nil, err
	}
	if digest != receipt.TaskDigest {
		return "", nil, fmt.Errorf("review task %s no longer matches its creation event", name)
	}
	authorized := repositoryMonitorReviewTaskAuthorization(monitor, owner, repository, pr)
	if !repositoryMonitorReviewAuthorizationMatches(&task, monitor, authorized) {
		return "", &task, fmt.Errorf("task %s: %w", name, errRepositoryMonitorReviewPolicyChanged)
	}
	if task.Annotations[labels.AnnotationRepositoryValidationImage] != "" {
		if err := tools.ValidateRepositoryValidationReviewBinding(ctx, r.Store, &task, monitor); err != nil {
			return "", nil, err
		}
	}
	return name, &task, nil
}

func repositoryMonitorReviewAuthorizationMatches(task *corev1alpha1.Task, monitor *corev1alpha1.RepositoryMonitor, authorized corev1alpha1.TaskSpec) bool {
	actual := repositoryMonitorComparableReviewTaskSpec(task.Spec)
	expected := repositoryMonitorComparableReviewTaskSpec(authorized)
	image := strings.TrimSpace(monitor.Spec.Validation.Image)
	if !reflect.DeepEqual(actual.AgentRef, expected.AgentRef) || !reflect.DeepEqual(actual.Workspace, expected.Workspace) ||
		actual.AgentRuntime == nil || !slices.Equal(actual.AgentRuntime.AllowedTools, repositoryMonitorReviewAllowedTools(monitor)) ||
		task.Annotations[labels.AnnotationRepositoryValidationImage] != image || task.Annotations[labels.AnnotationAgentReadOnly] != booleanTrueValue {
		return false
	}
	if image == "" {
		return task.Annotations[labels.AnnotationRepositoryValidationSettings] == ""
	}
	settings, err := tools.EncodeRepositoryValidationSettings(monitor.Spec.Validation)
	return err == nil && task.Annotations[labels.AnnotationRepositoryValidationSettings] == settings
}

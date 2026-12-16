package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

const (
	repositoryMonitorIssueKind = "issue"

	repositoryMonitorIssuePhaseDiscovered = "discovered"
	repositoryMonitorIssuePhaseBlocked    = "blocked"

	repositoryMonitorSkipReasonBlockedLabel = "blocked_label"
	repositoryMonitorSkipReasonExcluded     = "excluded_label"
	repositoryMonitorSkipReasonMissingLabel = "missing_required_label"
	repositoryMonitorSkipReasonPullRequest  = "pull_request_issue"
)

type repositoryMonitorIssue struct {
	Number    int64
	Title     string
	Body      string
	Author    string
	State     string
	HTMLURL   string
	Labels    []string
	UpdatedAt time.Time
	IsPR      bool
}

func (r *RepositoryMonitorReconciler) processRepositoryMonitorInventoryRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository string) (int, int, int, error) {
	if err := validateRepositoryMonitorRunTargetKind(run); err != nil {
		return 0, 0, 0, err
	}
	if run != nil && strings.TrimSpace(run.CommandEventID) != "" {
		command, err := r.Store.GetCommandEvent(ctx, monitor.Namespace, run.CommandEventID)
		if err != nil {
			return 0, 0, 0, err
		}
		if reason := repositoryMonitorRetiredCommandReason(command.Intent); reason != "" {
			return 0, 0, 0, r.retireRepositoryMonitorCommand(ctx, monitor, command, run, reason)
		}
	}
	targetKind := strings.TrimSpace(run.TargetKind)
	if targetKind == repositoryMonitorIssueKind {
		return r.processIssueInventoryRun(ctx, monitor, run, owner, repository)
	}
	if targetKind == repositoryMonitorPullRequestKind {
		return r.processPullRequestInventoryRun(ctx, monitor, run, owner, repository)
	}
	if targetKind == "" && (run.TargetNumber != 0 || strings.TrimSpace(run.TargetSHA) != "") {
		if repositoryMonitorPullRequestsEnabled(monitor.Spec) {
			return r.processPullRequestInventoryRun(ctx, monitor, run, owner, repository)
		}
		return r.processIssueInventoryRun(ctx, monitor, run, owner, repository)
	}

	selected, created, skipped := 0, 0, 0
	if repositoryMonitorPullRequestsEnabled(monitor.Spec) {
		prSelected, prCreated, prSkipped, err := r.processPullRequestInventoryRun(ctx, monitor, run, owner, repository)
		if err != nil {
			return selected + prSelected, created + prCreated, skipped + prSkipped, err
		}
		selected += prSelected
		created += prCreated
		skipped += prSkipped
	}
	if monitor.Spec.Targets.Issues.Enabled {
		issueSelected, issueCreated, issueSkipped, err := r.processIssueInventoryRun(ctx, monitor, run, owner, repository)
		if err != nil {
			return selected + issueSelected, created + issueCreated, skipped + issueSkipped, err
		}
		selected += issueSelected
		created += issueCreated
		skipped += issueSkipped
	}
	if selected == 0 && created == 0 && skipped == 0 {
		return 0, 0, 0, r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", "inventory_skipped", "Repository monitor has no enabled inventory targets", nil)
	}
	return selected, created, skipped, nil
}

//nolint:gocyclo // Issue inventory keeps command-target terminalization and inventory policy explicit.
func (r *RepositoryMonitorReconciler) processIssueInventoryRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repository string) (int, int, int, error) {
	if !monitor.Spec.Targets.Issues.Enabled {
		return 0, 0, 0, r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, 0, "", "inventory_skipped", "Issue monitoring is disabled", nil)
	}
	command, err := r.issueInventoryCommand(ctx, monitor, run)
	if err != nil {
		return 0, 0, 0, err
	}
	if stopped, err := r.stopRepositoryMonitorIssueCommandTargetBeforeInventory(ctx, monitor, run, command); err != nil || stopped {
		return 0, 0, 0, err
	}
	resetAttempts := command != nil && command.Intent == repositoryMonitorCommandIntentResetAttempts
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return 0, 0, 0, err
	}
	issues, err := r.listRepositoryMonitorIssuesForRun(ctx, owner, repository, token, run)
	if err != nil {
		return 0, 0, 0, err
	}
	if len(issues) == 0 && run != nil && strings.TrimSpace(run.CommandEventID) != "" && strings.TrimSpace(run.TargetKind) == repositoryMonitorIssueKind {
		return 0, 0, 1, r.blockRepositoryMonitorIssueTargetCommand(ctx, monitor, run, "target_not_open")
	}
	seenIssueKeys := repositoryMonitorIssueKeys(issues)
	issues = filterRepositoryMonitorTargetIssues(issues, run)
	slices.SortFunc(issues, func(a, b repositoryMonitorIssue) int {
		if a.Number < b.Number {
			return -1
		}
		if a.Number > b.Number {
			return 1
		}
		return 0
	})

	maxPerRun := repositoryMonitorMaxIssuesPerRun(monitor.Spec)
	selected := 0
	createdTasks := 0
	skipped := 0
	now := time.Now()

	var existingByKey map[string]*store.MonitorItem
	if repositoryMonitorRunCoversFullInventory(run) || len(issues) > 1 {
		existingItems, listErr := r.listRepositoryMonitorOpenItemsByKind(ctx, monitor, repositoryMonitorIssueKind)
		if listErr != nil {
			return selected, createdTasks, skipped, listErr
		}
		existingByKey = indexMonitorItemsByKey(existingItems)
	}

	for _, issue := range issues {
		if issue.IsPR {
			skipped++
			if strings.TrimSpace(run.CommandEventID) != "" {
				if err := r.blockRepositoryMonitorIssueTargetCommand(ctx, monitor, run, repositoryMonitorSkipReasonPullRequest); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			continue
		}
		existing, err := r.lookupRepositoryMonitorItem(ctx, monitor, repositoryMonitorIssueKind, strconv.FormatInt(issue.Number, 10), existingByKey)
		if err != nil {
			return selected, createdTasks, skipped, err
		}
		var persistedExisting *store.MonitorItem
		if existing != nil {
			snapshot := *existing
			persistedExisting = &snapshot
		}
		repositoryMonitorNormalizeLegacyIssuePhase(existing)
		item := repositoryMonitorItemFromIssue(monitor, issue, existing)
		guardReason := repositoryMonitorIssueCommandSkipReason(monitor.Spec, issue)
		if resetAttempts {
			if guardReason != "" {
				if persistedExisting != nil && persistedExisting.LabelsJSON != item.LabelsJSON {
					persistedExisting.LabelsJSON = item.LabelsJSON
					if err := r.Store.UpsertMonitorItem(ctx, persistedExisting); err != nil {
						return selected, createdTasks, skipped, err
					}
				}
				skipped++
				if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorCommandIntentResetAttempts, repositoryMonitorWorkActionStatusBlocked, repositoryMonitorIssuePhaseBlocked, "", guardReason); err != nil {
					return selected, createdTasks, skipped, err
				}
				continue
			}
		}
		var resetTrackedPublisher bool
		if existing != nil && existing.SnapshotDigest != item.SnapshotDigest {
			resetTrackedPublisher, err = r.repositoryMonitorIssueHasResetTrackedPublisher(ctx, existing, "")
			if err != nil {
				return selected, createdTasks, skipped, err
			}
		}
		supersededPausedResult := existing != nil && existing.WorkflowPhase == repositoryMonitorIssuePhasePaused && existing.LastActionID != "" &&
			existing.SnapshotDigest != item.SnapshotDigest && guardReason == "" && !resetTrackedPublisher
		if supersededPausedResult {
			if err := r.settleRepositoryMonitorPausedIssue(ctx, monitor, existing, repositoryMonitorIssueSnapshotSuperseded); err != nil {
				return selected, createdTasks, skipped, err
			}
		}
		if run.CommandEventID == "" && item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
			if monitorItemNeedsUpsert(persistedExisting, item, now) {
				if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			skipped++
			continue
		}
		skipReason := ""
		if strings.TrimSpace(run.CommandEventID) != "" {
			skipReason = guardReason
		} else {
			skipReason = repositoryMonitorIssueSkipReason(monitor.Spec, issue, selected, maxPerRun)
			if skipReason == repositoryMonitorSkipReasonOverLimit && !supersededPausedResult &&
				repositoryMonitorIssueRetainWorkflowUnderRunLimit(item, existing) {
				meaningfullyChanged := monitorItemMeaningfullyChanged(persistedExisting, item)
				if monitorItemNeedsUpsert(persistedExisting, item, now) {
					if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
						return selected, createdTasks, skipped, err
					}
				}
				if meaningfullyChanged {
					if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, issue.Number, item.SnapshotDigest, "item_retained", fmt.Sprintf("Issue #%d retained past the run limit with its workflow intact", issue.Number), nil); err != nil {
						return selected, createdTasks, skipped, err
					}
				}
				continue
			}
		}
		if skipReason != "" {
			retainGuarded := repositoryMonitorIssueRetainGuardedWorkflow(monitor.Spec, issue.Labels, guardReason, existing)
			if guardReason != "" && !retainGuarded {
				if err := r.settleRepositoryMonitorPausedIssue(ctx, monitor, existing, skipReason); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			skipped++
			item.LastVerdict = repositoryMonitorVerdictSkipped
			item.SkipReason = skipReason
			if existing != nil && existing.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && repositoryMonitorIssueSkipReasonSticky(existing.SkipReason) {
				item.SkipReason = existing.SkipReason
			}
			item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
			if retainGuarded {
				item.SnapshotDigest = existing.SnapshotDigest
				item.Title = existing.Title
				item.Body = existing.Body
				item.GitHubUpdatedAt = existing.GitHubUpdatedAt
				retainRepositoryMonitorIssueAction(item, existing)
				if existing.WorkflowPhase == repositoryMonitorIssuePhaseBlocked {
					item.SkipReason = existing.SkipReason
				}
			}
			if strings.TrimSpace(run.CommandEventID) != "" {
				command, commandErr := r.Store.GetCommandEvent(ctx, monitor.Namespace, run.CommandEventID)
				if commandErr != nil {
					return selected, createdTasks, skipped, commandErr
				}
				if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorCommandActionKind(command.Intent), repositoryMonitorWorkActionStatusBlocked, repositoryMonitorIssuePhaseBlocked, "", skipReason); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			meaningfullyChanged := monitorItemMeaningfullyChanged(persistedExisting, item)
			if monitorItemNeedsUpsert(persistedExisting, item, now) {
				if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			if meaningfullyChanged {
				if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, issue.Number, item.SnapshotDigest, "item_skipped", fmt.Sprintf("Issue #%d skipped: %s", issue.Number, skipReason), map[string]any{eventReasonField: skipReason, objectLabelsField: issue.Labels}); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			continue
		}
		if resetAttempts {
			if !supersededPausedResult && existing != nil && repositoryMonitorIssuePhaseAwaitingTask(existing.WorkflowPhase) {
				if err := r.retainVerifiedIssueSnapshotForReset(ctx, item, existing); err != nil {
					return selected, createdTasks, skipped, err
				}
				retainRepositoryMonitorIssueAction(item, existing)
				item.SkipReason = existing.SkipReason
			}
		} else {
			if resetTrackedPublisher {
				retainRepositoryMonitorIssueAction(item, existing)
			}
			if !repositoryMonitorIssuePausedAfterReset(item) || (command != nil && command.Intent == repositoryMonitorCommandIntentImplement) {
				if err := r.resumeRepositoryMonitorPausedIssue(ctx, monitor, item); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			if _, err := r.clearIssueAttemptBudgetBlockAfterReset(ctx, monitor, item); err != nil {
				return selected, createdTasks, skipped, err
			}
		}
		if strings.TrimSpace(run.CommandEventID) != "" && item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked &&
			repositoryMonitorIssueInventoryBlockCanClear(item.SkipReason) {
			item.WorkflowPhase = repositoryMonitorIssuePhaseDiscovered
			item.SkipReason = ""
			item.LastVerdict = ""
		}
		created, err := r.processIssueCommand(ctx, monitor, run, command, item, owner, repository)
		if err != nil {
			return selected, createdTasks, skipped, err
		}
		createdTasks += created
		if resetAttempts {
			if item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked {
				skipped++
			} else {
				selected++
			}
			continue
		}
		if item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && !repositoryMonitorIssueInventoryBlockCanClear(item.SkipReason) {
			skipped++
			if monitorItemNeedsUpsert(persistedExisting, item, now) {
				if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
					return selected, createdTasks, skipped, err
				}
			}
			continue
		}
		selected++
		if !repositoryMonitorIssuePausedAfterReset(item) {
			item.LastVerdict = ""
			item.SkipReason = ""
		}
		if item.WorkflowPhase == "" || item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked {
			item.WorkflowPhase = repositoryMonitorIssuePhaseDiscovered
		}
		meaningfullyChanged := monitorItemMeaningfullyChanged(persistedExisting, item)
		if monitorItemNeedsUpsert(persistedExisting, item, now) {
			if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
				return selected, createdTasks, skipped, err
			}
		}
		if meaningfullyChanged {
			if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, issue.Number, item.SnapshotDigest, "item_selected", fmt.Sprintf("Issue #%d recorded in inventory", issue.Number), nil); err != nil {
				return selected, createdTasks, skipped, err
			}
		}
	}
	if repositoryMonitorRunCoversFullInventory(run) {
		if err := r.retireMissingRepositoryMonitorIssues(ctx, monitor, run, seenIssueKeys); err != nil {
			return selected, createdTasks, skipped, err
		}
	}
	return selected, createdTasks, skipped, nil
}

func (r *RepositoryMonitorReconciler) stopRepositoryMonitorIssueCommandTargetBeforeInventory(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent) (bool, error) {
	if command == nil || command.Intent != repositoryMonitorCommandIntentStop || run.TargetKind != repositoryMonitorIssueKind || run.TargetNumber == 0 {
		return false, nil
	}
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, fmt.Sprintf("%d", run.TargetNumber))
	if errorsIsStoreNotFound(err) {
		item = &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: fmt.Sprintf("%d", run.TargetNumber), Number: run.TargetNumber}
	} else if err != nil {
		return false, err
	}
	return true, r.stopRepositoryMonitorIssueTarget(ctx, monitor, run, command, item)
}

func (r *RepositoryMonitorReconciler) blockRepositoryMonitorIssueTargetCommand(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, reason string) error {
	command, err := r.Store.GetCommandEvent(ctx, monitor.Namespace, run.CommandEventID)
	if err != nil {
		return err
	}
	return r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, run.TargetNumber, "", command.IssueSnapshotDigest, repositoryMonitorCommandActionKind(command.Intent), repositoryMonitorWorkActionStatusBlocked, repositoryMonitorIssuePhaseBlocked, "", reason)
}

func repositoryMonitorIssueKeys(issues []repositoryMonitorIssue) map[string]struct{} {
	keys := make(map[string]struct{}, len(issues))
	for _, issue := range issues {
		if issue.IsPR {
			continue
		}
		keys[fmt.Sprintf("%d", issue.Number)] = struct{}{}
	}
	return keys
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorIssueItems(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) ([]store.MonitorItem, error) {
	var allItems []store.MonitorItem
	cursor := ""
	for {
		items, next, err := r.Store.ListMonitorItems(ctx, store.MonitorItemFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, Limit: 200, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		allItems = append(allItems, items...)
		if next == "" {
			return allItems, nil
		}
		cursor = next
	}
}

func (r *RepositoryMonitorReconciler) retireMissingRepositoryMonitorIssues(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, seenKeys map[string]struct{}) error {
	items, err := r.listRepositoryMonitorIssueItems(ctx, monitor)
	if err != nil {
		return err
	}
	for i := range items {
		item := items[i]
		if _, ok := seenKeys[item.ItemKey]; ok {
			continue
		}
		if item.State == repositoryMonitorItemStateOutOfScope && (item.SkipReason == repositoryMonitorSkipReasonMissing || repositoryMonitorIssueSkipReasonSticky(item.SkipReason)) {
			continue
		}
		if err := r.settleRepositoryMonitorPausedIssue(ctx, monitor, &item, repositoryMonitorSkipReasonMissing); err != nil {
			return err
		}
		keepsSkipReason := item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && repositoryMonitorIssueSkipReasonSticky(item.SkipReason)
		item.State = repositoryMonitorItemStateOutOfScope
		item.LastVerdict = repositoryMonitorVerdictSkipped
		item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
		if !keepsSkipReason && item.SkipReason != repositoryMonitorIssueSkipStoppedByCommand {
			item.SkipReason = repositoryMonitorSkipReasonMissing
		}
		if err := r.Store.UpsertMonitorItem(ctx, &item); err != nil {
			return err
		}
		if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, "item_retired", fmt.Sprintf("Issue #%d is no longer in the open issue inventory", item.Number), map[string]any{eventReasonField: repositoryMonitorSkipReasonMissing, stateField: item.State}); err != nil {
			return err
		}
	}
	return nil
}

func repositoryMonitorIssueWorkflowRetainedUnderRunLimit(existing *store.MonitorItem) bool {
	if existing == nil {
		return false
	}
	switch strings.TrimSpace(existing.WorkflowPhase) {
	case "", repositoryMonitorIssuePhaseDiscovered, repositoryMonitorIssuePhaseBlocked:
		return false
	default:
		return true
	}
}

func repositoryMonitorIssueRetainWorkflowUnderRunLimit(item, existing *store.MonitorItem) bool {
	if item == nil || !repositoryMonitorIssueWorkflowRetainedUnderRunLimit(existing) {
		return false
	}
	item.WorkflowPhase = existing.WorkflowPhase
	item.LastActionID = existing.LastActionID
	item.LastActionKind = existing.LastActionKind
	item.LastActionTaskName = existing.LastActionTaskName
	item.LastVerdict = existing.LastVerdict
	item.SkipReason = existing.SkipReason
	item.SnapshotDigest = existing.SnapshotDigest
	item.Title = existing.Title
	item.Body = existing.Body
	item.LabelsJSON = existing.LabelsJSON
	item.GitHubUpdatedAt = existing.GitHubUpdatedAt
	return true
}

func repositoryMonitorIssueSkipReasonSticky(reason string) bool {
	return repositoryMonitorIssueBlockStopsCommands(reason) && !repositoryMonitorIssueInventoryBlockCanClear(reason)
}

func repositoryMonitorIssueInventoryBlockCanClear(reason string) bool {
	switch strings.TrimSpace(reason) {
	case repositoryMonitorSkipReasonOverLimit, repositoryMonitorSkipReasonExcluded, repositoryMonitorSkipReasonMissingLabel, repositoryMonitorSkipReasonBlockedLabel, repositoryMonitorSkipReasonMissing, "":
		return true
	default:
		return false
	}
}

func repositoryMonitorMaxIssuesPerRun(spec corev1alpha1.RepositoryMonitorSpec) int {
	if spec.Targets.Issues.MaxPerRun == nil || *spec.Targets.Issues.MaxPerRun <= 0 {
		return 10
	}
	return int(*spec.Targets.Issues.MaxPerRun)
}

func filterRepositoryMonitorTargetIssues(issues []repositoryMonitorIssue, run *store.MonitorRun) []repositoryMonitorIssue {
	if run == nil || run.TargetNumber == 0 {
		return issues
	}
	filtered := make([]repositoryMonitorIssue, 0, 1)
	for _, issue := range issues {
		if issue.Number == run.TargetNumber {
			filtered = append(filtered, issue)
			break
		}
	}
	return filtered
}

func repositoryMonitorIssueCommandSkipReason(spec corev1alpha1.RepositoryMonitorSpec, issue repositoryMonitorIssue) string {
	if issue.IsPR {
		return repositoryMonitorSkipReasonPullRequest
	}
	if repositoryMonitorBlockedLabel(spec, issue.Labels) != "" {
		return repositoryMonitorSkipReasonBlockedLabel
	}
	if repositoryMonitorMatchingLabel(spec.Targets.Issues.ExcludeLabels, issue.Labels) != "" {
		return repositoryMonitorSkipReasonExcluded
	}
	if len(spec.Targets.Issues.IncludeLabels) > 0 && repositoryMonitorMatchingLabel(spec.Targets.Issues.IncludeLabels, issue.Labels) == "" {
		return repositoryMonitorSkipReasonMissingLabel
	}
	return ""
}

func repositoryMonitorIssueSkipReason(spec corev1alpha1.RepositoryMonitorSpec, issue repositoryMonitorIssue, selected, maxPerRun int) string {
	if reason := repositoryMonitorIssueCommandSkipReason(spec, issue); reason != "" {
		return reason
	}
	if selected >= maxPerRun {
		return repositoryMonitorSkipReasonOverLimit
	}
	return ""
}

func retainRepositoryMonitorIssueAction(item, existing *store.MonitorItem) {
	item.WorkflowPhase = existing.WorkflowPhase
	item.LastActionID = existing.LastActionID
	item.LastActionKind = existing.LastActionKind
	item.LastActionTaskName = existing.LastActionTaskName
	item.LastVerdict = existing.LastVerdict
}

func repositoryMonitorIssueRetainGuardedWorkflow(spec corev1alpha1.RepositoryMonitorSpec, labels []string, reason string, existing *store.MonitorItem) bool {
	if existing == nil || reason == "" {
		return false
	}
	pauseLabels := repositoryMonitorPauseLabels(spec)
	if repositoryMonitorMatchingLabel(pauseLabels, labels) != "" {
		return repositoryMonitorIssueWorkflowRetainedUnderRunLimit(existing) ||
			(existing.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && !repositoryMonitorIssueInventoryBlockCanClear(existing.SkipReason))
	}
	if existing.WorkflowPhase == repositoryMonitorIssuePhasePaused {
		var previousLabels []string
		if json.Unmarshal([]byte(existing.LabelsJSON), &previousLabels) == nil && repositoryMonitorMatchingLabel(pauseLabels, previousLabels) != "" {
			return false
		}
	}
	return repositoryMonitorIssuePhaseAwaitingTask(existing.WorkflowPhase)
}

func repositoryMonitorIssueHasTrackedPublisher(item *store.MonitorItem) bool {
	return item != nil && item.LastActionTaskName != "" &&
		repositoryMonitorIssuePhaseAwaitingTask(item.WorkflowPhase) &&
		(item.LastActionKind == repositoryMonitorIssueActionImplementation || item.LastActionKind == repositoryMonitorIssueActionMutateToPR)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorIssueHasResetTrackedPublisher(ctx context.Context, item *store.MonitorItem, snapshot string) (bool, error) {
	if !repositoryMonitorIssueHasTrackedPublisher(item) {
		return false, nil
	}
	filter := store.WorkActionFilter{
		Namespace: item.MonitorNamespace, MonitorName: item.MonitorName, TargetKind: item.Kind, TargetNumber: item.Number,
		Intent: repositoryMonitorCommandIntentResetAttempts, Status: repositoryMonitorWorkActionStatusSucceeded, TaskName: item.LastActionTaskName, Limit: 200,
	}
	for {
		actions, next, err := r.Store.ListWorkActions(ctx, filter)
		if err != nil {
			return false, err
		}
		for _, action := range actions {
			if !repositoryMonitorAttemptResetRecorded(&action, item.Number) {
				continue
			}
			var metadata map[string]any
			if err := json.Unmarshal([]byte(action.MetadataJSON), &metadata); err != nil {
				return false, err
			}
			if retained := stringField(metadata, repositoryMonitorResetPublisherSnapshotKey); retained != "" && (snapshot == "" || snapshot == retained) {
				return true, nil
			}
		}
		if next == "" {
			return false, nil
		}
		filter.Cursor = next
	}
}

func repositoryMonitorMatchingLabel(policyLabels, itemLabels []string) string {
	wanted := map[string]struct{}{}
	for _, label := range policyLabels {
		label = strings.ToLower(strings.TrimSpace(label))
		if label != "" {
			wanted[label] = struct{}{}
		}
	}
	for _, label := range itemLabels {
		if _, ok := wanted[strings.ToLower(strings.TrimSpace(label))]; ok {
			return label
		}
	}
	return ""
}

func (r *RepositoryMonitorReconciler) retainVerifiedIssueSnapshotForReset(ctx context.Context, item, existing *store.MonitorItem) error {
	if item.SnapshotDigest == existing.SnapshotDigest || existing.LastActionKind != repositoryMonitorIssueActionImplementation || existing.LastActionTaskName == "" {
		return nil
	}
	var task corev1alpha1.Task
	if err := r.Get(ctx, types.NamespacedName{Namespace: existing.MonitorNamespace, Name: existing.LastActionTaskName}, &task); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, _, verified := repositoryMonitorACPDeliveryReceipt(&task); verified {
		item.SnapshotDigest = existing.SnapshotDigest
		item.Title = existing.Title
		item.Body = existing.Body
		item.GitHubUpdatedAt = existing.GitHubUpdatedAt
	}
	return nil
}

func repositoryMonitorItemFromIssue(monitor *corev1alpha1.RepositoryMonitor, issue repositoryMonitorIssue, existing *store.MonitorItem) *store.MonitorItem {
	labelsJSON, _ := json.Marshal(issue.Labels)
	digest := repositoryMonitorIssueContentDigest(issue, repositoryMonitorIssueCommandLabelNames(monitor)...)
	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Kind:             repositoryMonitorIssueKind,
		ItemKey:          fmt.Sprintf("%d", issue.Number),
		Number:           issue.Number,
		Title:            issue.Title,
		Body:             issue.Body,
		HTMLURL:          issue.HTMLURL,
		Author:           issue.Author,
		State:            issue.State,
		LabelsJSON:       string(labelsJSON),
		SnapshotDigest:   digest,
		GitHubUpdatedAt:  issue.UpdatedAt,
		WorkflowPhase:    repositoryMonitorIssuePhaseDiscovered,
	}
	if existing != nil {
		if existing.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && !repositoryMonitorIssueInventoryBlockCanClear(existing.SkipReason) {
			item.WorkflowPhase = existing.WorkflowPhase
			item.SkipReason = existing.SkipReason
			item.LastVerdict = existing.LastVerdict
			if existing.SkipReason == repositoryMonitorImplementationRejectedBeforePublication {
				item.LastActionKind = existing.LastActionKind
			}
		}
		item.LastCommandID = existing.LastCommandID
		item.LastCommandIntent = existing.LastCommandIntent
		item.LinkedPRNumber = existing.LinkedPRNumber
		item.StatusCommentID = existing.StatusCommentID
		item.StatusCommentURL = existing.StatusCommentURL
		if existing.SnapshotDigest == digest {
			item.WorkflowPhase = existing.WorkflowPhase
			item.LastActionID = existing.LastActionID
			item.LastActionKind = existing.LastActionKind
			item.LastActionTaskName = existing.LastActionTaskName
			item.LastVerdict = existing.LastVerdict
			item.SkipReason = existing.SkipReason
		}
	}
	return item
}

func repositoryMonitorIssueCommandLabelNames(monitor *corev1alpha1.RepositoryMonitor) []string {
	if monitor == nil {
		return nil
	}
	labels := monitor.Spec.Triggers.GitHub.Labels.Issues
	return append([]string{labels.Implement}, repositoryMonitorPauseLabels(monitor.Spec)...)
}

func repositoryMonitorIssueContentDigest(issue repositoryMonitorIssue, ignoredLabels ...string) string {
	labels := repositoryMonitorDigestLabels(issue.Labels, ignoredLabels)
	payload := struct {
		Number int64    `json:"number"`
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}{Number: issue.Number, Title: issue.Title, Body: issue.Body, Labels: labels}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func repositoryMonitorDigestLabels(labels []string, ignoredLabels []string) []string {
	ignored := map[string]struct{}{}
	for _, label := range ignoredLabels {
		if label = strings.ToLower(strings.TrimSpace(label)); label != "" {
			ignored[label] = struct{}{}
		}
	}
	out := make([]string, 0, len(labels))
	for _, label := range labels {
		trimmed := strings.TrimSpace(label)
		lower := strings.ToLower(trimmed)
		if _, ok := ignored[lower]; ok {
			continue
		}
		if trimmed == "" || strings.HasPrefix(lower, "orka:") || strings.HasPrefix(lower, "orka-state:") {
			continue
		}
		out = append(out, trimmed)
	}
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorIssues(ctx context.Context, owner, repository, token string) ([]repositoryMonitorIssue, error) {
	var issues []repositoryMonitorIssue
	for page := 1; ; page++ {
		pageItems, err := r.fetchRepositoryMonitorIssuePage(ctx, owner, repository, token, page)
		if err != nil {
			return nil, err
		}
		issues = append(issues, pageItems...)
		if len(pageItems) < repositoryMonitorGitHubPerPage {
			break
		}
	}
	return issues, nil
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorIssuesForRun(ctx context.Context, owner, repository, token string, run *store.MonitorRun) ([]repositoryMonitorIssue, error) {
	if run != nil && run.TargetNumber > 0 {
		issue, err := r.fetchRepositoryMonitorIssue(ctx, owner, repository, token, run.TargetNumber)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(strings.TrimSpace(issue.State), repositoryMonitorItemStateOpen) || issue.IsPR {
			return nil, nil
		}
		return []repositoryMonitorIssue{*issue}, nil
	}
	return r.listRepositoryMonitorIssues(ctx, owner, repository, token)
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorIssuePage(ctx context.Context, owner, repository, token string, page int) ([]repositoryMonitorIssue, error) {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	query := url.Values{}
	query.Set(stateField, "open")
	query.Set("per_page", strconv.Itoa(repositoryMonitorGitHubPerPage))
	query.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", baseURL, url.PathEscape(owner), url.PathEscape(repository), query.Encode())
	var response []repositoryMonitorIssueResponse
	if err := r.fetchRepositoryMonitorGitHubJSON(ctx, endpoint, token, repositoryMonitorIssueInventoryRead, &response); err != nil {
		return nil, err
	}
	return repositoryMonitorIssuesFromGitHub(response), nil
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorIssue(ctx context.Context, owner, repository, token string, number int64) (*repositoryMonitorIssue, error) {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", baseURL, url.PathEscape(owner), url.PathEscape(repository), number)
	var response repositoryMonitorIssueResponse
	if err := r.fetchRepositoryMonitorGitHubJSON(ctx, endpoint, token, repositoryMonitorIssueRead, &response); err != nil {
		return nil, err
	}
	issue := repositoryMonitorIssueFromGitHub(response)
	return &issue, nil
}

type repositoryMonitorIssueResponse struct {
	Number    int64     `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	HTMLURL   string    `json:"html_url"`
	UpdatedAt time.Time `json:"updated_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	PullRequest *struct {
		HTMLURL string `json:"html_url"`
	} `json:"pull_request,omitempty"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func repositoryMonitorIssuesFromGitHub(response []repositoryMonitorIssueResponse) []repositoryMonitorIssue {
	issues := make([]repositoryMonitorIssue, 0, len(response))
	for _, issue := range response {
		issues = append(issues, repositoryMonitorIssueFromGitHub(issue))
	}
	return issues
}

func repositoryMonitorIssueFromGitHub(issue repositoryMonitorIssueResponse) repositoryMonitorIssue {
	labelNames := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		labelNames = append(labelNames, label.Name)
	}
	return repositoryMonitorIssue{
		Number:    issue.Number,
		Title:     issue.Title,
		Body:      issue.Body,
		Author:    issue.User.Login,
		State:     issue.State,
		HTMLURL:   issue.HTMLURL,
		Labels:    labelNames,
		UpdatedAt: issue.UpdatedAt,
		IsPR:      issue.PullRequest != nil,
	}
}

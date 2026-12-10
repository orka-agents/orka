package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorActiveSlotQueueScanLimit = 100
)

func (r *RepositoryMonitorReconciler) enqueueRepositoryMonitorImplementationForActiveSlot(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem) error {
	if r == nil || r.Store == nil || monitor == nil || command == nil || item == nil {
		return nil
	}
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorIssueActionImplementation, repositoryMonitorWorkActionStatusQueued, repositoryMonitorImplementationBudgetQueuePhase, "", ""); err != nil {
		return err
	}
	if err := r.setRepositoryMonitorWorkActionPhaseQueued(ctx, monitor, command, repositoryMonitorIssueActionImplementation, repositoryMonitorImplementationBudgetQueuePhase, item.SnapshotDigest); err != nil {
		return err
	}
	position, err := r.repositoryMonitorImplementationQueuePosition(ctx, monitor, command.ID)
	if err != nil {
		return err
	}
	item.SkipReason = ""
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return err
	}
	statusItem := *item
	statusItem.WorkflowPhase = repositoryMonitorWorkActionStatusQueued
	statusRecord := &store.ActionRecord{
		ID:             fmt.Sprintf("queued-%s-pos-%d", command.ID, position),
		CommandEventID: command.ID,
		ActionKind:     repositoryMonitorIssueActionImplementation,
		SnapshotDigest: item.SnapshotDigest,
		Summary:        fmt.Sprintf("Implementation queued at position %d when it arrived, waiting for an active implementation slot. It starts automatically when a slot frees.", position),
	}
	if err := r.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, &statusItem, statusRecord); err != nil {
		return err
	}
	if statusItem.StatusCommentID != item.StatusCommentID || statusItem.StatusCommentURL != item.StatusCommentURL {
		item.StatusCommentID = statusItem.StatusCommentID
		item.StatusCommentURL = statusItem.StatusCommentURL
		if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
			return err
		}
	}
	return r.createMonitorEvent(ctx, monitor, runID(run), repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, "implementation_queued_for_active_slot", fmt.Sprintf("Issue #%d implementation queued at position %d waiting for maxActive slot", item.Number, position), map[string]any{
		commandEventIDField:                 command.ID,
		repositoryMonitorEventActionKindKey: repositoryMonitorIssueActionImplementation,
		eventReasonField:                    repositoryMonitorImplementationActiveBudget,
		"queuePosition":                     position,
	})
}

func (r *RepositoryMonitorReconciler) repositoryMonitorImplementationQueuePosition(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, commandID string) (int, error) {
	commands, err := r.listAcceptedRepositoryMonitorCommandsOldestFirst(ctx, monitor)
	if err != nil {
		return 1, err
	}
	position := 0
	for i := range commands {
		cmd := commands[i]
		awaiting, err := r.repositoryMonitorCommandAwaitingActiveSlot(ctx, monitor, cmd)
		if err != nil {
			return 1, err
		}
		if !awaiting {
			continue
		}
		position++
		if cmd.ID == commandID {
			return position, nil
		}
	}
	if position == 0 {
		return 1, nil
	}
	return position + 1, nil
}

func (r *RepositoryMonitorReconciler) setRepositoryMonitorWorkActionPhaseQueued(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, actionKind, phase, snapshotDigest string) error {
	desiredAction := store.RepositoryMonitorDesiredActionForActionKind(actionKind)
	if desiredAction == "" {
		desiredAction = store.RepositoryMonitorDesiredActionForIntent(command.Intent)
	}
	actionID := store.RepositoryMonitorWorkActionID(command.ID, desiredAction)
	action, err := r.Store.GetWorkAction(ctx, monitor.Namespace, actionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if action.Status == repositoryMonitorWorkActionStatusCancelled || action.Status == repositoryMonitorWorkActionStatusCompleted {
		return nil
	}
	action.Status = repositoryMonitorWorkActionStatusQueued
	action.Phase = phase
	action.BlockedReason = ""
	action.Error = ""
	action.CompletedAt = nil
	if strings.TrimSpace(snapshotDigest) != "" {
		action.TargetSnapshotDigest = snapshotDigest
	}
	return r.Store.UpdateWorkAction(ctx, action)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommandAwaitingActiveSlot(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent) (bool, error) {
	if r == nil || r.Store == nil || monitor == nil || command.Kind != repositoryMonitorIssueKind || command.Intent != repositoryMonitorCommandIntentImplement {
		return false, nil
	}
	actionID := store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(command.Intent))
	action, err := r.Store.GetWorkAction(ctx, monitor.Namespace, actionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return action.Status == repositoryMonitorWorkActionStatusQueued && action.Phase == repositoryMonitorImplementationBudgetQueuePhase, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommandHoldsActiveSlotTurn(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent) (bool, error) {
	if command.Kind != repositoryMonitorIssueKind || command.Intent != repositoryMonitorCommandIntentImplement {
		return false, nil
	}
	action, err := r.Store.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForIntent(command.Intent)))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if action.Status != repositoryMonitorWorkActionStatusQueued {
		return false, nil
	}
	switch action.Phase {
	case repositoryMonitorImplementationBudgetQueuePhase:
		return true, nil
	case repositoryMonitorImplementationDequeuedPhase:
		run, err := r.Store.GetMonitorRun(ctx, monitor.Namespace, repositoryMonitorCommandRunIDFromCommand(command.ID))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		return run.Phase == repositoryMonitorRunPhaseQueued || run.Phase == repositoryMonitorRunPhaseRunning, nil
	default:
		return false, nil
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorImplementationShouldYieldSlot(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, taskName string) (bool, error) {
	if strings.TrimSpace(taskName) != "" {
		if _, err := r.Store.GetImplementationJob(ctx, monitor.Namespace, repositoryMonitorImplementationJobID(taskName)); err == nil {
			return false, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
	}
	return r.repositoryMonitorOlderImplementationAwaitingSlot(ctx, monitor, command)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorOlderImplementationAwaitingSlot(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent) (bool, error) {
	commands, err := r.listAcceptedRepositoryMonitorCommandsOldestFirst(ctx, monitor)
	if err != nil {
		return false, err
	}
	for i := range commands {
		if commands[i].ID == command.ID {
			return false, nil
		}
		holds, err := r.repositoryMonitorCommandHoldsActiveSlotTurn(ctx, monitor, commands[i])
		if err != nil || holds {
			return holds, err
		}
	}
	return false, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorIssueStopPending(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64) (bool, error) {
	commands, _, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Kind:        repositoryMonitorIssueKind,
		Number:      number,
		Intent:      repositoryMonitorCommandIntentStop,
		Status:      repositoryMonitorCommandAccepted,
		Limit:       1,
	})
	if err != nil {
		return false, err
	}
	return len(commands) > 0, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorImplementationSlotAvailable(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, error) {
	if r == nil || r.Store == nil || monitor == nil {
		return true, nil
	}
	maxActive := repositoryMonitorImplementationMaxActive(monitor)
	if maxActive < 0 {
		return true, nil
	}
	if maxActive == 0 {
		return false, nil
	}
	count, err := r.Store.CountImplementationJobs(ctx, store.ImplementationJobFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Phases: []string{
			repositoryMonitorIssuePhaseImplementationQueued,
			repositoryMonitorIssuePhaseImplementing,
			repositoryMonitorIssuePhasePatchReady,
			repositoryMonitorIssuePhaseMutationQueued,
			repositoryMonitorIssuePhaseMutatingToPR,
		},
		ExcludeWorkActionStatuses: []string{
			repositoryMonitorWorkActionStatusFailed,
			repositoryMonitorWorkActionStatusBlocked,
			repositoryMonitorWorkActionStatusCancelled,
		},
	})
	if err != nil {
		return false, err
	}
	return count < maxActive, nil
}

func (r *RepositoryMonitorReconciler) listAcceptedRepositoryMonitorCommandsOldestFirst(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) ([]store.CommandEvent, error) {
	var all []store.CommandEvent
	cursor := ""
	for {
		commands, next, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			Status:      repositoryMonitorCommandAccepted,
			Limit:       repositoryMonitorActiveSlotQueueScanLimit,
			Cursor:      cursor,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, commands...)
		if strings.TrimSpace(next) == "" || len(commands) == 0 {
			break
		}
		cursor = next
	}
	slices.SortStableFunc(all, func(a, b store.CommandEvent) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return all, nil
}

func (r *RepositoryMonitorReconciler) tryReuseCurrentIssuePlan(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, finishPlanCommand bool) (*store.ActionRecord, error) {
	if r == nil || r.Store == nil || monitor == nil || command == nil || item == nil {
		return nil, nil
	}
	if strings.TrimSpace(item.SnapshotDigest) == "" {
		return nil, nil
	}
	if commandContext, err := r.repositoryMonitorIssueCommandContext(ctx, monitor, command); err != nil {
		return nil, err
	} else if commandContext != nil && strings.TrimSpace(commandContext.Text) != "" {
		return nil, nil
	}
	plan, err := r.latestCurrentIssuePlan(ctx, monitor, item)
	if err != nil || plan == nil {
		return nil, err
	}
	if finishPlanCommand {
		if !repositoryMonitorIssuePhaseTransitionAllowed(item.WorkflowPhase, repositoryMonitorIssuePhasePlanned) &&
			item.WorkflowPhase != repositoryMonitorIssuePhasePlanned &&
			item.WorkflowPhase != repositoryMonitorIssuePhaseDiscovered &&
			item.WorkflowPhase != repositoryMonitorIssuePhaseTriaged &&
			item.WorkflowPhase != repositoryMonitorIssuePhaseResearched {
			return nil, nil
		}
		item.WorkflowPhase = repositoryMonitorIssuePhasePlanned
		item.LastActionID = plan.ID
		item.LastActionKind = repositoryMonitorIssueActionPlan
		item.LastActionTaskName = plan.TaskName
		item.LastVerdict = plan.Verdict
		item.SkipReason = ""
		if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorIssueActionPlan, repositoryMonitorWorkActionStatusSucceeded, repositoryMonitorIssuePhasePlanned, plan.TaskName, "reused_existing_plan"); err != nil {
			return nil, err
		}
		if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
			return nil, err
		}
	} else {
		if !repositoryMonitorIssuePhaseTransitionAllowed(item.WorkflowPhase, repositoryMonitorIssuePhasePlanQueued) &&
			item.WorkflowPhase != repositoryMonitorIssuePhasePlanned {
			return nil, nil
		}
		item.WorkflowPhase = repositoryMonitorIssuePhasePlanned
		item.LastActionID = plan.ID
		item.LastActionKind = repositoryMonitorIssueActionPlan
		item.LastActionTaskName = plan.TaskName
		item.LastVerdict = plan.Verdict
		item.SkipReason = ""
		if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
			return nil, err
		}
	}
	if err := r.createMonitorEvent(ctx, monitor, runID(run), repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, repositoryMonitorIssuePlanReusedEvent, fmt.Sprintf("Issue #%d reused existing plan %s for unchanged snapshot", item.Number, plan.ID), map[string]any{
		commandEventIDField:                 command.ID,
		"reusedPlanID":                      plan.ID,
		snapshotDigestField:                 item.SnapshotDigest,
		repositoryMonitorEventActionKindKey: repositoryMonitorIssueActionPlan,
	}); err != nil {
		return nil, err
	}
	return plan, nil
}

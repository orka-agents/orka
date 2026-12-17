package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	commandEventIDField = "commandEventID"
)

const (
	repositoryMonitorTriggerLabelCommand           = "github_label_command"
	repositoryMonitorCommandRetryDelay             = 30 * time.Second
	repositoryMonitorCommandMaxRetries             = 3
	repositoryMonitorCommandProcessed              = "processed"
	repositoryMonitorCommandCompleted              = "completed"
	repositoryMonitorCommandRecording              = "recording"
	repositoryMonitorCommandRejected               = "rejected"
	repositoryMonitorCommandRecordingGrace         = 2 * time.Minute
	RepositoryMonitorCommandRecordingInterrupted   = store.RepositoryMonitorCommandRecordingInterrupted
	repositoryMonitorRetiredAutomergeIntent        = "automerge"
	repositoryMonitorRetiredApprovePlanIntent      = "approve_plan"
	repositoryMonitorAutomergeCommandRetiredReason = "automerge_command_retired"
	repositoryMonitorApprovePlanRetiredReason      = "approve_plan_command_retired"
)

func (r *RepositoryMonitorReconciler) enqueueAcceptedRepositoryMonitorCommands(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, error) {
	commands, err := r.listAcceptedRepositoryMonitorCommandsOldestFirst(ctx, monitor)
	if err != nil {
		return false, err
	}
	queued := false
	slotChecked := false
	slotAvailable := false
	drainedSlotCommand := false
	for i := range commands {
		command := commands[i]
		if strings.TrimSpace(command.Kind) == "" || command.Number == 0 || command.Intent == repositoryMonitorCommandIntentAsk {
			continue
		}
		if command.Source == "api" || command.Source == "github_label" {
			if err := r.recordRepositoryMonitorRecoveredCommandDecision(ctx, &command); err != nil {
				return queued, err
			}
		}
		if reason := repositoryMonitorRetiredCommandReason(command.Intent); reason != "" {
			if err := r.retireRepositoryMonitorCommand(ctx, monitor, &command, nil, reason); err != nil {
				return queued, err
			}
			continue
		}
		runID := repositoryMonitorCommandRunIDFromCommand(command.ID)
		if handled, resetQueued, err := r.ensureNoExistingCommandRunBlocksQueueWithSlotState(ctx, monitor, command, runID, &slotChecked, &slotAvailable, &drainedSlotCommand); err != nil {
			return queued, err
		} else if handled {
			queued = queued || resetQueued
			continue
		}
		run := &store.MonitorRun{
			ID:               runID,
			MonitorNamespace: monitor.Namespace,
			MonitorName:      monitor.Name,
			Trigger:          repositoryMonitorTriggerLabelCommand,
			TargetKind:       command.Kind,
			TargetNumber:     command.Number,
			TargetSHA:        command.HeadSHA,
			CommandEventID:   command.ID,
			Phase:            repositoryMonitorRunPhaseQueued,
			StartedAt:        time.Now(),
		}
		if err := r.Store.CreateMonitorRun(ctx, run); err != nil {
			if errors.Is(err, store.ErrConflict) {
				continue
			}
			return queued, err
		}
		queued = true
		if err := r.createMonitorEvent(ctx, monitor, run.ID, command.Kind, command.Number, command.HeadSHA, "command_run_queued", fmt.Sprintf("Queued monitor run for accepted command %s", command.ID), map[string]any{commandEventIDField: command.ID, intentField: command.Intent}); err != nil {
			return queued, err
		}
	}
	return queued, nil
}

func repositoryMonitorRetiredCommandReason(intent string) string {
	switch intent {
	case repositoryMonitorRetiredAutomergeIntent:
		return repositoryMonitorAutomergeCommandRetiredReason
	case repositoryMonitorRetiredApprovePlanIntent:
		return repositoryMonitorApprovePlanRetiredReason
	default:
		return ""
	}
}

func (r *RepositoryMonitorReconciler) retireRepositoryMonitorCommand(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, run *store.MonitorRun, reason string) error {
	if err := r.terminalizeRepositoryMonitorFailedCommand(ctx, monitor, *command, run, reason); err != nil {
		return err
	}
	now := time.Now()
	command.Status = repositoryMonitorCommandProcessed
	command.ProcessedAt = &now
	command.Error = reason
	return r.Store.UpdateCommandEvent(ctx, command)
}

func (r *RepositoryMonitorReconciler) ensureNoExistingCommandRunBlocksQueue(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent, runID string) (bool, bool, error) {
	slotChecked := false
	slotAvailable := false
	drainedSlotCommand := false
	return r.ensureNoExistingCommandRunBlocksQueueWithSlotState(ctx, monitor, command, runID, &slotChecked, &slotAvailable, &drainedSlotCommand)
}

//nolint:gocyclo // Command recovery must settle existing runs before permitting the next queued run.
func (r *RepositoryMonitorReconciler) ensureNoExistingCommandRunBlocksQueueWithSlotState(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent, runID string, slotChecked, slotAvailable, drainedSlotCommand *bool) (bool, bool, error) {
	terminal, err := r.repositoryMonitorCommandWorkActionTerminal(ctx, monitor, command)
	if err != nil || terminal {
		return terminal, false, err
	}
	run, err := r.repositoryMonitorCommandRun(ctx, monitor, command, runID)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, r.queueRepositoryMonitorCommandWorkAction(ctx, monitor, command, &store.MonitorRun{ID: runID})
	}
	if err != nil {
		return false, false, err
	}
	if err := r.queueRepositoryMonitorCommandWorkAction(ctx, monitor, command, run); err != nil {
		return false, false, err
	}
	if run.Phase == repositoryMonitorRunPhaseQueued || run.Phase == repositoryMonitorRunPhaseRunning {
		if command.Kind == repositoryMonitorIssueKind && command.Intent == repositoryMonitorCommandIntentImplement {
			*drainedSlotCommand = true
		}
	}
	if run.Phase == repositoryMonitorRunPhaseSucceeded {
		item, itemErr := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, command.Kind, fmt.Sprintf("%d", command.Number))
		pending := itemErr == nil && (command.Intent == repositoryMonitorCommandIntentUpdateBranch && item.RepairState == repositoryMonitorRepairPhaseQueued)
		if pending {
			now := time.Now()
			run.Phase = repositoryMonitorRunPhaseQueued
			run.StartedAt = now
			run.CompletedAt = nil
			run.Error = ""
			if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
				return false, false, err
			}
			return true, true, nil
		}
		awaitingSlot, slotErr := r.repositoryMonitorCommandAwaitingActiveSlot(ctx, monitor, command)
		if slotErr != nil {
			return false, false, slotErr
		}
		if awaitingSlot && !repositoryMonitorSuspended(monitor) && !*drainedSlotCommand {
			if !*slotChecked {
				avail, err := r.repositoryMonitorImplementationSlotAvailable(ctx, monitor)
				if err != nil {
					return false, false, err
				}
				*slotChecked = true
				*slotAvailable = avail
			}
			stopPending, err := r.repositoryMonitorIssueStopPending(ctx, monitor, command.Number)
			if err != nil {
				return false, false, err
			}
			if *slotAvailable && !stopPending {
				now := time.Now()
				run.Phase = repositoryMonitorRunPhaseQueued
				run.StartedAt = now
				run.CompletedAt = nil
				run.Error = ""
				if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
					return false, false, err
				}
				if err := r.setRepositoryMonitorWorkActionPhaseQueued(ctx, monitor, &command, repositoryMonitorIssueActionImplementation, repositoryMonitorImplementationDequeuedPhase, ""); err != nil {
					return false, false, err
				}
				*drainedSlotCommand = true
				return true, true, nil
			}
		}
	}
	if run.Phase != repositoryMonitorRunPhaseFailed {
		return true, false, nil
	}
	if command.Intent == repositoryMonitorCommandIntentUpdateBranch {
		mutation, mutationErr := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, repositoryMonitorUpdateBranchMutationID(command.ID))
		if mutationErr != nil && !errors.Is(mutationErr, store.ErrNotFound) {
			return false, false, mutationErr
		}
		if mutation != nil && (mutation.Status == repositoryMonitorUpdateBranchSubmitting || mutation.Status == repositoryMonitorAutomergeStatePending || mutation.Status == repositoryMonitorRunPhaseSucceeded) {
			now := time.Now()
			deadline := repositoryMonitorUpdateBranchDeadline(mutation)
			needsOutcomeVerification := repositoryMonitorRunErrorNeedsOutcomeVerification(run.Error)
			if !deadline.IsZero() && !now.Before(deadline) && !needsOutcomeVerification {
				run.Error = "[run_failed] " + repositoryMonitorUpdateBranchTimeoutReason
				if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
					return false, false, err
				}
				return true, false, r.terminalizeRepositoryMonitorFailedCommand(ctx, monitor, command, run, repositoryMonitorUpdateBranchTimeoutReason)
			}
			run.Phase = repositoryMonitorRunPhaseQueued
			run.StartedAt = now.Add(repositoryMonitorCommandRetryDelay)
			if !deadline.IsZero() && deadline.Before(run.StartedAt) {
				run.StartedAt = deadline
			}
			run.CompletedAt = nil
			run.Error = ""
			if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
				return false, false, err
			}
			return true, true, nil
		}
	}
	if strings.Contains(run.Error, "failed to signal repository monitor run") {
		now := time.Now()
		run.Phase = repositoryMonitorRunPhaseQueued
		run.StartedAt = now
		run.CompletedAt = nil
		run.Error = ""
		if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
			return false, false, err
		}
		return true, true, nil
	}
	if repositoryMonitorFailedCommandRunRetryable(run.Error) {
		events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunFailurePermanent, Limit: repositoryMonitorCommandMaxRetries})
		if err != nil {
			return false, false, err
		}
		if len(events) < repositoryMonitorCommandMaxRetries {
			now := time.Now()
			run.Phase = repositoryMonitorRunPhaseQueued
			run.StartedAt = now.Add(repositoryMonitorCommandRetryDelay)
			run.CompletedAt = nil
			run.Error = ""
			if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
				return false, false, err
			}
			return true, true, nil
		}
		run.Error = "[run_failed] retry_attempts_exhausted"
		if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
			return false, false, err
		}
		return true, false, r.terminalizeRepositoryMonitorFailedCommand(ctx, monitor, command, run, "retry_attempts_exhausted")
	}
	return true, false, r.terminalizeRepositoryMonitorFailedCommand(ctx, monitor, command, run, run.Error)
}

func (r *RepositoryMonitorReconciler) queueRepositoryMonitorCommandWorkAction(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent, run *store.MonitorRun) error {
	return r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, &command, command.Kind, command.Number, command.HeadSHA, command.IssueSnapshotDigest, repositoryMonitorCommandActionKind(command.Intent), repositoryMonitorWorkActionStatusQueued, "", "", "")
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommandRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent, runID string) (*store.MonitorRun, error) {
	run, err := r.Store.GetMonitorRun(ctx, monitor.Namespace, runID)
	if err == nil {
		if run.CommandEventID != command.ID {
			return nil, fmt.Errorf("monitor run %q belongs to command %q, not %q", run.ID, run.CommandEventID, command.ID)
		}
		return run, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	cursor := ""
	for {
		runs, next, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{
			Namespace:    monitor.Namespace,
			MonitorName:  monitor.Name,
			TargetKind:   command.Kind,
			TargetNumber: command.Number,
			TargetSHA:    command.HeadSHA,
			Limit:        100,
			Cursor:       cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range runs {
			if runs[i].CommandEventID == command.ID {
				return &runs[i], nil
			}
		}
		if next == "" {
			return nil, store.ErrNotFound
		}
		cursor = next
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCommandWorkActionTerminal(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent) (bool, error) {
	actionKind := repositoryMonitorCommandActionKind(command.Intent)
	actionID := store.RepositoryMonitorWorkActionID(command.ID, store.RepositoryMonitorDesiredActionForActionKind(actionKind))
	action, err := r.Store.GetWorkAction(ctx, monitor.Namespace, actionID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if action.Status == repositoryMonitorWorkActionStatusCancelled && command.Intent == repositoryMonitorCommandIntentUpdateBranch {
		reconcile, err := r.repositoryMonitorUpdateBranchRequiresReconciliation(ctx, monitor, command.ID)
		if err != nil || reconcile {
			return false, err
		}
	}
	switch action.Status {
	case repositoryMonitorWorkActionStatusSucceeded, repositoryMonitorWorkActionStatusFailed, repositoryMonitorWorkActionStatusBlocked, repositoryMonitorWorkActionStatusCancelled:
		now := time.Now()
		command.Status = repositoryMonitorCommandProcessed
		command.ProcessedAt = &now
		command.Error = firstNonEmptyWorkflow(action.Error, action.BlockedReason)
		if err := r.Store.UpdateCommandEvent(ctx, &command); err != nil {
			return false, err
		}
		return true, nil
	case repositoryMonitorWorkActionStatusCompleted:
		command.Status = repositoryMonitorCommandCompleted
		command.Error = store.RepositoryMonitorCoalescedCommandError(action.DependsOnActionID)
		if err := r.Store.UpdateCommandEvent(ctx, &command); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, nil
	}
}

func (r *RepositoryMonitorReconciler) terminalizeRepositoryMonitorFailedCommand(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command store.CommandEvent, run *store.MonitorRun, reason string) error {
	actionKind := repositoryMonitorCommandActionKind(command.Intent)
	if command.Intent == repositoryMonitorCommandIntentUpdateBranch {
		preserveSuccess, err := r.terminalizeRepositoryMonitorUpdateBranch(ctx, monitor, run, command, reason)
		if err != nil {
			return err
		}
		if preserveSuccess {
			return r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, &command, command.Kind, command.Number, command.HeadSHA, command.IssueSnapshotDigest, actionKind, repositoryMonitorWorkActionStatusSucceeded, repositoryMonitorRepairPhaseSucceeded, "", "")
		}
	}
	desiredAction := store.RepositoryMonitorDesiredActionForActionKind(actionKind)
	actionID := store.RepositoryMonitorWorkActionID(command.ID, desiredAction)
	if existing, err := r.Store.GetWorkAction(ctx, monitor.Namespace, actionID); err == nil {
		switch existing.Status {
		case repositoryMonitorWorkActionStatusSucceeded, repositoryMonitorWorkActionStatusFailed, repositoryMonitorWorkActionStatusBlocked, repositoryMonitorWorkActionStatusCancelled:
			return nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, &command, command.Kind, command.Number, command.HeadSHA, command.IssueSnapshotDigest, actionKind, repositoryMonitorWorkActionStatusFailed, repositoryMonitorRunFailurePermanent, "", reason)
}

func repositoryMonitorCommandActionKind(intent string) string {
	switch strings.TrimSpace(intent) {
	case repositoryMonitorCommandIntentReview:
		return "pr_review"
	case repositoryMonitorCommandIntentFix:
		return "pr_repair"
	case repositoryMonitorRetiredApprovePlanIntent:
		return "approve"
	default:
		return strings.TrimSpace(intent)
	}
}

func repositoryMonitorFailedCommandRunRetryable(runError string) bool {
	for _, state := range []string{"github_rate_limited", repositoryMonitorRunRetryScheduled, "cluster_capacity_blocked", "llm_rate_limited"} {
		if strings.HasPrefix(strings.TrimSpace(runError), "["+state+"]") {
			return true
		}
	}
	return false
}

func repositoryMonitorCommandRunIDFromCommand(commandID string) string {
	sum := sha256.Sum256([]byte(commandID + "|run"))
	return "monrun-" + hex.EncodeToString(sum[:])[:12]
}

func (r *RepositoryMonitorReconciler) recoverInterruptedRepositoryMonitorCommandRecordings(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, error) {
	var recordings []store.CommandEvent
	cursor := ""
	for {
		commands, next, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Status: repositoryMonitorCommandRecording, Limit: 100, Cursor: cursor})
		if err != nil {
			return false, err
		}
		recordings = append(recordings, commands...)
		if next == "" {
			break
		}
		cursor = next
	}
	pending := false
	for i := range recordings {
		settled, err := r.recoverRepositoryMonitorCommandRecording(ctx, monitor, &recordings[i])
		if err != nil {
			return pending, err
		}
		pending = pending || !settled
	}
	return pending, nil
}

func (r *RepositoryMonitorReconciler) recoverRepositoryMonitorCommandRecording(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent) (bool, error) {
	if time.Since(command.CreatedAt) < repositoryMonitorCommandRecordingGrace {
		return false, nil
	}
	current, err := r.Store.GetCommandEvent(ctx, monitor.Namespace, command.ID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if current.Status != repositoryMonitorCommandRecording {
		return true, nil
	}
	command = current
	desiredAction := store.RepositoryMonitorDesiredActionForIntent(command.Intent)
	action, err := r.Store.GetWorkAction(ctx, monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, desiredAction))
	if errors.Is(err, store.ErrNotFound) {
		if settled, err := r.claimInterruptedRepositoryMonitorCommandAction(ctx, monitor, command, desiredAction); !settled || err != nil {
			return false, err
		}
		command.Status = repositoryMonitorCommandRejected
		command.Error = RepositoryMonitorCommandRecordingInterrupted
		return r.finishRecoveredRepositoryMonitorCommand(ctx, command)
	}
	if err != nil {
		return false, err
	}
	switch {
	case action.CommandEventID != command.ID:
		command.Status = repositoryMonitorCommandRejected
		command.Error = RepositoryMonitorCommandRecordingInterrupted
	case action.Status == store.RepositoryMonitorWorkActionStatusRetryPending:
		return true, nil
	case action.Status == store.RepositoryMonitorWorkActionStatusCompleted && action.Phase == "coalesced":
		command.Status = repositoryMonitorCommandCompleted
		command.Error = store.RepositoryMonitorCoalescedCommandError(action.DependsOnActionID)
	case action.Status != store.RepositoryMonitorWorkActionStatusQueued:
		command.Status = repositoryMonitorCommandRejected
		command.Error = RepositoryMonitorCommandRecordingInterrupted
	default:
		if _, contextErr := repositoryMonitorCommandContextFromMetadata(action.MetadataJSON); contextErr != nil {
			now := time.Now()
			action.Status = store.RepositoryMonitorWorkActionStatusFailed
			action.Phase = repositoryMonitorCommandRejected
			action.BlockedReason = RepositoryMonitorCommandRecordingInterrupted
			action.CompletedAt = &now
			if err := r.Store.UpdateWorkAction(ctx, action); err != nil {
				return false, err
			}
			command.Status = repositoryMonitorCommandRejected
			command.Error = RepositoryMonitorCommandRecordingInterrupted
		} else {
			command.Status = repositoryMonitorCommandAccepted
			command.Error = ""
		}
	}
	return r.finishRecoveredRepositoryMonitorCommand(ctx, command)
}

func (r *RepositoryMonitorReconciler) finishRecoveredRepositoryMonitorCommand(ctx context.Context, command *store.CommandEvent) (bool, error) {
	if err := r.recordRepositoryMonitorRecoveredCommandDecision(ctx, command); err != nil {
		return false, err
	}
	return true, r.Store.UpdateCommandEvent(ctx, command)
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorRecoveredCommandDecision(ctx context.Context, command *store.CommandEvent) error {
	eventType, outcome, reason := store.RepositoryMonitorEventCommandAccepted, "accepted", ""
	if command.Status == repositoryMonitorCommandRejected {
		eventType, outcome, reason = store.RepositoryMonitorEventCommandRejected, "rejected", store.RepositoryMonitorCommandRecordingInterruptedReason
	}
	event, err := store.NewRepositoryMonitorCommandDecision(command, eventType, outcome, reason, "")
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, r.Store, event)
}

func (r *RepositoryMonitorReconciler) claimInterruptedRepositoryMonitorCommandAction(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, desiredAction string) (bool, error) {
	if desiredAction == "" {
		return true, nil
	}
	now := time.Now()
	placeholder := &store.WorkAction{
		ID:                store.RepositoryMonitorWorkActionID(command.ID, desiredAction),
		MonitorNamespace:  monitor.Namespace,
		MonitorName:       monitor.Name,
		CommandEventID:    command.ID,
		MonitorGeneration: monitor.Generation,
		TargetKind:        command.Kind,
		TargetNumber:      command.Number,
		TargetSHA:         command.HeadSHA,
		Intent:            command.Intent,
		DesiredAction:     desiredAction,
		Status:            store.RepositoryMonitorWorkActionStatusFailed,
		Phase:             repositoryMonitorCommandRejected,
		BlockedReason:     RepositoryMonitorCommandRecordingInterrupted,
		CreatedAt:         now,
		CompletedAt:       &now,
	}
	if err := r.Store.CreateWorkAction(ctx, placeholder); err != nil {
		if store.IsDuplicateCreate(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

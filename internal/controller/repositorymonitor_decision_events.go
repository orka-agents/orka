package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	repositoryMonitorEventRepairSucceeded = "repair_succeeded"
	repositoryMonitorEventRepairFailed    = "repair_failed"

	repositoryMonitorEventIssueActionBlocked = "issue_action_blocked"

	repositoryMonitorRepairTaskNotSucceededReason = "repair_task_not_succeeded"
	repositoryMonitorRepairBranchMismatchReason   = "repair_delivery_branch_mismatch"
	repositoryMonitorRepairDeliveryFailedReason   = "repair_delivery_failed"
	repositoryMonitorUpdateBranchBaseMissing      = "update_branch_base_missing"
	repositoryMonitorRepairNotCompletedReason     = "repair_not_completed"
	repositoryMonitorRepairDisabledReason         = "repair_disabled"
	repositoryMonitorMissingRepairerAgentReason   = "missing_repairer_agent"
	repositoryMonitorEventOccurredAtField         = "occurredAt"

	repositoryMonitorEventMutationIDField   = "mutationID"
	repositoryMonitorEventPermissionField   = "permission"
	repositoryMonitorNoRepositoryPermission = "none"

	repositoryMonitorSkipReasonDraft          = "draft"
	repositoryMonitorForkPRNotWritableReason  = "fork_pr_repair_not_writable"
	repositoryMonitorIssuePhaseDisabledReason = "issue_workflow_phase_disabled"
	repositoryMonitorMissingAgentReasonPrefix = "missing_agent_"

	repositoryMonitorRepositoryControlPathsPolicy = "builtin:repository-control-paths"
)

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorRepairOutcome(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, task *corev1alpha1.Task, mutation *store.GitHubMutationRecord, commandID string) error {
	metadata := map[string]any{
		"repairJobID":                         job.ID,
		intentField:                           job.Intent,
		eventTaskNameField:                    job.TaskName,
		repositoryMonitorEventMutationIDField: mutation.ID,
	}
	if commandID = strings.TrimSpace(commandID); commandID != "" {
		metadata[commandEventIDField] = commandID
	}
	runID := repositoryMonitorReviewRunID(task)
	if task == nil {
		runID = mutation.RunID
	}
	if job.Phase == repositoryMonitorRepairPhaseSucceeded {
		metadata[repositoryMonitorFieldHeadSHA] = job.PushedSHA
		summary := fmt.Sprintf("Pull request #%d %s repair delivered %s", job.PRNumber, job.Intent, repositoryMonitorShortSHA(job.PushedSHA))
		return r.createMonitorEvent(ctx, monitor, runID, repositoryMonitorPullRequestKind, job.PRNumber, job.HeadSHA, repositoryMonitorEventRepairSucceeded, summary, metadata)
	}
	reason := repositoryMonitorRepairFailureReason(job, task)
	metadata[eventReasonField] = reason
	if reason == repositoryMonitorIssueSkipStoppedByCommand {
		summary := fmt.Sprintf("Pull request #%d %s repair stopped by command", job.PRNumber, job.Intent)
		return r.createMonitorEvent(ctx, monitor, runID, repositoryMonitorPullRequestKind, job.PRNumber, job.HeadSHA, "repair_blocked", summary, metadata)
	}
	if reason == repositoryMonitorRepairTaskNotSucceededReason {
		metadata["taskPhase"] = string(task.Status.Phase)
	}
	summary := fmt.Sprintf("Pull request #%d %s repair failed: %s", job.PRNumber, job.Intent, reason)
	return r.createMonitorEvent(ctx, monitor, runID, repositoryMonitorPullRequestKind, job.PRNumber, job.HeadSHA, repositoryMonitorEventRepairFailed, summary, metadata)
}

func repositoryMonitorRepairFailureReason(job *store.RepairJob, task *corev1alpha1.Task) string {
	switch job.LastError {
	case repositoryMonitorRepairTaskLostError, repositoryMonitorIssueSkipStoppedByCommand:
		return job.LastError
	}
	if reason := repositoryMonitorWorkspacePathRejectionReason(task); reason != "" {
		return reason
	}
	if task.Status.Phase != corev1alpha1.TaskPhaseSucceeded {
		return repositoryMonitorRepairTaskNotSucceededReason
	}
	switch lastError := strings.TrimSpace(job.LastError); {
	case strings.HasPrefix(lastError, "repair delivery branch did not match"):
		return repositoryMonitorRepairBranchMismatchReason
	case strings.HasPrefix(lastError, "repair delivery "):
		return repositoryMonitorRepairDeliveryFailedReason
	case strings.HasPrefix(lastError, "PR head does not contain the requested base revision"):
		return repositoryMonitorUpdateBranchBaseMissing
	default:
		return repositoryMonitorRepairNotCompletedReason
	}
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorUpdateBranchFailure(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, mutation *store.GitHubMutationRecord, detail string) error {
	reason := repositoryMonitorUpdateBranchFailure
	if detail == repositoryMonitorUpdateBranchTimeoutReason {
		reason = "update_branch_timeout"
	}
	runID := ""
	if run != nil {
		runID = run.ID
	}
	metadata := map[string]any{eventReasonField: reason, repositoryMonitorEventMutationIDField: mutation.ID}
	if command != nil && strings.TrimSpace(command.ID) != "" {
		metadata[commandEventIDField] = command.ID
	}
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID: "mevt-" + mutation.ID + "-failed", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, RunID: runID,
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: mutation.TargetNumber, ItemSHA: mutation.TargetSHA,
		EventType: repositoryMonitorUpdateBranchFailure, Actor: controllerNameValue,
		Summary:  fmt.Sprintf("Pull request #%d branch update failed: %s", mutation.TargetNumber, reason),
		Metadata: metadata,
	})
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, r.Store, event)
}

func (r *RepositoryMonitorReconciler) blockRepositoryMonitorIssueImplementation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, reason string) error {
	item.WorkflowPhase = repositoryMonitorIssuePhaseBlocked
	item.SkipReason = reason
	summary := fmt.Sprintf("Issue #%d implementation blocked: %s", item.Number, reason)
	if reason == repositoryMonitorImplementationAttemptBudget {
		summary += ". To reset the attempt budget, run " + repositoryMonitorIssueResetAttemptsCommand(item)
	}
	if err := r.recordRepositoryMonitorIssueActionBlocked(ctx, monitor, run, command, item, repositoryMonitorIssueActionImplementation, reason, summary, nil); err != nil {
		return err
	}
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, repositoryMonitorIssueActionImplementation, repositoryMonitorWorkActionStatusBlocked, item.WorkflowPhase, "", reason); err != nil {
		return err
	}
	if reason == repositoryMonitorImplementationAttemptBudget && command != nil {
		item.LastCommandID = command.ID
		item.LastCommandIntent = command.Intent
	}
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return err
	}
	if reason == repositoryMonitorImplementationAttemptBudget && command != nil {
		r.refreshRepositoryMonitorIssueBudgetStatus(ctx, monitor, item)
	}
	return nil
}

func repositoryMonitorIssueBudgetStatusRecord(item *store.MonitorItem) *store.ActionRecord {
	if item.LastCommandID == "" {
		return nil
	}
	record := &store.ActionRecord{
		CommandEventID: item.LastCommandID,
		ActionKind:     repositoryMonitorIssueActionImplementation,
		SnapshotDigest: item.SnapshotDigest,
	}
	switch {
	case item.WorkflowPhase == repositoryMonitorIssuePhaseBlocked && item.SkipReason == repositoryMonitorImplementationAttemptBudget:
		record.ID = "implementation-budget-" + item.LastCommandID
		record.Summary = "Orka could not schedule another implementation attempt."
	case item.WorkflowPhase == repositoryMonitorIssuePhaseDiscovered && item.SkipReason == "" && item.LastCommandIntent == repositoryMonitorCommandIntentResetAttempts:
		record.ID = "implementation-budget-reset-" + item.LastCommandID
		record.Summary = "The implementation attempt budget was reset. You can request implementation again."
	default:
		return nil
	}
	return record
}

func (r *RepositoryMonitorReconciler) refreshRepositoryMonitorIssueBudgetStatus(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) {
	if err := r.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, repositoryMonitorIssueBudgetStatusRecord(item)); err != nil {
		log.FromContext(ctx).Info("Could not refresh implementation budget status comment", "issue", item.Number)
	}
}

func (r *RepositoryMonitorReconciler) blockRepositoryMonitorIssueAction(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, actionKind string) error {
	if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, run, command, repositoryMonitorIssueKind, item.Number, "", item.SnapshotDigest, actionKind, repositoryMonitorWorkActionStatusBlocked, item.WorkflowPhase, "", item.SkipReason); err != nil {
		return err
	}
	if err := r.recordRepositoryMonitorPrerequisiteImplementState(ctx, monitor, run, command, item, repositoryMonitorWorkActionStatusBlocked, item.WorkflowPhase, "", item.SkipReason); err != nil {
		return err
	}
	return r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorIssueActionBlocked(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, command *store.CommandEvent, item *store.MonitorItem, actionKind, reason, summary string, extra map[string]any) error {
	metadata := maps.Clone(extra)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata[repositoryMonitorEventActionKindKey] = actionKind
	metadata[eventReasonField] = reason
	eventID := ""
	if command != nil {
		metadata[commandEventIDField] = command.ID
		eventID = store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorIssueKind, item.Number, item.SnapshotDigest, repositoryMonitorEventIssueActionBlocked, actionKind, reason, command.ID)
	}
	runID := ""
	if run != nil {
		runID = run.ID
	}
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID: eventID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, RunID: runID,
		ItemKind: repositoryMonitorIssueKind, ItemNumber: item.Number, ItemSHA: item.SnapshotDigest,
		EventType: repositoryMonitorEventIssueActionBlocked, Actor: controllerNameValue,
		Summary:  summary,
		Metadata: metadata,
		Policy:   repositoryMonitorEventPolicy(monitor, repositoryMonitorIssueKind, metadata),
	})
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, r.Store, event)
}

func repositoryMonitorShortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

const repositoryMonitorRunAttemptField = "attemptStartedAt"

const repositoryMonitorEventLabelField = "label"

func repositoryMonitorRunAttempt(run *store.MonitorRun) string {
	return run.StartedAt.UTC().Format(time.RFC3339Nano)
}

//nolint:gocyclo // One flat table keeps every reason-to-clause mapping reviewable in one place.
func repositoryMonitorEventPolicy(monitor *corev1alpha1.RepositoryMonitor, itemKind string, metadata map[string]any) string {
	if monitor == nil {
		return ""
	}
	reason, _ := metadata[eventReasonField].(string)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	spec := monitor.Spec
	if ciState, _ := metadata["ciState"].(string); ciState == reason && spec.Review.RequireGreenCI {
		return "spec.review.requireGreenCI=true"
	}
	if actionKind, ok := strings.CutPrefix(reason, repositoryMonitorMissingAgentReasonPrefix); ok {
		return repositoryMonitorAgentPolicy(actionKind)
	}
	switch reason {
	case repositoryMonitorRepairDisabledReason:
		return "spec.repair.enabled=false"
	case repositoryMonitorMissingRepairerAgentReason:
		return "spec.agents.repairer"
	case repositoryMonitorForkPRNotWritableReason:
		if !spec.Repair.AllowForkPullRequests {
			return "spec.repair.allowForkPullRequests=false"
		}
	case repositoryMonitorRepairPRBudgetReason:
		return fmt.Sprintf("spec.repair.maxRepairsPerPR=%d", repositoryMonitorMaxRepairsPerPR(spec))
	case "repair_head_budget_exhausted":
		return fmt.Sprintf("spec.repair.maxRepairsPerHead=%d", repositoryMonitorMaxRepairsPerHead(spec))
	case repositoryMonitorValidationRetryExhaustedReason:
		return fmt.Sprintf("spec.repair.maxValidationRetries=%d", repositoryMonitorMaxValidationRetries(spec))
	case repositoryMonitorRepairSkipLabelActorNotPermitted:
		return repositoryMonitorRepairLabelActorPolicy(spec, metadata)
	case repositoryMonitorSkipReasonDraft, repositoryMonitorPublishSkipDraftPR:
		return "spec.targets.pullRequests.includeDrafts=false"
	case repositoryMonitorSkipReasonBlockedLabel:
		guard := repositoryMonitorBlockedLabel(spec, repositoryMonitorEventLabels(metadata))
		if guard != "" && repositoryMonitorMatchingLabel(spec.Policy.ProtectedLabels, []string{guard}) != "" {
			return "spec.policy.protectedLabels"
		}
		return "spec.policy.pauseLabels"
	case repositoryMonitorSkipReasonOverLimit:
		if itemKind == repositoryMonitorIssueKind {
			return fmt.Sprintf("spec.targets.issues.maxPerRun=%d", repositoryMonitorMaxIssuesPerRun(spec))
		}
		return fmt.Sprintf("spec.targets.pullRequests.maxPerRun=%d", repositoryMonitorMaxPullRequestsPerRun(spec))
	case repositoryMonitorSkipReasonSettling:
		return "spec.repair.settle"
	case repositoryMonitorSkipReasonTriggerOpen:
		return "spec.review.trigger=open"
	case repositoryMonitorSkipReasonReviewBackoff:
		base, _ := repositoryMonitorReviewFailedAttemptBackoffBounds(spec)
		return fmt.Sprintf("spec.review.failedAttemptBackoff=%s", base)
	case repositoryMonitorSkipReasonReviewFailedRepeatedly:
		return fmt.Sprintf("spec.review.maxFailedAttempts=%d", repositoryMonitorReviewMaxFailedAttempts(spec))
	case repositoryMonitorSkipReasonNotIncluded:
		return "spec.targets.pullRequests.includeLabels"
	case repositoryMonitorSkipReasonAuthorNotIncluded:
		return "spec.targets.pullRequests.authors"
	case repositoryMonitorSkipReasonRequesterNotAuthorized:
		return "spec.review.requesters"
	case repositoryMonitorSkipReasonCIOnly:
		return "spec.repair.ciOnlyLabels"
	case repositoryMonitorSkipReasonExcluded:
		return "spec.targets.issues.excludeLabels"
	case repositoryMonitorSkipReasonMissingLabel:
		return "spec.targets.issues.includeLabels"
	case repositoryMonitorIssuePhaseDisabledReason:
		actionKind, _ := metadata[repositoryMonitorEventActionKindKey].(string)
		return repositoryMonitorIssuePhasePolicy(actionKind)
	case repositoryMonitorImplementationAttemptBudget:
		return fmt.Sprintf("spec.issueWorkflow.implementation.maxAttemptsPerIssue=%d", repositoryMonitorImplementationMaxAttemptsPerIssue(monitor))
	case repositoryMonitorImplementationActiveBudget:
		return fmt.Sprintf("spec.issueWorkflow.implementation.maxActive=%d", repositoryMonitorImplementationMaxActive(monitor))
	case repositoryMonitorReviewMaxRoundsReason:
		if spec.Review.MaxRounds != nil {
			return fmt.Sprintf("spec.review.maxRounds=%d", *spec.Review.MaxRounds)
		}
	case repositoryMonitorPatchPathDenied:
		return repositoryMonitorRepositoryControlPathsPolicy
	case repositoryMonitorPatchPathNotAllowed:
		return "spec.issueWorkflow.implementation.allowedPaths"
	case repositoryMonitorPublishSkipDisabled:
		return "spec.review.publish.enabled=false"
	case repositoryMonitorPublishSkipExhaustivePassPending:
		return "spec.review.exhaustive=true"
	case repositoryMonitorPublishSkipVerdictNotConfigured:
		verdict, _ := metadata[eventVerdictField].(string)
		return repositoryMonitorPublishVerdictPolicy(verdict)
	case repositoryMonitorPublishSkipSecuritySensitiveNotPublic:
		return "spec.review.publish.postSecuritySensitive=false"
	}
	return ""
}

func repositoryMonitorPublishVerdictPolicy(verdict string) string {
	switch strings.TrimSpace(verdict) {
	case repositoryMonitorReviewVerdictPassed:
		return "spec.review.publish.postPassed=false"
	case repositoryMonitorReviewVerdictNeedsChanges:
		return "spec.review.publish.postNeedsChanges=false"
	case repositoryMonitorReviewVerdictNeedsHuman:
		return "spec.review.publish.postNeedsHuman=false"
	default:
		return ""
	}
}

func repositoryMonitorAgentPolicy(actionKind string) string {
	switch actionKind {
	case repositoryMonitorIssueActionTriage:
		return "spec.agents.triager"
	case repositoryMonitorIssueActionResearch:
		return "spec.agents.researcher"
	case repositoryMonitorIssueActionPlan, repositoryMonitorIssueActionDecompose:
		return "spec.agents.planner"
	case repositoryMonitorIssueActionImplementation:
		return "spec.agents.implementer"
	default:
		return ""
	}
}

func repositoryMonitorIssuePhasePolicy(actionKind string) string {
	switch actionKind {
	case repositoryMonitorIssueActionTriage:
		return "spec.issueWorkflow.triage.enabled=false"
	case repositoryMonitorIssueActionResearch:
		return "spec.issueWorkflow.research.enabled=false"
	case repositoryMonitorIssueActionPlan, repositoryMonitorIssueActionDecompose:
		return "spec.issueWorkflow.planning.enabled=false"
	case repositoryMonitorIssueActionImplementation:
		return "spec.issueWorkflow.implementation.enabled=false"
	default:
		return ""
	}
}

func repositoryMonitorEventLabels(metadata map[string]any) []string {
	var out []string
	switch labels := metadata[objectLabelsField].(type) {
	case []string:
		out = append(out, labels...)
	case []any:
		for _, label := range labels {
			if value, ok := label.(string); ok {
				out = append(out, value)
			}
		}
	}
	if label, ok := metadata[repositoryMonitorEventLabelField].(string); ok && label != "" {
		out = append(out, label)
	}
	return out
}

func repositoryMonitorMaxRepairsPerPR(spec corev1alpha1.RepositoryMonitorSpec) int {
	if spec.Repair.MaxRepairsPerPR != nil {
		return int(*spec.Repair.MaxRepairsPerPR)
	}
	return 5
}

func repositoryMonitorMaxRepairsPerHead(spec corev1alpha1.RepositoryMonitorSpec) int {
	if spec.Repair.MaxRepairsPerHead != nil {
		return int(*spec.Repair.MaxRepairsPerHead)
	}
	return 2
}

func repositoryMonitorMaxValidationRetries(spec corev1alpha1.RepositoryMonitorSpec) int {
	if spec.Repair.MaxValidationRetries != nil {
		return int(*spec.Repair.MaxValidationRetries)
	}
	return 2
}

func repositoryMonitorRepairRefusalMetadata(reason string, actor repositoryMonitorRepairActorDecision, metadata map[string]any) map[string]any {
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata[eventReasonField] = reason
	if permission := strings.TrimSpace(actor.permission); permission != "" {
		metadata[repositoryMonitorEventPermissionField] = permission
	}
	if actor.requesterRefused {
		metadata["requesterRefused"] = true
	}
	return metadata
}

func repositoryMonitorRepairLabelActorPolicy(spec corev1alpha1.RepositoryMonitorSpec, metadata map[string]any) string {
	permission, _ := metadata[repositoryMonitorEventPermissionField].(string)
	if permission = strings.ToLower(strings.TrimSpace(permission)); permission != "" {
		if !repositoryMonitorRepairActorPermissionMeetsMinimum(spec, permission) {
			return "spec.triggers.github.labels.requireActorPermission=" + repositoryMonitorRequiredActorPermission(spec)
		}
		if !repositoryMonitorRepairActorPermissionAllowed(spec, permission) {
			return "spec.policy.allowedRepositoryPermissions"
		}
	}
	if metadata["requesterRefused"] == true {
		return "spec.review.requesters"
	}
	return ""
}

func repositoryMonitorRequiredActorPermission(spec corev1alpha1.RepositoryMonitorSpec) string {
	if permission := strings.ToLower(strings.TrimSpace(spec.Triggers.GitHub.Labels.RequireActorPermission)); permission != "" {
		return permission
	}
	return githubPermissionWrite
}

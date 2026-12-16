package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repairFailureClassPreflightBranchClaim      = "preflight_branch_claim"
	repairFailureClassPreflightBudgetExhausted  = "preflight_budget_exhausted"
	repairFailureClassPreflightPermissionDenied = "preflight_permission_denied"
	repairFailureClassPreflightPathPolicy       = "preflight_path_policy"
	repairFailureClassRepairBackoff             = "repair_backoff"
	repairFailureClassRepairParked              = "repair_failed_repeatedly"

	repositoryMonitorRepairHeadBudgetReason        = "repair_head_budget_exhausted"
	repositoryMonitorForkPRRepairNotWritable       = "fork_pr_repair_not_writable"
	repositoryMonitorForkPRMaintainerEditsDisabled = "fork_pr_maintainer_edits_disabled"
	repositoryMonitorEventFieldFailureClass        = "failureClass"

	repositoryMonitorRepairInfrastructureFailureEvent = "repair_task_infrastructure_failure"

	repositoryMonitorRepairDefaultMaxRetryableFailures      = 3
	repositoryMonitorRepairDefaultMaxInfrastructureFailures = 6
	repositoryMonitorRepairDefaultBaseBackoff               = time.Minute
	repositoryMonitorRepairDefaultMaxBackoff                = time.Hour
)

type repositoryMonitorPreflightResult struct {
	Allowed      bool
	FailureClass string
	Reason       string
	Detail       string
	Retryable    bool
	NextRetryAt  time.Time
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairPreflight(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	monitoredRepo string,
	pr repositoryMonitorPullRequest,
	item *store.MonitorItem,
	command *store.CommandEvent,
	currentJobID, intent string,
	now time.Time,
) (repositoryMonitorPreflightResult, int, int, error) {
	if monitor == nil || !monitor.Spec.Repair.Enabled {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPermissionDenied,
			Reason:       "repair_disabled",
			Detail:       "repository monitor repair is disabled",
			Retryable:    false,
		}, 0, 0, nil
	}
	if intent != repositoryMonitorCommandIntentUpdateBranch &&
		(monitor.Spec.Agents.Repairer == nil || strings.TrimSpace(monitor.Spec.Agents.Repairer.Name) == "") {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPermissionDenied,
			Reason:       "missing_repairer_agent",
			Detail:       "spec.agents.repairer is not configured",
			Retryable:    false,
		}, 0, 0, nil
	}

	if res := repositoryMonitorPreflightCheckBranchClaim(monitor, monitoredRepo, pr, item); !res.Allowed {
		return res, 0, 0, nil
	}

	reason, repairCountPR, repairCountHead, err := r.repositoryMonitorRepairPolicy(ctx, monitor, monitoredRepo, pr, currentJobID, intent)
	if err != nil {
		return repositoryMonitorPreflightResult{}, 0, 0, err
	}
	if reason != "" {
		return repositoryMonitorPreflightResultForPolicyReason(reason), repairCountPR, repairCountHead, nil
	}

	if res, err := r.repositoryMonitorPreflightCheckFailureBackoff(ctx, monitor, pr, command, currentJobID, now); err != nil {
		return repositoryMonitorPreflightResult{}, repairCountPR, repairCountHead, err
	} else if !res.Allowed {
		return res, repairCountPR, repairCountHead, nil
	}

	if res, err := r.repositoryMonitorPreflightCheckPathScope(ctx, monitor, pr, item, intent); err != nil {
		return repositoryMonitorPreflightResult{}, repairCountPR, repairCountHead, err
	} else if !res.Allowed {
		return res, repairCountPR, repairCountHead, nil
	}

	return repositoryMonitorPreflightResult{Allowed: true}, repairCountPR, repairCountHead, nil
}

func repositoryMonitorPreflightCheckBranchClaim(
	monitor *corev1alpha1.RepositoryMonitor,
	monitoredRepo string,
	pr repositoryMonitorPullRequest,
	item *store.MonitorItem,
) repositoryMonitorPreflightResult {
	if pr.Merged {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "pr_already_merged",
			Detail:       "pull request is already merged",
		}
	}
	if state := strings.TrimSpace(pr.State); state != "" && !strings.EqualFold(state, repositoryMonitorItemStateOpen) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "pr_not_open",
			Detail:       fmt.Sprintf("pull request state is %q", state),
		}
	}
	if strings.TrimSpace(pr.HeadSHA) == "" {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "missing_head_sha",
			Detail:       "pull request head SHA is missing",
		}
	}
	if strings.TrimSpace(pr.HeadBranch) == "" {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "missing_head_branch",
			Detail:       "pull request head branch is missing",
		}
	}
	if item != nil && strings.TrimSpace(item.HeadSHA) != "" &&
		strings.TrimSpace(item.HeadSHA) != strings.TrimSpace(pr.HeadSHA) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "stale_head_sha",
			Detail:       fmt.Sprintf("requested head %s does not match current item head %s", pr.HeadSHA, item.HeadSHA),
		}
	}
	if _, reason := repositoryMonitorRepairRepository(monitor, monitoredRepo, pr); reason != "" {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       reason,
			Detail:       fmt.Sprintf("head repository is not writable for repair: %s", reason),
		}
	}
	if strings.EqualFold(strings.TrimSpace(pr.HeadRepo), strings.TrimSpace(monitoredRepo)) &&
		strings.TrimSpace(pr.BaseBranch) != "" &&
		strings.TrimSpace(pr.HeadBranch) == strings.TrimSpace(pr.BaseBranch) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       "head_matches_base_branch",
			Detail:       fmt.Sprintf("head branch %q matches base branch", pr.HeadBranch),
		}
	}
	return repositoryMonitorPreflightResult{Allowed: true}
}

func repositoryMonitorPreflightResultForPolicyReason(reason string) repositoryMonitorPreflightResult {
	switch reason {
	case repositoryMonitorRepairPRBudgetReason, repositoryMonitorRepairHeadBudgetReason:
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBudgetExhausted,
			Reason:       reason,
			Detail:       fmt.Sprintf("repair budget exhausted (%s)", reason),
		}
	case repositoryMonitorForkPRRepairNotWritable, repositoryMonitorForkPRMaintainerEditsDisabled:
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightBranchClaim,
			Reason:       reason,
			Detail:       fmt.Sprintf("branch not writable (%s)", reason),
		}
	default:
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPermissionDenied,
			Reason:       reason,
			Detail:       fmt.Sprintf("repair policy blocked (%s)", reason),
		}
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorPreflightCheckPathScope(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	pr repositoryMonitorPullRequest,
	item *store.MonitorItem,
	intent string,
) (repositoryMonitorPreflightResult, error) {
	if intent == repositoryMonitorCommandIntentUpdateBranch || monitor == nil {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	if intent != repositoryMonitorCommandIntentFix || item == nil || strings.TrimSpace(item.LastReviewID) == "" || r.Store == nil {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	review, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return repositoryMonitorPreflightResult{Allowed: true}, nil
		}
		return repositoryMonitorPreflightResult{}, err
	}
	if review == nil || review.MonitorName != monitor.Name || review.Number != pr.Number || strings.TrimSpace(review.HeadSHA) != strings.TrimSpace(pr.HeadSHA) {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	findings, err := repositoryMonitorReviewFindingsFromRecord(review)
	if err != nil {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	openFindings := repositoryMonitorOpenFindings(findings)
	if len(openFindings) == 0 {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	fileScoped := 0
	deniedControl := 0
	disallowed := 0
	for _, f := range openFindings {
		path := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(f.File), "\\", "/"), "./")
		if path == "" {
			return repositoryMonitorPreflightResult{Allowed: true}, nil
		}
		fileScoped++
		if repositoryMonitorPathIsControlPath(path) {
			deniedControl++
			continue
		}
		if !repositoryMonitorImplementationPathAllowed(monitor, path) {
			disallowed++
		}
	}
	if fileScoped > 0 && deniedControl+disallowed == fileScoped {
		reason := repositoryMonitorPatchPathNotAllowed
		detail := "all open review findings target paths outside allowedPaths"
		if deniedControl > 0 && disallowed == 0 {
			reason = repositoryMonitorPatchPathDenied
			detail = "all open review findings target denied repository control paths"
		}
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPathPolicy,
			Reason:       reason,
			Detail:       detail,
		}, nil
	}
	return repositoryMonitorPreflightResult{Allowed: true}, nil
}

func repositoryMonitorPathIsControlPath(path string) bool {
	lower := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(path), "\\", "/"), "./"))
	return strings.HasPrefix(lower, ".github/workflows/") ||
		strings.HasPrefix(lower, "config/rbac/") ||
		(strings.HasPrefix(lower, "charts/") && strings.Contains(lower, "secret"))
}

func repositoryMonitorCommandClearsRepairPark(command *store.CommandEvent) bool {
	if command == nil {
		return false
	}
	if strings.TrimSpace(command.Source) == "" || command.Source == repositoryMonitorControllerPolicySource {
		return false
	}
	switch command.Intent {
	case repositoryMonitorCommandIntentFix, repositoryMonitorCommandIntentFixCI, repositoryMonitorCommandIntentUpdateBranch:
		return true
	default:
		return false
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorPreflightCheckFailureBackoff(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	pr repositoryMonitorPullRequest,
	command *store.CommandEvent,
	currentJobID string,
	now time.Time,
) (repositoryMonitorPreflightResult, error) {
	if r == nil || r.Store == nil || monitor == nil || strings.TrimSpace(pr.HeadSHA) == "" {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	explicit := repositoryMonitorCommandClearsRepairPark(command)
	if now.IsZero() {
		now = time.Now()
	}
	jobs, err := r.listRepositoryMonitorRepairJobsForPR(ctx, monitor, pr.Number)
	if err != nil {
		return repositoryMonitorPreflightResult{}, err
	}
	if len(jobs) == 0 {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	if unknownAt := repositoryMonitorLatestUnknownRepairOutcome(jobs, currentJobID); !unknownAt.IsZero() {
		resetAt, err := r.repositoryMonitorRepairFailureResetAt(ctx, monitor, pr.Number, "")
		if err != nil {
			return repositoryMonitorPreflightResult{}, err
		}
		if explicit && command.CreatedAt.After(resetAt) {
			resetAt = command.CreatedAt
		}
		if !resetAt.After(unknownAt) {
			return repositoryMonitorPreflightResult{
				FailureClass: repairbudget.ExecutionOutcomeUnknownReason,
				Reason:       repairbudget.ExecutionOutcomeUnknownReason,
				Detail:       "repair execution outcome is unknown; reconcile its effects before sending an explicit repair command",
			}, nil
		}
	}
	if explicit {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	resetAt, err := r.repositoryMonitorRepairFailureResetAt(ctx, monitor, pr.Number, pr.HeadSHA)
	if err != nil {
		return repositoryMonitorPreflightResult{}, err
	}
	state := repositoryMonitorRepairFailureStateFromJobs(monitor.Spec, jobs, pr.HeadSHA, currentJobID, resetAt)
	if state.parked() {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassRepairParked,
			Reason:       repairFailureClassRepairParked,
			Detail:       state.parkedDetail(pr.HeadSHA),
			Retryable:    false,
		}, nil
	}
	if state.backingOff(now) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassRepairBackoff,
			Reason:       repairFailureClassRepairBackoff,
			Detail:       fmt.Sprintf("repair backing off after %d failure(s); next retry at %s", state.totalFailures(), state.NextAttemptAt.UTC().Format(time.RFC3339)),
			Retryable:    true,
			NextRetryAt:  state.NextAttemptAt,
		}, nil
	}
	return repositoryMonitorPreflightResult{Allowed: true}, nil
}

func repositoryMonitorLatestUnknownRepairOutcome(jobs []store.RepairJob, currentJobID string) time.Time {
	var latest time.Time
	for index := range jobs {
		job := &jobs[index]
		if job.ID == currentJobID || job.Phase != repositoryMonitorRepairPhaseFailed || job.LastError != repairbudget.ExecutionOutcomeUnknownReason {
			continue
		}
		if settledAt := repositoryMonitorRepairJobSettledAt(job); settledAt.After(latest) {
			latest = settledAt
		}
	}
	return latest
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairFailureResetAt(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	prNumber int64,
	headSHA string,
) (time.Time, error) {
	var resetAt time.Time
	for _, status := range []string{repositoryMonitorCommandAccepted, repositoryMonitorCommandProcessed, repositoryMonitorCommandCompleted} {
		for _, intent := range []string{repositoryMonitorCommandIntentFix, repositoryMonitorCommandIntentFixCI, repositoryMonitorCommandIntentUpdateBranch} {
			cursor := ""
			for {
				commands, next, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{
					Namespace:   monitor.Namespace,
					MonitorName: monitor.Name,
					Kind:        repositoryMonitorPullRequestKind,
					Number:      prNumber,
					Intent:      intent,
					Status:      status,
					Limit:       200,
					Cursor:      cursor,
				})
				if err != nil {
					return time.Time{}, err
				}
				for i := range commands {
					cmd := &commands[i]
					if !repositoryMonitorCommandClearsRepairPark(cmd) {
						continue
					}
					if headSHA != "" && strings.TrimSpace(cmd.HeadSHA) != "" && strings.TrimSpace(cmd.HeadSHA) != strings.TrimSpace(headSHA) {
						continue
					}
					if cmd.CreatedAt.After(resetAt) {
						resetAt = cmd.CreatedAt
					}
				}
				if next == "" || len(commands) == 0 {
					break
				}
				cursor = next
			}
		}
	}
	return resetAt, nil
}

func (r *RepositoryMonitorReconciler) listRepositoryMonitorRepairJobsForPR(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	prNumber int64,
) ([]store.RepairJob, error) {
	var matched []store.RepairJob
	cursor := ""
	for {
		jobs, next, err := r.Store.ListRepairJobs(ctx, store.RepairJobFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			PRNumber:    prNumber,
			Limit:       200,
			Cursor:      cursor,
		})
		if err != nil {
			return nil, err
		}
		matched = append(matched, jobs...)
		if next == "" {
			return matched, nil
		}
		cursor = next
	}
}

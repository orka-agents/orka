package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repairFailureClassPreflightBranchClaim      = "preflight_branch_claim"
	repairFailureClassPreflightBudgetExhausted  = "preflight_budget_exhausted"
	repairFailureClassPreflightPermissionDenied = "preflight_permission_denied"
	repairFailureClassPreflightPathPolicy       = "preflight_path_policy"
	repairFailureClassTransientProvider         = "transient_provider"
	repairFailureClassDeterministicValidation   = "deterministic_validation"
	repairFailureClassPromptExecution           = "prompt_execution"
	repairFailureClassRepairBackoff             = "repair_backoff"
	repairFailureClassRepairParked              = "repair_failed_repeatedly"

	repositoryMonitorRepairHeadBudgetReason            = "repair_head_budget_exhausted"
	repositoryMonitorForkPRRepairNotWritable           = "fork_pr_repair_not_writable"
	repositoryMonitorForkPRMaintainerEditsDisabled     = "fork_pr_maintainer_edits_disabled"
	repositoryMonitorFieldReadCredentialRef            = "spec.readCredentialRef"
	repositoryMonitorFieldPublicationReadCredentialRef = "spec.publicationReadCredentialRef"
	repositoryMonitorFieldPublicationCredentialRef     = "spec.publicationCredentialRef"
	repositoryMonitorFieldForgeCredentialRef           = "spec.forgeCredentialRef"
	repositoryMonitorEventFieldFailureClass            = "failureClass"

	repositoryMonitorRepairDefaultMaxRetryableFailures = 3
	repositoryMonitorRepairDefaultBaseBackoff          = time.Minute
	repositoryMonitorRepairDefaultMaxBackoff           = time.Hour
)

type repositoryMonitorPreflightResult struct {
	Allowed      bool
	FailureClass string
	Reason       string
	Detail       string
	Retryable    bool
	NextRetryAt  time.Time
}

type repositoryMonitorRepairFailureClassification struct {
	Class     string
	Reason    string
	Retryable bool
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

	if res, err := r.repositoryMonitorPreflightCheckCredentials(ctx, monitor, intent); err != nil {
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
	if maxFiles := monitor.Spec.IssueWorkflow.Implementation.MaxChangedFiles; maxFiles != nil && *maxFiles > 0 && pr.ChangedFiles > int(*maxFiles) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPathPolicy,
			Reason:       "repair_changed_file_limit_exceeded",
			Detail:       fmt.Sprintf("pull request changes %d files which exceeds configured limit %d", pr.ChangedFiles, *maxFiles),
		}, nil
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
			continue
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

func (r *RepositoryMonitorReconciler) repositoryMonitorPreflightCheckCredentials(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	intent string,
) (repositoryMonitorPreflightResult, error) {
	if intent == repositoryMonitorCommandIntentUpdateBranch {
		if localObjectReferenceName(monitor.Spec.ForgeCredentialRef) == "" {
			return repositoryMonitorPreflightResult{
				Allowed:      false,
				FailureClass: repairFailureClassPreflightPermissionDenied,
				Reason:       "missing_forge_credential",
				Detail:       "spec.forgeCredentialRef is required for update_branch",
			}, nil
		}
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	refs, err := repositoryMonitorCredentialRefsForWrite(monitor)
	if err != nil {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassPreflightPermissionDenied,
			Reason:       "invalid_write_credentials",
			Detail:       err.Error(),
		}, nil
	}
	if r == nil || r.Client == nil {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
	required := []struct {
		field string
		ref   *corev1.LocalObjectReference
	}{
		{field: repositoryMonitorFieldReadCredentialRef, ref: refs.read},
		{field: repositoryMonitorFieldPublicationReadCredentialRef, ref: refs.publicationRead},
		{field: repositoryMonitorFieldPublicationCredentialRef, ref: refs.publication},
		{field: repositoryMonitorFieldForgeCredentialRef, ref: refs.forge},
	}
	for _, cred := range required {
		name := localObjectReferenceName(cred.ref)
		var secret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: monitor.Namespace}, &secret); err != nil {
			if apierrors.IsNotFound(err) {
				return repositoryMonitorPreflightResult{
					Allowed:      false,
					FailureClass: repairFailureClassPreflightPermissionDenied,
					Reason:       "credential_secret_not_found",
					Detail:       fmt.Sprintf("%s %q not found in namespace %q", cred.field, name, monitor.Namespace),
				}, nil
			}
			return repositoryMonitorPreflightResult{}, err
		}
		if !repositoryMonitorGitSecretHasToken(&secret) {
			return repositoryMonitorPreflightResult{
				Allowed:      false,
				FailureClass: repairFailureClassPreflightPermissionDenied,
				Reason:       "credential_secret_invalid",
				Detail:       fmt.Sprintf("%s %q is missing a non-empty token key", cred.field, name),
			}, nil
		}
	}
	if signingName := localObjectReferenceName(refs.commitSigning); signingName != "" {
		var secret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Name: signingName, Namespace: monitor.Namespace}, &secret); err != nil {
			if apierrors.IsNotFound(err) {
				return repositoryMonitorPreflightResult{
					Allowed:      false,
					FailureClass: repairFailureClassPreflightPermissionDenied,
					Reason:       "signing_credential_not_found",
					Detail:       fmt.Sprintf("spec.commit.signingCredentialRef %q not found in namespace %q", signingName, monitor.Namespace),
				}, nil
			}
			return repositoryMonitorPreflightResult{}, err
		}
		if _, err := repositoryMonitorSigningKeySecretKey(&secret); err != nil {
			return repositoryMonitorPreflightResult{
				Allowed:      false,
				FailureClass: repairFailureClassPreflightPermissionDenied,
				Reason:       "signing_credential_invalid",
				Detail:       fmt.Sprintf("spec.commit.signingCredentialRef %q is invalid", signingName),
			}, nil
		}
	}
	return repositoryMonitorPreflightResult{Allowed: true}, nil
}

func classifyRepositoryMonitorRepairTaskFailure(task *corev1alpha1.Task, fallbackReason string) repositoryMonitorRepairFailureClassification {
	if task == nil {
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassPromptExecution,
			Reason:    firstNonEmptyString(strings.TrimSpace(fallbackReason), "repair_task_failed"),
			Retryable: true,
		}
	}

	if reason, _ := repairbudget.ClassifyPreStartFailure(task.Status); reason != "" {
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassDeterministicValidation,
			Reason:    reason,
			Retryable: false,
		}
	}

	if pathReason := repositoryMonitorWorkspacePathRejectionReason(task); pathReason != "" {
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassPreflightPathPolicy,
			Reason:    pathReason,
			Retryable: false,
		}
	}

	if d := task.Status.Delivery; d != nil {
		deliveryReason := strings.TrimSpace(string(d.Reason))
		deliveryMsg := strings.ToLower(strings.TrimSpace(d.Message))
		switch {
		case deliveryReason == acpWorkspaceValidationFailedReason:
			return repositoryMonitorRepairFailureClassification{
				Class:     repairFailureClassDeterministicValidation,
				Reason:    "workspace_validation_failed",
				Retryable: false,
			}
		case d.State == corev1alpha1.TaskDeliveryStateDeliveryConflict ||
			strings.Contains(deliveryMsg, "expected remote sha") ||
			strings.Contains(deliveryMsg, "non-fast-forward") ||
			strings.Contains(deliveryMsg, "fetch first") ||
			strings.Contains(deliveryMsg, "branch claim"):
			return repositoryMonitorRepairFailureClassification{
				Class:     repairFailureClassPreflightBranchClaim,
				Reason:    "branch_delivery_conflict",
				Retryable: false,
			}
		case d.State == corev1alpha1.TaskDeliveryStateCredentialBlocked ||
			strings.Contains(deliveryMsg, "permission denied") ||
			strings.Contains(deliveryMsg, "403") ||
			strings.Contains(deliveryMsg, "401") ||
			strings.Contains(deliveryMsg, "unauthorized") ||
			strings.Contains(deliveryMsg, "forbidden"):
			return repositoryMonitorRepairFailureClassification{
				Class:     repairFailureClassPreflightPermissionDenied,
				Reason:    "delivery_permission_denied",
				Retryable: false,
			}
		}
	}

	execReason := ""
	execMsg := ""
	if task.Status.Execution != nil {
		execReason = strings.TrimSpace(string(task.Status.Execution.Reason))
		execMsg = strings.TrimSpace(task.Status.Execution.Message)
	}
	combinedLower := strings.ToLower(strings.Join([]string{
		execReason,
		execMsg,
		strings.TrimSpace(task.Status.Message),
		strings.TrimSpace(fallbackReason),
	}, " "))

	for _, marker := range []string{
		"rate limit", "rate_limit", "429", "too many requests",
		repositoryMonitorReviewContextErrorTimeout, "deadline exceeded", "temporarily unavailable",
		"502", "503", "504", "connection refused", "connection reset",
		"eof", "overloaded", "capacity", "upstream", "provider unavailable",
	} {
		if strings.Contains(combinedLower, marker) {
			return repositoryMonitorRepairFailureClassification{
				Class:     repairFailureClassTransientProvider,
				Reason:    repairFailureClassTransientProvider,
				Retryable: true,
			}
		}
	}

	for _, marker := range []string{
		"permission denied", "unauthorized", "forbidden",
		"authentication failed", "invalid credentials", "bad credentials",
		"401", "403",
	} {
		if strings.Contains(combinedLower, marker) {
			return repositoryMonitorRepairFailureClassification{
				Class:     repairFailureClassPreflightPermissionDenied,
				Reason:    repairFailureClassPreflightPermissionDenied,
				Retryable: false,
			}
		}
	}

	switch execReason {
	case "InvalidRuntimeProfile", "InvalidWorkspace", "PolicyDenied", "ValidationFailed":
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassDeterministicValidation,
			Reason:    repairFailureClassDeterministicValidation,
			Retryable: false,
		}
	}

	if execReason == "PromptFailed" || strings.Contains(combinedLower, "prompt failed") {
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassPromptExecution,
			Reason:    repairFailureClassPromptExecution,
			Retryable: true,
		}
	}

	if task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		return repositoryMonitorRepairFailureClassification{
			Class:     repairFailureClassDeterministicValidation,
			Reason:    "repair_task_cancelled",
			Retryable: false,
		}
	}

	return repositoryMonitorRepairFailureClassification{
		Class:     repairFailureClassPromptExecution,
		Reason:    firstNonEmptyString(strings.TrimSpace(fallbackReason), repairFailureClassPromptExecution),
		Retryable: true,
	}
}

func formatRepositoryMonitorRepairLastError(c repositoryMonitorRepairFailureClassification) string {
	class := strings.TrimSpace(c.Class)
	reason := strings.TrimSpace(c.Reason)
	if class == "" {
		return reason
	}
	if reason == "" || reason == class {
		return class
	}
	return class + ":" + reason
}

func parseRepositoryMonitorRepairFailureClass(lastError string) string {
	lastError = strings.TrimSpace(lastError)
	if lastError == "" {
		return ""
	}
	prefix, _, _ := strings.Cut(lastError, ":")
	switch prefix {
	case repairFailureClassPreflightBranchClaim,
		repairFailureClassPreflightBudgetExhausted,
		repairFailureClassPreflightPermissionDenied,
		repairFailureClassPreflightPathPolicy,
		repairFailureClassTransientProvider,
		repairFailureClassDeterministicValidation,
		repairFailureClassPromptExecution,
		repairFailureClassRepairBackoff,
		repairFailureClassRepairParked:
		return prefix
	}
	switch lastError {
	case repositoryMonitorPatchPathDenied, repositoryMonitorPatchPathNotAllowed:
		return repairFailureClassPreflightPathPolicy
	case repairbudget.PreStartFailureReason:
		return repairFailureClassDeterministicValidation
	case repositoryMonitorRepairPRBudgetReason, repositoryMonitorRepairHeadBudgetReason:
		return repairFailureClassPreflightBudgetExhausted
	case repositoryMonitorForkPRRepairNotWritable, repositoryMonitorForkPRMaintainerEditsDisabled:
		return repairFailureClassPreflightBranchClaim
	default:
		return ""
	}
}

func repositoryMonitorRepairFailureClassRetryable(class string) bool {
	switch strings.TrimSpace(class) {
	case repairFailureClassTransientProvider, repairFailureClassPromptExecution:
		return true
	case repairFailureClassPreflightBranchClaim,
		repairFailureClassPreflightBudgetExhausted,
		repairFailureClassPreflightPermissionDenied,
		repairFailureClassPreflightPathPolicy,
		repairFailureClassDeterministicValidation,
		repairFailureClassRepairParked:
		return false
	default:
		return false
	}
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
	if repositoryMonitorCommandClearsRepairPark(command) {
		return repositoryMonitorPreflightResult{Allowed: true}, nil
	}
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
	resetAt, err := r.repositoryMonitorRepairFailureResetAt(ctx, monitor, pr.Number, pr.HeadSHA)
	if err != nil {
		return repositoryMonitorPreflightResult{}, err
	}
	state := repositoryMonitorRepairFailureStateFromJobs(monitor.Spec, jobs, pr.HeadSHA, currentJobID, resetAt)
	if state.DeterministicClass != "" {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: state.DeterministicClass,
			Reason:       state.DeterministicReason,
			Detail:       fmt.Sprintf("previous repair on head %s failed deterministically (%s); refusing blind retry", pr.HeadSHA, state.DeterministicClass),
			Retryable:    false,
		}, nil
	}
	if state.parked() {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassRepairParked,
			Reason:       repairFailureClassRepairParked,
			Detail:       fmt.Sprintf("repairs parked after %d consecutive failures on head %s; push a new commit or send an explicit repair command to retry", state.ConsecutiveFailures, pr.HeadSHA),
			Retryable:    false,
		}, nil
	}
	if state.backingOff(now) {
		return repositoryMonitorPreflightResult{
			Allowed:      false,
			FailureClass: repairFailureClassRepairBackoff,
			Reason:       repairFailureClassRepairBackoff,
			Detail:       fmt.Sprintf("repair backing off after %d failure(s); next retry at %s", state.ConsecutiveFailures, state.NextAttemptAt.UTC().Format(time.RFC3339)),
			Retryable:    true,
			NextRetryAt:  state.NextAttemptAt,
		}, nil
	}
	return repositoryMonitorPreflightResult{Allowed: true}, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairFailureResetAt(
	ctx context.Context,
	monitor *corev1alpha1.RepositoryMonitor,
	prNumber int64,
	headSHA string,
) (time.Time, error) {
	var resetAt time.Time
	for _, status := range []string{repositoryMonitorCommandAccepted, repositoryMonitorCommandProcessed, repositoryMonitorCommandCompleted} {
		commands, _, err := r.Store.ListCommandEvents(ctx, store.CommandEventFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			Kind:        repositoryMonitorPullRequestKind,
			Number:      prNumber,
			Status:      status,
			Limit:       repositoryMonitorReviewResetCommandLookup,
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

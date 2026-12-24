package api

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorCommandReasonPermission = "actor_permission_not_allowed"
	repositoryMonitorCommandReasonGuardLabel = "guard_label"
	repositoryMonitorCommandReasonRequester  = "comment_requester_not_admitted"

	repositoryMonitorCommentRequestersPolicy = "spec.triggers.github.comments.requesters"
	repositoryMonitorCommandErrorRequester   = "comment author is not admitted by " + repositoryMonitorCommentRequestersPolicy

	repositoryMonitorCommandReasonTargetNotOpen        = "target_not_open"
	repositoryMonitorCommandReasonIssueTargetsDisabled = "issue_targets_disabled"
	repositoryMonitorCommandReasonExcludedLabel        = "target_excluded_label"
	repositoryMonitorCommandReasonMissingLabel         = "target_missing_required_label"
	repositoryMonitorCommandReasonPRTargetsDisabled    = "pull_request_targets_disabled"
	repositoryMonitorCommandReasonDraftPR              = "target_draft"
	repositoryMonitorCommandReasonOtherBaseBranch      = "target_base_branch_not_monitored"

	repositoryMonitorWebhookEventActor = "github-webhook"

	repositoryMonitorEventSenderField   = "sender"
	repositoryMonitorEventSourceField   = "source"
	repositoryMonitorEventDeliveryField = "delivery"
	repositoryMonitorEventIntentField   = "intent"

	repositoryMonitorReadOnlyCommandPermissionPolicy = "builtin:read-only-command-permission"
)

func (h *Handlers) recordRepositoryMonitorCommandDecision(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, labels []string) error {
	if monitor == nil || command == nil || h.repositoryMonitorStore == nil {
		return nil
	}
	var eventType, reason, policy, outcome string
	switch command.Status {
	case githubCommandStatusAccepted, githubCommandStatusProcessed, githubCommandStatusCompleted:
		eventType, outcome = store.RepositoryMonitorEventCommandAccepted, "accepted"
	case githubCommandStatusRejected:
		eventType, outcome = store.RepositoryMonitorEventCommandRejected, "rejected"
		switch command.Error {
		case store.RepositoryMonitorCommandRecordingInterrupted:
			reason = store.RepositoryMonitorCommandRecordingInterruptedReason
		case repositoryMonitorCommandErrorRequester:
			reason = repositoryMonitorCommandReasonRequester
			policy = repositoryMonitorCommentRequestersPolicy
		default:
			reason = repositoryMonitorCommandReasonPermission
			policy = repositoryMonitorCommandPermissionPolicy(monitor, command)
		}
	case githubCommandStatusBlocked:
		eventType, outcome = store.RepositoryMonitorEventCommandBlocked, "blocked"
		reason = repositoryMonitorCommandReasonGuardLabel
		policy = repositoryMonitorGuardLabelPolicy(monitor, labels)
	default:
		return nil
	}
	event, err := store.NewRepositoryMonitorCommandDecision(command, eventType, outcome, reason, policy)
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, h.repositoryMonitorStore, event)
}

func (h *Handlers) commitRepositoryMonitorCommentDecision(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent) error {
	if command.Source == githubCommandEventSourceComment {
		if err := h.recordRepositoryMonitorCommandDecision(ctx, monitor, command, nil); err != nil {
			return err
		}
	}
	return h.repositoryMonitorStore.UpdateCommandEvent(ctx, command)
}

func repositoryMonitorCommandPermissionPolicy(monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent) string {
	if command.Source != githubCommandEventSourceComment {
		return repositoryMonitorPermissionPolicy(monitor, command.Permission, command.Intent)
	}
	minimum := strings.ToLower(strings.TrimSpace(monitor.Spec.Triggers.GitHub.Comments.RequireActorPermission))
	if minimum == "" {
		minimum = githubPermissionMaintain
	}
	if !repositoryMonitorPermissionInList(strings.ToLower(strings.TrimSpace(command.Permission)), repositoryMonitorPermissionsAtLeast(minimum)) {
		return "spec.triggers.github.comments.requireActorPermission=" + minimum
	}
	return "spec.policy.allowedRepositoryPermissions"
}

func repositoryMonitorPermissionPolicy(monitor *corev1alpha1.RepositoryMonitor, permission, intent string) string {
	readOnly := repositoryMonitorReadOnlyCommandIntent(intent) && (strings.TrimSpace(intent) != githubActionReview || !monitor.Spec.Review.Publish.Enabled)
	if readOnly {
		return repositoryMonitorReadOnlyCommandPermissionPolicy
	}
	minimum := strings.ToLower(strings.TrimSpace(monitor.Spec.Triggers.GitHub.Labels.RequireActorPermission))
	if minimum == "" {
		minimum = githubPermissionWrite
	}
	if !repositoryMonitorPermissionInList(strings.ToLower(strings.TrimSpace(permission)), repositoryMonitorPermissionsAtLeast(minimum)) {
		return "spec.triggers.github.labels.requireActorPermission=" + minimum
	}
	return "spec.policy.allowedRepositoryPermissions"
}

func repositoryMonitorGuardLabelPolicy(monitor *corev1alpha1.RepositoryMonitor, labels []string) string {
	guard := repositoryMonitorCommandGuardLabel(monitor, labels)
	if guard == "" {
		return ""
	}
	if repositoryMonitorWebhookMatchingLabel(monitor.Spec.Policy.ProtectedLabels, []string{guard}) != "" {
		return "spec.policy.protectedLabels"
	}
	return "spec.policy.pauseLabels"
}

func (h *Handlers) recordRepositoryMonitorOutOfScopeLabelCommand(c fiber.Ctx, monitor *corev1alpha1.RepositoryMonitor, payload githubLabelWebhookPayload, target githubLabelTarget, intent, delivery string) error {
	reason, policy := repositoryMonitorLabelCommandScopeRejection(monitor, payload.Repository, target, intent)
	if reason == "" {
		return nil
	}
	label := strings.ToLower(strings.TrimSpace(payload.Label.Name))
	itemSHA := strings.TrimSpace(target.HeadSHA)
	if target.Kind == repositoryMonitorTargetKindIssue {
		itemSHA = githubIssueSnapshotDigest(monitor, target)
	}
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID:               store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, target.Kind, int64(target.Number), "", store.RepositoryMonitorEventCommandRejected, delivery, label),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		ItemKind:         target.Kind,
		ItemNumber:       int64(target.Number),
		ItemSHA:          itemSHA,
		EventType:        store.RepositoryMonitorEventCommandRejected,
		Actor:            repositoryMonitorWebhookEventActor,
		Summary:          fmt.Sprintf("Label command %s on %s #%d not run: %s", label, strings.ReplaceAll(target.Kind, "_", " "), target.Number, reason),
		Metadata: map[string]any{
			store.RepositoryMonitorEventReasonField: reason,
			repositoryMonitorEventIntentField:       intent,
			repositoryMonitorEventSourceField:       githubCommandEventSourceLabel,
			repositoryMonitorEventSenderField:       payload.Sender.Login,
			repositoryMonitorEventDeliveryField:     delivery,
			apiFieldLabel:                           label,
		},
		Policy: policy,
	})
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to encode repository monitor command rejection: %v", err))
	}
	if err := store.RecordRepositoryMonitorEvent(c.Context(), h.repositoryMonitorStore, event); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to record repository monitor command rejection: %v", err))
	}
	return nil
}

func repositoryMonitorLabelCommandScopeRejection(monitor *corev1alpha1.RepositoryMonitor, repo githubWebhookRepository, target githubLabelTarget, intent string) (string, string) {
	if monitor == nil || repositoryMonitorWebhookSuspended(monitor) || !monitor.Spec.Triggers.GitHub.Labels.Enabled {
		return "", ""
	}
	owner, repository, err := parseRepositoryMonitorGitHubURL(monitor.Spec.RepoURL)
	if err != nil || !strings.EqualFold(strings.TrimSpace(repo.FullName), owner+"/"+repository) {
		return "", ""
	}
	if repositoryMonitorAcceptsLabelCommand(monitor, repo, target, intent) || (!target.IsPR && target.Kind != repositoryMonitorTargetKindIssue) {
		return "", ""
	}
	if target.IsPR {
		return repositoryMonitorPullRequestLabelCommandScopeRejection(monitor, target, intent)
	}
	if !repositoryMonitorControlCommandIntent(intent) && strings.TrimSpace(target.State) != "" && !strings.EqualFold(strings.TrimSpace(target.State), "open") {
		return repositoryMonitorCommandReasonTargetNotOpen, ""
	}
	issues := monitor.Spec.Targets.Issues
	if !issues.Enabled {
		return repositoryMonitorCommandReasonIssueTargetsDisabled, "spec.targets.issues.enabled=false"
	}
	if repositoryMonitorWebhookMatchingLabel(issues.ExcludeLabels, target.Labels) != "" {
		return repositoryMonitorCommandReasonExcludedLabel, "spec.targets.issues.excludeLabels"
	}
	if len(issues.IncludeLabels) > 0 && repositoryMonitorWebhookMatchingLabel(issues.IncludeLabels, target.Labels) == "" {
		return repositoryMonitorCommandReasonMissingLabel, "spec.targets.issues.includeLabels"
	}
	return "", ""
}

func repositoryMonitorPullRequestLabelCommandScopeRejection(monitor *corev1alpha1.RepositoryMonitor, target githubLabelTarget, intent string) (string, string) {
	if !repositoryMonitorPullRequestsEnabled(monitor.Spec) {
		return repositoryMonitorCommandReasonPRTargetsDisabled, "spec.targets.pullRequests.enabled=false"
	}
	if intent == commandIntentStop {
		return "", ""
	}
	if strings.TrimSpace(target.State) != "" && !strings.EqualFold(strings.TrimSpace(target.State), "open") {
		return repositoryMonitorCommandReasonTargetNotOpen, ""
	}
	if target.Draft && !monitor.Spec.Targets.PullRequests.IncludeDrafts {
		return repositoryMonitorCommandReasonDraftPR, "spec.targets.pullRequests.includeDrafts=false"
	}
	if include := monitor.Spec.Targets.PullRequests.IncludeLabels; len(include) > 0 &&
		repositoryMonitorWebhookMatchingLabel(slices.Concat(include, monitor.Spec.Repair.IncludeLabels, monitor.Spec.Repair.CIOnlyLabels), target.Labels) == "" {
		return repositoryMonitorCommandReasonMissingLabel, "spec.targets.pullRequests.includeLabels"
	}
	if target.BaseBranch != "" && strings.TrimSpace(target.BaseBranch) != effectiveRepositoryMonitorBranch(monitor) {
		return repositoryMonitorCommandReasonOtherBaseBranch, "spec.branch"
	}
	return "", ""
}

func (h *Handlers) repositoryMonitorLabelCommandScopeRejected(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, target githubLabelTarget, label, delivery string) (bool, error) {
	id := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, target.Kind, int64(target.Number), "", store.RepositoryMonitorEventCommandRejected, delivery, strings.ToLower(strings.TrimSpace(label)))
	events, _, err := h.repositoryMonitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: id, Limit: 1})
	if err != nil {
		return false, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to inspect repository monitor command rejection: %v", err))
	}
	return len(events) > 0, nil
}

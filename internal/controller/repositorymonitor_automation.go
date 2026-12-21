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

const repositoryMonitorCommandAccepted = "accepted"
const repositoryMonitorControllerActor = "orka-controller"
const repositoryMonitorControllerPolicySource = "controller_policy"

const repositoryMonitorWorkflowPollInterval = 30 * time.Second

const (
	repositoryMonitorRunTriggerWorkflow  = "workflow"
	repositoryMonitorExhaustiveRunPrefix = "exhaustive-"
)

const repositoryMonitorEventRepairRefused = "repair_refused"

func (r *RepositoryMonitorReconciler) repositoryMonitorAutomaticRepairID(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, monitoredRepo string, pr repositoryMonitorPullRequest, intent string) (string, string, error) {
	reason, prCount, headCount, err := r.repositoryMonitorRepairPolicy(ctx, monitor, monitoredRepo, pr, "", intent)
	if err != nil || reason != "" {
		return reason, "", err
	}
	key, err := r.repositoryMonitorAutomaticRepairKey(ctx, monitor, pr, intent, prCount, headCount)
	if err != nil {
		return "", "", err
	}
	infrastructureFailures, err := r.repositoryMonitorInfrastructureFailedRepairs(ctx, monitor, pr)
	if err != nil {
		return "", "", err
	}
	if infrastructureFailures > 0 {
		key += fmt.Sprintf("|infrastructure=%d", infrastructureFailures)
	}
	return "", "policy-" + repositoryMonitorShortHash(key), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorInfrastructureFailedRepairs(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (int, error) {
	jobs, err := r.listRepositoryMonitorRepairJobsForPR(ctx, monitor, pr.Number)
	if err != nil {
		return 0, err
	}
	failed := 0
	for i := range jobs {
		job := &jobs[i]
		if job.Phase == repositoryMonitorRepairPhaseFailed && strings.TrimSpace(job.HeadSHA) == strings.TrimSpace(pr.HeadSHA) &&
			repairbudget.InfrastructureFailureClass(job.LastError) != "" {
			failed++
		}
	}
	return failed, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAutomaticRepairKey(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, intent string, prCount, headCount int) (string, error) {
	key := fmt.Sprintf("%s|%d|%d|%s|%s|%d|%d", monitor.UID, monitor.Generation, pr.Number, pr.HeadSHA, intent, prCount, headCount)
	if intent == repositoryMonitorCommandIntentUpdateBranch || r.Client == nil || monitor.Spec.Agents.Repairer == nil || strings.TrimSpace(monitor.Spec.Agents.Repairer.Name) == "" {
		return key, nil
	}
	agent, _, _, err := r.resolveRepositoryMonitorAgent(ctx, monitor, "repairer", monitor.Spec.Agents.Repairer)
	if err != nil {
		return "", err
	}
	if agent != nil {
		key += fmt.Sprintf("|%s|%d", agent.UID, agent.Generation)
	}
	return key, nil
}

func repositoryMonitorAutomaticRepairApplies(monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, item *store.MonitorItem) bool {
	if !monitor.Spec.Repair.Enabled || strings.TrimSpace(run.CommandEventID) != "" || pr.Draft || strings.TrimSpace(pr.HeadSHA) == "" || (run.TargetSHA != "" && run.TargetSHA != pr.HeadSHA) {
		return false
	}
	return repositoryMonitorBlockedLabel(monitor.Spec, pr.Labels) == "" && item.SkipReason != repositoryMonitorIssueSkipStoppedByCommand && item.LastVerdict != repositoryMonitorRunPhaseQueued
}

func (r *RepositoryMonitorReconciler) tryRepositoryMonitorAutomaticRepair(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, requestFresh bool) (bool, error) {
	if !repositoryMonitorAutomaticRepairApplies(monitor, run, pr, item) {
		return false, nil
	}
	full, ciOnly, labelled := repositoryMonitorPullRequestRepairScope(monitor.Spec, pr)
	if !full && !ciOnly {
		return false, nil
	}
	if _, reason := repositoryMonitorRepairRepository(monitor, owner+"/"+repo, pr); reason != "" {
		return false, nil
	}
	if item.RepairState == repositoryMonitorRepairPhaseQueued {
		return true, nil
	}
	reviewFirst, ciFirst, proceed, err := r.repositoryMonitorAutomaticRepairOrder(ctx, monitor, run, owner, repo, pr, item, full, labelled, requestFresh)
	if err != nil || !proceed {
		return false, err
	}
	intent, err := r.repositoryMonitorAutomaticRepairIntent(ctx, monitor, owner, repo, pr, item, full, reviewFirst, ciFirst)
	if err != nil || intent == "" {
		return false, err
	}
	if held, handled, err := r.holdUnsettledRepositoryMonitorRepair(ctx, monitor, run, pr, item, intent); err != nil || held {
		return handled, err
	}
	reason, id, err := r.repositoryMonitorAutomaticRepairID(ctx, monitor, owner+"/"+repo, pr, intent)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return r.refuseRepositoryMonitorAutomaticRepair(ctx, monitor, run, pr, item, reason, repositoryMonitorRepairActorDecision{})
	}
	command, err := r.Store.GetCommandEvent(ctx, monitor.Namespace, id)
	if errors.Is(err, store.ErrNotFound) {
		gate, err := r.repositoryMonitorPreflightCheckFailureBackoff(ctx, monitor, pr, nil, "", time.Now())
		if err != nil {
			return false, err
		}
		if !gate.Allowed {
			reason := firstNonEmptyString(gate.Reason, gate.FailureClass)
			if gate.NextRetryAt.IsZero() {
				return r.refuseRepositoryMonitorAutomaticRepair(ctx, monitor, run, pr, item, reason, repositoryMonitorRepairActorDecision{})
			}
			if _, err := r.refuseRepositoryMonitorAutomaticRepair(ctx, monitor, run, pr, item, reason, repositoryMonitorRepairActorDecision{}); err != nil {
				return false, err
			}
			return true, r.Store.UpsertMonitorItem(ctx, item)
		}
		if refusal, actor, err := r.repositoryMonitorLabelledRepairRefusal(ctx, monitor, owner, repo, pr, full, labelled); err != nil {
			return false, err
		} else if refusal != "" {
			return r.refuseRepositoryMonitorAutomaticRepair(ctx, monitor, run, pr, item, refusal, actor)
		}
		now := time.Now()
		command = &store.CommandEvent{ID: id, CommentID: id, DedupeKey: id, IdempotencyKey: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, MonitorGeneration: monitor.Generation, Repo: owner + "/" + repo, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, Source: repositoryMonitorControllerPolicySource, Author: repositoryMonitorControllerActor, Permission: "repository_repair_policy", Intent: intent, Command: intent, HeadSHA: pr.HeadSHA, Status: repositoryMonitorCommandAccepted, CreatedAt: now}
		if err := r.Store.CreateCommandEvent(ctx, command); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	if command.Status != repositoryMonitorCommandAccepted {
		return false, nil
	}
	if _, err := r.enqueueAcceptedRepositoryMonitorCommands(ctx, monitor); err != nil {
		return false, err
	}
	item.RepairState = repositoryMonitorRepairPhaseQueued
	return true, r.Store.UpsertMonitorItem(ctx, item)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAutomaticRepairOrder(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, full, labelled, requestFresh bool) (bool, bool, bool, error) {
	if full && requestFresh {
		refused, err := r.refuseRepairLabelBeforeRequestedReview(ctx, monitor, run, owner, repo, pr, item, labelled)
		if err != nil || refused || !monitor.Spec.Review.RequireGreenCI {
			return false, false, false, err
		}
		return true, true, true, nil
	}
	if !full || !labelled {
		return false, false, true, nil
	}
	fresh, err := r.repositoryMonitorReviewedHeadFresh(ctx, monitor, item, pr.HeadSHA)
	if err != nil {
		return false, false, false, err
	}
	if fresh {
		return true, false, true, nil
	}
	return true, true, monitor.Spec.Review.RequireGreenCI, nil
}

func (r *RepositoryMonitorReconciler) refuseRepairLabelBeforeRequestedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, labelled bool) (bool, error) {
	if !labelled {
		return false, nil
	}
	permitted, actor, err := r.repositoryMonitorRepairLabelActorPermitted(ctx, monitor, owner, repo, pr, repositoryMonitorRepairLabels(monitor.Spec, true), true)
	if err != nil || permitted {
		return false, err
	}
	_, err = r.refuseRepositoryMonitorAutomaticRepair(ctx, monitor, run, pr, item, repositoryMonitorRepairSkipLabelActorNotPermitted, actor)
	return true, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorLabelledRepairRefusal(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, full, labelled bool) (string, repositoryMonitorRepairActorDecision, error) {
	if !labelled {
		return "", repositoryMonitorRepairActorDecision{}, nil
	}
	permitted, actor, err := r.repositoryMonitorRepairLabelActorPermitted(ctx, monitor, owner, repo, pr, repositoryMonitorRepairLabels(monitor.Spec, full), full)
	if err != nil || permitted {
		return "", repositoryMonitorRepairActorDecision{}, err
	}
	return repositoryMonitorRepairSkipLabelActorNotPermitted, actor, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAutomaticRepairIntent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, full, reviewFirst, ciFirst bool) (string, error) {
	if pending, err := r.repositoryMonitorHeadExhaustivePassPending(ctx, monitor, pr); err != nil || pending {
		return "", err
	}
	if full && !ciFirst && pr.MergeableState == repositoryMonitorMergeableStateBehind {
		return repositoryMonitorCommandIntentUpdateBranch, nil
	}
	if monitor.Spec.Agents.Repairer == nil || strings.TrimSpace(monitor.Spec.Agents.Repairer.Name) == "" {
		return "", nil
	}
	if _, settling := repositoryMonitorSettleConfigFor(monitor); settling {
		return r.repositoryMonitorSettledRepairIntent(ctx, monitor, owner, repo, pr, item, full, ciFirst)
	}
	var externalErr error
	if reviewFirst && !ciFirst {
		fix, err := r.repositoryMonitorFixWorkPending(ctx, monitor, owner, repo, pr, item, full)
		if err != nil {
			externalErr = err
		} else if fix {
			return repositoryMonitorCommandIntentFix, nil
		}
	}
	broke, err := r.repositoryMonitorPullRequestBrokeCI(ctx, monitor, pr)
	if err != nil {
		return "", err
	}
	if broke {
		return repositoryMonitorCommandIntentFixCI, nil
	}
	if externalErr != nil {
		return "", externalErr
	}
	if reviewFirst {
		return "", nil
	}
	fix, err := r.repositoryMonitorFixWorkPending(ctx, monitor, owner, repo, pr, item, full)
	if err != nil || !fix {
		return "", err
	}
	return repositoryMonitorCommandIntentFix, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorFixWorkPending(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, full bool) (bool, error) {
	fix, err := r.repositoryMonitorReviewFindingsRepairable(ctx, monitor, pr, item, full)
	if err != nil || fix {
		return fix, err
	}
	if !full || !repositoryMonitorExternalCommentsEnabled(monitor) {
		return false, nil
	}
	threads, err := r.fetchRepositoryMonitorExternalReviewThreads(ctx, monitor, owner, repo, pr)
	if err != nil {
		return false, err
	}
	return len(threads) > 0, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewFindingsRepairable(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, item *store.MonitorItem, full bool) (bool, error) {
	if !full || item.LastVerdict != repositoryMonitorReviewVerdictNeedsChanges || item.LastReviewedHeadSHA != pr.HeadSHA || item.LastReviewID == "" {
		return false, nil
	}
	review, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if err != nil {
		return false, err
	}
	return review.HeadSHA == pr.HeadSHA && review.Repairable, nil
}

func (r *RepositoryMonitorReconciler) queueRepositoryMonitorWorkflowPoll(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) error {
	if repositoryMonitorSuspended(monitor) || !repositoryMonitorManagedWorkflow(monitor) || !repositoryMonitorPullRequestsEnabled(monitor.Spec) {
		return nil
	}
	items, _, err := r.Store.ListMonitorItems(ctx, store.MonitorItemFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, State: repositoryMonitorItemStateOpen, Limit: 1})
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	now := time.Now()
	for _, phase := range []string{repositoryMonitorRunPhaseQueued, repositoryMonitorRunPhaseRunning} {
		if _, found, err := r.firstLiveRepositoryMonitorRun(ctx, monitor, phase, false); err != nil || found {
			return err
		}
	}
	cursor := ""
	for {
		recent, next, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Limit: 200, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, run := range recent {
			if run.Phase == repositoryMonitorRunPhaseWaitingForSession {
				continue
			}
			dormant, err := store.MonitorRunIsDormantWakeup(ctx, r.Store, run, now)
			if err != nil {
				return err
			}
			if dormant {
				continue
			}
			if now.Sub(run.StartedAt) >= repositoryMonitorWorkflowPollInterval {
				next = ""
				break
			}
			switch strings.TrimSpace(run.TargetKind) {
			case "", repositoryMonitorPullRequestKind:
				return nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	id := "workflow-" + repositoryMonitorShortHash(fmt.Sprintf("%s|%d|%d", monitor.UID, monitor.Generation, now.Unix()/30))
	if err := r.Store.CreateMonitorRun(ctx, &store.MonitorRun{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: repositoryMonitorRunTriggerWorkflow, TargetKind: repositoryMonitorPullRequestKind, Phase: repositoryMonitorRunPhaseQueued, StartedAt: now}); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	return nil
}

func (r *RepositoryMonitorReconciler) queueRepositoryMonitorExhaustivePass(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) error {
	if repositoryMonitorSuspended(monitor) || repositoryMonitorManagedWorkflow(monitor) {
		return nil
	}
	id := repositoryMonitorExhaustiveRunPrefix + repositoryMonitorShortHash(monitor.Namespace+"/"+monitor.Name+"|"+record.ID)
	run := &store.MonitorRun{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: repositoryMonitorRunTriggerWorkflow, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: record.Number, TargetSHA: record.HeadSHA, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now()}
	if err := r.Store.CreateMonitorRun(ctx, run); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	return nil
}

func (r *RepositoryMonitorReconciler) refuseRepositoryMonitorAutomaticRepair(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, item *store.MonitorItem, reason string, actor repositoryMonitorRepairActorDecision) (bool, error) {
	item.RepairState = repositoryMonitorRepairPhaseFailed
	item.SkipReason = reason
	summary := fmt.Sprintf("Pull request #%d automatic repair refused: %s", pr.Number, reason)
	if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorEventRepairRefused, summary, repositoryMonitorRepairRefusalMetadata(reason, actor, nil)); err != nil {
		return false, err
	}
	if repositoryMonitorPullRequestReviewed(monitor.Spec, pr) {
		fresh, err := r.repositoryMonitorReviewedHeadFresh(ctx, monitor, item, pr.HeadSHA)
		if err != nil || !fresh {
			return false, err
		}
	}
	return true, r.Store.UpsertMonitorItem(ctx, item)
}

func repositoryMonitorManagedWorkflow(monitor *corev1alpha1.RepositoryMonitor) bool {
	return monitor.Spec.Review.Publish.Enabled || monitor.Spec.Repair.Enabled || repositoryMonitorIssueImplementationEnabled(monitor.Spec)
}

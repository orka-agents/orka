package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorLateRepairRequiresCurrentReview(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"passed", "partial", "stopped", "exhaustive", "requesters", "draft", "different branch", "base advanced",
		"reset", "newer push", "wrong PR", "missing record", "old review", "future review", "expired", "validation failed",
		"changed image", "validation passed", "held", "manual repair", "stale verdict", "no change", "missing base", "unreviewed",
	} {
		t.Run(mode, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("late")
			monitor.Spec.Repair.Enabled = true
			now := time.Now()
			job := store.RepairJob{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: 7, Phase: repositoryMonitorRepairPhaseSucceeded,
				Source: repositoryMonitorControllerPolicySource, Intent: repositoryMonitorCommandIntentFix,
				HeadSHA: strings.Repeat("a", 40), PushedSHA: strings.Repeat("b", 40), Branch: "feature",
				BaseSHA: strings.Repeat("c", 40), BaseBranch: "main", CreatedAt: now.Add(-time.Minute), CompletedAt: &now,
			}
			item := store.MonitorItem{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Number: job.PRNumber, Kind: repositoryMonitorPullRequestKind,
				State: repositoryMonitorItemStateOpen, HeadSHA: job.PushedSHA, HeadBranch: job.Branch, BaseBranch: job.BaseBranch, BaseSHA: job.BaseSHA,
				LastReviewID: "review", LastReviewedHeadSHA: job.PushedSHA, LastVerdict: repositoryMonitorReviewVerdictPassed,
			}
			record := store.ReviewRecord{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: item.Kind, Number: item.Number,
				ID: item.LastReviewID, TaskNamespace: monitor.Namespace, TaskName: "checked", HeadSHA: item.HeadSHA, Verdict: item.LastVerdict,
				CreatedAt: now.Add(-time.Second), ValidationStatus: repositoryMonitorValidationStatusNotRun,
			}
			alterLateReview(mode, monitor, &job, &item, &record)
			want := mode == "passed" || mode == "partial" || mode == "validation passed"
			got := repositoryMonitorReviewOnRepairPush(monitor, &job, &item) && repositoryMonitorRepairReviewCurrent(monitor, &job, &item, &record)
			require.Equal(t, want, got)
		})
	}
}

func alterLateReview(mode string, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, item *store.MonitorItem, record *store.ReviewRecord) {
	switch mode {
	case "partial":
		item.LastVerdict, record.Verdict = repositoryMonitorReviewVerdictNeedsChanges, repositoryMonitorReviewVerdictNeedsChanges
	case "stopped":
		item.SkipReason = repositoryMonitorIssueSkipStoppedByCommand
	case "exhaustive":
		monitor.Spec.Review.Exhaustive = true
	case "requesters":
		monitor.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{}
	case "draft":
		item.Draft = true
	case "different branch":
		item.HeadBranch = "other"
	case "base advanced":
		item.BaseSHA = strings.Repeat("d", 40)
	case "reset":
		item.HeadSHA = job.HeadSHA
	case "newer push":
		item.HeadSHA = strings.Repeat("d", 40)
	case "wrong PR":
		record.Number++
	case "missing record":
		item.LastReviewID = ""
	case "old review":
		record.CreatedAt = job.CreatedAt
	case "future review":
		record.CreatedAt = job.CompletedAt.Add(time.Second)
	case "expired":
		monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Second}
	case "validation failed":
		record.ValidationStatus = repositoryMonitorValidationStatusFailed
	case "changed image":
		monitor.Spec.Validation.Image = "new-image"
	case "validation passed":
		monitor.Spec.Validation.Image, record.ValidationImage, record.ValidationStatus = "validator", "validator", repositoryMonitorValidationStatusPassed
	case "held":
		item.SkipReason = repositoryMonitorSkipReasonBlockedLabel
	case "manual repair":
		job.Source = "comment"
	case "stale verdict":
		record.Verdict = repositoryMonitorReviewVerdictStale
	case "no change":
		job.HeadSHA = job.PushedSHA
	case "missing base":
		job.BaseSHA, item.BaseSHA = "", ""
	case "unreviewed":
		item.LastReviewedHeadSHA = job.HeadSHA
	}
}

func TestRepositoryMonitorLateRepairRequiresMatchingLaunch(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"rescan", "rescan added", "rescan copied", "rescan modified", "rescan wrong head", "rescan truncated", "rescan missing flag", "workflow", "schedule", "manual", "different UID", "reviewer changed", "prompt edited", "wrong owner", "deleted",
		"different author", "other comparison", "new generation", "wrong delta", "wrong base at review", "truncated",
		"cancelled", "missing receipt", "newer repair", "concurrent stop",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newRepositoryMonitorReviewContextAdoptionFixture(t)
			r, monitor, run := f.reconciler, f.monitor, f.run
			monitor.Spec.Repair.Enabled = true
			pr := repositoryMonitorPullRequest{Number: 7, HeadRepo: repositoryMonitorReviewContextTestRepo, HeadBranch: "feature", BaseBranch: "main",
				Author: "contributor", HeadSHA: strings.Repeat("b", 40), BaseSHA: strings.Repeat("c", 40), State: repositoryMonitorItemStateOpen}
			job := store.RepairJob{MonitorName: monitor.Name, MonitorNamespace: monitor.Namespace, PRNumber: pr.Number, Repo: pr.HeadRepo, Branch: pr.HeadBranch,
				Intent: repositoryMonitorCommandIntentFix, Source: repositoryMonitorControllerPolicySource, HeadSHA: strings.Repeat("a", 40),
				BaseSHA: pr.BaseSHA, BaseBranch: pr.BaseBranch, PushedSHA: pr.HeadSHA, CreatedAt: time.Now().Add(-time.Minute), Phase: repositoryMonitorRepairPhaseSucceeded}
			command := &store.CommandEvent{ID: "fix", MonitorName: monitor.Name, MonitorNamespace: monitor.Namespace, Number: pr.Number, Repo: pr.HeadRepo, Kind: repositoryMonitorPullRequestKind,
				MonitorGeneration: monitor.Generation, HeadSHA: job.HeadSHA, Source: job.Source, Intent: job.Intent}
			require.NoError(t, r.Store.CreateCommandEvent(ctx, command))
			run.Phase, run.Trigger = repositoryMonitorRunPhaseSucceeded, repositoryMonitorRunTriggerWorkflow
			if mode == "schedule" || mode == "manual" {
				run.Trigger = mode
			}
			require.NoError(t, r.Store.CreateMonitorRun(ctx, run))
			_, _, err := r.selectRepositoryMonitorReviewRun(ctx, monitor, run, job.Repo, pr, nil)
			require.NoError(t, err)
			name := repositoryMonitorReviewTaskName(monitor, run, pr)
			task := repositoryMonitorReviewIngestTestTask(name, monitor.Name, pr.Number, pr.HeadSHA)
			task.Annotations[labels.AnnotationMonitorRunID] = run.ID
			task.UID = "original"
			task.Annotations[labels.AnnotationAgentReadOnly] = booleanTrueValue
			auth := repositoryMonitorReviewTaskAuthorization(monitor, "orka-agents", "orka", pr)
			task.Spec.AgentRef, task.Spec.Workspace = auth.AgentRef, auth.Workspace
			task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: repositoryMonitorReviewAllowedTools(monitor)}
			full := newRepositoryMonitorReviewContext("orka-agents", "orka", pr)
			if mode == "wrong base at review" {
				full.BaseSHA = job.HeadSHA
			}
			switch mode {
			case "rescan added", "rescan copied", "rescan modified":
				full = repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, []repositoryMonitorPullRequestFileResponse{{Filename: "file.go", Status: strings.TrimPrefix(mode, "rescan "), Additions: 1}})
			}
			full.Truncated.Bytes = mode == "rescan truncated"
			task.Spec.Prompt = "review\n" + renderRepositoryMonitorReviewContext(full) + "\n"
			if strings.HasPrefix(mode, "rescan") {
				prior := &store.ReviewRecord{ID: "prior", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: job.HeadSHA}
				if mode == "rescan wrong head" {
					prior.HeadSHA = pr.BaseSHA
				}
				require.NoError(t, r.Store.CreateReviewRecord(ctx, prior))
				task.Annotations[repositoryMonitorAnnotationReviewMode] = repositoryMonitorReviewModeFull
				task.Annotations[repositoryMonitorAnnotationReviewBase] = prior.ID
				task.Spec.Prompt += renderRepositoryMonitorReviewPlanLine(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull, Base: prior, Rescan: mode != "rescan missing flag"}) + "\n"
			} else {
				setRepositoryMonitorTestReviewPlan(task, repositoryMonitorReviewModeIncremental, "prior")
				delta := newRepositoryMonitorReviewContext("orka-agents", "orka", pr)
				delta.Truncated.Files = mode == "truncated"
				delta.BaseSHA = job.HeadSHA
				if mode == "wrong delta" {
					delta.BaseSHA = pr.BaseSHA
				}
				task.Spec.Prompt += "\n" + renderRepositoryMonitorReviewDelta(delta) + "\n"
			}
			require.NoError(t, r.Create(ctx, task))
			if mode != "missing receipt" {
				require.NoError(t, r.recordRepositoryMonitorReviewLaunch(ctx, monitor, run, pr, name, true, task))
			}
			item := repositoryMonitorItemFromPullRequest(monitor, pr, nil)
			item.LastReviewID, item.LastReviewedHeadSHA, item.LastVerdict = repositoryMonitorReviewRecordID(task), pr.HeadSHA, repositoryMonitorReviewVerdictPassed
			require.NoError(t, r.Store.CreateReviewRecord(ctx, &store.ReviewRecord{
				ID: item.LastReviewID, MonitorName: monitor.Name, MonitorNamespace: monitor.Namespace, Number: pr.Number, Kind: item.Kind,
				TaskNamespace: monitor.Namespace, TaskName: task.Name, HeadSHA: pr.HeadSHA, Verdict: item.LastVerdict, ValidationStatus: repositoryMonitorValidationStatusNotRun,
			}))
			done := time.Now()
			job.CompletedAt = &done
			switch mode {
			case "different UID", "deleted", "reviewer changed", "prompt edited", "wrong owner":
				changeRepositoryMonitorRecordedReview(t, r, monitor, task, mode)
			case "cancelled":
				task.Status.Phase = corev1alpha1.TaskPhaseCancelled
				require.NoError(t, r.Update(ctx, task))
			case "different author":
				item.Author = "someone-else"
			case "other comparison":
				item.BaseSHA, job.BaseSHA = strings.Repeat("d", 40), strings.Repeat("d", 40)
			case "new generation":
				monitor.Generation++
			case "newer repair":
				item.RepairState = repositoryMonitorRepairPhaseQueued
			}
			require.True(t, repositoryMonitorReviewOnRepairPush(monitor, &job, item))
			require.NoError(t, r.Store.UpsertMonitorItem(ctx, item))
			currentItem := func() *store.MonitorItem {
				current, readErr := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, item.Kind, item.ItemKey)
				require.NoError(t, readErr)
				return current
			}
			persisted := currentItem()
			if mode == "concurrent stop" {
				item.SkipReason = repositoryMonitorIssueSkipStoppedByCommand
				require.NoError(t, r.Store.UpsertMonitorItem(ctx, item))
			}
			require.NoError(t, r.applyRepositoryMonitorRepairPush(ctx, monitor, &job, command.ID, persisted))
			after := currentItem()
			switch mode {
			case "concurrent stop":
				require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, after.SkipReason)
				require.Empty(t, after.RepairState)
			case "newer repair":
				require.Equal(t, repositoryMonitorRepairPhaseQueued, after.RepairState)
				require.Equal(t, pr.HeadSHA, after.LastReviewedHeadSHA)
			case "workflow", "schedule", "rescan", "rescan added", "rescan copied":
				require.Equal(t, repositoryMonitorRepairPhaseSucceeded, after.RepairState)
				require.Equal(t, pr.HeadSHA, after.LastReviewedHeadSHA)
				require.Equal(t, item.LastReviewID, after.LastReviewID)
			default:
				require.Equal(t, repositoryMonitorRepairPhaseSucceeded, after.RepairState)
				require.Empty(t, after.LastReviewedHeadSHA)
				require.Empty(t, after.LastVerdict)
			}
		})
	}
}

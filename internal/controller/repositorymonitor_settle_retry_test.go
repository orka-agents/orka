package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorDormantWakeupDoesNotHideALaterQueuedRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-retry", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	if err := env.store.UpsertMonitorItem(ctx, env.item); err != nil {
		t.Fatal(err)
	}
	for _, run := range []*store.MonitorRun{
		{ID: "settle-dormant", Trigger: repositoryMonitorRunTriggerSettle, StartedAt: time.Now().Add(30 * time.Minute)},
		{ID: "retry-later", Trigger: "manual", StartedAt: time.Now().Add(40 * time.Minute)},
	} {
		run.MonitorNamespace, run.MonitorName, run.TargetKind, run.TargetNumber, run.Phase = "default", env.monitor.Name, repositoryMonitorPullRequestKind, 41, repositoryMonitorRunPhaseQueued
		if run.ID == "retry-later" {
			run.TargetKind = repositoryMonitorIssueKind
		}
		if err := env.store.CreateMonitorRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	active, err := env.reconciler.activeMonitorRunExists(ctx, env.monitor)
	if err != nil || !active {
		t.Fatalf("activeMonitorRunExists() = %t err=%v, want the queued retry to count as active", active, err)
	}
	if err := env.reconciler.queueRepositoryMonitorWorkflowPoll(ctx, env.monitor); err != nil {
		t.Fatal(err)
	}
	if runs := env.wakeups(t); len(runs) != 2 {
		t.Fatalf("queued runs = %+v, want no poll queued while the retry is queued", runs)
	}
	processed, requeueAfter, err := env.reconciler.processNextQueuedMonitorRun(ctx, env.monitor, "orka-agents", "orka")
	if err != nil || processed != nil || requeueAfter < 35*time.Minute {
		t.Fatalf("processNextQueuedMonitorRun() = %+v, %s, %v, want to wait for the retry's own delay", processed, requeueAfter, err)
	}
}

func TestRepositoryMonitorSchedulePreservesOrdinaryRunWakeup(t *testing.T) {
	for _, phase := range []string{repositoryMonitorRunPhaseQueued, repositoryMonitorRunPhaseRunning} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			env := newSettleTestEnv(t, "ordinary-run-wait", nil, false)
			env.monitor.Spec.Schedule = "@every 1h"
			schedule, err := ParseRepositoryMonitorSchedule(env.monitor)
			require.NoError(t, err)
			start := time.Now()
			if phase == repositoryMonitorRunPhaseQueued {
				start = start.Add(time.Hour)
			}
			require.NoError(t, env.store.CreateMonitorRun(ctx, &store.MonitorRun{
				ID: "ordinary-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name,
				Trigger: "manual", Phase: phase, StartedAt: start,
			}))
			state := repositoryMonitorReconcileState{owner: "orka-agents", repository: "orka", schedule: schedule}
			result, err := env.reconciler.reconcileRepositoryMonitorRuns(ctx, env.monitor, state)
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, 20*time.Minute)
			scheduled, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{
				Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Trigger: "schedule",
			})
			require.NoError(t, err)
			require.Empty(t, scheduled)
		})
	}
}

func TestRepositoryMonitorSettlePrefersForcePushTimeOverCommitDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-force-push", settleTestSpec(time.Minute, 0, 45*time.Minute), false)
	now := time.Now()
	env.github.set(func(g *settleTestGitHub) {
		g.noSuites = true
		g.timeline = []map[string]any{
			{"event": "head_ref_force_pushed", "commit_id": settleTestHead, "created_at": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339)},
			{"event": "committed", "sha": settleTestHead, "committer": map[string]any{"date": now.Add(-10 * time.Second).UTC().Format(time.RFC3339)}},
		}
	})
	state, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
	if err != nil || !state.settled {
		t.Fatalf("state = %+v err=%v, want the force-push time to win over a newer commit date", state, err)
	}
}

func TestRepositoryMonitorSettleRefreshesRememberedPushTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-ttl", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-3 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	if _, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr); err != nil {
		t.Fatal(err)
	}
	env.reconciler.settlePushedMu.Lock()
	for key, remembered := range env.reconciler.settlePushed {
		remembered.at = time.Now().Add(-time.Hour)
		env.reconciler.settlePushed[key] = remembered
	}
	env.reconciler.settlePushedMu.Unlock()
	if _, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr); err != nil {
		t.Fatal(err)
	}
	env.github.set(func(g *settleTestGitHub) {
		if calls := g.calls["/commits/"+settleTestHead+"/check-suites"]; calls != 2 {
			t.Errorf("check-suites read %d times, want a refresh once the remembered push time expired", calls)
		}
	})
}

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorSuspendedOrDisabledMonitorRetiresSettleWakeups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(*settleTestEnv)
	}{
		{name: "suspended", mutate: func(e *settleTestEnv) { e.monitor.Spec.Suspend = new(true) }},
		{name: "settle turned off", mutate: func(e *settleTestEnv) { e.monitor.Spec.Repair.Settle = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newSettleTestEnv(t, "settle-retire", settleTestSpec(time.Minute, time.Minute, time.Hour), true)
			run := &store.MonitorRun{ID: "settle-queued", MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: repositoryMonitorRunTriggerSettle, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Second)}
			if err := env.store.CreateMonitorRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			env.github.set(func(g *settleTestGitHub) {
				g.checks = []settleTestCheck{{"build", "completed", "failure"}}
			})
			tt.mutate(env)
			processed, requeueAfter, err := env.reconciler.processNextQueuedMonitorRun(ctx, env.monitor, "orka-agents", "orka")
			if err != nil || processed != nil || requeueAfter != 0 {
				t.Fatalf("processNextQueuedMonitorRun() = %+v, %s, %v", processed, requeueAfter, err)
			}
			done, err := env.store.GetMonitorRun(ctx, "default", run.ID)
			if err != nil || done.Phase != repositoryMonitorRunPhaseSucceeded || done.CompletedAt == nil {
				t.Fatalf("wake-up run = %+v err=%v, want it retired without being processed", done, err)
			}
			if commands := env.commands(t); len(commands) != 0 {
				t.Fatalf("a retired wake-up queued repairs: %+v", commands)
			}
		})
	}
}

func TestRepositoryMonitorSettleDoesNotWaitForReviewersOnCIOnlyPullRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-ci-only-bots", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.monitor.Spec.Repair.CIOnlyLabels = []string{"orka:fix-ci"}
	env.pr.Labels = []string{"orka:fix-ci"}
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-3 * time.Minute)
		g.checks = []settleTestCheck{{"build", "completed", "failure"}}
	})
	state, enabled, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
	if err != nil || !enabled || !state.settled {
		t.Fatalf("state=%+v enabled=%t err=%v, want a CI-only head to settle without the review bots", state, enabled, err)
	}
}

func TestRepositoryMonitorReadinessWordingSurvivesSettleLookupFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-wording", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.suites5xx = true
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	if got := env.reconciler.repositoryMonitorCIWaitDescription(ctx, env.monitor, env.pr); got != "Waiting for repository CI to pass." {
		t.Fatalf("CI wait description = %q, want the default wording", got)
	}
	got, err := env.reconciler.repositoryMonitorAwaitingReviewDescription(ctx, env.monitor, env.pr, env.item)
	if err != nil || got != "Waiting for a clean review of this commit." {
		t.Fatalf("awaiting review description = %q err=%v, want the default wording", got, err)
	}
}

func TestRepositoryMonitorSettleRemembersPushTimeAcrossRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-remember", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-3 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	for range 3 {
		if _, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr); err != nil {
			t.Fatal(err)
		}
	}
	env.github.set(func(g *settleTestGitHub) {
		if calls := g.calls["/commits/"+settleTestHead+"/check-suites"]; calls != 1 {
			t.Errorf("check-suites read %d times over three runs, want the push time remembered after one", calls)
		}
	})
}

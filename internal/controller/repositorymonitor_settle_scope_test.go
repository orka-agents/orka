package controller

import (
	"context"
	"testing"
	"time"
)

func TestRepositoryMonitorSettleOnlyAppliesInsideRepairScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-scope", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.monitor.Spec.Repair.IncludeLabels = []string{"orka:fix"}
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-10 * time.Second)
	})
	if _, enabled, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr); err != nil || enabled {
		t.Fatalf("unlabelled pull request outside the repair scope: enabled=%t err=%v, want settling not to apply", enabled, err)
	}
	labelled := env.pr
	labelled.Labels = []string{"orka:fix"}
	state, enabled, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, labelled)
	if err != nil || !enabled || state.settled {
		t.Fatalf("labelled pull request: state=%+v enabled=%t err=%v, want it to be settling", state, enabled, err)
	}
}

func TestRepositoryMonitorSettleSkipsGitHubReadsOnceMaxWaitPassed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-cheap", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-50 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	state, enabled, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr)
	if err != nil || !enabled || !state.settled {
		t.Fatalf("state=%+v enabled=%t err=%v, want a settled head", state, enabled, err)
	}
	env.github.set(func(g *settleTestGitHub) {
		for _, path := range []string{"/commits/" + settleTestHead + "/check-runs", "/commits/" + settleTestHead + "/status", "/pulls/41/reviews"} {
			if g.calls[path] != 0 {
				t.Errorf("GitHub read %s %d times for a head past maxWait, want none", path, g.calls[path])
			}
		}
	})
}

func TestRepositoryMonitorReadinessKeepsTerminalReviewOutcomeWhileSettling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-terminal", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-5 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "in_progress", ""}}
	})
	env.item.LastReviewedHeadSHA = settleTestHead
	env.item.LastVerdict = repositoryMonitorReviewVerdictFailed
	state, description, err := env.reconciler.repositoryMonitorReadyOutcome(ctx, env.monitor, env.pr, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if state != repositoryMonitorStatusFailure || description != repositoryMonitorReviewOutcomeDescription(repositoryMonitorReviewVerdictFailed) {
		t.Fatalf("readiness = %s %q, want the failed review outcome to stand while the head settles", state, description)
	}
}

func TestRepositoryMonitorCIStatusPendingStaysOutOfRepairEvidenceWithoutSettle(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-evidence", nil, false)
	env.github.set(func(g *settleTestGitHub) {
		g.checks = []settleTestCheck{{"build", "completed", "failure"}}
		g.statuses = []string{"pending"}
	})
	ci, err := env.reconciler.repositoryMonitorCheckCI(context.Background(), env.monitor, settleTestHead)
	if err != nil {
		t.Fatal(err)
	}
	if len(ci.pending) != 0 || len(ci.statusPending) != 1 {
		t.Fatalf("ci = %+v, want pending commit statuses kept apart from pending check runs", ci)
	}
}

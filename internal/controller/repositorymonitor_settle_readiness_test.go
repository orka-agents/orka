package controller

import (
	"context"
	"testing"
	"time"
)

func TestRepositoryMonitorReadinessNamesWhatSettlingWaitsFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-readiness-text", settleTestSpec(time.Minute, 10*time.Minute, 45*time.Minute), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-5 * time.Minute)
		g.checks = []settleTestCheck{{"a", "queued", ""}, {"b", "in_progress", ""}, {"c", "queued", ""}}
	})
	state, description, err := env.reconciler.repositoryMonitorReadyOutcome(ctx, env.monitor, env.pr, env.item)
	if err != nil {
		t.Fatal(err)
	}
	if state != repositoryMonitorStatusPending || description != "Waiting for 3 checks and 1 reviewer" {
		t.Fatalf("readiness = %s %q, want pending naming 3 checks and 1 reviewer", state, description)
	}
}

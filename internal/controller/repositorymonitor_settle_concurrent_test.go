package controller

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestRepositoryMonitorSettleCacheIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	env := newSettleTestEnv(t, "settle-concurrent", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	env.github.set(func(g *settleTestGitHub) {
		g.pushedAt = time.Now().Add(-3 * time.Minute)
		g.checks = []settleTestCheck{{"tests", "completed", "success"}}
	})
	ctx := withRepositoryMonitorSettleCache(context.Background())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, _, err := env.reconciler.repositoryMonitorSettleState(ctx, env.monitor, env.pr); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

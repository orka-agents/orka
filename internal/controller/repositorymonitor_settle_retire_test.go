package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorRetiringStaleWakeupsDoesNotSkipTheRetryBehindThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-retire-many", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	base := time.Now().Add(30 * time.Minute)
	for i := range repositoryMonitorRunScanLimit + 5 {
		run := &store.MonitorRun{ID: fmt.Sprintf("settle-%03d", i), MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: repositoryMonitorRunTriggerSettle, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 41, TargetSHA: settleTestHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: base.Add(time.Duration(i) * time.Second)}
		if err := env.store.CreateMonitorRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	retry := &store.MonitorRun{ID: "retry-last", MonitorNamespace: "default", MonitorName: env.monitor.Name, Trigger: "manual", TargetKind: repositoryMonitorIssueKind, TargetNumber: 41, Phase: repositoryMonitorRunPhaseQueued, StartedAt: base.Add(time.Hour)}
	if err := env.store.CreateMonitorRun(ctx, retry); err != nil {
		t.Fatal(err)
	}
	env.monitor.Spec.Suspend = new(true)
	processed, requeueAfter, err := env.reconciler.processNextQueuedMonitorRun(ctx, env.monitor, "orka-agents", "orka")
	if err != nil || processed != nil || requeueAfter < 80*time.Minute {
		t.Fatalf("processNextQueuedMonitorRun() = %+v, %s, %v, want the retry found after the stale wake-ups were retired", processed, requeueAfter, err)
	}
}

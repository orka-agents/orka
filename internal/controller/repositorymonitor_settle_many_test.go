package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorLiveRunBehindManyDormantWakeupsIsStillFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSettleTestEnv(t, "settle-many", settleTestSpec(time.Minute, time.Minute, time.Hour), false)
	if err := env.store.UpsertMonitorItem(ctx, env.item); err != nil {
		t.Fatal(err)
	}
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
	active, err := env.reconciler.activeMonitorRunExists(ctx, env.monitor)
	if err != nil || !active {
		t.Fatalf("activeMonitorRunExists() = %t err=%v, want the retry behind %d dormant wake-ups to count", active, err, repositoryMonitorRunScanLimit+5)
	}
	if err := env.reconciler.queueRepositoryMonitorWorkflowPoll(ctx, env.monitor); err != nil {
		t.Fatal(err)
	}
	polls, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: "default", MonitorName: env.monitor.Name, Trigger: repositoryMonitorRunTriggerWorkflow, Limit: 10})
	if err != nil || len(polls) != 0 {
		t.Fatalf("poll runs = %+v err=%v, want no poll queued while the retry is queued", polls, err)
	}
	processed, requeueAfter, err := env.reconciler.processNextQueuedMonitorRun(ctx, env.monitor, "orka-agents", "orka")
	if err != nil || processed != nil || requeueAfter < 80*time.Minute {
		t.Fatalf("processNextQueuedMonitorRun() = %+v, %s, %v, want to wait for the retry's own start time", processed, requeueAfter, err)
	}
}

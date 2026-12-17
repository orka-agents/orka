package controller

import (
	"context"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorPublicationHoldsKeepEachReviewTask(t *testing.T) {
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("publication-holds")
	reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "77", Number: 77, HeadSHA: "head77"}
	publish := func(id, taskName string) {
		t.Helper()
		record := &store.ReviewPublishRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 77, HeadSHA: "head77",
			RunID: "run-" + id, ReviewTaskName: taskName, Phase: repositoryMonitorPublishPhaseSkipped, SkipReason: repositoryMonitorPublishSkipDisabled}
		if err := reconciler.finishRepositoryMonitorReviewPublish(ctx, monitor, item, record, "review_publish_skipped", "Pull request #77 review not published: "+repositoryMonitorPublishSkipDisabled, nil); err != nil {
			t.Fatal(err)
		}
	}
	publish("monpub-a", "review-task-a")
	publish("monpub-b", "review-task-b")
	publish("monpub-a-again", "review-task-a")
	held := repositoryMonitorTestEventsOfType(t, monitorStore, monitor, "review_publish_skipped")
	tasks := map[any]int{}
	for _, event := range held {
		tasks[repositoryMonitorTestEventMetadata(t, event)[eventTaskNameField]]++
	}
	if len(held) != 2 || tasks["review-task-a"] != 1 || tasks["review-task-b"] != 1 {
		t.Fatalf("review_publish_skipped events = %#v, want one per review Task", held)
	}
}

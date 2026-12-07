package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type repositoryMonitorQueuedUpsertFailingStore struct {
	store.RepositoryMonitorStore
	failures int
}

func (s *repositoryMonitorQueuedUpsertFailingStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if s.failures > 0 && item.LastVerdict == repositoryMonitorRunPhaseQueued {
		s.failures--
		return errors.New("injected item write failure")
	}
	return s.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func TestRepositoryMonitorReviewRequestersKeepTheRequestWhenTheItemWriteFails(t *testing.T) {
	reviewedAt := time.Now().Add(-time.Hour)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).
		labeled("maintainer", reviewedAt.Add(-time.Hour)).
		unlabeled("maintainer", reviewedAt.Add(30*time.Minute)).
		labeled("maintainer", reviewedAt.Add(31*time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "write-failure", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.Trigger = repositoryMonitorReviewTriggerOpen
	})
	h.seedReviewedHead(reviewedAt)
	h.reconciler.Store = &repositoryMonitorQueuedUpsertFailingStore{RepositoryMonitorStore: h.store, failures: 1}
	run := repositoryMonitorRequestersPollRun("failing")
	run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
	if _, _, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka"); err == nil {
		t.Fatal("processPullRequestInventoryRun() error = nil, want the injected item write failure")
	}
	events, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventReviewRequestAccepted, Limit: 5})
	if err != nil || len(events) != 0 {
		t.Fatalf("accepted review requests = %+v err=%v, want none before the item records the review", events, err)
	}
	if created := h.run(repositoryMonitorRequestersPollRun("retry")); created != 0 {
		t.Fatalf("review tasks created on retry = %d, want the original Task recovered", created)
	}
	var tasks corev1alpha1.TaskList
	if err := h.client.List(h.ctx, &tasks, client.InNamespace(h.monitor.Namespace)); err != nil || len(tasks.Items) != 1 {
		t.Fatalf("review tasks = %d err=%v, want exactly one Task", len(tasks.Items), err)
	}
	if item := h.item(); item.LastReviewID != tasks.Items[0].Name || item.LastVerdict != repositoryMonitorRunPhaseQueued {
		t.Fatalf("item = %+v, want the original Task recorded as queued", item)
	}
	events, _, err = h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventReviewRequestAccepted, Limit: 5})
	if err != nil || len(events) != 1 {
		t.Fatalf("accepted review requests = %+v err=%v, want one after recovery", events, err)
	}
	resets, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventReviewFailuresReset, Limit: 5})
	if err != nil || len(resets) != 1 || resets[0].ItemSHA != "head7" {
		t.Fatalf("failure resets = %+v err=%v, want one for head7 across the failed write and the recovery", resets, err)
	}
	if created := tasks.Items[0].CreationTimestamp; !created.IsZero() && !resets[0].CreatedAt.Equal(created.UTC()) {
		t.Fatalf("failure reset at %s, want the requested Task's creation time %s", resets[0].CreatedAt, created.UTC())
	}
}

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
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
	if created := h.run(repositoryMonitorRequestersPollRun("retry")); created != 1 {
		t.Fatalf("review tasks on retry = %d, want 1: the request must survive the failed write", created)
	}
}

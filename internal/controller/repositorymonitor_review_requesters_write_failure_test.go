package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestRepositoryMonitorReviewRequestersRetryWithoutConsumptionReceipt(t *testing.T) {
	for _, state := range []string{"retained", "deleted"} {
		t.Run(state, func(t *testing.T) {
			now := time.Now()
			github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", now.Add(-time.Hour))
			h := newRepositoryMonitorRequestersHarness(t, "missing-receipt", github, nil)
			failure := errors.New("interrupted consumption")
			h.reconciler.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: h.store, err: failure, eventType: repositoryMonitorEventReviewRequestAccepted}
			run := repositoryMonitorRequestersPollRun("original")
			run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
			if _, created, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka"); created != 1 || !errors.Is(err, failure) {
				t.Fatalf("created=%d err=%v", created, err)
			}
			h.reconciler.Store = h.store
			item := h.item()
			var original corev1alpha1.Task
			if err := h.client.Get(h.ctx, client.ObjectKey{Namespace: h.monitor.Namespace, Name: item.LastReviewID}, &original); err != nil {
				t.Fatal(err)
			}
			original.CreationTimestamp = metav1.NewTime(now.Add(-20 * time.Minute))
			if err := h.client.Update(h.ctx, &original); err != nil {
				t.Fatal(err)
			}
			record := &store.ReviewRecord{ID: "failed-first", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: "head7", TaskName: original.Name, Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: now.Add(-10 * time.Minute)}
			if err := h.store.CreateReviewRecord(h.ctx, record); err != nil {
				t.Fatal(err)
			}
			if state == "deleted" {
				if err := h.client.Delete(h.ctx, &original); err != nil {
					t.Fatal(err)
				}
			}
			h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: record.ID, LastVerdict: record.Verdict})
			if created := h.run(repositoryMonitorRequestersPollRun("retry")); created != 1 {
				t.Fatalf("created %d reviews, want one retry", created)
			}
			var retry corev1alpha1.Task
			if err := h.client.Get(h.ctx, client.ObjectKey{Namespace: h.monitor.Namespace, Name: h.item().LastReviewID}, &retry); err != nil {
				t.Fatal(err)
			}
			if key := original.Annotations[labels.AnnotationMonitorReviewLabelRequest]; key == "" || retry.Annotations[labels.AnnotationMonitorReviewLabelRequest] != key || h.failureState().Failures != 1 {
				t.Fatal("missing receipt lost the request or reset the failure budget")
			}
		})
	}
}

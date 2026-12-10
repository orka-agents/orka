/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/taskwebhook"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type blockingApprovalReceiver struct {
	server  *httptest.Server
	arrived chan *corev1alpha1.Task
	release chan struct{}
	once    sync.Once
}

func (r *blockingApprovalReceiver) unblock() { r.once.Do(func() { close(r.release) }) }

func newBlockingApprovalReceiver(t *testing.T, read func() *corev1alpha1.Task) *blockingApprovalReceiver {
	t.Helper()
	receiver := &blockingApprovalReceiver{arrived: make(chan *corev1alpha1.Task, 4), release: make(chan struct{})}
	receiver.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		receiver.arrived <- read()
		<-receiver.release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(receiver.server.Close)
	t.Cleanup(receiver.unblock)
	return receiver
}

func TestTaskReconcilerAdvancesThePhaseBeforeASlowApprovalReceiver(t *testing.T) {
	t.Parallel()
	task := newApprovalWebhookTask(corev1alpha1.TaskPhasePending, bothApprovalEvents...)
	task.Spec.Type = corev1alpha1.TaskTypeContainer
	task.Finalizers = []string{labels.TaskFinalizer}
	task.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{
		Phase: corev1alpha1.TaskPhaseFailed, Message: "recorded outcome",
	}
	h := newApprovalWebhookHarness(t, task)
	receiver := newBlockingApprovalReceiver(t, func() *corev1alpha1.Task {
		stored := &corev1alpha1.Task{}
		if err := h.client.Get(context.Background(), ctrlclient.ObjectKeyFromObject(task), stored); err != nil {
			return nil
		}
		return stored
	})
	stored := h.task()
	stored.Spec.WebhookURL = receiver.server.URL + "/hook"
	if err := h.client.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	h.request(approvalWebhookTestUID, "approval-1")
	reconciler := &TaskReconciler{
		Client: h.client, Scheme: h.client.Scheme(), ExecutionEventStore: h.events,
		WebhookNotifier: newTestWebhookNotifier(t, h.keys, nil),
	}
	startTestWebhookDispatcher(t, reconciler, 1)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: defaultNS, Name: approvalWebhookTestTask}}

	started := time.Now()
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("Reconcile took %v while the approval receiver hangs", elapsed)
	}
	select {
	case seen := <-receiver.arrived:
		if seen == nil {
			t.Fatal("the Task could not be read at the approval attempt")
		}
		if seen.Status.Phase != corev1alpha1.TaskPhaseFailed {
			t.Fatalf("phase at the approval attempt = %s, want its phase work already persisted as Failed", seen.Status.Phase)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the approval notice was never attempted")
	}
	receiver.unblock()

	var notice corev1alpha1.TaskApprovalWebhookNotice
	deadline := time.Now().Add(30 * time.Second)
	for {
		notice = h.task().Status.ApprovalWebhooks.Notices[0]
		if notice.LastError != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed attempt was never recorded: %+v", notice.TaskWebhookDelivery)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if notice.State != corev1alpha1.TaskWebhookDeliveryPending || notice.Attempts != 1 || notice.NextAttemptTime == nil {
		t.Fatalf("notice after a failed attempt = %+v, want pending with its retry recorded", notice.TaskWebhookDelivery)
	}
	result, err := reconciler.Reconcile(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	retry := time.Until(notice.NextAttemptTime.Time)
	if result.RequeueAfter <= 0 || result.RequeueAfter > retry+time.Second {
		t.Fatalf("requeue = %v, want the notice's retry in %v", result.RequeueAfter, retry)
	}
}

func TestTaskReconcilerDeliversApprovalNoticesWhenThePhaseWorkFails(t *testing.T) {
	t.Parallel()
	task := newApprovalWebhookTask(corev1alpha1.TaskPhaseSucceeded, bothApprovalEvents...)
	task.Spec.Type = corev1alpha1.TaskTypeContainer
	task.Finalizers = []string{labels.TaskFinalizer}
	task.Status.JobName = "approval-task-job"
	h := newApprovalWebhookHarness(t, task)
	jobLookupFailed := errors.New("job lookup failed")
	h.client = fake.NewClientBuilder().WithScheme(newTestScheme()).WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(task, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: defaultNS, UID: "namespace-uid"}}).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return jobLookupFailed
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	h.request(approvalWebhookTestUID, "approval-1")
	reconciler := &TaskReconciler{
		Client: h.client, Scheme: h.client.Scheme(), ExecutionEventStore: h.events,
		WebhookNotifier: newTestWebhookNotifier(t, h.keys, nil),
	}
	attachTestWebhookDispatcher(t, reconciler)

	_, err := reconcileThenDeliver(context.Background(), reconciler,
		ctrl.Request{NamespacedName: types.NamespacedName{Namespace: defaultNS, Name: approvalWebhookTestTask}})
	if !errors.Is(err, jobLookupFailed) {
		t.Fatalf("reconcile error = %v, want the phase error", err)
	}
	if got := eventTypes(h.receipts()); !slices.Equal(got, []string{"task.approval_requested"}) {
		t.Fatalf("approval notices = %v, want the request sent despite the phase error", got)
	}
	if notice := h.task().Status.ApprovalWebhooks.Notices[0]; notice.State != corev1alpha1.TaskWebhookDeliveryDelivered {
		t.Fatalf("notice = %+v, want Delivered", notice.TaskWebhookDelivery)
	}
}

func TestTaskReconcilerReconcilesAgainWhenTheLastApprovalNoticeSettles(t *testing.T) {
	t.Parallel()
	task := newApprovalWebhookTask(corev1alpha1.TaskPhaseSucceeded, corev1alpha1.TaskWebhookEventApprovalRequested)
	task.Spec.Type = corev1alpha1.TaskTypeContainer
	task.Finalizers = []string{labels.TaskFinalizer}
	h := newApprovalWebhookHarness(t, task)
	h.request(approvalWebhookTestUID, "approval-1")
	reconciler := &TaskReconciler{
		Client: h.client, Scheme: h.client.Scheme(), ExecutionEventStore: h.events,
		WebhookNotifier: newTestWebhookNotifier(t, h.keys, nil),
	}
	deliveries := attachTestWebhookDispatcher(t, reconciler)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: defaultNS, Name: approvalWebhookTestTask}}

	settled := false
	for range 4 {
		if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		before := h.task().ResourceVersion
		deliveries.drain(context.Background())
		if notices := h.task().Status.ApprovalWebhooks.Notices; len(notices) == 1 && notices[0].State == corev1alpha1.TaskWebhookDeliveryDelivered {
			if h.task().ResourceVersion == before {
				t.Fatal("settling the last approval notice did not write Task status")
			}
			settled = true
			break
		}
	}
	if !settled {
		t.Fatalf("the approval notice never settled: %v", eventTypes(h.receipts()))
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if queued := deliveries.queue.Len(); queued != 0 {
		t.Fatalf("delivery passes queued after every notice settled = %d, want 0", queued)
	}
}

func TestTaskReconcilerDeliversParkedSignOffNoticesAfterThePhaseWork(t *testing.T) {
	t.Parallel()
	task := parkedTestTask(corev1alpha1.TaskWaitKindApproval, corev1alpha1.TaskPhaseSucceeded)
	task.Spec.WebhookEvents = []corev1alpha1.TaskWebhookEvent{corev1alpha1.TaskWebhookEventApprovalRequested}
	task.Status.ApprovalWebhooks = &corev1alpha1.TaskApprovalWebhooks{Tracking: true}
	h := newParkedWebhookHarness(t, task)
	h.settle("parked")
	if state := h.task("parked").Status.Wait.State; state != corev1alpha1.TaskWaitStateWaiting {
		t.Fatalf("wait state = %s, want Waiting", state)
	}
	reconciler := &TaskReconciler{
		Client: h.client, APIReader: h.client, Scheme: h.client.Scheme(), ExecutionEventStore: h.events,
		WebhookNotifier: newTestWebhookNotifier(t, h.keys, nil),
	}
	attachTestWebhookDispatcher(t, reconciler)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: taskWaitTestNamespace, Name: "parked"}}
	for range 4 {
		if _, err := reconcileThenDeliver(context.Background(), reconciler, request); err != nil {
			t.Fatal(err)
		}
	}

	receipts := h.receiver.all()
	sent := make([]string, 0, len(receipts))
	for _, receipt := range receipts {
		sent = append(sent, receipt.header.Get(taskwebhook.HeaderEvent))
	}
	if !slices.Equal(sent, []string{"task.approval_requested"}) {
		t.Fatalf("sent = %v, want only the sign-off request", sent)
	}
	stored := h.task("parked")
	if stored.Status.WebhookDelivered || stored.Status.WebhookDelivery != nil {
		t.Fatalf("parked Task recorded a terminal notice: %+v", stored.Status.WebhookDelivery)
	}
	if stored.Status.ApprovalWebhooks.Notices[0].State != corev1alpha1.TaskWebhookDeliveryDelivered {
		t.Fatalf("notice = %+v, want Delivered", stored.Status.ApprovalWebhooks.Notices[0].TaskWebhookDelivery)
	}
}

func TestTaskReconcilerRetiresDeselectedApprovalNoticesBeforeHandoff(t *testing.T) {
	t.Parallel()
	task := newApprovalWebhookTask(corev1alpha1.TaskPhasePending, bothApprovalEvents...)
	task.Spec.Type = corev1alpha1.TaskTypeContainer
	task.Finalizers = []string{labels.TaskFinalizer}
	task.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{
		Phase: corev1alpha1.TaskPhaseFailed, Message: "recorded outcome",
	}
	h := newApprovalWebhookHarness(t, task, http.StatusServiceUnavailable)
	h.request(approvalWebhookTestUID, "approval-1")
	reconciler := &TaskReconciler{
		Client: h.client, Scheme: h.client.Scheme(), ExecutionEventStore: h.events,
		WebhookNotifier: newTestWebhookNotifier(t, h.keys, nil),
	}
	startTestWebhookDispatcher(t, reconciler, 1)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: defaultNS, Name: approvalWebhookTestTask}}
	reconcile := func() {
		t.Helper()
		for range 20 {
			_, err := reconciler.Reconcile(context.Background(), request)
			if err == nil {
				return
			}
			if !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
		}
		t.Fatal("reconcile kept conflicting with the delivery runnable")
	}

	selectEvents := func(selected ...corev1alpha1.TaskWebhookEvent) {
		t.Helper()
		for range 20 {
			stored := h.task()
			stored.Spec.WebhookEvents = selected
			err := h.client.Update(context.Background(), stored)
			if err == nil {
				return
			}
			if !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
		}
		t.Fatal("updating webhookEvents kept conflicting with the delivery runnable")
	}

	reconcile()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if notices := h.task().Status.ApprovalWebhooks; notices != nil && len(notices.Notices) > 0 && notices.Notices[0].LastError != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first approval attempt was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if head := h.task().Status.ApprovalWebhooks.Notices[0]; head.State != corev1alpha1.TaskWebhookDeliveryPending || head.NextAttemptTime == nil {
		t.Fatalf("head notice = %+v, want pending in its retry backoff", head.TaskWebhookDelivery)
	}

	selectEvents(corev1alpha1.TaskWebhookEventApprovalResolved)
	reconcile()
	if head := h.task().Status.ApprovalWebhooks.Notices[0]; head.State != corev1alpha1.TaskWebhookDeliveryFailed {
		t.Fatalf("head notice = %s after the reconcile observed the opt-out, want retired", head.State)
	}
	selectEvents(bothApprovalEvents...)
	reconcile()
	time.Sleep(200 * time.Millisecond)
	if head := h.task().Status.ApprovalWebhooks.Notices[0]; head.State != corev1alpha1.TaskWebhookDeliveryFailed {
		t.Fatalf("head notice = %s after re-selecting, want it to stay retired", head.State)
	}
	requested := slices.DeleteFunc(eventTypes(h.receipts()), func(eventType string) bool { return eventType != "task.approval_requested" })
	if len(requested) != 1 {
		t.Fatalf("approval request notices = %d, want only the attempt from before the opt-out", len(requested))
	}
}

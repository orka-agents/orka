package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func (h *repositoryMonitorRequestersHarness) seedItem(item store.MonitorItem) {
	h.t.Helper()
	item.MonitorNamespace, item.MonitorName, item.Kind, item.ItemKey, item.Number = h.monitor.Namespace, h.monitor.Name, repositoryMonitorPullRequestKind, "7", 7
	item.State, item.BaseBranch = repositoryMonitorItemStateOpen, "main"
	if err := h.store.UpsertMonitorItem(h.ctx, &item); err != nil {
		h.t.Fatal(err)
	}
}

func TestRepositoryMonitorReviewRequestersDistinguishSameSecondLabelEvents(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", labelledAt)
	h := newRepositoryMonitorRequestersHarness(t, "same-second", github, nil)
	if created := h.run(repositoryMonitorRequestersPollRun("first")); created != 1 {
		t.Fatalf("initial review tasks = %d, want 1", created)
	}
	item := h.item()
	var task corev1alpha1.Task
	if err := h.client.Get(h.ctx, client.ObjectKey{Namespace: h.monitor.Namespace, Name: item.LastReviewID}, &task); err != nil {
		t.Fatal(err)
	}
	if got := task.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation]; got != "1" {
		t.Fatalf("initial task label watermark = %q, want 1", got)
	}
	task.CreationTimestamp = metav1.NewTime(labelledAt)
	if err := h.client.Update(h.ctx, &task); err != nil {
		t.Fatal(err)
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: task.Name, LastVerdict: repositoryMonitorReviewVerdictPassed, LastReviewedHeadSHA: "head7"})
	if err := h.store.CreateReviewRecord(h.ctx, &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", TaskName: task.Name, Verdict: repositoryMonitorReviewVerdictPassed, CreatedAt: labelledAt.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	github.mu.Lock()
	github.unlabeled("maintainer", labelledAt).labeled("maintainer", labelledAt)
	github.mu.Unlock()
	if created := h.run(repositoryMonitorRequestersPollRun("second")); created != 1 {
		t.Fatalf("review tasks for a distinct same-second label event = %d, want 1", created)
	}
	events, _, err := h.store.ListMonitorEvents(h.ctx, store.MonitorEventFilter{Namespace: h.monitor.Namespace, MonitorName: h.monitor.Name, EventType: repositoryMonitorEventReviewRequestAccepted, Limit: 5})
	if err != nil || len(events) != 2 {
		t.Fatalf("accepted review requests = %+v err=%v, want two distinct events", events, err)
	}
}

func TestRepositoryMonitorReviewRequestersRelabelDuringAReviewCountsFromItsStart(t *testing.T) {
	reviewStarted := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).
		labeled("maintainer", reviewStarted.Add(-time.Hour)).
		unlabeled("maintainer", reviewStarted.Add(10*time.Minute)).
		labeled("maintainer", reviewStarted.Add(20*time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "relabel-in-flight", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Review.Trigger = repositoryMonitorReviewTriggerOpen
	})
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "review-task-7", Namespace: h.monitor.Namespace, CreationTimestamp: metav1.NewTime(reviewStarted)}}
	if err := h.client.Create(h.ctx, task); err != nil {
		t.Fatal(err)
	}
	var stored corev1alpha1.Task
	if err := h.client.Get(h.ctx, client.ObjectKeyFromObject(task), &stored); err != nil || !stored.CreationTimestamp.Equal(&task.CreationTimestamp) {
		t.Fatalf("stored task creation = %v err=%v, want the seeded review start", stored.CreationTimestamp, err)
	}
	record := &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", TaskName: "review-task-7", Verdict: repositoryMonitorReviewVerdictPassed, CreatedAt: reviewStarted.Add(time.Hour),
	}
	if err := h.store.CreateReviewRecord(h.ctx, record); err != nil {
		t.Fatal(err)
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "review-task-7", LastVerdict: repositoryMonitorReviewVerdictPassed, LastReviewedHeadSHA: "head7"})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
		t.Fatalf("review tasks = %d, want 1 for a re-label made after the last review started", created)
	}
}

func TestRepositoryMonitorReviewRequestersKeepAPendingReviewWhenTheLabellerChanges(t *testing.T) {
	for _, tt := range []struct {
		name     string
		task     *corev1alpha1.Task
		wantKept bool
	}{
		{name: "running review is kept", task: &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "pending-task", Namespace: "default"}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning}}, wantKept: true},
		{name: "a finished review awaiting ingestion is kept", task: &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "pending-task", Namespace: "default"}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded}}, wantKept: true},
		{name: "missing review task is refused"},
		{name: "failed review task is refused", task: &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "pending-task", Namespace: "default"}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed}}},
		{name: "cancelled review task is refused", task: &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "pending-task", Namespace: "default"}, Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseCancelled}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("triager", time.Now().Add(-time.Hour))
			h := newRepositoryMonitorRequestersHarness(t, "pending", github, nil)
			if tt.task != nil {
				status := tt.task.Status
				if err := h.client.Create(h.ctx, tt.task); err != nil {
					t.Fatal(err)
				}
				tt.task.Status = status
				if err := h.client.Status().Update(h.ctx, tt.task); err != nil {
					t.Fatal(err)
				}
			}
			h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "pending-task", LastVerdict: repositoryMonitorRunPhaseQueued, Title: "old title"})
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
				t.Fatalf("review tasks = %d, want 0", created)
			}
			item := h.item()
			if item.Title != "Change" {
				t.Fatalf("item title = %q, want the item refreshed from GitHub", item.Title)
			}
			if tt.wantKept {
				if item.LastVerdict != repositoryMonitorRunPhaseQueued || item.LastReviewID != "pending-task" {
					t.Fatalf("item = %+v, want the running review kept", item)
				}
				return
			}
			if item.SkipReason != repositoryMonitorSkipReasonRequesterNotAuthorized || h.skipEvents() != 1 {
				t.Fatalf("item = %+v skip events = %d, want the refusal recorded", item, h.skipEvents())
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersTheLabelBehindAReviewIsUsed(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", labelledAt)
	h := newRepositoryMonitorRequestersHarness(t, "skew", github, nil)
	if created := h.run(repositoryMonitorRequestersPollRun("first")); created != 1 {
		t.Fatalf("first review tasks = %d, want 1", created)
	}
	item := h.item()
	record := &store.ReviewRecord{
		ID: "review-7", MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: "head7", TaskName: item.LastReviewID, Verdict: repositoryMonitorReviewVerdictPassed, CreatedAt: labelledAt.Add(-2 * time.Second),
	}
	if err := h.store.CreateReviewRecord(h.ctx, record); err != nil {
		t.Fatal(err)
	}
	item.LastVerdict, item.LastReviewedHeadSHA = repositoryMonitorReviewVerdictPassed, "head7"
	if err := h.store.UpsertMonitorItem(h.ctx, item); err != nil {
		t.Fatal(err)
	}
	if created := h.run(repositoryMonitorRequestersPollRun("second")); created != 0 {
		t.Fatalf("review tasks on the next run = %d, want 0: a cluster clock behind GitHub must not turn the first label into a new request", created)
	}
}

func (h *repositoryMonitorRequestersHarness) seedReviewRecord(id, head, verdict string, at time.Time) {
	h.t.Helper()
	if err := h.store.CreateReviewRecord(h.ctx, &store.ReviewRecord{
		ID: id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: 7, HeadSHA: head, Verdict: verdict, FindingsJSON: "[]", CreatedAt: at,
	}); err != nil {
		h.t.Fatal(err)
	}
}

func TestRepositoryMonitorReviewRequestersFreshRequestRestartsAnExhaustedHead(t *testing.T) {
	now := time.Now()
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", now.Add(-10*time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "exhausted-head", github, nil)
	for i := range 3 {
		h.seedReviewRecord(fmt.Sprintf("failed-%d", i), "head7", repositoryMonitorReviewVerdictFailed, now.Add(time.Duration(i-120)*time.Minute))
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "failed-2", LastVerdict: repositoryMonitorReviewVerdictFailed})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
		t.Fatalf("review tasks = %d, want 1: a fresh admitted re-label reviews an exhausted head once more", created)
	}
	h.seedReviewRecord("failed-after-request", "head7", repositoryMonitorReviewVerdictFailed, time.Now().Add(time.Second))
	if state := h.failureState(); state.Failures != 1 || state.exhausted() {
		t.Fatalf("failure state = %+v, want the count restarted at the fresh request", state)
	}
}

func (h *repositoryMonitorRequestersHarness) seedMonitorEvent(id, eventType, head string, at time.Time) {
	h.t.Helper()
	if err := h.store.CreateMonitorEvent(h.ctx, &store.MonitorEvent{
		ID: id, MonitorNamespace: h.monitor.Namespace, MonitorName: h.monitor.Name, RunID: "seed",
		ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 7, ItemSHA: head, EventType: eventType, CreatedAt: at,
	}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *repositoryMonitorRequestersHarness) failureState() repositoryMonitorReviewFailureState {
	h.t.Helper()
	state, err := h.reconciler.repositoryMonitorReviewFailureStateFor(h.ctx, h.monitor, 7, "head7")
	if err != nil {
		h.t.Fatal(err)
	}
	return state
}

func TestRepositoryMonitorReviewRequestersRequestThatNeverQueuesKeepsTheFailureCount(t *testing.T) {
	now := time.Now()
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", now.Add(-10*time.Minute))
	h := newRepositoryMonitorRequestersHarness(t, "never-queued", github, nil)
	for i := range 3 {
		h.seedReviewRecord(fmt.Sprintf("failed-%d", i), "head7", repositoryMonitorReviewVerdictFailed, now.Add(time.Duration(i-120)*time.Minute))
	}
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "failed-2", LastVerdict: repositoryMonitorReviewVerdictFailed})
	working := h.reconciler.Client
	h.reconciler.Client = interceptor.NewClient(working.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1alpha1.Task); ok {
				return errors.New("task create refused")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	run := repositoryMonitorRequestersPollRun("refused")
	run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
	if _, _, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka"); err == nil {
		t.Fatal("processPullRequestInventoryRun() error = nil, want the refused Task create")
	}
	if state := h.failureState(); !state.exhausted() {
		t.Fatalf("failure state = %+v, want head7 still exhausted when the requested review never queued", state)
	}
	h.reconciler.Client = working
	if created := h.run(repositoryMonitorRequestersPollRun("retry")); created != 1 {
		t.Fatalf("review tasks = %d, want 1 once the Task can be created", created)
	}
	if state := h.failureState(); state.Failures != 0 {
		t.Fatalf("failure state = %+v, want the count restarted once the requested review queued", state)
	}
}

func TestRepositoryMonitorReviewRequestersFailedRequestedReviewOfALaterHeadIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested bool
		want      int
	}{
		{name: "label-requested failure is retried", requested: true, want: 1},
		{name: "failure without a request for that head stays under trigger open", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", now.Add(-30*time.Minute))
			h := newRepositoryMonitorRequestersHarness(t, "later-head-retry", github, func(m *corev1alpha1.RepositoryMonitor) {
				m.Spec.Review.Trigger = "open"
			})
			h.seedReviewRecord("passed-6", "head6", repositoryMonitorReviewVerdictPassed, now.Add(-time.Hour))
			if tc.requested {
				h.seedMonitorEvent("reset-7", repositoryMonitorEventReviewFailuresReset, "head7", now.Add(-20*time.Minute))
			}
			h.seedReviewRecord("failed-7", "head7", repositoryMonitorReviewVerdictFailed, now.Add(-10*time.Minute))
			h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "failed-7", LastVerdict: repositoryMonitorReviewVerdictFailed})
			if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != tc.want {
				t.Fatalf("review tasks = %d, want %d", created, tc.want)
			}
			if tc.requested {
				var task corev1alpha1.Task
				if err := h.client.Get(h.ctx, client.ObjectKey{Namespace: h.monitor.Namespace, Name: h.item().LastReviewID}, &task); err != nil {
					t.Fatal(err)
				}
				if task.Annotations[labels.AnnotationMonitorReviewLabelRequest] == "" {
					t.Fatal("retry lost label request provenance")
				}
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersFailureResetIsScopedToARequestedHead(t *testing.T) {
	now := time.Now()
	github := &repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}
	h := newRepositoryMonitorRequestersHarness(t, "reset-scope", github, nil)
	for i := range 3 {
		h.seedReviewRecord(fmt.Sprintf("failed-%d", i), "head7", repositoryMonitorReviewVerdictFailed, now.Add(time.Duration(i-60)*time.Minute))
	}
	h.seedMonitorEvent("reset-8", repositoryMonitorEventReviewFailuresReset, "head8", now.Add(-30*time.Minute))
	h.seedMonitorEvent("accepted-7", repositoryMonitorEventReviewRequestAccepted, "head7", now.Add(-20*time.Minute))
	if state := h.failureState(); !state.exhausted() {
		t.Fatalf("failure state = %+v, want head7 still exhausted: neither another head's reset nor a consumed label resets it", state)
	}
	h.seedMonitorEvent("reset-7", repositoryMonitorEventReviewFailuresReset, "head7", now.Add(-10*time.Minute))
	if state := h.failureState(); state.Failures != 0 {
		t.Fatalf("failure state = %+v, want the count restarted by the reset for head7", state)
	}
}

func TestRepositoryMonitorReviewRequestersConditionFollowsFullRuns(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{contentsDeny: true, codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "condition", github, nil)
	h.seedReviewedHead(time.Now().Add(-30 * time.Minute))
	set := func(mutate func(*repositoryMonitorRequestersGitHub)) {
		github.mu.Lock()
		defer github.mu.Unlock()
		mutate(github)
	}
	h.run(repositoryMonitorRequestersPollRun("denied"))
	if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonPermission {
		t.Fatalf("condition = %+v, want %s", condition, repositoryMonitorRequestersReasonPermission)
	}
	set(func(g *repositoryMonitorRequestersGitHub) { g.contentsDeny = false })
	h.run(repositoryMonitorRequestersWebhookRun("targeted"))
	if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonPermission {
		t.Fatalf("condition after a targeted run = %+v, want it left for a full run to clear", condition)
	}
	h.run(repositoryMonitorRequestersPollRun("granted"))
	if condition := h.condition(); condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("condition after the permission was granted = %+v, want True", condition)
	}
	h.monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:other"}
	h.run(repositoryMonitorRequestersPollRun("unlabelled"))
	if condition := h.condition(); condition == nil || condition.Status != metav1.ConditionUnknown || condition.Reason != repositoryMonitorRequestersReasonNoneChecked {
		t.Fatalf("condition with no standing label = %+v, want Unknown %s", condition, repositoryMonitorRequestersReasonNoneChecked)
	}
}

func TestRepositoryMonitorReviewRequestersLabelWithoutAnEventIsReportedAsUnreadable(t *testing.T) {
	h := newRepositoryMonitorRequestersHarness(t, "no-label-event", &repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}, nil)
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 0 {
		t.Fatalf("review tasks = %d, want 0", created)
	}
	if item := h.item(); item.SkipReason != repositoryMonitorSkipReasonRequestersUnavailable {
		t.Fatalf("skip reason = %q, want %s for a label with no labeled event", item.SkipReason, repositoryMonitorSkipReasonRequestersUnavailable)
	}
	if condition := h.condition(); condition == nil || condition.Reason != repositoryMonitorRequestersReasonEvents {
		t.Fatalf("condition = %+v, want %s", condition, repositoryMonitorRequestersReasonEvents)
	}
}

func TestRepositoryMonitorReviewRequestersWithoutReviewLabelsReportThatNothingIsGated(t *testing.T) {
	h := newRepositoryMonitorRequestersHarness(t, "no-labels", &repositoryMonitorRequestersGitHub{}, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Targets.PullRequests.IncludeLabels = nil
	})
	if created := h.run(repositoryMonitorRequestersPollRun("poll")); created != 1 {
		t.Fatalf("review tasks = %d, want 1", created)
	}
	if condition := h.condition(); condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != repositoryMonitorRequestersReasonNoLabels {
		t.Fatalf("condition = %+v, want False %s", condition, repositoryMonitorRequestersReasonNoLabels)
	}
}

func TestRepositoryMonitorReviewRequestersRateLimitFailsTheRun(t *testing.T) {
	for _, tt := range []struct {
		body    string
		headers map[string]string
	}{
		{body: `{"message":"API rate limit exceeded for installation"}`},
		{body: `{"message":"You have exceeded a secondary rate limit."}`},
		{body: `{"message":"You have triggered an abuse detection mechanism."}`},
		{body: `{"message":"Forbidden"}`, headers: map[string]string{"X-RateLimit-Remaining": "0"}},
		{body: `{"message":"Forbidden"}`, headers: map[string]string{"Retry-After": "60"}},
	} {
		t.Run(fmt.Sprintf("%s %v", tt.body, tt.headers), func(t *testing.T) {
			github := (&repositoryMonitorRequestersGitHub{rateLimitBody: tt.body, rateLimitHeaders: tt.headers}).labeled("maintainer", time.Now().Add(-time.Hour))
			h := newRepositoryMonitorRequestersHarness(t, "rate-limited", github, nil)
			run := repositoryMonitorRequestersPollRun("poll")
			run.MonitorNamespace, run.MonitorName = h.monitor.Namespace, h.monitor.Name
			_, created, _, err := h.reconciler.processPullRequestInventoryRun(h.ctx, h.monitor, run, "orka-agents", "orka")
			if err == nil || created != 0 {
				t.Fatalf("created = %d err = %v, want the run to fail without a review", created, err)
			}
			if state := repositoryMonitorRunFailureState(err); state != "github_rate_limited" {
				t.Fatalf("run failure state = %q, want github_rate_limited so the run is retried", state)
			}
		})
	}
}

func TestRepositoryMonitorReviewRequestersOneAdmittedLabellerIsEnough(t *testing.T) {
	labelledAt := time.Now().Add(-time.Hour)
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).
		labeled("triager", labelledAt).
		labeledWith("maintainer", "orka:also-review", labelledAt)
	h := newRepositoryMonitorRequestersHarness(t, "two-labels", github, func(m *corev1alpha1.RepositoryMonitor) {
		m.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review", "orka:also-review"}
	})
	pr := repositoryMonitorPullRequest{Number: 7, State: "open", BaseBranch: "main", HeadSHA: "head7", Labels: []string{"orka:review", "orka:also-review"}}
	decision, err := h.reconciler.repositoryMonitorReviewRequestDecision(h.ctx, h.monitor, "orka-agents", "orka", pr)
	if err != nil || !decision.gated || !decision.admitted || decision.requestedBy.actor != "maintainer" {
		t.Fatalf("decision = %+v err=%v, want admission through the maintainer's label", decision, err)
	}
}

func TestRepositoryMonitorReviewRequestersRefusalIsRecordedAgainForANewHead(t *testing.T) {
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("triager", time.Now().Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "new-head", github, nil)
	h.seedItem(store.MonitorItem{HeadSHA: "old-head", LastVerdict: repositoryMonitorVerdictSkipped, SkipReason: repositoryMonitorSkipReasonRequesterNotAuthorized})
	h.run(repositoryMonitorRequestersPollRun("poll"))
	if got := h.skipEvents(); got != 1 {
		t.Fatalf("item_skipped events = %d, want 1 for the new head", got)
	}
}

func TestRepositoryMonitorReviewRequestersFirstLabelRetryKeepsRequest(t *testing.T) {
	now := time.Now()
	github := (&repositoryMonitorRequestersGitHub{codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n")}).labeled("maintainer", now.Add(-time.Hour))
	h := newRepositoryMonitorRequestersHarness(t, "first-label-retry", github, nil)
	request := func(id string) string {
		t.Helper()
		if created := h.run(repositoryMonitorRequestersPollRun(id)); created != 1 {
			t.Fatalf("created %d reviews, want one", created)
		}
		var task corev1alpha1.Task
		if err := h.client.Get(h.ctx, client.ObjectKey{Namespace: h.monitor.Namespace, Name: h.item().LastReviewID}, &task); err != nil {
			t.Fatal(err)
		}
		return task.Annotations[labels.AnnotationMonitorReviewLabelRequest]
	}
	first := request("first")
	h.seedReviewRecord("failed-7", "head7", repositoryMonitorReviewVerdictFailed, now.Add(-10*time.Minute))
	h.seedItem(store.MonitorItem{HeadSHA: "head7", LastReviewID: "failed-7", LastVerdict: repositoryMonitorReviewVerdictFailed})
	if retry := request("retry"); first == "" || retry != first {
		t.Fatalf("first request %q, retry %q", first, retry)
	}
	if state := h.failureState(); state.Failures != 1 {
		t.Fatalf("retry reset the failure budget: %+v", state)
	}
}

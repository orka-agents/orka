package controller

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorReviewFailedAttemptScheduleOnFakeClock(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{Review: corev1alpha1.RepositoryMonitorReviewSpec{MaxFailedAttempts: new(int32(12))}}
	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	wantBase := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour}
	var records []store.ReviewRecord
	for i, base := range wantBase {
		failures := i + 1
		records = append([]store.ReviewRecord{{ID: fmt.Sprintf("failed-%d", failures), Verdict: repositoryMonitorReviewVerdictFailed, CreatedAt: clock}}, records...)
		state := repositoryMonitorReviewFailureStateFromRecords(spec, records, time.Time{})
		if state.Failures != failures || state.exhausted() {
			t.Fatalf("failure %d: state = %+v", failures, state)
		}
		delay := state.NextAttemptAt.Sub(clock)
		floor, ceiling := base, min(base+base/4, time.Hour)
		if base == time.Hour {
			floor = time.Hour - time.Hour/4
		}
		if delay < floor || delay > ceiling {
			t.Fatalf("failure %d: delay = %s, want within [%s, %s]", failures, delay, floor, ceiling)
		}
		if again := repositoryMonitorReviewFailureStateFromRecords(spec, records, time.Time{}); !again.NextAttemptAt.Equal(state.NextAttemptAt) {
			t.Fatalf("failure %d: jitter not deterministic: %s then %s", failures, state.NextAttemptAt, again.NextAttemptAt)
		}
		if got := repositoryMonitorReviewFailureSkipReason(state, clock.Add(delay-time.Second)); got != repositoryMonitorSkipReasonReviewBackoff {
			t.Fatalf("failure %d: skip reason before next attempt = %q", failures, got)
		}
		if got := repositoryMonitorReviewFailureSkipReason(state, clock.Add(delay)); got != "" {
			t.Fatalf("failure %d: skip reason at next attempt = %q", failures, got)
		}
		clock = state.NextAttemptAt.Add(30 * time.Second)
	}
	jittered := false
	for i := range 16 {
		delay := repositoryMonitorReviewFailedAttemptDelay(spec, 1, fmt.Sprintf("seed-%d", i))
		if delay != time.Minute {
			jittered = true
		}
	}
	if !jittered {
		t.Fatal("first-attempt delays carry no jitter across seeds")
	}
	capped := map[time.Duration]struct{}{}
	for i := range 16 {
		capped[repositoryMonitorReviewFailedAttemptDelay(spec, 10, fmt.Sprintf("seed-%d", i))] = struct{}{}
	}
	if len(capped) < 2 {
		t.Fatalf("delays at the cap carry no jitter across seeds: %v", capped)
	}
}

func TestRepositoryMonitorReviewFailureDefaults(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{}
	if got := repositoryMonitorReviewMaxFailedAttempts(spec); got != 3 {
		t.Fatalf("default maxFailedAttempts = %d, want 3", got)
	}
	base, ceiling := repositoryMonitorReviewFailedAttemptBackoffBounds(spec)
	if base != time.Minute || ceiling != time.Hour {
		t.Fatalf("default backoff bounds = %s..%s, want 1m..1h", base, ceiling)
	}
	spec.Review.FailedAttemptBackoff = &metav1.Duration{Duration: 10 * time.Second}
	spec.Review.MaxFailedAttemptBackoff = &metav1.Duration{Duration: 25 * time.Second}
	if got := repositoryMonitorReviewFailedAttemptDelay(spec, 3, "seed"); got > 25*time.Second || got < 25*time.Second-25*time.Second/4 {
		t.Fatalf("custom delay after 3 failures = %s, want within 25%% below the 25s cap", got)
	}
}

func TestRepositoryMonitorReviewFailedAttemptSettingsFallBackToDefaults(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		review corev1alpha1.RepositoryMonitorReviewSpec
	}{
		{name: "attempts above the limit", review: corev1alpha1.RepositoryMonitorReviewSpec{MaxFailedAttempts: new(int32(21))}},
		{name: "attempts below one", review: corev1alpha1.RepositoryMonitorReviewSpec{MaxFailedAttempts: new(int32(0))}},
		{name: "base above the cap", review: corev1alpha1.RepositoryMonitorReviewSpec{FailedAttemptBackoff: &metav1.Duration{Duration: 10 * time.Minute}, MaxFailedAttemptBackoff: &metav1.Duration{Duration: 2 * time.Minute}}},
		{name: "base above the default cap", review: corev1alpha1.RepositoryMonitorReviewSpec{FailedAttemptBackoff: &metav1.Duration{Duration: 2 * time.Hour}}},
		{name: "cap below the default base", review: corev1alpha1.RepositoryMonitorReviewSpec{MaxFailedAttemptBackoff: &metav1.Duration{Duration: 30 * time.Second}}},
		{name: "durations beyond the limit", review: corev1alpha1.RepositoryMonitorReviewSpec{FailedAttemptBackoff: &metav1.Duration{Duration: time.Duration(math.MaxInt64) - 1}, MaxFailedAttemptBackoff: &metav1.Duration{Duration: time.Duration(math.MaxInt64)}}},
		{name: "non-positive durations", review: corev1alpha1.RepositoryMonitorReviewSpec{FailedAttemptBackoff: &metav1.Duration{Duration: -time.Minute}, MaxFailedAttemptBackoff: &metav1.Duration{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := corev1alpha1.RepositoryMonitorSpec{Review: test.review}
			if test.review.MaxFailedAttempts != nil {
				if got := repositoryMonitorReviewMaxFailedAttempts(spec); got != repositoryMonitorDefaultMaxFailedAttempts {
					t.Fatalf("maxFailedAttempts = %d, want default %d", got, repositoryMonitorDefaultMaxFailedAttempts)
				}
				return
			}
			base, ceiling := repositoryMonitorReviewFailedAttemptBackoffBounds(spec)
			if base != time.Minute || ceiling != time.Hour {
				t.Fatalf("bounds = %s..%s, want defaults 1m..1h", base, ceiling)
			}
			for i := range 32 {
				for _, failures := range []int{1, 7, 20} {
					delay := repositoryMonitorReviewFailedAttemptDelay(spec, failures, fmt.Sprintf("seed-%d", i))
					if delay <= 0 || delay > time.Hour {
						t.Fatalf("delay after %d failures = %s, want within (0, 1h]", failures, delay)
					}
				}
			}
		})
	}
}

func TestRepositoryMonitorReviewFailedAttemptDelayStaysWithinTheLargestCap(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{Review: corev1alpha1.RepositoryMonitorReviewSpec{
		MaxFailedAttempts:       new(int32(20)),
		FailedAttemptBackoff:    &metav1.Duration{Duration: 100 * time.Hour},
		MaxFailedAttemptBackoff: &metav1.Duration{Duration: 168 * time.Hour},
	}}
	for i := range 32 {
		for failures := 1; failures <= 20; failures++ {
			delay := repositoryMonitorReviewFailedAttemptDelay(spec, failures, fmt.Sprintf("seed-%d", i))
			if delay < 75*time.Hour || delay > 168*time.Hour {
				t.Fatalf("delay after %d failures = %s, want within [75h, 168h]", failures, delay)
			}
		}
	}
}

func TestRepositoryMonitorReviewFailureStateFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "backoff", Namespace: "default"}}
	r := &RepositoryMonitorReconciler{Store: db}
	start := time.Now().Add(-2 * time.Hour)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	record := func(id string, number int64, head, verdict string, minutes int) {
		t.Helper()
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: id, MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: number, HeadSHA: head, Verdict: verdict, FindingsJSON: "[]", CreatedAt: at(minutes)}); err != nil {
			t.Fatal(err)
		}
	}
	command := func(id string, number int64, source, status string, minutes int) {
		t.Helper()
		if err := db.CreateCommandEvent(ctx, &store.CommandEvent{ID: id, CommentID: id, MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: number, Intent: repositoryMonitorCommandIntentReview, Source: source, Status: status, CreatedAt: at(minutes)}); err != nil {
			t.Fatal(err)
		}
	}
	record("pr1-old-1", 1, "old", repositoryMonitorReviewVerdictFailed, 1)
	record("pr1-old-2", 1, "old", repositoryMonitorReviewVerdictFailed, 2)
	record("pr1-old-3", 1, "old", repositoryMonitorReviewVerdictFailed, 3)
	record("pr1-new-1", 1, "new", repositoryMonitorReviewVerdictFailed, 4)

	record("pr2-1", 2, "h", repositoryMonitorReviewVerdictFailed, 1)
	command("pr2-review", 2, "issue_comment", repositoryMonitorCommandProcessed, 2)
	record("pr2-2", 2, "h", repositoryMonitorReviewVerdictFailed, 3)

	record("pr3-1", 3, "h", repositoryMonitorReviewVerdictFailed, 1)
	record("pr3-pass", 3, "h", repositoryMonitorReviewVerdictNeedsChanges, 2)
	record("pr3-2", 3, "h", repositoryMonitorReviewVerdictFailed, 3)

	record("pr4-1", 4, "h", repositoryMonitorReviewVerdictFailed, 1)
	record("pr4-2", 4, "h", repositoryMonitorReviewVerdictFailed, 2)
	command("pr4-rejected", 4, "issue_comment", "rejected", 3)
	command("pr4-policy", 4, repositoryMonitorControllerPolicySource, repositoryMonitorCommandAccepted, 4)
	record("pr4-3", 4, "h", repositoryMonitorReviewVerdictFailed, 5)

	for i := range 8 {
		record(fmt.Sprintf("pr5-%d", i), 5, "h", repositoryMonitorReviewVerdictFailed, i)
	}

	record("pr6-1", 6, "h", repositoryMonitorReviewVerdictFailed, 1)
	record("pr6-2", 6, "h", repositoryMonitorReviewVerdictFailed, 2)
	command("pr6-review", 6, "issue_comment", repositoryMonitorCommandCompleted, 3)
	for i := range 12 {
		command(fmt.Sprintf("pr6-rejected-%d", i), 6, "issue_comment", "rejected", 4)
	}
	record("pr6-3", 6, "h", repositoryMonitorReviewVerdictFailed, 5)

	for _, tc := range []struct {
		name   string
		number int64
		head   string
		want   int
	}{
		{"failures on an older head do not count", 1, "new", 1},
		{"a head with no records has no failures", 1, "newer", 0},
		{"a review command between failures resets the count", 2, "h", 1},
		{"another review result on the head ends the run of failures", 3, "h", 1},
		{"rejected and policy commands do not reset the count", 4, "h", 3},
		{"many failures read at most maxFailedAttempts records", 5, "h", 3},
		{"newer rejected commands do not hide an earlier reset", 6, "h", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.repositoryMonitorReviewFailureStateFor(ctx, monitor, tc.number, tc.head)
			if err != nil || got.Failures != tc.want {
				t.Fatalf("failures = %+v err=%v, want %d", got, err, tc.want)
			}
		})
	}
}

const repositoryMonitorBackoffPullRequests = `[{"number":7,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"head7","repo":{"full_name":"orka-agents/orka"}}}]`

func repositoryMonitorBackoffInventoryHarness(t *testing.T, name string) (*RepositoryMonitorReconciler, *corev1alpha1.RepositoryMonitor, *storageclient.Client) {
	t.Helper()
	return repositoryMonitorBackoffInventoryHarnessWith(t, name, repositoryMonitorBackoffPullRequests, nil)
}

func repositoryMonitorBackoffInventoryHarnessWith(t *testing.T, name, pullRequests string, configure func(*corev1alpha1.RepositoryMonitor)) (*RepositoryMonitorReconciler, *corev1alpha1.RepositoryMonitor, *storageclient.Client) {
	t.Helper()
	db := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	if configure != nil {
		configure(monitor)
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, pullRequests)
	t.Cleanup(server.Close)
	return &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}, monitor, db
}

func seedRepositoryMonitorFailedReviews(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor, count int, last time.Time) {
	t.Helper()
	ctx := context.Background()
	for i := range count {
		id := fmt.Sprintf("failed-review-%d", i)
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: last.Add(time.Duration(i-count+1) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpsertMonitorItem(ctx, &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: "head7", BaseBranch: "main", LastReviewID: fmt.Sprintf("failed-review-%d", count-1), LastVerdict: repositoryMonitorReviewVerdictFailed, SkipReason: repositoryMonitorReviewSkipReasonTaskFailed}); err != nil {
		t.Fatal(err)
	}
}

func repositoryMonitorBackoffEvents(t *testing.T, db *storageclient.Client, monitor *corev1alpha1.RepositoryMonitor) int {
	t.Helper()
	events, _, err := db.ListMonitorEvents(context.Background(), store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: repositoryMonitorReviewFailedRepeatedlyEvent, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

func TestRepositoryMonitorInventoryBacksOffAfterFailedReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-inventory")
	seedRepositoryMonitorFailedReviews(t, db, monitor, 1, time.Now().Add(-10*time.Second))

	selected, created, skipped, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-1", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 0 || created != 0 || skipped != 1 {
		t.Fatalf("inventory during backoff: selected=%d created=%d skipped=%d err=%v", selected, created, skipped, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || item.SkipReason != repositoryMonitorSkipReasonReviewBackoff || item.LastVerdict != repositoryMonitorReviewVerdictFailed {
		t.Fatalf("item = %+v err=%v, want review_backoff", item, err)
	}
	status, description, err := r.repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: 7, HeadSHA: "head7", State: repositoryMonitorItemStateOpen}, item)
	if err != nil || status != repositoryMonitorStatusPending || !strings.Contains(description, "retrying after") {
		t.Fatalf("readiness = %q %q err=%v, want pending backoff description", status, description, err)
	}
}

func TestRepositoryMonitorInventoryRetriesAfterBackoffElapses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-elapsed")
	seedRepositoryMonitorFailedReviews(t, db, monitor, 1, time.Now().Add(-2*time.Minute))

	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-1", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 1 || created != 1 {
		t.Fatalf("inventory after backoff: selected=%d created=%d err=%v", selected, created, err)
	}
}

func TestRepositoryMonitorInventoryNeedsHumanAfterMaxFailedAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-exhausted")
	seedRepositoryMonitorFailedReviews(t, db, monitor, 3, time.Now().Add(-48*time.Hour))

	for _, runID := range []string{"poll-1", "poll-2"} {
		selected, created, skipped, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: runID, TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
		if err != nil || selected != 0 || created != 0 || skipped != 1 {
			t.Fatalf("%s: selected=%d created=%d skipped=%d err=%v", runID, selected, created, skipped, err)
		}
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || item.SkipReason != repositoryMonitorSkipReasonReviewFailedRepeatedly || item.LastVerdict != repositoryMonitorReviewVerdictNeedsHuman {
		t.Fatalf("item = %+v err=%v, want needs_human review_failed_repeatedly", item, err)
	}
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 1 {
		t.Fatalf("review_failed_repeatedly events = %d, want exactly 1 across two polls", got)
	}
	status, description, err := r.repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: 7, HeadSHA: "head7", State: repositoryMonitorItemStateOpen}, item)
	if err != nil || status != repositoryMonitorStatusFailure || !strings.Contains(description, "Review failed 3 times") {
		t.Fatalf("readiness = %q %q err=%v, want failure for repeated review failures", status, description, err)
	}

	if err := db.CreateCommandEvent(ctx, &store.CommandEvent{ID: "review-again", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, Intent: repositoryMonitorCommandIntentReview, Source: "issue_comment", Status: repositoryMonitorCommandCompleted, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-3", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 1 || created != 1 {
		t.Fatalf("after review command: selected=%d created=%d err=%v, want a new review", selected, created, err)
	}
}

func TestRepositoryMonitorInventoryExhaustedHeadIsNotHiddenByOverLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pullRequests := `[
		{"number":3,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"other","sha":"head3","repo":{"full_name":"orka-agents/orka"}}},
		{"number":7,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"head7","repo":{"full_name":"orka-agents/orka"}}}
	]`
	r, monitor, db := repositoryMonitorBackoffInventoryHarnessWith(t, "backoff-over-limit", pullRequests, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Targets.PullRequests.MaxPerRun = new(int32(1))
	})
	seedRepositoryMonitorFailedReviews(t, db, monitor, 3, time.Now().Add(-48*time.Hour))

	selected, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-1", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 1 || created != 1 {
		t.Fatalf("poll-1: selected=%d created=%d err=%v, want the other pull request reviewed", selected, created, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || item.SkipReason != repositoryMonitorSkipReasonReviewFailedRepeatedly || item.LastVerdict != repositoryMonitorReviewVerdictNeedsHuman {
		t.Fatalf("item = %+v err=%v, want needs_human even when the run is over its limit", item, err)
	}
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 1 {
		t.Fatalf("review_failed_repeatedly events = %d, want 1", got)
	}
}

func TestRepositoryMonitorReviewFailedRepeatedlyEventIsOncePerExhaustingFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-event-once")
	seedRepositoryMonitorFailedReviews(t, db, monitor, 3, time.Now().Add(-48*time.Hour))
	poll := func(runID string) {
		t.Helper()
		if _, _, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: runID, TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil {
			t.Fatal(err)
		}
	}
	poll("poll-1")
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil {
		t.Fatal(err)
	}
	item.SkipReason = repositoryMonitorSkipReasonOverLimit
	item.LastVerdict = repositoryMonitorVerdictSkipped
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	poll("poll-2")
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 1 {
		t.Fatalf("review_failed_repeatedly events = %d, want 1 after the item's skip reason changed", got)
	}
}

func TestRepositoryMonitorReviewFailedRepeatedlyEventRecordsEachExhaustionOfOneHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-event-twice")
	seedRepositoryMonitorFailedReviews(t, db, monitor, 3, time.Now().Add(-48*time.Hour))
	poll := func(runID string) {
		t.Helper()
		if _, _, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: runID, TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil {
			t.Fatal(err)
		}
	}
	poll("poll-1")
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 1 {
		t.Fatalf("review_failed_repeatedly events = %d, want 1 after the first exhaustion", got)
	}
	for i := range 3 {
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: fmt.Sprintf("later-failed-review-%d", i), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: "head7", Verdict: repositoryMonitorReviewVerdictFailed, FindingsJSON: "[]", CreatedAt: time.Now().Add(time.Minute + time.Duration(i)*time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	poll("poll-2")
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 2 {
		t.Fatalf("review_failed_repeatedly events = %d, want 2 after the same head exhausted its attempts again", got)
	}
	poll("poll-3")
	if got := repositoryMonitorBackoffEvents(t, db, monitor); got != 2 {
		t.Fatalf("review_failed_repeatedly events = %d, want 2 after an unchanged poll", got)
	}
}

func TestRepositoryMonitorFailedReviewTaskBacksOffNextInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, monitor, db := repositoryMonitorBackoffInventoryHarness(t, "backoff-ingest")
	task := repositoryMonitorReviewIngestTestTask("failed-review-task", monitor.Name, 7, "head7")
	task.Status = corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseFailed, Message: "PromptFailed: provider returned 429"}
	if err := r.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMonitorItem(ctx, &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: "head7", BaseBranch: "main", LastReviewID: task.Name, LastVerdict: repositoryMonitorRunPhaseQueued}); err != nil {
		t.Fatal(err)
	}
	ingested, _, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	if err != nil || !ingested {
		t.Fatalf("ingest = %v err=%v, want the failed review recorded", ingested, err)
	}
	selected, created, skipped, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll-1", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka")
	if err != nil || selected != 0 || created != 0 || skipped != 1 {
		t.Fatalf("inventory after a failed review Task: selected=%d created=%d skipped=%d err=%v, want backoff", selected, created, skipped, err)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "7")
	if err != nil || item.SkipReason != repositoryMonitorSkipReasonReviewBackoff {
		t.Fatalf("item = %+v err=%v, want review_backoff", item, err)
	}
}

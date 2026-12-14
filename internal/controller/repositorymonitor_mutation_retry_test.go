package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type mutationSettleFailStore struct {
	store.RepositoryMonitorStore
	failOn int
	calls  int
}

func (s *mutationSettleFailStore) UpdateGitHubMutationRecord(ctx context.Context, record *store.GitHubMutationRecord) error {
	s.calls++
	if s.calls == s.failOn {
		return errors.New("controller stopped before the mutation settled")
	}
	return s.RepositoryMonitorStore.UpdateGitHubMutationRecord(ctx, record)
}

func (f *mutationRecoveryFixture) seedPlannedIssue(t *testing.T) (*store.MonitorItem, *store.ActionRecord) {
	t.Helper()
	return f.seedPlannedIssueNumber(t, 44)
}

func (f *mutationRecoveryFixture) seedPlannedIssueNumber(t *testing.T, number int64) (*store.MonitorItem, *store.ActionRecord) {
	t.Helper()
	key := strconv.FormatInt(number, 10)
	record := &store.ActionRecord{ID: "plan-" + key, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, Number: number, CommandEventID: "cmd-plan-" + key, ActionKind: repositoryMonitorIssueActionPlan, Summary: "Plan summary"}
	if err := f.db.CreateActionRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: key, Number: number, State: "open", WorkflowPhase: repositoryMonitorIssuePhasePlanned, LastActionID: record.ID, LastActionKind: record.ActionKind}
	if err := f.db.UpsertMonitorItem(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	return item, record
}

func (f *mutationRecoveryFixture) ageMutation(t *testing.T, id string) {
	t.Helper()
	row := f.mutation(t, id)
	attempted := time.Now().Add(-time.Hour)
	row.PendingAt = &attempted
	if err := f.db.UpdateGitHubMutationRecord(t.Context(), row); err != nil {
		t.Fatal(err)
	}
}

func (f *mutationRecoveryFixture) storedItem(t *testing.T) *store.MonitorItem {
	t.Helper()
	item, err := f.db.GetMonitorItem(t.Context(), f.monitor.Namespace, f.monitor.Name, repositoryMonitorIssueKind, "44")
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func (f *mutationRecoveryFixture) freshReconciler() *RepositoryMonitorReconciler {
	return &RepositoryMonitorReconciler{Client: f.reconciler.Client, Store: f.db, ResultStore: f.reconciler.ResultStore, GitHubAPIBaseURL: f.reconciler.GitHubAPIBaseURL}
}

func TestRepositoryMonitorReconcileAdoptsStatusCommentInterruptedAfterGitHubAccepted(t *testing.T) {
	f := newMutationRecoveryFixture(t, "interrupted-status")
	f.github.keepWrites = true
	item, record := f.seedPlannedIssue(t)
	createID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation)
	f.reconciler.Store = &mutationSettleFailStore{RepositoryMonitorStore: f.db, failOn: 1}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded although the controller stopped before settling")
	}
	if f.github.posts != 1 || f.mutation(t, createID).Status != repositoryMonitorAutomergeStateStarted || f.storedItem(t).StatusCommentID != "" {
		t.Fatalf("posts = %d, want GitHub to have accepted one comment that the controller never recorded", f.github.posts)
	}
	f.ageMutation(t, createID)

	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(f.monitor, f.forgeSecret)...).Build()
	fresh := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: f.db, GitHubAPIBaseURL: f.reconciler.GitHubAPIBaseURL}
	if _, err := fresh.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.monitor.Namespace, Name: f.monitor.Name}}); err != nil {
		t.Fatalf("reconcile error = %v", err)
	}

	if f.github.posts != 1 || f.github.patches != 1 || f.github.lookups != 1 {
		t.Fatalf("posts = %d, patches = %d, lookups = %d, want the accepted comment found and updated without a second post", f.github.posts, f.github.patches, f.github.lookups)
	}
	if got := f.storedItem(t); got.StatusCommentID != "7001" {
		t.Fatalf("status comment ID = %q, want the accepted comment 7001", got.StatusCommentID)
	}
	if got := f.mutation(t, createID); got.Status != repositoryMonitorMutationStatusSuperseded || got.ExternalID != "" {
		t.Fatalf("interrupted create row = (%q, %q), want it closed as superseded without an attributed comment", got.Status, got.ExternalID)
	}
	updateID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusUpdateOperation)
	if got := f.mutation(t, updateID); got.Status != repositoryMonitorRunPhaseSucceeded || got.ExternalID != "7001" {
		t.Fatalf("update row = (%q, %q), want succeeded on comment 7001", got.Status, got.ExternalID)
	}
}

func TestRepositoryMonitorRetryPostsStatusCommentAfterTransientFailure(t *testing.T) {
	f := newMutationRecoveryFixture(t, "transient-status")
	item, record := f.seedPlannedIssue(t)
	createID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation)
	f.github.postStatus = http.StatusBadGateway

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a 502")
	}
	f.github.postStatus = 0
	f.ageMutation(t, createID)

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.posts != 2 || f.github.lookups != 1 {
		t.Fatalf("posts = %d, lookups = %d, want one retried post after a lookup that found nothing", f.github.posts, f.github.lookups)
	}
	if got := f.mutation(t, createID); got.Status != repositoryMonitorRunPhaseSucceeded || got.ExternalID != "7001" {
		t.Fatalf("create row = (%q, %q), want succeeded with 7001", got.Status, got.ExternalID)
	}
	if got := f.storedItem(t); got.StatusCommentID != "7001" || got.WorkflowPhase != repositoryMonitorIssuePhasePlanned {
		t.Fatalf("item = (%q, %q), want comment 7001 and the planned phase kept", got.StatusCommentID, got.WorkflowPhase)
	}
	if !strings.Contains(f.github.postedBodies[1], "Plan summary") {
		t.Fatalf("retried body = %q, want the current plan status", f.github.postedBodies[1])
	}
}

func TestRepositoryMonitorRetryLeavesUnsettledMutationsItMustNotTouch(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-skips")
	item, _ := f.seedPlannedIssue(t)
	now := time.Now()
	inFlight := abandonedMutation("ghmut-in-flight", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item)
	inFlight.PendingAt, inFlight.CreatedAt = &now, now
	f.seedMutation(t, inFlight)
	backingOff := abandonedMutation("ghmut-backing-off", repositoryMonitorIssueStatusUpdateOperation, repositoryMonitorRunPhaseFailed, item)
	backingOff.TargetNumber = 45
	created, attempted := now.Add(-3*time.Hour), now.Add(-time.Hour)
	backingOff.CreatedAt, backingOff.PendingAt = created, &attempted
	f.seedMutation(t, backingOff)
	expired := abandonedMutation("ghmut-expired", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseFailed, item)
	expired.TargetNumber = 46
	old := now.Add(-repositoryMonitorMutationRetryHorizon - time.Hour)
	expired.CreatedAt, expired.PendingAt = old, &old
	f.seedMutation(t, expired)
	askReply := abandonedMutation("ghmut-ask-failed", repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseFailed, item)
	askReply.Reason, askReply.TargetNumber = repositoryMonitorAskReplyReason, 47
	f.seedMutation(t, askReply)
	f.seedPlannedIssueNumber(t, 48)
	preUpgrade := abandonedMutation("ghmut-pre-upgrade", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item)
	preUpgrade.TargetNumber, preUpgrade.PendingAt, preUpgrade.CreatedAt = 48, nil, now.Add(-time.Hour)
	f.seedMutation(t, preUpgrade)

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.posts != 0 || f.github.patches != 0 || f.github.lookups != 0 {
		t.Fatalf("posts = %d, patches = %d, lookups = %d, want no GitHub calls", f.github.posts, f.github.patches, f.github.lookups)
	}
	for id, want := range map[string]string{
		"ghmut-in-flight":   repositoryMonitorAutomergeStateStarted,
		"ghmut-backing-off": repositoryMonitorRunPhaseFailed,
		"ghmut-expired":     repositoryMonitorRunPhaseFailed,
		"ghmut-ask-failed":  repositoryMonitorRunPhaseFailed,
		"ghmut-pre-upgrade": repositoryMonitorAutomergeStateStarted,
	} {
		if got := f.mutation(t, id).Status; got != want {
			t.Fatalf("%s status = %q, want %q", id, got, want)
		}
	}
}

func TestRepositoryMonitorRetrySweepRunsOncePerGraceWindow(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-throttle")
	item, record := f.seedPlannedIssue(t)
	f.github.postStatus = http.StatusBadGateway
	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
		t.Fatal("upsert succeeded despite a 502")
	}
	createID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation)
	f.ageMutation(t, createID)

	fresh := f.freshReconciler()
	fresh.retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)
	f.ageMutation(t, createID)
	fresh.retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.posts != 2 {
		t.Fatalf("posts = %d, want the first failure plus one retry within a grace window", f.github.posts)
	}
}

func TestRepositoryMonitorRetrySupersedesStatusRowsWithoutAnIssueItem(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-no-item")
	item := &store.MonitorItem{Kind: repositoryMonitorIssueKind, Number: 99}
	f.seedMutation(t, abandonedMutation("ghmut-orphan", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseFailed, item))

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if got := f.mutation(t, "ghmut-orphan"); got.Status != repositoryMonitorMutationStatusSuperseded {
		t.Fatalf("orphan row status = %q, want superseded", got.Status)
	}
	if f.github.posts+f.github.patches+f.github.lookups != 0 {
		t.Fatal("retry called GitHub for an issue the monitor no longer tracks")
	}
}

func TestRepositoryMonitorStatusCommentUsesSavedCommentFoundBeforeHistoryCap(t *testing.T) {
	f := newMutationRecoveryFixture(t, "found-before-cap")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	endless := &endlessHistoryStore{RepositoryMonitorStore: f.db, firstPage: &store.GitHubMutationRecord{
		ID: "ghmut-status-create", Operation: repositoryMonitorIssueStatusCreateOperation, Reason: repositoryMonitorIssueStatusCommentReason,
		Status: repositoryMonitorRunPhaseSucceeded, ExternalID: "5005", GitHubURL: "https://github.com/orka-agents/orka/issues/44#issuecomment-5005",
	}}
	f.reconciler.Store = endless

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v", err)
	}
	if endless.calls != 1 || f.github.posts != 0 || len(f.github.patchPaths) != 1 || !strings.HasSuffix(f.github.patchPaths[0], "/issues/comments/5005") {
		t.Fatalf("history reads = %d, posts = %d, patched %v, want the saved comment 5005 patched after one page", endless.calls, f.github.posts, f.github.patchPaths)
	}
}

func TestRepositoryMonitorStatusCommentHistoryEndingOnAFullPageIsComplete(t *testing.T) {
	f := newMutationRecoveryFixture(t, "full-final-page")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	for i := range repositoryMonitorMutationHistoryLimit * repositoryMonitorMutationHistoryMaxPages {
		ask := abandonedMutation("ghmut-ask-"+strconv.Itoa(i), repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseSucceeded, item)
		ask.Reason, ask.ExternalID = repositoryMonitorAskReplyReason, strconv.Itoa(1000+i)
		f.seedMutation(t, ask)
	}

	if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err != nil {
		t.Fatalf("upsert error = %v, want the exactly full history accepted as complete", err)
	}
	if f.github.posts != 1 {
		t.Fatalf("posts = %d, want the first status comment created", f.github.posts)
	}
}

func TestRepositoryMonitorStatusCommentDefersWhileAnotherCreateIsInFlight(t *testing.T) {
	f := newMutationRecoveryFixture(t, "sibling-in-flight")
	item, record, _ := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
	record.ID = "implementation-44"
	now := time.Now()
	sibling := abandonedMutation("ghmut-plan-create", repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item)
	sibling.PendingAt, sibling.CreatedAt = &now, now
	f.seedMutation(t, sibling)

	err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record)
	if !errors.Is(err, errRepositoryMonitorMutationInFlight) {
		t.Fatalf("upsert error = %v, want the in-flight sentinel", err)
	}
	if got := repositoryMonitorRunFailureState(err); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("failure state = %q, want %q", got, repositoryMonitorRunRetryScheduled)
	}
	if f.github.posts != 0 || f.github.lookups != 1 {
		t.Fatalf("posts = %d, lookups = %d, want a lookup and no post while another create is in flight", f.github.posts, f.github.lookups)
	}
}

func TestRepositoryMonitorStatusCommentRetryRecreatesDeletedCommentAfterFailedReplacement(t *testing.T) {
	for _, origin := range []string{"adopted", "saved"} {
		t.Run(origin, func(t *testing.T) {
			f := newMutationRecoveryFixture(t, "failed-replacement-"+origin)
			item, record, mutationID := issueStatusRecoveryInputs(f, repositoryMonitorIssueStatusCreateOperation)
			if origin == "adopted" {
				f.seedItem(t, item)
				f.seedMutation(t, abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
				f.github.comments = []map[string]any{ownedMarkerComment(5005, f.statusMarker(), true)}
			} else {
				saved := abandonedMutation(mutationID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseSucceeded, item)
				saved.ExternalID, saved.GitHubURL = "5005", "https://github.com/orka-agents/orka/issues/44#issuecomment-5005"
				f.seedMutation(t, saved)
				item.StatusCommentID = "5005"
				f.seedItem(t, item)
			}
			f.github.patchStatus = http.StatusNotFound
			f.github.postStatus = http.StatusInternalServerError

			if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(t.Context(), f.monitor, item, record); err == nil {
				t.Fatal("upsert succeeded despite a failed replacement")
			}
			if f.github.posts != 1 {
				t.Fatalf("posts = %d, want one failed replacement", f.github.posts)
			}
			f.github.comments = nil
			f.github.postStatus = 0
			reloaded := f.storedItem(t)
			if reloaded.StatusCommentID != "" {
				t.Fatalf("stored comment ID = %q, want the deleted comment cleared", reloaded.StatusCommentID)
			}

			if err := f.reconciler.upsertRepositoryMonitorIssueStatusComment(context.Background(), f.monitor, reloaded, record); err != nil {
				t.Fatalf("retry upsert error = %v", err)
			}
			if f.github.posts != 2 || reloaded.StatusCommentID != "7001" {
				t.Fatalf("posts = %d, comment ID = %q, want the replacement 7001 created on the retry", f.github.posts, reloaded.StatusCommentID)
			}
			if got := f.storedItem(t); got.StatusCommentID != "7001" {
				t.Fatalf("stored comment ID = %q, want 7001", got.StatusCommentID)
			}
		})
	}
}

func externalRetryRepair(t *testing.T, f *mutationRecoveryFixture) (*store.RepairJob, *corev1alpha1.Task) {
	t.Helper()
	f.monitor.Spec.Repair.Enabled = true
	f.monitor.Spec.Repair.ExternalComments = corev1alpha1.RepositoryMonitorRepairExternalCommentsSpec{Enabled: true, ResolveBots: true}
	job := externalReplyRecoveryJob()
	job.ID, job.MonitorNamespace, job.MonitorName = "repair-12", f.monitor.Namespace, f.monitor.Name
	job.Intent, job.Phase, job.TaskName = repositoryMonitorCommandIntentFix, repositoryMonitorRepairPhaseSucceeded, "repair-task-12"
	if err := f.db.CreateRepairJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]any{"externalReviewThreads": []repositoryMonitorExternalReviewThread{
		{ThreadID: "PRRT_1", Author: "coderabbitai[bot]", IsBot: true, Revision: "rev-1"},
		{ThreadID: "PRRT_2", Author: "coderabbitai[bot]", IsBot: true, Revision: "rev-2"},
	}})
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: f.monitor.Namespace, Name: job.TaskName, UID: types.UID("uid-" + job.TaskName)}, Spec: corev1alpha1.TaskSpec{Prompt: "Repair" + repositoryMonitorRepairPromptInputMarker + string(input)}}
	f.seedMutation(t, &store.GitHubMutationRecord{ID: repositoryMonitorRepairPushMutationID(job.ID), Operation: pushBranchAction, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, RequestDigest: repositoryMonitorRepairTaskDigest(task), Status: repositoryMonitorRunPhaseSucceeded, CreatedAt: time.Now()})
	results, ok := f.db.(store.ResultStore)
	if !ok {
		t.Fatal("test store does not keep task results")
	}
	result, _ := json.Marshal(repositoryMonitorRepairExternalResult{AddressedThreads: []repositoryMonitorAddressedThread{
		{ThreadID: "PRRT_1", Status: repositoryMonitorExternalThreadStatusFixed, Note: "Added a nil check."},
		{ThreadID: "PRRT_2", Status: repositoryMonitorExternalThreadStatusFixed, Note: "Renamed the helper."},
	}})
	if err := results.SaveResult(t.Context(), task.Namespace, task.Name, result); err != nil {
		t.Fatal(err)
	}
	f.reconciler.ResultStore = results
	f.github.headSHA = job.PushedSHA
	return job, task
}

func externalRetryClient(t *testing.T, f *mutationRecoveryFixture, objects ...runtime.Object) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	f.reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(append(objects, f.forgeSecret)...).Build()
}

func TestRepositoryMonitorRetryAdoptsExternalReplyInterruptedAfterGitHubAccepted(t *testing.T) {
	f := newMutationRecoveryFixture(t, "interrupted-reply")
	f.github.keepWrites = true
	job, task := externalRetryRepair(t, f)
	externalRetryClient(t, f, task)
	f.reconciler.Store = &mutationSettleFailStore{RepositoryMonitorStore: f.db, failOn: 1}

	f.reconciler.replyExternalReviewThreadsAfterRepairBestEffort(t.Context(), f.monitor, job, task)
	replyID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
	if f.github.replies != 2 || f.github.resolves != 1 || f.mutation(t, replyID).Status != repositoryMonitorAutomergeStateStarted {
		t.Fatalf("replies = %d, resolves = %d, want the first reply accepted but never recorded and only the second thread resolved", f.github.replies, f.github.resolves)
	}
	f.ageMutation(t, replyID)

	fresh := f.freshReconciler()
	if next := fresh.retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor); next != 0 {
		t.Fatalf("next retry = %s, want none once the reply settled", next)
	}

	if f.github.replies != 2 || f.github.lookups != 1 || f.github.resolves != 1 {
		t.Fatalf("replies = %d, lookups = %d, resolves = %d, want the accepted reply adopted and no resolution from a delayed retry", f.github.replies, f.github.lookups, f.github.resolves)
	}
	if got := f.mutation(t, replyID); got.Status != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("reply row status = %q, want succeeded", got.Status)
	}
	if _, err := f.db.GetGitHubMutationRecord(t.Context(), f.monitor.Namespace, repositoryMonitorExternalResolveMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve row lookup error = %v, want no resolution attempted on retry", err)
	}
	if _, err := f.db.GetGitHubMutationRecord(t.Context(), f.monitor.Namespace, repositoryMonitorExternalAckMutationID(f.monitor, job.PRNumber, "PRRT_1", "rev-1")); err != nil {
		t.Fatalf("thread revision acknowledgement: %v", err)
	}
}

func TestRepositoryMonitorRetrySupersedesAFailedResolutionWithoutResolving(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-resolution")
	job, task := externalRetryRepair(t, f)
	externalRetryClient(t, f, task)
	for _, thread := range []string{"PRRT_1", "PRRT_2"} {
		f.seedMutation(t, &store.GitHubMutationRecord{ID: repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, thread, job.HeadSHA), Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, ExternalID: job.PushedSHA, Reason: thread, Status: repositoryMonitorRunPhaseSucceeded, CreatedAt: time.Now()})
	}
	resolveID := repositoryMonitorExternalResolveMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
	longAgo := time.Now().Add(-time.Hour)
	f.seedMutation(t, &store.GitHubMutationRecord{ID: resolveID, Operation: repositoryMonitorExternalResolveOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, ExternalID: job.PushedSHA, Reason: "PRRT_1", Status: repositoryMonitorRunPhaseFailed, PendingAt: &longAgo, CreatedAt: longAgo})

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.resolves+f.github.replies != 0 {
		t.Fatalf("resolves = %d, replies = %d, want a delayed retry to neither resolve nor reply again", f.github.resolves, f.github.replies)
	}
	if got := f.mutation(t, resolveID); got.Status != repositoryMonitorMutationStatusSuperseded {
		t.Fatalf("resolve row status = %q, want superseded", got.Status)
	}
}

func TestRepositoryMonitorRetrySupersedesRowsOfAReplacementRepairTask(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-replacement-task")
	job, task := externalRetryRepair(t, f)
	replacement := task.DeepCopy()
	replacement.UID = types.UID("uid-replacement")
	externalRetryClient(t, f, replacement)
	replyID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
	longAgo := time.Now().Add(-time.Hour)
	f.seedMutation(t, &store.GitHubMutationRecord{ID: replyID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, ExternalID: job.PushedSHA, Reason: "PRRT_1", Status: repositoryMonitorRunPhaseFailed, PendingAt: &longAgo, CreatedAt: longAgo})

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if got := f.mutation(t, replyID); got.Status != repositoryMonitorMutationStatusSuperseded {
		t.Fatalf("reply row status = %q, want superseded when the Task under the repair's name is not the original", got.Status)
	}
	if f.github.replies+f.github.lookups+f.github.resolves != 0 {
		t.Fatal("retry replayed a write from a replacement Task")
	}
}

func TestRepositoryMonitorExternalReplyRetryStopsWhenGitHubIsUnavailable(t *testing.T) {
	f := newMutationRecoveryFixture(t, "replies-outage")
	job, task := externalRetryRepair(t, f)
	externalRetryClient(t, f, task)
	longAgo := time.Now().Add(-time.Hour)
	for _, thread := range []string{"PRRT_1", "PRRT_2"} {
		f.seedMutation(t, &store.GitHubMutationRecord{ID: repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, thread, job.HeadSHA), Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, ExternalID: job.PushedSHA, Reason: thread, Status: repositoryMonitorRunPhaseFailed, PendingAt: &longAgo, CreatedAt: longAgo})
	}
	f.github.replyStatus, f.github.replyFails = http.StatusBadGateway, 2

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.replies != 1 {
		t.Fatalf("replies = %d, want the retry to skip the second thread after GitHub answered 502", f.github.replies)
	}
}

func TestRepositoryMonitorExternalRepliesAfterRepairContinuePastAFailedThread(t *testing.T) {
	f := newMutationRecoveryFixture(t, "replies-best-effort")
	job, task := externalRetryRepair(t, f)
	externalRetryClient(t, f, task)
	f.github.replyStatus, f.github.replyFails = http.StatusBadGateway, 1

	f.reconciler.replyExternalReviewThreadsAfterRepairBestEffort(t.Context(), f.monitor, job, task)

	if f.github.replies != 2 || f.github.resolves != 1 {
		t.Fatalf("replies = %d, resolves = %d, want the second thread replied to and resolved after the first reply failed", f.github.replies, f.github.resolves)
	}
}

func TestRepositoryMonitorGraphQLRateLimitStopsTheRetryPass(t *testing.T) {
	if !repositoryMonitorGitHubUnavailable(&repositoryMonitorGraphQLError{Type: "RATE_LIMITED", Message: "API rate limit exceeded"}) {
		t.Fatal("a rate-limited GraphQL write did not stop the retry pass")
	}
	if repositoryMonitorGitHubUnavailable(&repositoryMonitorGraphQLError{Type: "NOT_FOUND", Message: "Could not resolve to a node"}) {
		t.Fatal("a GraphQL NOT_FOUND stopped the retry pass")
	}
	if repositoryMonitorGitHubUnavailable(errors.Join(store.ErrConflict, errRepositoryMonitorMutationInFlight)) {
		t.Fatal("an in-flight conflict stopped the retry pass")
	}
}

func TestRepositoryMonitorRetrySupersedesExternalRowsWithoutTheirRepair(t *testing.T) {
	f := newMutationRecoveryFixture(t, "reply-no-repair")
	job, _ := externalRetryRepair(t, f)
	externalRetryClient(t, f)
	replyID := repositoryMonitorExternalReplyMutationID(f.monitor, job.PRNumber, "PRRT_1", job.HeadSHA)
	longAgo := time.Now().Add(-time.Hour)
	f.seedMutation(t, &store.GitHubMutationRecord{ID: replyID, Operation: repositoryMonitorExternalReplyOperation, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: job.PRNumber, TargetSHA: job.HeadSHA, ExternalID: job.PushedSHA, Reason: "PRRT_1", Status: repositoryMonitorAutomergeStateStarted, PendingAt: &longAgo, CreatedAt: longAgo})

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if got := f.mutation(t, replyID); got.Status != repositoryMonitorMutationStatusSuperseded {
		t.Fatalf("reply row status = %q, want superseded once its repair task is gone", got.Status)
	}
	if f.github.replies+f.github.lookups+f.github.resolves != 0 {
		t.Fatal("retry called GitHub for a reply it can no longer render")
	}
}

func TestRepositoryMonitorRetryBacksOffAfterAFailureBeforeAnyMutation(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-lookup-backoff")
	item, record := f.seedPlannedIssue(t)
	createID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation)
	f.seedMutation(t, abandonedMutation(createID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	f.github.lookupStatus = http.StatusNotFound

	fresh := f.freshReconciler()
	fresh.retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)
	if f.github.lookups != 1 {
		t.Fatalf("lookups = %d, want 1 on the first pass", f.github.lookups)
	}
	delete(fresh.mutationRetryAt, repositoryMonitorMutationRetryKey(f.monitor))
	if next := fresh.retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor); next < repositoryMonitorMutationGraceWindow(fresh) {
		t.Fatalf("next retry = %s, want the reconcile requeued no sooner than the grace window", next)
	}

	if f.github.lookups != 1 || f.github.posts != 0 {
		t.Fatalf("lookups = %d, posts = %d, want the failed issue left to back off on the next pass", f.github.lookups, f.github.posts)
	}
	if got := f.mutation(t, createID); got.Status != repositoryMonitorAutomergeStateStarted {
		t.Fatalf("create row status = %q, want it left started", got.Status)
	}
}

func TestRepositoryMonitorRetryStopsThePassWhenGitHubIsUnavailable(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-outage")
	for _, number := range []int64{44, 45} {
		item, record := f.seedPlannedIssueNumber(t, number)
		f.seedMutation(t, abandonedMutation("ghmut-"+repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation), repositoryMonitorIssueStatusCreateOperation, repositoryMonitorAutomergeStateStarted, item))
	}
	f.github.lookupStatus = http.StatusBadGateway

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.lookups != 1 || f.github.posts != 0 {
		t.Fatalf("lookups = %d, posts = %d, want the pass to stop after the first unavailable response", f.github.lookups, f.github.posts)
	}
}

func TestRepositoryMonitorRetryFindsStatusRowsBehindAFullPageOfAskReplyFailures(t *testing.T) {
	f := newMutationRecoveryFixture(t, "retry-behind-asks")
	item, record := f.seedPlannedIssue(t)
	createID := "ghmut-" + repositoryMonitorShortHash(record.ID+"|"+repositoryMonitorIssueStatusCreateOperation)
	status := abandonedMutation(createID, repositoryMonitorIssueStatusCreateOperation, repositoryMonitorRunPhaseFailed, item)
	f.seedMutation(t, status)
	for i := range repositoryMonitorMutationHistoryLimit + 1 {
		ask := abandonedMutation("ghmut-ask-"+strconv.Itoa(i), repositoryMonitorAskReplyOperation, repositoryMonitorRunPhaseFailed, item)
		ask.Reason, ask.TargetNumber = repositoryMonitorAskReplyReason, int64(100+i)
		ask.CreatedAt = time.Now().Add(-time.Duration(i+1) * time.Second)
		f.seedMutation(t, ask)
	}

	f.freshReconciler().retryRepositoryMonitorAbandonedMutations(t.Context(), f.monitor)

	if f.github.posts != 1 {
		t.Fatalf("posts = %d, want the status comment behind the ask reply failures retried", f.github.posts)
	}
	if got := f.mutation(t, createID); got.Status != repositoryMonitorRunPhaseSucceeded {
		t.Fatalf("status create row = %q, want succeeded", got.Status)
	}
}

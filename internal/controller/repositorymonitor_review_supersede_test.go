package controller

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

const (
	supersedeTestOldHead = "sha-old"
	supersedeTestNewHead = "sha-new"
	supersedeTestReview  = "monrev-old-review"
)

type supersedeTestEnv struct {
	monitor    *corev1alpha1.RepositoryMonitor
	reconciler *RepositoryMonitorReconciler
	client     client.Client
	store      store.RepositoryMonitorStore
	review     *corev1alpha1.Task
	validation *corev1alpha1.Task

	mu        sync.Mutex
	listHead  string
	freshHead string
	posts     int
}

type supersedeTestOptions struct {
	listHead     string
	freshHead    string
	itemHead     string
	reviewHead   string
	reviewPhase  corev1alpha1.TaskPhase
	annotations  map[string]string
	trigger      string
	interceptors *interceptor.Funcs
}

func supersedeTestPullRequest(head string) string {
	return fmt.Sprintf(`{"number":1,"title":"Feature","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"alice"},"base":{"ref":"main","sha":"base1","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}`, head)
}

func newSupersedeTestEnv(t *testing.T, name string, opts supersedeTestOptions) *supersedeTestEnv {
	t.Helper()
	ctx := context.Background()
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	monitor.Spec.Branch = repositoryMonitorTestDefaultBranch
	monitor.Spec.Review.Trigger = opts.trigger
	env := &supersedeTestEnv{monitor: monitor, listHead: opts.listHead, freshHead: opts.freshHead}
	if env.freshHead == "" {
		env.freshHead = env.listHead
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		env.mu.Lock()
		listHead, freshHead := env.listHead, env.freshHead
		if req.Method != http.MethodGet && req.URL.Path != "/graphql" && !strings.Contains(req.URL.Path, "/statuses/") {
			env.posts++
		}
		env.mu.Unlock()
		list := "[" + supersedeTestPullRequest(listHead) + "]"
		if req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(supersedeTestPullRequest(freshHead)))
			return
		}
		if repositoryMonitorInventoryServerRoutesReviewContext(t, w, req, list) {
			return
		}
		if req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(list))
			return
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(server.Close)

	review := repositoryMonitorReviewIngestTestTask(supersedeTestReview, monitor.Name, 1, opts.reviewHead)
	repositoryMonitorBindValidationForTest(review)
	review.Status = corev1alpha1.TaskStatus{Phase: opts.reviewPhase}
	maps.Copy(review.Annotations, opts.annotations)
	validation := repositoryMonitorValidationTaskForTest(monitor, review, corev1alpha1.TaskPhaseRunning, opts.reviewHead)
	validation.UID = "validation-uid"
	env.review, env.validation = review, validation

	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret, review, validation)...)
	if opts.interceptors != nil {
		builder = builder.WithInterceptorFuncs(*opts.interceptors)
	}
	env.client = builder.Build()
	db := setupControllerSQLiteStore(t)
	env.store = db
	env.reconciler = &RepositoryMonitorReconciler{Client: env.client, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}

	itemHead := opts.itemHead
	if itemHead == "" {
		itemHead = opts.reviewHead
	}
	item := repositoryMonitorItemFromPullRequest(monitor, repositoryMonitorPullRequest{Number: 1, State: "open", BaseBranch: "main", HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadSHA: itemHead}, nil)
	item.LastReviewID, item.LastVerdict = review.Name, repositoryMonitorRunPhaseQueued
	require.NoError(t, db.UpsertMonitorItem(ctx, item))
	return env
}

func (e *supersedeTestEnv) inventory(t *testing.T, id string) {
	t.Helper()
	run := &store.MonitorRun{ID: id, MonitorNamespace: e.monitor.Namespace, MonitorName: e.monitor.Name, TargetKind: repositoryMonitorPullRequestKind}
	_, _, _, err := e.reconciler.processPullRequestInventory(context.Background(), e.monitor, run, "orka-agents", "orka")
	require.NoError(t, err)
}

func (e *supersedeTestEnv) cancelRequested(t *testing.T, task *corev1alpha1.Task) (string, bool) {
	t.Helper()
	current := &corev1alpha1.Task{}
	require.NoError(t, e.client.Get(context.Background(), client.ObjectKeyFromObject(task), current))
	message, ok := current.Annotations[labels.AnnotationCancelRequested]
	return message, ok
}

func (e *supersedeTestEnv) supersededEvents(t *testing.T) []store.MonitorEvent {
	t.Helper()
	events, _, err := e.store.ListMonitorEvents(context.Background(), store.MonitorEventFilter{Namespace: e.monitor.Namespace, MonitorName: e.monitor.Name, EventType: repositoryMonitorReviewSupersededEvent, Limit: 10})
	require.NoError(t, err)
	return events
}

func (e *supersedeTestEnv) item(t *testing.T) *store.MonitorItem {
	t.Helper()
	item, err := e.store.GetMonitorItem(context.Background(), e.monitor.Namespace, e.monitor.Name, repositoryMonitorPullRequestKind, "1")
	require.NoError(t, err)
	return item
}

func (e *supersedeTestEnv) reviewTasks(t *testing.T) []corev1alpha1.Task {
	t.Helper()
	var tasks corev1alpha1.TaskList
	require.NoError(t, e.client.List(context.Background(), &tasks))
	var reviews []corev1alpha1.Task
	for _, task := range tasks.Items {
		if task.Annotations[labels.AnnotationMonitorItemKind] == repositoryMonitorPullRequestKind && task.Name != e.validation.Name {
			reviews = append(reviews, task)
		}
	}
	return reviews
}

func TestRepositoryMonitorNewHeadCancelsActiveReviewAndValidation(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-cancel", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})

	env.inventory(t, "run-new-head")

	message, ok := env.cancelRequested(t, env.review)
	require.True(t, ok, "the review of the stale head must be cancelled")
	require.Equal(t, repositoryMonitorReviewSupersededMessage, message)
	message, ok = env.cancelRequested(t, env.validation)
	require.True(t, ok, "the validation child of the stale review must be cancelled")
	require.Equal(t, repositoryMonitorReviewSupersededMessage, message)

	events := env.supersededEvents(t)
	require.Len(t, events, 1)
	require.Equal(t, supersedeTestNewHead, events[0].ItemSHA)
	require.Contains(t, events[0].MetadataJSON, supersedeTestOldHead)

	reviews := env.reviewTasks(t)
	require.Len(t, reviews, 2, "the new head must be queued for review")
	var queued *corev1alpha1.Task
	for i := range reviews {
		if reviews[i].Name != supersedeTestReview {
			queued = &reviews[i]
		}
	}
	require.NotNil(t, queued)
	require.Equal(t, supersedeTestNewHead, queued.Annotations[labels.AnnotationMonitorHeadSHA])
	_, cancelled := queued.Annotations[labels.AnnotationCancelRequested]
	require.False(t, cancelled, "the review of the current head must never be cancelled")

	item := env.item(t)
	require.Equal(t, supersedeTestNewHead, item.HeadSHA)
	require.Equal(t, queued.Name, item.LastReviewID)
	require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)

	env.inventory(t, "run-new-head-again")
	require.Len(t, env.supersededEvents(t), 1, "a second pass on the same head must not supersede again")
	_, cancelled = env.cancelRequested(t, queued)
	require.False(t, cancelled)
}

func TestRepositoryMonitorSupersededReviewIsNotIngestedOrPublished(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-no-publish", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})

	env.inventory(t, "run-new-head")
	_, ok := env.cancelRequested(t, env.review)
	require.True(t, ok)

	cancelled := &corev1alpha1.Task{}
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKeyFromObject(env.review), cancelled))
	cancelled.Status.Phase = corev1alpha1.TaskPhaseCancelled
	cancelled.Status.Message = repositoryMonitorReviewSupersededMessage
	require.NoError(t, env.client.Status().Update(context.Background(), cancelled))

	_, _, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(context.Background(), env.monitor)
	require.NoError(t, err)

	records, _, err := env.store.ListReviewRecords(context.Background(), store.ReviewRecordFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, records, "a cancelled stale review must leave no review record")
	env.mu.Lock()
	defer env.mu.Unlock()
	require.Zero(t, env.posts, "a cancelled stale review must not publish")
	require.Equal(t, repositoryMonitorRunPhaseQueued, env.item(t).LastVerdict)
}

func TestRepositoryMonitorReviewOfCurrentHeadIsNotCancelled(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-same-head", supersedeTestOptions{listHead: supersedeTestOldHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})

	env.inventory(t, "run-same-head")

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok)
	_, ok = env.cancelRequested(t, env.validation)
	require.False(t, ok)
	require.Empty(t, env.supersededEvents(t))
	require.Len(t, env.reviewTasks(t), 1)
	require.Equal(t, supersedeTestReview, env.item(t).LastReviewID)
}

func TestRepositoryMonitorSupersedeLeavesReviewsItDoesNotOwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts supersedeTestOptions
	}{
		{
			name: "review already finished",
			opts: supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseSucceeded},
		},
		{
			name: "review requested by a command",
			opts: supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: "command-1"}},
		},
		{
			name: "review requested by a label",
			opts: supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, annotations: map[string]string{labels.AnnotationMonitorReviewLabelRequest: "request-1"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newSupersedeTestEnv(t, "supersede-keep", tt.opts)
			env.inventory(t, "run-keep")
			_, ok := env.cancelRequested(t, env.review)
			require.False(t, ok)
			_, ok = env.cancelRequested(t, env.validation)
			require.False(t, ok)
			require.Empty(t, env.supersededEvents(t))
		})
	}
}

func TestRepositoryMonitorSupersedeRaceWithReviewCompletion(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	reviewReads := 0
	funcs := &interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			task, ok := obj.(*corev1alpha1.Task)
			if !ok || key.Name != supersedeTestReview {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			reviewReads++
			if reviewReads > 1 {
				task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			}
			return nil
		},
	}
	env := newSupersedeTestEnv(t, "supersede-race", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, interceptors: funcs})

	env.inventory(t, "run-race")

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok, "a review that finished before the cancellation landed must not be annotated")
	_, ok = env.cancelRequested(t, env.validation)
	require.False(t, ok)
	require.Empty(t, env.supersededEvents(t), "nothing was cancelled, so nothing is superseded")
	require.Len(t, env.reviewTasks(t), 2, "the new head is still queued")
	require.Equal(t, supersedeTestNewHead, env.item(t).HeadSHA)
}

func TestRepositoryMonitorSupersedeResumesAfterInterruptedRecord(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-resume", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseCancelled, annotations: map[string]string{labels.AnnotationCancelRequested: repositoryMonitorReviewSupersededMessage}})

	env.inventory(t, "run-resume")

	require.Len(t, env.supersededEvents(t), 1)
	require.NotEqual(t, supersedeTestReview, env.item(t).LastReviewID)
}

func TestRepositoryMonitorSupersedeSkipsOpenTriggerWithEarlierReview(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-open-trigger", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, trigger: repositoryMonitorReviewTriggerOpen})
	require.NoError(t, env.store.CreateReviewRecord(context.Background(), &store.ReviewRecord{ID: "earlier", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "sha-earlier", Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: "[]", ValidationStatus: repositoryMonitorValidationStatusNotRun}))

	env.inventory(t, "run-open-trigger")

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok, "a monitor that reviews only on open keeps the review it has")
	require.Empty(t, env.supersededEvents(t))
	require.False(t, strings.Contains(env.item(t).LastVerdict, repositoryMonitorReviewVerdictSuperseded))
}

func TestRepositoryMonitorSupersedeRequiresFreshHeadConfirmation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSupersedeTestEnv(t, "supersede-stale-list", supersedeTestOptions{listHead: supersedeTestNewHead, freshHead: supersedeTestOldHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	existing := env.item(t)
	pr := repositoryMonitorPullRequest{Number: 1, State: "open", BaseBranch: "main", HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadSHA: supersedeTestNewHead}
	item := repositoryMonitorItemFromPullRequest(env.monitor, pr, existing)
	token, err := env.reconciler.repositoryMonitorGitHubToken(ctx, env.monitor)
	require.NoError(t, err)
	run := &store.MonitorRun{ID: "run-stale-list", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name}

	require.NoError(t, env.reconciler.supersedeRepositoryMonitorReview(ctx, env.monitor, run, "orka-agents", "orka", token, pr, existing, item))

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok, "a listing that lags GitHub must not cancel the review of the real current head")
	require.Empty(t, env.supersededEvents(t))
	require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
}

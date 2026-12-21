package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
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

	prNumber string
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
	fillQuota    bool
}

func supersedeTestPullRequest(number int64, head string) string {
	return fmt.Sprintf(`{"number":%d,"title":"Feature","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"alice"},"base":{"ref":"main","sha":"base1","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}`, number, head)
}

func newSupersedeTestEnv(t *testing.T, name string, opts supersedeTestOptions) *supersedeTestEnv {
	t.Helper()
	ctx := context.Background()
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	monitor.Spec.Branch = repositoryMonitorTestDefaultBranch
	monitor.Spec.Review.Trigger = opts.trigger
	var number int64 = 1
	list := supersedeTestPullRequest(number, opts.listHead)
	if opts.fillQuota {
		number = 2
		monitor.Spec.Targets.PullRequests.MaxPerRun = new(int32(1))
		list = supersedeTestPullRequest(1, "sha-first") + "," + supersedeTestPullRequest(number, opts.listHead)
	}
	list = "[" + list + "]"
	env := &supersedeTestEnv{monitor: monitor, prNumber: fmt.Sprint(number)}
	if opts.freshHead == "" {
		opts.freshHead = opts.listHead
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/repos/orka-agents/orka/pulls/"+env.prNumber {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(supersedeTestPullRequest(number, opts.freshHead)))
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

	review := repositoryMonitorReviewIngestTestTask(supersedeTestReview, monitor.Name, number, opts.reviewHead)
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
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RepositoryMonitor{}).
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
	item := repositoryMonitorItemFromPullRequest(monitor, repositoryMonitorPullRequest{Number: number, State: "open", BaseBranch: "main", HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadSHA: itemHead}, nil)
	item.LastReviewID, item.LastVerdict = review.Name, repositoryMonitorRunPhaseQueued
	require.NoError(t, db.UpsertMonitorItem(ctx, item))
	return env
}

func (e *supersedeTestEnv) inventory(t *testing.T, id string) {
	t.Helper()
	require.NoError(t, e.runInventory(t.Context(), id))
}

func (e *supersedeTestEnv) runInventory(ctx context.Context, id string) error {
	run := &store.MonitorRun{ID: id, MonitorNamespace: e.monitor.Namespace, MonitorName: e.monitor.Name, TargetKind: repositoryMonitorPullRequestKind}
	_, _, _, err := e.reconciler.processPullRequestInventory(ctx, e.monitor, run, "orka-agents", "orka")
	return err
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
	item, err := e.store.GetMonitorItem(context.Background(), e.monitor.Namespace, e.monitor.Name, repositoryMonitorPullRequestKind, e.prNumber)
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
	env := newSupersedeTestEnv(t, "supersede-cancel", supersedeTestOptions{listHead: supersedeTestNewHead, itemHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})

	itemBeforePush := env.item(t)
	itemBeforePush.LastVerdict = repositoryMonitorVerdictSkipped
	itemBeforePush.SkipReason = "draft"
	require.NoError(t, env.store.UpsertMonitorItem(t.Context(), itemBeforePush))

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

func TestRepositoryMonitorSupersededReviewIsNotIngested(t *testing.T) {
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

func TestRepositoryMonitorInventoryUsesLiveReviewTask(t *testing.T) {
	t.Parallel()
	env := newSupersedeTestEnv(t, "supersede-cache", supersedeTestOptions{listHead: supersedeTestOldHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	env.reconciler.APIReader = env.client
	env.reconciler.Client = supersedeTaskCacheMissClient{Client: env.client, name: env.review.Name}

	env.inventory(t, "run-cache-miss")
	require.Len(t, env.reviewTasks(t), 1)
	item := env.item(t)
	require.Equal(t, env.review.Name, item.LastReviewID)
	replacement, err := env.reconciler.repositoryMonitorSupersessionHasReplacement(t.Context(), env.monitor, item, supersedeTestOldHead)
	require.NoError(t, err)
	require.True(t, replacement)
	stale, err := env.reconciler.supersededRepositoryMonitorReviewTask(t.Context(), env.monitor, item, repositoryMonitorPullRequest{Number: 1, HeadSHA: supersedeTestNewHead})
	require.NoError(t, err)
	require.NotNil(t, stale)
}

type supersedeTaskCacheMissClient struct {
	client.Client
	name string
}

func (c supersedeTaskCacheMissClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1alpha1.Task); ok && key.Name == c.name {
		return apierrors.NewNotFound(corev1alpha1.GroupVersion.WithResource("tasks").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestRepositoryMonitorTargetedReviewWaitsForIngestion(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		phase       corev1alpha1.TaskPhase
		annotations map[string]string
	}{
		{name: "finalizing", phase: corev1alpha1.TaskPhaseFinalizing},
		{name: "command", phase: corev1alpha1.TaskPhaseRunning, annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: "review-command"}},
		{name: "label", phase: corev1alpha1.TaskPhaseRunning, annotations: map[string]string{labels.AnnotationMonitorReviewLabelRequest: "label-request"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			statusUpdated := false
			patch := func(ctx context.Context, backing client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if task, ok := object.(*corev1alpha1.Task); ok && task.Name == supersedeTestReview && !statusUpdated && task.Annotations[repositoryMonitorSupersessionHead] != "" {
					var current corev1alpha1.Task
					if err := backing.Get(ctx, client.ObjectKeyFromObject(task), &current); err != nil {
						return err
					}
					current.Status.Message = "status updated during deferral"
					if err := backing.Status().Update(ctx, &current); err != nil {
						return err
					}
					statusUpdated = true
				}
				return backing.Patch(ctx, object, patch, opts...)
			}
			env := newSupersedeTestEnv(t, "supersede-deferred", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: test.phase, annotations: test.annotations, trigger: repositoryMonitorReviewTriggerPush, interceptors: &interceptor.Funcs{Patch: patch}})
			require.Empty(t, env.monitor.Spec.Schedule)
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)}
			run := &store.MonitorRun{ID: "synchronize-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, TargetSHA: supersedeTestNewHead, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now()}
			require.NoError(t, env.store.CreateMonitorRun(ctx, run))

			_, err := env.reconciler.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Len(t, env.reviewTasks(t), 1)
			require.Equal(t, env.review.Name, env.item(t).LastReviewID)
			retained := &corev1alpha1.Task{}
			require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), retained))
			require.NotContains(t, retained.Annotations, labels.AnnotationCancelRequested)
			require.Equal(t, supersedeTestNewHead, retained.Annotations[repositoryMonitorSupersessionHead])
			require.Equal(t, "status updated during deferral", retained.Status.Message)

			require.NoError(t, env.client.Delete(ctx, env.validation))
			setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseSucceeded)
			_, err = env.reconciler.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Len(t, env.reviewTasks(t), 1, "the old review must be ingested before replacement")
			record, err := env.store.GetReviewRecord(ctx, env.monitor.Namespace, repositoryMonitorReviewRecordID(env.review))
			require.NoError(t, err)
			require.Equal(t, supersedeTestOldHead, record.HeadSHA)

			_, err = env.reconciler.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Len(t, env.reviewTasks(t), 2)
			item := env.item(t)
			var replacement corev1alpha1.Task
			require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: item.LastReviewID}, &replacement))
			require.Equal(t, supersedeTestNewHead, replacement.Annotations[labels.AnnotationMonitorHeadSHA])
		})
	}
}

func TestRepositoryMonitorLiveTerminalReviewWaitsForCachedIngestion(t *testing.T) {
	t.Parallel()
	for _, phase := range []corev1alpha1.TaskPhase{corev1alpha1.TaskPhaseFailed, corev1alpha1.TaskPhaseCancelled} {
		for _, run := range []store.MonitorRun{
			{ID: "full-inventory"},
			{ID: "target-without-sha", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1},
			{ID: "target-new-head", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, TargetSHA: supersedeTestNewHead},
		} {
			t.Run(string(phase)+"/"+run.ID, func(t *testing.T) {
				ctx := t.Context()
				env := newSupersedeTestEnv(t, "supersede-cache-lag", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: phase, trigger: repositoryMonitorReviewTriggerPush})
				require.NoError(t, env.client.Delete(ctx, env.validation))
				env.reconciler.APIReader = env.client
				env.reconciler.Client = supersedeRunningReviewCache{Client: env.client}
				ingested, _, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
				require.NoError(t, err)
				require.False(t, ingested)

				_, _, _, err = env.reconciler.processPullRequestInventory(ctx, env.monitor, &run, "orka-agents", "orka")
				require.NoError(t, err)
				require.Len(t, env.reviewTasks(t), 1)
				require.Equal(t, env.review.Name, env.item(t).LastReviewID)
				require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name})
				require.NoError(t, err)
				require.Empty(t, runs)

				env.reconciler.Client = env.client
				ingested, _, err = env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
				require.NoError(t, err)
				require.True(t, ingested)
				require.Equal(t, repositoryMonitorReviewRecordID(env.review), env.item(t).LastReviewID)
				require.Equal(t, repositoryMonitorReviewVerdictFailed, env.item(t).LastVerdict)
				require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				runs, _, err = env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name})
				require.NoError(t, err)
				require.Len(t, runs, 1)
				require.Equal(t, supersedeTestNewHead, runs[0].TargetSHA)
			})
		}
	}
}

func TestRepositoryMonitorReleasesHaltedTerminalReview(t *testing.T) {
	t.Parallel()
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			ctx := t.Context()
			const commandID = "halted-review-command"
			env := newSupersedeTestEnv(t, "halted-review", supersedeTestOptions{
				listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning,
				annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: commandID},
			})
			require.NoError(t, env.store.CreateWorkAction(ctx, &store.WorkAction{
				ID:               store.RepositoryMonitorWorkActionID(commandID, repositoryMonitorCommandIntentReview),
				MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, CommandEventID: commandID,
				TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, DesiredAction: repositoryMonitorCommandIntentReview,
				Status: repositoryMonitorWorkActionStatusCancelled, CreatedAt: time.Now(),
			}))
			seedRepositoryMonitorValidationBindingForTest(t, ctx, env.store, env.monitor, env.review, env.validation, repositoryMonitorValidationTestCommand)
			command := repositoryMonitorValidationCommandSecretForTest(env.review, env.validation, repositoryMonitorValidationTestCommand)
			require.NoError(t, env.client.Create(ctx, command))
			if deferred {
				env.inventory(t, "defer-new-head")
				require.Equal(t, env.review.Name, env.item(t).LastReviewID)
			}
			setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseCancelled)
			setSupersedeTestTaskPhase(t, env, env.validation, corev1alpha1.TaskPhaseCancelled)
			env.reconciler.APIReader = env.client
			env.reconciler.Client = supersedeMissedValidationCache{Client: env.client, task: env.validation.Name, secret: command.Name}
			pending := env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor)
			ingested, _, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
			require.NoError(t, err)
			require.False(t, ingested)
			if deferred {
				require.True(t, pending)
				require.Empty(t, env.item(t).LastReviewID)
				runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name})
				require.NoError(t, err)
				require.Len(t, runs, 1)
				require.Equal(t, supersedeTestNewHead, runs[0].TargetSHA)
			} else {
				env.inventory(t, "resume-inventory")
				require.Len(t, env.reviewTasks(t), 2)
				require.NotEqual(t, env.review.Name, env.item(t).LastReviewID)
			}
			require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(env.validation), &corev1alpha1.Task{})))
			require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(command), &corev1.Secret{})))
			_, err = env.store.GetReviewRecord(ctx, env.monitor.Namespace, repositoryMonitorReviewRecordID(env.review))
			require.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}

type supersedeMissedValidationCache struct {
	client.Client
	task, secret string
}

func (cache supersedeMissedValidationCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *corev1alpha1.Task:
		if key.Name == cache.task {
			return apierrors.NewNotFound(corev1alpha1.GroupVersion.WithResource("tasks").GroupResource(), key.Name)
		}
	case *corev1.Secret:
		if key.Name == cache.secret {
			return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
		}
	}
	return cache.Client.Get(ctx, key, obj, opts...)
}

func TestRepositoryMonitorDoesNotDeferFromStaleListing(t *testing.T) {
	t.Parallel()
	for _, annotation := range []string{labels.AnnotationMonitorReviewLabelRequest, labels.AnnotationMonitorCommandID} {
		t.Run(annotation, func(t *testing.T) {
			env := newSupersedeTestEnv(t, "stale-deferral", supersedeTestOptions{
				listHead: supersedeTestOldHead, freshHead: supersedeTestNewHead, reviewHead: supersedeTestNewHead,
				reviewPhase: corev1alpha1.TaskPhaseRunning, annotations: map[string]string{annotation: "review-request"},
			})
			env.inventory(t, "stale-inventory")
			require.Equal(t, supersedeTestNewHead, env.item(t).HeadSHA)
			require.Equal(t, env.review.Name, env.item(t).LastReviewID)
			var task corev1alpha1.Task
			require.NoError(t, env.client.Get(t.Context(), client.ObjectKeyFromObject(env.review), &task))
			require.NotContains(t, task.Annotations, repositoryMonitorSupersessionHead)
		})
	}
}

func TestRepositoryMonitorDeferredReviewSurvivesStopAndResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const commandID = "initial-review-command"
	env := newSupersedeTestEnv(t, "deferred-stop-resume", supersedeTestOptions{
		listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning,
		annotations: map[string]string{repositoryMonitorIssueAnnotationCommandID: commandID},
	})
	require.NoError(t, env.store.CreateWorkAction(ctx, &store.WorkAction{
		ID: store.RepositoryMonitorWorkActionID(commandID, repositoryMonitorCommandIntentReview), MonitorNamespace: env.monitor.Namespace,
		MonitorName: env.monitor.Name, CommandEventID: commandID, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1,
		DesiredAction: repositoryMonitorCommandIntentReview, Status: repositoryMonitorWorkActionStatusRunning, CreatedAt: time.Now(),
	}))
	env.inventory(t, "defer-before-stop")
	runCommand := func(intent string) {
		command := &store.CommandEvent{ID: intent + "-command", Command: intent, MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name,
			Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 1, Intent: intent, Status: "accepted", CreatedAt: time.Now()}
		require.NoError(t, env.store.CreateCommandEvent(ctx, command))
		run := &store.MonitorRun{ID: intent + "-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name,
			TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, CommandEventID: command.ID}
		_, _, _, err := env.reconciler.processPullRequestInventory(ctx, env.monitor, run, "orka-agents", "orka")
		require.NoError(t, err)
	}
	runCommand(repositoryMonitorCommandIntentStop)
	require.Equal(t, repositoryMonitorIssueSkipStoppedByCommand, env.item(t).SkipReason)
	setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseCancelled)
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
	runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name})
	require.NoError(t, err)
	require.Empty(t, runs)
	var task corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), &task))
	require.Equal(t, supersedeTestNewHead, task.Annotations[repositoryMonitorSupersessionHead])

	runCommand(repositoryMonitorCommandIntentResume)
	_, err = env.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)})
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseQueued, env.item(t).LastVerdict)
	require.NotEmpty(t, env.item(t).LastReviewID)
	require.NotEqual(t, env.review.Name, env.item(t).LastReviewID)
}

type supersedeRunningReviewCache struct {
	client.Client
}

func (cache supersedeRunningReviewCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := cache.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if task, ok := obj.(*corev1alpha1.Task); ok && task.Name == supersedeTestReview {
		task.Status.Phase = corev1alpha1.TaskPhaseRunning
	}
	return nil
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
			tt.opts.itemHead = supersedeTestNewHead
			env := newSupersedeTestEnv(t, "supersede-keep", tt.opts)
			env.inventory(t, "run-keep")
			_, ok := env.cancelRequested(t, env.review)
			require.False(t, ok)
			_, ok = env.cancelRequested(t, env.validation)
			require.False(t, ok)
			require.Empty(t, env.supersededEvents(t))
			require.Len(t, env.reviewTasks(t), 1)
			require.Equal(t, env.review.Name, env.item(t).LastReviewID)
			require.Equal(t, repositoryMonitorRunPhaseQueued, env.item(t).LastVerdict)
		})
	}
}

func TestRepositoryMonitorSupersedeRaceWithReviewFinalizing(t *testing.T) {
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
				task.Status.Phase = corev1alpha1.TaskPhaseFinalizing
			}
			return nil
		},
	}
	env := newSupersedeTestEnv(t, "supersede-race", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, interceptors: funcs})

	env.inventory(t, "run-race")

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok, "a finalizing review must not be annotated")
	_, ok = env.cancelRequested(t, env.validation)
	require.False(t, ok)
	require.Empty(t, env.supersededEvents(t), "nothing was cancelled, so nothing is superseded")
	require.Len(t, env.reviewTasks(t), 1)
	require.Equal(t, supersedeTestReview, env.item(t).LastReviewID)
	require.Equal(t, repositoryMonitorRunPhaseQueued, env.item(t).LastVerdict)
}

func TestRepositoryMonitorCommandDoesNotWaitForSupersession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "supersede-command", supersedeTestOptions{listHead: supersedeTestNewHead, freshHead: "another-head", reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	command := &store.CommandEvent{ID: "resume-command", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 1, Intent: repositoryMonitorCommandIntentResume, Status: "accepted", CreatedAt: time.Now()}
	require.NoError(t, env.store.CreateCommandEvent(ctx, command))
	run := &store.MonitorRun{ID: "command-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, TargetKind: repositoryMonitorPullRequestKind, CommandEventID: command.ID}
	selected, _, _, err := env.reconciler.processPullRequestInventory(ctx, env.monitor, run, "orka-agents", "orka")
	require.NoError(t, err)
	require.Equal(t, 1, selected)
	action, err := env.store.GetWorkAction(ctx, env.monitor.Namespace, store.RepositoryMonitorWorkActionID(command.ID, repositoryMonitorCommandIntentResume))
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorWorkActionStatusSucceeded, action.Status)
	_, requested := env.cancelRequested(t, env.review)
	require.False(t, requested)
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
	env := newSupersedeTestEnv(t, "supersede-stale-list", supersedeTestOptions{listHead: supersedeTestNewHead, freshHead: supersedeTestOldHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, fillQuota: true})

	env.inventory(t, "run-stale-list")

	_, ok := env.cancelRequested(t, env.review)
	require.False(t, ok, "a listing that lags GitHub must not cancel the review of the real current head")
	require.Empty(t, env.supersededEvents(t))
	require.Len(t, env.reviewTasks(t), 2, "the earlier PR filled the run quota")
	item := env.item(t)
	require.Equal(t, supersedeTestOldHead, item.HeadSHA)
	require.Equal(t, supersedeTestReview, item.LastReviewID)
	require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
}

func TestRepositoryMonitorSupersessionRecoversBeforeIngestion(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"event write failed", "event response lost"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			env := newSupersedeTestEnv(t, "supersede-recover", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
			env.monitor.Spec.Schedule = ""
			require.NoError(t, env.client.Update(ctx, env.monitor))
			env.reconciler.ControllerEpochManager = heldControllerEpochManager(7)
			require.NoError(t, env.store.CreateMonitorRun(ctx, &store.MonitorRun{ID: "interrupted-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Phase: repositoryMonitorRunPhaseRunning, StartedAt: time.Now()}))
			env.reconciler.Store = supersedeInterruptedEventStore{RepositoryMonitorStore: env.store, committed: failure == "event response lost"}
			require.ErrorContains(t, env.runInventory(ctx, "interrupted-run"), "supersession event interrupted")
			require.Equal(t, supersedeTestReview, env.item(t).LastReviewID)
			require.Equal(t, repositoryMonitorRunPhaseQueued, env.item(t).LastVerdict)
			setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseCancelled)
			require.NoError(t, env.client.Delete(ctx, env.validation))
			env.reconciler.Store = env.store

			_, err := env.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)})
			require.NoError(t, err)

			records, _, err := env.store.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Limit: 10})
			require.NoError(t, err)
			require.Empty(t, records)
			require.Empty(t, env.item(t).LastReviewID)
			require.Equal(t, repositoryMonitorReviewVerdictSuperseded, env.item(t).LastVerdict)
			events := env.supersededEvents(t)
			require.Len(t, events, 1)
			require.Equal(t, "interrupted-run", events[0].RunID)
			require.Equal(t, supersedeTestNewHead, events[0].ItemSHA)
			runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Phase: repositoryMonitorRunPhaseQueued})
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, supersedeTestNewHead, runs[0].TargetSHA)
			retained := &corev1alpha1.Task{}
			require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), retained))
			require.Contains(t, retained.Labels, repositoryMonitorSupersessionPendingLabel, "queuing a run is not a durable replacement")

			run := runs[0]
			run.Phase = repositoryMonitorRunPhaseRunning
			require.NoError(t, env.store.UpdateMonitorRun(ctx, &run))
			_, err = env.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)})
			require.NoError(t, err)
			interrupted, err := env.store.GetMonitorRun(ctx, env.monitor.Namespace, run.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRunPhaseFailed, interrupted.Phase)
			require.True(t, strings.HasPrefix(interrupted.Error, repositoryMonitorInterruptedRunError))

			_, err = env.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)})
			require.NoError(t, err)
			recovered, err := env.store.GetMonitorRun(ctx, env.monitor.Namespace, run.ID)
			require.NoError(t, err)
			require.Equal(t, repositoryMonitorRunPhaseSucceeded, recovered.Phase)
			require.Len(t, env.reviewTasks(t), 2)
			require.NotEmpty(t, env.item(t).LastReviewID)
			require.Equal(t, supersedeTestNewHead, env.item(t).HeadSHA)
		})
	}
}

func TestRepositoryMonitorSupersessionAdoptsUnrecordedReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "supersede-adopt", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	for _, head := range []string{"earlier", supersedeTestOldHead} {
		_, retry, err := env.reconciler.selectRepositoryMonitorReviewRun(ctx, env.monitor, &store.MonitorRun{ID: "original-run"}, "orka-agents/orka", repositoryMonitorPullRequest{Number: 1, HeadSHA: head}, nil)
		require.NoError(t, err)
		require.False(t, retry)
	}
	env.reconciler.Store = supersedeInterruptedItemStore{RepositoryMonitorStore: env.store}
	require.ErrorContains(t, env.runInventory(ctx, "original-run"), "replacement item write interrupted")
	require.Empty(t, env.item(t).LastReviewID)
	require.Len(t, env.reviewTasks(t), 2)

	env.reconciler.Store = env.store
	name := repositoryMonitorReviewTaskName(env.monitor, &store.MonitorRun{ID: "original-run"}, repositoryMonitorPullRequest{Number: 1, HeadSHA: supersedeTestNewHead})
	var unstamped corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: name}, &unstamped))
	delete(unstamped.Annotations, labels.AnnotationMonitorReviewCreated)
	require.NoError(t, env.client.Update(ctx, &unstamped))
	adopted, err := env.reconciler.adoptRepositoryMonitorSupersessionReview(ctx, env.monitor, env.item(t), 1, supersedeTestNewHead, "original-run")
	require.NoError(t, err)
	require.False(t, adopted)
	require.Empty(t, env.item(t).LastReviewID)
	unstamped.Annotations[labels.AnnotationMonitorReviewCreated] = booleanTrueValue
	require.NoError(t, env.client.Update(ctx, &unstamped))
	env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor)
	item := env.item(t)
	require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
	var replacement corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: item.LastReviewID}, &replacement))
	require.Equal(t, "original-run", replacement.Annotations[labels.AnnotationMonitorRunID])
	require.Equal(t, supersedeTestNewHead, replacement.Annotations[labels.AnnotationMonitorHeadSHA])
	runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name})
	require.NoError(t, err)
	require.Empty(t, runs)
}

func TestRepositoryMonitorSupersessionFinalizesReservedReplacement(t *testing.T) {
	for _, scenario := range []string{"current", "rotated", "advanced", "finalizing", "terminal", "policy", "already-cancelled", "retarget", "base-advanced", "source-renamed", "label-removed"} {
		t.Run(scenario, func(t *testing.T) { testReservedReplacement(t, scenario) })
	}
}
func testReservedReplacement(t *testing.T, scenario string) {
	ctx := t.Context()
	funcs := &interceptor.Funcs{Create: func(ctx context.Context, kube client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if task, ok := obj.(*corev1alpha1.Task); ok {
			task.UID = "replacement-uid"
			task.CreationTimestamp = metav1.Now()
		}
		return kube.Create(ctx, obj, opts...)
	}}
	env := newSupersedeTestEnv(t, "supersede-finalize", supersedeTestOptions{
		listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, interceptors: funcs,
	})
	env.monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	usageStore := env.store.(store.UsageStore)
	env.reconciler.Store = supersedeInterruptedBindingStore{RepositoryMonitorStore: env.store, UsageStore: usageStore}
	require.ErrorContains(t, env.runInventory(ctx, "original-run"), "binding finalization interrupted")
	require.Empty(t, env.item(t).LastReviewID)
	name := repositoryMonitorReviewTaskName(env.monitor, &store.MonitorRun{ID: "original-run"}, repositoryMonitorPullRequest{Number: 1, HeadSHA: supersedeTestNewHead})
	var replacement corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: name}, &replacement))
	require.Error(t, tools.ValidateRepositoryValidationReviewBinding(ctx, env.store, &replacement, env.monitor))
	env.reconciler.Store = env.store
	if scenario != "current" {
		active := env.monitor.DeepCopy()
		head := supersedeTestNewHead
		switch scenario {
		case "already-cancelled":
			active.Spec.Validation.Image = ""
			replacement.Annotations[labels.AnnotationCancelRequested] = "operator request"
			require.NoError(t, env.client.Update(ctx, &replacement))
		case "label-removed":
			active.Spec.Targets.PullRequests.IncludeLabels = []string{"review"}
		case "retarget", "base-advanced", "source-renamed":
			body := supersedeTestPullRequest(1, head)
			switch scenario {
			case "retarget":
				body = strings.Replace(body, `"ref":"main"`, `"ref":"other"`, 1)
			case "base-advanced":
				body = strings.Replace(body, `"sha":"base1"`, `"sha":"base2"`, 1)
			case "source-renamed":
				body = strings.Replace(body, `"ref":"feature"`, `"ref":"renamed"`, 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			env.reconciler.GitHubAPIBaseURL = server.URL
		case "policy":
			active.Spec.Validation.Image = ""
		case "rotated":
			active.Spec.ReadCredentialRef = &corev1.LocalObjectReference{Name: "rotated-read-credential"}
		default:
			head = "third-head"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(supersedeTestPullRequest(1, head)))
			}))
			defer server.Close()
			env.reconciler.GitHubAPIBaseURL = server.URL
		}
		if scenario == "finalizing" {
			setSupersedeTestTaskPhase(t, env, &replacement, corev1alpha1.TaskPhaseFinalizing)
		}
		if scenario == "terminal" {
			setSupersedeTestTaskPhase(t, env, &replacement, corev1alpha1.TaskPhaseSucceeded)
		}
		require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, active))
		require.Empty(t, env.item(t).LastReviewID)
		require.Error(t, tools.ValidateRepositoryValidationReviewBinding(ctx, env.store, &replacement, active))
		require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(&replacement), &replacement))
		switch scenario {
		case "already-cancelled":
			require.Equal(t, "operator request", replacement.Annotations[labels.AnnotationCancelRequested])
		case "finalizing", "terminal":
			require.Empty(t, replacement.Annotations[labels.AnnotationCancelRequested])
		default:
			require.Equal(t, repositoryMonitorReviewSupersededMessage, replacement.Annotations[labels.AnnotationCancelRequested])
		}
		require.Equal(t, string(active.UID), replacement.Labels[repositoryMonitorSupersessionPendingLabel])
		require.Equal(t, head, replacement.Annotations[repositoryMonitorSupersessionHead])
		for range 2 {
			require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, active))
		}
		runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: active.Namespace, MonitorName: active.Name, Phase: repositoryMonitorRunPhaseQueued, Limit: 10})
		require.NoError(t, err)
		require.Len(t, runs, 1)
		require.Equal(t, head, runs[0].TargetSHA)
		if scenario == "rotated" {
			_, created, _, err := env.reconciler.processPullRequestInventory(ctx, active, &runs[0], "orka-agents", "orka")
			require.NoError(t, err)
			require.Equal(t, 1, created)
			require.NotEqual(t, replacement.Name, env.item(t).LastReviewID)
		}
		return
	}
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
	require.Equal(t, replacement.Name, env.item(t).LastReviewID)
	require.NoError(t, tools.ValidateRepositoryValidationReviewBinding(ctx, env.store, &replacement, env.monitor))
	data, err := usageStore.LoadUsage(ctx, store.UsageFilter{Namespaces: []string{env.monitor.Namespace}, AsOf: time.Now().UTC()})
	require.NoError(t, err)
	require.Len(t, data.Tasks, 1)
	require.Equal(t, string(replacement.UID), data.Tasks[0].TaskUID)
	require.Equal(t, repositoryMonitorCommandIntentReview, data.Tasks[0].Role)
}

type supersedeInterruptedBindingStore struct {
	store.RepositoryMonitorStore
	store.UsageStore
}

func (adapter supersedeInterruptedBindingStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	if strings.HasPrefix(event.ID, "mevt-validation-review-uid-") {
		return errors.New("binding finalization interrupted")
	}
	return adapter.RepositoryMonitorStore.CreateMonitorEvent(ctx, event)
}

type supersedeInterruptedItemStore struct {
	store.RepositoryMonitorStore
}

func (adapter supersedeInterruptedItemStore) UpsertMonitorItem(ctx context.Context, item *store.MonitorItem) error {
	if item.LastVerdict == repositoryMonitorRunPhaseQueued && item.LastReviewID != supersedeTestReview {
		return errors.New("replacement item write interrupted")
	}
	return adapter.RepositoryMonitorStore.UpsertMonitorItem(ctx, item)
}

func TestRepositoryMonitorSupersessionLeavesPermanentRunFailuresSettled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := setupControllerSQLiteStore(t)
	reconciler := &RepositoryMonitorReconciler{Store: db}
	for _, message := range []string{"[permanent] resource not accessible", "[permanent] retry_attempts_exhausted: service unavailable"} {
		run := &store.MonitorRun{ID: repositoryMonitorShortHash(message), MonitorNamespace: "default", MonitorName: "supersession", Phase: repositoryMonitorRunPhaseFailed, Error: message, StartedAt: time.Now()}
		require.NoError(t, db.CreateMonitorRun(ctx, run))
		settled, err := reconciler.resumeRepositoryMonitorSupersessionRun(ctx, run)
		require.NoError(t, err)
		require.True(t, settled)
		stored, err := db.GetMonitorRun(ctx, run.MonitorNamespace, run.ID)
		require.NoError(t, err)
		require.Equal(t, repositoryMonitorRunPhaseFailed, stored.Phase)
		require.Equal(t, message, stored.Error)
	}
}

func TestRepositoryMonitorSupersessionDoesNotCountExpiredReviewAsReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "supersede-expired", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	env.monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Minute}
	item := env.item(t)
	item.LastReviewedHeadSHA = supersedeTestNewHead
	item.LastReviewID = "old-record"
	item.LastVerdict = repositoryMonitorReviewVerdictPassed
	require.NoError(t, env.store.CreateReviewRecord(ctx, &store.ReviewRecord{
		ID: item.LastReviewID, MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: supersedeTestNewHead,
		Verdict: repositoryMonitorReviewVerdictPassed, CreatedAt: time.Now().Add(-time.Hour),
	}))
	replaced, err := env.reconciler.repositoryMonitorSupersessionHasReplacement(ctx, env.monitor, item, supersedeTestNewHead)
	require.NoError(t, err)
	require.False(t, replaced)
}

type supersedeInterruptedEventStore struct {
	rejected error
	store.RepositoryMonitorStore
	committed bool
}

func (adapter supersedeInterruptedEventStore) CreateMonitorEvent(ctx context.Context, event *store.MonitorEvent) error {
	if event.EventType != repositoryMonitorReviewSupersededEvent || adapter.committed {
		if err := adapter.RepositoryMonitorStore.CreateMonitorEvent(ctx, event); err != nil {
			return err
		}
	}
	if event.EventType == repositoryMonitorReviewSupersededEvent {
		if adapter.rejected != nil {
			return adapter.rejected
		}
		return errors.New("supersession event interrupted")
	}
	return nil
}

func TestRepositoryMonitorSupersessionCleansValidationAfterReplacement(t *testing.T) {
	t.Parallel()
	for _, child := range []string{"terminal", "absent"} {
		t.Run(child, func(t *testing.T) {
			ctx := t.Context()
			env := newSupersedeTestEnv(t, "supersede-cleanup", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
			seedRepositoryMonitorValidationBindingForTest(t, ctx, env.store, env.monitor, env.review, env.validation, repositoryMonitorValidationTestCommand)
			command := repositoryMonitorValidationCommandSecretForTest(env.review, env.validation, repositoryMonitorValidationTestCommand)
			require.NoError(t, env.client.Create(ctx, command))
			if child == "terminal" {
				setSupersedeTestTaskPhase(t, env, env.validation, corev1alpha1.TaskPhaseFinalizing)
			}
			env.inventory(t, "supersede-cleanup-run")
			replacement := env.item(t).LastReviewID
			require.NotEmpty(t, replacement)
			require.NotEqual(t, env.review.Name, replacement)
			setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseCancelled)
			if child == "absent" {
				require.NoError(t, env.client.Delete(ctx, env.validation))
			} else {
				_, requested := env.cancelRequested(t, env.validation)
				require.False(t, requested)
				require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				_, pending, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
				require.NoError(t, err)
				require.False(t, pending, "background cleanup must not block scheduled inventory")
				require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(command), &corev1.Secret{}))
				setSupersedeTestTaskPhase(t, env, env.validation, corev1alpha1.TaskPhaseSucceeded)
			}

			require.False(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
			_, pending, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
			require.NoError(t, err)
			require.False(t, pending)
			require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(env.validation), &corev1alpha1.Task{})))
			require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(command), &corev1.Secret{})))
			require.Equal(t, replacement, env.item(t).LastReviewID)
			require.Len(t, env.supersededEvents(t), 1)
			retained := &corev1alpha1.Task{}
			require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), retained))
			require.NotContains(t, retained.Labels, repositoryMonitorSupersessionPendingLabel)
			require.Equal(t, booleanTrueValue, retained.Annotations[repositoryMonitorSupersessionRecovered])
			if child == "absent" {
				late := command.DeepCopy()
				late.ResourceVersion = ""
				require.NoError(t, env.client.Create(ctx, late))
				testSupersessionCleanupWake(t, env, late)
				require.False(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(late), &corev1.Secret{})))

				lateTask := env.validation.DeepCopy()
				lateTask.ResourceVersion = ""
				require.NoError(t, env.client.Create(ctx, lateTask))
				testSupersessionCleanupWake(t, env, lateTask)
				require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				message, requested := env.cancelRequested(t, lateTask)
				require.True(t, requested)
				require.Equal(t, repositoryMonitorReviewSupersededMessage, message)
				setSupersedeTestTaskPhase(t, env, lateTask, corev1alpha1.TaskPhaseCancelled)
				require.False(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
				_, pending, err = env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
				require.NoError(t, err)
				require.False(t, pending)
				require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(lateTask), &corev1alpha1.Task{})))
				require.True(t, apierrors.IsNotFound(env.client.Get(ctx, client.ObjectKeyFromObject(late), &corev1.Secret{})))
			}
		})
	}
}

func testSupersessionCleanupWake(t *testing.T, env *supersedeTestEnv, child client.Object) {
	t.Helper()
	ctx := t.Context()
	requests := repositoryMonitorValidationParentRequests(ctx, child)
	require.Len(t, requests, 1)
	request := requests[0]
	stale := request
	stale.uid = "stale-parent"
	_, err := env.reconciler.reactivateRepositoryMonitorSupersessionCleanup(ctx, stale)
	require.NoError(t, err)
	retained := &corev1alpha1.Task{}
	require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), retained))
	require.NotContains(t, retained.Labels, repositoryMonitorSupersessionPendingLabel)
	_, err = env.reconciler.reactivateRepositoryMonitorSupersessionCleanup(ctx, request)
	require.NoError(t, err)
	require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), retained))
	require.Equal(t, string(env.monitor.UID), retained.Labels[repositoryMonitorSupersessionPendingLabel])
}

func TestRepositoryMonitorSupersessionCleanupFailureDoesNotBlockInventory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	funcs := &interceptor.Funcs{Delete: func(ctx context.Context, wrapped client.WithWatch, object client.Object, options ...client.DeleteOption) error {
		if object.GetLabels()[labels.LabelPurpose] == repositoryMonitorValidationPurpose {
			return errors.New("validation task deletion denied")
		}
		return wrapped.Delete(ctx, object, options...)
	}}
	env := newSupersedeTestEnv(t, "supersede-denied", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning, interceptors: funcs})
	seedRepositoryMonitorValidationBindingForTest(t, ctx, env.store, env.monitor, env.review, env.validation, repositoryMonitorValidationTestCommand)
	env.inventory(t, "new-head")
	setSupersedeTestTaskPhase(t, env, env.review, corev1alpha1.TaskPhaseCancelled)
	setSupersedeTestTaskPhase(t, env, env.validation, corev1alpha1.TaskPhaseCancelled)
	run := &store.MonitorRun{ID: "independent-inventory", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, TargetKind: repositoryMonitorPullRequestKind, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now()}
	require.NoError(t, env.store.CreateMonitorRun(ctx, run))
	_, err := env.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.monitor)})
	require.NoError(t, err)
	current, err := env.store.GetMonitorRun(ctx, env.monitor.Namespace, run.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseSucceeded, current.Phase)
	require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.validation), &corev1alpha1.Task{}))
	require.NoError(t, env.client.Get(ctx, client.ObjectKeyFromObject(env.review), env.review))
	require.Contains(t, env.review.Labels, repositoryMonitorSupersessionPendingLabel)
}

func setSupersedeTestTaskPhase(t *testing.T, env *supersedeTestEnv, task *corev1alpha1.Task, phase corev1alpha1.TaskPhase) {
	t.Helper()
	current := &corev1alpha1.Task{}
	require.NoError(t, env.client.Get(t.Context(), client.ObjectKeyFromObject(task), current))
	current.Status.Phase = phase
	require.NoError(t, env.client.Status().Update(t.Context(), current))
}

func TestRepositoryMonitorSupersessionPausedWhileStopped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "paused-replacement", supersedeTestOptions{
		listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning,
	})
	item := env.item(t)
	item.SkipReason = repositoryMonitorIssueSkipStoppedByCommand
	require.NoError(t, env.store.UpsertMonitorItem(ctx, item))
	run := &store.MonitorRun{ID: "replacement-run", MonitorNamespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Trigger: repositoryMonitorSupersessionTrigger, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 1, TargetSHA: supersedeTestNewHead, StartedAt: time.Now()}
	_, created, skipped, err := env.reconciler.processPullRequestInventory(ctx, env.monitor, run, "orka-agents", "orka")
	require.NoError(t, err)
	require.Zero(t, created)
	require.Equal(t, 1, skipped)
	require.Equal(t, repositoryMonitorSupersessionPaused, run.Trigger)
	run.Phase = repositoryMonitorRunPhaseSucceeded
	require.NoError(t, env.store.CreateMonitorRun(ctx, run))
	settled, err := env.reconciler.resumeRepositoryMonitorSupersessionRun(ctx, run)
	require.NoError(t, err)
	require.False(t, settled)
	require.Equal(t, repositoryMonitorRunPhaseQueued, run.Phase)
	require.Equal(t, repositoryMonitorSupersessionTrigger, run.Trigger)
}

func TestRepositoryMonitorSupersedesCIBlockedReview(t *testing.T) {
	env := newSupersedeTestEnv(t, "blocked-review", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	item := env.item(t)
	item.LastVerdict = repositoryMonitorVerdictSkipped
	item.SkipReason, item.CIState = repositoryMonitorCINotGreen, repositoryMonitorCINotGreen
	require.NoError(t, env.store.UpsertMonitorItem(t.Context(), item))
	env.inventory(t, "after-ci")
	for _, task := range []*corev1alpha1.Task{env.review, env.validation} {
		msg, ok := env.cancelRequested(t, task)
		require.True(t, ok)
		require.Equal(t, repositoryMonitorReviewSupersededMessage, msg)
	}
}

func TestRepositoryMonitorSupersessionRejectsFailedEventWrite(t *testing.T) {
	for _, cause := range []error{store.ErrFenced, store.ErrPreconditionFailed} {
		env := newSupersedeTestEnv(t, "rejected-event", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
		env.reconciler.Store = supersedeInterruptedEventStore{RepositoryMonitorStore: env.store, rejected: errors.Join(store.ErrConflict, cause)}
		require.ErrorIs(t, env.runInventory(t.Context(), "rejected"), cause)
		require.Equal(t, env.review.Name, env.item(t).LastReviewID)
		require.Empty(t, env.supersededEvents(t))
	}
}

func TestRepositoryMonitorSupersessionRechecksUnvalidatedReview(t *testing.T) {
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "rotated-unvalidated", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	env.reconciler.Store = supersedeInterruptedItemStore{RepositoryMonitorStore: env.store}
	require.ErrorContains(t, env.runInventory(ctx, "original-run"), "replacement item write interrupted")
	env.reconciler.Store = env.store
	rotated := env.monitor.DeepCopy()
	rotated.Spec.ReadCredentialRef = &corev1.LocalObjectReference{Name: "new-read-ref"}
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, rotated))
	require.Empty(t, env.item(t).LastReviewID)
	tasks := env.reviewTasks(t)
	require.Len(t, tasks, 2)
	for i := range tasks {
		require.Equal(t, repositoryMonitorReviewSupersededMessage, tasks[i].Annotations[labels.AnnotationCancelRequested])
	}
}

func TestRepositoryMonitorDeferredReviewRestoresCIHeldTask(t *testing.T) {
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "deferred-ci", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseSucceeded})
	require.NoError(t, env.reconciler.deferRepositoryMonitorReviewForHead(ctx, env.monitor, env.review, supersedeTestNewHead))
	item := env.item(t)
	item.LastVerdict = repositoryMonitorVerdictSkipped
	item.SkipReason, item.CIState = repositoryMonitorCINotGreen, repositoryMonitorCINotGreen
	require.NoError(t, env.store.UpsertMonitorItem(ctx, item))
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
	restored := env.item(t)
	require.Equal(t, env.review.Name, restored.LastReviewID)
	require.Equal(t, repositoryMonitorRunPhaseQueued, restored.LastVerdict)
	require.Empty(t, restored.SkipReason)
	require.Equal(t, repositoryMonitorCINotGreen, restored.CIState)
}

func TestRepositoryMonitorSupersessionAdoptsLiveHeadAfterTwoInterruptedWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "adopt-live-head", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	env.reconciler.Store = supersedeInterruptedEventStore{RepositoryMonitorStore: env.store}
	require.ErrorContains(t, env.runInventory(ctx, "initial"), "supersession event interrupted")
	env.reconciler.Store = env.store
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
	runs, _, err := env.store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: env.monitor.Namespace, MonitorName: env.monitor.Name, Phase: repositoryMonitorRunPhaseQueued})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	env.reconciler.Store = supersedeInterruptedItemStore{RepositoryMonitorStore: env.store}
	_, _, _, err = env.reconciler.processPullRequestInventory(ctx, env.monitor, &runs[0], "orka-agents", "orka")
	require.ErrorContains(t, err, "replacement item write interrupted")
	require.Equal(t, supersedeTestOldHead, env.item(t).HeadSHA)
	env.reconciler.Store = env.store
	env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor)
	item := env.item(t)
	require.Equal(t, supersedeTestNewHead, item.HeadSHA)
	require.Equal(t, "base1", item.BaseSHA)
	require.Equal(t, "alice", item.Author)
	require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
	var replacement corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: item.LastReviewID}, &replacement))
	replacement.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	replacement.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	require.NoError(t, env.client.Status().Update(ctx, &replacement))
	require.NoError(t, env.reconciler.ResultStore.SaveResult(ctx, env.monitor.Namespace, replacement.Name, repositoryMonitorReviewResultEnvelope(t, 1, supersedeTestNewHead, repositoryMonitorReviewVerdictPassed)))
	_, _, err = env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
	require.NoError(t, err)
	record, err := env.store.GetReviewRecord(ctx, env.monitor.Namespace, repositoryMonitorReviewRecordID(&replacement))
	require.NoError(t, err)
	require.Equal(t, supersedeTestNewHead, record.HeadSHA)
	require.Equal(t, repositoryMonitorReviewVerdictPassed, record.Verdict)
	require.Len(t, env.reviewTasks(t), 2)
}

func TestRepositoryMonitorSupersessionAdoptionRespectsLiveHolds(t *testing.T) {
	for _, tc := range []struct {
		name, reason  string
		includeDrafts bool
	}{
		{"draft", repositoryMonitorSkipReasonDraft, false}, {"included draft", "", true}, {"paused", repositoryMonitorSkipReasonBlockedLabel, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			env := newSupersedeTestEnv(t, "adoption-hold", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
			env.monitor.Spec.Targets.PullRequests.IncludeDrafts = tc.includeDrafts
			env.reconciler.Store = supersedeInterruptedItemStore{RepositoryMonitorStore: env.store}
			require.ErrorContains(t, env.runInventory(ctx, "first"), "replacement item write interrupted")
			env.reconciler.Store = env.store
			pr := supersedeTestPullRequest(1, supersedeTestNewHead)
			if tc.name == "paused" {
				pr = strings.Replace(pr, `"labels":[]`, `"labels":[{"name":"orka:pause"}]`, 1)
			} else {
				pr = strings.Replace(pr, `"draft":false`, `"draft":true`, 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(pr))
			}))
			defer server.Close()
			env.reconciler.GitHubAPIBaseURL = server.URL
			env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor)
			item := env.item(t)
			require.NotEmpty(t, item.LastReviewID)
			require.Equal(t, repositoryMonitorRunPhaseQueued, item.LastVerdict)
			require.Equal(t, tc.reason, item.SkipReason)
			if tc.reason != "" {
				task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: env.monitor.Namespace, Name: item.LastReviewID}}
				setSupersedeTestTaskPhase(t, env, task, corev1alpha1.TaskPhaseSucceeded)
				_, _, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
				require.NoError(t, err)
				require.Equal(t, item.LastReviewID, env.item(t).LastReviewID)
				require.Equal(t, tc.reason, env.item(t).SkipReason)
			}
		})
	}
}

func TestRepositoryMonitorSupersessionAdoptionRestoresLaunchReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newSupersedeTestEnv(t, "adopt-receipt", supersedeTestOptions{listHead: supersedeTestNewHead, reviewHead: supersedeTestOldHead, reviewPhase: corev1alpha1.TaskPhaseRunning})
	failure := errors.New("launch interrupted")
	env.reconciler.Store = &repositoryMonitorSelectionFailingStore{RepositoryMonitorStore: env.store, err: failure, eventType: repositoryMonitorReviewCreatedEvent}
	require.ErrorIs(t, env.runInventory(ctx, "original"), failure)
	pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: supersedeTestNewHead}
	name := repositoryMonitorReviewTaskName(env.monitor, &store.MonitorRun{ID: "original"}, pr)
	var replacement corev1alpha1.Task
	require.NoError(t, env.client.Get(ctx, client.ObjectKey{Namespace: env.monitor.Namespace, Name: name}, &replacement))
	request := repositoryMonitorLabelRequest{id: 19, label: "review", actor: "maintainer", at: time.Now().Add(-time.Hour)}
	replacement.Annotations[labels.AnnotationMonitorReviewLabelRequest] = repositoryMonitorReviewRequestEventID(env.monitor, pr.Number, request)
	require.NoError(t, env.client.Update(ctx, &replacement))
	require.True(t, env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor))
	require.Empty(t, env.item(t).LastReviewID)
	env.reconciler.Store = env.store
	env.reconciler.reconcileRepositoryMonitorSupersessions(ctx, env.monitor)
	require.Equal(t, name, env.item(t).LastReviewID)
	setSupersedeTestTaskPhase(t, env, &replacement, corev1alpha1.TaskPhaseFailed)
	_, _, err := env.reconciler.ingestCompletedRepositoryMonitorReviewTasks(ctx, env.monitor)
	require.NoError(t, err)
	require.NoError(t, env.client.Delete(ctx, &replacement))
	state, err := env.reconciler.repositoryMonitorReviewFailureStateFor(ctx, env.monitor, 1, pr.HeadSHA)
	require.NoError(t, err)
	require.Equal(t, 1, state.Failures)
	retry, err := env.reconciler.repositoryMonitorRequestedHeadRetrying(ctx, env.monitor, pr, repositoryMonitorReviewRequestDecision{gated: true, admitted: true, requestedBy: request}, state)
	require.NoError(t, err)
	require.True(t, retry)
}

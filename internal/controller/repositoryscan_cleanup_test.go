package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

func scanCleanupTestTask(scan *corev1alpha1.RepositoryScan, runID, stage, resourceVersion string, phase corev1alpha1.TaskPhase) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pipeline", Namespace: scan.Namespace, UID: "pipeline-uid", ResourceVersion: resourceVersion,
			Labels: map[string]string{
				labels.LabelSecurityTarget: scan.Name, labels.LabelSecurityScanID: runID, labels.LabelSecurityStage: stage,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind("RepositoryScan"))},
		},
		Status: corev1alpha1.TaskStatus{Phase: phase},
	}
}

func TestScanPipelineCleanupTrustsOnlyMatchingCachedTasks(t *testing.T) {
	t.Parallel()
	const running, succeeded = corev1alpha1.TaskPhaseRunning, corev1alpha1.TaskPhaseSucceeded
	getErr, cacheErr := fmt.Errorf("live Task read failed"), fmt.Errorf("cached Task list failed")
	for _, tt := range []struct {
		name          string
		live, cached  corev1alpha1.TaskPhase
		cachedVersion string
		cachedUID     types.UID
		runGeneration int64
		orphan        bool
		beforeGet     string
		cacheErr      error
		wantErr       error
		wantDeleted   bool
		wantLiveGets  int
		wantGone      bool
	}{
		{name: "matching active", live: running, cached: running, cachedVersion: "20", wantErr: security.ErrScanRunCancellationPending, wantDeleted: true},
		{name: "matching terminal", live: succeeded, cached: succeeded, cachedVersion: "20"},
		{name: "cached terminal but live active", live: running, cached: succeeded, cachedVersion: "10", wantErr: security.ErrScanRunCancellationPending, wantDeleted: true, wantLiveGets: 1},
		{name: "cached active but live terminal", live: succeeded, cached: running, cachedVersion: "10", wantLiveGets: 1},
		{name: "cached copy of a replaced Task", live: running, cached: succeeded, cachedVersion: "20", cachedUID: "previous-uid", wantErr: security.ErrScanRunCancellationPending, wantDeleted: true, wantLiveGets: 1},
		{name: "missing from cache", live: running, wantErr: security.ErrScanRunCancellationPending, wantDeleted: true, wantLiveGets: 1},
		{name: "only in cache", cached: running, cachedVersion: "10", wantGone: true},
		{name: "orphan missing from cache", live: running, orphan: true, wantErr: security.ErrScanRunCancellationPending, wantDeleted: true, wantLiveGets: 1},
		{name: "orphan matching cache", live: running, cached: running, cachedVersion: "20", orphan: true, wantErr: security.ErrScanRunCancellationPending, wantDeleted: true},
		{name: "newer generation missing from cache", live: running, runGeneration: 3, wantErr: store.ErrConflict, wantLiveGets: 1},
		{name: "current generation missing from cache", live: running, runGeneration: 2, wantLiveGets: 1},
		{name: "gone before live read", live: running, beforeGet: "delete", wantGone: true, wantLiveGets: 1},
		{name: "moved to another scan before live read", live: running, beforeGet: "retarget", wantLiveGets: 1},
		{name: "live read fails", live: running, beforeGet: "fail", wantErr: getErr, wantLiveGets: 1},
		{name: "cache read fails", live: running, cacheErr: cacheErr, wantErr: cacheErr},
	} {
		for _, stage := range []string{security.StageThreatModel, security.StageMapper, security.StageReview, security.StageValidation} {
			t.Run(tt.name+"/"+stage, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				db := setupControllerSQLiteStore(t)
				scan := &corev1alpha1.RepositoryScan{ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: defaultNS, UID: "scan-uid", Generation: 2}}
				history := &store.ScanRun{
					ID: "history", Namespace: scan.Namespace, RepositoryScan: scan.Name,
					RepositoryScanUID: string(scan.UID), RepositoryScanGeneration: max(tt.runGeneration, 1), Phase: scanRunPhaseFailed,
				}
				if !tt.orphan {
					require.NoError(t, db.CreateScanRun(ctx, history))
				}
				require.NoError(t, db.CreateScanRun(ctx, &store.ScanRun{
					ID: "latest", Namespace: scan.Namespace, RepositoryScan: scan.Name,
					RepositoryScanUID: string(scan.UID), RepositoryScanGeneration: scan.Generation, Phase: scanRunPhaseSucceeded,
				}))
				liveObjects := []client.Object{scan}
				if tt.live != "" {
					liveObjects = append(liveObjects, scanCleanupTestTask(scan, history.ID, stage, "20", tt.live))
				}
				var cachedObjects []client.Object
				if tt.cached != "" {
					task := scanCleanupTestTask(scan, history.ID, stage, tt.cachedVersion, tt.cached)
					if tt.cachedUID != "" {
						task.UID = tt.cachedUID
					}
					cachedObjects = append(cachedObjects, task)
				}
				live, informer := repositoryScanRunTestClient(t, liveObjects...), repositoryScanRunTestClient(t, cachedObjects...)
				key := client.ObjectKey{Namespace: scan.Namespace, Name: "pipeline"}
				liveGets := 0
				reader := interceptor.NewClient(live, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if _, ok := object.(*corev1alpha1.Task); ok {
						liveGets++
						current := &corev1alpha1.Task{}
						require.NoError(t, c.Get(ctx, key, current))
						switch tt.beforeGet {
						case "delete":
							require.NoError(t, c.Delete(ctx, current))
						case "retarget":
							current.Labels[labels.LabelSecurityTarget] = "other-scan"
							require.NoError(t, c.Update(ctx, current))
						case "fail":
							return getErr
						}
					}
					return c.Get(ctx, key, object, opts...)
				}})
				cached := interceptor.NewClient(live, interceptor.Funcs{List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					applied := client.ListOptions{}
					applied.ApplyOptions(opts)
					require.IsType(t, &corev1alpha1.TaskList{}, list)
					require.True(t, applied.UnsafeDisableDeepCopy != nil && *applied.UnsafeDisableDeepCopy)
					if tt.cacheErr != nil {
						return tt.cacheErr
					}
					return informer.List(ctx, list, opts...)
				}})

				_, err := security.RetireStaleScanRuns(ctx, db, cached, reader, scan)
				wantErr, wantDeleted, wantLiveGets, wantGone := tt.wantErr, tt.wantDeleted, tt.wantLiveGets, tt.wantGone
				if stage == security.StageValidation {
					wantErr, wantDeleted, wantLiveGets, wantGone = tt.cacheErr, false, 0, tt.live == ""
				}
				if wantErr == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, wantErr)
				}
				require.Equal(t, wantLiveGets, liveGets)
				readErr := live.Get(ctx, key, &corev1alpha1.Task{})
				if wantDeleted || wantGone {
					require.True(t, apierrors.IsNotFound(readErr), "got %v", readErr)
				} else {
					require.NoError(t, readErr)
				}
				if !tt.orphan {
					after, err := db.GetScanRun(ctx, scan.Namespace, history.ID)
					require.NoError(t, err)
					require.Equal(t, wantDeleted, after.CancellationVersion != 0)
				}
			})
		}
	}
}

type taskReadTraffic struct {
	mu                              sync.Mutex
	fullLists, metadataLists, gets  int
	listBytes, metadataBytes, bytes int
}

func (m *taskReadTraffic) wrap(next http.RoundTripper) http.RoundTripper {
	return taskReadRoundTripper(func(request *http.Request) (*http.Response, error) {
		response, err := next.RoundTrip(request)
		if err != nil || request.Method != http.MethodGet || !strings.Contains(request.URL.Path, "/tasks") {
			return response, err
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		m.mu.Lock()
		defer m.mu.Unlock()
		m.bytes += len(body)
		switch {
		case !strings.HasSuffix(request.URL.Path, "/tasks"):
			m.gets++
		case strings.Contains(request.Header.Get("Accept"), "PartialObjectMetadataList"):
			m.metadataLists++
			m.metadataBytes += len(body)
		default:
			m.fullLists++
			m.listBytes += len(body)
		}
		return response, nil
	})
}

type taskReadRoundTripper func(*http.Request) (*http.Response, error)

func (f taskReadRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestScanPipelineCleanupReadsFinishedTasksAsMetadata(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to measure scan cleanup reads against an API server")
	}
	const finished, promptBytes = 20, 85_000
	environment := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases", "core.orka.ai_tasks.yaml"),
			filepath.Join("..", "..", "config", "crd", "bases", "core.orka.ai_repositoryscans.yaml"),
		},
		ErrorIfCRDPathMissing: true,
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	config.QPS = -1
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	direct, err := client.New(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	traffic := &taskReadTraffic{}
	countedConfig := rest.CopyConfig(config)
	countedConfig.WrapTransport = traffic.wrap
	reader, err := client.New(countedConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	informers, err := cache.New(config, cache.Options{Scheme: scheme})
	require.NoError(t, err)
	cached, err := client.New(countedConfig, client.Options{Scheme: scheme, Cache: &client.CacheOptions{Reader: informers}})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- informers.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-stopped)
	})

	db := setupControllerSQLiteStore(t)
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: defaultNS},
		Spec: corev1alpha1.RepositoryScanSpec{
			RepoURL: "https://github.com/example/repo", AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"},
		},
	}
	require.NoError(t, direct.Create(ctx, scan))
	run := &store.ScanRun{
		ID: "current", Namespace: scan.Namespace, RepositoryScan: scan.Name,
		RepositoryScanUID: string(scan.UID), RepositoryScanGeneration: scan.Generation, Phase: scanRunPhaseRunning,
	}
	require.NoError(t, db.CreateScanRun(ctx, run))
	active := &corev1alpha1.Task{}
	for i := range finished + 1 {
		phase := corev1alpha1.TaskPhaseSucceeded
		if i == finished {
			phase = corev1alpha1.TaskPhaseRunning
		}
		task := scanCleanupTestTask(scan, run.ID, security.StageReview, "", "")
		task.Name, task.UID = fmt.Sprintf("review-%04d", i), ""
		task.Spec = corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, AgentRef: &scan.Spec.AnalysisAgentRef, Prompt: strings.Repeat("p", promptBytes),
		}
		require.NoError(t, direct.Create(ctx, task))
		task.Status.Phase = phase
		require.NoError(t, direct.Status().Update(ctx, task))
		active = task
	}
	require.Eventually(t, func() bool {
		var tasks corev1alpha1.TaskList
		if err := cached.List(ctx, &tasks, client.InNamespace(scan.Namespace)); err != nil || len(tasks.Items) != finished+1 {
			return false
		}
		for i := range tasks.Items {
			if tasks.Items[i].Status.Phase == "" {
				return false
			}
		}
		return true
	}, 2*time.Minute, 50*time.Millisecond)

	_, err = security.RetireStaleScanRuns(ctx, db, cached, reader, scan)
	require.NoError(t, err)
	t.Logf("finished Tasks=%d full lists=%d (%d bytes) metadata lists=%d (%d bytes) Task GETs=%d total bytes=%d",
		finished, traffic.fullLists, traffic.listBytes, traffic.metadataLists, traffic.metadataBytes, traffic.gets, traffic.bytes)
	require.Zero(t, traffic.fullLists)
	require.Equal(t, 1, traffic.metadataLists)
	require.Zero(t, traffic.gets)
	require.Less(t, traffic.bytes, finished*promptBytes/10)

	scan.Spec.SubPath = "edited"
	require.NoError(t, direct.Update(ctx, scan))
	require.Greater(t, scan.Generation, run.RepositoryScanGeneration)
	_, err = security.RetireStaleScanRuns(ctx, db, cached, reader, scan)
	require.ErrorIs(t, err, security.ErrScanRunCancellationPending)
	require.True(t, apierrors.IsNotFound(direct.Get(ctx, client.ObjectKeyFromObject(active), &corev1alpha1.Task{})))
	var kept corev1alpha1.TaskList
	require.NoError(t, direct.List(ctx, &kept, client.InNamespace(scan.Namespace)))
	require.Len(t, kept.Items, finished)
}

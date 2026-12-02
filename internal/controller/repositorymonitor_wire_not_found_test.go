package controller

import (
	"errors"
	"fmt"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient/storagefault"
	"github.com/orka-agents/orka/internal/store"
	sqlitestore "github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newControllerTestSQLiteBackend(t *testing.T) *sqlitestore.Store {
	t.Helper()
	db, err := sqlitestore.NewDB(":memory:")
	if err != nil {
		t.Fatalf("sqlite.NewDB(:memory:) error = %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return sqlitestore.NewStore(db, ":memory:")
}

func storageWireNotFound(t *testing.T) error {
	t.Helper()
	remote := wiretest.State(t, newControllerTestSQLiteBackend(t))
	_, err := remote.GetResult(t.Context(), "default", "absent-task")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetResult() over the storage wire error = %v, want a not-found outcome", err)
	}
	if err == store.ErrNotFound {
		t.Fatal("storage wire returned the bare sentinel; the test no longer covers the decoded remote error")
	}
	return err
}

func TestErrorsIsStoreNotFoundMatchesWrappedSentinel(t *testing.T) {
	wireErr := storageWireNotFound(t)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "bare sentinel", err: store.ErrNotFound, want: true},
		{name: "wrapped sentinel", err: fmt.Errorf("monitor item: %w", store.ErrNotFound), want: true},
		{name: "decoded from the storage wire", err: wireErr, want: true},
		{name: "conflict", err: store.ErrConflict},
		{name: "unrelated text", err: errors.New("not found")},
		{name: "nil", err: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := errorsIsStoreNotFound(tc.err); got != tc.want {
				t.Fatalf("errorsIsStoreNotFound(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRepositoryMonitorFirstRunSelectsPullRequestWhenItemMissingOverStorageWire(t *testing.T) {
	ctx := t.Context()
	wireErr := storageWireNotFound(t)
	db, injector, err := storagefault.NewEmbeddedClient(newControllerTestSQLiteBackend(t))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, `[{"number":1,"title":"Ready","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"alice"},"base":{"ref":"main","sha":"base1","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"feature","sha":"sha1","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}]`)
	t.Cleanup(server.Close)
	monitor, secret := repositoryMonitorInventoryTestObjects("wire-first-run")
	maxPerRun := int32(1)
	monitor.Spec.Targets.PullRequests.MaxPerRun = &maxPerRun
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
	if err := db.CreateMonitorRun(ctx, &store.MonitorRun{ID: "first-run", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	missingItem := injector.Inject(storagefault.Fault{Match: storagefault.Match{Contract: storagev1.StateContract, Methods: []string{"GetMonitorItem"}}, Action: storagefault.Fail(wireErr)})
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}); err != nil {
		t.Fatal(err)
	}
	if missingItem.Hits() == 0 {
		t.Fatal("the run never read the pull request's monitor item")
	}
	missingItem.Remove()

	run, err := db.GetMonitorRun(ctx, monitor.Namespace, "first-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.Phase != repositoryMonitorRunPhaseSucceeded || run.Error != "" || run.SelectedCount != 1 || run.CreatedTaskCount != 1 {
		t.Fatalf("run = %+v, want the new pull request selected and reviewed", run)
	}
	item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "1")
	if err != nil {
		t.Fatal(err)
	}
	if item.LastVerdict != repositoryMonitorRunPhaseQueued || item.LastReviewID == "" {
		t.Fatalf("item = %+v, want a queued review", item)
	}
	var task corev1alpha1.Task
	if err := cl.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}, &task); err != nil {
		t.Fatalf("review task %q: %v", item.LastReviewID, err)
	}
}

package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

func TestRepositoryMonitorRunFailureLogOmitsGitHubResponseBody(t *testing.T) {
	const bodyMarker = "upstream-response-body-must-not-be-logged"
	var mu sync.Mutex
	var lines []string
	ctx := logf.IntoContext(t.Context(), funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{}))
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"` + bodyMarker + `"}`))
	}))
	t.Cleanup(server.Close)
	monitor, secret := repositoryMonitorInventoryTestObjects("failure-log")
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}, &corev1alpha1.Task{}).
		WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
	if err := db.CreateMonitorRun(ctx, &store.MonitorRun{ID: "failing-run", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "schedule", Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}}); err != nil {
		t.Fatal(err)
	}
	run, err := db.GetMonitorRun(ctx, monitor.Namespace, "failing-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.Phase != repositoryMonitorRunPhaseFailed {
		t.Fatalf("run = %+v, want a failed run", run)
	}

	mu.Lock()
	defer mu.Unlock()
	var failure string
	for _, line := range lines {
		if strings.Contains(line, "repository monitor run failed") {
			failure = line
		}
	}
	if failure == "" {
		t.Fatalf("no run-failure log line in %q", lines)
	}
	if strings.Contains(failure, bodyMarker) {
		t.Fatalf("run-failure log line carries the GitHub response body: %s", failure)
	}
	for _, want := range []string{`"run"="failing-run"`, `"githubStatus"=404`, `"state"="run_failed"`} {
		if !strings.Contains(failure, want) {
			t.Fatalf("run-failure log line %s lacks %s", failure, want)
		}
	}
}

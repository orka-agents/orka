/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package common

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/orka-agents/orka/internal/workerenv"
)

const controllerProxyTestToken = "worker-token"

type controllerProxyRecorder struct {
	mu       sync.Mutex
	requests []string
}

func (r *controllerProxyRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func routeDefaultTransportThroughRecordingProxy(t *testing.T) *controllerProxyRecorder {
	t.Helper()
	recorder := &controllerProxyRecorder{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.mu.Lock()
		recorder.requests = append(recorder.requests, r.Method+" "+r.URL.String())
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	original := http.DefaultTransport
	base, ok := original.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", original)
	}
	proxied := base.Clone()
	proxied.Proxy = http.ProxyURL(proxyURL)
	http.DefaultTransport = proxied
	t.Cleanup(func() {
		http.DefaultTransport = original
		proxied.CloseIdleConnections()
	})
	return recorder
}

type controllerRequestRecorder struct {
	mu            sync.Mutex
	authorization []string
}

func (r *controllerRequestRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.authorization...)
}

func newRecordingController(t *testing.T, status int) (*httptest.Server, *controllerRequestRecorder) {
	t.Helper()
	recorder := &controllerRequestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.mu.Lock()
		recorder.authorization = append(recorder.authorization, r.Header.Get("Authorization"))
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

func writeControllerProxyTestToken(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(controllerProxyTestToken), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	t.Setenv(workerenv.ServiceAccountTokenPath, path)
}

func assertControllerReachedDirectly(
	t *testing.T, proxy *controllerProxyRecorder, controller *controllerRequestRecorder,
) {
	t.Helper()
	if got := proxy.count(); got != 0 {
		t.Fatalf("proxy received %d controller requests, want none", got)
	}
	seen := controller.seen()
	if len(seen) == 0 {
		t.Fatal("controller received no request")
	}
	for _, authorization := range seen {
		if authorization != "Bearer "+controllerProxyTestToken {
			t.Fatalf("controller Authorization = %q, want the worker token", authorization)
		}
	}
}

func TestSubmitResultReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newRecordingController(t, http.StatusOK)
	proxy := routeDefaultTransportThroughRecordingProxy(t)
	writeControllerProxyTestToken(t)
	t.Setenv(workerenv.ResultStdout, "")
	t.Setenv(workerenv.ResultEndpoint, controller.URL+"/internal/v1/results/ns/task")

	if err := SubmitResultContext(context.Background(), []byte(`{"summary":"ok"}`)); err != nil {
		t.Fatalf("SubmitResultContext() error = %v", err)
	}
	assertControllerReachedDirectly(t, proxy, controllerRequests)
}

func TestEventRecorderReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newRecordingController(t, http.StatusAccepted)
	proxy := routeDefaultTransportThroughRecordingProxy(t)
	writeControllerProxyTestToken(t)
	t.Setenv(workerenv.ControllerURL, controller.URL)
	t.Setenv(workerenv.TaskNamespace, "ns")
	t.Setenv(workerenv.TaskName, "task")
	t.Setenv(workerenv.SessionName, "")

	recorder, ok := NewHTTPEventRecorderFromEnv().(*HTTPEventRecorder)
	if !ok {
		t.Fatal("NewHTTPEventRecorderFromEnv() did not return an HTTP recorder")
	}
	if err := recorder.RecordStrict(context.Background(), "worker.started"); err != nil {
		t.Fatalf("RecordStrict() error = %v", err)
	}
	assertControllerReachedDirectly(t, proxy, controllerRequests)
}

func TestPrepareWorkspacePriorResultReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newRecordingController(t, http.StatusNotFound)
	proxy := routeDefaultTransportThroughRecordingProxy(t)
	writeControllerProxyTestToken(t)
	t.Setenv(workerenv.ControllerURL, controller.URL)
	t.Setenv(workerenv.PriorTask, "prior")
	t.Setenv(workerenv.PriorTaskNamespace, "ns")

	_ = PrepareWorkspace(t.TempDir())
	assertControllerReachedDirectly(t, proxy, controllerRequests)
}

func TestUploadArtifactsReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newRecordingController(t, http.StatusCreated)
	proxy := routeDefaultTransportThroughRecordingProxy(t)
	writeControllerProxyTestToken(t)
	prepareArtifactsDir(t)
	writeArtifactFile(t, "evidence.txt", []byte("evidence"))
	t.Setenv(workerenv.ControllerURL, controller.URL)
	t.Setenv(workerenv.TaskNamespace, "ns")
	t.Setenv(workerenv.TaskName, "task")

	if err := UploadArtifactsContext(context.Background()); err != nil {
		t.Fatalf("UploadArtifactsContext() error = %v", err)
	}
	assertControllerReachedDirectly(t, proxy, controllerRequests)
}

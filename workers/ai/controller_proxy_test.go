/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/orka-agents/orka/internal/workerenv"
)

const controllerProxyTestToken = "worker-token"

type controllerProxyTestRecorder struct {
	mu            sync.Mutex
	authorization []string
}

func (r *controllerProxyTestRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.authorization = append(r.authorization, req.Header.Get("Authorization"))
}

func (r *controllerProxyTestRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.authorization...)
}

func newControllerProxyTestServer(t *testing.T, body string) (*httptest.Server, *controllerProxyTestRecorder) {
	t.Helper()
	recorder := &controllerProxyTestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

func routeDefaultTransportThroughRecordingProxy(t *testing.T, body string) *controllerProxyTestRecorder {
	t.Helper()
	proxy, recorder := newControllerProxyTestServer(t, body)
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

func setControllerProxyTestEnv(t *testing.T, controllerURL string) {
	t.Helper()
	t.Setenv(workerenv.ControllerURL, controllerURL)
	t.Setenv(workerenv.TaskName, "task")
	t.Setenv(workerenv.TaskNamespace, "ns")
	t.Setenv(workerenv.ServiceAccountToken, controllerProxyTestToken)
}

func assertControllerReachedWithoutProxy(t *testing.T, proxy, controller *controllerProxyTestRecorder) {
	t.Helper()
	if got := proxy.seen(); len(got) != 0 {
		t.Fatalf("proxy received %d controller requests, want none", len(got))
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

func TestFetchDurableMemoriesReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, `{"memories":[]}`)
	proxy := routeDefaultTransportThroughRecordingProxy(t, `{"memories":[]}`)
	setControllerProxyTestEnv(t, controller.URL)

	_, _, _ = fetchDurableMemories(context.Background(), controller.URL+"/internal/v1/memories")
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests)
}

func TestLoadPlanContextReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, `{}`)
	proxy := routeDefaultTransportThroughRecordingProxy(t, `{}`)
	setControllerProxyTestEnv(t, controller.URL)

	_, _ = loadPlanContext(context.Background())
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests)
}

func TestMemoryConsolidationClientReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, `{}`)
	proxy := routeDefaultTransportThroughRecordingProxy(t, `{}`)
	setControllerProxyTestEnv(t, controller.URL)

	client, err := newMemoryConsolidationClient()
	if err != nil {
		t.Fatalf("newMemoryConsolidationClient() error = %v", err)
	}
	_ = client.postOnce(context.Background(), "/runs", []byte(`{}`), nil)
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests)
}

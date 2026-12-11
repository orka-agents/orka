/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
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

func routeDefaultTransportThroughRecordingProxy(t *testing.T, body string) *controllerProxyTestRecorder {
	t.Helper()
	recorder := &controllerProxyTestRecorder{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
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

func newControllerProxyTestServer(t *testing.T, status int, body string) (*httptest.Server, *controllerProxyTestRecorder) {
	t.Helper()
	recorder := &controllerProxyTestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

func setControllerProxyTestEnv(t *testing.T, controllerURL string) {
	t.Helper()
	t.Setenv(envOrkaControllerURL, controllerURL)
	t.Setenv(envOrkaTaskName, "task")
	t.Setenv(envOrkaTaskNamespace, "ns")
	t.Setenv(envOrkaParentTask, "parent")
	t.Setenv(workerenv.ServiceAccountToken, controllerProxyTestToken)
}

func assertControllerReachedWithoutProxy(t *testing.T, proxy, controller *controllerProxyTestRecorder, wantToken bool) {
	t.Helper()
	if got := proxy.seen(); len(got) != 0 {
		t.Fatalf("proxy received %d controller requests, want none", len(got))
	}
	seen := controller.seen()
	if len(seen) == 0 {
		t.Fatal("controller received no request")
	}
	if !wantToken {
		return
	}
	for _, authorization := range seen {
		if authorization != "Bearer "+controllerProxyTestToken {
			t.Fatalf("controller Authorization = %q, want the worker token", authorization)
		}
	}
}

func TestSendMessageReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, http.StatusOK, "{}")
	proxy := routeDefaultTransportThroughRecordingProxy(t, "{}")
	setControllerProxyTestEnv(t, controller.URL)

	if _, err := sendMessageViaController(context.Background(), "sibling", "hello"); err != nil {
		t.Fatalf("sendMessageViaController() error = %v", err)
	}
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests, false)
}

func TestCheckMessagesReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, http.StatusOK, "[]")
	proxy := routeDefaultTransportThroughRecordingProxy(t, "[]")
	setControllerProxyTestEnv(t, controller.URL)

	if _, err := NewCheckMessagesTool().Execute(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("check_messages Execute() error = %v", err)
	}
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests, false)
}

func TestUpdatePlanReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, http.StatusNoContent, "")
	proxy := routeDefaultTransportThroughRecordingProxy(t, "")
	setControllerProxyTestEnv(t, controller.URL)

	args := json.RawMessage(`{"summary":"progress","plan_document":"plan","progress_pct":10}`)
	if _, err := NewUpdatePlanTool().Execute(context.Background(), args); err != nil {
		t.Fatalf("update_plan Execute() error = %v", err)
	}
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests, true)
}

func TestFetchTaskResultReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, http.StatusOK, `{"result":"done"}`)
	proxy := routeDefaultTransportThroughRecordingProxy(t, `{"result":"done"}`)
	setControllerProxyTestEnv(t, controller.URL)

	if _, err := fetchTaskResult(context.Background(), "child"); err != nil {
		t.Fatalf("fetchTaskResult() error = %v", err)
	}
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests, false)
}

func TestInternalControllerRequestReachesControllerWithoutProcessProxy(t *testing.T) {
	controller, controllerRequests := newControllerProxyTestServer(t, http.StatusOK, "{}")
	proxy := routeDefaultTransportThroughRecordingProxy(t, "{}")
	setControllerProxyTestEnv(t, controller.URL)

	cfg, err := loadInternalControllerConfig()
	if err != nil {
		t.Fatalf("loadInternalControllerConfig() error = %v", err)
	}
	if _, err := doInternalControllerRequest(context.Background(), cfg, http.MethodGet, cfg.url("/internal/v1/memories", nil), nil); err != nil {
		t.Fatalf("doInternalControllerRequest() error = %v", err)
	}
	assertControllerReachedWithoutProxy(t, proxy, controllerRequests, true)
}

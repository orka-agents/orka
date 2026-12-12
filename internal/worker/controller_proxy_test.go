/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/workerenv"
)

type processProxyRecorder struct {
	mu      sync.Mutex
	targets []string
}

func (r *processProxyRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.targets...)
}

func routeDefaultTransportThroughProxy(t *testing.T, handler http.Handler) *processProxyRecorder {
	t.Helper()
	recorder := &processProxyRecorder{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.mu.Lock()
		recorder.targets = append(recorder.targets, r.URL.String())
		recorder.mu.Unlock()
		handler.ServeHTTP(w, r)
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

func TestToolExecutorOrkaMCPProxyBypassesProcessProxy(t *testing.T) {
	controller, controllerRequests := newRecordingMCPServer(t)
	proxyHandler, _ := newRecordingMCPServer(t)
	proxy := routeDefaultTransportThroughProxy(t, proxyHandler.Config.Handler)
	executor := &ToolExecutor{client: &http.Client{}, namespace: "tenant"}
	if err := executor.SetSubstrateMCPProxy(controller.URL, func() (string, error) { return "worker-sa-token", nil }); err != nil {
		t.Fatal(err)
	}
	executor.SetTransactionAuthority("task-txn-token", []string{"tools:call"})

	if _, err := executor.Execute(context.Background(), substrateMCPTestTool(), json.RawMessage(`{"q":"x"}`)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := proxy.seen(); len(got) != 0 {
		t.Fatalf("proxy received %v, want no Orka MCP proxy request", got)
	}
	requests := controllerRequests()
	if len(requests) == 0 {
		t.Fatal("controller received no MCP proxy request")
	}
	for i, request := range requests {
		if auth := request.header.Get("Authorization"); auth != "Bearer worker-sa-token" {
			t.Fatalf("request %d Authorization = %q, want the workload token", i, auth)
		}
	}
}

func TestToolExecutorEnvTokenExchangeBypassesProcessProxy(t *testing.T) {
	var exchanges int
	var mu sync.Mutex
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		exchanges++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":      "downstream-token",
			"issued_token_type": "urn:ietf:params:oauth:token-type:txn_token",
			"token_type":        "N_A",
		})
	}))
	t.Cleanup(tts.Close)
	proxy := routeDefaultTransportThroughProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	subjectTokenPath := filepath.Join(t.TempDir(), "subject-token")
	if err := os.WriteFile(subjectTokenPath, []byte("parent-txn-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerenv.ContextTokenTTSEndpoint, tts.URL+"/token")
	t.Setenv(workerenv.ContextTokenTTSTokenSource, contexttoken.TTSTokenSourceIncoming)
	t.Setenv(workerenv.TransactionTokenFile, subjectTokenPath)
	t.Setenv(workerenv.ContextTokenSubjectTokenFile, subjectTokenPath)
	t.Setenv(workerenv.ContextTokenOutboundScope, "tools:call")
	t.Setenv(workerenv.TransactionScopes, "tools:call")

	executor := &ToolExecutor{client: &http.Client{}, namespace: "default", secretPath: "/secrets/tools"}
	tool := &corev1alpha1.Tool{Spec: corev1alpha1.ToolSpec{HTTP: &corev1alpha1.HTTPExecution{URL: "http://tool.example.test/run"}}}
	_, _ = executor.Execute(context.Background(), tool, nil)

	mu.Lock()
	got := exchanges
	mu.Unlock()
	if got != 1 {
		t.Fatalf("token exchanges reaching the token service directly = %d, want 1", got)
	}
	ttsHost := strings.TrimPrefix(tts.URL, "http://")
	for _, target := range proxy.seen() {
		if strings.Contains(target, ttsHost) {
			t.Fatalf("proxy received token exchange request %q", target)
		}
	}
}

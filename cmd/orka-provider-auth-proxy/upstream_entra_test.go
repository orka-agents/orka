/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/provideridentity"
)

const (
	testEntraTenant      = "11111111-1111-1111-1111-111111111111"
	testEntraClient      = "22222222-2222-2222-2222-222222222222"
	testProxyCredential  = "proxy-sa-token"
	testUpstreamToken    = "upstream-data-plane-token"
	testUpstreamBasePath = "/openai"
	testRuntimePath      = "/v1/responses"
)

type fakeAzureResource struct {
	mu                  sync.Mutex
	issuerFailureStatus int
	throttleFirst       int
	tokenForms          []map[string]string
	modelCalls          []modelCall
}

type modelCall struct {
	path, authorization, apiKey, model string
}

func (f *fakeAzureResource) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /"+testEntraTenant+"/oauth2/v2.0/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		f.tokenForms = append(f.tokenForms, map[string]string{
			"client_id": r.PostForm.Get("client_id"), "scope": r.PostForm.Get("scope"),
			"client_assertion": r.PostForm.Get("client_assertion"),
		})
		status := f.issuerFailureStatus
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": testUpstreamToken, "expires_in": 3599})
	})
	mux.HandleFunc("POST "+testUpstreamBasePath+testRuntimePath, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.modelCalls = append(f.modelCalls, modelCall{
			path: r.URL.Path, authorization: r.Header.Get("Authorization"), apiKey: r.Header.Get("Api-Key"), model: body.Model,
		})
		throttled := len(f.modelCalls) <= f.throttleFirst
		f.mu.Unlock()
		if throttled {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","status":"completed"}`)
	})
	return mux
}

func (f *fakeAzureResource) calls() ([]map[string]string, []modelCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.tokenForms...), append([]modelCall(nil), f.modelCalls...)
}

func testEntraIdentities(t *testing.T, authority, allowed string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"identities": []any{map[string]any{
		"name": "models", "tenantID": testEntraTenant, "clientID": testEntraClient,
		"authority": authority, "allowedEndpoints": []string{allowed},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func testProxyCredentialFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(testProxyCredential+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newEntraTestProxy(t *testing.T, server *httptest.Server) *providerAuthProxy {
	t.Helper()
	tokens, err := newStaticBearerTokenStore([]byte(testSharedProviderToken))
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := newProviderAuthProxyWithTokenStore(proxyConfig{
		UpstreamBaseURL: server.URL + testUpstreamBasePath,
		UpstreamEntra: upstreamEntraConfig{
			Identities: testEntraIdentities(t, server.URL, server.URL),
			Identity:   "models", TokenFile: testProxyCredentialFile(t),
		},
	}, tokens)
	if err != nil {
		t.Fatal(err)
	}
	proxy.client.Transport = server.Client().Transport
	proxy.upstreamEntra.source.HTTPClient = server.Client()
	return proxy
}

func sendThroughProxy(proxy *providerAuthProxy, model string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, testRuntimePath, strings.NewReader(`{"model":"`+model+`","input":"hi"}`))
	request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
	request.Header.Set("Api-Key", "caller-key")
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	return response
}

func TestUpstreamEntraAuthenticatesTheUpstreamWithTheProxysIdentity(t *testing.T) {
	fake := &fakeAzureResource{}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)

	for _, model := range []string{"gpt-6.2-sol", "gpt-6-luna"} {
		response := sendThroughProxy(proxy, model)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), testUpstreamToken) || strings.Contains(strings.Join(headerValues(response.Header()), " "), testUpstreamToken) {
			t.Fatal("the upstream token reached the caller")
		}
	}
	forms, calls := fake.calls()
	if len(calls) != 2 || calls[0].model != "gpt-6.2-sol" || calls[1].model != "gpt-6-luna" {
		t.Fatalf("model calls = %+v, want each caller's model unchanged", calls)
	}
	for _, call := range calls {
		if call.authorization != "Bearer "+testUpstreamToken || call.apiKey != "" || call.path != testUpstreamBasePath+testRuntimePath {
			t.Fatalf("upstream call = %+v, want only the proxy's Entra token at %s%s", call, testUpstreamBasePath, testRuntimePath)
		}
	}
	if len(forms) != 1 {
		t.Fatalf("token requests = %d, want one cached token", len(forms))
	}
	if forms[0]["client_assertion"] != testProxyCredential || forms[0]["client_id"] != testEntraClient ||
		forms[0]["scope"] != "https://ai.azure.com/.default" {
		t.Fatalf("token request = %+v, want the proxy's credential for the identity's scope", forms[0])
	}
}

func TestUpstreamEntraRetriesAThrottledRequestWithTheProxysIdentity(t *testing.T) {
	fake := &fakeAzureResource{throttleFirst: 1}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)
	proxy.upstreamRetry = newUpstreamRetry(true, 0)
	proxy.upstreamRetry.sleep = func(context.Context, time.Duration) bool { return true }

	response := sendThroughProxy(proxy, "gpt-6.2-sol")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", response.Code, response.Body.String())
	}
	forms, calls := fake.calls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %+v, want the throttled send and one retry", calls)
	}
	for _, call := range calls {
		if call.authorization != "Bearer "+testUpstreamToken || call.apiKey != "" || call.model != "gpt-6.2-sol" {
			t.Fatalf("upstream call = %+v, want every send to carry only the proxy's Entra token", call)
		}
	}
	if len(forms) != 1 {
		t.Fatalf("token requests = %d, want the retry to reuse the cached token", len(forms))
	}
}

func TestUpstreamEntraLendsItsIdentityOnlyToModelOperations(t *testing.T) {
	fake := &fakeAzureResource{}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)

	for _, operation := range []struct{ method, path string }{
		{http.MethodGet, "/v1/files"},
		{http.MethodPost, "/v1/files"},
		{http.MethodPost, "/v1/batches"},
		{http.MethodPost, "/v1/fine_tuning/jobs"},
		{http.MethodPost, "/v1/vector_stores"},
		{http.MethodDelete, "/v1/responses/resp_1"},
		{http.MethodGet, "/v1/responses/resp_1"},
		{http.MethodGet, testRuntimePath},
		{http.MethodPut, testRuntimePath},
		{http.MethodPost, "/v1/responses/"},
		{http.MethodPost, "/v1/models"},
		{http.MethodPost, "/responses"},
		{http.MethodPost, "/v1/v1/responses"},
		{http.MethodPost, "/deployments/gpt/chat/completions"},
	} {
		request := httptest.NewRequest(operation.method, operation.path, strings.NewReader(`{"model":"gpt-6-luna"}`))
		request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Fatalf("%s %s: status = %d, want 403", operation.method, operation.path, response.Code)
		}
	}
	if forms, calls := fake.calls(); len(forms) != 0 || len(calls) != 0 {
		t.Fatalf("token requests = %d, upstream calls = %+v; want neither for operations outside the model API", len(forms), calls)
	}
}

func TestUpstreamEntraAuthenticatesEveryModelOperation(t *testing.T) {
	fake := &fakeAzureResource{}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)

	for _, operation := range []struct{ method, path string }{
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/responses/compact"},
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodGet, "/v1/models"},
		{http.MethodGet, "/v1/models?api-version=preview"},
	} {
		if path, _, _ := strings.Cut(operation.path, "?"); !entraPermitsOperation(operation.method, path) {
			t.Fatalf("%s %s is refused, want it served", operation.method, operation.path)
		}
		request, err := http.NewRequest(operation.method, server.URL+testUpstreamBasePath+operation.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := proxy.upstreamEntra.authenticate(context.Background(), request); err != nil {
			t.Fatalf("%s %s: authenticate() = %v", operation.method, operation.path, err)
		}
		if request.Header.Get(authorizationHeader) != "Bearer "+testUpstreamToken {
			t.Fatalf("%s %s: the proxy's Entra token was not attached", operation.method, operation.path)
		}
	}
}

func TestUpstreamEntraWithholdsItsTokenFromUpstreamURLsOutsideTheModelAPI(t *testing.T) {
	fake := &fakeAzureResource{}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)

	for _, operation := range []struct{ method, target string }{
		{http.MethodPost, server.URL + testUpstreamBasePath + "/v1/files"},
		{http.MethodGet, server.URL + testUpstreamBasePath + testRuntimePath},
		{http.MethodPost, server.URL + testRuntimePath},
		{http.MethodPost, server.URL + "/other" + testUpstreamBasePath + testRuntimePath},
		{http.MethodPost, server.URL + testUpstreamBasePath + "/v1%2Fresponses"},
	} {
		request, err := http.NewRequest(operation.method, operation.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := proxy.upstreamEntra.authenticate(context.Background(), request); !errors.Is(err, errUpstreamOperation) {
			t.Fatalf("%s %s: authenticate() = %v, want %v", operation.method, operation.target, err, errUpstreamOperation)
		}
		if request.Header.Get(authorizationHeader) != "" {
			t.Fatalf("%s %s: the upstream token was attached", operation.method, operation.target)
		}
	}
	if forms, _ := fake.calls(); len(forms) != 0 {
		t.Fatalf("token requests = %d, want none for upstream URLs outside the model API", len(forms))
	}
}

func TestUpstreamEntraTokenFailureFailsClosedAndRecovers(t *testing.T) {
	for name, status := range map[string]int{"refused": http.StatusUnauthorized, "unavailable": http.StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeAzureResource{issuerFailureStatus: status}
			server := httptest.NewTLSServer(fake.handler(t))
			t.Cleanup(server.Close)
			proxy := newEntraTestProxy(t, server)
			proxy.upstreamRetry = newUpstreamRetry(true, 0)

			response := sendThroughProxy(proxy, "gpt-6-luna")
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", response.Code)
			}
			proxy.upstreamRetry.budget.mu.Lock()
			held := proxy.upstreamRetry.budget.used
			proxy.upstreamRetry.budget.mu.Unlock()
			if held != 0 {
				t.Fatalf("retry buffer budget holds %d bytes after the token failure, want 0", held)
			}
			if strings.Contains(response.Body.String(), testProxyCredential) {
				t.Fatal("the proxy's credential reached the caller")
			}
			if _, calls := fake.calls(); len(calls) != 0 {
				t.Fatalf("upstream calls = %d, want none without a token", len(calls))
			}

			fake.mu.Lock()
			fake.issuerFailureStatus = 0
			fake.mu.Unlock()
			if response := sendThroughProxy(proxy, "gpt-6-luna"); response.Code != http.StatusOK {
				t.Fatalf("status after recovery = %d, want 200", response.Code)
			}
		})
	}
}

func TestUpstreamEntraConfigurationFailsClosed(t *testing.T) {
	tokens, err := newStaticBearerTokenStore([]byte(testSharedProviderToken))
	if err != nil {
		t.Fatal(err)
	}
	const authority = "https://login.example"
	tokenFile := testProxyCredentialFile(t)
	allowed := upstreamEntraConfig{Identities: testEntraIdentities(t, authority, "https://res.openai.azure.com"), Identity: "models", TokenFile: tokenFile}
	if _, err := newProviderAuthProxyWithTokenStore(proxyConfig{UpstreamBaseURL: "https://res.openai.azure.com/openai", UpstreamEntra: allowed}, tokens); err != nil {
		t.Fatalf("the allowed upstream did not start: %v", err)
	}
	if _, err := newProviderAuthProxyWithTokenStore(proxyConfig{UpstreamBaseURL: "https://other.openai.azure.com/openai", UpstreamEntra: allowed}, tokens); !errors.Is(err, provideridentity.ErrEndpointNotAllowed) {
		t.Fatalf("upstream outside allowedEndpoints: err = %v, want %v", err, provideridentity.ErrEndpointNotAllowed)
	}
	for name, cfg := range map[string]proxyConfig{
		"plain http upstream": {UpstreamBaseURL: "http://res.openai.azure.com/openai", UpstreamEntra: upstreamEntraConfig{
			Identities: testEntraIdentities(t, authority, "https://res.openai.azure.com"), Identity: "models", TokenFile: tokenFile}},
		"unknown identity": {UpstreamBaseURL: "https://res.openai.azure.com/openai", UpstreamEntra: upstreamEntraConfig{
			Identities: testEntraIdentities(t, authority, "https://res.openai.azure.com"), Identity: "other", TokenFile: tokenFile}},
		"identity without identities": {UpstreamBaseURL: "https://res.openai.azure.com/openai", UpstreamEntra: upstreamEntraConfig{
			Identity: "models", TokenFile: tokenFile}},
		"identities without identity": {UpstreamBaseURL: "https://res.openai.azure.com/openai", UpstreamEntra: upstreamEntraConfig{
			Identities: testEntraIdentities(t, authority, "https://res.openai.azure.com"), TokenFile: tokenFile}},
	} {
		if _, err := newProviderAuthProxyWithTokenStore(cfg, tokens); err == nil {
			t.Errorf("%s: the proxy started", name)
		}
	}
}

func TestUpstreamEntraRejectsAnUpstreamBaseEndingInV1(t *testing.T) {
	tokens, err := newStaticBearerTokenStore([]byte(testSharedProviderToken))
	if err != nil {
		t.Fatal(err)
	}
	upstreamEntra := upstreamEntraConfig{
		Identities: testEntraIdentities(t, "https://login.example", "https://res.openai.azure.com"),
		Identity:   "models", TokenFile: testProxyCredentialFile(t),
	}
	for _, base := range []string{"https://res.openai.azure.com/openai/v1", "https://res.openai.azure.com/openai/v1/", "https://res.openai.azure.com/V1"} {
		_, err := newProviderAuthProxyWithTokenStore(proxyConfig{UpstreamBaseURL: base, UpstreamEntra: upstreamEntra}, tokens)
		if !errors.Is(err, errUpstreamVersionedBasePath) || !strings.Contains(err.Error(), "/openai base URL") {
			t.Errorf("upstream %s: err = %v, want %v", base, err, errUpstreamVersionedBasePath)
		}
	}
	if _, err := newProviderAuthProxyWithTokenStore(proxyConfig{UpstreamBaseURL: "https://res.openai.azure.com/openai", UpstreamEntra: upstreamEntra}, tokens); err != nil {
		t.Fatalf("upstream /openai base: %v", err)
	}
}

func TestUpstreamEntraTokenStaysOnTheUpstreamOrigin(t *testing.T) {
	fake := &fakeAzureResource{}
	server := httptest.NewTLSServer(fake.handler(t))
	t.Cleanup(server.Close)
	proxy := newEntraTestProxy(t, server)
	for _, target := range []string{"https://attacker.example" + testUpstreamBasePath + testRuntimePath, "http" + strings.TrimPrefix(server.URL, "https") + testUpstreamBasePath + testRuntimePath} {
		request, _ := http.NewRequest(http.MethodPost, target, nil)
		if err := proxy.upstreamEntra.authenticate(context.Background(), request); err == nil || request.Header.Get(authorizationHeader) != "" {
			t.Fatalf("authenticate(%s) = %v, Authorization %q; want a refusal", target, err, request.Header.Get(authorizationHeader))
		}
	}
	if forms, _ := fake.calls(); len(forms) != 0 {
		t.Fatalf("token requests = %d, want none for another origin", len(forms))
	}
}

func headerValues(header http.Header) []string {
	var values []string
	for _, v := range header {
		values = append(values, v...)
	}
	return values
}

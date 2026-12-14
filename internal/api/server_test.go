/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type mockHealthChecker struct{}

func (m *mockHealthChecker) HealthCheck(_ context.Context) error { return nil }

func TestNewServer(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port:           8080,
		WatchNamespace: "default",
		ExecutionMode:  executionmode.HarnessV2,
	}

	server := NewServer(fakeClient, nil, config)
	if server == nil {
		t.Fatal("NewServer returned nil")
	}

	if server.app == nil {
		t.Error("app is nil")
	}
	if server.handlers == nil {
		t.Error("handlers is nil")
	}
	if server.config.Port != 8080 {
		t.Errorf("Port = %d, want 8080", server.config.Port)
	}
	if server.config.Chat.ExecutionMode != executionmode.HarnessV2 ||
		server.handlers.executionMode != executionmode.HarnessV2 ||
		server.chatHandler.config.ExecutionMode != executionmode.HarnessV2 {
		t.Fatal("execution mode was not propagated to every Agent producer")
	}
}

func TestServer_HealthEndpoints(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port:          8080,
		HealthChecker: &mockHealthChecker{},
	}

	server := NewServer(fakeClient, nil, config)

	tests := []struct {
		name   string
		path   string
		status int
	}{
		{"healthz", "/healthz", http.StatusOK},
		{"readyz", "/readyz", http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			resp, err := server.app.Test(req)
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}
			if resp.StatusCode != tt.status {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, tt.status)
			}
		})
	}
}

func TestServer_APIRoutes_RequireAuth(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 8080,
	}

	server := NewServer(fakeClient, nil, config)

	apiEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/tasks"},
		{http.MethodPost, "/api/v1/tasks"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodGet, "/api/v1/tools"},
		{http.MethodGet, "/api/v1/agents"},
	}

	for _, ep := range apiEndpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			resp, err := server.app.Test(req)
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
			}
		})
	}
}

func TestCustomErrorHandler(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		err      error
		wantCode int
	}{
		{
			name:     "fiber error",
			err:      fiber.NewError(fiber.StatusBadRequest, "bad request"),
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "fiber not found",
			err:      fiber.NewError(fiber.StatusNotFound, "not found"),
			wantCode: http.StatusNotFound,
		},
		{
			name:     "generic error",
			err:      fiber.NewError(fiber.StatusInternalServerError, "something went wrong"),
			wantCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fiber.New(fiber.Config{
				ErrorHandler: customErrorHandler,
			})
			app.Get("/api/test", func(c fiber.Ctx) error {
				return tt.err
			})

			req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}

			if resp.StatusCode != tt.wantCode {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, tt.wantCode)
			}
		})
	}
}

func TestServerConfig(t *testing.T) {
	t.Parallel()
	config := ServerConfig{
		Port:           8080,
		WatchNamespace: "custom-ns",
	}

	if config.Port != 8080 {
		t.Errorf("Port = %d, want 8080", config.Port)
	}
	if config.WatchNamespace != "custom-ns" {
		t.Errorf("WatchNamespace = %s, want custom-ns", config.WatchNamespace)
	}
}

func TestServer_CORS(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 8080,
	}

	server := NewServer(fakeClient, nil, config)

	req := httptest.NewRequest(http.MethodOptions, "/healthz", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", "GET")

	resp, err := server.app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}

	if corsHeader := resp.Header.Get("Access-Control-Allow-Origin"); corsHeader != "" {
		t.Errorf("Access-Control-Allow-Origin = %q without configured origins, want none", corsHeader)
	}
}

func TestServerCORSAllowsOnlyConfiguredOrigins(t *testing.T) {
	t.Setenv("ORKA_CORS_ALLOWED_ORIGINS", " https://dashboard.example.test , ")
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	server := NewServer(fake.NewClientBuilder().WithScheme(scheme).Build(), nil, ServerConfig{Port: 8080})
	for origin, want := range map[string]string{
		"https://dashboard.example.test": "https://dashboard.example.test",
		"https://other.example.test":     "",
	} {
		req := httptest.NewRequest(http.MethodOptions, "/healthz", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		resp, err := server.app.Test(req)
		if err != nil {
			t.Fatalf("Test request failed: %v", err)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %q: Access-Control-Allow-Origin = %q, want %q", origin, got, want)
		}
	}
}

func TestAPICORSAllowedOriginsIgnoresBlankEntries(t *testing.T) {
	t.Parallel()
	if got := apiCORSAllowedOrigins(""); len(got) != 0 {
		t.Fatalf("apiCORSAllowedOrigins(empty) = %v, want none", got)
	}
	if got := apiCORSAllowedOrigins(" , "); len(got) != 0 {
		t.Fatalf("apiCORSAllowedOrigins(blank) = %v, want none", got)
	}
	if got := apiCORSAllowedOrigins("https://a.example, https://b.example"); len(got) != 2 || got[1] != "https://b.example" {
		t.Fatalf("apiCORSAllowedOrigins(list) = %v", got)
	}
}

func TestServer_RequestID(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 8080,
	}

	server := NewServer(fakeClient, nil, config)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	resp, err := server.app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}

	requestID := resp.Header.Get("X-Request-Id")
	if requestID == "" {
		t.Error("Missing X-Request-Id header")
	}
}

func TestServer_Start_ContextCancellation(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 0,
	}

	server := NewServer(fakeClient, nil, config)

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Start(ctx)
	}()

	cancel()

	err := <-errCh
	if err != nil {
		t.Errorf("Start() returned error on clean shutdown: %v", err)
	}
}

func TestCustomErrorHandler_NonFiberError(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: customErrorHandler,
	})
	app.Get("/api/fail", func(c fiber.Ctx) error {
		return fmt.Errorf("plain go error")
	})

	req := httptest.NewRequest(http.MethodGet, "/api/fail", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
	}
}

func TestCustomErrorHandler_NonAPI404_ServesSPA(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: customErrorHandler,
	})
	app.State().Set(dashboardStateKey, true)
	app.Get("/api/test", func(c fiber.Ctx) error {
		return c.SendString("api")
	})

	req := httptest.NewRequest(http.MethodGet, "/some-ui-route", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %s, want text/html", ct)
	}
}

func TestCustomErrorHandler_NonAPI404_WithoutDashboardReturnsJSON(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: customErrorHandler,
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/some-ui-route", nil))
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %s, want application/json", ct)
	}
}

func TestCustomErrorHandler_API404_ReturnsJSON(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: customErrorHandler,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/nonexistent", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}

	body := make([]byte, 1024)
	n, _ := resp.Body.Read(body)
	bodyStr := string(body[:n])
	if len(bodyStr) == 0 {
		t.Error("expected non-empty body for API 404")
	}
}

func TestCustomErrorHandler_Health404_ReturnsJSON(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: customErrorHandler,
	})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
}

func TestCustomErrorHandler_CompatAPI404_ReturnsProviderError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		path      string
		assertErr func(t *testing.T, body []byte)
	}{
		{
			name: "openai",
			path: "/openai/v1/nonexistent",
			assertErr: func(t *testing.T, body []byte) {
				t.Helper()
				var payload OAIError
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("body is not an OpenAI error envelope: %v (%s)", err, body)
				}
				if payload.Error.Type != "invalid_request_error" {
					t.Errorf("error.type = %q, want invalid_request_error", payload.Error.Type)
				}
				if !strings.Contains(payload.Error.Message, "/openai/v1/nonexistent") {
					t.Errorf("error.message = %q, want it to name the path", payload.Error.Message)
				}
			},
		},
		{
			name: "openai upper case",
			path: "/OPENAI/v1/nonexistent",
			assertErr: func(t *testing.T, body []byte) {
				t.Helper()
				var payload OAIError
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("body is not an OpenAI error envelope: %v (%s)", err, body)
				}
				if payload.Error.Type != "invalid_request_error" {
					t.Errorf("error.type = %q, want invalid_request_error", payload.Error.Type)
				}
			},
		},
		{
			name: "anthropic",
			path: "/anthropic/v1/nonexistent",
			assertErr: func(t *testing.T, body []byte) {
				t.Helper()
				var payload AnthropicError
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("body is not an Anthropic error envelope: %v (%s)", err, body)
				}
				if payload.Type != "error" {
					t.Errorf("type = %q, want error", payload.Type)
				}
				if payload.Error.Type != "not_found_error" {
					t.Errorf("error.type = %q, want not_found_error", payload.Error.Type)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})

			resp, err := app.Test(httptest.NewRequest(http.MethodPost, tt.path, nil))
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusNotFound)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("Failed to read body: %v", err)
			}
			tt.assertErr(t, body)
		})
	}
}

func TestCustomErrorHandler_OpenAIConversations_ReturnsNotImplemented(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/openai/v1/conversations", nil))
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusNotImplemented)
	}
	if got := resp.Header.Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read body: %v", err)
	}
	var payload OAIError
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("body is not an OpenAI error envelope: %v (%s)", err, body)
	}
	if !strings.Contains(payload.Error.Message, "/openai/v1/responses") {
		t.Errorf("error.message = %q, want it to name the supported route", payload.Error.Message)
	}
}

func TestServer_SetupRoutes_WithChat(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 8080,
		Chat: ChatConfig{Enabled: true},
	}

	server := NewServer(fakeClient, nil, config)
	if server.chatHandler == nil {
		t.Error("chatHandler should be non-nil when chat is enabled")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat", nil)
	resp, err := server.app.Test(req)
	if err != nil {
		t.Fatalf("Test request failed: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
}

func TestServer_SetupRoutes_OpenAI(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := ServerConfig{
		Port: 8080,
	}

	server := NewServer(fakeClient, nil, config)

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/openai/v1/chat/completions"},
		{http.MethodPost, "/openai/v1/responses"},
		{http.MethodGet, "/openai/v1/models"},
	}

	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			resp, err := server.app.Test(req)
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
			}
		})
	}
}

func TestServer_SetupRoutes_InternalAPI(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	db, _ := sqlite.NewDB(":memory:")
	ss := testStorageClient(sqlite.NewStore(db, ":memory:"))

	config := ServerConfig{
		Port:         8080,
		ResultStore:  ss,
		SessionStore: ss,
		PlanStore:    ss,
		MessageStore: ss,
	}

	server := NewServer(fakeClient, nil, config)
	if server.internalHandlers == nil {
		t.Error("internalHandlers should be non-nil when stores are provided")
	}

	internalEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/internal/v1/results/default/task1"},
		{http.MethodGet, "/internal/v1/sessions/default/session1/transcript"},
		{http.MethodPost, "/internal/v1/plans/default/task1"},
		{http.MethodGet, "/internal/v1/plans/default/task1"},
		{http.MethodPost, "/internal/v1/messages/default"},
		{http.MethodGet, "/internal/v1/messages/default/task1"},
	}

	for _, ep := range internalEndpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			resp, err := server.app.Test(req)
			if err != nil {
				t.Fatalf("Test request failed: %v", err)
			}
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
			}
		})
	}
}

func TestMCPAllowedOriginsMatchTheAPIDefault(t *testing.T) {
	t.Parallel()
	server := &mcpServer{allowedOrigins: mcpAllowedOrigins("")}
	if !server.originAllowed("") {
		t.Fatal("request without an Origin header was refused")
	}
	if server.originAllowed("https://other.example") {
		t.Fatal("cross-origin request allowed without configured origins")
	}
	configured := &mcpServer{allowedOrigins: mcpAllowedOrigins(" https://ide.example ")}
	if !configured.originAllowed("https://ide.example") || configured.originAllowed("https://other.example") {
		t.Fatal("configured origins were not applied exactly")
	}
}

func TestServerBoundsConnectionReadsIdleTimeAndCount(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	server := NewServer(fake.NewClientBuilder().WithScheme(scheme).Build(), nil, ServerConfig{Port: 8080})
	config := server.app.Config()
	if config.ReadTimeout <= 0 || config.ReadTimeout > 2*time.Minute {
		t.Fatalf("ReadTimeout = %s, want a bounded header and body read deadline", config.ReadTimeout)
	}
	if config.IdleTimeout <= 0 || config.IdleTimeout > 5*time.Minute {
		t.Fatalf("IdleTimeout = %s, want a bounded keep-alive idle period", config.IdleTimeout)
	}
	if config.Concurrency <= 0 || config.Concurrency > 16384 {
		t.Fatalf("Concurrency = %d, want a bounded connection count", config.Concurrency)
	}
}

func TestServerGivesArtifactUploadsALongerReadDeadline(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	server := NewServer(fake.NewClientBuilder().WithScheme(scheme).Build(), nil, ServerConfig{Port: 8080})
	header := func(method, target string) *fasthttp.RequestHeader {
		var h fasthttp.RequestHeader
		h.SetMethod(method)
		h.SetRequestURI(target)
		h.SetHost("orka.example")
		return &h
	}
	digest := "/internal/v2/acp/artifacts/sha256/" + strings.Repeat("a", 64)
	if got := server.requestConfig(header(fiber.MethodPut, digest)).ReadTimeout; got < 10*time.Minute {
		t.Fatalf("artifact upload ReadTimeout = %s, want a deadline sized for large uploads", got)
	}
	if got := server.requestConfig(header(fiber.MethodGet, digest)).ReadTimeout; got != 0 {
		t.Fatalf("artifact download ReadTimeout = %s, want the server default", got)
	}
	if got := server.requestConfig(header(fiber.MethodPut, "/api/v1/namespaces/default/tasks/x")).ReadTimeout; got != 0 {
		t.Fatalf("ordinary PUT ReadTimeout = %s, want the server default", got)
	}
}

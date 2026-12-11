/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	neturl "net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestMain(m *testing.M) {
	SetAllowPrivateToolEndpoints(true)
	os.Exit(m.Run())
}

func destinationTestServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func destinationTestTool(rawURL string) *corev1alpha1.Tool {
	return &corev1alpha1.Tool{
		Spec: corev1alpha1.ToolSpec{
			Description: "test",
			HTTP:        &corev1alpha1.HTTPExecution{URL: rawURL, Method: http.MethodPost},
		},
	}
}

func TestToolExecutorRefusesNonPublicLiteralDestination(t *testing.T) {
	server, hits := destinationTestServer(t)
	executor := NewToolExecutorForNamespace("tenant", nil, server.Client())
	executor.toolDestination = toolDestinationEnforced

	_, err := executor.Execute(context.Background(), destinationTestTool(server.URL), json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("Execute() error = nil, want a refused destination")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server received %d requests, want 0", got)
	}
}

func TestToolExecutorRefusesHostnameResolvingToNonPublicAddress(t *testing.T) {
	server, hits := destinationTestServer(t)
	parsed, err := neturl.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	executor := NewToolExecutorForNamespace("tenant", nil, server.Client())
	executor.toolDestination = toolDestinationEnforced

	target := "http://localhost:" + parsed.Port() + "/run"
	_, err = executor.Execute(context.Background(), destinationTestTool(target), json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("Execute() error = nil, want a refused destination")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server received %d requests, want 0", got)
	}
}

func TestToolExecutorFixtureAllowanceReachesPrivateDestination(t *testing.T) {
	server, hits := destinationTestServer(t)
	SetAllowPrivateToolEndpoints(true)
	executor := NewToolExecutorForNamespace("tenant", nil, server.Client())

	if _, err := executor.Execute(context.Background(), destinationTestTool(server.URL), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("server received %d requests, want 1", got)
	}
}

func TestToolExecutorRefusesPrivateDestinationByDefault(t *testing.T) {
	server, hits := destinationTestServer(t)
	SetAllowPrivateToolEndpoints(false)
	t.Cleanup(func() { SetAllowPrivateToolEndpoints(true) })
	executor := NewToolExecutorForNamespace("tenant", nil, server.Client())

	if _, err := executor.Execute(context.Background(), destinationTestTool(server.URL), json.RawMessage(`{}`)); err == nil {
		t.Fatal("Execute() error = nil, want a refused destination")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server received %d requests, want 0", got)
	}
}

func TestCheckToolReadyRequiresCurrentValidatedGeneration(t *testing.T) {
	tool := func(generation int64, conditions ...metav1.Condition) *corev1alpha1.Tool {
		return &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Name: "t", Generation: generation},
			Status:     corev1alpha1.ToolStatus{Conditions: conditions},
		}
	}
	available := func(generation int64, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: corev1alpha1.ToolConditionAvailable, Status: status, Reason: reason, ObservedGeneration: generation}
	}
	cases := map[string]struct {
		tool  *corev1alpha1.Tool
		ready bool
	}{
		"nil":                 {tool: nil},
		"unobserved":          {tool: tool(2)},
		"stale generation":    {tool: tool(2, available(1, metav1.ConditionTrue, "EndpointReachable"))},
		"invalid":             {tool: tool(2, available(2, metav1.ConditionFalse, corev1alpha1.ToolReasonInvalidConfiguration))},
		"reachable":           {tool: tool(2, available(2, metav1.ConditionTrue, "EndpointReachable")), ready: true},
		"unreachable":         {tool: tool(2, available(2, metav1.ConditionFalse, "EndpointUnreachable")), ready: true},
		"remote verification": {tool: tool(2, available(2, metav1.ConditionUnknown, "TaskVerificationRequired")), ready: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := CheckToolReady(tc.tool)
			if tc.ready && err != nil {
				t.Fatalf("CheckToolReady() error = %v, want nil", err)
			}
			if !tc.ready && !errors.Is(err, ErrToolNotReady) {
				t.Fatalf("CheckToolReady() error = %v, want ErrToolNotReady", err)
			}
		})
	}
}

type sequenceDestinationResolver struct {
	answers [][]net.IPAddr
	calls   atomic.Int32
}

func (r *sequenceDestinationResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	index := int(r.calls.Add(1)) - 1
	if index >= len(r.answers) {
		index = len(r.answers) - 1
	}
	return r.answers[index], nil
}

func TestToolExecutorRevalidatesRedirectDestination(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	parsed, err := neturl.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	permitted := netip.MustParseAddr(parsed.Hostname())

	executor := NewToolExecutorForNamespace("tenant", nil, server.Client())
	executor.toolDestination = toolDestinationEnforced
	executor.destinationPolicy = func(address netip.Addr) bool { return address == permitted }
	executor.destinationResolver = &sequenceDestinationResolver{answers: [][]net.IPAddr{
		{{IP: net.IP(permitted.AsSlice())}},
		{{IP: net.ParseIP("10.0.0.1")}},
	}}

	target := "http://tool.example.test:" + parsed.Port() + "/start"
	_, err = executor.Execute(context.Background(), destinationTestTool(target), json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("Execute() error = nil, want the redirected hop refused")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("server received %d requests, want only the first hop", got)
	}
}

func TestToolExecutorKeepsGatewayTaskPassRouteUnderDestinationEnforcement(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	tool := &corev1alpha1.Tool{ObjectMeta: metav1.ObjectMeta{Name: "lookup"}, Spec: corev1alpha1.ToolSpec{
		HTTP: &corev1alpha1.HTTPExecution{GatewayTaskPass: true, URL: server.URL + "/v1/task-tools/lookup"},
	}}
	executor := NewToolExecutorForNamespace("default", nil, server.Client())
	executor.toolDestination = toolDestinationEnforced
	executor.SetGatewayTaskPass(func(context.Context, *corev1alpha1.Tool) (string, error) { return "pass", nil }, server.Client())

	if _, err := executor.Execute(context.Background(), tool, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("gateway received %d requests, want 1", calls.Load())
	}
}

func TestToolExecutorFixtureAllowanceStillRefusesInfrastructureAddresses(t *testing.T) {
	SetAllowPrivateToolEndpoints(true)
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	executor := NewToolExecutorForNamespace("tenant", nil, nil)
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data", "http://10.96.0.1/api", "http://kubernetes.default.svc/api",
	} {
		_, err := executor.Execute(context.Background(), destinationTestTool(target), json.RawMessage(`{}`))
		if err == nil || !strings.Contains(err.Error(), "infrastructure") {
			t.Fatalf("%s: Execute() error = %v, want an infrastructure refusal", target, err)
		}
	}
}

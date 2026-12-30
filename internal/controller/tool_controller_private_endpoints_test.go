/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	workerexecutor "github.com/orka-agents/orka/internal/worker"
)

func TestValidateToolHTTPURLPrivateConnectorEndpoints(t *testing.T) {
	r := &ToolReconciler{}
	if err := r.validateToolHTTPURL(t.Context(), "https://10.96.0.10:8443/api/items", false); err == nil || !strings.Contains(err.Error(), "private/loopback") {
		t.Fatalf("without the allowance a private endpoint must be refused: %v", err)
	}
	if err := r.validateToolHTTPURL(t.Context(), "https://10.96.0.10:8443/api/items", true); err != nil {
		t.Fatalf("with the allowance a private endpoint is accepted: %v", err)
	}
	if err := r.validateToolHTTPURL(t.Context(), "https://127.0.0.1:8443/api/items", true); err != nil {
		t.Fatalf("loopback under the allowance: %v", err)
	}
	for _, url := range []string{
		"https://169.254.169.254/latest", "https://kubernetes.default.svc/api", "https://metadata.google.internal/",
		"https://KUBERNETES.DEFAULT.SVC/api", "https://kubernetes.default.svc./api", "https://Metadata.Google.Internal./",
		"https://kubernetes.default.svc.cluster.local/api", "https://[fd00:ec2::254]/latest", "https://metadata/computeMetadata/v1/",
	} {
		if err := r.validateToolHTTPURL(t.Context(), url, true); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("%s under the allowance: %v", url, err)
		}
	}
	if err := r.validateToolHTTPURL(t.Context(), "https://user:pw@10.96.0.10/api", true); err == nil || !strings.Contains(err.Error(), "embedded credentials") {
		t.Fatalf("embedded credentials under the allowance: %v", err)
	}
}

func TestValidateToolRequiresHTTPSUnderThePrivateAllowance(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	policy := &corev1alpha1.OutboundAccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "as-me", Namespace: "tenant", Generation: 1},
		Spec:       corev1alpha1.OutboundAccessPolicySpec{Connection: &corev1alpha1.ConnectionOutboundAccess{ProviderRef: corev1alpha1.LocalObjectReference{Name: "fixture"}}},
		Status: corev1alpha1.OutboundAccessPolicyStatus{ObservedGeneration: 1, Conditions: []metav1.Condition{
			{Type: corev1alpha1.OutboundAccessPolicyConditionAccepted, Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
			{Type: corev1alpha1.OutboundAccessPolicyConditionResolvedRefs, Status: metav1.ConditionTrue, Reason: "Resolved", ObservedGeneration: 1},
		}},
	}
	r := &ToolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(), AllowPrivateConnectorEndpoints: true}
	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "items", Namespace: "tenant"},
		Spec: corev1alpha1.ToolSpec{Description: "items", HTTP: &corev1alpha1.HTTPExecution{
			URL: "http://10.96.0.10/api/items", OutboundAccessPolicyRef: &corev1alpha1.LocalObjectReference{Name: "as-me"},
		}},
	}
	if err := r.validateTool(context.Background(), tool); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("plain http under the allowance: %v", err)
	}
	tool.Spec.HTTP.URL = "https://10.96.0.10/api/items"
	if err := r.validateTool(context.Background(), tool); err != nil {
		t.Fatalf("https private endpoint under the allowance: %v", err)
	}
}

func TestPrivateEndpointHealthClientRefusesInfrastructureAndRedirects(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	client := privateEndpointHealthClient(0)
	for _, target := range []string{"https://169.254.169.254/latest", "https://10.96.0.1/api", "https://kubernetes.default.svc/api"} {
		resp, err := client.Head(target)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: the probe must not reach an infrastructure address", target)
		}
		if !strings.Contains(err.Error(), "infrastructure") {
			t.Fatalf("%s: err = %v", target, err)
		}
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v", err)
	}
	if transport, ok := client.Transport.(*http.Transport); !ok || transport.Proxy != nil {
		t.Fatal("the probe transport must not use a proxy")
	}
}

func TestValidateToolPrivateAllowanceCoversAgentIdentityButNotDirect(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	accepted := corev1alpha1.OutboundAccessPolicyStatus{ObservedGeneration: 1, Conditions: []metav1.Condition{
		{Type: corev1alpha1.OutboundAccessPolicyConditionAccepted, Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1},
		{Type: corev1alpha1.OutboundAccessPolicyConditionResolvedRefs, Status: metav1.ConditionTrue, Reason: "Resolved", ObservedGeneration: 1},
	}}
	identity := &corev1alpha1.OutboundAccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "as-agent", Namespace: "tenant", Generation: 1},
		Status:     accepted,
		Spec: corev1alpha1.OutboundAccessPolicySpec{AgentIdentity: &corev1alpha1.AgentIdentityOutboundAccess{
			Mode: corev1alpha1.OutboundAgentIdentityModeSelf, Entra: &corev1alpha1.EntraOutboundTarget{Resource: "api://fixture"},
		}},
	}
	direct := &corev1alpha1.OutboundAccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "direct", Namespace: "tenant", Generation: 1},
		Spec:       corev1alpha1.OutboundAccessPolicySpec{Direct: &corev1alpha1.DirectOutboundAccess{}},
		Status:     accepted,
	}
	r := &ToolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(identity, direct).Build(), AllowPrivateConnectorEndpoints: true}
	tool := func(policy string) *corev1alpha1.Tool {
		return &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: "tenant"},
			Spec: corev1alpha1.ToolSpec{Description: "probe", HTTP: &corev1alpha1.HTTPExecution{
				URL: "https://10.96.0.10/probe", OutboundAccessPolicyRef: &corev1alpha1.LocalObjectReference{Name: policy},
			}},
		}
	}
	if err := r.validateTool(context.Background(), tool("as-agent")); err != nil {
		t.Fatalf("an agentIdentity Tool may use a private endpoint under the allowance: %v", err)
	}
	if err := r.validateTool(context.Background(), tool("direct")); err == nil || !strings.Contains(err.Error(), "private/loopback") {
		t.Fatalf("a direct-mode Tool must still be refused a private endpoint: %v", err)
	}
	r.AllowPrivateConnectorEndpoints = false
	if err := r.validateTool(context.Background(), tool("as-agent")); err == nil || !strings.Contains(err.Error(), "private/loopback") {
		t.Fatalf("without the allowance an agentIdentity Tool is refused a private endpoint: %v", err)
	}
}

func TestValidateToolPrivateAllowanceCoversPlainHTTPTools(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &ToolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "echo", Namespace: "tenant"},
		Spec: corev1alpha1.ToolSpec{Description: "echo", HTTP: &corev1alpha1.HTTPExecution{
			URL: "http://10.96.0.10:8080/echo",
		}},
	}
	if err := r.validateTool(context.Background(), tool); err == nil || !strings.Contains(err.Error(), "private/loopback") {
		t.Fatalf("without the allowance a plain HTTP Tool is refused a private endpoint: %v", err)
	}
	r.AllowPrivateConnectorEndpoints = true
	if err := r.validateTool(context.Background(), tool); err != nil {
		t.Fatalf("a plain HTTP Tool may use a private endpoint under the allowance: %v", err)
	}
	tool.Spec.HTTP.URL = "http://169.254.169.254/latest"
	if err := r.validateTool(context.Background(), tool); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("infrastructure addresses stay refused under the allowance: %v", err)
	}
}

func TestToolHealthCheckClientRefusesNonPublicDestinations(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(server.Close)

	resp, err := (&ToolReconciler{}).getHTTPClient().Head(server.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the health check reached a loopback endpoint")
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d requests, want 0", hits.Load())
	}
	resp, err = (&ToolReconciler{AllowPrivateConnectorEndpoints: true}).getHTTPClient().Head(server.URL)
	if err != nil {
		t.Fatalf("health check under the allowance: %v", err)
	}
	_ = resp.Body.Close()
	resp, err = (&ToolReconciler{AllowPrivateConnectorEndpoints: true}).getHTTPClient().Head("http://169.254.169.254/latest")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the health check reached a metadata address under the allowance")
	}
	if !strings.Contains(err.Error(), "infrastructure") {
		t.Fatalf("health check error = %v, want an infrastructure refusal", err)
	}
}

func TestToolReconcileMarksRejectedDestinationInvalid(t *testing.T) {
	scheme := newToolScheme()
	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "echo", Namespace: "tenant", Generation: 4},
		Spec: corev1alpha1.ToolSpec{Description: "echo", HTTP: &corev1alpha1.HTTPExecution{
			URL: "http://127.0.0.1:8080/echo",
		}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tool).WithStatusSubresource(&corev1alpha1.Tool{}).Build()
	r := &ToolReconciler{Client: cl, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "echo", Namespace: "tenant"}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got := &corev1alpha1.Tool{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "echo", Namespace: "tenant"}, got); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(got.Status.Conditions, corev1alpha1.ToolConditionAvailable)
	if condition == nil || condition.Reason != corev1alpha1.ToolReasonInvalidConfiguration || condition.ObservedGeneration != got.Generation {
		t.Fatalf("Available condition = %+v, want %s at the current generation", condition, corev1alpha1.ToolReasonInvalidConfiguration)
	}
	if !errors.Is(workerexecutor.CheckToolReady(got), workerexecutor.ErrToolNotReady) {
		t.Fatal("a Tool with a rejected destination must not be ready")
	}
}

func TestSubstrateMCPToolValidationFailureWithoutActorIsInvalid(t *testing.T) {
	scheme := newToolScheme()
	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "actor-tool", Namespace: "tenant", Generation: 2},
		Spec: corev1alpha1.ToolSpec{Description: "actor", MCP: &corev1alpha1.MCPToolServer{
			SubstrateActor: &corev1alpha1.SubstrateMCPActor{TemplateRef: corev1alpha1.WorkspaceTemplateReference{Name: "mcp"}},
		}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tool).WithStatusSubresource(&corev1alpha1.Tool{}).Build()
	r := &ToolReconciler{Client: cl, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "actor-tool", Namespace: "tenant"}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got := &corev1alpha1.Tool{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "actor-tool", Namespace: "tenant"}, got); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(got.Status.Conditions, corev1alpha1.ToolConditionAvailable)
	if condition == nil || condition.Reason != corev1alpha1.ToolReasonInvalidConfiguration || condition.ObservedGeneration != got.Generation {
		t.Fatalf("Available condition = %+v, want %s at the current generation", condition, corev1alpha1.ToolReasonInvalidConfiguration)
	}
	if !errors.Is(workerexecutor.CheckToolReady(got), workerexecutor.ErrToolNotReady) {
		t.Fatal("an invalid Substrate MCP Tool must not be ready")
	}
}

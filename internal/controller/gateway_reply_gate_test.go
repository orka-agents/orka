package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/gateway/protocol"
)

func TestGatewayReplyGateReadiness(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		replyGate     string
		capability    string
		wantAccepted  bool
		wantConnected bool
		wantReady     bool
		wantAudience  bool
		wantMessage   string
	}{
		{
			name: "legacy without capability", wantAccepted: true, wantConnected: true, wantReady: true,
			wantMessage: "Gateway is ready",
		},
		{
			name: "legacy with false capability", capability: `,"verifiedAudience":false`,
			wantAccepted: true, wantConnected: true, wantReady: true, wantMessage: "Gateway is ready",
		},
		{
			name: "legacy with verified adapter", capability: `,"verifiedAudience":true`,
			wantAccepted: true, wantConnected: true, wantAudience: true, wantMessage: "requires replyGate Checked",
		},
		{
			name: "checked with verified adapter", replyGate: "Checked", capability: `,"verifiedAudience":true`,
			wantAccepted: true, wantConnected: true, wantReady: true, wantAudience: true, wantMessage: "Gateway is ready",
		},
		{
			name: "room without capability", replyGate: gatewayv1alpha1.GatewayReplyGateTeammateRoom,
			wantAccepted: true, wantConnected: true, wantMessage: "replyGate TeammateRoom requires an adapter that advertises verifiedAudience",
		},
		{
			name: "checked without capability", replyGate: "Checked",
			wantAccepted: true, wantConnected: true, wantMessage: "advertises verifiedAudience",
		},
		{
			name: "checked with false capability", replyGate: "Checked", capability: `,"verifiedAudience":false`,
			wantAccepted: true, wantConnected: true, wantMessage: "advertises verifiedAudience",
		},
		{
			name: "checked with malformed capability", replyGate: "Checked", capability: `,"verifiedAudience":"true"`,
			wantAccepted: true, wantMessage: "invalid capabilities response",
		},
		{
			name: "unknown gate", replyGate: "checked", capability: `,"verifiedAudience":true`,
			wantMessage: "unsupported replyGate",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reconciler, requests := newGatewayReplyGateFixture(t, test.replyGate, func() string { return test.capability })
			updated := reconcileGatewayReplyGate(t, reconciler)
			status := updated.Status
			if status.Accepted != test.wantAccepted || status.Connected != test.wantConnected || status.Ready != test.wantReady {
				t.Fatalf("Gateway status = %+v, want accepted=%t connected=%t ready=%t",
					status, test.wantAccepted, test.wantConnected, test.wantReady)
			}
			if meta.IsStatusConditionTrue(status.Conditions, "Ready") != test.wantReady {
				t.Fatalf("Ready condition = %+v, want ready=%t", status.Conditions, test.wantReady)
			}
			if !strings.Contains(status.Message, test.wantMessage) {
				t.Fatalf("Gateway message = %q, want substring %q", status.Message, test.wantMessage)
			}
			if (status.ObservedCapabilities != nil) != test.wantConnected {
				t.Fatalf("observed capabilities = %+v, want present=%t", status.ObservedCapabilities, test.wantConnected)
			}
			if test.wantConnected && status.ObservedCapabilities.Capabilities.VerifiedAudience != test.wantAudience {
				t.Fatalf("observed capabilities = %+v, want verifiedAudience=%t", status.ObservedCapabilities, test.wantAudience)
			}
			if !test.wantAccepted && requests.Load() != 0 {
				t.Fatalf("rejected Gateway probed the adapter %d times", requests.Load())
			}
		})
	}
}

func TestGatewayReplyGateReadinessFollowsCurrentPair(t *testing.T) {
	t.Parallel()
	var verified atomic.Bool
	verified.Store(true)
	reconciler, _ := newGatewayReplyGateFixture(t, gatewayv1alpha1.GatewayReplyGateChecked, func() string {
		if verified.Load() {
			return `,"verifiedAudience":true`
		}
		return ""
	})
	if updated := reconcileGatewayReplyGate(t, reconciler); !updated.Status.Ready {
		t.Fatalf("Gateway status = %+v, want compatible pair ready", updated.Status)
	}
	verified.Store(false)
	if updated := reconcileGatewayReplyGate(t, reconciler); updated.Status.Ready {
		t.Fatalf("Gateway status = %+v, want withdrawn capability to clear readiness", updated.Status)
	}
	verified.Store(true)
	updated := reconcileGatewayReplyGate(t, reconciler)
	if !updated.Status.Ready {
		t.Fatalf("Gateway status = %+v, want restored capability to recover readiness", updated.Status)
	}
	updated.Spec.ReplyGate = ""
	updated.Generation++
	if err := reconciler.Update(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	if updated := reconcileGatewayReplyGate(t, reconciler); updated.Status.Ready {
		t.Fatalf("Gateway status = %+v, want removed gate to clear readiness", updated.Status)
	}
}

func TestGatewayReplyGateClassRequirement(t *testing.T) {
	t.Parallel()
	required := gatewayv1alpha1.GatewayCapabilities{VerifiedAudience: true}
	err := validateRequiredGatewayCapabilities(required, gatewayv1alpha1.GatewayCapabilities{})
	if err == nil || !strings.Contains(err.Error(), "verifiedAudience") {
		t.Fatalf("validateRequiredGatewayCapabilities() = %v, want missing verifiedAudience", err)
	}
	if err := validateRequiredGatewayCapabilities(required, required); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayReplyGateFieldsOmitLegacyDefaults(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]any{
		"spec":     gatewayv1alpha1.GatewaySpec{},
		"observed": gatewayv1alpha1.GatewayCapabilities{},
		"protocol": protocol.Capabilities{},
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "replyGate") || strings.Contains(string(encoded), "verifiedAudience") {
			t.Fatalf("%s encoded legacy defaults: %s", name, encoded)
		}
	}
}

func TestGatewayBindingReplyGateRejectsStaleReadyGateway(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		replyGate string
		verified  bool
		wantReady bool
	}{
		{name: "legacy pair", wantReady: true},
		{name: "checked pair", replyGate: gatewayv1alpha1.GatewayReplyGateChecked, verified: true, wantReady: true},
		{name: "checked without verified audience", replyGate: gatewayv1alpha1.GatewayReplyGateChecked},
		{name: "verified audience without gate", verified: true},
		{name: "unknown gate", replyGate: "Other", verified: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			scheme := newGatewayBindingTestScheme(t)
			gateway := checkedReadinessGateway(false)
			gateway.Spec.ReplyGate = test.replyGate
			gateway.Status.ObservedCapabilities.Capabilities.VerifiedAudience = test.verified
			binding := checkedReadinessBinding("binding", "assistant")
			agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "assistant", Namespace: "default"}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&gatewayv1alpha1.GatewayBinding{}).
				WithObjects(gateway, agent, binding).Build()
			reconciler := &GatewayBindingReconciler{Client: fakeClient, Scheme: scheme}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(binding)}
			if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			updated := &gatewayv1alpha1.GatewayBinding{}
			if err := fakeClient.Get(t.Context(), request.NamespacedName, updated); err != nil {
				t.Fatal(err)
			}
			if updated.Status.Ready != test.wantReady || updated.Status.Programmed != test.wantReady {
				t.Fatalf("GatewayBinding status = %+v, want ready=%t", updated.Status, test.wantReady)
			}
			if !test.wantReady {
				return
			}
			if updated.Status.ResolvedCapabilities == nil || updated.Status.ResolvedCapabilities.VerifiedAudience != test.verified {
				t.Fatalf("resolved capabilities = %+v, want verifiedAudience=%t", updated.Status.ResolvedCapabilities, test.verified)
			}
		})
	}
}

func newGatewayReplyGateFixture(t *testing.T, replyGate string, capability func() string) (*GatewayReconciler, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer outbound-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/health":
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		case "/v1/capabilities":
			_, _ = io.WriteString(w, `{"protocolVersion":"orka.gateway.v1","adapterName":"synthetic-adapter","adapterVersion":"v1",`+
				`"capabilities":{"inboundText":true,"outboundText":true,"idempotentDelivery":true`+capability()+`}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	class := &gatewayv1alpha1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-chat", Generation: 1},
		Spec: gatewayv1alpha1.GatewayClassSpec{
			ContractVersion: gatewayv1alpha1.ContractVersionV1,
			Category:        gatewayv1alpha1.GatewayCategoryChat,
		},
		Status: gatewayv1alpha1.GatewayClassStatus{Accepted: true, ObservedGeneration: 1},
	}
	object := &gatewayv1alpha1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "default", Generation: 1},
		Spec: gatewayv1alpha1.GatewaySpec{
			GatewayClassName: "generic-chat",
			Adapter:          gatewayv1alpha1.GatewayAdapterLocation{Endpoint: server.URL},
			InboundAuthRef:   gatewayv1alpha1.GatewayBearerAuthReference{Name: "inbound", Key: "token"},
			OutboundAuthRef:  gatewayv1alpha1.GatewayBearerAuthReference{Name: "outbound", Key: "token"},
			ReplyGate:        replyGate,
		},
		Status: gatewayv1alpha1.GatewayStatus{Ready: true, ObservedGeneration: 1},
	}
	inbound := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "inbound", Namespace: "default",
			Labels: map[string]string{
				gatewayruntime.GatewayInboundAuthLabel: gatewayruntime.GatewayAuthEnabledValue,
				gatewayruntime.GatewayAuthNameLabel:    "chat",
			},
			Annotations: map[string]string{gatewayruntime.GatewayAuthNameAnnotation: "chat"},
		},
		Data: map[string][]byte{"token": []byte("inbound-token")},
	}
	outbound := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "outbound", Namespace: "default",
			Labels: map[string]string{
				gatewayruntime.GatewayOutboundAuthLabel: gatewayruntime.GatewayAuthEnabledValue,
				gatewayruntime.GatewayAuthNameLabel:     "chat",
			},
			Annotations: map[string]string{
				gatewayruntime.GatewayAuthNameAnnotation:     "chat",
				gatewayruntime.GatewayAuthEndpointAnnotation: server.URL,
			},
		},
		Data: map[string][]byte{"token": []byte("outbound-token")},
	}
	scheme := newGatewayBindingTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&gatewayv1alpha1.Gateway{}).
		WithObjects(class, object, inbound, outbound).Build()
	return &GatewayReconciler{
		Client: fakeClient, Scheme: scheme, HTTPClient: server.Client(), AllowInsecureLoopback: true,
	}, requests
}

func reconcileGatewayReplyGate(t *testing.T, reconciler *GatewayReconciler) *gatewayv1alpha1.Gateway {
	t.Helper()
	key := types.NamespacedName{Namespace: "default", Name: "chat"}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	updated := &gatewayv1alpha1.Gateway{}
	if err := reconciler.Get(context.Background(), key, updated); err != nil {
		t.Fatal(err)
	}
	return updated
}

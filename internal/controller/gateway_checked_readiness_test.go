package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	checkedReadinessRouteMessage = "checked gateway requires an explicit account and context"
	checkedReadinessAgentMessage = "bound agent is not available for gateway chat"
)

func TestGatewayBindingCheckedReadiness(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		change          func(*gatewayv1alpha1.GatewayBindingSpec)
		annotations     map[string]string
		runtime         *corev1alpha1.AgentCLIRuntime
		wantNotAccepted bool
		wantMessage     string
		wantLegacyReady bool
	}{
		{name: "native agent in thread session", wantLegacyReady: true},
		{
			name:            "runtime agent",
			runtime:         &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude},
			wantLegacyReady: true,
		},
		{
			name:            "unrelated annotation",
			annotations:     map[string]string{"example.org/team": "operations"},
			wantLegacyReady: true,
		},
		{
			name: "thread sender session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionThreadSender
			},
			wantLegacyReady: true,
		},
		{
			name: "ephemeral session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionEphemeral
			},
			wantLegacyReady: true,
		},
		{
			name:            "omitted policy mode with listed senders",
			change:          func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.Mode = "" },
			wantLegacyReady: true,
		},
		{
			name: "one exact sender",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Match.SenderID = "member-1"
				spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{}
			},
			wantLegacyReady: true,
		},
		{
			name:            "default session",
			change:          func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Session.Mode = "" },
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "context session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
			},
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "sender session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionSender
			},
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "context sender session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionContextSender
			},
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "explicit session",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session = gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionExplicit, Name: "shared"}
			},
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "all senders",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{Mode: gatewayv1alpha1.GatewaySenderPolicyAll}
			},
			wantMessage:     checkedReadinessRouteMessage,
			wantLegacyReady: true,
		},
		{
			name: "implicit policy without senders",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{}
			},
			wantNotAccepted: true,
			wantMessage:     "allowlist sender policy requires",
		},
		{
			name:            "missing account",
			change:          func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.AccountID = "" },
			wantNotAccepted: true,
			wantMessage:     "match.accountId",
		},
		{
			name:            "missing room",
			change:          func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.ContextID = "" },
			wantNotAccepted: true,
			wantMessage:     "match.contextId",
		},
		{
			name:            "dedicated agent",
			annotations:     map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue},
			wantMessage:     checkedReadinessAgentMessage,
			wantLegacyReady: true,
		},
		{
			name:            "malformed dedicated mark",
			annotations:     map[string]string{corev1alpha1.TeammateOnlyAnnotation: "false"},
			wantMessage:     checkedReadinessAgentMessage,
			wantLegacyReady: true,
		},
		{
			name:            "empty dedicated mark",
			annotations:     map[string]string{corev1alpha1.TeammateOnlyAnnotation: ""},
			wantMessage:     checkedReadinessAgentMessage,
			wantLegacyReady: true,
		},
	} {
		for _, checked := range []bool{true, false} {
			name := test.name + "/legacy"
			wantReady := test.wantLegacyReady
			if checked {
				name = test.name + "/checked"
				wantReady = test.wantMessage == ""
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				binding := checkedReadinessBinding("ops-room", "assistant")
				if test.change != nil {
					test.change(&binding.Spec)
				}
				agent := checkedReadinessAgent("assistant", test.annotations)
				agent.Spec.Runtime = test.runtime
				reconciler := newCheckedReadinessReconciler(t, checkedReadinessGateway(checked), agent, binding)
				updated := reconcileCheckedReadiness(t, reconciler, binding.Name)
				requireCheckedReadiness(t, updated, wantReady)
				if updated.Status.Accepted == test.wantNotAccepted || updated.Status.ResolvedRefs == test.wantNotAccepted {
					t.Fatalf("GatewayBinding status = %+v, want accepted and resolved=%t", updated.Status, !test.wantNotAccepted)
				}
				if !wantReady && !strings.Contains(updated.Status.Message, test.wantMessage) {
					t.Fatalf("GatewayBinding message = %q, want substring %q", updated.Status.Message, test.wantMessage)
				}
			})
		}
	}
}

func TestGatewayBindingCheckedReadinessAmbiguousPeers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		change          func(*gatewayv1alpha1.GatewayBindingSpec)
		annotations     map[string]string
		terminating     bool
		wantPeerMessage string
	}{
		{name: "valid peer"},
		{name: "terminating agent peer", terminating: true, wantPeerMessage: checkedReadinessAgentMessage},
		{
			name: "context session peer",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
			},
			wantPeerMessage: checkedReadinessRouteMessage,
		},
		{
			name: "all senders peer",
			change: func(spec *gatewayv1alpha1.GatewayBindingSpec) {
				spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{Mode: gatewayv1alpha1.GatewaySenderPolicyAll}
			},
			wantPeerMessage: checkedReadinessRouteMessage,
		},
		{
			name:            "dedicated agent peer",
			annotations:     map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue},
			wantPeerMessage: checkedReadinessAgentMessage,
		},
		{
			name:            "malformed mark peer",
			annotations:     map[string]string{corev1alpha1.TeammateOnlyAnnotation: "yes"},
			wantPeerMessage: checkedReadinessAgentMessage,
		},
	} {
		for _, checked := range []bool{true, false} {
			for _, order := range [][]string{{"current", "peer"}, {"peer", "current"}} {
				name := test.name + "/legacy/" + order[0] + " first"
				if checked {
					name = test.name + "/checked/" + order[0] + " first"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					current := checkedReadinessBinding("current", "current-agent")
					peer := checkedReadinessBinding("peer", "peer-agent")
					if test.change != nil {
						test.change(&peer.Spec)
					}
					peerAgent := checkedReadinessAgent("peer-agent", test.annotations)
					if test.terminating {
						now := metav1.Now()
						peerAgent.DeletionTimestamp = &now
						peerAgent.Finalizers = []string{"orka.ai/testing"}
					}
					reconciler := newCheckedReadinessReconciler(t, checkedReadinessGateway(checked),
						checkedReadinessAgent("current-agent", nil), peerAgent, current, peer)
					updated := make(map[string]*gatewayv1alpha1.GatewayBinding, len(order))
					for _, bindingName := range order {
						updated[bindingName] = reconcileCheckedReadiness(t, reconciler, bindingName)
					}
					peerRejected := checked && test.wantPeerMessage != ""
					requireCheckedReadiness(t, updated["current"], peerRejected)
					requireCheckedReadiness(t, updated["peer"], false)
					wantPeerMessage := `overlaps GatewayBinding "current"`
					if peerRejected {
						wantPeerMessage = test.wantPeerMessage
					} else if !strings.Contains(updated["current"].Status.Message, `overlaps GatewayBinding "peer"`) {
						t.Fatalf("current message = %q, want ambiguous peer", updated["current"].Status.Message)
					}
					if !strings.Contains(updated["peer"].Status.Message, wantPeerMessage) {
						t.Fatalf("peer message = %q, want substring %q", updated["peer"].Status.Message, wantPeerMessage)
					}
				})
			}
		}
	}
}

func TestGatewayBindingCheckedReadinessFollowsAgentReplacement(t *testing.T) {
	t.Parallel()
	room := checkedReadinessBinding("room", "room-agent")
	backup := checkedReadinessBinding("backup", "backup-agent")
	roomAgent := checkedReadinessAgent("room-agent", nil)
	reconciler := newCheckedReadinessReconciler(t, checkedReadinessGateway(true),
		roomAgent, checkedReadinessAgent("backup-agent", nil), room, backup)
	requireCheckedReadiness(t, reconcileCheckedReadiness(t, reconciler, room.Name), false)
	requireCheckedReadiness(t, reconcileCheckedReadiness(t, reconciler, backup.Name), false)

	if err := reconciler.Delete(t.Context(), roomAgent); err != nil {
		t.Fatal(err)
	}
	replacement := checkedReadinessAgent("room-agent", map[string]string{
		corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue,
	})
	if err := reconciler.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	updated := make(map[string]*gatewayv1alpha1.GatewayBinding)
	for _, request := range reconciler.bindingsForAgent(t.Context(), replacement) {
		updated[request.Name] = reconcileCheckedReadiness(t, reconciler, request.Name)
	}
	if len(updated) != 2 || updated[room.Name] == nil || updated[backup.Name] == nil {
		t.Fatalf("Agent replacement reconciled %v, want the binding and its overlapping peer", updated)
	}
	requireCheckedReadiness(t, updated[room.Name], false)
	requireCheckedReadiness(t, updated[backup.Name], true)
	if !strings.Contains(updated[room.Name].Status.Message, checkedReadinessAgentMessage) {
		t.Fatalf("room message = %q, want dedicated agent rejection", updated[room.Name].Status.Message)
	}
}

func checkedReadinessGateway(checked bool) *gatewayv1alpha1.Gateway {
	object := gatewayBindingTestGateway()
	capabilities := &object.Status.ObservedCapabilities.Capabilities
	capabilities.Threads = true
	capabilities.SenderIdentity = true
	capabilities.ExplicitSessions = true
	if checked {
		object.Spec.ReplyGate = gatewayv1alpha1.GatewayReplyGateChecked
		capabilities.VerifiedAudience = true
	}
	return object
}

func checkedReadinessBinding(name, agentName string) *gatewayv1alpha1.GatewayBinding {
	binding := gatewayBindingTestObject(name, agentName)
	binding.Spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{
		Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"member-1", "member-2"},
	}
	binding.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionThread
	return binding
}

func checkedReadinessAgent(name string, annotations map[string]string) *corev1alpha1.Agent {
	return &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: annotations}}
}

func newCheckedReadinessReconciler(t *testing.T, objects ...client.Object) *GatewayBindingReconciler {
	t.Helper()
	scheme := newGatewayBindingTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&gatewayv1alpha1.GatewayBinding{}).
		WithObjects(objects...).Build()
	return &GatewayBindingReconciler{Client: fakeClient, Scheme: scheme}
}

func reconcileCheckedReadiness(t *testing.T, reconciler *GatewayBindingReconciler, name string) *gatewayv1alpha1.GatewayBinding {
	t.Helper()
	key := client.ObjectKey{Namespace: "default", Name: name}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile(%q) error = %v", name, err)
	}
	updated := &gatewayv1alpha1.GatewayBinding{}
	if err := reconciler.Get(t.Context(), key, updated); err != nil {
		t.Fatal(err)
	}
	return updated
}

func requireCheckedReadiness(t *testing.T, binding *gatewayv1alpha1.GatewayBinding, want bool) {
	t.Helper()
	status := binding.Status
	if status.Ready != want || status.Programmed != want || status.ObservedGeneration != binding.Generation ||
		meta.IsStatusConditionTrue(status.Conditions, "Ready") != want ||
		meta.IsStatusConditionTrue(status.Conditions, "Programmed") != want {
		t.Fatalf("GatewayBinding %q status = %+v, want ready=%t", binding.Name, status, want)
	}
}

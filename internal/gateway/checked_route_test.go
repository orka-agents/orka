package gateway

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

const checkedRouteReplacement = "checked-replacement"

type checkedRouteReader struct {
	client.Reader
	observe func(client.Object) error
}

func (r checkedRouteReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, object, options...); err != nil {
		return err
	}
	return r.observe(object)
}

func newCheckedRouteFixture(t *testing.T) (*Service, *gatewayv1alpha1.Gateway, *store.GatewayEvent) {
	t.Helper()
	service, _, _ := newGatewayServiceFixture(t)
	updateMessageGateway(t, service, func(g *gatewayv1alpha1.Gateway) {
		g.Spec.ReplyGate = "Checked"
		g.Status.ObservedCapabilities = &gatewayv1alpha1.GatewayObservedCapabilities{
			ContractVersion: protocol.Version,
			Capabilities:    gatewayv1alpha1.GatewayCapabilities{VerifiedAudience: true},
		}
	})
	updateCheckedRouteBinding(t, service, func(binding *gatewayv1alpha1.GatewayBinding) {
		binding.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionThreadSender
	})
	event := &store.GatewayEvent{
		ID: "event", Namespace: "default", NamespaceUID: "namespace-uid",
		GatewayName: "chat", GatewayUID: "gateway-uid", GatewayGeneration: 1,
		BindingName: "room", BindingUID: "binding-uid", BindingGeneration: 1,
		AgentName: "assistant", AgentUID: "agent-uid", ExternalEventID: "external-event",
		AccountID: "acct", ContextID: "room", ThreadID: "thread", SenderID: "user-1",
	}
	event.SessionName = checkedRouteSession(t, service, event)
	return service, readCheckedRouteGateway(t, service), event
}

func readCheckedRouteGateway(t *testing.T, service *Service) *gatewayv1alpha1.Gateway {
	t.Helper()
	object := &gatewayv1alpha1.Gateway{}
	require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "chat"}, object))
	return object
}

func checkedRouteSession(t *testing.T, service *Service, event *store.GatewayEvent) string {
	t.Helper()
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	name, err := deriveSessionName(readCheckedRouteGateway(t, service), binding, &protocol.EventEnvelope{
		ExternalEventID: event.ExternalEventID, AccountID: event.AccountID, ContextID: event.ContextID,
		ThreadID: event.ThreadID, Sender: protocol.Sender{ID: event.SenderID},
	})
	require.NoError(t, err)
	return name
}

func updateCheckedRouteBinding(t *testing.T, service *Service, update func(*gatewayv1alpha1.GatewayBinding)) {
	t.Helper()
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	update(binding)
	status := binding.Status
	require.NoError(t, service.Client.Update(t.Context(), binding))
	binding.Status = status
	require.NoError(t, service.Client.Status().Update(t.Context(), binding))
}

func updateCheckedRouteAgent(t *testing.T, service *Service, update func(*corev1alpha1.Agent)) *corev1alpha1.Agent {
	t.Helper()
	agent := &corev1alpha1.Agent{}
	require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
	update(agent)
	require.NoError(t, service.Client.Update(t.Context(), agent))
	return agent
}

func requireCheckedRouteCode(t *testing.T, err error, code int) {
	t.Helper()
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, code, httpErr.Code, httpErr.Message)
}

func TestCheckedGatewayPredicates(t *testing.T) {
	t.Parallel()
	require.False(t, checkedGateway(nil))
	require.False(t, verifiedAudience(nil))
	object := &gatewayv1alpha1.Gateway{}
	require.False(t, checkedGateway(object))
	require.False(t, verifiedAudience(object))
	object.Spec.ReplyGate = "checked"
	require.False(t, checkedGateway(object))
	object.Spec.ReplyGate = "Checked"
	require.True(t, checkedGateway(object))
	require.False(t, verifiedAudience(object))
	object.Status.ObservedCapabilities = &gatewayv1alpha1.GatewayObservedCapabilities{}
	require.False(t, verifiedAudience(object))
	object.Status.ObservedCapabilities.Capabilities.VerifiedAudience = true
	require.True(t, verifiedAudience(object))
}

func TestCheckedBindingAllowed(t *testing.T) {
	t.Parallel()
	require.False(t, checkedBindingAllowed(nil))
	tests := []struct {
		name   string
		change func(*gatewayv1alpha1.GatewayBindingSpec)
		want   bool
	}{
		{"thread sender", func(*gatewayv1alpha1.GatewayBindingSpec) {}, true},
		{"thread", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionThread
		}, true},
		{"ephemeral", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionEphemeral
		}, true},
		{"default allowlist", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.Mode = "" }, true},
		{"one exact sender", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Match.SenderID = "user-1"
			spec.SenderPolicy.AllowedSenderIDs = nil
		}, true},
		{"missing account", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.AccountID = "" }, false},
		{"blank account", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.AccountID = " " }, false},
		{"missing context", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.ContextID = "" }, false},
		{"padded context", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.ContextID = " room" }, false},
		{"all senders", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.SenderPolicy.Mode = gatewayv1alpha1.GatewaySenderPolicyAll
		}, false},
		{"unknown policy", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.Mode = "other" }, false},
		{"no senders", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.SenderPolicy.AllowedSenderIDs = nil }, false},
		{"blank sender", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.SenderPolicy.AllowedSenderIDs = []string{"user-1", ""}
		}, false},
		{"blank exact sender", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Match.SenderID = " " }, false},
		{"default session", func(spec *gatewayv1alpha1.GatewayBindingSpec) { spec.Session.Mode = "" }, false},
		{"context session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
		}, false},
		{"sender session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionSender
		}, false},
		{"context sender session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session.Mode = gatewayv1alpha1.GatewaySessionContextSender
		}, false},
		{"explicit session", func(spec *gatewayv1alpha1.GatewayBindingSpec) {
			spec.Session = gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionExplicit, Name: "shared"}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			binding := &gatewayv1alpha1.GatewayBinding{Spec: gatewayv1alpha1.GatewayBindingSpec{
				Match: gatewayv1alpha1.GatewayBindingMatch{AccountID: "acct", ContextID: "room"},
				SenderPolicy: gatewayv1alpha1.GatewaySenderPolicy{
					Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"user-1"},
				},
				Session: gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionThreadSender},
			}}
			tt.change(&binding.Spec)
			require.Equal(t, tt.want, checkedBindingAllowed(binding))
		})
	}
}

func TestValidateCheckedRouteAcceptsSafeSessionModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []gatewayv1alpha1.GatewaySessionMode{
		gatewayv1alpha1.GatewaySessionThread, gatewayv1alpha1.GatewaySessionThreadSender, gatewayv1alpha1.GatewaySessionEphemeral,
	} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			service, object, event := newCheckedRouteFixture(t)
			updateCheckedRouteBinding(t, service, func(binding *gatewayv1alpha1.GatewayBinding) { binding.Spec.Session.Mode = mode })
			event.SessionName = checkedRouteSession(t, service, event)
			require.NoError(t, service.validateCheckedRoute(t.Context(), object, event))
		})
	}
}

func TestValidateCheckedRouteRejectsLiveChanges(t *testing.T) {
	t.Parallel()
	gatewayChange := func(update func(*gatewayv1alpha1.Gateway)) func(*testing.T, *Service) {
		return func(t *testing.T, service *Service) { updateMessageGateway(t, service, update) }
	}
	bindingChange := func(update func(*gatewayv1alpha1.GatewayBinding)) func(*testing.T, *Service) {
		return func(t *testing.T, service *Service) { updateCheckedRouteBinding(t, service, update) }
	}
	agentChange := func(update func(*corev1alpha1.Agent)) func(*testing.T, *Service) {
		return func(t *testing.T, service *Service) { updateCheckedRouteAgent(t, service, update) }
	}
	tests := []struct {
		name   string
		change func(*testing.T, *Service)
		code   int
	}{
		{"namespace replaced", func(t *testing.T, service *Service) {
			namespace := &corev1.Namespace{}
			require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Name: "default"}, namespace))
			namespace.UID = checkedRouteReplacement
			require.NoError(t, service.Client.Update(t.Context(), namespace))
		}, http.StatusConflict},
		{"gateway replaced", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.UID = checkedRouteReplacement }), http.StatusConflict},
		{"gateway generation", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Generation++ }), http.StatusConflict},
		{"gateway gate removed", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Spec.ReplyGate = "" }), http.StatusConflict},
		{"gateway unready", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Status.Ready = false }), http.StatusServiceUnavailable},
		{"gateway status stale", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedGeneration = 0 }), http.StatusServiceUnavailable},
		{"gateway capabilities missing", gatewayChange(func(g *gatewayv1alpha1.Gateway) {
			g.Status.ObservedCapabilities = nil
		}), http.StatusServiceUnavailable},
		{"gateway audience unverified", gatewayChange(func(g *gatewayv1alpha1.Gateway) {
			g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
		}), http.StatusServiceUnavailable},
		{"gateway contract changed", gatewayChange(func(g *gatewayv1alpha1.Gateway) {
			g.Status.ObservedCapabilities.ContractVersion = "other"
		}), http.StatusServiceUnavailable},
		{"binding deleted", func(t *testing.T, service *Service) {
			binding := &gatewayv1alpha1.GatewayBinding{}
			require.NoError(t, service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
			require.NoError(t, service.Client.Delete(t.Context(), binding))
		}, http.StatusConflict},
		{"binding replaced", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.UID = checkedRouteReplacement }), http.StatusConflict},
		{"binding generation", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Generation++ }), http.StatusConflict},
		{"binding unready", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Status.Ready = false }), http.StatusServiceUnavailable},
		{"binding status stale", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Status.ObservedGeneration = 0
		}), http.StatusServiceUnavailable},
		{"binding gateway", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.GatewayRef.Name = "other" }), http.StatusConflict},
		{"binding agent", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.AgentRef.Name = "other" }), http.StatusConflict},
		{"binding account", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.AccountID = "other" }), http.StatusConflict},
		{"binding context", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.ContextID = "other" }), http.StatusConflict},
		{"binding thread", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.ThreadID = "other" }), http.StatusConflict},
		{"binding sender revoked", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
		}), http.StatusForbidden},
		{"binding allows everyone", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.SenderPolicy.Mode = gatewayv1alpha1.GatewaySenderPolicyAll
		}), http.StatusConflict},
		{"binding shares context", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
		}), http.StatusConflict},
		{"binding session mode changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionThread
		}), http.StatusConflict},
		{"agent replaced", agentChange(func(agent *corev1alpha1.Agent) { agent.UID = checkedRouteReplacement }), http.StatusConflict},
		{"agent dedicated", agentChange(func(agent *corev1alpha1.Agent) {
			agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
		}), http.StatusConflict},
		{"agent mark malformed", agentChange(func(agent *corev1alpha1.Agent) {
			agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: "false"}
		}), http.StatusConflict},
		{"agent deleting", func(t *testing.T, service *Service) {
			agent := updateCheckedRouteAgent(t, service, func(agent *corev1alpha1.Agent) {
				agent.Finalizers = []string{"test.orka.ai/hold"}
			})
			require.NoError(t, service.Client.Delete(t.Context(), agent))
		}, http.StatusConflict},
		{"agent deleted", func(t *testing.T, service *Service) {
			agent := updateCheckedRouteAgent(t, service, func(*corev1alpha1.Agent) {})
			require.NoError(t, service.Client.Delete(t.Context(), agent))
		}, http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			service, object, event := newCheckedRouteFixture(t)
			require.NoError(t, service.validateCheckedRoute(t.Context(), object, event))
			tt.change(t, service)
			requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, event), tt.code)
		})
	}
}

func TestValidateCheckedRouteRejectsInvalidEvent(t *testing.T) {
	t.Parallel()
	service, object, original := newCheckedRouteFixture(t)
	tests := []struct {
		name   string
		change func(*store.GatewayEvent)
		code   int
	}{
		{"namespace", func(event *store.GatewayEvent) { event.Namespace = "other" }, http.StatusConflict},
		{"namespace UID missing", func(event *store.GatewayEvent) { event.NamespaceUID = "" }, http.StatusConflict},
		{"gateway name", func(event *store.GatewayEvent) { event.GatewayName = "other" }, http.StatusConflict},
		{"gateway UID", func(event *store.GatewayEvent) { event.GatewayUID = "other" }, http.StatusConflict},
		{"gateway generation", func(event *store.GatewayEvent) { event.GatewayGeneration++ }, http.StatusConflict},
		{"binding missing", func(event *store.GatewayEvent) { event.BindingName = "" }, http.StatusConflict},
		{"binding UID missing", func(event *store.GatewayEvent) { event.BindingUID = "" }, http.StatusConflict},
		{"binding generation missing", func(event *store.GatewayEvent) { event.BindingGeneration = 0 }, http.StatusConflict},
		{"agent UID missing", func(event *store.GatewayEvent) { event.AgentUID = "" }, http.StatusConflict},
		{"sender missing", func(event *store.GatewayEvent) { event.SenderID = "" }, http.StatusConflict},
		{"sender not allowed", func(event *store.GatewayEvent) { event.SenderID = "user-2" }, http.StatusForbidden},
		{"account", func(event *store.GatewayEvent) { event.AccountID = "other" }, http.StatusConflict},
		{"context", func(event *store.GatewayEvent) { event.ContextID = "other" }, http.StatusConflict},
		{"thread missing", func(event *store.GatewayEvent) { event.ThreadID = "" }, http.StatusConflict},
		{"session from another thread", func(event *store.GatewayEvent) { event.ThreadID = "other" }, http.StatusConflict},
		{"session missing", func(event *store.GatewayEvent) { event.SessionName = "" }, http.StatusConflict},
		{"session shared", func(event *store.GatewayEvent) { event.SessionName = "shared" }, http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := *original
			tt.change(&event)
			requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, &event), tt.code)
		})
	}
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, nil), http.StatusConflict)
}

func TestValidateCheckedRouteRejectsSharedSenderSession(t *testing.T) {
	t.Parallel()
	service, object, event := newCheckedRouteFixture(t)
	updateCheckedRouteBinding(t, service, func(binding *gatewayv1alpha1.GatewayBinding) {
		binding.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-1", "user-2"}
	})
	other := *event
	other.SenderID = "user-2"
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, &other), http.StatusConflict)
	other.SessionName = checkedRouteSession(t, service, &other)
	require.NotEqual(t, event.SessionName, other.SessionName)
	require.NoError(t, service.validateCheckedRoute(t.Context(), object, &other))
}

func TestValidateCheckedRouteRejectsEphemeralSessionReuse(t *testing.T) {
	t.Parallel()
	service, object, event := newCheckedRouteFixture(t)
	updateCheckedRouteBinding(t, service, func(binding *gatewayv1alpha1.GatewayBinding) {
		binding.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionEphemeral
	})
	event.SessionName = checkedRouteSession(t, service, event)
	require.NoError(t, service.validateCheckedRoute(t.Context(), object, event))
	event.ExternalEventID = "next-external-event"
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, event), http.StatusConflict)
}

func TestValidateCheckedRouteRejectsSuppliedGateway(t *testing.T) {
	t.Parallel()
	service, object, event := newCheckedRouteFixture(t)
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), nil, event), http.StatusConflict)
	legacy := object.DeepCopy()
	legacy.Spec.ReplyGate = ""
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), legacy, event), http.StatusConflict)
	other := object.DeepCopy()
	other.UID = checkedRouteReplacement
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), other, event), http.StatusConflict)
	var missing *Service
	requireCheckedRouteCode(t, missing.validateCheckedRoute(t.Context(), object, event), http.StatusServiceUnavailable)
	requireCheckedRouteCode(t, (&Service{}).validateCheckedRoute(t.Context(), object, event), http.StatusServiceUnavailable)
}

func TestValidateCheckedRouteUsesFreshReader(t *testing.T) {
	t.Parallel()
	service, object, event := newCheckedRouteFixture(t)
	require.NoError(t, service.validateCheckedRoute(t.Context(), object, event))
	service.APIReader = checkedRouteReader{Reader: service.Client, observe: func(observed client.Object) error {
		if agent, ok := observed.(*corev1alpha1.Agent); ok {
			agent.UID = checkedRouteReplacement
		}
		return nil
	}}
	requireCheckedRouteCode(t, service.validateCheckedRoute(t.Context(), object, event), http.StatusConflict)

	for _, failing := range []client.Object{
		&corev1.Namespace{}, &gatewayv1alpha1.Gateway{}, &gatewayv1alpha1.GatewayBinding{}, &corev1alpha1.Agent{},
	} {
		service.APIReader = checkedRouteReader{Reader: service.Client, observe: func(observed client.Object) error {
			if reflect.TypeOf(observed) == reflect.TypeOf(failing) {
				return errors.New("synthetic private read failure")
			}
			return nil
		}}
		err := service.validateCheckedRoute(t.Context(), object, event)
		requireCheckedRouteCode(t, err, http.StatusServiceUnavailable)
		require.NotContains(t, err.Error(), "synthetic private read failure")
	}
}

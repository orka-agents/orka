package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/gateway/referenceadapter"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const explicitRepliesPrivateResult = "private working notes"

type explicitRepliesEventStore struct {
	store.GatewayEventStore
	admissions  []store.GatewayEventAdmission
	projections []store.GatewayTerminalProjection
	returned    *store.GatewayDelivery
}

func (s *explicitRepliesEventStore) AdmitGatewayEvent(
	ctx context.Context, admission store.GatewayEventAdmission,
) (*store.GatewayEvent, bool, error) {
	s.admissions = append(s.admissions, admission)
	return s.GatewayEventStore.AdmitGatewayEvent(ctx, admission)
}

func (s *explicitRepliesEventStore) ProjectGatewayTerminal(
	_ context.Context, projection store.GatewayTerminalProjection,
) (*store.GatewayDelivery, bool, error) {
	s.projections = append(s.projections, projection)
	return s.returned, true, nil
}

type explicitRepliesResultStore struct {
	store.ResultStore
	reads int
}

func (s *explicitRepliesResultStore) GetResult(context.Context, string, string) ([]byte, error) {
	s.reads++
	return []byte(explicitRepliesPrivateResult), nil
}

func newExplicitRepliesService(t *testing.T) (*Service, *sqlite.Store, *referenceadapter.Server) {
	t.Helper()
	s, db, adapter := newGatewayServiceFixture(t)
	setGatewayAgentNativeAI(t, s, true)
	setExplicitRepliesCapability(t, s, true)
	updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.ExplicitRepliesOnly = true })
	return s, db, adapter
}

func setExplicitRepliesCapability(t *testing.T, s *Service, supported bool) {
	t.Helper()
	updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) {
		g.Status.ObservedCapabilities = &gatewayv1alpha1.GatewayObservedCapabilities{
			ContractVersion: protocol.Version,
			Capabilities:    gatewayv1alpha1.GatewayCapabilities{InterimDelivery: supported},
		}
	})
}

func updateExplicitRepliesAgent(t *testing.T, s *Service, update func(*corev1alpha1.Agent)) {
	t.Helper()
	agent := &corev1alpha1.Agent{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
	update(agent)
	require.NoError(t, s.Client.Update(t.Context(), agent))
}

func explicitRepliesRejection(t *testing.T, s *Service, reader client.Reader) (string, error) {
	t.Helper()
	object := &gatewayv1alpha1.Gateway{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "chat"}, object))
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	agent := &corev1alpha1.Agent{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
	return ExplicitRepliesRejection(t.Context(), reader, object, binding, agent)
}

func TestExplicitRepliesRejection(t *testing.T) {
	disabled := false
	agentChange := func(update func(*corev1alpha1.Agent)) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			t.Helper()
			updateExplicitRepliesAgent(t, s, update)
		}
	}
	builtIn := func(runtime corev1alpha1.AgentCLIRuntime) func(*testing.T, *Service) {
		runtime.Type = corev1alpha1.AgentRuntimeClaude
		return agentChange(func(a *corev1alpha1.Agent) { a.Spec.Runtime = &runtime })
	}
	external := func(allowed, disallowed []string) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			t.Helper()
			configureGatewayExternalRuntime(t, s, allowed)
			registered := &corev1alpha1.AgentRuntime{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "external-runtime"}, registered))
			registered.Spec.Capabilities.MCPPolicy.DisallowedTools = disallowed
			require.NoError(t, s.Client.Update(t.Context(), registered))
		}
	}
	reply := []string{aitools.GatewayReplyToolName}
	other := []string{"Read"}
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *Service)
		want   string
	}{
		{"native default", func(*testing.T, *Service) {}, ""},
		{"setting off", func(t *testing.T, s *Service) {
			setExplicitRepliesCapability(t, s, false)
			updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.ExplicitRepliesOnly = false })
		}, ""},
		{"capability missing", func(t *testing.T, s *Service) { setExplicitRepliesCapability(t, s, false) }, explicitRepliesUnsupported},
		{"capabilities unobserved", func(t *testing.T, s *Service) {
			updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedCapabilities = nil })
		}, explicitRepliesUnsupported},
		{"native closed list", agentChange(func(a *corev1alpha1.Agent) {
			a.Spec.Tools = []corev1alpha1.ToolReference{{Name: "web_search"}}
		}), explicitRepliesForbidden},
		{"native disabled", agentChange(func(a *corev1alpha1.Agent) {
			a.Spec.Tools = []corev1alpha1.ToolReference{{Name: aitools.GatewayReplyToolName, Enabled: &disabled}}
		}), explicitRepliesForbidden},
		{"built-in default", builtIn(corev1alpha1.AgentCLIRuntime{}), ""},
		{"built-in ignores disabled native tool", agentChange(func(a *corev1alpha1.Agent) {
			a.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude}
			a.Spec.Tools = []corev1alpha1.ToolReference{{Name: aitools.GatewayReplyToolName, Enabled: &disabled}}
		}), ""},
		{"built-in listed", builtIn(corev1alpha1.AgentCLIRuntime{DefaultAllowedTools: reply}), ""},
		{"built-in closed list", builtIn(corev1alpha1.AgentCLIRuntime{DefaultAllowedTools: other}), explicitRepliesForbidden},
		{"built-in ceiling", builtIn(corev1alpha1.AgentCLIRuntime{
			Ceiling: &corev1alpha1.AgentRuntimeCeiling{AllowedTools: other},
		}), explicitRepliesForbidden},
		{"external listed", external(reply, []string{}), ""},
		{"external unlisted", external(other, []string{}), explicitRepliesForbidden},
		{"external disallowed", external(reply, reply), explicitRepliesForbidden},
		{"external missing", builtIn(corev1alpha1.AgentCLIRuntime{
			RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "absent"},
		}), explicitRepliesForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newExplicitRepliesService(t)
			tt.change(t, s)
			got, err := explicitRepliesRejection(t, s, s.Client)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestExplicitRepliesRejectionSurfacesRuntimeReadFailure(t *testing.T) {
	s, _, _ := newExplicitRepliesService(t)
	configureGatewayExternalRuntime(t, s, []string{aitools.GatewayReplyToolName})
	unavailable := errors.New("read unavailable")
	reader := interceptor.NewClient(s.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1alpha1.AgentRuntime); ok {
				return unavailable
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	_, err := explicitRepliesRejection(t, s, reader)
	require.ErrorIs(t, err, unavailable)
}

func TestExplicitRepliesAdmissionPinsBindingSetting(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "explicit"}[explicit], func(t *testing.T) {
			s, db, _ := newExplicitRepliesService(t)
			updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.ExplicitRepliesOnly = explicit })
			events := &explicitRepliesEventStore{GatewayEventStore: db}
			s.EventStore = events
			accepted, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", gatewayEventBody(t, "pinned", "user-1"))
			require.NoError(t, err)
			require.Equal(t, ingressStatusAccepted, accepted.Status)
			require.Len(t, events.admissions, 1)
			require.Equal(t, explicit, events.admissions[0].Event.ExplicitRepliesOnly)
		})
	}
}

func TestExplicitRepliesAdmissionRefusesUnsupportedConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *Service)
		want   string
	}{
		{"adapter", func(t *testing.T, s *Service) { setExplicitRepliesCapability(t, s, false) }, explicitRepliesUnsupported},
		{"agent", func(t *testing.T, s *Service) {
			updateExplicitRepliesAgent(t, s, func(a *corev1alpha1.Agent) {
				a.Spec.Tools = []corev1alpha1.ToolReference{{Name: "web_search"}}
			})
		}, explicitRepliesForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, db, _ := newExplicitRepliesService(t)
			tt.change(t, s)
			_, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", gatewayEventBody(t, "refused", "user-1"))
			var httpErr *HTTPError
			require.ErrorAs(t, err, &httpErr)
			require.Equal(t, http.StatusServiceUnavailable, httpErr.Code)
			require.Equal(t, tt.want, httpErr.Message)
			events, err := db.ListGatewayEvents(t.Context(), store.GatewayEventFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
}

func TestExplicitRepliesDispatchWaitsForSupport(t *testing.T) {
	s, db, _ := newExplicitRepliesService(t)
	accepted, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", gatewayEventBody(t, "withdrawn", "user-1"))
	require.NoError(t, err)
	setExplicitRepliesCapability(t, s, false)
	require.NoError(t, s.DispatchOnce(t.Context()))
	event, err := db.GetGatewayEvent(t.Context(), "default", accepted.EventID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayEventQueued, event.State)
	require.Equal(t, explicitRepliesUnsupported, event.StateMessage)
	var tasks corev1alpha1.TaskList
	require.NoError(t, s.Client.List(t.Context(), &tasks))
	require.Empty(t, tasks.Items)
}

func TestExplicitRepliesBindingMustMatchPinnedSetting(t *testing.T) {
	s, _, _ := newExplicitRepliesService(t)
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	event := &store.GatewayEvent{
		GatewayName: "chat", AgentName: "assistant", AccountID: "acct", ContextID: "room", SenderID: "user-1",
		ExplicitRepliesOnly: true,
	}
	require.True(t, bindingMatchesAdmittedEvent(binding, event))
	event.ExplicitRepliesOnly = false
	require.False(t, bindingMatchesAdmittedEvent(binding, event))
}

func TestExplicitRepliesTerminalProjection(t *testing.T) {
	require.True(t, checkedReplyAllowed(explicitRepliesCompleted))
	for _, tt := range []struct {
		name     string
		explicit bool
		phase    corev1alpha1.TaskPhase
		kind     string
		text     string
		suppress bool
		reads    int
	}{
		{"explicit success", true, corev1alpha1.TaskPhaseSucceeded, protocol.DeliveryKindFinal, explicitRepliesCompleted, true, 0},
		{"explicit failure", true, corev1alpha1.TaskPhaseFailed, protocol.DeliveryKindError, "The task could not be completed.", false, 0},
		{"explicit cancellation", true, corev1alpha1.TaskPhaseCancelled, protocol.DeliveryKindError,
			"The task was cancelled before a response was produced.", false, 0},
		{"default success", false, corev1alpha1.TaskPhaseSucceeded, protocol.DeliveryKindFinal, explicitRepliesPrivateResult, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, db, _, event, task := newGatewayMessageFixture(t)
			events := &explicitRepliesEventStore{GatewayEventStore: db}
			results := &explicitRepliesResultStore{ResultStore: db}
			s.EventStore, s.ResultStore = events, results
			event.ExplicitRepliesOnly = tt.explicit
			now := metav1.Now()
			task.Status.Phase = tt.phase
			task.Status.CompletionTime = &now
			task.Status.Message = explicitRepliesPrivateResult

			projected, err := s.projectTerminal(t.Context(), event, task)
			require.NoError(t, err)
			require.True(t, projected)
			require.Equal(t, tt.reads, results.reads)
			require.Len(t, events.projections, 1)
			projection := events.projections[0]
			require.Equal(t, tt.suppress, projection.SuppressDelivery)
			require.Equal(t, tt.kind, projection.Delivery.Kind)
			require.Equal(t, tt.text, projection.Delivery.Text)
			require.Equal(t, tt.text, projection.Message.Content)
			wantID := store.GatewayAssistantMessageID(event.ID)
			if tt.kind == protocol.DeliveryKindError {
				wantID = store.GatewayErrorMessageID(event.ID)
			}
			require.Equal(t, wantID, projection.Message.ID)
			if tt.suppress {
				require.NotContains(t, projection.Message.Metadata, "deliveryId")
			} else {
				require.Equal(t, projection.Delivery.ID, projection.Message.Metadata["deliveryId"])
			}
		})
	}
}

func TestExplicitRepliesProjectionReportsUnsuppressedDelivery(t *testing.T) {
	s, db, _, event, task := newGatewayMessageFixture(t)
	s.EventStore = &explicitRepliesEventStore{GatewayEventStore: db, returned: &store.GatewayDelivery{ID: "unexpected"}}
	event.ExplicitRepliesOnly = true
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	projected, err := s.projectTerminal(t.Context(), event, task)
	require.ErrorContains(t, err, "explicit-replies gateway event")
	require.False(t, projected)
}

func TestExplicitRepliesSuccessCompletesTurnWithoutResult(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(map[bool]string{false: "no posts", true: "uncertain post"}[uncertain], func(t *testing.T) {
			s, db, adapter := newExplicitRepliesService(t)
			accepted, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", gatewayEventBody(t, "first", "user-1"))
			require.NoError(t, err)
			next, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", gatewayEventBody(t, "second", "user-1"))
			require.NoError(t, err)
			require.NoError(t, s.DispatchOnce(t.Context()))
			event, err := db.GetGatewayEvent(t.Context(), "default", accepted.EventID)
			require.NoError(t, err)
			require.True(t, event.ExplicitRepliesOnly)
			task := &corev1alpha1.Task{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: event.TaskName}, task))
			task.Status.Phase = corev1alpha1.TaskPhaseRunning
			require.NoError(t, s.Client.Status().Update(t.Context(), task))

			adapterClient := s.HTTPClient
			postID := ""
			if uncertain {
				receipt, err := s.EnqueueTaskMessage(t.Context(), task.Namespace, task.Name, string(task.UID), "post", "for people")
				require.NoError(t, err)
				postID = receipt.DeliveryID
				s.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("connection lost after send")
				})}
				require.NoError(t, s.DeliverOnce(t.Context()))
			}

			require.NoError(t, db.SaveResult(t.Context(), task.Namespace, task.Name, []byte(explicitRepliesPrivateResult)))
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			require.NoError(t, s.Client.Status().Update(t.Context(), task))
			require.NoError(t, s.ProjectTerminals(t.Context()))

			completed, err := db.GetGatewayEvent(t.Context(), "default", event.ID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayEventCompleted, completed.State)
			require.Empty(t, completed.DeliveryID)
			session, err := db.GetSession(t.Context(), "default", event.SessionName)
			require.NoError(t, err)
			require.Empty(t, session.ActiveTaskUID)
			for _, message := range session.Messages {
				require.NotContains(t, message.Content, explicitRepliesPrivateResult)
			}
			rows, err := db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default", EventID: event.ID})
			require.NoError(t, err)

			s.HTTPClient = adapterClient
			if uncertain {
				require.Len(t, rows, 1)
				require.Equal(t, postID, rows[0].ID)
				require.Equal(t, store.GatewayDeliveryRetryScheduled, rows[0].State)
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					if err := s.DeliverOnce(t.Context()); err != nil {
						require.ErrorIs(collect, err, store.ErrNotFound)
					}
					require.Len(collect, adapter.Deliveries(), 1)
				}, 5*time.Second, 10*time.Millisecond)
				require.Equal(t, postID, adapter.Deliveries()[0].DeliveryID)
				require.Equal(t, "for people", adapter.Deliveries()[0].Text)
			} else {
				require.Empty(t, rows)
				require.ErrorIs(t, s.DeliverOnce(t.Context()), store.ErrNotFound)
				require.Empty(t, adapter.Deliveries())
			}

			require.NoError(t, s.DispatchOnce(t.Context()))
			following, err := db.GetGatewayEvent(t.Context(), "default", next.EventID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayEventTaskCreated, following.State)
		})
	}
}

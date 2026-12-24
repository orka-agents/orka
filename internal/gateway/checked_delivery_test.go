package gateway

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/gateway/referenceadapter"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const (
	checkedDeliveryTestGateKey   = "orkaReplyGate"
	checkedDeliveryTestGateValue = "checked-v1"
	checkedDeliveryTestMarker    = "withheld-marker"
)

type checkedDeliveryFixture struct {
	service *Service
	db      *sqlite.Store
	adapter *referenceadapter.Server
	event   *store.GatewayEvent
	task    *corev1alpha1.Task
}

func checkedDeliveryEventBody(t *testing.T, sender string) []byte {
	t.Helper()
	return gatewayEnvelopeBody(t, protocol.EventEnvelope{
		ProtocolVersion: protocol.Version, ExternalEventID: "checked-event", EventType: protocol.EventTypeText,
		AccountID: "acct", ContextID: "room", ThreadID: "thread-1", Sender: protocol.Sender{ID: sender},
		Text: "hello", ReplyTarget: "room",
	})
}

func updateCheckedDeliveryBinding(t *testing.T, s *Service, update func(*gatewayv1alpha1.GatewayBinding)) {
	t.Helper()
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	update(binding)
	status := binding.Status.DeepCopy()
	require.NoError(t, s.Client.Update(t.Context(), binding))
	binding.Status = *status
	require.NoError(t, s.Client.Status().Update(t.Context(), binding))
}

func newCheckedDeliveryService(t *testing.T) (*Service, *sqlite.Store, *referenceadapter.Server) {
	t.Helper()
	s, db, adapter := newGatewayServiceFixture(t)
	s.SessionCleanupCompletions = db
	setGatewayAgentNativeAI(t, s, true)
	updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) {
		g.Spec.ReplyGate = "Checked"
		g.Status.ObservedCapabilities = &gatewayv1alpha1.GatewayObservedCapabilities{
			ContractVersion: protocol.Version,
			Capabilities: gatewayv1alpha1.GatewayCapabilities{
				InboundText: true, OutboundText: true, InterimDelivery: true, Threads: true,
				SenderIdentity: true, IdempotentDelivery: true, VerifiedAudience: true,
			},
		}
	})
	updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) {
		b.Spec.Match = gatewayv1alpha1.GatewayBindingMatch{AccountID: "acct", ContextID: "room"}
		b.Spec.SenderPolicy = gatewayv1alpha1.GatewaySenderPolicy{
			Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"user-1"},
		}
		b.Spec.Session = gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionThread}
	})
	return s, db, adapter
}

func newCheckedDeliveryFixture(t *testing.T) *checkedDeliveryFixture {
	t.Helper()
	s, db, adapter := newCheckedDeliveryService(t)
	accepted, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, "user-1"))
	require.NoError(t, err)
	require.Equal(t, ingressStatusAccepted, accepted.Status)
	require.NoError(t, s.DispatchOnce(t.Context()))
	event, err := db.GetGatewayEvent(t.Context(), "default", accepted.EventID)
	require.NoError(t, err)
	task := &corev1alpha1.Task{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: event.TaskName}, task))
	task.Status.Phase = corev1alpha1.TaskPhaseRunning
	require.NoError(t, s.Client.Status().Update(t.Context(), task))
	return &checkedDeliveryFixture{service: s, db: db, adapter: adapter, event: event, task: task}
}

func (f *checkedDeliveryFixture) queue(t *testing.T, kind string) string {
	t.Helper()
	if kind == protocol.DeliveryKindMessage {
		receipt, err := f.service.EnqueueTaskMessage(
			t.Context(), f.task.Namespace, f.task.Name, string(f.task.UID), "progress", "checked update",
		)
		require.NoError(t, err)
		require.True(t, receipt.Created)
		require.Equal(t, store.GatewayDeliveryPending, receipt.Status)
		return receipt.DeliveryID
	}
	if kind == protocol.DeliveryKindError {
		return f.finish(t, corev1alpha1.TaskPhaseFailed, "")
	}
	return f.finish(t, corev1alpha1.TaskPhaseSucceeded, "checked answer")
}

func (f *checkedDeliveryFixture) finish(t *testing.T, phase corev1alpha1.TaskPhase, result string) string {
	t.Helper()
	if result != "" {
		require.NoError(t, f.db.SaveResult(t.Context(), f.task.Namespace, f.task.Name, []byte(result)))
	}
	f.task.Status.Phase = phase
	require.NoError(t, f.service.Client.Status().Update(t.Context(), f.task))
	require.NoError(t, f.service.ProjectTerminals(t.Context()))
	projected, err := f.db.GetGatewayEvent(t.Context(), f.event.Namespace, f.event.ID)
	require.NoError(t, err)
	require.NotEmpty(t, projected.DeliveryID)
	return projected.DeliveryID
}

func (f *checkedDeliveryFixture) requireNotSent(t *testing.T, deliveryID string) {
	t.Helper()
	require.Empty(t, f.adapter.Deliveries())
	require.Zero(t, f.adapter.Attempts(deliveryID))
	row, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
	require.NoError(t, err)
	require.Contains(t, []store.GatewayDeliveryState{
		store.GatewayDeliveryDeadLettered, store.GatewayDeliveryRetryScheduled,
	}, row.State)
	require.Empty(t, row.ProviderMessageID)
}

func TestCheckedDeliveryFixtureHasExactLiveRoute(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	object := &gatewayv1alpha1.Gateway{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "chat"}, object))
	binding := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
	agent := &corev1alpha1.Agent{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))

	require.True(t, checkedGateway(object))
	require.True(t, verifiedAudience(object))
	require.True(t, binding.Status.Ready)
	require.Equal(t, binding.Generation, binding.Status.ObservedGeneration)
	require.Equal(t, gatewayv1alpha1.GatewaySenderPolicyAllowlist, binding.Spec.SenderPolicy.Mode)
	require.Equal(t, []string{f.event.SenderID}, binding.Spec.SenderPolicy.AllowedSenderIDs)
	require.Equal(t, gatewayv1alpha1.GatewaySessionThread, binding.Spec.Session.Mode)
	require.Equal(t, binding.Spec.Match.AccountID, f.event.AccountID)
	require.Equal(t, binding.Spec.Match.ContextID, f.event.ContextID)
	require.Equal(t, "thread-1", f.event.ThreadID)
	require.Equal(t, string(object.UID), f.event.GatewayUID)
	require.Equal(t, string(binding.UID), f.event.BindingUID)
	require.Equal(t, binding.Generation, f.event.BindingGeneration)
	require.NotEmpty(t, agent.UID)
	require.Equal(t, string(agent.UID), f.event.AgentUID)
	require.NoError(t, f.service.validateCheckedRoute(t.Context(), object, f.event))
}

func TestCheckedDeliveryAddsRequestOnlyGateMetadata(t *testing.T) {
	for _, kind := range []string{protocol.DeliveryKindMessage, protocol.DeliveryKindFinal, protocol.DeliveryKindError} {
		t.Run(kind, func(t *testing.T) {
			f := newCheckedDeliveryFixture(t)
			deliveryID := f.queue(t, kind)
			before, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
			require.NoError(t, err)
			require.NotContains(t, before.Metadata, checkedDeliveryTestGateKey)
			require.NoError(t, f.service.DeliverOnce(t.Context()))

			sends := f.adapter.Deliveries()
			require.Len(t, sends, 1)
			require.Equal(t, deliveryID, sends[0].DeliveryID)
			require.Equal(t, kind, sends[0].Kind)
			require.Equal(t, before.Text, sends[0].Text)
			require.Equal(t, "acct", sends[0].AccountID)
			require.Equal(t, "room", sends[0].ContextID)
			require.Equal(t, "thread-1", sends[0].ThreadID)
			want := map[string]string{checkedDeliveryTestGateKey: checkedDeliveryTestGateValue}
			maps.Copy(want, before.Metadata)
			require.Equal(t, want, sends[0].Metadata)

			after, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayDeliveryDelivered, after.State)
			require.Equal(t, before.Metadata, after.Metadata)
		})
	}
}

func TestCheckedDeliveryRevalidatesLiveRoute(t *testing.T) {
	bindingChange := func(update func(*gatewayv1alpha1.GatewayBinding)) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			t.Helper()
			updateCheckedDeliveryBinding(t, s, update)
		}
	}
	gatewayChange := func(update func(*gatewayv1alpha1.Gateway)) func(*testing.T, *Service) {
		return func(t *testing.T, s *Service) {
			t.Helper()
			updateMessageGateway(t, s, update)
		}
	}
	changes := []struct {
		name  string
		apply func(*testing.T, *Service)
	}{
		{"binding deleted", func(t *testing.T, s *Service) {
			binding := &gatewayv1alpha1.GatewayBinding{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, binding))
			require.NoError(t, s.Client.Delete(t.Context(), binding))
		}},
		{"binding replaced", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.UID = "replacement-binding" })},
		{"binding generation changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Generation++
			b.Status.ObservedGeneration = b.Generation
		})},
		{"binding unready", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Status.Ready = false })},
		{"sender revoked", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
		})},
		{"account changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.AccountID = "other-account" })},
		{"context changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.ContextID = "other-room" })},
		{"thread changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.Match.ThreadID = "thread-2" })},
		{"session mode changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) {
			b.Spec.Session.Mode = gatewayv1alpha1.GatewaySessionContext
		})},
		{"agent reference changed", bindingChange(func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.AgentRef.Name = "other-agent" })},
		{"agent replaced", func(t *testing.T, s *Service) {
			agent := &corev1alpha1.Agent{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
			agent.UID = "replacement-agent"
			require.NoError(t, s.Client.Update(t.Context(), agent))
		}},
		{"agent deleted", func(t *testing.T, s *Service) {
			agent := &corev1alpha1.Agent{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
			require.NoError(t, s.Client.Delete(t.Context(), agent))
		}},
		{"verified audience withdrawn", gatewayChange(func(g *gatewayv1alpha1.Gateway) {
			g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
		})},
		{"capabilities missing", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedCapabilities = nil })},
		{"reply gate removed", gatewayChange(func(g *gatewayv1alpha1.Gateway) { g.Spec.ReplyGate = "" })},
	}
	for _, change := range changes {
		for _, kind := range []string{protocol.DeliveryKindMessage, protocol.DeliveryKindFinal} {
			t.Run(change.name+"/"+kind+"/before claim", func(t *testing.T) {
				f := newCheckedDeliveryFixture(t)
				deliveryID := f.queue(t, kind)
				change.apply(t, f.service)
				require.NoError(t, f.service.DeliverOnce(t.Context()))
				f.requireNotSent(t, deliveryID)
			})
			t.Run(change.name+"/"+kind+"/before POST", func(t *testing.T) {
				f := newCheckedDeliveryFixture(t)
				deliveryID := f.queue(t, kind)
				changed := false
				f.service.APIReader = interceptor.NewClient(f.service.Client.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						err := c.Get(ctx, key, obj, opts...)
						if _, ok := obj.(*corev1.Secret); ok && key.Name == "outbound" && !changed {
							changed = true
							change.apply(t, f.service)
						}
						return err
					},
				})
				require.NoError(t, f.service.DeliverOnce(t.Context()))
				require.True(t, changed)
				f.requireNotSent(t, deliveryID)
			})
		}
	}
}

func TestCheckedDeliveryRevalidatesEveryAttempt(t *testing.T) {
	for _, kind := range []string{protocol.DeliveryKindMessage, protocol.DeliveryKindFinal} {
		for _, revoked := range []bool{false, true} {
			name := kind + "/route retained"
			if revoked {
				name = kind + "/sender revoked"
			}
			t.Run(name, func(t *testing.T) {
				f := newCheckedDeliveryFixture(t)
				deliveryID := f.queue(t, kind)
				var posts []protocol.DeliveryRequest
				f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					var delivery protocol.DeliveryRequest
					if err := json.NewDecoder(request.Body).Decode(&delivery); err != nil {
						return nil, err
					}
					posts = append(posts, delivery)
					status, body := http.StatusOK, `{"status":"delivered","providerMessageId":"provider-1"}`
					if len(posts) == 1 {
						status, body = http.StatusServiceUnavailable, `{}`
					}
					return &http.Response{
						StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
					}, nil
				})}
				require.NoError(t, f.service.DeliverOnce(t.Context()))
				require.Len(t, posts, 1)
				row, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
				require.NoError(t, err)
				require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
				if revoked {
					updateCheckedDeliveryBinding(t, f.service, func(b *gatewayv1alpha1.GatewayBinding) {
						b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
					})
				}
				require.EventuallyWithT(t, func(collect *assert.CollectT) {
					if err := f.service.DeliverOnce(t.Context()); err != nil {
						require.ErrorIs(collect, err, store.ErrNotFound)
					}
					current, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
					require.NoError(collect, err)
					require.GreaterOrEqual(collect, current.AttemptCount, 2)
				}, 5*time.Second, 10*time.Millisecond)

				wantPosts := 2
				if revoked {
					wantPosts = 1
				}
				require.Len(t, posts, wantPosts)
				for _, post := range posts {
					require.Equal(t, deliveryID, post.DeliveryID)
					require.Equal(t, deliveryID, post.IdempotencyID)
					require.Equal(t, checkedDeliveryTestGateValue, post.Metadata[checkedDeliveryTestGateKey])
				}
				row, err = f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
				require.NoError(t, err)
				if revoked {
					require.NotEqual(t, store.GatewayDeliveryDelivered, row.State)
				} else {
					require.Equal(t, store.GatewayDeliveryDelivered, row.State)
				}
			})
		}
	}
}

func TestCheckedDeliveryIncompatiblePairBlocksIngress(t *testing.T) {
	for _, tt := range []struct {
		name   string
		update func(*gatewayv1alpha1.Gateway)
	}{
		{"checked without verified audience", func(g *gatewayv1alpha1.Gateway) {
			g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
		}},
		{"checked without observation", func(g *gatewayv1alpha1.Gateway) { g.Status.ObservedCapabilities = nil }},
		{"verified audience without checked", func(g *gatewayv1alpha1.Gateway) { g.Spec.ReplyGate = "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, db, adapter := newCheckedDeliveryService(t)
			updateMessageGateway(t, s, tt.update)
			for _, sender := range []string{"user-1", "user-2"} {
				_, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, sender))
				var httpErr *HTTPError
				require.ErrorAs(t, err, &httpErr)
				require.Equal(t, http.StatusServiceUnavailable, httpErr.Code)
			}
			deliveries, err := db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Empty(t, deliveries)
			events, err := db.ListGatewayEvents(t.Context(), store.GatewayEventFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Empty(t, events)
			require.Empty(t, adapter.Deliveries())
		})
	}
}

func TestCheckedDeliveryNeverRepliesToUnauthorizedSender(t *testing.T) {
	s, _, adapter := newCheckedDeliveryService(t)
	response, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, "user-2"))
	if err == nil {
		require.Equal(t, ingressStatusRejected, response.Status)
	}
	if err := s.DeliverOnce(t.Context()); err != nil {
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	require.Empty(t, adapter.Deliveries())
	var tasks corev1alpha1.TaskList
	require.NoError(t, s.Client.List(t.Context(), &tasks, client.InNamespace("default")))
	require.Empty(t, tasks.Items)
}

func checkedDeliveryUnsafeTexts() map[string]string {
	return map[string]string{
		"credential":        checkedDeliveryTestMarker + "\nAuthorization: Bearer example-secret",
		"control":           checkedDeliveryTestMarker + "\x00 update",
		"bidi control":      checkedDeliveryTestMarker + " \u202eupdate",
		"channel broadcast": checkedDeliveryTestMarker + " <!channel> update",
		"room broadcast":    checkedDeliveryTestMarker + " @everyone update",
		"invalid UTF-8":     checkedDeliveryTestMarker + " " + string([]byte{0xff}),
		"oversize":          checkedDeliveryTestMarker + strings.Repeat(" safe", 600),
	}
}

func TestCheckedDeliveryRejectsUnsafeRawInterimBeforeInsert(t *testing.T) {
	for name, content := range checkedDeliveryUnsafeTexts() {
		t.Run(name, func(t *testing.T) {
			f := newCheckedDeliveryFixture(t)
			_, err := f.service.EnqueueTaskMessage(
				t.Context(), f.task.Namespace, f.task.Name, string(f.task.UID), "progress", content,
			)
			var httpErr *HTTPError
			require.ErrorAs(t, err, &httpErr)
			require.GreaterOrEqual(t, httpErr.Code, http.StatusBadRequest)
			require.Less(t, httpErr.Code, http.StatusInternalServerError)
			require.NotContains(t, httpErr.Message, checkedDeliveryTestMarker)
			rows, err := f.db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Empty(t, rows)
			require.ErrorIs(t, f.service.DeliverOnce(t.Context()), store.ErrNotFound)

			deliveryID := f.queue(t, protocol.DeliveryKindMessage)
			require.NoError(t, f.service.DeliverOnce(t.Context()))
			sends := f.adapter.Deliveries()
			require.Len(t, sends, 1)
			require.Equal(t, deliveryID, sends[0].DeliveryID)
			require.Equal(t, "checked update", sends[0].Text)
		})
	}
}

func TestCheckedDeliveryAcceptsInterimAtByteLimit(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	content := strings.Repeat("safe ", 599) + "safe."
	require.Len(t, content, 3000)
	_, err := f.service.EnqueueTaskMessage(
		t.Context(), f.task.Namespace, f.task.Name, string(f.task.UID), "progress", content,
	)
	require.NoError(t, err)
	require.NoError(t, f.service.DeliverOnce(t.Context()))
	sends := f.adapter.Deliveries()
	require.Len(t, sends, 1)
	require.Equal(t, content, sends[0].Text)
}

func TestCheckedDeliveryReplacesUnsafeTerminal(t *testing.T) {
	for name, result := range checkedDeliveryUnsafeTexts() {
		t.Run(name, func(t *testing.T) {
			f := newCheckedDeliveryFixture(t)
			deliveryID := f.finish(t, corev1alpha1.TaskPhaseSucceeded, result)
			require.NoError(t, f.service.DeliverOnce(t.Context()))

			sends := f.adapter.Deliveries()
			require.Len(t, sends, 1)
			require.Equal(t, deliveryID, sends[0].DeliveryID)
			require.Equal(t, protocol.DeliveryKindError, sends[0].Kind)
			require.Equal(t, checkedDeliveryTestGateValue, sends[0].Metadata[checkedDeliveryTestGateKey])
			require.True(t, checkedReplyAllowed(sends[0].Text))
			require.NotContains(t, sends[0].Text, "[REDACTED]")

			rows, err := f.db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			event, err := f.db.GetGatewayEvent(t.Context(), "default", f.event.ID)
			require.NoError(t, err)
			session, err := f.db.GetSession(t.Context(), "default", f.event.SessionName)
			require.NoError(t, err)
			require.Len(t, session.Messages, 2)
			require.Equal(t, sends[0].Text, session.Messages[1].Content)
			require.Empty(t, session.ActiveTaskUID)
			task := &corev1alpha1.Task{}
			require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKeyFromObject(f.task), task))
			for surface, value := range map[string]any{
				"adapter": sends, "outbox": rows, "event": event, "session": session, "task": task,
			} {
				encoded, err := json.Marshal(value)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), checkedDeliveryTestMarker, surface)
			}
		})
	}
}

func TestLegacyDeliveryUnchangedByReplyGate(t *testing.T) {
	s, db, adapter, event, task := newGatewayMessageFixture(t)
	content := "  <!channel> update\x00\nAuthorization: Bearer example-secret  "
	_, err := s.EnqueueTaskMessage(t.Context(), task.Namespace, task.Name, string(task.UID), "progress", content)
	require.NoError(t, err)
	updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) {
		b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
	})
	require.NoError(t, s.DeliverOnce(t.Context()))

	result := "@everyone " + strings.Repeat("legacy ", 600)
	require.NoError(t, db.SaveResult(t.Context(), task.Namespace, task.Name, []byte(result)))
	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, s.Client.Status().Update(t.Context(), task))
	require.NoError(t, s.ProjectTerminals(t.Context()))
	require.NoError(t, s.DeliverOnce(t.Context()))

	sends := adapter.Deliveries()
	require.Len(t, sends, 2)
	require.Equal(t, protocol.DeliveryKindMessage, sends[0].Kind)
	require.Equal(t, protocol.SanitizeMessage(content, 0), sends[0].Text)
	require.Empty(t, sends[0].Metadata)
	require.Equal(t, protocol.DeliveryKindFinal, sends[1].Kind)
	require.Equal(t, result, sends[1].Text)
	require.Equal(t, map[string]string{eventIDField: event.ID, "taskName": task.Name}, sends[1].Metadata)
}

func TestCheckedDeliveryRetriesTransientBindingRead(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	id := f.queue(t, protocol.DeliveryKindFinal)
	f.service.APIReader = checkedRouteReader{Reader: f.service.Client, observe: func(obj client.Object) error {
		if _, ok := obj.(*gatewayv1alpha1.GatewayBinding); ok {
			return context.DeadlineExceeded
		}
		return nil
	}}
	require.NoError(t, f.service.DeliverOnce(t.Context()))
	f.requireNotSent(t, id)
	row, err := f.db.GetGatewayDelivery(t.Context(), "default", id)
	require.NoError(t, err)
	require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
}

func TestCheckedSessionStartsFreshAfterPolicyChange(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	g := &gatewayv1alpha1.Gateway{}
	b := &gatewayv1alpha1.GatewayBinding{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "chat"}, g))
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "room"}, b))
	envelope, err := protocol.DecodeEvent(checkedDeliveryEventBody(t, "user-1"))
	require.NoError(t, err)
	name := func() string { v, err := deriveSessionName(g, b, envelope); require.NoError(t, err); return v }
	require.Equal(t, f.event.SessionName, name())
	b.Generation++
	require.NotEqual(t, f.event.SessionName, name())
	b.Generation--
	g.Generation++
	require.NotEqual(t, f.event.SessionName, name())
}

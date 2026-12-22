package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/replypolicy"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func attachLinkedRoom(t *testing.T, s *Service) *roomScopeFixture {
	t.Helper()
	f := newRoomScopeFixture()
	for _, object := range []client.Object{f.teammate, f.privateAgent, f.privateAccount} {
		object.SetNamespace("default")
		require.NoError(t, s.Client.Create(t.Context(), object))
	}
	agent := &corev1alpha1.Agent{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
	agent.Spec = linkedRoomAgent().Spec
	agent.Generation = 1
	require.NoError(t, s.Client.Update(t.Context(), agent))
	l := newRoomScopeLink()
	l.Namespace = "default"
	l.AgentName = agent.Name
	l.AgentUID = string(agent.UID)
	l.AgentGeneration = agent.Generation
	l.GatewayGeneration = 1
	l.BindingGeneration = 1
	updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) { g.Spec.ReplyGate = gatewayv1alpha1.GatewayReplyGateTeammateRoom })
	updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.ExplicitRepliesOnly = true })
	policy, err := replypolicy.Parse(map[string][]byte{"denied-terms": []byte("synthetic-denied"), "agent-configuration": []byte("public")})
	require.NoError(t, err)
	s.rooms = map[client.ObjectKey]*linkedRoom{{Namespace: l.Namespace, Name: l.GatewayName}: {link: l, policy: policy, scope: RoomScope{
		Reader: s.freshReader(), OwnerEnrolled: f.ownerEnrolled,
		Inspect: func(_ context.Context, namespace, uid string) (storagev1.TeammateClaim, error) {
			require.Equal(t, f.teammate.Namespace, namespace)
			require.Equal(t, string(f.teammate.UID), uid)
			return f.claim, nil
		},
	}}}
	return f
}

func replaceRoomResource(t *testing.T, s *Service, object client.Object) {
	t.Helper()
	require.NoError(t, s.Client.Delete(t.Context(), object))
	object.SetUID(roomScopeOther)
	object.SetResourceVersion("")
	require.NoError(t, s.Client.Create(t.Context(), object))
}

func TestRoomLinkAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Service, *roomScopeFixture)
	}{
		{"stop", func(_ *Service, f *roomScopeFixture) { f.claim.StopGeneration++ }},
		{"owner removed", func(_ *Service, f *roomScopeFixture) { f.enrolled = false }},
		{"wrong binding", func(s *Service, _ *roomScopeFixture) { s.roomFor("default", "chat").link.BindingName = "different" }},
		{"suspended", func(s *Service, f *roomScopeFixture) {
			f.teammate.Spec.Suspend = true
			require.NoError(t, s.Client.Update(t.Context(), f.teammate))
		}},
		{"private agent replaced", func(s *Service, f *roomScopeFixture) { replaceRoomResource(t, s, f.privateAgent) }},
		{"private account replaced", func(s *Service, f *roomScopeFixture) { replaceRoomResource(t, s, f.privateAccount) }},
		{"unchecked fallback", func(s *Service, _ *roomScopeFixture) {
			updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) {
				g.Spec.ReplyGate = ""
				g.Status.ObservedCapabilities.Capabilities.VerifiedAudience = false
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, adapter := newCheckedDeliveryService(t)
			f := attachLinkedRoom(t, s)
			tc.change(s, f)
			_, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, "user-1"))
			require.Error(t, err)
			require.Empty(t, adapter.Deliveries())
		})
	}
}

func TestRoomLinkDispatchAndDelivery(t *testing.T) {
	for _, phase := range []string{"queued", "pending", "active", "renewed"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			s, db, adapter := newCheckedDeliveryService(t)
			f := attachLinkedRoom(t, s)
			body := checkedDeliveryEventBody(t, "user-1")
			admit := func(body []byte) string {
				result, err := s.AdmitEvent(ctx, "default", "chat", "Bearer inbound-token", body)
				require.NoError(t, err)
				return result.EventID
			}
			id := admit(body)
			require.Equal(t, id, admit(body))
			if phase == "queued" {
				f.claim.StopGeneration++
			}
			require.NoError(t, s.DispatchOnce(ctx))
			e, err := db.GetGatewayEvent(ctx, "default", id)
			require.NoError(t, err)
			tasks := &corev1alpha1.TaskList{}
			require.NoError(t, s.Client.List(ctx, tasks))
			if phase == "queued" {
				require.Empty(t, tasks.Items)
				require.Empty(t, adapter.Deliveries())
				return
			}
			require.Len(t, tasks.Items, 1)
			if phase == "renewed" {
				f.claim.Generation++
				s.roomFor("default", "chat").link.ClaimGeneration = f.claim.Generation
				second := admit(bytes.ReplaceAll(body, []byte("checked-event"), []byte("another-event")))
				next, err := db.GetGatewayEvent(ctx, "default", second)
				require.NoError(t, err)
				require.NotEqual(t, e.SessionName, next.SessionName)
				return
			}
			task := &tasks.Items[0]
			task.Status.Phase = corev1alpha1.TaskPhaseRunning
			require.NoError(t, s.Client.Status().Update(ctx, task))
			fixture := checkedDeliveryFixture{service: s, db: db, adapter: adapter, event: e, task: task}
			delivery := fixture.queue(t, protocol.DeliveryKindMessage)
			if phase == "pending" {
				f.teammate.Spec.Suspend = true
				require.NoError(t, s.Client.Update(ctx, f.teammate))
			}
			require.NoError(t, s.DeliverOnce(ctx))
			if phase == "pending" {
				fixture.requireNotSent(t, delivery)
				return
			}
			require.Len(t, adapter.Deliveries(), 1)
		})
	}
}

func TestRoomStartAndSuppressedResult(t *testing.T) {
	s, db, adapter := newCheckedDeliveryService(t)
	change := attachStoredRoom(t, s, db)
	f := &checkedDeliveryFixture{service: s, db: db, adapter: adapter}
	startRoomTurn(t, f)
	ctx := t.Context()
	r := s.roomFor("default", "chat")
	require.True(t, IsRoomTask(f.task))
	require.NoError(t, s.ValidateRoomStart(ctx, f.task, r.link.AgentUID, r.link.AgentGeneration))
	require.Error(t, s.ValidateRoomStart(ctx, f.task, r.link.AgentUID, r.link.AgentGeneration+1))
	require.NoError(t, db.SaveResult(ctx, f.task.Namespace, f.task.Name, []byte("synthetic notes must stay private")))
	f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, s.Client.Status().Update(ctx, f.task))
	require.NoError(t, s.ProjectTerminals(ctx))
	require.ErrorIs(t, s.DeliverOnce(ctx), storagev1.ErrNotFound)
	require.Error(t, s.ValidateRoomStart(ctx, f.task, r.link.AgentUID, r.link.AgentGeneration))
	body := bytes.ReplaceAll(checkedDeliveryEventBody(t, "user-1"), []byte("checked-event"), []byte("second-event"))
	accepted, err := s.AdmitEvent(ctx, "default", "chat", "Bearer inbound-token", body)
	require.NoError(t, err)
	require.NotEqual(t, f.event.ID, accepted.EventID)
	require.NoError(t, s.DispatchOnce(ctx))
	second, err := db.GetGatewayEvent(ctx, "default", accepted.EventID)
	require.NoError(t, err)
	require.Equal(t, f.event.SessionName, second.SessionName)
	task := &corev1alpha1.Task{}
	require.NoError(t, s.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: second.TaskName}, task))
	require.NoError(t, s.ValidateRoomStart(ctx, task, r.link.AgentUID, r.link.AgentGeneration))
	change("suspend")
	require.Error(t, s.ValidateRoomStart(ctx, task, r.link.AgentUID, r.link.AgentGeneration))
	require.Empty(t, adapter.Deliveries())
}

func TestRoomRestartUsesOperatorPinsAndUpdatedReplyPolicy(t *testing.T) {
	ctx := t.Context()
	s, db, adapter := newCheckedDeliveryService(t)
	attachStoredRoom(t, s, db)
	room := s.roomFor("default", "chat")
	directory := t.TempDir()
	path := filepath.Join(directory, "links.json")
	data, err := json.Marshal([]RoomLink{room.link})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	initService := func() *Service {
		svc := NewService(s.Client, db, db, db, s.Config)
		svc.APIReader = s.APIReader
		svc.HTTPClient = s.HTTPClient
		return svc
	}
	raw := checkedDeliveryEventBody(t, "user-1")
	unlinked := initService()
	_, err = unlinked.AdmitEvent(ctx, "default", "chat", "Bearer inbound-token", raw)
	require.Error(t, err)
	require.Error(t, unlinked.ConfigureRooms(path, directory, room.scope))
	writeRule := func(name, value string) {
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), []byte(value), 0600))
	}
	writeRule("agent-configuration", "public")
	writeRule("identifier-patterns", "test-person-[0-9]+")
	writeRule("denied-terms", "synthetic-denied")
	for name, valid := range map[string]string{
		"agent-configuration": "public", "identifier-patterns": "test-person-[0-9]+", "denied-terms": "synthetic-denied",
	} {
		writeRule(name, "  \n")
		require.Error(t, initService().ConfigureRooms(path, directory, room.scope))
		writeRule(name, valid)
	}
	writeRule("agent-configuration", "private")
	require.Error(t, initService().ConfigureRooms(path, directory, room.scope))
	writeRule("agent-configuration", "public")
	s = initService()
	require.NoError(t, s.ConfigureRooms(path, directory, room.scope))
	f := &checkedDeliveryFixture{service: s, db: db, adapter: adapter}
	startRoomTurn(t, f)
	require.Equal(t, room.link.digest(), f.event.RoomLinkDigest)
	before := gatewayMessageCounterValue(t, gatewayRoomRefusalsTotal)
	for _, text := range []string{"A SYNTHETIC-DENIED term", "test-person-123"} {
		_, err = s.EnqueueTaskMessage(ctx, "default", f.task.Name, string(f.task.UID), "blocked", text)
		require.Error(t, err)
	}
	require.Equal(t, before+2, gatewayMessageCounterValue(t, gatewayRoomRefusalsTotal))
	require.ErrorIs(t, s.DeliverOnce(ctx), storagev1.ErrNotFound)
	id := f.queue(t, protocol.DeliveryKindMessage)
	writeRule("denied-terms", "checked update")
	f.service = initService()
	require.NoError(t, f.service.ConfigureRooms(path, directory, room.scope))
	require.NoError(t, f.service.DeliverOnce(ctx))
	f.requireNotSent(t, id)
}

func TestRoomBindingReadyWithoutGatewayService(t *testing.T) {
	var service *Service
	gateway := &gatewayv1alpha1.Gateway{}
	if !service.RoomBindingReady(t.Context(), gateway, nil, nil) {
		t.Fatal("legacy gateway requires no room service")
	}
	gateway.Spec.ReplyGate = gatewayv1alpha1.GatewayReplyGateTeammateRoom
	if service.RoomBindingReady(t.Context(), gateway, nil, nil) {
		t.Fatal("room gateway without service was ready")
	}
}

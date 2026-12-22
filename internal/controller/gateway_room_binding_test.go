package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gv "github.com/orka-agents/orka/api/gateway/v1alpha1"
	core "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	gw "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	storage "github.com/orka-agents/orka/pkg/storage/v1"
)

type roomTaskCreator struct{ client.Client }

func (c roomTaskCreator) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if task, ok := obj.(*core.Task); ok {
		task.UID = "synthetic-room-task"
		task.Generation = 1
	}
	return c.Client.Create(ctx, obj, opts...)
}

func createRoomTestIdentities(t *testing.T, kube client.Client, teammate *core.Teammate) {
	t.Helper()
	meta := func(name string, uid types.UID) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: teammate.Namespace, UID: uid, Annotations: map[string]string{core.TeammateOnlyAnnotation: core.TeammateOnlyAnnotationValue}}
	}
	require.NoError(t, kube.Create(t.Context(), &core.Agent{ObjectMeta: meta(teammate.Spec.AgentRef.Name, "private-agent")}))
	require.NoError(t, kube.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: meta(teammate.Spec.ServiceAccountName, "private-account")}))
}

func TestGatewayRoomFreezesOnlyDeliberateReply(t *testing.T) {
	ctx := t.Context()
	ns := bindingTestNamespace()
	r, db := newBindingTestReconciler(t, ns)
	r.ACPRuntimeImages.Claude = r.ACPRuntimeImages.Codex
	require.NoError(t, gv.AddToScheme(r.Scheme))
	meta := func(name string) metav1.ObjectMeta {
		m := metav1.ObjectMeta{Name: name, Namespace: ns.Name, Generation: 1}
		m.UID = ns.UID + "-" + types.UID(name)
		return m
	}
	a := &core.Agent{ObjectMeta: meta("assistant"),
		Spec: core.AgentSpec{Runtime: &core.AgentCLIRuntime{ContractVersion: new(core.AgentRuntimeContractHarnessV2)}}}
	a.Spec.Model = &core.ModelConfig{Name: acpTestModel}
	restrictToRoomRuntime(&core.Task{}, a)
	tm := &core.Teammate{ObjectMeta: meta("installation"),
		Spec: core.TeammateSpec{
			Owner:              core.TeammateOwner{Issuer: "https://login.example.org", Subject: "owner"},
			AgentRef:           core.TeammateAgentReference{Name: "private-assistant"},
			ServiceAccountName: "private-account",
		}}
	class := &gv.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "room-class", Generation: 1},
		Spec:   gv.GatewayClassSpec{ContractVersion: protocol.Version, Category: gv.GatewayCategoryChat},
		Status: gv.GatewayClassStatus{Accepted: true, ObservedGeneration: 1}}
	g := &gv.Gateway{ObjectMeta: meta("chat"),
		Spec: gv.GatewaySpec{GatewayClassName: class.Name, ReplyGate: gv.GatewayReplyGateTeammateRoom,
			Adapter:         gv.GatewayAdapterLocation{Endpoint: "https://gateway.example.org"},
			InboundAuthRef:  gv.GatewayBearerAuthReference{Name: "inbound", Key: "token"},
			OutboundAuthRef: gv.GatewayBearerAuthReference{Name: "outbound", Key: "token"}},
		Status: gv.GatewayStatus{Ready: true, Connected: true, Accepted: true, ResolvedRefs: true, ObservedGeneration: 1,
			ObservedCapabilities: &gv.GatewayObservedCapabilities{
				ContractVersion: protocol.Version,
				Capabilities: gv.GatewayCapabilities{InboundText: true, OutboundText: true, InterimDelivery: true, Threads: true,
					SenderIdentity: true, IdempotentDelivery: true, VerifiedAudience: true},
			}}}
	b := &gv.GatewayBinding{ObjectMeta: meta("room"),
		Spec: gv.GatewayBindingSpec{
			ExplicitRepliesOnly: true, GatewayRef: gv.GatewayBindingReference{Name: g.Name},
			AgentRef:     gv.GatewayBindingReference{Name: a.Name},
			Match:        gv.GatewayBindingMatch{AccountID: "account", ContextID: "room"},
			SenderPolicy: gv.GatewaySenderPolicy{Mode: gv.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"sender"}},
			Session:      gv.GatewaySessionSpec{Mode: gv.GatewaySessionThread},
		},
		Status: gv.GatewayBindingStatus{Ready: true, Programmed: true, Accepted: true, ResolvedRefs: true, ObservedGeneration: 1}}
	in := &corev1.Secret{ObjectMeta: meta("inbound"), Data: map[string][]byte{"token": []byte("synthetic-test")}}
	in.Labels = map[string]string{gw.GatewayInboundAuthLabel: gw.GatewayAuthEnabledValue, gw.GatewayAuthNameLabel: g.Name}
	in.Annotations = map[string]string{gw.GatewayAuthNameAnnotation: g.Name}
	require.NoError(t, r.Create(ctx, in))
	g.Status.ObservedInboundAuthRefVersion = in.ResourceVersion
	createRoomTestIdentities(t, r.Client, tm)
	for _, obj := range []client.Object{class, g, b, a, tm} {
		require.NoError(t, r.Create(ctx, obj))
	}
	service := gw.NewService(roomTaskCreator{r.Client}, db, db, db, gw.DefaultConfig())
	r.GatewayService = service
	room := gw.RoomLink{Namespace: ns.Name, GatewayName: g.Name, GatewayUID: string(g.UID), GatewayGeneration: 1,
		AgentName: a.Name,
		AgentUID:  string(a.UID), AgentGeneration: 1,
		TeammateName: tm.Name, TeammateUID: string(tm.UID), TeammateGeneration: 1,
		BindingName: b.Name, BindingUID: string(b.UID), BindingGeneration: 1,
		ClaimGeneration: 1, StopGeneration: 1}
	dir := t.TempDir()
	pins, err := json.Marshal([]gw.RoomLink{room})
	require.NoError(t, err)
	for name, text := range map[string]string{"links": string(pins), "agent-configuration": "public", "denied-terms": "private-note", "identifier-patterns": "person-[0-9]+"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0600))
	}
	claim := storage.TeammateClaim{UID: room.TeammateUID, State: "Held", Generation: 1, StopGeneration: 1,
		AgentUID: "private-agent", ServiceAccountUID: "private-account"}
	require.NoError(t, service.ConfigureRooms(filepath.Join(dir, "links"), dir, gw.RoomScope{
		Reader: r.Client, OwnerEnrolled: func(string, string) bool { return true },
		Inspect: func(context.Context, string, string) (storage.TeammateClaim, error) { return claim, nil },
	}))
	body, err := json.Marshal(protocol.EventEnvelope{ProtocolVersion: protocol.Version, ExternalEventID: "test-event", EventType: protocol.EventTypeText,
		AccountID: "account", ContextID: "room", ThreadID: "thread",
		Sender: protocol.Sender{ID: "sender"}, Text: "hello", ReplyTarget: "room"})
	require.NoError(t, err)
	accepted, err := service.AdmitEvent(ctx, ns.Name, g.Name, "Bearer synthetic-test", body)
	require.NoError(t, err)
	require.Equal(t, "accepted", accepted.Status)
	require.NoError(t, service.DispatchOnce(ctx))
	event, err := db.GetGatewayEvent(ctx, ns.Name, accepted.EventID)
	require.NoError(t, err)
	task := &core.Task{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: event.TaskName}, task))
	candidate, err := r.resolveAgentExecutionCandidate(ctx, task, a)
	require.NoError(t, err)
	snap, err := decodeAgentExecutionSnapshot(candidate.snapshotBody)
	require.NoError(t, err)
	require.True(t, snap.Room)
	require.Nil(t, snap.Teammate)
	require.Equal(t, []string{aitools.GatewayReplyToolName}, snap.MCPConfiguration.ToolPolicy.AllowedToolNames)
	require.False(t, snap.MCPConfiguration.ToolPolicy.AllowBash)
	claim.StopGeneration++
	_, err = r.resolveAgentExecutionCandidate(ctx, task, a)
	require.Error(t, err)
}

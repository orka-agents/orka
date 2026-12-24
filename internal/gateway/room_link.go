package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/orka-agents/orka/internal/replypolicy"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

type RoomLink struct {
	Namespace, GatewayName, GatewayUID, BindingName, BindingUID               string
	TeammateName, TeammateUID, AgentName, AgentUID                            string
	GatewayGeneration, BindingGeneration, AgentGeneration, TeammateGeneration int64
	ClaimGeneration, StopGeneration                                           int64
}

type linkedRoom struct {
	policy *replypolicy.Policy
	link   RoomLink
	scope  RoomScope
}

func isRoomGateway(g *gatewayv1alpha1.Gateway) bool {
	return g != nil && g.Spec.ReplyGate == gatewayv1alpha1.GatewayReplyGateTeammateRoom
}

func (l RoomLink) digest() string {
	data, _ := json.Marshal(l)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func (s *Service) ConfigureRooms(path, policyPath string, scope RoomScope) error {
	policy, err := loadRoomPolicy(policyPath)
	if err != nil {
		return err
	}
	links, err := LoadRoomLinks(path)
	if err != nil {
		return err
	}
	if len(links) == 0 || scope.Reader == nil || scope.Inspect == nil || scope.OwnerEnrolled == nil || !s.Config.Enabled || s.Config.InterimMessagesPerTask < 1 {
		return errors.New("room links require enabled gateways, interim delivery and teammate ownership")
	}
	rooms := make(map[client.ObjectKey]*linkedRoom, len(links))
	for _, l := range links {
		rooms[client.ObjectKey{Namespace: l.Namespace, Name: l.GatewayName}] = &linkedRoom{link: l, scope: scope, policy: policy}
	}
	s.rooms = rooms
	return nil
}

func (s *Service) roomFor(ns, name string) *linkedRoom {
	if s == nil {
		return nil
	}
	return s.rooms[client.ObjectKey{Namespace: ns, Name: name}]
}

func (s *Service) acceptsChatGateway(g *gatewayv1alpha1.Gateway) bool {
	if !compatibleChatGateway(g) {
		return false
	}
	r := s.roomFor(g.Namespace, g.Name)
	if r == nil {
		return !isRoomGateway(g)
	}
	return isRoomGateway(g) && string(g.UID) == r.link.GatewayUID && g.Generation == r.link.GatewayGeneration
}

func (s *Service) roomSessionName(g *gatewayv1alpha1.Gateway, b *gatewayv1alpha1.GatewayBinding, e *protocol.EventEnvelope) (string, error) {
	base, err := deriveSessionName(g, b, e)
	if err != nil || !isRoomGateway(g) {
		return base, err
	}
	r := s.roomFor(g.Namespace, g.Name)
	if r == nil {
		return "", errRoomScopeRefused
	}
	return stableID(strings.TrimSuffix(store.GatewayRoomSessionPrefix, "-"), base, r.link.digest()), nil
}

func (s *Service) RoomBindingReady(ctx context.Context, g *gatewayv1alpha1.Gateway, b *gatewayv1alpha1.GatewayBinding, a *corev1alpha1.Agent) bool {
	if !isRoomGateway(g) {
		return s.roomFor(g.Namespace, g.Name) == nil
	}
	if !s.acceptsChatGateway(g) || g.Status.ObservedCapabilities == nil || !g.Status.ObservedCapabilities.Capabilities.InterimDelivery || validateRoomAgent(a, b) != nil {
		return false
	}
	r := s.roomFor(g.Namespace, g.Name)
	return r.link.BindingName == b.Name && r.link.AgentName == a.Name && r.scope.Validate(ctx, r.link) == nil
}

func (s *Service) validateRoom(ctx context.Context, g *gatewayv1alpha1.Gateway, b *gatewayv1alpha1.GatewayBinding, e *store.GatewayEvent) error {
	r := s.roomFor(g.Namespace, g.Name)
	if r == nil && !isRoomGateway(g) && e.RoomLinkDigest == "" {
		return nil
	}
	if r == nil || !s.acceptsChatGateway(g) || !e.ExplicitRepliesOnly || !b.Spec.ExplicitRepliesOnly || g.Status.ObservedCapabilities == nil || !g.Status.ObservedCapabilities.Capabilities.InterimDelivery {
		return errRoomScopeRefused
	}
	l := r.link
	if e.RoomLinkDigest != l.digest() || b.Name != l.BindingName || string(b.UID) != l.BindingUID || b.Generation != l.BindingGeneration || e.AgentName != l.AgentName || e.AgentUID != l.AgentUID {
		return errRoomScopeRefused
	}
	if err := r.scope.Validate(ctx, l); err != nil {
		return err
	}
	a := &corev1alpha1.Agent{}
	if err := r.scope.readPinned(ctx, l.Namespace, l.AgentName, l.AgentUID, l.AgentGeneration, a); err != nil {
		return err
	}
	if validateRoomAgent(a, b) != nil {
		return errRoomScopeRefused
	}
	return nil
}

func IsRoomTask(task *corev1alpha1.Task) bool {
	return task != nil && task.Spec.SessionRef != nil && strings.HasPrefix(task.Spec.SessionRef.Name, store.GatewayRoomSessionPrefix)
}

func (s *Service) ValidateRoomStart(ctx context.Context, task *corev1alpha1.Task, agentUID string, agentGeneration int64) error {
	if !IsRoomTask(task) {
		return nil
	}
	if s == nil || !s.Config.Enabled || s.EventStore == nil || s.freshReader() == nil || task.Spec.Type != corev1alpha1.TaskTypeAgent || task.UID == "" {
		return errRoomScopeRefused
	}
	e, err := s.EventStore.GetGatewayEventForTask(ctx, task.Namespace, task.Name, string(task.UID))
	if err != nil {
		return errRoomScopeUnavailable
	}
	if e == nil || e.RoomLinkDigest == "" || !activeReplyOriginEvent(task, e) {
		return errRoomScopeRefused
	}
	r := s.roomFor(e.Namespace, e.GatewayName)
	if r == nil || agentUID != r.link.AgentUID || agentGeneration != r.link.AgentGeneration {
		return errRoomScopeRefused
	}
	if err := s.validateRoomEvent(ctx, e); err != nil {
		return err
	}
	live := &corev1alpha1.Task{}
	if err := s.freshReader().Get(ctx, client.ObjectKeyFromObject(task), live); err != nil {
		return errRoomScopeUnavailable
	}
	if !roomTaskRunning(live) || !activeReplyOriginEvent(live, e) {
		return errRoomScopeRefused
	}
	return nil
}

func (s *Service) allowsRoomReply(g *gatewayv1alpha1.Gateway, raw, posted string) bool {
	if !isRoomGateway(g) {
		return true
	}
	room := s.roomFor(g.Namespace, g.Name)
	return room != nil && room.policy.AllowsRoomReply(raw, posted)
}

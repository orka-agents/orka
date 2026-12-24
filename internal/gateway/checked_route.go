package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

const (
	checkedBindingDenied = "checked gateway requires an explicit account and context, an allowlist of senders, and a thread, thread-sender or ephemeral session"
	checkedAgentDenied   = "bound agent is not available for gateway chat"

	checkedSessionMismatch = "gateway session does not match the checked route"
)

func CheckedBindingRejection(g *gatewayv1alpha1.Gateway, binding *gatewayv1alpha1.GatewayBinding, agent *corev1alpha1.Agent) string {
	switch {
	case !checkedGateway(g):
		return ""
	case !checkedBindingAllowed(binding):
		return checkedBindingDenied
	case !checkedAgentAllowed(agent):
		return checkedAgentDenied
	default:
		return ""
	}
}

func checkedAgentAllowed(agent *corev1alpha1.Agent) bool {
	if agent == nil || !agent.DeletionTimestamp.IsZero() {
		return false
	}
	_, dedicated := agent.Annotations[corev1alpha1.TeammateOnlyAnnotation]
	return !dedicated
}

func checkedGateway(g *gatewayv1alpha1.Gateway) bool {
	return g != nil && (g.Spec.ReplyGate == gatewayv1alpha1.GatewayReplyGateChecked || isRoomGateway(g))
}

func verifiedAudience(g *gatewayv1alpha1.Gateway) bool {
	return g != nil && g.Status.ObservedCapabilities != nil && g.Status.ObservedCapabilities.Capabilities.VerifiedAudience
}

func checkedBindingAllowed(binding *gatewayv1alpha1.GatewayBinding) bool {
	if binding == nil {
		return false
	}
	match := binding.Spec.Match
	return explicitRouteIdentity(match.AccountID) && explicitRouteIdentity(match.ContextID) &&
		checkedSenderPolicyAllowed(match.SenderID, binding.Spec.SenderPolicy) &&
		checkedSessionModeAllowed(binding.Spec.Session.Mode)
}

func explicitRouteIdentity(value string) bool {
	return value != "" && value == strings.TrimSpace(value)
}

func checkedSenderPolicyAllowed(matchSenderID string, policy gatewayv1alpha1.GatewaySenderPolicy) bool {
	if policy.Mode != "" && policy.Mode != gatewayv1alpha1.GatewaySenderPolicyAllowlist {
		return false
	}
	if matchSenderID != "" && !explicitRouteIdentity(matchSenderID) {
		return false
	}
	if len(policy.AllowedSenderIDs) == 0 {
		return matchSenderID != ""
	}
	return !slices.ContainsFunc(policy.AllowedSenderIDs, func(senderID string) bool {
		return !explicitRouteIdentity(senderID)
	})
}

func checkedSessionModeAllowed(mode gatewayv1alpha1.GatewaySessionMode) bool {
	return mode == gatewayv1alpha1.GatewaySessionThread ||
		mode == gatewayv1alpha1.GatewaySessionThreadSender ||
		mode == gatewayv1alpha1.GatewaySessionEphemeral
}

func (s *Service) validateCheckedRoute(ctx context.Context, g *gatewayv1alpha1.Gateway, event *store.GatewayEvent) error {
	if s == nil || s.freshReader() == nil {
		return checkedRouteUnavailable("checked gateway route is unavailable")
	}
	if !checkedGateway(g) {
		return checkedRouteConflict("gateway does not require checked replies")
	}
	if !checkedEventComplete(event) {
		return checkedRouteConflict("gateway event has no complete checked route")
	}
	if g.Namespace != event.Namespace || g.Name != event.GatewayName ||
		string(g.UID) != event.GatewayUID || g.Generation != event.GatewayGeneration {
		return checkedRouteConflict("gateway event belongs to a different gateway")
	}
	object, err := s.liveCheckedGateway(ctx, event)
	if err != nil {
		return err
	}
	binding, err := s.liveCheckedBinding(ctx, event)
	if err != nil {
		return err
	}
	if err := s.validateCheckedAgent(ctx, event); err != nil {
		return err
	}
	if err := s.validateRoom(ctx, object, binding, event); err != nil {
		return err
	}
	sessionName, err := s.roomSessionName(object, binding, &protocol.EventEnvelope{
		ExternalEventID: event.ExternalEventID, AccountID: event.AccountID, ContextID: event.ContextID,
		ThreadID: event.ThreadID, Sender: protocol.Sender{ID: event.SenderID},
	})
	if err != nil {
		return checkedRouteConflict(checkedSessionMismatch)
	}
	return s.validateCheckedSession(ctx, event, sessionName)
}

func (s *Service) validateCheckedSession(ctx context.Context, event *store.GatewayEvent, routeName string) error {
	for name := routeName; name != event.SessionName; {
		if s.SessionCleanupCompletions == nil {
			return checkedRouteConflict(checkedSessionMismatch)
		}
		completion, err := s.SessionCleanupCompletions.GetSessionCleanupCompletion(ctx, event.Namespace, name)
		if errors.Is(err, store.ErrNotFound) {
			return checkedRouteConflict(checkedSessionMismatch)
		}
		if err != nil {
			return checkedRouteUnavailable("gateway session history is unavailable")
		}
		operationID, operationDigest := store.GatewaySessionCleanupOperation(
			event.Namespace, name, completion.SessionUID, event.GatewayUID, event.BindingUID,
		)
		if completion.OperationID != operationID || completion.OperationDigest != operationDigest {
			return checkedRouteConflict(checkedSessionMismatch)
		}
		name = store.GatewaySessionSuccessorName(event.Namespace, routeName, completion.OperationDigest)
	}
	return nil
}

func checkedEventComplete(event *store.GatewayEvent) bool {
	return event != nil && event.GatewayGeneration > 0 && event.BindingGeneration > 0 &&
		!slices.Contains([]string{
			event.Namespace, event.NamespaceUID, event.GatewayName, event.GatewayUID,
			event.BindingName, event.BindingUID, event.AgentName, event.AgentUID,
			event.ExternalEventID, event.AccountID, event.ContextID, event.SenderID, event.SessionName,
		}, "")
}

func (s *Service) liveCheckedGateway(ctx context.Context, event *store.GatewayEvent) (*gatewayv1alpha1.Gateway, error) {
	object, err := s.liveMessageGatewayIdentity(ctx, event)
	if err != nil {
		return nil, err
	}
	if !checkedGateway(object) {
		return nil, checkedRouteConflict("gateway does not require checked replies")
	}
	if !object.Status.Ready || object.Status.ObservedGeneration != object.Generation {
		return nil, checkedRouteUnavailable("gateway is not ready for checked replies")
	}
	if !verifiedAudience(object) || object.Status.ObservedCapabilities.ContractVersion != protocol.Version {
		return nil, checkedRouteUnavailable("gateway adapter has not verified its audience support")
	}
	return object, nil
}

func (s *Service) liveCheckedBinding(ctx context.Context, event *store.GatewayEvent) (*gatewayv1alpha1.GatewayBinding, error) {
	binding := &gatewayv1alpha1.GatewayBinding{}
	if err := s.freshReader().Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.BindingName}, binding); err != nil {
		return nil, messageIdentityReadError(err)
	}
	if string(binding.UID) != event.BindingUID || binding.Generation != event.BindingGeneration || !binding.DeletionTimestamp.IsZero() {
		return nil, checkedRouteConflict("gateway binding identity is no longer active")
	}
	if !checkedBindingAllowed(binding) {
		return nil, checkedRouteConflict("gateway binding does not permit checked replies")
	}
	if !senderAllowed(binding, event.SenderID) {
		return nil, &HTTPError{Code: http.StatusForbidden, Message: "sender is not authorized for this checked route"}
	}
	if !bindingIdentityMatchesAdmittedEvent(binding, event) {
		return nil, checkedRouteConflict("gateway binding does not match this event")
	}
	if !binding.Status.Ready || binding.Status.ObservedGeneration != binding.Generation {
		return nil, checkedRouteUnavailable("gateway binding is not ready for checked replies")
	}
	return binding, nil
}

func (s *Service) validateCheckedAgent(ctx context.Context, event *store.GatewayEvent) error {
	agent := &corev1alpha1.Agent{}
	if err := s.freshReader().Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.AgentName}, agent); err != nil {
		return messageIdentityReadError(err)
	}
	if string(agent.UID) != event.AgentUID || !agent.DeletionTimestamp.IsZero() {
		return checkedRouteConflict("bound agent identity is no longer active")
	}
	if !checkedAgentAllowed(agent) {
		return checkedRouteConflict(checkedAgentDenied)
	}
	return nil
}

func checkedRouteConflict(message string) error {
	return &HTTPError{Code: http.StatusConflict, Message: message}
}

func checkedRouteUnavailable(message string) error {
	return &HTTPError{Code: http.StatusServiceUnavailable, Message: message}
}

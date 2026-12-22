package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

const (
	replyGateKey   = protocol.ReplyGateMetadataKey
	replyGateStamp = protocol.ReplyGateCheckedV1
	heldReply      = "The response could not be shared in this conversation."
	replyDenied    = "Gateway reply checks failed"
)

func compatibleChatGateway(g *gatewayv1alpha1.Gateway) bool {
	if g == nil || (g.Spec.ReplyGate != "" && !checkedGateway(g)) {
		return false
	}
	return checkedGateway(g) == verifiedAudience(g)
}

func (s *Service) checkedProjection(ctx context.Context, event *store.GatewayEvent) (bool, error) {
	g := &gatewayv1alpha1.Gateway{}
	reader := s.freshReader()
	if reader == nil {
		return true, nil
	}
	err := reader.Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.GatewayName}, g)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Gateway for reply checks: %w", err)
	}
	return !s.acceptsChatGateway(g) || checkedGateway(g) || string(g.UID) != event.GatewayUID || g.Generation != event.GatewayGeneration, nil
}

func (s *Service) checkedMessageError(ctx context.Context, g *gatewayv1alpha1.Gateway, event *store.GatewayEvent, raw, text string) error {
	if err := messageGatewayAdmissionError(g); err != nil {
		return err
	}
	if !s.acceptsChatGateway(g) {
		return &HTTPError{Code: http.StatusConflict, Message: replyDenied}
	}
	if !checkedGateway(g) {
		return nil
	}
	if !s.allowsRoomReply(g, raw, text) || !checkedReplyAllowed(raw) || !checkedReplyAllowed(text) {
		if isRoomGateway(g) {
			gatewayRoomRefusalsTotal.Inc()
		}
		return &HTTPError{Code: http.StatusBadRequest, Message: replyDenied}
	}
	if err := s.validateCheckedRoute(ctx, g, event); err != nil {
		if checkedRouteTemporary(err) {
			return checkedRouteUnavailable(replyDenied)
		}
		return &HTTPError{Code: http.StatusForbidden, Message: replyDenied}
	}
	return nil
}

func checkedRouteTemporary(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.Code == http.StatusServiceUnavailable
}

func (s *Service) checkChatDelivery(ctx context.Context, g *gatewayv1alpha1.Gateway, d *store.GatewayDelivery) error {
	if !s.acceptsChatGateway(g) {
		return checkedRouteConflict(replyDenied)
	}
	if !checkedGateway(g) {
		return nil
	}
	if s.EventStore == nil || !s.allowsRoomReply(g, d.Text, d.Text) || (isRoomGateway(g) && d.Kind == protocol.DeliveryKindFinal) || !checkedReplyAllowed(d.Text) || d.ReplyTarget == "" || d.ThreadID == "" {
		return checkedRouteConflict(replyDenied)
	}
	e, err := s.EventStore.GetGatewayEvent(ctx, d.Namespace, d.EventID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return checkedRouteUnavailable(replyDenied)
	}
	if err != nil || e == nil || e.ID != d.EventID || e.NamespaceUID != d.NamespaceUID || e.GatewayName != d.GatewayName ||
		e.BindingName != d.BindingName || e.AccountID != d.AccountID || e.ContextID != d.ContextID ||
		e.ThreadID != d.ThreadID || e.ReplyTarget != d.ReplyTarget || e.SessionName != d.SessionName ||
		e.EventType != protocol.EventTypeText || (d.TaskName != "" && e.TaskName != d.TaskName) {
		return checkedRouteConflict(replyDenied)
	}
	return s.validateCheckedRoute(ctx, g, e)
}

func stampChatDelivery(g *gatewayv1alpha1.Gateway, request *protocol.DeliveryRequest) {
	delete(request.Metadata, replyGateKey)
	if !checkedGateway(g) {
		return
	}
	if request.Metadata == nil {
		request.Metadata = map[string]string{}
	}
	request.Metadata[replyGateKey] = replyGateStamp
}

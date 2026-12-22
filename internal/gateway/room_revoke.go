package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	orkalabels "github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

const roomTaskCancelMessage = "cancelled by gateway"

var errRoomRevocationUnavailable = checkedRouteUnavailable("room task revocation cannot be completed")

func (s *Service) reconcileRoomRevocation(ctx context.Context, event *store.GatewayEvent) (bool, error) {
	if s == nil || event == nil || event.RoomLinkDigest == "" || event.State != store.GatewayEventTaskCreated || event.ID == "" || event.TaskName == "" || event.TaskUID == "" {
		return false, nil
	}
	if r := s.roomFor(event.Namespace, event.GatewayName); r != nil && event.RoomLinkDigest == r.link.digest() && !roomEventLinked(r.link, event) {
		return false, nil
	}
	if s.Client == nil {
		return false, errRoomRevocationUnavailable
	}
	task, err := s.cancellableRoomTask(ctx, event)
	if err != nil || task == nil {
		return false, err
	}
	revoked, err := s.roomRevoked(ctx, event)
	if err != nil || !revoked {
		return false, err
	}
	return s.cancelRoomTask(ctx, event)
}

func roomEventLinked(link RoomLink, event *store.GatewayEvent) bool {
	return event != nil && event.State == store.GatewayEventTaskCreated &&
		event.ID != "" && event.TaskName != "" && event.TaskUID != "" &&
		event.Namespace == link.Namespace && event.GatewayName == link.GatewayName && event.GatewayUID == link.GatewayUID &&
		event.BindingName == link.BindingName && event.BindingUID == link.BindingUID
}

func (s *Service) roomRevoked(ctx context.Context, event *store.GatewayEvent) (bool, error) {
	r := s.roomFor(event.Namespace, event.GatewayName)
	if r != nil && event.RoomLinkDigest != r.link.digest() {
		return r.otherLinkRevoked(ctx, event.RoomLinkDigest)
	}
	err := s.validateRoomEvent(ctx, event)
	if err == nil {
		return false, nil
	}
	if r == nil || roomRouteRefused(err) || roomRouteRefused(r.scope.Validate(ctx, r.link)) {
		return true, nil
	}
	return false, errRoomRevocationUnavailable
}

func (r *linkedRoom) otherLinkRevoked(ctx context.Context, digest string) (bool, error) {
	live, err := r.scope.liveLink(ctx, r.link)
	if err == nil {
		if live.digest() != digest {
			return true, nil
		}
		err = r.scope.Validate(ctx, live)
	}
	if err == nil {
		return false, nil
	}
	if roomRouteRefused(err) {
		return true, nil
	}
	return false, errRoomRevocationUnavailable
}

func (s RoomScope) liveLink(ctx context.Context, link RoomLink) (RoomLink, error) {
	if s.Reader == nil || s.Inspect == nil {
		return RoomLink{}, errRoomScopeUnavailable
	}
	for _, pin := range []struct {
		object     client.Object
		name       string
		uid        *string
		generation *int64
	}{
		{&gatewayv1alpha1.Gateway{}, link.GatewayName, &link.GatewayUID, &link.GatewayGeneration},
		{&gatewayv1alpha1.GatewayBinding{}, link.BindingName, &link.BindingUID, &link.BindingGeneration},
		{&corev1alpha1.Agent{}, link.AgentName, &link.AgentUID, &link.AgentGeneration},
		{&corev1alpha1.Teammate{}, link.TeammateName, &link.TeammateUID, &link.TeammateGeneration},
	} {
		if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: link.Namespace, Name: pin.name}, pin.object); err != nil {
			if apierrors.IsNotFound(err) {
				return RoomLink{}, errRoomScopeRefused
			}
			return RoomLink{}, errRoomScopeUnavailable
		}
		*pin.uid, *pin.generation = string(pin.object.GetUID()), pin.object.GetGeneration()
	}
	claim, err := s.Inspect(ctx, link.Namespace, link.TeammateUID)
	if ctx.Err() != nil {
		return RoomLink{}, errRoomScopeUnavailable
	}
	if errors.Is(err, store.ErrNotFound) {
		return RoomLink{}, errRoomScopeRefused
	}
	if err != nil {
		return RoomLink{}, errRoomScopeUnavailable
	}
	link.ClaimGeneration, link.StopGeneration = claim.Generation, claim.StopGeneration
	return link, nil
}

func (s *Service) validateRoomEvent(ctx context.Context, event *store.GatewayEvent) error {
	object, err := s.liveMessageGatewayIdentity(ctx, event)
	if err != nil {
		return err
	}
	return s.validateCheckedRoute(ctx, object, event)
}

func roomRouteRefused(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && (httpErr.Code == http.StatusConflict || httpErr.Code == http.StatusForbidden)
}

func (s *Service) cancelRoomTask(ctx context.Context, event *store.GatewayEvent) (bool, error) {
	requested := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		task, err := s.cancellableRoomTask(ctx, event)
		if err != nil || task == nil {
			return err
		}
		base := task.DeepCopy()
		task.Annotations[orkalabels.AnnotationCancelRequested] = roomTaskCancelMessage
		if err := s.Client.Patch(ctx, task, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return client.IgnoreNotFound(err)
		}
		requested = true
		return nil
	})
	if err != nil {
		return false, errRoomRevocationUnavailable
	}
	return requested, nil
}

func (s *Service) cancellableRoomTask(ctx context.Context, event *store.GatewayEvent) (*corev1alpha1.Task, error) {
	task := &corev1alpha1.Task{}
	if err := s.freshReader().Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.TaskName}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errRoomRevocationUnavailable
	}
	if string(task.UID) != event.TaskUID || !gatewayTaskCorrelatesWithEvent(task, event) || !roomTaskRunning(task) {
		return nil, nil
	}
	return task, nil
}

func roomTaskRunning(task *corev1alpha1.Task) bool {
	if _, requested := task.Annotations[orkalabels.AnnotationCancelRequested]; requested {
		return false
	}
	if !task.DeletionTimestamp.IsZero() || task.Status.ExecutionOutcome != nil || strings.TrimSpace(task.Spec.Schedule) != "" {
		return false
	}
	phase := task.Status.Phase
	return phase == "" || phase == corev1alpha1.TaskPhasePending || phase == corev1alpha1.TaskPhaseRunning
}

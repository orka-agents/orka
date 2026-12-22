package gateway

import (
	"context"
	"errors"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const roomScopeClaimHeld = "Held"

var (
	errRoomScopeRefused     = checkedRouteConflict("teammate room link is no longer valid")
	errRoomScopeUnavailable = checkedRouteUnavailable("teammate room link cannot be verified")
)

type RoomScope struct {
	Reader        client.Reader
	Inspect       func(context.Context, string, string) (storagev1.TeammateClaim, error)
	OwnerEnrolled func(string, string) bool
}

func (s RoomScope) Validate(ctx context.Context, link RoomLink) error {
	if s.Reader == nil || s.Inspect == nil || s.OwnerEnrolled == nil {
		return errRoomScopeUnavailable
	}
	if !roomLinkComplete(link) {
		return errRoomScopeRefused
	}
	before, err := s.observe(ctx, link)
	if err != nil {
		return err
	}
	after, err := s.observe(ctx, link)
	if err != nil {
		return err
	}
	if before.AgentUID != after.AgentUID || before.ServiceAccountUID != after.ServiceAccountUID {
		return errRoomScopeRefused
	}
	return nil
}

func roomLinkComplete(link RoomLink) bool {
	return !slices.ContainsFunc([]string{
		link.Namespace, link.GatewayName, link.GatewayUID, link.BindingName, link.BindingUID,
		link.TeammateName, link.TeammateUID, link.AgentName, link.AgentUID,
	}, func(value string) bool { return !explicitRouteIdentity(value) }) &&
		min(link.GatewayGeneration, link.BindingGeneration, link.AgentGeneration, link.TeammateGeneration,
			link.ClaimGeneration, link.StopGeneration) > 0
}

func (s RoomScope) observe(ctx context.Context, link RoomLink) (storagev1.TeammateClaim, error) {
	if err := s.checkRoom(ctx, link); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if err := s.checkTeammate(ctx, link); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	claim, err := s.Inspect(ctx, link.Namespace, link.TeammateUID)
	if ctx.Err() != nil {
		return storagev1.TeammateClaim{}, errRoomScopeUnavailable
	}
	if errors.Is(err, storagev1.ErrNotFound) {
		return storagev1.TeammateClaim{}, errRoomScopeRefused
	}
	if err != nil {
		return storagev1.TeammateClaim{}, errRoomScopeUnavailable
	}
	if !roomClaimMatches(claim, link) {
		return storagev1.TeammateClaim{}, errRoomScopeRefused
	}
	return claim, nil
}

func (s RoomScope) checkRoom(ctx context.Context, link RoomLink) error {
	object := &gatewayv1alpha1.Gateway{}
	if err := s.readPinned(ctx, link.Namespace, link.GatewayName, link.GatewayUID, link.GatewayGeneration, object); err != nil {
		return err
	}
	binding := &gatewayv1alpha1.GatewayBinding{}
	if err := s.readPinned(ctx, link.Namespace, link.BindingName, link.BindingUID, link.BindingGeneration, binding); err != nil {
		return err
	}
	agent := &corev1alpha1.Agent{}
	if err := s.readPinned(ctx, link.Namespace, link.AgentName, link.AgentUID, link.AgentGeneration, agent); err != nil {
		return err
	}
	_, dedicated := agent.Annotations[corev1alpha1.TeammateOnlyAnnotation]
	if dedicated || !isRoomGateway(object) || !checkedBindingAllowed(binding) ||
		binding.Spec.GatewayRef.Name != link.GatewayName || binding.Spec.AgentRef.Name != link.AgentName {
		return errRoomScopeRefused
	}
	return nil
}

func (s RoomScope) checkTeammate(ctx context.Context, link RoomLink) error {
	teammate := &corev1alpha1.Teammate{}
	if err := s.readPinned(ctx, link.Namespace, link.TeammateName, link.TeammateUID, link.TeammateGeneration, teammate); err != nil {
		return err
	}
	owner := teammate.Spec.Owner
	if teammate.Spec.Suspend || teammate.Spec.AgentRef.Name == link.AgentName ||
		!explicitRouteIdentity(owner.Issuer) || !explicitRouteIdentity(owner.Subject) ||
		!s.OwnerEnrolled(owner.Issuer, owner.Subject) {
		return errRoomScopeRefused
	}
	return nil
}

func (s RoomScope) readPinned(
	ctx context.Context, namespace, name, uid string, generation int64, object client.Object,
) error {
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, object); err != nil {
		if apierrors.IsNotFound(err) {
			return errRoomScopeRefused
		}
		return errRoomScopeUnavailable
	}
	if string(object.GetUID()) != uid || object.GetGeneration() != generation || !object.GetDeletionTimestamp().IsZero() {
		return errRoomScopeRefused
	}
	return nil
}

func roomClaimMatches(claim storagev1.TeammateClaim, link RoomLink) bool {
	return claim.State == roomScopeClaimHeld && claim.UID == link.TeammateUID &&
		claim.Generation == link.ClaimGeneration && claim.StopGeneration == link.StopGeneration &&
		claim.AgentUID != "" && claim.ServiceAccountUID != "" && claim.AgentUID != link.AgentUID
}

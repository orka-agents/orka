package storageclient

import (
	"context"
	"fmt"
	"slices"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const teammateActionInspect = "inspect"

var _ storagev1.TeammateInboxStore = (*Client)(nil)

type teammateInboxNegotiator interface {
	TeammateInboxAvailable() bool
}

type teammateEventsNegotiator interface {
	TeammateEventsAvailable() bool
}

func (c *Client) TeammateInboxReady(ctx context.Context) error {
	_, err := c.teammateInbox(ctx, false)
	return err
}

func (c *Client) TeammateEventsReady(ctx context.Context) error {
	_, err := c.teammateInbox(ctx, true)
	return err
}

func (c *Client) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	inbox, err := c.teammateInboxFor(ctx, &request.TeammateScope, request.Action != teammateActionInspect, false)
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	return inbox.ReconcileTeammateClaim(ctx, request)
}

func (c *Client) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	inbox, err := c.teammateInboxFor(ctx, &input.TeammateScope, true, input.Kind == storagev1.TeammateInputKindEvent)
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	return inbox.AdmitTeammateInput(ctx, input)
}

func (c *Client) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	inbox, err := c.teammateInboxFor(ctx, &request.TeammateScope, false, false)
	if err != nil {
		return storagev1.TeammatePage{}, err
	}
	return inbox.ListTeammateMessages(ctx, request)
}

func (c *Client) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	inbox, err := c.teammateInboxFor(ctx, &request.TeammateScope, request.Action != teammateActionInspect, false)
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	return inbox.AdvanceTeammateTurn(ctx, request)
}

func (c *Client) teammateInbox(ctx context.Context, events bool) (storagev1.TeammateInboxStore, error) {
	inbox, ok := c.state.(storagev1.TeammateInboxStore)
	if !ok {
		return nil, teammateCapabilityMissing(storagev1.TeammateInboxCapability)
	}
	if negotiated, ok := inbox.(teammateInboxNegotiator); ok && !negotiated.TeammateInboxAvailable() {
		return nil, teammateCapabilityMissing(storagev1.TeammateInboxCapability)
	}
	if negotiated, ok := inbox.(teammateEventsNegotiator); events && ok && !negotiated.TeammateEventsAvailable() {
		return nil, teammateCapabilityMissing(storagev1.TeammateEventsCapability)
	}
	info, err := c.state.Describe(ctx)
	if err != nil {
		return nil, fmt.Errorf("negotiate %s: %w", storagev1.TeammateInboxCapability, err)
	}
	if !slices.Contains(info.Capabilities, storagev1.TeammateInboxCapability) {
		return nil, teammateCapabilityMissing(storagev1.TeammateInboxCapability)
	}
	if events && !slices.Contains(info.Capabilities, storagev1.TeammateEventsCapability) {
		return nil, teammateCapabilityMissing(storagev1.TeammateEventsCapability)
	}
	return inbox, nil
}

func (c *Client) teammateInboxFor(ctx context.Context, scope *storagev1.TeammateScope, fenced, events bool) (storagev1.TeammateInboxStore, error) {
	if err := store.CallerDeadlineError(ctx); err != nil {
		return nil, err
	}
	inbox, err := c.teammateInbox(ctx, events)
	if err != nil || !fenced {
		return inbox, err
	}
	datasetID, fence, err := c.ops.writeFence(ctx, storagev1.StateContract)
	if err != nil {
		return nil, err
	}
	if scope.Fence != (storagev1.ControllerEpochFence{}) {
		if fence, err = storagev1.NormalizeEpochFence(scope.Fence); err != nil {
			return nil, err
		}
	}
	if err := c.ops.requireSettled(datasetID); err != nil {
		return nil, err
	}
	if err := c.ops.requireClockAgreement(datasetID); err != nil {
		return nil, err
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return nil, err
	}
	scope.Fence = fence
	return inbox, nil
}

func teammateCapabilityMissing(capability string) error {
	return fmt.Errorf("%w: the storage provider does not serve %s", storagev1.ErrIncompatible, capability)
}

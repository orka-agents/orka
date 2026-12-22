package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

const acpRoomUnavailableMessage = "room authorization unavailable"

func (d *ACPDispatcher) roomUnavailableBeforeSubmission(
	ctx context.Context,
	runtimeCtx context.Context,
	runtimeClient *harnessv2.Client,
	task *corev1alpha1.Task,
	bound *verifiedAgentExecution,
) (string, error) {
	if !gatewayruntime.IsRoomTask(task) {
		return "", nil
	}
	ref := bound.binding.Agent
	if ref == nil {
		return acpRoomUnavailableMessage, nil
	}
	proof, err := runtimeClient.CapabilitiesWithProviderHostedTools(runtimeCtx)
	if err != nil {
		if runtimeContextError(runtimeCtx) == nil && acpRoomProofMalformed(err) {
			return acpRoomUnavailableMessage, nil
		}
		return "", fmt.Errorf("confirm room provider-hosted tools before the prompt: %w", err)
	}
	if proof == nil || proof.RequireNoProviderHostedTools(harnessv2.ProfileDigest(bound.body.ProfileDigest)) != nil {
		return acpRoomUnavailableMessage, nil
	}
	if err := d.GatewayService.ValidateRoomStart(ctx, task, string(ref.UID), ref.Generation); err != nil {
		if acpRoomStartRefused(err) {
			return acpRoomUnavailableMessage, nil
		}
		return "", fmt.Errorf("confirm room authorization before the prompt: %w", err)
	}
	return "", nil
}

func acpRoomProofMalformed(err error) bool {
	failure, ok := errors.AsType[*harnessv2.ClientError](err)
	return ok && failure.Kind == harnessv2.ClientErrorProtocol &&
		(failure.StatusCode == 0 || failure.StatusCode/100 == http.StatusOK/100)
}

func acpRoomStartRefused(err error) bool {
	refusal, ok := errors.AsType[*gatewayruntime.HTTPError](err)
	return ok && (refusal.Code == http.StatusConflict || refusal.Code == http.StatusForbidden)
}

func (d *ACPDispatcher) confirmRoomWhilePlanned(
	ctx context.Context,
	runtimeCtx context.Context,
	runtimeClient *harnessv2.Client,
	task *corev1alpha1.Task,
	bound *verifiedAgentExecution,
	attemptID string,
	fence store.ControllerEpochFence,
	sessionExecution *acpTaskSession,
) (unavailable string, stopped bool, err error) {
	unavailable, roomErr := d.roomUnavailableBeforeSubmission(ctx, runtimeCtx, runtimeClient, task, bound)
	if roomErr == nil && unavailable == "" {
		return "", false, nil
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpPreSubmissionCleanupTimeout)
	defer cancel()
	if handled, doneErr := d.handlePreSubmissionContextDone(settleCtx, runtimeCtx, task, attemptID, fence); handled {
		return "", true, doneErr
	}
	if roomErr == nil {
		return unavailable, false, nil
	}
	logf.FromContext(ctx).Error(roomErr, "ACP room check failed before the prompt was sent; retrying", "namespace", task.Namespace, "task", task.Name)
	var runtimeBinding *ACPRuntimeSessionBinding
	if sessionExecution != nil {
		d.preserveUndeliveredBootstrap(sessionExecution)
		runtimeBinding = &sessionExecution.Binding
	}
	if err := d.requeuePreSubmissionTaskWithRuntimeBinding(settleCtx, task, attemptID, fence, roomErr, runtimeBinding); err != nil {
		return "", false, errors.Join(roomErr, err)
	}
	if sessionExecution != nil {
		sessionExecution.requeued = true
	}
	return "", true, nil
}

func (d *ACPDispatcher) settleUnconfirmedRoomResubmission(
	ctx context.Context,
	runtimeCtx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
	rejection error,
	reservationLease *acpRuntimePoolReservationLease,
	sessionExecution *acpTaskSession,
	roomErr error,
) (cancelled bool, err error) {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpPreSubmissionCleanupTimeout)
	defer cancel()
	runtimeErr := runtimeContextError(runtimeCtx)
	reason := harnessv2.CancelReasonUserRequested
	if errors.Is(runtimeErr, context.DeadlineExceeded) {
		reason = harnessv2.CancelReasonTaskTimeout
	} else if runtimeErr == nil || !d.liveTaskCancelled(settleCtx, task) {
		logf.FromContext(ctx).Error(roomErr, "ACP room check failed before the prompt was resent; retrying", "namespace", task.Namespace, "task", task.Name)
		if sessionExecution != nil {
			d.preserveUndeliveredBootstrap(sessionExecution)
		}
		return false, d.requeueRejectedPromptForIdentity(
			settleCtx, task, attemptID, fence, rejection, reservationLease, sessionExecution, roomErr,
		)
	}
	return true, d.finishNonSuccessWithCancellationReason(
		settleCtx, task, attemptID, fence, sessionExecution, harnessv2.Event{Type: harnessv2.EventCancelled}, reason,
	)
}

func (d *ACPDispatcher) preserveUndeliveredBootstrap(sessionExecution *acpTaskSession) {
	if bootstrapPromptText(sessionExecution.Bootstrap) == "" {
		return
	}
	sessionExecution.Binding.RecreationRequired = true
	d.setRuntimeSessionBinding(sessionExecution.Binding)
}

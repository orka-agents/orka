package controller

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateClaimPending   = "Pending"
	teammateClaimHeld      = "Held"
	teammateClaimSuspended = "Suspended"
	teammateClaimRetiring  = "Retiring"

	teammateActionInspect        = "inspect"
	teammateActionReserve        = "reserve"
	teammateActionActivate       = "activate"
	teammateActionSuspend        = "suspend"
	teammateActionResume         = "resume"
	teammateActionReleasePending = "releasePending"
	teammateActionRetire         = "retire"
	teammateActionPurge          = "purge"
	teammateActionRelease        = "release"
)

func (p *teammatePass) open(ctx context.Context) error {
	if p.Inbox == nil || p.Epochs == nil {
		return teammateBlocked(teammateReasonStoreUnavailable, "The storage provider does not offer "+storagev1.TeammateInboxCapability)
	}
	fence, err := p.Epochs.CurrentFence(ctx)
	if err != nil {
		return &TeammateBlockedError{
			Reason: teammateReasonControllerNotReady, Message: "The controller does not hold a current epoch", RetryAfter: storageHoldRequeue,
		}
	}
	p.fence = fence
	return p.inspect(ctx)
}

func (p *teammatePass) inspect(ctx context.Context) error {
	p.observed = false
	claim, err := p.Inbox.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: p.teammate.Namespace, UID: string(p.teammate.UID)},
		Action:        teammateActionInspect,
	})
	switch {
	case errors.Is(err, storagev1.ErrNotFound):
		claim = storagev1.TeammateClaim{}
	case err != nil:
		return err
	case claim.UID != string(p.teammate.UID) || claim.State == "" || claim.Generation < 1:
		return storagev1.ErrConflict
	}
	if err := p.requireRecordedClaim(claim); err != nil {
		return err
	}
	p.claim, p.observed = claim, true
	return nil
}

func (p *teammatePass) requireRecordedClaim(claim storagev1.TeammateClaim) error {
	recorded := &p.recorded
	activated := recorded.Epoch > 0 || meta.FindStatusCondition(recorded.Conditions, teammateConditionLimitsApplied) != nil
	if !activated || p.purgeRecorded() {
		return nil
	}
	expected := fmt.Sprintf("claim generation %d, stop generation %d and epoch %d",
		recorded.ClaimGeneration, recorded.StopGeneration, recorded.Epoch)
	if claim.State == "" {
		return teammateBlocked(teammateReasonClaimLost, "The private inbox has no claim, but status recorded "+expected+
			"; restore the dataset that holds it")
	}
	replaced := recorded.ClaimGeneration > 0 && claim.Generation != recorded.ClaimGeneration
	purged := claim.State == teammateClaimRetiring && claim.Epoch == 0
	if replaced || claim.State == teammateClaimPending || claim.StopGeneration < recorded.StopGeneration ||
		(claim.Epoch < recorded.Epoch && !purged) {
		return teammateBlocked(teammateReasonClaimLost, fmt.Sprintf(
			"The private inbox holds a %s claim at generation %d, stop generation %d and epoch %d, but status recorded %s; restore the latest dataset",
			claim.State, claim.Generation, claim.StopGeneration, claim.Epoch, expected))
	}
	return nil
}

func (p *teammatePass) purgeRecorded() bool {
	status := &p.teammate.Status
	return !p.teammate.DeletionTimestamp.IsZero() && status.TeammateUID == string(p.teammate.UID) &&
		meta.IsStatusConditionTrue(status.Conditions, teammateConditionRecordsPurged)
}

func (p *teammatePass) recordPurge(ctx context.Context) error {
	if p.purgeRecorded() {
		return nil
	}
	p.teammate.Status.TeammateUID = string(p.teammate.UID)
	p.setCondition(teammateConditionRecordsPurged, metav1.ConditionTrue, teammateReasonRecordsPurged,
		"The private inbox confirmed that no private records remain")
	return p.Status().Update(ctx, p.teammate)
}

func (p *teammatePass) scope() storagev1.TeammateScope {
	return storagev1.TeammateScope{
		Namespace: p.teammate.Namespace, UID: string(p.teammate.UID),
		Issuer: p.teammate.Spec.Owner.Issuer, Subject: p.teammate.Spec.Owner.Subject,
		Generation: p.claim.Generation, Fence: p.fence,
	}
}

func (p *teammatePass) claimRequest(action string) storagev1.TeammateClaimRequest {
	spec := p.teammate.Spec.DeepCopy()
	corev1alpha1.DefaultTeammateSpec(spec)
	return storagev1.TeammateClaimRequest{
		TeammateScope: p.scope(), Action: action,
		AgentUID: p.claim.AgentUID, ServiceAccountUID: p.claim.ServiceAccountUID,
		StopGeneration:   p.claim.StopGeneration,
		HourlyLimit:      int64(*spec.Channels.MaxMessagesPerSenderPerHour),
		WakeHourlyLimit:  int64(*spec.Wake.MaxTurnsPerHour),
		WakeDailyLimit:   int64(*spec.Wake.MaxTurnsPerDay),
		RotateAtMessages: int64(*spec.Continuity.RotateAtMessages),
		RetainEpochsSet:  true, RetainEpochs: int64(*spec.Continuity.RetainEpochs),
		MaxAge: spec.Continuity.MaxAge.Duration,
	}
}

func (p *teammatePass) transition(ctx context.Context, action string) error {
	if _, err := p.Inbox.ReconcileTeammateClaim(ctx, p.claimRequest(action)); err != nil {
		releasing := action == teammateActionRelease || action == teammateActionReleasePending
		if !releasing || !errors.Is(err, storagev1.ErrNotFound) {
			return err
		}
	}
	return p.inspect(ctx)
}

func (p *teammatePass) acquire(ctx context.Context) error {
	if err := p.ensureFinalizer(ctx); err != nil {
		return err
	}
	references, err := p.qualify(ctx)
	if err != nil {
		return p.abandonPending(ctx, err)
	}
	if err := p.requireExclusive(ctx, references.agent); err != nil {
		return p.abandonPending(ctx, err)
	}
	if p.claim.State == "" {
		request := p.claimRequest(teammateActionReserve)
		request.AgentUID = string(references.agent.UID)
		request.ServiceAccountUID = string(references.serviceAccount.UID)
		if _, err := p.Inbox.ReconcileTeammateClaim(ctx, request); err != nil {
			if errors.Is(err, storagev1.ErrConflict) && !errors.Is(err, storagev1.ErrFenced) {
				return teammateBlocked(teammateReasonInUse, "Another Teammate holds the Agent or ServiceAccount")
			}
			return err
		}
		if err := p.inspect(ctx); err != nil {
			return err
		}
	}
	references, err = p.qualify(ctx)
	if err != nil {
		return p.abandonPending(ctx, err)
	}
	if err := p.requireExclusive(ctx, references.agent); err != nil {
		return p.abandonPending(ctx, err)
	}
	if err := p.transition(ctx, teammateActionActivate); err != nil {
		return err
	}
	p.markLimitsApplied()
	return nil
}

func (p *teammatePass) abandonPending(ctx context.Context, cause error) error {
	blocked, ok := errors.AsType[*TeammateBlockedError](cause)
	if !ok || p.claim.State != teammateClaimPending ||
		(blocked.Reason != teammateReasonInUse && blocked.Reason != teammateReasonResourceReplaced) {
		return cause
	}
	if err := p.transition(ctx, teammateActionReleasePending); err != nil {
		return err
	}
	return cause
}

func (p *teammatePass) ensureFinalizer(ctx context.Context) error {
	if controllerutil.ContainsFinalizer(p.teammate, TeammateFinalizer) {
		return nil
	}
	base := p.teammate.DeepCopy()
	controllerutil.AddFinalizer(p.teammate, TeammateFinalizer)
	return p.Patch(ctx, p.teammate, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (p *teammatePass) markLimitsApplied() {
	p.setCondition(teammateConditionLimitsApplied, metav1.ConditionTrue, teammateReasonLimitsApplied,
		"The inbox uses the limits of the observed generation")
}

func (p *teammatePass) refreshLimits(ctx context.Context) error {
	applied := meta.FindStatusCondition(p.teammate.Status.Conditions, teammateConditionLimitsApplied)
	if applied != nil && applied.Status == metav1.ConditionTrue && applied.ObservedGeneration == p.teammate.Generation {
		return nil
	}
	err := p.transition(ctx, teammateActionActivate)
	if errors.Is(err, storagev1.ErrConflict) && !errors.Is(err, storagev1.ErrFenced) {
		if err := p.inspect(ctx); err != nil {
			return err
		}
		if p.claim.State != teammateClaimHeld {
			return storagev1.ErrConflict
		}
		p.setCondition(teammateConditionLimitsApplied, metav1.ConditionFalse, teammateReasonLimitsPending,
			"The inbox still uses the limits of an earlier generation")
		return nil
	}
	if err != nil {
		return err
	}
	p.markLimitsApplied()
	return nil
}

func (p *teammatePass) suspend(ctx context.Context) error {
	if p.Enabled && (p.claim.State == "" || p.claim.State == teammateClaimPending) {
		if err := p.acquire(ctx); err != nil {
			return err
		}
	}
	switch p.claim.State {
	case teammateClaimPending:
		if err := p.transition(ctx, teammateActionReleasePending); err != nil {
			return err
		}
	case teammateClaimHeld:
		if err := p.transition(ctx, teammateActionSuspend); err != nil {
			return err
		}
	}
	if err := p.drain(ctx); err != nil {
		return err
	}
	if !p.Enabled {
		return teammateBlocked(teammateReasonDisabled, "Teammates are disabled on this installation")
	}
	return teammateBlocked(teammateReasonSuspended, "The Teammate is suspended")
}

func (p *teammatePass) resume(ctx context.Context) error {
	if err := p.drain(ctx); err != nil {
		return err
	}
	references, err := p.qualify(ctx)
	if err != nil {
		return err
	}
	if err := p.requireExclusive(ctx, references.agent); err != nil {
		return err
	}
	if err := p.transition(ctx, teammateActionResume); err != nil {
		return err
	}
	p.markLimitsApplied()
	return nil
}

func (p *teammatePass) drain(ctx context.Context) error {
	turn, active, err := p.activeTurn(ctx)
	if err != nil {
		return err
	}
	if active {
		finished, err := p.settleTurn(ctx, turn, true)
		if err != nil {
			return err
		}
		if !finished {
			return teammateBlocked(teammateReasonTurnSettling, "The active turn is being settled")
		}
	}
	if p.claim.ActiveEntryID != "" {
		return storagev1.ErrConflict
	}
	return nil
}

func (p *teammatePass) retire(ctx context.Context) error {
	if err := p.open(ctx); err != nil {
		return err
	}
	switch p.claim.State {
	case teammateClaimPending:
		if err := p.transition(ctx, teammateActionReleasePending); err != nil {
			return err
		}
	case teammateClaimHeld, teammateClaimSuspended:
		if err := p.transition(ctx, teammateActionRetire); err != nil {
			return err
		}
	}
	if err := p.drain(ctx); err != nil {
		return err
	}
	if err := p.removeTurnTasks(ctx); err != nil {
		return err
	}
	if p.claim.State == teammateClaimRetiring {
		if err := p.purge(ctx); err != nil {
			return err
		}
	}
	if p.claim.State != "" {
		return storagev1.ErrConflict
	}
	base := p.teammate.DeepCopy()
	controllerutil.RemoveFinalizer(p.teammate, TeammateFinalizer)
	return client.IgnoreNotFound(p.Patch(ctx, p.teammate, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (p *teammatePass) purge(ctx context.Context) error {
	if p.Hooks.RecordsRemoved == nil {
		return teammateBlocked(teammateReasonRetiring, "Removal of turn execution records cannot be verified")
	}
	removed, err := p.Hooks.RecordsRemoved(ctx, p.teammate)
	if err != nil {
		return err
	}
	if !removed {
		return teammateBlocked(teammateReasonRetiring, "Turn execution records are being removed")
	}
	if err := p.transition(ctx, teammateActionPurge); err != nil {
		return err
	}
	if p.claim.State == "" {
		return nil
	}
	if p.claim.ActiveEntryID != "" || p.claim.Queued != 0 {
		return teammateBlocked(teammateReasonRetiring, "Private records remain in the inbox")
	}
	if err := p.recordPurge(ctx); err != nil {
		return err
	}
	return p.transition(ctx, teammateActionRelease)
}

func (p *teammatePass) removeTurnTasks(ctx context.Context) error {
	tasks := &corev1alpha1.TaskList{}
	if err := p.reader().List(ctx, tasks, client.InNamespace(p.teammate.Namespace)); err != nil {
		return err
	}
	remaining := false
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if !p.controlsTask(task) {
			continue
		}
		remaining = true
		if err := p.deleteTask(ctx, task); err != nil {
			return err
		}
	}
	if remaining {
		return &TeammateBlockedError{
			Reason: teammateReasonRetiring, Message: "Turn Tasks are being removed", RetryAfter: teammatePollInterval,
		}
	}
	return nil
}

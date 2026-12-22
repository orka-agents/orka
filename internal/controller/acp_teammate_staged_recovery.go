package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	v2eventjournal "github.com/orka-agents/orka/internal/harness/v2/eventjournal"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func (d *ACPDispatcher) resumeStagedTeammateSettlement(
	ctx context.Context,
	task *corev1alpha1.Task,
	attempt *store.PromptAttempt,
	fence store.ControllerEpochFence,
) (bool, error) {
	if !acpTeammateEvidence(task) || attempt == nil || attempt.ExecutionState != store.PromptExecutionRunning ||
		attempt.DeliveryState != store.PromptDeliveryNotRequested {
		return false, nil
	}
	live, err := d.liveStagedTeammateTask(ctx, task)
	if err != nil || live == nil || !stagedTeammateAttemptMatches(live, attempt) {
		return false, err
	}
	if open, err := d.teammatePromptJournalOpen(ctx, task, live); err != nil || !open {
		return false, err
	}
	if !d.TeammateTurns.configured() {
		return false, errACPTeammateNotReady
	}
	turn := d.newACPTeammateTurn(live, &verifiedAgentExecution{binding: executionBinding(live)}, attempt.ID, fence)
	if err := turn.loadStaged(ctx); err != nil {
		if errors.Is(err, ErrACPTeammateTurnRefused) {
			return false, nil
		}
		return false, acpTeammatePublicError(task, err)
	}
	if err := turn.adoptExpiredStage(ctx); err != nil {
		return false, acpTeammatePublicError(task, err)
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return false, err
	}
	err = d.transitionAttemptToSettlingWithResult(ctx, task, attempt.ID, fence, []byte(turn.stageReference()))
	if errors.Is(err, store.ErrDuplicateMismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	settling, err := d.Store.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		return false, err
	}
	return d.recoverJournaledPromptTerminal(ctx, task, settling, fence)
}

func (d *ACPDispatcher) liveStagedTeammateTask(ctx context.Context, task *corev1alpha1.Task) (*corev1alpha1.Task, error) {
	ref, ok := acpTeammateTurnReference(task)
	if !ok {
		return nil, nil
	}
	live := &corev1alpha1.Task{}
	if err := uncachedReader(d.APIReader, d.Client).Get(ctx, clientObjectKey(task), live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read staged teammate Task: %w", err)
	}
	liveRef, ok := acpTeammateTurnReference(live)
	if !ok || liveRef != ref || !live.DeletionTimestamp.IsZero() || live.Status.Phase.IsTerminal() ||
		live.Spec.SessionRef != nil || acpTaskCancelRequested(live) ||
		effectiveACPWorkspaceIntent(live) != corev1alpha1.WorkspaceIntentRead {
		return nil, nil
	}
	return live, nil
}

func stagedTeammateAttemptMatches(task *corev1alpha1.Task, attempt *store.PromptAttempt) bool {
	binding, execution := executionBinding(task), task.Status.Execution
	if binding == nil || binding.Agent == nil || binding.Task.UID != task.UID || execution == nil {
		return false
	}
	attemptID, err := promptAttemptIDFromTask(task)
	if err != nil || validateRestoredTaskSourceAttempt(task, attempt, attemptID) != nil {
		return false
	}
	return attempt.RequestDigest != "" && attempt.RequestDigest == execution.RequestDigest &&
		attempt.RuntimeInstanceID != "" && attempt.RuntimeInstanceID == execution.RuntimeInstanceID &&
		attempt.SessionUID != "" && attempt.SessionUID == execution.RuntimeSessionUID &&
		attempt.SessionLeaseGeneration == execution.RuntimeSessionGeneration
}

func (d *ACPDispatcher) teammatePromptJournalOpen(ctx context.Context, task, live *corev1alpha1.Task) (bool, error) {
	identity, ok := mappedPromptRecoveryIdentity(live)
	if !ok || d.EventStore == nil {
		return false, nil
	}
	if expected, ok := mappedPromptRecoveryIdentity(task); !ok || expected != identity {
		return false, nil
	}
	evidence, err := (v2eventjournal.Journal{
		EventStore:       d.EventStore,
		MapContext:       mappedPromptRecoveryContext(live),
		RecoveryIdentity: identity,
	}).FindPromptTerminal(ctx)
	return err == nil && evidence == nil, err
}

func (t *acpTeammateTurn) loadStaged(ctx context.Context) error {
	config := t.dispatcher.TeammateTurns
	scope, err := config.resolveScope(ctx, t.ref, t.fence)
	if err != nil {
		return err
	}
	claim, err := config.Store.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: scope.TeammateScope, Action: acpTeammateActionInspect,
	})
	if err != nil {
		return acpTeammateLookupError(err)
	}
	turn, err := config.Store.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: scope.TeammateScope, Action: acpTeammateActionInspect, EntryID: t.ref.EntryID,
	})
	if err != nil {
		return acpTeammateLookupError(err)
	}
	if !t.claimMatches(scope, claim) || !t.stagedMatches(turn) ||
		turn.Epoch != claim.Epoch || turn.StopGeneration != claim.StopGeneration {
		return errACPTeammateUnverified
	}
	t.scope, t.turn = scope, turn
	return nil
}

func (t *acpTeammateTurn) stagedMatches(turn storagev1.TeammateTurn) bool {
	return turn.State == acpTeammateTurnStaged && turn.EntryID == t.ref.EntryID && turn.TaskName == t.ref.TaskName &&
		turn.TaskUID == string(t.ref.TaskUID) && turn.AttemptID == t.attemptID && turn.ClaimGeneration >= 1
}

func (t *acpTeammateTurn) adoptExpiredStage(ctx context.Context) error {
	if time.Now().Before(t.turn.LeaseUntil) {
		return nil
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return err
	}
	request := t.request(acpTeammateActionAdopt)
	request.LeaseDuration = acpTeammateLeaseMargin
	adopted, err := t.dispatcher.TeammateTurns.Store.AdvanceTeammateTurn(ctx, request)
	if err != nil {
		return err
	}
	if !t.stagedMatches(adopted) || adopted.Epoch != t.turn.Epoch || adopted.StopGeneration != t.turn.StopGeneration ||
		adopted.ClaimGeneration <= t.turn.ClaimGeneration {
		return fmt.Errorf("%w: adopted teammate stage changed identity", store.ErrConflict)
	}
	t.turn = adopted
	return nil
}

func (d *ACPDispatcher) requireTeammateWorkspaceValidation(
	ctx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
) error {
	if !acpTeammateEvidence(task) {
		return nil
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	if attempt.DeliveryState != store.PromptDeliveryNotRequested {
		return nil
	}
	return d.transitionDelivery(
		ctx, attemptID, fence, store.PromptDeliveryNotRequested, store.PromptDeliveryValidating,
		"recover-teammate-workspace-validation", "",
	)
}

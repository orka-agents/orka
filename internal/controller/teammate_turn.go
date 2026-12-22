package controller

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateTurnClaimed   = "Claimed"
	teammateTurnStaged    = "Staged"
	teammateTurnCompleted = "Completed"

	teammateTurnActionClaim   = "claim"
	teammateTurnActionInspect = "inspect"
	teammateTurnActionBind    = "bind"
	teammateTurnActionFinish  = "finish"
	teammateTurnActionAdopt   = "adopt"

	teammateOutcomeSucceeded   = "Succeeded"
	teammateOutcomeFailed      = "Failed"
	teammateOutcomeInterrupted = "Interrupted"
	teammateOutcomeCancelled   = "Cancelled"

	maxTeammateTurnTimeout = time.Hour
	teammateLeaseMargin    = 10 * time.Minute
	teammateCancelMessage  = "Teammate turn stopped"
)

func (p *teammatePass) turnTimeout() time.Duration {
	timeout := p.teammate.Spec.Wake.TurnTimeout
	if timeout == nil || timeout.Duration <= 0 {
		return corev1alpha1.DefaultTeammateTurnTimeout
	}
	return min(timeout.Duration, maxTeammateTurnTimeout)
}

func (p *teammatePass) turnRequest(turn storagev1.TeammateTurn, action string) storagev1.TeammateTurnRequest {
	return storagev1.TeammateTurnRequest{
		TeammateScope: p.scope(), Action: action,
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
}

func (p *teammatePass) activeTurn(ctx context.Context) (storagev1.TeammateTurn, bool, error) {
	if p.claim.State == "" || p.claim.State == teammateClaimPending {
		return storagev1.TeammateTurn{}, false, nil
	}
	return p.readTurn(ctx, storagev1.TeammateTurnRequest{TeammateScope: p.scope(), Action: teammateTurnActionInspect})
}

func (p *teammatePass) claimTurn(ctx context.Context) (storagev1.TeammateTurn, bool, error) {
	if p.claim.Queued == 0 {
		return storagev1.TeammateTurn{}, false, nil
	}
	references, err := p.resolveReferences(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	return p.readTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: p.scope(), Action: teammateTurnActionClaim,
		SoulDigest: references.soulDigest, CharterDigest: p.teammate.Spec.Charter.Digest,
		Epoch: p.claim.Epoch, StopGeneration: p.claim.StopGeneration,
		LeaseDuration: p.turnTimeout() + teammateLeaseMargin,
	})
}

func (p *teammatePass) readTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, bool, error) {
	turn, err := p.Inbox.AdvanceTeammateTurn(ctx, request)
	if errors.Is(err, storagev1.ErrNotFound) {
		return storagev1.TeammateTurn{}, false, nil
	}
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if turn.State == teammateTurnCompleted {
		return storagev1.TeammateTurn{}, false, nil
	}
	if turn.EntryID == "" || len(k8svalidation.IsDNS1123Subdomain(turn.TaskName)) > 0 {
		return storagev1.TeammateTurn{}, false, storagev1.ErrConflict
	}
	p.claim.ActiveEntryID = turn.EntryID
	return turn, true, nil
}

func (p *teammatePass) settleTurn(ctx context.Context, turn storagev1.TeammateTurn, cancel bool) (bool, error) {
	expired := !p.now.Before(turn.LeaseUntil)
	stopping := cancel || expired
	if turn.TaskUID == "" && !stopping {
		return false, nil
	}
	task, err := p.turnTask(ctx, turn)
	if err != nil {
		return false, err
	}
	if turn.TaskUID == "" {
		if task != nil {
			if err := p.deleteTask(ctx, task); err != nil {
				return false, err
			}
			return false, teammateTurnSettling("A Task that never started is being removed")
		}
	} else {
		if task != nil && task.DeletionTimestamp.IsZero() && !task.Status.Phase.IsTerminal() {
			if !stopping {
				return false, nil
			}
			if err := p.cancelTask(ctx, task); err != nil {
				return false, err
			}
			return false, teammateTurnSettling("The active turn is being cancelled")
		}
		settled, err := p.turnSettled(ctx, turn, task)
		if err != nil {
			return false, err
		}
		if !settled {
			return false, teammateTurnSettling("The previous execution attempt has not settled")
		}
	}
	if err := p.finishTurn(ctx, turn, teammateTurnOutcome(turn, task, cancel), expired); err != nil {
		return false, err
	}
	return true, nil
}

func teammateTurnSettling(message string) error {
	return &TeammateBlockedError{Reason: teammateReasonTurnSettling, Message: message, RetryAfter: teammatePollInterval}
}

func (p *teammatePass) turnSettled(ctx context.Context, turn storagev1.TeammateTurn, task *corev1alpha1.Task) (bool, error) {
	if p.Hooks.TurnSettled == nil {
		return false, nil
	}
	return p.Hooks.TurnSettled(ctx, p.teammate, turn, task)
}

func teammateTurnOutcome(turn storagev1.TeammateTurn, task *corev1alpha1.Task, cancel bool) string {
	switch {
	case cancel:
		return teammateOutcomeCancelled
	case task == nil:
		return teammateOutcomeInterrupted
	case task.Status.Execution != nil && task.Status.Execution.Outcome == corev1alpha1.TaskExecutionOutcomeOutcomeUnknown:
		return teammateOutcomeInterrupted
	case task.Status.Phase == corev1alpha1.TaskPhaseCancelled:
		return teammateOutcomeCancelled
	case task.Status.Phase == corev1alpha1.TaskPhaseFailed:
		if task.Status.Execution != nil {
			if attemptID, err := promptAttemptIDFromTask(task); err == nil {
				return acpTeammateFailureOutcome(*task.Status.Execution, turn, attemptID)
			}
		}
		return teammateOutcomeFailed
	case task.Status.Phase == corev1alpha1.TaskPhaseSucceeded && turn.State == teammateTurnStaged:
		return teammateOutcomeSucceeded
	}
	return teammateOutcomeInterrupted
}

func (p *teammatePass) finishTurn(ctx context.Context, turn storagev1.TeammateTurn, outcome string, expired bool) error {
	if expired {
		request := p.turnRequest(turn, teammateTurnActionAdopt)
		request.LeaseDuration = teammateLeaseMargin
		adopted, err := p.Inbox.AdvanceTeammateTurn(ctx, request)
		if err != nil {
			return err
		}
		if adopted.EntryID != turn.EntryID || adopted.TaskUID != turn.TaskUID || adopted.AttemptID != turn.AttemptID {
			return storagev1.ErrConflict
		}
		turn = adopted
	}
	request := p.turnRequest(turn, teammateTurnActionFinish)
	request.Outcome = outcome
	if _, err := recordTeammateOutcome(ctx, p.Inbox, request); err != nil {
		if !errors.Is(err, storagev1.ErrConflict) {
			return err
		}
		current, inspectErr := p.Inbox.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
			TeammateScope: p.scope(), Action: teammateTurnActionInspect, EntryID: turn.EntryID,
		})
		if inspectErr != nil || current.State != teammateTurnCompleted {
			return err
		}
	}
	return p.inspect(ctx)
}

func (p *teammatePass) dispatch(ctx context.Context, turn storagev1.TeammateTurn, references teammateReferences) error {
	if err := p.requireExclusive(ctx, references.agent); err != nil {
		return err
	}
	task, err := p.turnTask(ctx, turn)
	if err != nil {
		return err
	}
	if task == nil {
		task, err = p.createTask(ctx, turn, references)
		if err != nil {
			return err
		}
	}
	if !task.DeletionTimestamp.IsZero() || task.UID == "" {
		return teammateTurnSettling("The turn Task cannot be bound")
	}
	request := p.turnRequest(turn, teammateTurnActionBind)
	request.TaskUID = string(task.UID)
	bound, err := p.Inbox.AdvanceTeammateTurn(ctx, request)
	if err != nil {
		return err
	}
	if bound.EntryID != turn.EntryID || bound.TaskUID != string(task.UID) {
		return storagev1.ErrConflict
	}
	return p.inspect(ctx)
}

func (p *teammatePass) createTask(ctx context.Context, turn storagev1.TeammateTurn, references teammateReferences) (*corev1alpha1.Task, error) {
	desired := p.buildTurnTask(turn, references)
	err := p.Epochs.AdmitWork(ctx, func(ctx context.Context) error { return p.Create(ctx, desired) })
	if err == nil {
		return desired, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	existing, err := p.turnTask(ctx, turn)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, teammateBlocked(teammateReasonTaskConflict, "A Task without verified provenance uses the turn's name")
	}
	return existing, nil
}

func (p *teammatePass) buildTurnTask(turn storagev1.TeammateTurn, references teammateReferences) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: turn.TaskName, Namespace: p.teammate.Namespace,
			Labels: map[string]string{
				labels.LabelManaged: booleanTrueValue,
				TeammateTaskLabel:   labels.SelectorValue(p.teammate.Name),
			},
			Annotations: map[string]string{
				TeammateEntryAnnotation:                        turn.EntryID,
				labels.AnnotationAgentReadOnly:                 booleanTrueValue,
				labels.AnnotationDisableCoordinationToolInject: booleanTrueValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(p.teammate, corev1alpha1.GroupVersion.WithKind(teammateKind)),
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:         corev1alpha1.TaskTypeAgent,
			AgentRef:     &corev1alpha1.AgentReference{Name: references.agent.Name},
			Prompt:       TeammateTurnPrompt,
			Timeout:      &metav1.Duration{Duration: p.turnTimeout()},
			AgentRuntime: references.runtime.DeepCopy(),
			Workspace:    references.workspace.DeepCopy(),
		},
	}
}

func (p *teammatePass) turnTask(ctx context.Context, turn storagev1.TeammateTurn) (*corev1alpha1.Task, error) {
	task := &corev1alpha1.Task{}
	key := client.ObjectKey{Namespace: p.teammate.Namespace, Name: turn.TaskName}
	if err := p.reader().Get(ctx, key, task); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !p.verifiesTask(task, turn) || (turn.TaskUID != "" && string(task.UID) != turn.TaskUID) {
		return nil, nil
	}
	return task, nil
}

func (p *teammatePass) controlsTask(task *corev1alpha1.Task) bool {
	owner := metav1.GetControllerOf(task)
	return owner != nil && owner.APIVersion == corev1alpha1.GroupVersion.String() && owner.Kind == teammateKind &&
		owner.Name == p.teammate.Name && owner.UID == p.teammate.UID
}

func (p *teammatePass) verifiesTask(task *corev1alpha1.Task, turn storagev1.TeammateTurn) bool {
	return p.controlsTask(task) &&
		task.Labels[TeammateTaskLabel] == labels.SelectorValue(p.teammate.Name) &&
		task.Annotations[TeammateEntryAnnotation] == turn.EntryID &&
		task.Spec.Type == corev1alpha1.TaskTypeAgent && task.Spec.Prompt == TeammateTurnPrompt &&
		task.Spec.SessionRef == nil && task.Spec.Schedule == "" && task.Spec.AgentRef != nil &&
		agentRefKey(task.Namespace, *task.Spec.AgentRef) == p.agentKey()
}

func (p *teammatePass) cancelTask(ctx context.Context, task *corev1alpha1.Task) error {
	if acpTaskCancelRequested(task) {
		return nil
	}
	base := task.DeepCopy()
	if task.Annotations == nil {
		task.Annotations = map[string]string{}
	}
	task.Annotations[labels.AnnotationCancelRequested] = teammateCancelMessage
	return client.IgnoreNotFound(p.Patch(ctx, task, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (p *teammatePass) deleteTask(ctx context.Context, task *corev1alpha1.Task) error {
	if !task.DeletionTimestamp.IsZero() {
		return nil
	}
	uid := task.UID
	return client.IgnoreNotFound(p.Delete(ctx, task, client.Preconditions{UID: &uid}))
}

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"k8s.io/apimachinery/pkg/types"
)

func (d *ACPDispatcher) recoverAbandonedWorkspaceValidation(ctx context.Context, task *corev1alpha1.Task, taskUID types.UID, pool *corev1alpha1.RuntimePool) error {
	if d.Epochs == nil {
		return fmt.Errorf("%w: abandoned validation requires current cleanup ownership", store.ErrConflict)
	}
	owner, err := d.Epochs.CurrentFence(ctx)
	if err != nil {
		return err
	}
	if runtimePoolDedicatedToTeammate(pool) || runtimePoolDedicatedToRoom(pool) || acpTeammateEvidence(task) {
		if err := d.requireRecoveredValidationPool(ctx, task, taskUID, pool); err != nil {
			return err
		}
	}
	runtimeClient, runtimeFence, err := d.runtimePoolRetainedCleanupClient(ctx, task, taskUID, pool, owner, false)
	if err != nil {
		return err
	}
	return d.finishAbandonedWorkspaceValidation(ctx, task, taskUID, runtimeClient, runtimeFence)
}

//nolint:gocyclo // Keep the terminal-authority checks and ordered non-publishing recovery steps in one auditable path.
func (d *ACPDispatcher) finishAbandonedWorkspaceValidation(
	ctx context.Context, task *corev1alpha1.Task, taskUID types.UID,
	runtimeClient *harnessv2.Client, runtimeFence harnessv2.Fence,
) error {
	if d.Epochs == nil || d.Store == nil || runtimeClient == nil || task == nil || task.Status.Execution == nil {
		return fmt.Errorf("%w: abandoned validation requires complete recovery authority", store.ErrConflict)
	}
	execution := task.Status.Execution
	attemptID, err := promptAttemptIDFromTaskUID(task, taskUID)
	if err != nil {
		return err
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	lostRead := attempt.ExecutionState == store.PromptExecutionSucceeded
	switch attempt.ExecutionState {
	case store.PromptExecutionFailed, store.PromptExecutionCancelled, store.PromptExecutionOutcomeUnknown:
		if corev1alpha1.TaskExecutionState(attempt.ExecutionState) != execution.State || !abandonedValidationDelivery(attempt, task) {
			return fmt.Errorf("%w: abandoned validation outcome changed", store.ErrConflict)
		}
	case store.PromptExecutionSucceeded:
		if !retainedReadWorkspaceLost(task, attempt, int64(runtimeFence.ControllerEpoch)) {
			return fmt.Errorf("%w: successful execution requires a confirmed read workspace loss", store.ErrConflict)
		}
	case store.PromptExecutionQueued, store.PromptExecutionReserved,
		store.PromptExecutionSessionStarting, store.PromptExecutionPlanned, store.PromptExecutionSubmitting,
		store.PromptExecutionSubmittedUnknown, store.PromptExecutionAccepted, store.PromptExecutionRunning,
		store.PromptExecutionSettling:
		fallthrough
	default:
		return fmt.Errorf("%w: live execution cannot abandon workspace validation", store.ErrConflict)
	}
	binding := executionBinding(task)
	if binding == nil || attempt.Key.TaskUID != string(taskUID) || attempt.Key.Attempt != int64(execution.Attempt) ||
		attempt.Key.PromptID != execution.PromptID || attempt.RequestDigest != execution.RequestDigest ||
		attempt.BindingDigest != binding.BindingDigest || attempt.SnapshotDigest != binding.Snapshot.Digest ||
		attempt.RuntimeInstanceID != execution.RuntimeInstanceID {
		return fmt.Errorf("%w: abandoned validation does not match the terminal Task attempt", store.ErrConflict)
	}
	if runtimeFence.RuntimeInstanceID != harnessv2.RuntimeInstanceID(execution.RuntimeInstanceID) || runtimeFence.SupervisorBootID != harnessv2.SupervisorBootID(execution.RuntimeSessionSupervisorBootID) ||
		runtimeFence.RuntimeSessionUID != harnessv2.RuntimeSessionUID(execution.RuntimeSessionUID) || runtimeFence.RuntimeSessionGeneration != uint64(execution.RuntimeSessionGeneration) ||
		runtimeFence.RuntimePoolUID != harnessv2.RuntimePoolUID(execution.RuntimePoolUID) || runtimeFence.RuntimeProfileDigest != harnessv2.ProfileDigest(binding.RuntimeProfileDigest) ||
		(task.Spec.SessionRef != nil && (attempt.SessionUID != execution.RuntimeSessionUID || attempt.SessionLeaseGeneration < 1)) {
		return fmt.Errorf("%w: abandoned validation runtime/session fence changed", store.ErrConflict)
	}
	baseline, workspace, err := d.recoveredValidationWorkspace(ctx, task, taskUID)
	if err != nil {
		return err
	}
	fence, err := d.Epochs.CurrentFence(ctx)
	if err != nil {
		return err
	}
	if runtimeFence.ControllerEpoch == 0 || runtimeFence.ControllerEpoch > uint64(fence.Epoch) {
		return fmt.Errorf("%w: abandoned validation runtime epoch is outside current cleanup authority", store.ErrConflict)
	}
	if lostRead && (runtimeFence.ControllerEpoch == uint64(fence.Epoch) || workspace.Intent != harnessv2.WorkspaceIntentRead) {
		return fmt.Errorf("%w: lost read validation requires a prior epoch and a frozen read workspace", store.ErrConflict)
	}
	sessionID := harnessv2.RuntimeSessionID(runtimeSessionID(runtimeFence))
	now := time.Now().UTC()
	request := harnessv2.CancelPromptRequest{
		Protocol: harnessv2.ProtocolVersion,
		Metadata: mutationMetadataForTaskUID(runtimeFence, task, taskUID, "rc-"+strconv.FormatInt(now.UnixNano(), 36), true, runtimeCleanupExpiry(ctx, now.Add(30*time.Second))),
		Reason:   harnessv2.CancelReasonStreamDisconnected, SettlementDeadline: runtimeCleanupExpiry(ctx, now.Add(20*time.Second)),
	}
	if err := sealMutation(&request.Metadata.RequestDigest, request); err != nil {
		return err
	}
	if err := requireAgentRuntimeRecoveryFence(ctx, d.Store, fence); err != nil {
		return err
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return err
	}
	response, err := runtimeClient.CancelPrompt(ctx, sessionID, request)
	if err != nil {
		return fmt.Errorf("observe abandoned prompt settlement: %w", err)
	}
	if !response.SettlementProven || response.Settlement.TerminalEvent != harnessv2.EventCompleted ||
		(lostRead && response.Settlement.Outcome != harnessv2.PromptOutcomeSucceeded) {
		return fmt.Errorf("%w: abandoned validation lacks an exact completed settlement", store.ErrNotReady)
	}
	digest, err := harnessv2.CanonicalPromptSettlementDigest(response.Settlement)
	if err != nil {
		return err
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return err
	}
	deltaRequest := harnessv2.CreateWorkspaceDeltaRequest{
		Protocol: harnessv2.ProtocolVersion,
		Metadata: mutationMetadataForTaskUID(runtimeFence, task, taskUID, "rv-"+strconv.FormatInt(time.Now().UnixNano(), 36), true, runtimeCleanupExpiry(ctx, time.Now().UTC().Add(30*time.Second))),
		DeltaID:  harnessv2.WorkspaceDeltaID("delta-" + execution.PromptID), Intent: workspace.Intent,
		VerifiedBaseline: baseline, PromptSettlementDigest: digest, Limits: acpWorkspaceDeltaLimits(task),
	}
	if err := sealMutation(&deltaRequest.Metadata.RequestDigest, deltaRequest); err != nil {
		return err
	}
	if err := requireAgentRuntimeRecoveryFence(ctx, d.Store, fence); err != nil {
		return err
	}
	if err := store.CallerDeadlineError(ctx); err != nil {
		return err
	}
	delta, err := runtimeClient.CreateWorkspaceDelta(ctx, sessionID, deltaRequest)
	if err != nil {
		return fmt.Errorf("validate abandoned workspace: %w", err)
	}
	if delta.Delta.State == harnessv2.WorkspaceDeltaPrepared {
		if lostRead {
			return fmt.Errorf("%w: read workspace unexpectedly prepared publication", store.ErrConflict)
		}
		finalization, err := abandonedValidationFinalization(task, taskUID, delta.Delta.DeltaID)
		if err != nil {
			return err
		}
		if err := requireAgentRuntimeRecoveryFence(ctx, d.Store, fence); err != nil {
			return err
		}
		if err := d.finalizeRuntimeSessionPublicationForTaskUID(ctx, runtimeClient, sessionID, task, taskUID, runtimeFence, finalization); err != nil {
			return err
		}
	}
	return requireAgentRuntimeRecoveryFence(ctx, d.Store, fence)
}

func (d *ACPDispatcher) requireRecoveredValidationPool(ctx context.Context, task *corev1alpha1.Task, taskUID types.UID, pool *corev1alpha1.RuntimePool) error {
	if pool == nil {
		return fmt.Errorf("%w: abandoned validation requires its original RuntimePool", store.ErrConflict)
	}
	_, plan, err := d.recoveredValidationSnapshot(ctx, task, taskUID)
	if err != nil {
		return err
	}
	selected, err := acpRuntimePlanWithImage(plan, pool.Spec.Runtime.Image)
	if err != nil {
		return fmt.Errorf("%w: abandoned validation RuntimePool plan: %w", store.ErrConflict, err)
	}
	if err := requireACPRuntimePoolTrustDomain(pool, selected); err != nil {
		return fmt.Errorf("%w: abandoned validation RuntimePool trust domain: %w", store.ErrConflict, err)
	}
	return nil
}

func (d *ACPDispatcher) recoveredValidationSnapshot(ctx context.Context, task *corev1alpha1.Task, taskUID types.UID) (agentExecutionSnapshotBody, ACPRuntimePlan, error) {
	fail := func(err error) (agentExecutionSnapshotBody, ACPRuntimePlan, error) {
		return agentExecutionSnapshotBody{}, ACPRuntimePlan{}, err
	}
	if task == nil || task.Status.Execution == nil || d.Snapshots == nil {
		return fail(fmt.Errorf("%w: workspace recovery requires an immutable execution snapshot", store.ErrConflict))
	}
	binding := executionBinding(task)
	if binding == nil || binding.Task.UID != taskUID || binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool {
		return fail(fmt.Errorf("%w: abandoned validation requires a built-in runtime binding", store.ErrConflict))
	}
	digest, err := canonicalAgentExecutionBindingDigest(*binding)
	if err != nil || digest != binding.BindingDigest {
		return fail(fmt.Errorf("%w: workspace recovery binding integrity failed", store.ErrConflict))
	}
	snapshot, err := d.Snapshots.GetAgentExecutionSnapshot(ctx, store.AgentExecutionSnapshotKey{TaskUID: string(taskUID), Digest: binding.Snapshot.Digest})
	if err != nil {
		return fail(err)
	}
	body, err := decodeAgentExecutionSnapshot(snapshot.Body)
	if err != nil {
		return fail(err)
	}
	plan, _, _, err := validateAgentExecutionSnapshot(binding, snapshot, body)
	if err != nil {
		return fail(err)
	}
	if body.ExecutionWorkspace != nil || body.PoolName != task.Status.Execution.RuntimePoolName || body.ProfileDigest != binding.RuntimeProfileDigest {
		return fail(fmt.Errorf("%w: workspace recovery does not match the original managed pool", store.ErrConflict))
	}
	return body, plan, nil
}

func (d *ACPDispatcher) recoveredValidationWorkspace(ctx context.Context, task *corev1alpha1.Task, taskUID types.UID) (harnessv2.WorkspaceBaseline, harnessv2.WorkspaceSpec, error) {
	fail := func(err error) (harnessv2.WorkspaceBaseline, harnessv2.WorkspaceSpec, error) {
		return harnessv2.WorkspaceBaseline{}, harnessv2.WorkspaceSpec{}, err
	}
	body, _, err := d.recoveredValidationSnapshot(ctx, task, taskUID)
	if err != nil {
		return fail(err)
	}
	frozen := task.DeepCopy()
	frozen.Spec.Workspace = body.Workspace.DeepCopy()
	frozen.Spec.SessionRef = body.SessionRef.DeepCopy()
	sourceRef := ""
	var baseline harnessv2.WorkspaceBaseline
	var workspace harnessv2.WorkspaceSpec
	if body.Workspace == nil || strings.TrimSpace(body.Workspace.GitRepo) == "" {
		scope := string(taskUID)
		if body.SessionRef != nil {
			scope = task.Status.Execution.RuntimeSessionUID
		}
		baseline, workspace, err = emptyRuntimeWorkspace(frozen, scope)
		if err != nil {
			return fail(err)
		}
	} else {
		var prepared publisherservice.WorkspacePrepareResponse
		identity := store.ExternalEffectIdentity{Kind: "workspace.prepare", Namespace: task.Namespace, AggregateID: string(taskUID), OperationID: "workspace-prepare-" + task.Status.Execution.PromptID}
		if err := readCommittedWorkspacePreparation(ctx, d.Store, identity, &prepared); err != nil {
			return fail(err)
		}
		if prepared.OperationID != identity.OperationID || prepared.RepositoryID == "" || prepared.SourceRef == "" || prepared.BaselineOID == "" {
			return fail(fmt.Errorf("%w: committed workspace preparation identity is incomplete", store.ErrConflict))
		}
		baseline = harnessv2.WorkspaceBaseline{MergeRevision: body.Workspace.MergeSHA, RepositoryIdentity: prepared.RepositoryID, Revision: prepared.BaselineOID, TreeDigest: prepared.ManifestDigest, Artifact: &prepared.Artifact}
		workspace = harnessv2.WorkspaceSpec{Merge: prepared.Merge, Intent: harnessv2.WorkspaceIntent(effectiveACPWorkspaceIntent(frozen)), Baseline: baseline, RelativeRoot: strings.TrimSpace(body.Workspace.SubPath)}
		sourceRef = prepared.SourceRef
	}
	if err := workspace.Validate(); err != nil {
		return fail(err)
	}
	digest, err := acpRuntimeWorkspaceBindingDigest(sourceRef, workspace)
	if err != nil {
		return fail(fmt.Errorf("%w: recovered baseline differs from the frozen runtime workspace", store.ErrConflict))
	}
	frozenDigest := task.Status.Execution.RuntimeSessionWorkspaceDigest
	if frozenDigest == "" && body.SessionRef == nil {
		return baseline, workspace, nil
	}
	if digest != frozenDigest {
		return fail(fmt.Errorf("%w: recovered baseline differs from the frozen runtime workspace", store.ErrConflict))
	}
	return baseline, workspace, nil
}

func readCommittedWorkspacePreparation(ctx context.Context, effects store.ExternalEffectStore, identity store.ExternalEffectIdentity, into *publisherservice.WorkspacePrepareResponse) error {
	if effects == nil {
		return errors.New("workspace recovery requires durable preparation evidence")
	}
	id, err := identity.CanonicalID()
	if err != nil {
		return err
	}
	effect, err := effects.GetExternalEffect(ctx, id)
	if err != nil {
		return err
	}
	if effect == nil || effect.Identity != identity || effect.State != store.ExternalEffectSucceeded || len(effect.Response) == 0 {
		return fmt.Errorf("%w: workspace preparation evidence is missing or corrupt", store.ErrConflict)
	}
	decoder := json.NewDecoder(bytes.NewReader(effect.Response))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("decode committed workspace preparation: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: workspace preparation has trailing JSON", store.ErrConflict)
	}
	if effect.ResponseDigest != store.CanonicalBytesDigest(effect.Response) {
		original, err := json.Marshal(into)
		if err != nil || effect.ResponseDigest != store.CanonicalBytesDigest(original) {
			return fmt.Errorf("%w: workspace preparation evidence is missing or corrupt", store.ErrConflict)
		}
	}
	return nil
}

func abandonedValidationFinalization(task *corev1alpha1.Task, taskUID types.UID, deltaID harnessv2.WorkspaceDeltaID) (runtimeSessionPublicationFinalization, error) {
	return runtimeSessionDeltaAbandonmentFinalizationForTaskUID(task, taskUID, deltaID, corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateDeliveryConflict, Outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
		Reason: "ExecutionResultUnavailable", Message: "terminal execution has no recoverable result; workspace was not published",
	})
}

func abandonedValidationRecoveryTask(task *corev1alpha1.Task) bool {
	return task != nil && task.Status.Execution != nil && task.Status.Execution.State == corev1alpha1.TaskExecutionStateOutcomeUnknown &&
		abandonedValidationTaskDelivery(task)
}

func abandonedValidationTaskDelivery(task *corev1alpha1.Task) bool {
	if task == nil || task.Status.Delivery == nil {
		return false
	}
	return task.Status.Delivery.State == corev1alpha1.TaskDeliveryStateNotRequested ||
		(task.Status.Execution != nil && task.Status.Execution.State == corev1alpha1.TaskExecutionStateOutcomeUnknown &&
			recoveredValidationConflict(task.Status.Delivery))
}

func abandonedValidationDelivery(attempt *store.PromptAttempt, task *corev1alpha1.Task) bool {
	if attempt == nil || task == nil || task.Status.Delivery == nil {
		return false
	}
	switch attempt.DeliveryState {
	case store.PromptDeliveryNotRequested:
		return task.Status.Delivery.State == corev1alpha1.TaskDeliveryStateNotRequested
	case store.PromptDeliveryConflict:
		return attempt.ExecutionState == store.PromptExecutionOutcomeUnknown && recoveredValidationConflict(task.Status.Delivery)
	case store.PromptDeliveryValidating, store.PromptDeliveryPreparing, store.PromptDeliveryPrepared,
		store.PromptDeliveryPublishing, store.PromptDeliveryVerifying, store.PromptDeliveryVerifiedExact,
		store.PromptDeliveryDeliveredSuperseded, store.PromptDeliveryReadValidated,
		store.PromptDeliveryNoChange, store.PromptDeliveryCancelledBeforePublish,
		store.PromptDeliveryReadOnlyWorkspaceModified, store.PromptDeliveryCredentialBlocked,
		store.PromptDeliveryPublicationOutcomeUnknown:
	}
	return false
}

func recoveredValidationConflict(delivery *corev1alpha1.TaskDeliveryStatus) bool {
	return delivery != nil && delivery.State == corev1alpha1.TaskDeliveryStateDeliveryConflict &&
		delivery.Outcome == corev1alpha1.TaskDeliveryOutcomeDeliveryConflict && delivery.Reason == acpRecoveredWorkspaceLostReason
}

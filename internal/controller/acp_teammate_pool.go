package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

type ACPRuntimeTeammate struct {
	Name string
	UID  types.UID
}

func (t ACPRuntimeTeammate) dedicated() bool { return t != ACPRuntimeTeammate{} }

type agentExecutionSnapshotTeammate struct {
	Name    string `json:"name"`
	UID     string `json:"uid"`
	EntryID string `json:"entryID"`
}

func (t *agentExecutionSnapshotTeammate) runtimeTeammate() ACPRuntimeTeammate {
	if t == nil {
		return ACPRuntimeTeammate{}
	}
	return ACPRuntimeTeammate{Name: t.Name, UID: types.UID(t.UID)}
}

func acpTeammateTaskIdentity(task *corev1alpha1.Task) (*agentExecutionSnapshotTeammate, error) {
	if !acpTeammateEvidence(task) {
		return nil, nil
	}
	ref, ok := acpTeammateTurnReference(task)
	if !ok {
		return nil, errACPTeammateUnverified
	}
	if _, err := teammateRuntimePoolTrustIdentity(ref.TeammateUID); err != nil {
		return nil, errACPTeammateUnverified
	}
	if task.Spec.SessionRef != nil || taskRequestsExecutionWorkspace(task) ||
		effectiveACPWorkspaceIntent(task) != corev1alpha1.WorkspaceIntentRead {
		return nil, errACPTeammateUnsupported
	}
	return &agentExecutionSnapshotTeammate{Name: ref.TeammateName, UID: string(ref.TeammateUID), EntryID: ref.EntryID}, nil
}

func requireFrozenACPTeammateTurn(task *corev1alpha1.Task, frozen *agentExecutionSnapshotTeammate) error {
	if frozen == nil && !acpTeammateEvidence(task) {
		return nil
	}
	ref, ok := acpTeammateTurnReference(task)
	if frozen == nil || !ok || frozen.Name != ref.TeammateName || frozen.UID != string(ref.TeammateUID) || frozen.EntryID != ref.EntryID {
		return errACPTeammateUnverified
	}
	return nil
}

func validateFrozenACPTeammate(body agentExecutionSnapshotBody) error {
	teammate := body.Teammate
	if teammate == nil {
		return nil
	}
	if strings.TrimSpace(teammate.Name) == "" || strings.TrimSpace(teammate.EntryID) == "" {
		return errors.New("frozen Teammate turn identity is incomplete")
	}
	if _, err := teammateRuntimePoolTrustIdentity(types.UID(teammate.UID)); err != nil {
		return fmt.Errorf("validate frozen Teammate turn identity: %w", err)
	}
	if body.SessionRef != nil || body.ExecutionWorkspace != nil || body.GatewayGrant != nil ||
		body.RuntimeProfile.WorkspaceIntent != harnessv2.WorkspaceIntentRead {
		return errors.New("frozen Teammate turn carries an unsupported Session, workspace or Gateway authority")
	}
	return nil
}

func (r *TaskReconciler) freezeACPTeammateTurn(
	ctx context.Context,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	body agentExecutionSnapshotBody,
) (*agentExecutionSnapshotTeammate, error) {
	teammate, err := acpTeammateTaskIdentity(task)
	if err != nil || teammate == nil {
		return nil, err
	}
	body.Teammate = teammate
	if agent == nil || body.MCPConfiguration == nil || validateFrozenACPTeammate(body) != nil {
		return nil, errACPTeammateUnsupported
	}
	bound := &verifiedAgentExecution{
		binding: &corev1alpha1.AgentExecutionBinding{Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace: agent.Namespace, Name: agent.Name, UID: agent.UID,
		}},
		mcpConfiguration: *body.MCPConfiguration,
	}
	if err := r.verifyACPTeammateTurn(ctx, task, bound, ""); err != nil {
		return nil, err
	}
	return teammate, nil
}

func (r *TaskReconciler) verifyACPTeammateTurn(
	ctx context.Context,
	task *corev1alpha1.Task,
	bound *verifiedAgentExecution,
	attemptID string,
) error {
	if !r.TeammateTurns.configured() {
		return errACPTeammateUnsupported
	}
	if r.ControllerEpochManager == nil {
		return errors.New("controller epoch manager is required to verify a teammate turn")
	}
	fence, err := r.ControllerEpochManager.CurrentFence(ctx)
	if err != nil {
		return err
	}
	verifier := &ACPDispatcher{Client: r.Client, APIReader: r.APIReader, TeammateTurns: r.TeammateTurns}
	turn := verifier.newACPTeammateTurn(task, bound, attemptID, fence)
	if turn == nil {
		return errACPTeammateUnverified
	}
	return acpTeammateAdmissionError(task, turn.verify(ctx))
}

func acpTeammateAdmissionError(task *corev1alpha1.Task, err error) error {
	if err == nil || errors.Is(err, errACPTeammateNotReady) {
		return err
	}
	if _, refused := errors.AsType[*acpTeammateRefusal](err); refused {
		return err
	}
	return acpTeammatePublicError(task, err)
}

func (r *TaskReconciler) settleACPTeammateAdmissionError(
	ctx context.Context,
	task *corev1alpha1.Task,
	err error,
) (ctrl.Result, error, bool) {
	if refusal, refused := errors.AsType[*acpTeammateRefusal](err); refused {
		result, failErr := r.failACPPlanningTask(ctx, task, refusal.reason, refusal.message)
		return result, failErr, true
	}
	if errors.Is(err, errACPTeammateNotReady) {
		return ctrl.Result{RequeueAfter: time.Second}, nil, true
	}
	return ctrl.Result{}, nil, false
}

func (r *TaskReconciler) admitQueuedACPTeammateTurn(
	ctx context.Context,
	task *corev1alpha1.Task,
	bound *verifiedAgentExecution,
	attempt *store.PromptAttempt,
) (ctrl.Result, error, bool) {
	if execution := task.Status.Execution; execution != nil && !taskExecutionStateTerminal(execution.State) &&
		execution.State != corev1alpha1.TaskExecutionStateQueued && execution.State != corev1alpha1.TaskExecutionStateReserved {
		if taskExecutionHasRuntimeOrSessionBinding(execution) || bound.externalRuntime != nil {
			return ctrl.Result{}, nil, false
		}
		return acpBackgroundRecheck(time.Second), nil, true
	}
	attemptID := ""
	if attempt != nil {
		attemptID = attempt.ID
	}
	err := r.verifyACPTeammateTurn(ctx, task, bound, attemptID)
	if err == nil {
		return ctrl.Result{}, nil, false
	}
	if result, settleErr, handled := r.settleACPTeammateAdmissionError(ctx, task, err); handled {
		return result, settleErr, true
	}
	return ctrl.Result{}, err, true
}

func acpTeammateRefusalReason(reason corev1alpha1.TaskExecutionReason) bool {
	return reason == errACPTeammateUnverified.reason || reason == errACPTeammateUnsupported.reason ||
		reason == errACPTeammateConfigurationConflict.reason || reason == errACPTeammateInputTooLarge.reason
}

func (d *ACPDispatcher) admitReservableACPTeammateTurn(
	ctx context.Context,
	task *corev1alpha1.Task,
	attemptID string,
	fence store.ControllerEpochFence,
) (bool, error) {
	if !acpTeammateEvidence(task) {
		return true, nil
	}
	verifier := TaskReconciler{
		Client: d.Client, APIReader: d.APIReader, ControllerEpochManager: d.Epochs, AgentExecutionSnapshots: d.Snapshots,
	}
	bound, err := verifier.loadVerifiedBoundExecution(ctx, task, task.Status.AgentExecutionBinding)
	if err == nil {
		err = d.newACPTeammateTurn(task, bound, attemptID, fence).verify(ctx)
	}
	if err == nil {
		return true, nil
	}
	if refusal, refused := errors.AsType[*acpTeammateRefusal](err); refused {
		return false, d.refuseACPTeammateTurn(ctx, task, attemptID, fence, refusal)
	}
	if errors.Is(err, errACPTeammateNotReady) {
		return false, nil
	}
	return false, acpTeammatePublicError(task, err)
}

func acpRuntimePlanWithImage(plan ACPRuntimePlan, image string) (ACPRuntimePlan, error) {
	plan.Image = strings.TrimSpace(image)
	if plan.Room != "" {
		return planRoomRuntimePool(plan)
	}
	if plan.Teammate.dedicated() {
		dedicated, err := PlanTeammateRuntimePool(plan, plan.Teammate.UID)
		if err != nil {
			return ACPRuntimePlan{}, err
		}
		return dedicated.ACPRuntimePlan, nil
	}
	identity, err := acpDomainDigest("runtime-pool-identity", map[string]string{
		acpRuntimePoolIdentityProfileDigestKey: string(plan.Digest), acpRuntimePoolIdentityRuntimeImageKey: plan.Image,
	})
	if err != nil {
		return ACPRuntimePlan{}, err
	}
	plan.PoolName = acpRuntimePoolName(plan.Profile.ProviderKind, harnessv2.ProfileDigest(identity))
	return plan, nil
}

func dedicatedACPRuntimePoolPlan(plan ACPRuntimePlan) (TeammateRuntimePoolPlan, error) {
	dedicated, err := PlanTeammateRuntimePool(plan, plan.Teammate.UID)
	if err != nil {
		return TeammateRuntimePoolPlan{}, err
	}
	if dedicated.PoolName != plan.PoolName {
		return TeammateRuntimePoolPlan{}, errors.New("planned RuntimePool name is not dedicated to the verified Teammate")
	}
	return dedicated, nil
}

func acpRuntimePoolTrustIdentity(namespace string, plan ACPRuntimePlan) (string, error) {
	if plan.Room != "" {
		if err := requirePlannedRoomRuntimePool(plan); err != nil {
			return "", err
		}
		return plan.Room, nil
	}
	if !plan.Teammate.dedicated() {
		return "namespace:" + namespace, nil
	}
	dedicated, err := dedicatedACPRuntimePoolPlan(plan)
	if err != nil {
		return "", err
	}
	return dedicated.TrustIdentity, nil
}

func requireACPRuntimePoolTrustDomain(pool *corev1alpha1.RuntimePool, plan ACPRuntimePlan) error {
	if pool == nil {
		return errors.New("RuntimePool is required to verify its trust domain")
	}
	if plan.Room != "" {
		return requireRoomRuntimePool(pool, plan)
	}
	if runtimePoolDedicatedToRoom(pool) || strings.HasPrefix(pool.Name, roomRuntimePoolNamePrefix) {
		return errors.New("RuntimePool is dedicated to a room and cannot serve this Task")
	}
	if !plan.Teammate.dedicated() {
		if runtimePoolDedicatedToTeammate(pool) || strings.HasPrefix(pool.Name, teammateRuntimePoolNamePrefix) {
			return errors.New("RuntimePool is dedicated to a Teammate and cannot serve this Task")
		}
		return nil
	}
	dedicated, err := dedicatedACPRuntimePoolPlan(plan)
	if err != nil {
		return err
	}
	return RequireTeammateRuntimePool(pool, dedicated)
}

func acpRuntimePoolOwnerReferences(plan ACPRuntimePlan) []metav1.OwnerReference {
	if !plan.Teammate.dedicated() {
		return nil
	}
	return []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: acpTeammateKind,
		Name: plan.Teammate.Name, UID: plan.Teammate.UID,
	}}
}

func (r *TaskReconciler) acpRuntimePoolReader(plan ACPRuntimePlan) client.Reader {
	if plan.Teammate.dedicated() || plan.Room != "" {
		return uncachedReader(r.APIReader, r.Client)
	}
	return r.Client
}

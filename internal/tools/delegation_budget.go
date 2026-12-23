package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

const (
	delegationBudgetMaxChildTasks    = 128
	delegationBudgetMaxChildTurns    = 128000
	delegationBudgetMaxTurnsPerChild = 1000
)

var delegationBudgetConflictBackoff = wait.Backoff{Steps: 8, Duration: 10 * time.Millisecond, Factor: 2, Jitter: 0.5}

func (t *DelegateTaskTool) reserveDelegationBudget(ctx context.Context, dc *delegationContext, child *corev1alpha1.Task) error {
	if dc == nil || dc.parentTask == nil || dc.parentTask.Spec.DelegationBudget == nil {
		return nil
	}
	parent := dc.parentTask
	budget := *parent.Spec.DelegationBudget
	toolCtx := GetToolContext(ctx)
	if toolCtx == nil || !toolCtx.Brokered {
		return fmt.Errorf("a Task with a delegation budget can delegate only through the authenticated Orka broker")
	}
	if err := validateDelegationBudget(budget); err != nil {
		return err
	}
	turns, err := budgetedChildTurns(dc, child)
	if err != nil {
		return err
	}
	if parent.UID == "" || parent.Name == "" || parent.Namespace == "" {
		return fmt.Errorf("a delegation budget reservation requires an immutable parent Task identity")
	}
	reader := toolPolicyReader(ctx, t.k8sClient)
	if err := validateBudgetedParentAgent(ctx, reader, parent); err != nil {
		return err
	}

	err = retry.RetryOnConflict(delegationBudgetConflictBackoff, func() error {
		return t.tryReserveDelegationBudget(ctx, reader, parent, budget, turns)
	})
	if err != nil {
		return fmt.Errorf("reserve delegation budget; no child Task was created: %w", err)
	}
	child.Spec.DelegationBudget = &corev1alpha1.DelegationBudget{}
	return nil
}

func (t *DelegateTaskTool) tryReserveDelegationBudget(
	ctx context.Context,
	reader client.Reader,
	parent *corev1alpha1.Task,
	budget corev1alpha1.DelegationBudget,
	turns int32,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	live := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(parent), live); err != nil {
		return fmt.Errorf("re-read the parent task: %w", err)
	}
	if live.UID != parent.UID {
		return fmt.Errorf("parent Task identity changed")
	}
	if live.Spec.DelegationBudget == nil || *live.Spec.DelegationBudget != budget {
		return fmt.Errorf("parent Task delegation budget changed")
	}
	if err := validateBudgetedParent(live); err != nil {
		return err
	}
	next, err := nextDelegationUsage(budget, live.Status.DelegationUsage, turns)
	if err != nil {
		return err
	}

	updated := live.DeepCopy()
	updated.Status.DelegationUsage = &next
	patch := client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{})
	data, err := patch.Data(updated)
	if err != nil {
		return fmt.Errorf("encode delegation usage: %w", err)
	}
	response := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: live.Name, Namespace: live.Namespace}}
	if err := t.k8sClient.Status().Patch(ctx, response, client.RawPatch(patch.Type(), data)); err != nil {
		if apierrors.IsConflict(err) {
			return err
		}
		return fmt.Errorf("record delegation usage, which may still have been charged: %w", err)
	}
	if response.UID != live.UID || response.ResourceVersion == "" || response.ResourceVersion == live.ResourceVersion ||
		response.Status.DelegationUsage == nil || *response.Status.DelegationUsage != next {
		return fmt.Errorf("the API server did not confirm the recorded delegation usage")
	}
	return nil
}

func validateDelegationBudget(budget corev1alpha1.DelegationBudget) error {
	if budget.MaxChildTasks == 0 && budget.MaxChildTurns == 0 {
		return fmt.Errorf("the Task's delegation budget prohibits creating child Tasks")
	}
	if budget.MaxChildTasks < 1 || budget.MaxChildTasks > delegationBudgetMaxChildTasks ||
		budget.MaxChildTurns < budget.MaxChildTasks || budget.MaxChildTurns > delegationBudgetMaxChildTurns {
		return fmt.Errorf("the Task's delegation budget is invalid")
	}
	return nil
}

func budgetedChildTurns(dc *delegationContext, child *corev1alpha1.Task) (int32, error) {
	if child == nil || dc.targetAgent == nil {
		return 0, fmt.Errorf("budgeted delegation requires a child Task and target Agent")
	}
	runtime := dc.targetAgent.Spec.Runtime
	if child.Spec.Type != corev1alpha1.TaskTypeAgent || runtime == nil || runtime.RuntimeRef != nil || !isBuiltInACPRuntime(runtime.Type) {
		return 0, fmt.Errorf("budgeted delegation requires a target Agent with a built-in ACP runtime")
	}
	if contract := dc.targetAgent.BuiltInContractVersion(); contract != "" && contract != corev1alpha1.AgentRuntimeContractHarnessV2 {
		return 0, fmt.Errorf("budgeted delegation requires a target Agent using %s", corev1alpha1.AgentRuntimeContractHarnessV2)
	}
	if coordination := dc.targetAgent.Spec.Coordination; coordination != nil && coordination.Autonomous {
		return 0, fmt.Errorf("budgeted delegation does not support autonomous target Agents")
	}
	if strings.TrimSpace(child.Spec.Schedule) != "" {
		return 0, fmt.Errorf("budgeted delegation does not support scheduled child Tasks")
	}
	_, retryAnnotated := child.Annotations[labels.AnnotationAutoRetry]
	if dc.args.AutoRetry || retryAnnotated || (child.Spec.RetryPolicy != nil && child.Spec.RetryPolicy.MaxRetries != 0) {
		return 0, fmt.Errorf("budgeted delegation does not support auto_retry or child retries")
	}
	if child.Spec.AgentRuntime == nil || child.Spec.AgentRuntime.MaxTurns == nil {
		return 0, fmt.Errorf("budgeted delegation requires an explicit maxTurns")
	}
	turns := *child.Spec.AgentRuntime.MaxTurns
	if turns < 1 || turns > delegationBudgetMaxTurnsPerChild {
		return 0, fmt.Errorf("budgeted delegation requires maxTurns between 1 and %d", delegationBudgetMaxTurnsPerChild)
	}
	return turns, nil
}

func validateBudgetedParentAgent(ctx context.Context, reader client.Reader, parent *corev1alpha1.Task) error {
	if parent.Spec.AgentRef == nil || strings.TrimSpace(parent.Spec.AgentRef.Name) == "" {
		return fmt.Errorf("budgeted delegation requires a parent Task with agentRef")
	}
	namespace := parent.Namespace
	if value := strings.TrimSpace(parent.Spec.AgentRef.Namespace); value != "" {
		namespace = value
	}
	agent := &corev1alpha1.Agent{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: parent.Spec.AgentRef.Name}, agent); err != nil {
		return fmt.Errorf("failed to get parent agent: %w", err)
	}
	if agent.Spec.Runtime == nil || agent.Spec.Runtime.RuntimeRef != nil || !isBuiltInACPRuntime(agent.Spec.Runtime.Type) {
		return fmt.Errorf("budgeted delegation requires a parent Agent with a built-in ACP runtime")
	}
	if agent.Spec.Coordination == nil || !agent.Spec.Coordination.Enabled {
		return fmt.Errorf("parent agent does not have coordination enabled")
	}
	if agent.Spec.Coordination.Autonomous {
		return fmt.Errorf("budgeted delegation does not support autonomous parent Agents")
	}
	return nil
}

func validateBudgetedParent(parent *corev1alpha1.Task) error {
	if parent.Spec.Type != corev1alpha1.TaskTypeAgent {
		return fmt.Errorf("budgeted delegation requires an agent parent Task")
	}
	if strings.TrimSpace(parent.Spec.Schedule) != "" || parent.Labels[labels.LabelScheduledRun] != "" {
		return fmt.Errorf("budgeted delegation does not support scheduled parent Tasks")
	}
	if parent.Status.Wait != nil || parent.Labels[labels.LabelContinuationOf] != "" ||
		parent.Annotations[labels.AnnotationContinuationOfName] != "" || parent.Annotations[labels.AnnotationContinuationOfUID] != "" {
		return fmt.Errorf("budgeted delegation does not support parked or continuation parent Tasks")
	}
	if _, requested := parent.Annotations[labels.AnnotationCancelRequested]; requested || !parent.DeletionTimestamp.IsZero() {
		return fmt.Errorf("parent task %s is being cancelled; it can delegate no more work", parent.Name)
	}
	phase := parent.Status.Phase
	if phase != corev1alpha1.TaskPhaseRunning || parent.Status.ExecutionOutcome != nil {
		return fmt.Errorf("parent task %s is no longer running; it can delegate no more work", parent.Name)
	}
	if execution := parent.Status.Execution; execution != nil &&
		execution.State != corev1alpha1.TaskExecutionStateSubmitting &&
		execution.State != corev1alpha1.TaskExecutionStateAccepted &&
		execution.State != corev1alpha1.TaskExecutionStateRunning {
		return fmt.Errorf("parent task %s has no active turn; it can delegate no more work", parent.Name)
	}
	return nil
}

func nextDelegationUsage(
	budget corev1alpha1.DelegationBudget,
	usage *corev1alpha1.DelegationUsage,
	turns int32,
) (corev1alpha1.DelegationUsage, error) {
	var current corev1alpha1.DelegationUsage
	if usage != nil {
		current = *usage
		if current.ChildTasks < 1 || current.ChildTasks > budget.MaxChildTasks ||
			current.ChildTurns < current.ChildTasks || current.ChildTurns > budget.MaxChildTurns {
			return corev1alpha1.DelegationUsage{}, fmt.Errorf("recorded delegation usage is invalid")
		}
	}
	childTasks := int64(current.ChildTasks) + 1
	childTurns := int64(current.ChildTurns) + int64(turns)
	if childTasks > int64(budget.MaxChildTasks) {
		return corev1alpha1.DelegationUsage{}, fmt.Errorf("delegation budget exhausted: %d of %d child Tasks used",
			current.ChildTasks, budget.MaxChildTasks)
	}
	if childTurns > int64(budget.MaxChildTurns) {
		return corev1alpha1.DelegationUsage{}, fmt.Errorf("delegation budget exceeded: %d requested turns with %d of %d child turns used",
			turns, current.ChildTurns, budget.MaxChildTurns)
	}
	return corev1alpha1.DelegationUsage{ChildTasks: int32(childTasks), ChildTurns: int32(childTurns)}, nil
}

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	"github.com/orka-agents/orka/internal/store"
)

func workspaceBaseMerge(w *corev1alpha1.WorkspaceConfig) *publisher.BaseMerge {
	if w == nil || w.MergeSHA == "" {
		return nil
	}
	return &publisher.BaseMerge{OID: w.MergeSHA, Ref: "refs/heads/" + strings.TrimPrefix(w.PRBaseBranch, "refs/heads/")}
}

func (d *ACPDispatcher) workspaceMergeAvailable(ctx context.Context, caps *harnessv2.CapabilitiesResponse) bool {
	return caps != nil && caps.SupportsWorkspaceMerge && d.Publisher.SupportsBaseMerge(ctx)
}

func (r *TaskReconciler) MonitorWorkspaceMergeProbe(d *ACPDispatcher) func(context.Context, *corev1alpha1.Task) bool {
	return func(ctx context.Context, task *corev1alpha1.Task) bool {
		if d == nil || r.ACPAdmissionGate.Check() != nil || taskRequestsExecutionWorkspace(task) || validateACPWorkspacePreflight(task) != nil {
			return false
		}
		agent, err := r.resolveAgent(ctx, task)
		if err != nil || agent == nil {
			return false
		}
		agent = withEffectiveBuiltInContract(agent, r.Mode)
		if r.checkBuiltInRuntimeServedByProviderProxy(agent, agentExecutionPathACP) != nil {
			return false
		}
		reader := uncachedReader(r.APIReader, r.Client)
		config, err := resolveACPAgentSessionConfiguration(ctx, reader, task, agent)
		if err != nil {
			return false
		}
		plan, err := PlanACPRuntimeWithConfiguration(task, agent, r.ACPRuntimeImages, config)
		if err != nil || plan.Workspace != nil || !d.Publisher.SupportsBaseMerge(ctx) {
			return false
		}
		pool := &corev1alpha1.RuntimePool{}
		key := client.ObjectKey{Namespace: task.Namespace, Name: plan.PoolName}
		err = reader.Get(ctx, key, pool)
		if apierrors.IsNotFound(err) || (err == nil && pool.DeletionTimestamp.IsZero() && pool.Spec.DesiredReplicas == 0) {
			if _, _, err := r.ensureACPRuntimePool(ctx, task.Namespace, plan); err != nil {
				return false
			}
			err = reader.Get(ctx, key, pool)
		}
		if err != nil || !pool.DeletionTimestamp.IsZero() || pool.Spec.DesiredReplicas == 0 {
			return false
		}
		if _, err := acpRuntimeDeliveryPlanForSelectedPool(plan, pool); err != nil {
			return false
		}
		_, _, _, _, caps, err := d.runtimePoolClientWithCapabilities(ctx, pool, true)
		return err == nil && caps != nil && caps.SupportsWorkspaceMerge
	}
}

func (r *TaskReconciler) monitorMergeTaskRecorded(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	owner := metav1.GetControllerOf(task)
	if owner == nil || owner.Kind != "RepositoryMonitor" {
		return true, nil
	}
	command := task.Annotations[repositoryMonitorIssueAnnotationCommandID]
	if command == "" || r.MonitorStore == nil {
		return false, nil
	}
	id := "repair-" + repositoryMonitorShortHash(command)
	job, err := r.MonitorStore.GetRepairJob(ctx, task.Namespace, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	workspace := task.Spec.Workspace
	if job == nil || job.MonitorName != owner.Name || job.TaskName != task.Name || workspace == nil || job.HeadSHA != workspace.ExpectedRemoteSHA || job.BaseSHA != workspace.MergeSHA || job.BaseBranch != workspace.PRBaseBranch || job.Branch != workspace.PushBranch {
		return false, nil
	}
	mutation, err := r.MonitorStore.GetGitHubMutationRecord(ctx, task.Namespace, repositoryMonitorRepairPushMutationID(id))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return repositoryMonitorRepairTaskIsOriginal(mutation, task), err
}

func (d *ACPDispatcher) mergeDeliberateEdits(ctx context.Context, task *corev1alpha1.Task, attemptID string) ([]string, error) {
	if workspaceBaseMerge(task.Spec.Workspace) == nil {
		return nil, nil
	}
	receipts, ok := d.ResultStore.(store.PromptResultReceiptStore)
	if !ok {
		return nil, fmt.Errorf("base merge requires prompt result receipts")
	}
	receipt, err := receipts.GetPromptResultReceipt(ctx, attemptID)
	if err != nil {
		return nil, err
	}
	if receipt == nil || receipt.AttemptID != attemptID || receipt.Namespace != task.Namespace || receipt.TaskName != task.Name {
		return nil, fmt.Errorf("base merge result identity mismatch")
	}
	version, ok := acpSettlingOperationVersion(receipt.OperationID)
	digest, err := acpSettlingTransitionDigest(attemptID, version, receipt.Data)
	if !ok || err != nil || receipt.OperationDigest != digest {
		return nil, fmt.Errorf("base merge result digest mismatch")
	}
	var result struct {
		DeliberateEdits []string `json:"deliberateEdits"`
	}
	if json.Unmarshal(receipt.Data, &result) != nil {
		return nil, nil
	}
	return result.DeliberateEdits, nil
}

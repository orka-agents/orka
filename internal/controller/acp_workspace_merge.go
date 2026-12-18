package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

func (d *ACPDispatcher) workspaceMergeAvailable(ctx context.Context, caps *harnessv2.CapabilitiesResponse) (bool, error) {
	if caps == nil {
		return false, errors.New("RuntimePool capabilities are unavailable")
	}
	if !caps.SupportsWorkspaceMerge {
		return false, nil
	}
	return d.Publisher.SupportsBaseMerge(ctx)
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

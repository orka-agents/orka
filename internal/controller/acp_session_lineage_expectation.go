/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const acpSessionIdentityProbeUID = "session-identity-probe"

type ACPSessionLineageExpectation struct {
	RuntimeIdentity string
	ConfigDigest    string
}

func (e ACPSessionLineageExpectation) matches(runtimeIdentity, configDigest string) bool {
	return e.RuntimeIdentity == runtimeIdentity && e.ConfigDigest == configDigest
}

func acpSessionLineageConfigDigestFromSnapshot(body agentExecutionSnapshotBody) (string, error) {
	plan := ACPRuntimePlan{Digest: harnessv2.ProfileDigest(body.ProfileDigest), Image: body.RuntimeImage}
	if workspace := body.ExecutionWorkspace; workspace != nil {
		plan.Workspace = &ACPRuntimeWorkspaceBinding{
			ReusePolicy:   corev1alpha1.WorkspaceReusePolicy(workspace.ReusePolicy),
			BindingDigest: workspace.BindingDigest,
		}
	}
	return acpSessionLineageConfigDigest(plan)
}

func (r *TaskReconciler) ExpectedSessionLineage(ctx context.Context, probe *corev1alpha1.Task) (ACPSessionLineageExpectation, error) {
	if probe == nil || probe.Spec.AgentRef == nil || strings.TrimSpace(probe.Spec.AgentRef.Name) == "" {
		return ACPSessionLineageExpectation{}, errors.New("a Task with an Agent reference is required to resolve its Session lineage")
	}
	agentNamespace := strings.TrimSpace(probe.Spec.AgentRef.Namespace)
	if agentNamespace == "" {
		agentNamespace = probe.Namespace
	}
	agent := &corev1alpha1.Agent{}
	key := types.NamespacedName{Namespace: agentNamespace, Name: probe.Spec.AgentRef.Name}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, key, agent); err != nil {
		return ACPSessionLineageExpectation{}, fmt.Errorf("resolve Agent for Session lineage: %w", err)
	}
	task := probe.DeepCopy()
	if task.UID == "" {
		task.UID = acpSessionIdentityProbeUID
	}
	if task.Generation < 1 {
		task.Generation = 1
	}
	agent = withEffectiveBuiltInContract(agent, r.Mode)
	plan := r.planAgentExecution(ctx, task, agent)
	if plan.transientError != nil {
		return ACPSessionLineageExpectation{}, plan.transientError
	}
	if plan.path == agentExecutionPathRejected {
		return ACPSessionLineageExpectation{}, errors.New(plan.rejectionReason)
	}
	if err := validatePlannedRuntimeRefAgentTaskRestrictions(task, agent, plan); err != nil {
		return ACPSessionLineageExpectation{}, err
	}
	if plan.path == agentExecutionPathACP {
		if err := validateAgentRuntimeCeiling(task, agent); err != nil {
			return ACPSessionLineageExpectation{}, err
		}
	}
	if err := r.checkBuiltInRuntimeServedByProviderProxy(agent, plan.path); err != nil {
		return ACPSessionLineageExpectation{}, err
	}
	candidate, err := r.resolveAgentExecutionCandidate(ctx, task, agent)
	if err != nil {
		return ACPSessionLineageExpectation{}, err
	}

	body, err := decodeAgentExecutionSnapshot(candidate.snapshotBody)
	if err != nil {
		return ACPSessionLineageExpectation{}, err
	}

	configDigest, err := acpSessionLineageConfigDigestFromSnapshot(body)
	if err != nil {
		return ACPSessionLineageExpectation{}, err
	}
	return ACPSessionLineageExpectation{RuntimeIdentity: agentExecutionRuntimeIdentity(&candidate.binding), ConfigDigest: configDigest}, nil
}

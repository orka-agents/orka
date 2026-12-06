/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func (r *AgentReconciler) prewarmACPRuntimePool(ctx context.Context, agent *corev1alpha1.Agent) error {
	if !r.shouldPrewarmACPRuntimePool(agent) {
		return nil
	}
	effectiveAgent := withEffectiveBuiltInContract(agent, r.Mode)
	syntheticTask := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: agent.Namespace},
		Spec: corev1alpha1.TaskSpec{
			Type:     corev1alpha1.TaskTypeAgent,
			AgentRef: &corev1alpha1.AgentReference{Name: agent.Name},
		},
	}
	reader := uncachedReader(r.APIReader, r.Client)
	configuration, err := resolveACPAgentSessionConfiguration(ctx, reader, syntheticTask, effectiveAgent)
	if err != nil {
		return nil
	}
	plan, err := PlanACPRuntimeWithConfiguration(syntheticTask, effectiveAgent, r.ACPRuntimeImages, configuration)
	if err != nil {
		return nil
	}
	if plan.PoolName == "" || plan.Image == "" {
		return nil
	}
	existing := &corev1alpha1.RuntimePool{}
	key := types.NamespacedName{Namespace: agent.Namespace, Name: plan.PoolName}
	if err := r.Get(ctx, key, existing); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: agent.Namespace,
			Name:      plan.PoolName,
			Annotations: map[string]string{
				acpRuntimeLastDemandAnnotation: time.Now().UTC().Format(time.RFC3339Nano),
			},
			Labels: map[string]string{
				acpRuntimePoolLabel:    booleanTrueValue,
				acpRuntimeTrustLabel:   agent.Namespace,
				acpRuntimeProfileLabel: strings.TrimPrefix(string(plan.Digest), "sha256:")[:16],
			},
		},
		Spec: corev1alpha1.RuntimePoolSpec{
			TrustDomain: corev1alpha1.RuntimePoolTrustDomain{
				Namespace: agent.Namespace,
				Identity:  "namespace:" + agent.Namespace,
			},
			RuntimeNamespace: strings.TrimSpace(r.ACPRuntimeNamespace),
			Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Image:   plan.Image,
				Profile: RuntimePoolProfileFromPlan(plan),
			},
			DesiredReplicas:         1,
			Capacity:                r.acpRuntimePoolCapacity(),
			ColdStartTimeoutSeconds: corev1alpha1.DefaultRuntimePoolColdStartTimeoutSeconds,
		},
	}
	if err := r.Create(ctx, pool); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("prewarm RuntimePool %s: %w", plan.PoolName, err)
	}
	return nil
}

func (r *AgentReconciler) shouldPrewarmACPRuntimePool(agent *corev1alpha1.Agent) bool {
	if agent == nil || !agent.DeletionTimestamp.IsZero() || agent.Spec.Runtime == nil || agent.Spec.Runtime.RuntimeRef != nil {
		return false
	}
	if !isBuiltInACPProviderRuntime(agent.Spec.Runtime.Type) {
		return false
	}
	if agent.Spec.Model == nil || strings.TrimSpace(agent.Spec.Model.Name) == "" {
		return false
	}
	return r.hasConfiguredACPRuntimeImage(agent.Spec.Runtime.Type)
}

func (r *AgentReconciler) hasConfiguredACPRuntimeImage(runtimeType corev1alpha1.AgentRuntimeType) bool {
	_, image, err := acpRuntimeArtifacts(runtimeType, r.ACPRuntimeImages)
	return err == nil && ACPRuntimeImageAvailable(image)
}

func (r *AgentReconciler) acpRuntimePoolCapacity() *corev1alpha1.RuntimePoolCapacitySpec {
	maxSessions := r.ACPRuntimePoolCapacity.MaxResidentSessions
	maxPrompts := r.ACPRuntimePoolCapacity.MaxRunningPrompts
	if maxSessions <= 0 {
		maxSessions = corev1alpha1.DefaultRuntimePoolMaxResidentSessions
	}
	if maxPrompts <= 0 {
		maxPrompts = corev1alpha1.DefaultRuntimePoolMaxRunningPrompts
	}
	if maxPrompts > maxSessions {
		maxPrompts = maxSessions
	}
	return &corev1alpha1.RuntimePoolCapacitySpec{
		MaxResidentSessions: maxSessions,
		MaxRunningPrompts:   maxPrompts,
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
)

func TestAgentReconcilerPrewarmsBuiltInACPRuntimePool(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "codex-prewarm",
			Namespace:  "default",
			UID:        types.UID("agent-uid-1"),
			Generation: 1,
		},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: "gpt-5.4"},
			SystemPrompt: &corev1alpha1.PromptSource{
				Inline: "You are a helpful coding assistant.",
			},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type:            corev1alpha1.AgentRuntimeCodex,
				ContractVersion: &contract,
			},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(agent).
		WithStatusSubresource(agent, &corev1alpha1.RuntimePool{}).
		Build()

	images := ACPRuntimeImages{
		Codex: "ghcr.io/orka-agents/orka/acp-codex-runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	reconciler := &AgentReconciler{
		Client:              k8sClient,
		APIReader:           k8sClient,
		Scheme:              scheme,
		Mode:                executionmode.HarnessV2,
		ACPRuntimeImages:    images,
		ACPRuntimeNamespace: "orka-runtimes",
		ACPRuntimePoolCapacity: corev1alpha1.RuntimePoolCapacitySpec{
			MaxResidentSessions: 4,
			MaxRunningPrompts:   2,
		},
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var pools corev1alpha1.RuntimePoolList
	if err := k8sClient.List(context.Background(), &pools); err != nil {
		t.Fatalf("List RuntimePools error = %v", err)
	}
	if len(pools.Items) != 1 {
		t.Fatalf("got %d prewarmed RuntimePools, want 1", len(pools.Items))
	}
	pool := pools.Items[0]
	if pool.Spec.DesiredReplicas != 1 {
		t.Fatalf("pool.Spec.DesiredReplicas = %d, want 1", pool.Spec.DesiredReplicas)
	}
	if pool.Spec.RuntimeNamespace != "orka-runtimes" {
		t.Fatalf("pool.Spec.RuntimeNamespace = %q, want orka-runtimes", pool.Spec.RuntimeNamespace)
	}
	if pool.Spec.Runtime.Image != images.Codex {
		t.Fatalf("pool.Spec.Runtime.Image = %q, want %q", pool.Spec.Runtime.Image, images.Codex)
	}
	if pool.Spec.Capacity == nil || pool.Spec.Capacity.MaxResidentSessions != 4 || pool.Spec.Capacity.MaxRunningPrompts != 2 {
		t.Fatalf("unexpected pool capacity: %#v", pool.Spec.Capacity)
	}
	if pool.Annotations[acpRuntimeLastDemandAnnotation] == "" {
		t.Fatal("expected last-demand annotation to be populated on prewarmed RuntimePool")
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name},
	}); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	pools = corev1alpha1.RuntimePoolList{}
	if err := k8sClient.List(context.Background(), &pools); err != nil {
		t.Fatalf("List RuntimePools after second reconcile error = %v", err)
	}
	if len(pools.Items) != 1 {
		t.Fatalf("second reconcile changed RuntimePool count to %d, want 1", len(pools.Items))
	}
}

func TestAgentReconcilerSkipsPrewarmWithoutConfiguredImageOrForExternalRuntime(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contract := corev1alpha1.AgentRuntimeContractHarnessV2
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "codex-no-image",
			Namespace:  "default",
			UID:        types.UID("agent-uid-2"),
			Generation: 1,
		},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: "gpt-5.4"},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type:            corev1alpha1.AgentRuntimeCodex,
				ContractVersion: &contract,
			},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(agent).
		WithStatusSubresource(agent, &corev1alpha1.RuntimePool{}).
		Build()

	reconciler := &AgentReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    scheme,
		Mode:      executionmode.HarnessV2,
	}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var pools corev1alpha1.RuntimePoolList
	if err := k8sClient.List(context.Background(), &pools); err != nil {
		t.Fatalf("List RuntimePools error = %v", err)
	}
	if len(pools.Items) != 0 {
		t.Fatalf("got %d RuntimePools without configured runtime image, want 0", len(pools.Items))
	}
}

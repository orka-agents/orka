/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func TestProviderProxyInEntraModeRefusesOnlyBuiltInClaude(t *testing.T) {
	r := newUnitReconciler(newTestScheme())
	agentFor := func(runtime corev1alpha1.AgentRuntimeType) *corev1alpha1.Agent {
		return &corev1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: defaultNS},
			Spec:       corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{Type: runtime}},
		}
	}
	for name, tc := range map[string]struct {
		entraIdentity string
		runtime       corev1alpha1.AgentRuntimeType
		path          agentExecutionPath
		refuse        bool
	}{
		"claude in Entra mode":            {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeClaude, path: agentExecutionPathACP, refuse: true},
		"codex in Entra mode":             {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeCodex, path: agentExecutionPathACP},
		"copilot in Entra mode":           {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeCopilot, path: agentExecutionPathACP},
		"opencode in Entra mode":          {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeOpencode, path: agentExecutionPathACP},
		"claude without Entra mode":       {runtime: corev1alpha1.AgentRuntimeClaude, path: agentExecutionPathACP},
		"external runtime in Entra mode":  {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeClaude, path: agentExecutionPathExternal},
		"rejected plan stays as rejected": {entraIdentity: "models", runtime: corev1alpha1.AgentRuntimeClaude, path: agentExecutionPathRejected},
	} {
		t.Run(name, func(t *testing.T) {
			r.ACPProviderProxyEntraIdentity = tc.entraIdentity
			err := r.checkBuiltInRuntimeServedByProviderProxy(agentFor(tc.runtime), tc.path)
			if tc.refuse != (err != nil) {
				t.Fatalf("check = %v, want refused=%v", err, tc.refuse)
			}
			if tc.refuse && !strings.Contains(err.Error(), "Anthropic Messages API") {
				t.Fatalf("check = %v, want the reason to name the Messages API", err)
			}
		})
	}
}

func TestClaudeAgentTaskFailsWhileTheProviderProxyUsesEntra(t *testing.T) {
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: defaultNS},
		Spec: corev1alpha1.AgentSpec{Runtime: &corev1alpha1.AgentCLIRuntime{
			Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
		}},
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "review", Namespace: defaultNS},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, AgentRef: &corev1alpha1.AgentReference{Name: agent.Name}, Prompt: "review",
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending},
	}
	r := newUnitReconciler(newTestScheme(), task, agent)
	r.ACPProviderProxyEntraIdentity = "models"

	if _, err := r.handlePending(context.Background(), task); err != nil {
		t.Fatalf("handlePending() error = %v", err)
	}
	updated := &corev1alpha1.Task{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: task.Name, Namespace: task.Namespace}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != corev1alpha1.TaskPhaseFailed || !strings.Contains(updated.Status.Message, "Anthropic Messages API") {
		t.Fatalf("task = %s %q, want Failed naming the Messages API", updated.Status.Phase, updated.Status.Message)
	}
	assertNoJobsForTask(t, r, task)
}

func TestProviderProxyInEntraModeRefusesOnlyBoundBuiltInClaude(t *testing.T) {
	for name, tc := range map[string]struct {
		entraIdentity string
		backend       corev1alpha1.AgentExecutionBackend
		runtime       corev1alpha1.AgentRuntimeType
		refuse        bool
	}{
		"claude in Entra mode": {
			entraIdentity: "models", backend: corev1alpha1.AgentExecutionBackendRuntimePool, runtime: corev1alpha1.AgentRuntimeClaude, refuse: true,
		},
		"codex in Entra mode": {
			entraIdentity: "models", backend: corev1alpha1.AgentExecutionBackendRuntimePool, runtime: corev1alpha1.AgentRuntimeCodex,
		},
		"claude without Entra mode": {
			backend: corev1alpha1.AgentExecutionBackendRuntimePool, runtime: corev1alpha1.AgentRuntimeClaude,
		},
		"external endpoint in Entra mode": {
			entraIdentity: "models", backend: corev1alpha1.AgentExecutionBackendExternalEndpoint, runtime: corev1alpha1.AgentRuntimeClaude,
		},
	} {
		t.Run(name, func(t *testing.T) {
			binding := &corev1alpha1.AgentExecutionBinding{
				Backend: tc.backend, RuntimeType: tc.runtime,
				Agent: &corev1alpha1.AgentExecutionAgentRef{Name: "reviewer"},
			}
			err := checkBoundRuntimeServedByProviderProxy(tc.entraIdentity, binding)
			if tc.refuse != (err != nil) {
				t.Fatalf("check = %v, want refused=%v", err, tc.refuse)
			}
			if tc.refuse && !strings.Contains(err.Error(), `agent "reviewer"`) {
				t.Fatalf("check = %v, want the reason to name the bound Agent", err)
			}
		})
	}
}

func TestACPDispatcherRefusesClaudeQueuedBeforeProxyEntraMode(t *testing.T) {
	fixture := newACPQueuePlanningFailureFixtureForRuntime(t, corev1alpha1.AgentRuntimeClaude)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queued, attempt := fixture.queueValidTask(t, ctx)
	dispatcher := &ACPDispatcher{
		Client: fixture.kubeClient, Store: fixture.controlStore, Epochs: fixture.epochs,
		ACPProviderProxyEntraIdentity: "models",
	}
	if reserved, _, err := dispatcher.reserveTask(ctx, queued); err != nil || reserved != nil {
		t.Fatalf("reserveTask() = %v, %v; want no runtime admission", reserved, err)
	}
	persisted, err := fixture.controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.ExecutionState != store.PromptExecutionFailed || persisted.TerminalReason != string(acpInvalidRuntimeProfileReason) ||
		!strings.Contains(persisted.OutcomeMarker, "Anthropic Messages API") {
		t.Fatalf("PromptAttempt = %s/%s: %q; want InvalidRuntimeProfile", persisted.ExecutionState, persisted.TerminalReason, persisted.OutcomeMarker)
	}
	updated := &corev1alpha1.Task{}
	if err := fixture.kubeClient.Get(ctx, client.ObjectKeyFromObject(queued), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != corev1alpha1.TaskPhaseFailed || updated.Status.Execution == nil ||
		updated.Status.Execution.Reason != acpInvalidRuntimeProfileReason {
		t.Fatalf("Task status = %#v, want Failed/InvalidRuntimeProfile", updated.Status)
	}
}

func TestACPQueueRecoversDurableWorkspaceFailureBeforeRejectingClaude(t *testing.T) {
	fixture := newACPQueuePlanningFailureFixtureForRuntime(t, corev1alpha1.AgentRuntimeClaude)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queued, _ := fixture.queueValidTask(t, ctx)
	const reason = corev1alpha1.TaskExecutionReason("InvalidWorkspace")
	const message = "workspace planning failed before Entra mode was enabled"
	if _, err := fixture.reconciler.settleACPPlanningFailureAttempt(ctx, queued, reason, message); err != nil {
		t.Fatal(err)
	}
	fixture.reconciler.ACPProviderProxyEntraIdentity = "models"
	if _, err := fixture.reconciler.queueACPRuntimeTask(ctx, queued, fixture.agent); err != nil {
		t.Fatal(err)
	}
	updated := &corev1alpha1.Task{}
	if err := fixture.kubeClient.Get(ctx, client.ObjectKeyFromObject(queued), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != corev1alpha1.TaskPhaseFailed || updated.Status.Execution == nil ||
		updated.Status.Execution.Reason != reason || updated.Status.Message != message {
		t.Fatalf("Task status = %#v, want the canonical InvalidWorkspace failure", updated.Status)
	}
}

func TestClaudeTaskBoundBeforeEntraModeFailsBeforeItIsQueued(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := bindingTestTask()
	task.Status.Phase = corev1alpha1.TaskPhasePending
	agent := bindingTestAgent()
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeClaude
	r, _ := newBindingTestReconciler(t, task, bindingTestNamespace(), agent.DeepCopy())
	r.ACPRuntimeImages = ACPRuntimeImages{Claude: "docker.io/example/claude@sha256:" + strings.Repeat("a", 64)}
	if _, err, handled := r.ensureAgentExecutionBinding(ctx, task.DeepCopy(), agent); err != nil || handled {
		t.Fatalf("binding before Entra mode = handled=%v err=%v", handled, err)
	}
	bound := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), bound); err != nil {
		t.Fatal(err)
	}
	if bound.Status.AgentExecutionBinding == nil || bound.Status.AgentExecutionBinding.RuntimeType != corev1alpha1.AgentRuntimeClaude {
		t.Fatalf("binding = %#v, want a claude binding", bound.Status.AgentExecutionBinding)
	}

	r.ACPProviderProxyEntraIdentity = "models"
	if _, err := r.handlePending(ctx, bound); err != nil {
		t.Fatalf("handlePending() error = %v", err)
	}
	updated := &corev1alpha1.Task{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(task), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != corev1alpha1.TaskPhaseFailed || !strings.Contains(updated.Status.Message, "Anthropic Messages API") {
		t.Fatalf("task = %s %q, want Failed naming the Messages API", updated.Status.Phase, updated.Status.Message)
	}
	if updated.Status.Execution == nil || updated.Status.Execution.Reason != "InvalidRuntimeProfile" {
		t.Fatalf("execution = %#v, want a failed InvalidRuntimeProfile planning outcome", updated.Status.Execution)
	}
}

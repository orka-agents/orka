package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	gatedAskSafeAnswer = `{"answer":"It keeps the last field."}`
	gatedAskHostedTool = "web_search"
)

func (e *gatedAskTestEnv) bindTask(t *testing.T, name string, change func(*corev1alpha1.AgentExecutionBinding)) {
	t.Helper()
	ctx := context.Background()
	var task corev1alpha1.Task
	if err := e.reconciler.Get(ctx, types.NamespacedName{Namespace: e.monitor.Namespace, Name: name}, &task); err != nil {
		t.Fatalf("get task: %v", err)
	}
	var agent corev1alpha1.Agent
	if err := e.reconciler.Get(ctx, types.NamespacedName{Namespace: e.monitor.Namespace, Name: task.Spec.AgentRef.Name}, &agent); err != nil {
		t.Fatalf("get researcher: %v", err)
	}
	binding := &corev1alpha1.AgentExecutionBinding{
		SchemaVersion:   1,
		ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2,
		Backend:         corev1alpha1.AgentExecutionBackendRuntimePool,
		Task:            corev1alpha1.AgentExecutionBindingTaskRef{NamespaceUID: "namespace-uid", UID: task.UID, BoundSpecGeneration: task.Generation},
		Agent:           &corev1alpha1.AgentExecutionAgentRef{Namespace: agent.Namespace, Name: agent.Name, UID: agent.UID, Generation: agent.Generation},
		RuntimeType:     agent.Spec.Runtime.Type,
		BoundAt:         metav1.Now(),
	}
	if change != nil {
		change(binding)
	}
	if binding.BindingDigest == "" {
		digest, err := canonicalAgentExecutionBindingDigest(*binding)
		if err != nil {
			t.Fatalf("binding digest: %v", err)
		}
		binding.BindingDigest = digest
	}
	task.Status.AgentExecutionBinding = binding
	if err := e.reconciler.Status().Update(ctx, &task); err != nil {
		t.Fatalf("bind task: %v", err)
	}
}

func useGatedAskOpenCode(agent *corev1alpha1.Agent) {
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeOpencode
	agent.Spec.Model = &corev1alpha1.ModelConfig{Name: "openai/test-model", ContextWindow: new(int32(32000)), MaxTokens: new(int32(4000))}
}

func TestRepositoryMonitorGatedAskPostsAnswersFromProvenRuntimes(t *testing.T) {
	for name, change := range map[string]func(*corev1alpha1.Agent){
		"claude":   nil,
		"opencode": useGatedAskOpenCode,
		"default web tools replaced by the ask preset": func(agent *corev1alpha1.Agent) {
			agent.Spec.Runtime.DefaultAllowedTools = []string{providerNativeToolRead, providerNativeToolWebSearch, providerNativeToolBash}
		},
		"external tool turned off": func(agent *corev1alpha1.Agent) {
			agent.Spec.Tools = []corev1alpha1.ToolReference{{Name: gatedAskHostedTool, Enabled: new(false)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			if change != nil {
				env.updateResearcher(t, change)
			}
			task := env.start(t)
			env.bindTask(t, task.Name, nil)
			env.finishTask(t, task.Name, corev1alpha1.TaskPhaseSucceeded, gatedAskSafeAnswer)
			if env.reconcile(t) {
				t.Fatal("an answered ask must not stay pending")
			}
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want one", len(replies))
			}
		})
	}
}

func TestRepositoryMonitorGatedAskWithholdsAnswersFromUnprovenRuntimes(t *testing.T) {
	for name, change := range map[string]func(*corev1alpha1.AgentExecutionBinding){
		"ran on codex before the researcher was switched back": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.RuntimeType = corev1alpha1.AgentRuntimeCodex
		},
		"ran on an external runtime": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Backend = corev1alpha1.AgentExecutionBackendExternalEndpoint
			binding.RuntimeType = ""
			binding.RuntimeRef = &corev1alpha1.AgentExecutionRuntimeRef{Name: "external", UID: "external-uid", Generation: 1}
		},
		"ran on another version of the researcher": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Agent.Generation++
		},
		"ran on a replaced researcher": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Agent.UID = "earlier-uid"
		},
		"ran on another Agent": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Agent.Name = "planner"
		},
		"binding without an Agent": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Agent = nil
		},
		"binding for another Task": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Task.UID = "another-uid"
		},
		"binding for another Task version": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.Task.BoundSpecGeneration++
		},
		"binding digest does not match": func(binding *corev1alpha1.AgentExecutionBinding) {
			binding.BindingDigest = "sha256:" + strings.Repeat("a", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			task := env.start(t)
			env.bindTask(t, task.Name, change)
			env.finishTask(t, task.Name, corev1alpha1.TaskPhaseSucceeded, gatedAskSafeAnswer)
			env.requireWithheld(t)
		})
	}
}

func TestRepositoryMonitorAskWithoutAnExecutionBinding(t *testing.T) {
	for name, gated := range map[string]bool{"gated": true, "ungated": false} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			if !gated {
				env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
			}
			task := env.start(t)
			env.finishTask(t, task.Name, corev1alpha1.TaskPhaseSucceeded, gatedAskSafeAnswer)
			if gated {
				env.requireWithheld(t)
				return
			}
			env.reconcile(t)
			if replies := env.github.replyBodies(); len(replies) != 1 {
				t.Fatalf("replies = %d, want one", len(replies))
			}
		})
	}
}

func TestRepositoryMonitorAskWithAnExternalToolStartsOnlyUngated(t *testing.T) {
	for name, gated := range map[string]bool{"gated": true, "ungated": false} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			if !gated {
				env.monitor.Spec.Policy.AskReplyPolicySecretRef = nil
			}
			env.updateResearcher(t, func(agent *corev1alpha1.Agent) {
				agent.Spec.Tools = []corev1alpha1.ToolReference{{Name: gatedAskHostedTool}}
			})
			if !gated {
				env.start(t)
				return
			}
			env.queue(t)
			env.reconcile(t)
			if tasks := env.tasks(t); len(tasks) != 0 {
				t.Fatalf("tasks = %d, want none", len(tasks))
			}
			if action := env.action(t, gatedAskID); action.Status != repositoryMonitorWorkActionStatusBlocked || action.BlockedReason != repositoryMonitorAskPolicyToolsReason {
				t.Fatalf("action status = %q reason = %q, want blocked: %q", action.Status, action.BlockedReason, repositoryMonitorAskPolicyToolsReason)
			}
		})
	}
}

func TestRepositoryMonitorAskRuntimeReason(t *testing.T) {
	for name, tc := range map[string]struct {
		agent func(*corev1alpha1.Agent)
		task  func(*corev1alpha1.Task)
		want  string
	}{
		"claude":   {},
		"opencode": {agent: useGatedAskOpenCode},
		"toolbox that a shell-free ask cannot run": {agent: func(agent *corev1alpha1.Agent) {
			agent.Spec.Runtime.Toolboxes = []corev1alpha1.AgentToolbox{{Image: "registry.example/tools@sha256:" + strings.Repeat("a", 64)}}
		}},
		"no runtime": {
			agent: func(agent *corev1alpha1.Agent) { agent.Spec.Runtime = nil }, want: repositoryMonitorAskPolicyRuntimeReason,
		},
		"codex": {
			agent: func(agent *corev1alpha1.Agent) { agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex }, want: repositoryMonitorAskPolicyRuntimeReason,
		},
		"copilot": {
			agent: func(agent *corev1alpha1.Agent) { agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCopilot }, want: repositoryMonitorAskPolicyRuntimeReason,
		},
		"external runtime": {
			agent: func(agent *corev1alpha1.Agent) {
				agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "external"}}
			},
			want: repositoryMonitorAskPolicyRuntimeReason,
		},
		"brokered web tool": {
			task: func(task *corev1alpha1.Task) {
				task.Spec.AgentRuntime.AllowedTools = append(task.Spec.AgentRuntime.AllowedTools, gatedAskHostedTool)
			},
			want: repositoryMonitorAskPolicyToolsReason,
		},
		"native web tool": {
			task: func(task *corev1alpha1.Task) {
				task.Spec.AgentRuntime.AllowedTools = []string{providerNativeToolRead, providerNativeToolWebFetch}
			},
			want: repositoryMonitorAskPolicyToolsReason,
		},
		"shell": {
			task: func(task *corev1alpha1.Task) {
				task.Spec.AgentRuntime.AllowedTools = []string{providerNativeToolRead, providerNativeToolBash}
			},
			want: repositoryMonitorAskPolicyToolsReason,
		},
		"unrestricted native tools": {
			task: func(task *corev1alpha1.Task) { task.Spec.AgentRuntime = nil }, want: repositoryMonitorAskPolicyToolsReason,
		},
	} {
		t.Run(name, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("ask-runtime")
			agent := repositoryMonitorControllerTestAgent("researcher", corev1alpha1.AgentRuntimeClaude, "")
			task := (&RepositoryMonitorReconciler{}).buildRepositoryMonitorAskTask(monitor, &store.CommandEvent{ID: gatedAskID},
				&repositoryMonitorAskTarget{Kind: repositoryMonitorIssueKind, Number: 77}, "orka-agents", "orka", corev1alpha1.AgentReference{Name: agent.Name}, nil)
			if tc.agent != nil {
				tc.agent(agent)
			}
			if tc.task != nil {
				tc.task(task)
			}
			if got := repositoryMonitorAskRuntimeReason(task, agent); got != tc.want {
				t.Fatalf("repositoryMonitorAskRuntimeReason() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRepositoryMonitorGatedAskRejectsChangedRuntimeAtBinding(t *testing.T) {
	env := newGatedAskTestEnv(t)
	task := env.start(t)
	task.UID = "ask-uid"
	task.Generation = 1
	agent := repositoryMonitorControllerTestAgent("researcher", corev1alpha1.AgentRuntimeCodex, "")
	r, _ := newBindingTestReconciler(t)
	_, err := r.resolveAgentExecutionCandidate(t.Context(), task, agent)
	if err == nil || !strings.Contains(err.Error(), repositoryMonitorAskPolicyRuntimeReason) {
		t.Fatalf("expected binding to refuse the switched runtime, got %v", err)
	}
}

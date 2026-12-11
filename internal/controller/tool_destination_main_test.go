/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"os"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	workerexecutor "github.com/orka-agents/orka/internal/worker"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestMain(m *testing.M) {
	workerexecutor.SetAllowPrivateToolEndpoints(true)
	os.Exit(m.Run())
}

func validatedToolStatus(generation int64) corev1alpha1.ToolStatus {
	return corev1alpha1.ToolStatus{Conditions: []metav1.Condition{{
		Type: corev1alpha1.ToolConditionAvailable, Status: metav1.ConditionTrue,
		Reason: "EndpointReachable", ObservedGeneration: generation, LastTransitionTime: metav1.Now(),
	}}}
}

func createValidatedTool(t *testing.T, c client.Client, tool *corev1alpha1.Tool) error {
	t.Helper()
	if err := c.Create(t.Context(), tool); err != nil {
		return err
	}
	tool.Status = validatedToolStatus(tool.Generation)
	return c.Status().Update(t.Context(), tool)
}

func TestJobBuilderControlsPrivateToolEndpointAllowance(t *testing.T) {
	job := func() *batchv1.Job {
		return &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker", Env: []corev1.EnvVar{{Name: workerenv.AllowPrivateToolEndpoints, Value: "true"}},
		}}}}}}
	}
	value := func(job *batchv1.Job) (string, bool) {
		for _, env := range job.Spec.Template.Spec.Containers[0].Env {
			if env.Name == workerenv.AllowPrivateToolEndpoints {
				return env.Value, true
			}
		}
		return "", false
	}

	denied := job()
	(&JobBuilder{}).addTransactionTokenSecret(denied, nil)
	if got, ok := value(denied); !ok || got != "false" {
		t.Fatalf("allowance env = %q, want an explicit false that shadows any envFrom source", got)
	}
	allowed := job()
	allowed.Spec.Template.Spec.Containers[0].Env = nil
	(&JobBuilder{AllowPrivateToolEndpoints: true}).addTransactionTokenSecret(allowed, nil)
	if got, ok := value(allowed); !ok || got != "true" {
		t.Fatalf("allowance env = %q, want true", got)
	}
	stripConfinedTaskOutboundEnv(allowed, true)
	if got, ok := value(allowed); !ok || got != "false" {
		t.Fatalf("allowance env = %q, want false for a confined task", got)
	}
}

func TestJobBuilderShadowsAgentSecretPrivateToolEndpointAllowance(t *testing.T) {
	builder := setupJobBuilder()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: testTask, Namespace: defaultNS, UID: "private-tool-allowance-task"},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAI,
			AI:   &corev1alpha1.AISpec{Provider: "openai", Model: "task-model", Prompt: "hello"},
			Env:  []corev1.EnvVar{{Name: workerenv.AllowPrivateToolEndpoints, Value: "true"}},
		},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "private-tool-allowance-agent", Namespace: defaultNS},
		Spec:       corev1alpha1.AgentSpec{SecretRef: &corev1.LocalObjectReference{Name: testAgentSecretName}},
	}
	job, err := builder.Build(context.Background(), task, agent, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	container := job.Spec.Template.Spec.Containers[0]
	if !hasAgentEnvFromSecret(container.EnvFrom) {
		t.Fatal("missing direct Agent Secret EnvFrom")
	}
	values := []string{}
	for _, env := range container.Env {
		if env.Name == workerenv.AllowPrivateToolEndpoints {
			if env.ValueFrom != nil {
				t.Fatal("allowance env must be a literal")
			}
			values = append(values, env.Value)
		}
	}
	if len(values) != 1 || values[0] != "false" {
		t.Fatalf("allowance env values = %q, want exactly one explicit false", values)
	}
}

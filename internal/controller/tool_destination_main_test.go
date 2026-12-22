/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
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
	if got, ok := value(denied); ok {
		t.Fatalf("allowance env = %q, want it removed when the controller does not allow private endpoints", got)
	}
	allowed := job()
	allowed.Spec.Template.Spec.Containers[0].Env = nil
	(&JobBuilder{AllowPrivateToolEndpoints: true}).addTransactionTokenSecret(allowed, nil)
	if got, ok := value(allowed); !ok || got != "true" {
		t.Fatalf("allowance env = %q, want true", got)
	}
	stripConfinedTaskOutboundEnv(allowed, true)
	if got, ok := value(allowed); ok {
		t.Fatalf("allowance env = %q, want it removed for a confined task", got)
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
	if len(values) != 1 || values[0] != "" {
		t.Fatalf("allowance env values = %q, want exactly one empty literal that shadows the Agent Secret", values)
	}
}

func TestRegistryACPMCPToolExecutorRechecksToolValidationWhenTheCallRuns(t *testing.T) {
	request, _ := testMCPBrokerRequest(t, harnessv2.MCPToolEffectConsequential)
	request.Call.ToolName = "custom_tool"
	request.Call.Arguments = json.RawMessage(`{"value":"x"}`)
	request.Metadata.OperationID = "mcp-custom-operation"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(acpMCPTestOKBody))
	}))
	t.Cleanup(upstream.Close)
	tool := &corev1alpha1.Tool{
		ObjectMeta: metav1.ObjectMeta{Name: "custom_tool", Namespace: request.Namespace},
		Spec: corev1alpha1.ToolSpec{
			Description: "custom write", BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassWrite,
			Parameters: &apiextensionsJSONForMCPTest,
			HTTP:       &corev1alpha1.HTTPExecution{URL: upstream.URL, Method: http.MethodPost},
		},
		Status: validatedToolStatus(0),
	}
	descriptor, err := customACPMCPToolDescriptor(tool)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: acpDispatcherTestTaskName, Namespace: request.Namespace, UID: acpDispatcherTaskUID,
	}}
	ctx := withACPMCPAuthenticatedTask(context.Background(), ACPMCPAuthenticatedTask{
		Name: task.Name, Namespace: task.Namespace, UID: string(task.UID),
	})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tool, task).WithStatusSubresource(&corev1alpha1.Tool{}).Build()
	executor := RegistryACPMCPToolExecutor{Reader: reader, KubeClient: k8sfake.NewSimpleClientset(), HTTPClient: upstream.Client()}

	call, err := executor.prepareACPMCPTool(ctx, request, descriptor)
	if err != nil {
		t.Fatalf("prepareACPMCPTool() error = %v", err)
	}
	live := &corev1alpha1.Tool{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tool), live); err != nil {
		t.Fatal(err)
	}
	live.Status.Conditions[0].Status = metav1.ConditionFalse
	live.Status.Conditions[0].Reason = corev1alpha1.ToolReasonInvalidConfiguration
	if err := reader.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}

	if _, err := call(ctx); err == nil {
		t.Fatal("prepared call ran a Tool that no longer passes validation")
	}
	if calls.Load() != 0 {
		t.Fatalf("upstream received %d requests, want 0", calls.Load())
	}
}

package tools

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestCreateAgentInheritsTheParentAgentsProvider(t *testing.T) {
	t.Setenv(envOrkaTaskName, parentTaskName)
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)
	t.Setenv(workerenv.AIProvider, "worker-provider")
	lead := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "lead", Namespace: defaultNamespace},
		Spec:       corev1alpha1.AgentSpec{ProviderRef: &corev1alpha1.ProviderReference{Name: "lead-provider"}},
	}
	task := parentTask()
	task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: lead.Name}
	k8sClient := newFakeClient(task, lead)
	if _, err := NewCreateAgentTool(k8sClient, executionmode.HarnessV2).Execute(
		t.Context(), json.RawMessage(`{"role":"coder","name":"child","systemPrompt":"p"}`),
	); err != nil {
		t.Fatal(err)
	}
	agents := &corev1alpha1.AgentList{}
	if err := k8sClient.List(t.Context(), agents); err != nil {
		t.Fatal(err)
	}
	for _, agent := range agents.Items {
		if agent.Spec.ProviderRef == nil || agent.Spec.ProviderRef.Name != "lead-provider" {
			t.Errorf("Agent %s providerRef = %#v, want lead-provider", agent.Name, agent.Spec.ProviderRef)
		}
	}
	if len(agents.Items) != 2 {
		t.Fatalf("Agents = %d, want the parent and its child", len(agents.Items))
	}
}

func TestCreateAgentProviderFallbacks(t *testing.T) {
	taskRef := &corev1alpha1.ProviderReference{Name: "team-llm", Namespace: "shared"}
	agentRef := &corev1alpha1.ProviderReference{Name: "lead-provider", Namespace: "shared"}
	for _, tc := range []struct {
		name      string
		agentRef  *corev1alpha1.ProviderReference
		taskRef   *corev1alpha1.ProviderReference
		requested string
		workerEnv string
		want      corev1alpha1.ProviderReference
	}{
		{name: "Task Provider", taskRef: taskRef, workerEnv: providerOpenAI, want: *taskRef},
		{name: "parent Agent Provider with its namespace", agentRef: agentRef, requested: "fast-llm", workerEnv: providerOpenAI, want: *agentRef},
		{name: "Task Provider overrides the parent Agent Provider", agentRef: agentRef, taskRef: taskRef, workerEnv: providerOpenAI, want: *taskRef},
		{name: "requested Provider before the Task Provider", taskRef: taskRef, requested: "fast-llm", workerEnv: providerOpenAI, want: corev1alpha1.ProviderReference{Name: "fast-llm"}},
		{name: "Provider named after its type", workerEnv: providerOpenAI, want: corev1alpha1.ProviderReference{Name: providerOpenAI}},
		{name: "default Provider", want: corev1alpha1.ProviderReference{Name: defaultNamespace}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envOrkaTaskName, parentTaskName)
			t.Setenv(envOrkaTaskNamespace, defaultNamespace)
			t.Setenv(workerenv.AIProvider, tc.workerEnv)
			lead := &corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{Name: "lead", Namespace: defaultNamespace},
				Spec:       corev1alpha1.AgentSpec{ProviderRef: tc.agentRef},
			}
			task := parentTask()
			task.Spec.AgentRef = &corev1alpha1.AgentReference{Name: lead.Name}
			task.Spec.AI = &corev1alpha1.AISpec{ProviderRef: tc.taskRef}
			k8sClient := newFakeClient(task, lead)
			args, _ := json.Marshal(CreateAgentArgs{Role: "coder", SystemPrompt: "p", ProviderRef: tc.requested})
			output, err := NewCreateAgentTool(k8sClient, executionmode.HarnessV2).Execute(t.Context(), args)
			if err != nil {
				t.Fatal(err)
			}
			var created CreateAgentResult
			if err := json.Unmarshal([]byte(output), &created); err != nil {
				t.Fatal(err)
			}
			child := &corev1alpha1.Agent{}
			if err := k8sClient.Get(t.Context(), apitypes.NamespacedName{Name: created.AgentName, Namespace: created.Namespace}, child); err != nil {
				t.Fatal(err)
			}
			if child.Spec.ProviderRef == nil || *child.Spec.ProviderRef != tc.want {
				t.Errorf("providerRef = %+v, want %+v", child.Spec.ProviderRef, tc.want)
			}
		})
	}
}

func TestCreateAgentCreatesNothingFromInvalidArguments(t *testing.T) {
	for field, args := range map[string]string{
		"model.contextWindow":                `"model":{"name":"m","contextWindow":0}`,
		"model.maxTokens":                    `"model":{"name":"m","maxTokens":0}`,
		"coordination.allowedAgents[1].name": `"coordination":{"allowedAgents":[{"name":"a"},{"name":" "}]}`,
	} {
		t.Run(field, func(t *testing.T) {
			t.Setenv(envOrkaTaskName, parentTaskName)
			t.Setenv(envOrkaTaskNamespace, defaultNamespace)
			k8sClient := newFakeClient(parentTask())
			_, err := NewCreateAgentTool(k8sClient, executionmode.HarnessV2).Execute(
				t.Context(), json.RawMessage(`{"role":"coder","systemPrompt":"p",`+args+`}`),
			)
			if err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("Execute() error = %v, want it to name %s", err, field)
			}
			agents := &corev1alpha1.AgentList{}
			if err := k8sClient.List(t.Context(), agents); err != nil || len(agents.Items) != 0 {
				t.Fatalf("Agents = %d, err = %v, want none", len(agents.Items), err)
			}
		})
	}
}

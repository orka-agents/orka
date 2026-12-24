package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/executionmode"
)

func TestAgentContractValidatorRejectsUnsupportedAutoCompactTokenLimit(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	namespace := &corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "orka-test", Labels: map[string]string{executionmode.NamespaceLabel: string(executionmode.HarnessV2)}},
	}
	validator := &AgentContractValidator{
		decoder: ctrladmission.NewDecoder(scheme),
		reader:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(namespace).Build(),
	}
	contract := executionmode.HarnessV2.ContractVersion()
	limit := int32(100000)
	handle := func(runtimeConfig *corev1alpha1.AgentCLIRuntime) ctrladmission.Response {
		object := &corev1alpha1.Agent{
			TypeMeta:   metav1.TypeMeta{APIVersion: "core.orka.ai/v1alpha1", Kind: "Agent"},
			ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: namespace.Name},
			Spec: corev1alpha1.AgentSpec{
				Model:   &corev1alpha1.ModelConfig{Name: "model", AutoCompactTokenLimit: &limit},
				Runtime: runtimeConfig,
			},
		}
		raw, err := json.Marshal(object)
		require.NoError(t, err)
		return validator.Handle(context.Background(), ctrladmission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create, Namespace: namespace.Name, Object: runtime.RawExtension{Raw: raw},
		}})
	}
	for name, runtimeConfig := range map[string]*corev1alpha1.AgentCLIRuntime{
		"claude":               {Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: &contract},
		"copilot":              {Type: corev1alpha1.AgentRuntimeCopilot, ContractVersion: &contract},
		"opencode":             {Type: corev1alpha1.AgentRuntimeOpencode, ContractVersion: &contract},
		"runtimeRef":           {RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "custom"}},
		"native provider loop": nil,
	} {
		response := handle(runtimeConfig)
		require.False(t, response.Allowed, "%s: %s", name, response.Result.Message)
		require.Contains(t, response.Result.Message, "autoCompactTokenLimit", name)
	}
	allowed := handle(&corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: &contract})
	require.True(t, allowed.Allowed, allowed.Result.Message)
}

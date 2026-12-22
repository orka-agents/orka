package controller

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/connectors"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
)

func TestAgentTaskBindingFreezesLinkedAccountAndToolPolicy(t *testing.T) {
	SetRequesterStampKey(testRequesterStampKey)
	provider := acceptedBuiltinProvider("github", "list_pull_requests", "create_pull_request")
	provider.Namespace = "default"
	requester := &corev1alpha1.RequestedBy{Issuer: "https://issuer.example.test", Subject: "alice"}
	connection := &corev1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{
			Name: connectors.ConnectionName("github", requester.Issuer, requester.Subject), Namespace: "default", UID: "conn-uid", Generation: 2,
		},
		Spec: corev1alpha1.ConnectionSpec{
			Subject:     corev1alpha1.ConnectionSubject{Issuer: requester.Issuer, Subject: requester.Subject},
			ProviderRef: corev1alpha1.LocalObjectReference{Name: "github"}, Mode: corev1alpha1.ConnectionModeReadWrite,
		},
	}
	connection.Status.GrantSequence = 1
	for condition, reason := range map[string]string{
		corev1alpha1.ConnectionConditionReady:            corev1alpha1.ConnectionReasonLinked,
		corev1alpha1.ConnectionConditionScopesGranted:    corev1alpha1.ConnectionReasonScopesGranted,
		corev1alpha1.ConnectionConditionProviderResolved: corev1alpha1.ConnectionReasonProviderResolved,
	} {
		connection.Status.Conditions = append(connection.Status.Conditions, metav1.Condition{
			Type: condition, Status: metav1.ConditionTrue, Reason: reason, ObservedGeneration: 2,
		})
	}
	connection = consentedConnection(connection, provider)
	task, agent := bindingTestTask(), bindingTestAgent()
	task.Annotations = map[string]string{
		labels.AnnotationRequestedBySource: labels.RequestedBySourceAPI,
		labels.AnnotationRequestedByStamp:  connectors.RequesterStamp(testRequesterStampKey, task.UID, requester.Issuer, requester.Subject),
	}
	agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeClaude
	task.Spec.RequestedBy = requester
	task.Spec.AgentRuntime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: []string{"list_pull_requests"}}
	r, _ := newBindingTestReconciler(t, task, agent, bindingTestNamespace(), provider, connection)
	r.MCPRegistry = brokeredGitHubRegistry(t)
	r.ACPRuntimeImages.Claude = r.ACPRuntimeImages.Codex
	candidate, err := r.resolveAgentExecutionCandidate(t.Context(), task, agent)
	require.NoError(t, err)
	body := agentExecutionSnapshotBody{}
	require.NoError(t, json.Unmarshal(candidate.snapshotBody, &body))
	require.Len(t, body.Connections, 1)
	require.Equal(t, "list_pull_requests", body.Connections[0].Tool)
	require.Equal(t, int64(1), body.Connections[0].GrantSequence)
	require.Equal(t, "conn-uid", body.Connections[0].UID)
	require.NotNil(t, body.MCPConfiguration)
	require.Equal(t, harnessv2.NativePermissionsPreapproved, body.MCPConfiguration.NativePermissions)
	require.Equal(t, []string{"list_pull_requests"}, body.MCPConfiguration.ToolPolicy.AllowedToolNames)
}

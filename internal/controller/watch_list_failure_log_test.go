package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestWatchMappersLogListFailures(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("cache is not synced")
		},
	}).Build()
	policy := &corev1alpha1.OutboundAccessPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "watch-source-7"}}
	hosts := &AgentHostReconciler{Client: c}
	providers := &ConnectorProviderReconciler{Client: c}
	for name, mapper := range map[string]handler.MapFunc{
		"tools for a policy":             (&ToolReconciler{Client: c}).requestsForOutboundAccessPolicy,
		"policies for a reference":       (&OutboundAccessPolicyReconciler{Client: c}).requestsForReferencedObject,
		"connections for a provider":     (&ConnectionReconciler{Client: c}).requestsForProvider,
		"connections for a host":         (&AgentHostProvisioner{Client: c}).connectionsIn,
		"providers for a host template":  providers.requestsForAgentHostTemplate,
		"providers for a secret":         providers.requestsForSecret,
		"hosts for a connector provider": hosts.connectionFedHosts,
		"hosts for an indexed secret":    hosts.hostsUsing(agentHostSecretIndex),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			logged := &approvalFailureLog{}
			if requests := mapper(logged.context(t), policy); len(requests) != 0 {
				t.Fatalf("requests = %v, want none", requests)
			}
			lines := strings.Join(logged.lines, "\n")
			if !strings.Contains(lines, "cache is not synced") || !strings.Contains(lines, "watch-source-7") {
				t.Fatalf("log = %q, want the list error and the changed object", lines)
			}
		})
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/provideridentity"
)

type ACPProviderProxyEntra struct {
	Identity string
	Endpoint string
}

func (c ACPProviderProxyEntra) serves(provider *corev1alpha1.Provider) bool {
	if c.Identity == "" || provider.EntraIdentity() != c.Identity {
		return false
	}
	want, err := provideridentity.Origin(c.Endpoint)
	if err != nil {
		return false
	}
	got, err := provideridentity.Origin(provider.Spec.BaseURL)
	return err == nil && got == want
}

func (r *TaskReconciler) checkAgentTaskKeylessProvider(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, path agentExecutionPath) error {
	if task.Spec.Type != corev1alpha1.TaskTypeAgent || agent == nil || agent.Spec.ProviderRef == nil {
		return nil
	}
	namespace := agent.Spec.ProviderRef.Namespace
	if namespace == "" {
		namespace = agent.Namespace
	}
	provider := &corev1alpha1.Provider{}
	if err := r.Get(ctx, types.NamespacedName{Name: agent.Spec.ProviderRef.Name, Namespace: namespace}, provider); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get provider: %w", err)
	}
	if !provider.UsesKeylessAuth() {
		return nil
	}
	if path == agentExecutionPathACP && r.ACPProviderProxyEntra.serves(provider) {
		return nil
	}
	return fmt.Errorf("provider %s uses spec.auth; an agent Task reaches it only through a built-in ACP runtime whose provider auth proxy "+
		"uses the same Entra identity for the same endpoint (--acp-provider-proxy-entra-identity, --acp-provider-proxy-entra-endpoint)", provider.Name)
}

package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
	"github.com/orka-agents/orka/internal/aitools"
)

const (
	explicitRepliesUnsupported = "explicitRepliesOnly requires a ready gateway adapter that advertises interimDelivery"
	explicitRepliesForbidden   = "explicitRepliesOnly requires an Agent that is allowed to use " + aitools.GatewayReplyToolName
	explicitRepliesUnavailable = "explicit reply support could not be verified"
	explicitRepliesCompleted   = "The task completed. Its result was not shared in this conversation."
)

func ExplicitRepliesRejection(
	ctx context.Context,
	reader client.Reader,
	object *gatewayv1alpha1.Gateway,
	binding *gatewayv1alpha1.GatewayBinding,
	agent *corev1alpha1.Agent,
) (string, error) {
	if binding == nil || !binding.Spec.ExplicitRepliesOnly {
		return "", nil
	}
	if object == nil || messageGatewayAdmissionError(object) != nil {
		return explicitRepliesUnsupported, nil
	}
	allowed, err := agentAllowsExplicitReplies(ctx, reader, binding.Namespace, agent)
	if err != nil {
		return "", err
	}
	if !allowed {
		return explicitRepliesForbidden, nil
	}
	return "", nil
}

func agentAllowsExplicitReplies(
	ctx context.Context, reader client.Reader, namespace string, agent *corev1alpha1.Agent,
) (bool, error) {
	if agent == nil {
		return false, nil
	}
	runtime := agent.Spec.Runtime
	if runtime == nil {
		task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAI}}
		return namesReplyTool(aitools.ResolveWithGatewayReply(task, agent, true)), nil
	}
	if runtime.Ceiling != nil && runtime.Ceiling.AllowedTools != nil && !namesReplyTool(runtime.Ceiling.AllowedTools) {
		return false, nil
	}
	if runtime.RuntimeRef == nil || strings.TrimSpace(runtime.RuntimeRef.Name) == "" {
		return runtime.DefaultAllowedTools == nil || namesReplyTool(runtime.DefaultAllowedTools), nil
	}
	registered := &corev1alpha1.AgentRuntime{}
	key := client.ObjectKey{Namespace: namespace, Name: strings.TrimSpace(runtime.RuntimeRef.Name)}
	if err := reader.Get(ctx, key, registered); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read AgentRuntime for explicit replies: %w", err)
	}
	if policy, err := agentruntimepolicy.PolicyForRuntime(registered); err == nil {
		return namesReplyTool(policy.AllowedTools) && !namesReplyTool(policy.DisallowedTools), nil
	}
	return false, nil
}

func namesReplyTool(names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		return strings.TrimSpace(name) == aitools.GatewayReplyToolName
	})
}

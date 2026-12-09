package api

import (
	"context"
	"strings"

	"github.com/gofiber/fiber/v3"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func authorizeAgentIdentityBind(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	agent *corev1alpha1.Agent,
	previous *corev1alpha1.Agent,
) error {
	issuer, id, ok := agent.IdentityRef()
	if !ok {
		return nil
	}
	if previousIssuer, previousID, had := previous.IdentityRef(); had && previousIssuer == issuer && previousID == id {
		return nil
	}
	return reviewUse(ctx, clientset, userInfo, authorizationv1.ResourceAttributes{
		Namespace: agent.Namespace, Verb: "bind",
		Group: corev1alpha1.GroupVersion.Group, Version: corev1alpha1.GroupVersion.Version,
		Resource: "agentidentities", Subresource: issuer, Name: id,
	}, fiber.NewError(fiber.StatusForbidden, "not authorized to bind agent identity "+issuer+"/"+id), "agent identity bind", "user",
		"agentNamespace", agent.Namespace, "agentName", agent.Name, "identityIssuer", issuer, "identityID", id)
}

func requireRequesterApprovesDelegatedWrite(task *corev1alpha1.Task, userInfo *UserInfo) error {
	if task == nil || task.Status.AgentExecutionBinding == nil || task.Status.AgentExecutionBinding.Agent == nil {
		return nil
	}
	identity := task.Status.AgentExecutionBinding.Agent.Identity
	if identity == nil || !identity.ActsForRequester {
		return nil
	}
	requester := task.Spec.RequestedBy
	if requester == nil || userInfo == nil ||
		(userInfo.AuthType != AuthTypeOIDC && userInfo.AuthType != AuthTypeContextToken) ||
		strings.TrimSpace(userInfo.Issuer) == "" || userInfo.Issuer != requester.Issuer || userInfo.Subject != requester.Subject {
		return fiber.NewError(fiber.StatusForbidden, "only the Task's requester can approve calls on a Task that acts on their behalf")
	}
	return nil
}

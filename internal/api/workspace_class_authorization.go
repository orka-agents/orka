package api

import (
	"context"
	"reflect"
	"strings"

	"github.com/gofiber/fiber/v3"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func authorizeTaskWorkspaceClassUse(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	task *corev1alpha1.Task,
) error {
	if task == nil || task.Spec.Execution == nil || task.Spec.Execution.Workspace == nil {
		return nil
	}
	if task.Spec.Execution.Workspace.ClassRef == nil || strings.TrimSpace(task.Spec.Execution.Workspace.ClassRef.Name) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "execution workspace classRef.name is required")
	}
	if task.Spec.Type != corev1alpha1.TaskTypeAgent {
		return fiber.NewError(fiber.StatusBadRequest, "execution workspace is only supported for type: agent tasks")
	}
	if err := authorizeWorkspaceClassUse(
		ctx,
		clientset,
		userInfo,
		task.Namespace,
		task.Spec.Execution.Workspace.ClassRef.Name,
		"task",
		task.Name,
	); err != nil {
		return err
	}
	if ref := task.Spec.Execution.Workspace.RestoreFrom; ref != nil {
		return authorizeWorkspaceResourceUse(ctx, clientset, userInfo, task.Namespace, ref.Name, "task", task.Name, "executionworkspacecheckpoints", "checkpoint")
	}
	return nil
}

func authorizeToolWorkspaceClassUse(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	tool *corev1alpha1.Tool,
) error {
	if tool == nil || tool.Spec.MCP == nil || tool.Spec.MCP.Workspace == nil {
		return nil
	}
	return authorizeWorkspaceClassUse(
		ctx,
		clientset,
		userInfo,
		tool.Namespace,
		tool.Spec.MCP.Workspace.ClassRef.Name,
		"tool",
		tool.Name,
	)
}

func authorizeRepositoryScanSandboxWorkspaceClassUse(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	scan *corev1alpha1.RepositoryScan,
) error {
	if scan == nil || scan.Spec.PoCExecution == nil || scan.Spec.PoCExecution.SandboxWorkspaceClassRef == nil {
		return nil
	}
	className := strings.TrimSpace(scan.Spec.PoCExecution.SandboxWorkspaceClassRef.Name)
	if className == "" {
		return fiber.NewError(fiber.StatusBadRequest, "spec.pocExecution.sandboxWorkspaceClassRef.name is required")
	}
	return authorizeWorkspaceClassUse(
		ctx,
		clientset,
		userInfo,
		scan.Namespace,
		className,
		"repositoryscan",
		scan.Name,
	)
}

func authorizeWorkspaceClassUse(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	namespace string,
	className string,
	objectKind string,
	objectName string,
) error {
	return authorizeWorkspaceResourceUse(ctx, clientset, userInfo, namespace, className, objectKind, objectName, "executionworkspaceclasses", "class")
}

func authorizeWorkspaceResourceUse(ctx context.Context, clientset kubernetes.Interface, userInfo *UserInfo, namespace, className, objectKind, objectName, resource, description string) error {
	className = strings.TrimSpace(className)
	if className == "" {
		return nil
	}
	namespace = strings.TrimSpace(namespace)
	return reviewUse(ctx, clientset, userInfo, authorizationv1.ResourceAttributes{
		Namespace: namespace,
		Verb:      "use",
		Group:     workspacev1alpha1.GroupVersion.Group,
		Version:   workspacev1alpha1.GroupVersion.Version,
		Resource:  resource,
		Name:      className,
	}, fiber.NewError(fiber.StatusForbidden, "not authorized to use workspace "+description), "workspace class use", "username",
		"namespace", namespace, "class", className, "objectKind", objectKind, "object", objectName)
}

func authorizeRepositoryScanDependencyBundleUse(
	ctx context.Context,
	clientset kubernetes.Interface,
	userInfo *UserInfo,
	scan *corev1alpha1.RepositoryScan,
	previous *corev1alpha1.RepositoryScanSpec,
) error {
	if scan == nil || scan.Spec.PatchVerification == nil || scan.Spec.PatchVerification.DependencyResolution == nil {
		return nil
	}
	resolution := scan.Spec.PatchVerification.DependencyResolution
	if previous != nil && reflect.DeepEqual(previous.PatchVerification, scan.Spec.PatchVerification) &&
		reflect.DeepEqual(previous.PoCExecution, scan.Spec.PoCExecution) {
		return nil
	}
	claim := resolution.BundleClaimName
	return reviewUse(ctx, clientset, userInfo, authorizationv1.ResourceAttributes{
		Namespace: scan.Namespace,
		Verb:      "use",
		Version:   "v1",
		Resource:  "persistentvolumeclaims",
		Name:      claim,
	}, fiber.NewError(fiber.StatusForbidden, "not authorized to use the dependency bundle PersistentVolumeClaim"), "dependency bundle claim use", "username",
		"namespace", scan.Namespace, "claim", claim, "repositoryScan", scan.Name)
}

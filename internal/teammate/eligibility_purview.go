package teammate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	"github.com/orka-agents/orka/internal/agentcontext"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
)

const eligibilityTeammateReadTool = "teammate_read"

const (
	nativeRead      = "Read"
	readGlob        = "Glob"
	readGrep        = "Grep"
	monitorResource = "repositorymonitors"
	createVerb      = "create"
)

var eligibilityReadOnlyNativeTools = []string{nativeRead, readGlob, readGrep}

type EligibilityAccessReview func(
	context.Context, authorizationv1.SubjectAccessReviewSpec,
) (authorizationv1.SubjectAccessReviewStatus, error)

func NewEligibilityAccessReview(clientset kubernetes.Interface) EligibilityAccessReview {
	if clientset == nil {
		return nil
	}
	return func(
		ctx context.Context, spec authorizationv1.SubjectAccessReviewSpec,
	) (authorizationv1.SubjectAccessReviewStatus, error) {
		review, err := clientset.AuthorizationV1().SubjectAccessReviews().Create(
			ctx, &authorizationv1.SubjectAccessReview{Spec: spec}, metav1.CreateOptions{},
		)
		if err != nil {
			return authorizationv1.SubjectAccessReviewStatus{}, err
		}
		if review == nil {
			return authorizationv1.SubjectAccessReviewStatus{}, errors.New("access review returned no decision")
		}
		return review.Status, nil
	}
}

func (c *EligibilityChecker) verifiedCharter(ctx context.Context, live *corev1alpha1.Teammate) (string, error) {
	charter := live.Spec.Charter
	configMap := &corev1.ConfigMap{}
	if err := c.get(ctx, "charter ConfigMap", live.Namespace, charter.ConfigMapRef.Name, configMap); err != nil {
		return "", err
	}
	text, found := configMap.Data[charter.ConfigMapRef.Key]
	if !found {
		return "", ineligible(EligibilityReasonReferenceNotFound,
			"charter ConfigMap %q does not contain the selected key", configMap.Name)
	}
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') {
		return "", ineligible(EligibilityReasonCharterMismatch, "charter must be non-empty UTF-8 text")
	}
	if charter.Digest == "" || agentcontext.Digest(text) != charter.Digest {
		return "", ineligible(EligibilityReasonCharterMismatch, "charter does not match its expected digest")
	}
	return text, nil
}

func (c *EligibilityChecker) purviewMonitors(
	ctx context.Context, live *corev1alpha1.Teammate,
) ([]EligibleReference, error) {
	if eligibilityHasDuplicates(live.Spec.Purview.Monitors) {
		return nil, ineligible(EligibilityReasonPurviewInvalid, "purview lists a monitor more than once")
	}
	monitors := make([]EligibleReference, 0, len(live.Spec.Purview.Monitors))
	for _, name := range live.Spec.Purview.Monitors {
		monitor := &corev1alpha1.RepositoryMonitor{}
		if err := c.get(ctx, "RepositoryMonitor", live.Namespace, name, monitor); err != nil {
			return nil, err
		}
		monitors = append(monitors, eligibleReference(monitor))
	}
	return monitors, nil
}

func (c *EligibilityChecker) purviewTools(
	ctx context.Context, live *corev1alpha1.Teammate,
) ([]EligibleReference, error) {
	names := live.Spec.Purview.Tools
	if eligibilityHasDuplicates(names) {
		return nil, ineligible(EligibilityReasonPurviewInvalid, "purview lists a Tool more than once")
	}
	if len(names) > 0 && c.BuiltInTool == nil {
		return nil, eligibilityUnavailable(nil, "built-in tool names are required to verify purview Tools")
	}
	tools := make([]EligibleReference, 0, len(names))
	for _, name := range names {
		if name == eligibilityTeammateReadTool || c.BuiltInTool(name) || eligibilityNativeTool(name) {
			return nil, ineligible(EligibilityReasonPurviewInvalid, "purview Tool %q uses a built-in tool name", name)
		}
		tool := &corev1alpha1.Tool{}
		if err := c.get(ctx, "Tool", live.Namespace, name, tool); err != nil {
			return nil, err
		}
		if err := checkPurviewTool(tool); err != nil {
			return nil, err
		}
		tools = append(tools, eligibleReference(tool))
	}
	return tools, nil
}

func checkPurviewTool(tool *corev1alpha1.Tool) error {
	if tool.Spec.BrokeredToolClass != corev1alpha1.AgentRuntimeBrokeredToolClassRead {
		return ineligible(EligibilityReasonPurviewInvalid, "purview Tool %q is not classified read", tool.Name)
	}
	if tool.Spec.HTTP != nil && (tool.Spec.HTTP.Forward != nil || tool.Spec.HTTP.GatewayTaskPass) {
		return ineligible(EligibilityReasonPurviewInvalid,
			"purview Tool %q needs forwarding or Gateway authority that a turn does not have", tool.Name)
	}
	if tool.Spec.MCP != nil && tool.Spec.MCP.Remote != nil {
		return ineligible(EligibilityReasonPurviewInvalid, "purview Tool %q uses an unsupported remote MCP server", tool.Name)
	}
	return nil
}

func eligibilityHasDuplicates(names []string) bool {
	sorted := slices.Sorted(slices.Values(names))
	return len(slices.Compact(sorted)) != len(names)
}

func eligibilityNativeTool(name string) bool {
	return slices.ContainsFunc([]corev1alpha1.AgentRuntimeType{
		corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCodex,
		corev1alpha1.AgentRuntimeCopilot, corev1alpha1.AgentRuntimeOpencode,
	}, func(runtime corev1alpha1.AgentRuntimeType) bool {
		return acp.IsBuiltInRuntimeNativeTool(string(runtime), name)
	})
}

func (c *EligibilityChecker) permittedTools(
	ctx context.Context, agent *corev1alpha1.Agent, tools []EligibleReference,
) ([]EligibleReference, error) {
	runtime := agent.Spec.Runtime
	if runtime == nil {
		return nil, ineligible(EligibilityReasonRuntimeIncompatible, "Agent %q does not use an ACP runtime", agent.Name)
	}
	if ceiling := runtime.Ceiling; ceiling != nil && ceiling.AllowedTools != nil {
		tools = eligibilityIntersect(tools, ceiling.AllowedTools)
	}
	if runtime.RuntimeRef != nil {
		if runtime.Type != "" {
			return nil, ineligible(EligibilityReasonRuntimeIncompatible, "Agent %q selects two runtimes", agent.Name)
		}
		return c.registeredRuntimeTools(ctx, agent, tools)
	}
	switch runtime.Type {
	case corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCopilot, corev1alpha1.AgentRuntimeOpencode:
		return tools, nil
	case corev1alpha1.AgentRuntimeCodex:
		return nil, eligibilityShellRequired(agent.Name)
	default:
		return nil, ineligible(EligibilityReasonRuntimeIncompatible, "Agent %q uses an unknown runtime", agent.Name)
	}
}

func eligibilityShellRequired(agentName string) error {
	return ineligible(EligibilityReasonRuntimeIncompatible, "Agent %q uses a runtime that requires shell access", agentName)
}

func (c *EligibilityChecker) registeredRuntimeTools(
	ctx context.Context, agent *corev1alpha1.Agent, tools []EligibleReference,
) ([]EligibleReference, error) {
	registration := &corev1alpha1.AgentRuntime{}
	if err := c.get(ctx, "AgentRuntime", agent.Namespace, agent.Spec.Runtime.RuntimeRef.Name, registration); err != nil {
		return nil, err
	}
	policy, err := agentruntimepolicy.PolicyForRuntime(registration)
	if err == nil {
		err = registration.Spec.Capabilities.ValidateStrictWorkspaceIntent(corev1alpha1.WorkspaceIntentRead)
	}
	if err != nil {
		return nil, &EligibilityError{
			Reason: EligibilityReasonRuntimeIncompatible, Message: "registered runtime cannot serve a Teammate", cause: err,
		}
	}
	if policy.AllowBash || strings.EqualFold(strings.TrimSpace(policy.ProviderKind), string(corev1alpha1.AgentRuntimeCodex)) {
		return nil, eligibilityShellRequired(agent.Name)
	}
	offered := slices.DeleteFunc(slices.Clone(policy.AllowedTools), func(name string) bool {
		return slices.Contains(policy.DisallowedTools, name)
	})
	for _, name := range offered {
		if !eligibilityRegisteredToolAllowed(name, tools) {
			return nil, ineligible(EligibilityReasonRuntimeIncompatible,
				"AgentRuntime %q offers tool %q outside the Teammate purview", registration.Name, name)
		}
	}
	return eligibilityIntersect(tools, offered), nil
}

func eligibilityRegisteredToolAllowed(name string, tools []EligibleReference) bool {
	base, _, _ := strings.Cut(strings.TrimSpace(name), "(")
	return name == eligibilityTeammateReadTool ||
		slices.Contains(eligibilityReadOnlyNativeTools, strings.TrimSpace(base)) ||
		slices.ContainsFunc(tools, func(tool EligibleReference) bool { return tool.Name == name })
}

func eligibilityIntersect(tools []EligibleReference, limit []string) []EligibleReference {
	return slices.DeleteFunc(slices.Clone(tools), func(tool EligibleReference) bool {
		return !slices.ContainsFunc(limit, func(name string) bool {
			return strings.EqualFold(strings.TrimSpace(name), tool.Name)
		})
	})
}

func (c *EligibilityChecker) checkPermissions(
	ctx context.Context, account *corev1.ServiceAccount, monitors []EligibleReference,
) error {
	core := corev1alpha1.GroupVersion.Group
	for _, monitor := range monitors {
		for _, required := range []authorizationv1.ResourceAttributes{
			{Verb: "get", Group: core, Resource: monitorResource, Name: monitor.Name},
			{Verb: "list", Group: core, Resource: monitorResource, Subresource: "items", Name: monitor.Name},
		} {
			allowed, err := c.accountAllowed(ctx, account, required)
			if err != nil {
				return err
			}
			if !allowed {
				return ineligible(EligibilityReasonPermissionsInvalid,
					"ServiceAccount %q cannot read RepositoryMonitor %q", account.Name, monitor.Name)
			}
		}
	}
	for _, forbidden := range []authorizationv1.ResourceAttributes{
		{Verb: createVerb, Group: core, Resource: "tasks"},
		{Verb: "update", Group: core, Resource: "agents"},
		{Verb: "update", Group: core, Resource: monitorResource},
		{Verb: "get", Resource: "secrets"},
		{Verb: createVerb, Resource: "pods"},
		{Verb: createVerb, Resource: "serviceaccounts", Subresource: "token"},
	} {
		allowed, err := c.accountAllowed(ctx, account, forbidden)
		if err != nil {
			return err
		}
		if allowed {
			return ineligible(EligibilityReasonPermissionsInvalid,
				"ServiceAccount %q must be read-only but can %s %s", account.Name, forbidden.Verb, forbidden.Resource)
		}
	}
	return nil
}

func (c *EligibilityChecker) accountAllowed(
	ctx context.Context, account *corev1.ServiceAccount, attributes authorizationv1.ResourceAttributes,
) (bool, error) {
	attributes.Namespace = account.Namespace
	status, err := c.ReviewAccess(ctx, authorizationv1.SubjectAccessReviewSpec{
		User: "system:serviceaccount:" + account.Namespace + ":" + account.Name,
		UID:  string(account.UID),
		Groups: []string{
			"system:serviceaccounts", "system:serviceaccounts:" + account.Namespace, "system:authenticated",
		},
		ResourceAttributes: &attributes,
	})
	if err != nil {
		return false, eligibilityUnavailable(err, "review access of ServiceAccount %q", account.Name)
	}
	if status.EvaluationError != "" {
		return false, eligibilityUnavailable(nil, "access review of ServiceAccount %q was incomplete", account.Name)
	}
	return status.Allowed && !status.Denied, nil
}

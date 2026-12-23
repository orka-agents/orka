package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/security"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	"github.com/orka-agents/orka/internal/tools"
)

const teammateBrokerDefaultBranch = "main"

func ProjectTeammateBrokerRuntime(
	ctx context.Context,
	reader client.Reader,
	teammate *corev1alpha1.Teammate,
	agent *corev1alpha1.Agent,
	workspace *corev1alpha1.WorkspaceConfig,
) (*corev1alpha1.AgentRuntimeSpec, error) {
	allowed, err := resolveTeammateBrokerTools(ctx, reader, teammate, agent, workspace)
	if err != nil {
		return nil, err
	}
	disallowed := make([]string, 0)
	for _, name := range acp.BuiltInRuntimeNativeToolNames(string(agent.Spec.Runtime.Type)) {
		if !slices.Contains(allowed, name) {
			disallowed = append(disallowed, name)
		}
	}
	var maxTurns *int32
	if agent.Spec.Runtime.RuntimeRef == nil {
		maxTurns = teammatepolicy.RuntimeMaxTurns(agent.Spec.Runtime)
	}
	return &corev1alpha1.AgentRuntimeSpec{
		MaxTurns:     maxTurns,
		AllowedTools: allowed, DisallowedTools: sortedUnique(disallowed), AllowBash: new(false),
		PermissionDecisions: corev1alpha1.PermissionDecisionsPolicy,
	}, nil
}

func validateTeammateBrokerAgent(agent *corev1alpha1.Agent) error {
	if agent == nil || agent.Spec.Runtime == nil {
		return errors.New("a Teammate requires an Agent with an ACP runtime")
	}
	runtime := agent.Spec.Runtime
	if runtime.RuntimeRef == nil || strings.TrimSpace(runtime.RuntimeRef.Name) == "" {
		switch runtime.Type {
		case corev1alpha1.AgentRuntimeCodex:
			return errors.New("runtime requires a shell")
		case corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCopilot, corev1alpha1.AgentRuntimeOpencode:
		default:
			return fmt.Errorf("runtime %q cannot enforce the shell-free Teammate policy", runtime.Type)
		}
	}
	if agent.Spec.Coordination != nil && len(agent.Spec.Coordination.ApprovalRequiredTools) > 0 {
		return errors.New("a Teammate Agent cannot require tool approvals")
	}
	return nil
}

func teammateBrokerCeilingAllows(agent *corev1alpha1.Agent, name string) bool {
	if agent == nil || agent.Spec.Runtime == nil {
		return false
	}
	ceiling := agent.Spec.Runtime.Ceiling
	return ceiling == nil || ceiling.AllowedTools == nil || ceilingAllowsTool(ceiling.AllowedTools, name)
}

func resolveTeammateBrokerTools(
	ctx context.Context,
	reader client.Reader,
	teammate *corev1alpha1.Teammate,
	agent *corev1alpha1.Agent,
	workspace *corev1alpha1.WorkspaceConfig,
) ([]string, error) {
	if reader == nil || teammate == nil {
		return nil, errTeammateBrokerUnavailable
	}
	if err := validateTeammateBrokerAgent(agent); err != nil {
		return nil, permanentACPAgentConfiguration(err)
	}
	if agent.Name != teammate.Spec.AgentRef.Name || agent.Namespace != teammate.Namespace || !isTeammateBrokerDedicated(agent) {
		return nil, permanentACPAgentConfiguration(errors.New("the Agent is not dedicated to this Teammate"))
	}
	allowed := make([]string, 0, len(teammate.Spec.Purview.Tools)+4)
	if teammateBrokerCeilingAllows(agent, teammateBrokerToolName) {
		allowed = append(allowed, teammateBrokerToolName)
	}
	for _, name := range sortedUnique(teammate.Spec.Purview.Tools) {
		if !teammateBrokerCeilingAllows(agent, name) {
			continue
		}
		if err := validateTeammateBrokerTool(ctx, reader, teammate.Namespace, name); err != nil {
			if errors.Is(err, errTeammateBrokerDenied) {
				return nil, permanentACPAgentConfiguration(fmt.Errorf("purview tool %q is not a read-only brokered Tool", name))
			}
			return nil, fmt.Errorf("check purview tool %q: %w", name, err)
		}
		allowed = append(allowed, name)
	}
	checkout, err := teammateBrokerCheckoutAllowed(ctx, reader, teammate, workspace)
	if err != nil {
		if errors.Is(err, errTeammateBrokerDenied) {
			return nil, permanentACPAgentConfiguration(errors.New("the turn workspace is not a read-only checkout of a listed monitor"))
		}
		return nil, fmt.Errorf("check the turn workspace: %w", err)
	}
	if checkout {
		for _, name := range teammateBrokerFileTools(agent.Spec.Runtime.Type) {
			if teammateBrokerCeilingAllows(agent, name) {
				allowed = append(allowed, name)
			}
		}
	}
	return sortedUnique(allowed), nil
}

func teammateBrokerFileTools(runtime corev1alpha1.AgentRuntimeType) []string {
	switch runtime {
	case corev1alpha1.AgentRuntimeCodex:
		return nil
	case corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCopilot:
		return []string{providerNativeToolGlob, providerNativeToolGrep, providerNativeToolRead}
	case corev1alpha1.AgentRuntimeOpencode:
		return []string{providerNativeToolGlob, providerNativeToolRead}
	default:
		return nil
	}
}

func isTeammateBrokerReservedTool(name string) bool {
	if name == teammateBrokerToolName || harnessv2.MCPForwardToolResource(name) != name {
		return true
	}
	if _, ok := readOnlyBrokeredTools[name]; ok {
		return true
	}
	if _, ok := controllerLocalOnlyTools[name]; ok {
		return true
	}
	if _, ok := tools.DefaultRegistry.Get(name); ok {
		return true
	}
	for _, native := range providerNativeTools {
		if _, ok := native[strings.ToLower(name)]; ok {
			return true
		}
	}
	return false
}

func validateTeammateBrokerTool(ctx context.Context, reader client.Reader, namespace, name string) error {
	if reader == nil {
		return errTeammateBrokerUnavailable
	}
	if isTeammateBrokerReservedTool(name) {
		return errTeammateBrokerDenied
	}
	tool := &corev1alpha1.Tool{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, tool); err != nil {
		return teammateBrokerReadError(err)
	}
	if tool.DeletionTimestamp != nil || tool.Spec.BrokeredToolClass != corev1alpha1.AgentRuntimeBrokeredToolClassRead ||
		(tool.Spec.MCP != nil && tool.Spec.MCP.Remote != nil) ||
		(tool.Spec.HTTP != nil && (tool.Spec.HTTP.Forward != nil || tool.Spec.HTTP.GatewayTaskPass)) {
		return errTeammateBrokerDenied
	}
	return nil
}

func teammateBrokerCheckoutAllowed(
	ctx context.Context,
	reader client.Reader,
	teammate *corev1alpha1.Teammate,
	workspace *corev1alpha1.WorkspaceConfig,
) (bool, error) {
	if workspace == nil {
		return false, nil
	}
	if workspace.Intent != "" && workspace.Intent != corev1alpha1.WorkspaceIntentRead {
		return false, errTeammateBrokerDenied
	}
	if strings.TrimSpace(workspace.GitRepo) == "" {
		return false, nil
	}
	repository, err := security.CanonicalWorkspaceRepositoryCloneURL(workspace.GitRepo)
	if err != nil || repository == "" {
		return false, errTeammateBrokerDenied
	}
	for _, name := range sortedUnique(teammate.Spec.Purview.Monitors) {
		monitor := &corev1alpha1.RepositoryMonitor{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: teammate.Namespace, Name: name}, monitor); err != nil {
			if err = teammateBrokerReadError(err); errors.Is(err, errTeammateBrokerDenied) {
				continue
			}
			return false, err
		}
		if monitor.DeletionTimestamp != nil {
			continue
		}
		listed, err := security.CanonicalWorkspaceRepositoryCloneURL(monitor.Spec.RepoURL)
		if err != nil || listed != repository {
			continue
		}
		branch := monitor.Spec.Branch
		if branch == "" {
			branch = teammateBrokerDefaultBranch
		}
		if workspace.Branch == "" || workspace.Branch == branch {
			return true, nil
		}
	}
	return false, errTeammateBrokerDenied
}

func enforceTeammateBrokerConfiguration(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	configuration harnessv2.MCPPolicyConfiguration,
) error {
	policy := configuration.ToolPolicy
	if !claimsTeammateBrokerTurn(task) {
		if _, dedicated := agent.Annotations[teammateBrokerDedicatedAnnotation]; dedicated {
			return permanentACPAgentConfiguration(errors.New("a Teammate-only Agent cannot run an ordinary Task"))
		}
		if slices.Contains(policy.AllowedToolNames, teammateBrokerToolName) {
			return permanentACPAgentConfiguration(fmt.Errorf("tool %q is available only to Teammate turns", teammateBrokerToolName))
		}
		return nil
	}
	teammate, _, err := loadTeammateBrokerTurn(ctx, reader, task)
	if err != nil {
		if errors.Is(err, errTeammateBrokerDenied) {
			return permanentACPAgentConfiguration(errors.New("the Task has no verified Teammate provenance"))
		}
		return fmt.Errorf("verify Teammate provenance: %w", err)
	}
	permitted, err := resolveTeammateBrokerTools(ctx, reader, teammate, agent, task.Spec.Workspace)
	if err != nil {
		return err
	}
	if policy.AllowBash || policy.AllowedToolNames == nil || len(configuration.ApprovalPolicy.RequiredTools) > 0 ||
		(task.Spec.AgentRuntime != nil && task.Spec.AgentRuntime.PermissionDecisions == corev1alpha1.PermissionDecisionsRequester) {
		return permanentACPAgentConfiguration(errors.New("a Teammate turn requires an explicit shell-free policy without approvals"))
	}
	files := teammateBrokerFileTools(agent.Spec.Runtime.Type)
	for _, name := range policy.AllowedToolNames {
		if slices.Contains(permitted, name) {
			continue
		}
		native := slices.ContainsFunc(files, func(file string) bool {
			return strings.EqualFold(file, name) && slices.Contains(permitted, file)
		})
		if !native {
			return permanentACPAgentConfiguration(fmt.Errorf("tool %q is outside the Teammate purview", name))
		}
	}
	for _, descriptor := range policy.Tools {
		native := slices.ContainsFunc(files, func(file string) bool { return strings.EqualFold(file, descriptor.Name) })
		source := harnessv2.MCPToolSourceBrokeredCustom
		switch {
		case descriptor.Name == teammateBrokerToolName:
			source = harnessv2.MCPToolSourceBrokeredBuiltin
		case native:
			source = harnessv2.MCPToolSourceProviderNative
		}
		if descriptor.Source != source || descriptor.Effect != harnessv2.MCPToolEffectReadOnly || descriptor.Forward != nil {
			return permanentACPAgentConfiguration(fmt.Errorf("tool %q is not read-only for a Teammate turn", descriptor.Name))
		}
	}
	return nil
}

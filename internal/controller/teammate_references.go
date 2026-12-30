package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const teammateReasonPersonaInvalid = "PersonaInvalid"

type teammateReferences struct {
	agent          *corev1alpha1.Agent
	serviceAccount *corev1.ServiceAccount
	workspace      *corev1alpha1.WorkspaceConfig
	runtime        *corev1alpha1.AgentRuntimeSpec
	soulDigest     string
}

func (p *teammatePass) agentKey() types.NamespacedName {
	return types.NamespacedName{Namespace: p.teammate.Namespace, Name: strings.TrimSpace(p.teammate.Spec.AgentRef.Name)}
}

func (p *teammatePass) qualify(ctx context.Context) (teammateReferences, error) {
	references, err := p.resolveReferences(ctx)
	if err != nil {
		return teammateReferences{}, err
	}
	if p.Hooks.Eligible == nil {
		return teammateReferences{}, teammateBlocked(teammateReasonEligibilityUnavailable, "Owner enrollment cannot be verified")
	}
	if err := p.Hooks.Eligible(ctx, p.teammate); err != nil {
		return teammateReferences{}, teammateHookError(err, teammateReasonOwnerNotEligible, "The owner is not eligible or enrollment could not be read")
	}
	if p.Hooks.RuntimeReady == nil {
		return teammateReferences{}, teammateBlocked(teammateReasonRuntimeUnavailable, "The Agent runtime cannot be verified")
	}
	if err := p.Hooks.RuntimeReady(ctx, p.teammate, references.agent); err != nil {
		return teammateReferences{}, teammateHookError(err, teammateReasonRuntimeUnavailable, "The Agent runtime does not meet the Teammate requirements")
	}
	return references, nil
}

func teammateHookError(err error, reason, message string) error {
	if _, ok := errors.AsType[*TeammateBlockedError](err); ok {
		return err
	}
	return teammateBlockedBy(err, reason, message)
}

func (p *teammatePass) resolveReferences(ctx context.Context) (teammateReferences, error) {
	references := teammateReferences{agent: &corev1alpha1.Agent{}, serviceAccount: &corev1.ServiceAccount{}}
	if err := p.resolve(ctx, "Agent", p.agentKey().Name, references.agent); err != nil {
		return references, err
	}
	if err := p.resolve(ctx, "ServiceAccount", p.teammate.Spec.ServiceAccountName, references.serviceAccount); err != nil {
		return references, err
	}
	if !teammateDedicated(references.agent) || !teammateDedicated(references.serviceAccount) {
		return references, teammateBlocked(teammateReasonInUse, "The Agent and ServiceAccount must be dedicated to Teammates at creation")
	}
	if p.claim.State != "" &&
		(p.claim.AgentUID != string(references.agent.UID) || p.claim.ServiceAccountUID != string(references.serviceAccount.UID)) {
		return references, teammateBlocked(teammateReasonResourceReplaced, "The claimed Agent or ServiceAccount was replaced; provision a new Teammate")
	}
	if automount := references.serviceAccount.AutomountServiceAccountToken; automount == nil || *automount {
		return references, teammateBlocked(teammateReasonServiceAccountToken, "The ServiceAccount must set automountServiceAccountToken to false")
	}
	if err := p.verifyCharter(ctx); err != nil {
		return references, err
	}
	workspace, err := p.verifyMonitors(ctx)
	if err != nil {
		return references, err
	}
	references.workspace = workspace
	if err := p.verifyTools(ctx); err != nil {
		return references, err
	}
	if err := p.resolveToolPolicy(ctx, &references); err != nil {
		return references, err
	}
	references.soulDigest, err = p.resolveSoulDigest(ctx, references.agent)
	return references, err
}

func (p *teammatePass) resolveSoulDigest(ctx context.Context, agent *corev1alpha1.Agent) (string, error) {
	if err := validateSoulRuntime(agent); err != nil {
		return "", teammateBlocked(teammateReasonPersonaInvalid, "The Agent runtime does not support a soul")
	}
	if agent.Spec.Runtime.RuntimeRef != nil {
		return agentcontext.Digest(""), nil
	}
	role, err := resolveACPSystemPrompt(ctx, p.reader(), agent)
	if err != nil {
		if isPermanentACPAgentConfigurationError(err) {
			return "", teammateBlocked(teammateReasonPersonaInvalid, "The Agent system prompt is missing or invalid")
		}
		return "", err
	}
	soul, err := agentcontext.ResolveSoul(ctx, p.reader(), agent)
	if err != nil {
		if agentcontext.IsInvalidSource(err) {
			return "", teammateBlocked(teammateReasonPersonaInvalid, "The Agent soul is missing or invalid")
		}
		return "", err
	}
	if len(agentcontext.Compose(role, soul)) > harnessv2.MaxAgentSystemPromptBytes {
		return "", teammateBlocked(teammateReasonPersonaInvalid, "The Agent system prompt and soul exceed the runtime limit")
	}
	if soul == nil {
		return agentcontext.Digest(""), nil
	}
	return soul.Digest, nil
}

func (p *teammatePass) resolve(ctx context.Context, kind, name string, object client.Object) error {
	name = strings.TrimSpace(name)
	missing := teammateBlocked(teammateReasonReferenceNotFound, fmt.Sprintf("%s %q was not found", kind, name))
	if name == "" {
		return missing
	}
	if err := p.reader().Get(ctx, client.ObjectKey{Namespace: p.teammate.Namespace, Name: name}, object); err != nil {
		if apierrors.IsNotFound(err) {
			return missing
		}
		return err
	}
	if !object.GetDeletionTimestamp().IsZero() {
		return missing
	}
	return nil
}

func teammateDedicated(object client.Object) bool {
	return object.GetAnnotations()[TeammateOnlyAnnotation] == booleanTrueValue
}

func (p *teammatePass) verifyCharter(ctx context.Context) error {
	charter := &p.teammate.Spec.Charter
	configMap := &corev1.ConfigMap{}
	if err := p.resolve(ctx, "ConfigMap", charter.ConfigMapRef.Name, configMap); err != nil {
		return err
	}
	content, ok := configMap.BinaryData[charter.ConfigMapRef.Key]
	if text, found := configMap.Data[charter.ConfigMapRef.Key]; found {
		content, ok = []byte(text), true
	}
	if !ok || charter.Digest == "" || store.CanonicalBytesDigest(content) != charter.Digest {
		return teammateBlocked(teammateReasonCharterMismatch, "The charter does not match its digest")
	}
	return nil
}

func (p *teammatePass) verifyMonitors(ctx context.Context) (*corev1alpha1.WorkspaceConfig, error) {
	purview := &p.teammate.Spec.Purview
	var selected string
	if purview.TurnWorkspace != nil {
		selected = strings.TrimSpace(purview.TurnWorkspace.Monitor)
	}
	if selected != "" && !slices.Contains(purview.Monitors, selected) {
		return nil, teammateBlocked(teammateReasonInvalidPurview, "The turn workspace must use a listed monitor")
	}
	var workspace *corev1alpha1.WorkspaceConfig
	for _, name := range purview.Monitors {
		monitor := &corev1alpha1.RepositoryMonitor{}
		if err := p.resolve(ctx, "RepositoryMonitor", name, monitor); err != nil {
			return nil, err
		}
		if name != selected {
			continue
		}
		owner, repository, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
		if err != nil {
			return nil, teammateBlocked(teammateReasonInvalidPurview, "The turn workspace monitor has an unsupported repository URL")
		}
		workspace = &corev1alpha1.WorkspaceConfig{
			Intent: corev1alpha1.WorkspaceIntentRead, GitRepo: fmt.Sprintf("https://github.com/%s/%s.git", owner, repository),
			Branch:            strings.TrimSpace(monitor.Spec.Branch),
			ReadCredentialRef: workspaceCredentialReference(repositoryMonitorReadCredentialRef(monitor)),
		}
	}
	return workspace, nil
}

func (p *teammatePass) verifyTools(ctx context.Context) error {
	for _, name := range p.teammate.Spec.Purview.Tools {
		tool := &corev1alpha1.Tool{}
		if err := p.resolve(ctx, "Tool", name, tool); err != nil {
			return err
		}
		if tool.Spec.BrokeredToolClass != corev1alpha1.AgentRuntimeBrokeredToolClassRead {
			return teammateBlocked(teammateReasonInvalidPurview, fmt.Sprintf("Tool %q must declare the read class", name))
		}
	}
	return nil
}

func (p *teammatePass) resolveToolPolicy(ctx context.Context, references *teammateReferences) error {
	runtime := references.agent.Spec.Runtime
	if runtime == nil {
		return teammateBlocked(teammateReasonRuntimeIncompatible, "The Agent must use an ACP runtime")
	}
	projected, err := ProjectTeammateBrokerRuntime(ctx, p.reader(), p.teammate, references.agent, references.workspace)
	if err != nil {
		return teammateBlockedBy(err, teammateReasonRuntimeIncompatible, "The Agent cannot enforce this Teammate's read-only tool policy")
	}
	references.runtime = projected
	if runtime.RuntimeRef == nil {
		return nil
	}
	policy, err := agentruntimepolicy.ResolveRuntimeRefPolicy(ctx, p.reader(), p.teammate.Namespace, references.agent)
	if err != nil || policy == nil {
		return teammateBlockedBy(err, teammateReasonRuntimeIncompatible, "The registered AgentRuntime policy could not be resolved")
	}
	exceeds := slices.ContainsFunc(policy.AllowedTools, func(tool string) bool { return !slices.Contains(projected.AllowedTools, tool) })
	if policy.WorkspaceIntent != corev1alpha1.WorkspaceIntentRead || policy.AllowBash || exceeds {
		return teammateBlocked(teammateReasonRuntimeIncompatible, "The registered AgentRuntime policy exceeds the Teammate purview")
	}
	references.runtime = &corev1alpha1.AgentRuntimeSpec{AllowedTools: append([]string{}, policy.AllowedTools...)}
	return nil
}

func (p *teammatePass) requireExclusive(ctx context.Context, agent *corev1alpha1.Agent) error {
	inUse := teammateBlocked(teammateReasonInUse, "Ordinary work still references the dedicated Agent")
	key := client.ObjectKeyFromObject(agent)
	matches := func(namespace string, references ...*corev1alpha1.AgentReference) bool {
		return slices.ContainsFunc(references, func(reference *corev1alpha1.AgentReference) bool {
			return reference != nil && agentRefKey(namespace, *reference) == key
		})
	}
	everywhere := client.InNamespace(p.WatchNamespace)

	tasks := &corev1alpha1.TaskList{}
	if err := p.reader().List(ctx, tasks, everywhere); err != nil {
		return err
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		live := task.Spec.Schedule != "" || !task.Status.Phase.IsTerminal()
		if live && matches(task.Namespace, task.Spec.AgentRef) &&
			(task.Namespace != p.teammate.Namespace || !p.controlsTask(task)) {
			return inUse
		}
	}

	monitors := &corev1alpha1.RepositoryMonitorList{}
	if err := p.reader().List(ctx, monitors, everywhere); err != nil {
		return err
	}
	for i := range monitors.Items {
		agents := &monitors.Items[i].Spec.Agents
		if matches(monitors.Items[i].Namespace, agents.Reviewer, agents.Triager, agents.Researcher,
			agents.Planner, agents.Repairer, agents.Implementer) {
			return inUse
		}
	}

	scans := &corev1alpha1.RepositoryScanList{}
	if err := p.reader().List(ctx, scans, everywhere); err != nil {
		return err
	}
	for i := range scans.Items {
		spec := &scans.Items[i].Spec
		if matches(scans.Items[i].Namespace, &spec.AnalysisAgentRef, spec.ScoutAgentRef, spec.ValidationAgentRef, spec.PatchAgentRef) {
			return inUse
		}
	}

	bindings := &gatewayv1alpha1.GatewayBindingList{}
	if err := p.reader().List(ctx, bindings, everywhere); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for i := range bindings.Items {
		if matches(bindings.Items[i].Namespace, &corev1alpha1.AgentReference{Name: bindings.Items[i].Spec.AgentRef.Name}) {
			return inUse
		}
	}
	return nil
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	agentExecutionBindingConflictReason = "BindingConflict"
	agentExecutionSettingsReason        = "ExecutionSettings"
)

var errExternalAgentRuntimeMCPToolDescriptorsNotConformed = errors.New("external AgentRuntime MCP tool descriptors do not match current conformance")

type frozenExternalRuntimeBindingDriftError struct{ err error }

func (e *frozenExternalRuntimeBindingDriftError) Error() string { return e.err.Error() }
func (e *frozenExternalRuntimeBindingDriftError) Unwrap() error { return e.err }

func frozenExternalRuntimeBindingDrift(err error) error {
	if err == nil {
		return nil
	}
	return &frozenExternalRuntimeBindingDriftError{err: err}
}

func isFrozenExternalRuntimeBindingDrift(err error) bool {
	var drift *frozenExternalRuntimeBindingDriftError
	return errors.As(err, &drift)
}

type agentExecutionCandidate struct {
	binding             corev1alpha1.AgentExecutionBinding
	snapshotBody        []byte
	workspaceSessionUID string
	model               string
	reasoningEffort     string
}

type agentExecutionSnapshotBody struct {
	SchemaVersion      int32                                   `json:"schemaVersion"`
	ContractVersion    string                                  `json:"contractVersion"`
	Backend            string                                  `json:"backend"`
	RuntimeType        string                                  `json:"runtimeType"`
	Agent              agentExecutionSnapshotAgent             `json:"agent"`
	Configuration      agentExecutionSnapshotConfig            `json:"configuration"`
	RuntimeImage       string                                  `json:"runtimeImage"`
	RuntimeProfile     harnessv2.RuntimeProfile                `json:"runtimeProfile"`
	ProfileDigest      string                                  `json:"profileDigest"`
	PoolName           string                                  `json:"poolName"`
	MCPConfiguration   *harnessv2.MCPPolicyConfiguration       `json:"mcpConfiguration,omitempty"`
	Prompt             string                                  `json:"prompt"`
	Timeout            string                                  `json:"timeout,omitempty"`
	RetryPolicy        *corev1alpha1.RetryPolicy               `json:"retryPolicy,omitempty"`
	SessionRef         *corev1alpha1.SessionReference          `json:"sessionRef,omitempty"`
	Workspace          *corev1alpha1.WorkspaceConfig           `json:"workspace,omitempty"`
	RuntimeOverride    *corev1alpha1.AgentRuntimeSpec          `json:"runtimeOverride,omitempty"`
	DefaultTools       *agentExecutionSnapshotToolPolicy       `json:"defaultTools,omitempty"`
	ExternalRuntime    *agentExecutionSnapshotExternalRuntime  `json:"externalRuntime,omitempty"`
	ExecutionWorkspace *agentExecutionSnapshotWorkspaceBinding `json:"executionWorkspace,omitempty"`
	Connections        []agentExecutionSnapshotConnection      `json:"connections,omitempty"`
	GatewayGrant       *gatewayruntime.TaskGrant               `json:"gatewayGrant,omitempty"`
	Teammate           *agentExecutionSnapshotTeammate         `json:"teammate,omitempty"`
	Room               bool                                    `json:"room,omitempty"`
}

type agentExecutionSnapshotConnection struct {
	PolicyName       string `json:"policyName"`
	Tool             string `json:"tool,omitempty"`
	Provider         string `json:"provider"`
	ConnectionName   string `json:"connectionName"`
	UID              string `json:"uid"`
	Generation       int64  `json:"generation"`
	GrantSequence    int64  `json:"grantSequence"`
	Mode             string `json:"mode"`
	PolicyUID        string `json:"policyUID,omitempty"`
	PolicyGeneration int64  `json:"policyGeneration,omitempty"`
}

type agentExecutionSnapshotExternalRuntime struct {
	KubernetesRecovery              *corev1alpha1.AgentRuntimeKubernetesRecoverySpec `json:"kubernetesRecovery,omitempty"`
	Namespace                       string                                           `json:"namespace"`
	Endpoint                        string                                           `json:"endpoint"`
	RuntimeInstanceID               string                                           `json:"runtimeInstanceID"`
	Limits                          harnessv2.ProtocolLimits                         `json:"limits"`
	WorkspaceGovernance             harnessv2.WorkspaceGovernanceCapabilities        `json:"workspaceGovernance"`
	SupportsDrain                   bool                                             `json:"supportsDrain"`
	SupportsPublicationFinalization bool                                             `json:"supportsPublicationFinalization"`
	ControllerAuth                  agentExecutionSnapshotSecretRef                  `json:"controllerAuth"`
	OperationCapability             agentExecutionSnapshotSecretRef                  `json:"operationCapability"`
}

type agentExecutionSnapshotWorkspaceBinding struct {
	Provider          string                                     `json:"provider"`
	ReusePolicy       string                                     `json:"reusePolicy"`
	CleanupPolicy     string                                     `json:"cleanupPolicy"`
	WorkspaceSlot     string                                     `json:"workspaceSlot"`
	SessionUID        string                                     `json:"sessionUID,omitempty"`
	SessionKey        string                                     `json:"sessionKey"`
	TemplateNamespace string                                     `json:"templateNamespace,omitempty"`
	TemplateName      string                                     `json:"templateName,omitempty"`
	Class             *agentExecutionSnapshotWorkspaceClass      `json:"class,omitempty"`
	RestoreFrom       *corev1alpha1.WorkspaceCheckpointReference `json:"restoreFrom,omitempty"`
	BindingDigest     string                                     `json:"bindingDigest"`
}

type agentExecutionSnapshotWorkspaceClass struct {
	Name                     string                                    `json:"name"`
	UID                      string                                    `json:"uid"`
	Generation               int64                                     `json:"generation"`
	ProfileHash              string                                    `json:"profileHash"`
	ProviderName             string                                    `json:"providerName"`
	ProviderUID              string                                    `json:"providerUID"`
	ProviderGeneration       int64                                     `json:"providerGeneration"`
	ProviderConfigUID        string                                    `json:"providerConfigUID,omitempty"`
	ControllerName           string                                    `json:"controllerName,omitempty"`
	LifecycleContractVersion string                                    `json:"lifecycleContractVersion,omitempty"`
	ProviderConfigRef        *workspacev1alpha1.TypedObjectReference   `json:"providerConfigRef,omitempty"`
	ProviderConfigBinding    *workspacev1alpha1.ImmutableObjectBinding `json:"providerConfigBinding,omitempty"`
	ParametersRef            *workspacev1alpha1.TypedObjectReference   `json:"parametersRef,omitempty"`
	ParametersBinding        *workspacev1alpha1.ImmutableObjectBinding `json:"parametersBinding,omitempty"`
	EffectiveOnDetach        string                                    `json:"effectiveOnDetach"`
	SuspendMode              string                                    `json:"suspendMode,omitempty"`
	SandboxVolume            *agentExecutionSnapshotSandboxVolume      `json:"sandboxVolume,omitempty"`
	MaxSuspended             *int32                                    `json:"maxSuspended,omitempty"`
	SuspendAfterDetach       string                                    `json:"suspendAfterDetach,omitempty"`
	DefaultOnDetach          string                                    `json:"defaultOnDetach"`
	AllowedOnDetach          []string                                  `json:"allowedOnDetach"`
	DetachTimeout            string                                    `json:"detachTimeout"`
	IdleTimeout              string                                    `json:"idleTimeout,omitempty"`
	MaxLifetime              string                                    `json:"maxLifetime,omitempty"`
	DeletionPolicy           struct {
		ProviderResources string `json:"providerResources"`
		PersistentVolumes string `json:"persistentVolumes"`
		Checkpoints       string `json:"checkpoints"`
	} `json:"deletionPolicy"`
}

type agentExecutionSnapshotSandboxVolume struct {
	StorageClassName string   `json:"storageClassName,omitempty"`
	StorageClassUID  string   `json:"storageClassUID,omitempty"`
	AccessModes      []string `json:"accessModes"`
	Capacity         string   `json:"capacity"`
}

type agentExecutionSnapshotAgent struct {
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
}

type agentExecutionSnapshotConfig struct {
	AgentUID        string `json:"agentUID"`
	AgentGeneration int64  `json:"agentGeneration"`
	ProviderKind    string `json:"providerKind"`
	Model           string `json:"model"`
	MaxTurns        int32  `json:"maxTurns"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	SystemPrompt    string `json:"systemPrompt,omitempty"`

	ToolOutputTokenLimit int32 `json:"toolOutputTokenLimit,omitempty"`

	AutoCompactTokenLimit int32 `json:"autoCompactTokenLimit,omitempty"`
}

type agentExecutionSnapshotToolPolicy struct {
	AllowedToolsOmitted bool     `json:"allowedToolsOmitted"`
	AllowedTools        []string `json:"allowedTools"`
	AllowBash           *bool    `json:"allowBash,omitempty"`
}

type agentExecutionSnapshotSecretRef struct {
	Role            string   `json:"role"`
	Namespace       string   `json:"namespace"`
	Name            string   `json:"name"`
	UID             string   `json:"uid"`
	ResourceVersion string   `json:"resourceVersion"`
	Keys            []string `json:"keys"`
}

type verifiedAgentExecution struct {
	binding          *corev1alpha1.AgentExecutionBinding
	snapshot         *store.AgentExecutionSnapshot
	promptAttempt    *store.PromptAttempt
	body             agentExecutionSnapshotBody
	plan             ACPRuntimePlan
	externalRuntime  *corev1alpha1.AgentRuntime
	frozenTask       *corev1alpha1.Task
	configuration    harnessv2.AgentSessionConfiguration
	mcpConfiguration harnessv2.MCPPolicyConfiguration
}

func (r *TaskReconciler) resolveAgentExecutionCandidate(
	ctx context.Context,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
) (*agentExecutionCandidate, error) {
	return r.resolveAgentExecutionCandidateWithWorkspaceSessionUID(ctx, task, agent, "")
}

//nolint:gocyclo // Every authority frozen into the snapshot is resolved and checked in order before the binding is built.
func (r *TaskReconciler) resolveAgentExecutionCandidateWithWorkspaceSessionUID(
	ctx context.Context,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	workspaceSessionUID string,
) (*agentExecutionCandidate, error) {
	if r.AgentExecutionSnapshots == nil {
		return nil, errors.New("encrypted agent execution snapshot store is required; execution admission fails closed")
	}
	if task == nil || task.UID == "" || task.Generation < 1 {
		return nil, errors.New("task UID and positive spec generation are required for execution binding")
	}
	if _, gated := task.Annotations[repositoryMonitorAnnotationAskReplyPolicy]; gated {
		if reason := repositoryMonitorAskRuntimeReason(task, agent); reason != "" {
			return nil, permanentACPAgentConfiguration(errors.New(reason))
		}
	}
	teammate, err := acpTeammateTaskIdentity(task)
	if err != nil {
		return nil, err
	}
	if gatewayruntime.IsRoomTask(task) {
		if err := validateRoomRuntime(task, agent); err != nil {
			return nil, permanentACPAgentConfiguration(err)
		}
		if err := r.GatewayService.ValidateRoomStart(ctx, task, string(agent.UID), agent.Generation); err != nil {
			return nil, err
		}
	}
	if teammate != nil && strings.TrimSpace(workspaceSessionUID) != "" {
		return nil, errACPTeammateUnsupported
	}
	room, err := acpRoomTaskIdentity(task)
	if err != nil {
		return nil, err
	}
	if agent != nil && agent.Spec.Runtime != nil && agent.Spec.Runtime.RuntimeRef != nil &&
		strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		if room != "" {
			return nil, permanentACPAgentConfiguration(errors.New("room Tasks require the built-in Claude runtime"))
		}
		if strings.TrimSpace(workspaceSessionUID) != "" || taskRequestsExecutionWorkspace(task) {
			return nil, permanentACPAgentConfiguration(errors.New("external v2 AgentRuntime bindings do not support Task.spec.execution.workspace"))
		}
		return r.resolveExternalAgentExecutionCandidate(ctx, task, agent)
	}
	agent = withEffectiveBuiltInContract(agent, r.Mode)

	task, err = r.projectACPReplyPolicy(ctx, task, agent, false)
	if err != nil {
		return nil, err
	}
	reader := uncachedReader(r.APIReader, r.Client)
	configuration, err := resolveACPAgentSessionConfiguration(ctx, reader, task, agent)
	if err != nil {
		return nil, err
	}
	task, agent, connectorClassification, err := adjustInputsForConnectorTools(ctx, reader, r.MCPRegistry, task, agent)
	if err != nil {
		return nil, err
	}
	if task, agent, err = adjustInputsForForwardingWrites(ctx, reader, task, agent, connectorClassification); err != nil {
		return nil, err
	}
	if gatewayruntime.IsRoomTask(task) {
		if err := validateRoomRuntime(task, agent); err != nil {
			return nil, permanentACPAgentConfiguration(err)
		}
	}
	if err := r.validateExecutionCandidateMounts(task, agent, workspaceSessionUID); err != nil {
		return nil, err
	}
	plan, err := PlanACPRuntimeWithConfiguration(task, agent, r.ACPRuntimeImages, configuration)
	if err != nil {
		return nil, permanentACPAgentConfiguration(err)
	}
	workspaceBinding, workspaceSessionUID, err := r.resolveExecutionCandidateWorkspace(ctx, task, workspaceSessionUID)
	if err != nil {
		return nil, err
	}
	plan, err = applyACPWorkspaceBindingToPlan(plan, workspaceBinding)
	if err != nil {
		return nil, err
	}
	if teammate != nil || room != "" {
		plan.Teammate = teammate.runtimeTeammate()
		plan.Room = room
		plan, err = acpRuntimePlanWithImage(plan, plan.Image)
		if err != nil {
			return nil, permanentACPAgentConfiguration(err)
		}
	}
	mcpConfiguration, err := r.resolveExecutionCandidateMCPConfiguration(ctx, reader, task, agent, plan.Profile)
	if err != nil {
		return nil, err
	}
	frozenConnections, frozenClassification, frozenTools, err := freezeRequesterConnectionsClassified(ctx, reader, r.MCPRegistry, task, mcpConfiguration)
	if err != nil {
		return nil, fmt.Errorf("freeze requester connections: %w", err)
	}
	if err := connectorClassificationUnchanged(connectorClassification, frozenClassification, frozenTools); err != nil {
		return nil, err
	}

	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, types.NamespacedName{Name: task.Namespace}, namespace); err != nil {
		return nil, fmt.Errorf("resolve task namespace identity: %w", err)
	}

	body := baseExecutionCandidateSnapshotBody(task, agent, configuration, plan, workspaceBinding)
	body.MCPConfiguration = &mcpConfiguration
	body.Connections = frozenConnections
	body.Room = room != ""
	if _, err := frozenACPRoomIdentity(body); err != nil {
		return nil, permanentACPAgentConfiguration(err)
	}

	body.GatewayGrant, err = r.freezeGatewayTaskGrant(ctx, task, agent, mcpConfiguration)
	if err != nil {
		return nil, err
	}
	body.Teammate, err = r.freezeACPTeammateTurn(ctx, task, agent, body)
	if err != nil {
		return nil, err
	}
	encoded, err := canonicalAgentExecutionSnapshotBody(body)
	if err != nil {
		return nil, err
	}
	snapshotDigest := store.CanonicalAgentExecutionSnapshotDigest(encoded)
	identity, err := r.agentExecutionIdentity(ctx, task, agent)
	if err != nil {
		return nil, err
	}
	if identity != nil {
		identity.ActsForRequester = classificationActsForRequester(frozenClassification)
	}

	binding, err := executionCandidateBinding(task, agent, namespace.UID, snapshotDigest, string(plan.Digest), identity)
	if err != nil {
		return nil, err
	}

	return &agentExecutionCandidate{
		binding: binding, snapshotBody: encoded, workspaceSessionUID: workspaceSessionUID,
		model: configuration.Model, reasoningEffort: configuration.ReasoningEffort,
	}, nil
}

func (r *TaskReconciler) validateExecutionCandidateMounts(
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	workspaceSessionUID string,
) error {
	if len(agentToolboxes(agent)) > 0 && (strings.TrimSpace(workspaceSessionUID) != "" || taskRequestsExecutionWorkspace(task)) {
		return permanentACPAgentConfiguration(errors.New(
			"runtime.toolboxes are not supported with Task.spec.execution.workspace; execution workspaces cannot mount toolboxes yet",
		))
	}
	if len(agentSkills(agent)) > 0 && (strings.TrimSpace(workspaceSessionUID) != "" || taskRequestsExecutionWorkspace(task)) {
		return permanentACPAgentConfiguration(errors.New(acpSkillsExecutionWorkspaceError))
	}
	if reason := r.ACPToolboxPolicy.agentToolboxPlanRejection(task, agent, false); reason != "" {
		return permanentACPAgentConfiguration(errors.New(reason))
	}
	if reason := r.ACPToolboxPolicy.agentSkillPlanRejection(task, agent, false); reason != "" {
		return permanentACPAgentConfiguration(errors.New(reason))
	}
	return nil
}

func (r *TaskReconciler) resolveExecutionCandidateWorkspace(
	ctx context.Context,
	task *corev1alpha1.Task,
	workspaceSessionUID string,
) (*ACPRuntimeWorkspaceBinding, string, error) {
	workspaceSessionUID = strings.TrimSpace(workspaceSessionUID)
	if workspaceSessionUID == "" && taskRequestsWorkspaceClass(task) &&
		task.Spec.Execution.Workspace.ReusePolicy == corev1alpha1.WorkspaceReusePolicySession {
		plannedUID, sessionErr := r.planExecutionCandidateSessionUID(ctx, task)
		if sessionErr != nil {
			return nil, "", sessionErr
		}
		workspaceSessionUID = plannedUID
	}
	var resolvedClass *acpResolvedWorkspaceClass
	var err error
	if workspaceSessionUID == "" {
		resolvedClass, err = r.resolveACPWorkspaceClass(ctx, task)
	} else {
		resolvedClass, err = r.resolveACPWorkspaceClassWithSessionUID(ctx, task, workspaceSessionUID)
	}
	if err != nil {
		return nil, "", classifyACPWorkspaceClassResolutionError(err)
	}
	workspaceBinding, err := validateACPWorkspaceBindingRequestWithClass(task, resolvedClass)
	if err != nil {
		return nil, "", permanentACPAgentConfiguration(err)
	}
	if workspaceBinding != nil && workspaceBinding.ReusePolicy == corev1alpha1.WorkspaceReusePolicySession {
		if workspaceSessionUID == "" {
			plannedUID, sessionErr := r.planExecutionCandidateSessionUID(ctx, task)
			if sessionErr != nil {
				return nil, "", sessionErr
			}
			workspaceSessionUID = plannedUID
		}
		if taskRequestsWorkspaceClass(task) {
			resolvedClass, err = r.resolveACPWorkspaceClassWithSessionUID(ctx, task, workspaceSessionUID)
			if err != nil {
				return nil, "", classifyACPWorkspaceClassResolutionError(err)
			}
		}
		workspaceBinding, err = resolveACPWorkspaceBindingWithClass(
			task, workspaceSessionUID, resolvedClass,
		)
		if err != nil {
			return nil, "", permanentACPAgentConfiguration(err)
		}
	}
	return workspaceBinding, workspaceSessionUID, nil
}

func (r *TaskReconciler) planExecutionCandidateSessionUID(ctx context.Context, task *corev1alpha1.Task) (string, error) {
	plannedUID, sessionErr := r.planACPWorkspaceSessionUID(ctx, task)
	if sessionErr != nil {
		wrapped := fmt.Errorf("plan immutable execution-workspace Session identity: %w", sessionErr)
		if permanentACPWorkspaceSessionPlanningError(sessionErr) {
			return "", permanentACPAgentConfiguration(wrapped)
		}
		return "", wrapped
	}
	return plannedUID, nil
}

func (r *TaskReconciler) resolveExecutionCandidateMCPConfiguration(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	profile harnessv2.RuntimeProfile,
) (harnessv2.MCPPolicyConfiguration, error) {
	var mcpConfiguration harnessv2.MCPPolicyConfiguration
	var err error
	if r.MCPRegistry != nil {
		mcpConfiguration, err = buildRuntimeSessionMCPConfigurationWithRegistry(
			ctx, reader, task, agent, profile, r.MCPRegistry,
		)
	} else {
		mcpConfiguration, err = buildRuntimeSessionMCPConfiguration(
			ctx, reader, task, agent, profile,
		)
	}
	if err != nil {
		return harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("resolve frozen ACP MCP configuration: %w", err)
	}
	mcpConfiguration.NativePermissions = taskNativePermissions(task.Spec.AgentRuntime)
	return mcpConfiguration, nil
}

func baseExecutionCandidateSnapshotBody(
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	configuration harnessv2.AgentSessionConfiguration,
	plan ACPRuntimePlan,
	workspaceBinding *ACPRuntimeWorkspaceBinding,
) agentExecutionSnapshotBody {
	body := agentExecutionSnapshotBody{
		SchemaVersion:   store.AgentExecutionSnapshotSchemaVersion,
		ContractVersion: string(corev1alpha1.AgentRuntimeContractHarnessV2),
		Backend:         string(corev1alpha1.AgentExecutionBackendRuntimePool),
		RuntimeType:     string(agent.Spec.Runtime.Type),
		Agent: agentExecutionSnapshotAgent{
			Namespace:  agent.Namespace,
			Name:       agent.Name,
			UID:        string(agent.UID),
			Generation: agent.Generation,
		},
		Configuration: agentExecutionSnapshotConfig{
			AgentUID:        configuration.AgentUID,
			AgentGeneration: configuration.AgentGeneration,
			ProviderKind:    configuration.ProviderKind,
			Model:           configuration.Model,
			MaxTurns:        configuration.MaxTurns,
			ReasoningEffort: configuration.ReasoningEffort,
			SystemPrompt:    configuration.SystemPrompt,

			ToolOutputTokenLimit: configuration.ToolOutputTokenLimit,

			AutoCompactTokenLimit: configuration.AutoCompactTokenLimit,
		},
		RuntimeImage:    plan.Image,
		RuntimeProfile:  plan.Profile,
		ProfileDigest:   string(plan.Digest),
		PoolName:        plan.PoolName,
		Prompt:          task.Spec.Prompt,
		RetryPolicy:     task.Spec.RetryPolicy.DeepCopy(),
		SessionRef:      task.Spec.SessionRef.DeepCopy(),
		Workspace:       task.Spec.Workspace.DeepCopy(),
		RuntimeOverride: task.Spec.AgentRuntime.DeepCopy(),
	}
	if task.Spec.Timeout != nil {
		body.Timeout = task.Spec.Timeout.Duration.String()
	}
	if workspaceBinding != nil {
		body.ExecutionWorkspace = &agentExecutionSnapshotWorkspaceBinding{
			Provider:          string(workspaceBinding.Provider),
			ReusePolicy:       string(workspaceBinding.ReusePolicy),
			CleanupPolicy:     string(workspaceBinding.CleanupPolicy),
			WorkspaceSlot:     workspaceBinding.WorkspaceSlot,
			SessionUID:        workspaceBinding.SessionUID,
			SessionKey:        workspaceBinding.SessionKey,
			TemplateNamespace: workspaceBinding.TemplateNamespace,
			TemplateName:      workspaceBinding.TemplateName,
			Class:             snapshotWorkspaceClassFromBinding(workspaceBinding.Class),
			RestoreFrom:       workspaceBinding.RestoreFrom.DeepCopy(),
			BindingDigest:     workspaceBinding.BindingDigest,
		}
	}
	if agent.Spec.Runtime.DefaultAllowedTools != nil || agent.Spec.Runtime.DefaultAllowBash != nil {
		body.DefaultTools = &agentExecutionSnapshotToolPolicy{
			AllowedToolsOmitted: agent.Spec.Runtime.DefaultAllowedTools == nil,
			AllowedTools:        append([]string(nil), agent.Spec.Runtime.DefaultAllowedTools...),
			AllowBash:           agent.Spec.Runtime.DefaultAllowBash,
		}
	}
	return body
}

func executionCandidateBinding(
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	namespaceUID types.UID,
	snapshotDigest string,
	runtimeProfileDigest string,
	identity *corev1alpha1.AgentExecutionIdentityRef,
) (corev1alpha1.AgentExecutionBinding, error) {
	binding := corev1alpha1.AgentExecutionBinding{
		SchemaVersion:   1,
		ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2,
		Backend:         corev1alpha1.AgentExecutionBackendRuntimePool,
		Task: corev1alpha1.AgentExecutionBindingTaskRef{
			NamespaceUID:        namespaceUID,
			UID:                 task.UID,
			BoundSpecGeneration: task.Generation,
		},
		Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace:  agent.Namespace,
			Name:       agent.Name,
			UID:        agent.UID,
			Generation: agent.Generation,
			Identity:   identity,
		},
		Snapshot: corev1alpha1.AgentExecutionSnapshotRef{
			ID:            string(task.UID) + "/" + snapshotDigest,
			Digest:        snapshotDigest,
			SchemaVersion: store.AgentExecutionSnapshotSchemaVersion,
		},
		RuntimeType:                       agent.Spec.Runtime.Type,
		RuntimeProfileDigest:              runtimeProfileDigest,
		RuntimeProfileDigestSchemaVersion: 1,
	}

	digest, err := canonicalAgentExecutionBindingDigest(binding)
	if err != nil {
		return corev1alpha1.AgentExecutionBinding{}, err
	}
	binding.BindingDigest = digest
	binding.BoundAt = metav1.Now()

	return binding, nil
}

func resolveExternalBindingTargets(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
) (*corev1.Namespace, *corev1alpha1.AgentRuntime, error) {
	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, types.NamespacedName{Name: task.Namespace}, namespace); err != nil {
		return nil, nil, fmt.Errorf("resolve Task namespace identity: %w", err)
	}
	runtime := &corev1alpha1.AgentRuntime{}
	runtimeName := strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name)
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: runtimeName}, runtime); err != nil {
		return nil, nil, fmt.Errorf("resolve external AgentRuntime %q: %w", runtimeName, err)
	}
	if runtime.UID == "" || runtime.Generation < 1 {
		return nil, nil, errors.New("external AgentRuntime immutable identity is incomplete")
	}
	if err := validateAgentRuntimeCeilingForRegistration(task, agent, runtime); err != nil {
		return nil, nil, permanentACPAgentConfiguration(err)
	}
	return namespace, runtime, nil
}

func (r *TaskReconciler) resolveExternalAgentExecutionCandidate(
	ctx context.Context,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
) (*agentExecutionCandidate, error) {
	if task == nil || task.UID == "" || task.Generation < 1 || agent == nil || agent.UID == "" || agent.Generation < 1 {
		return nil, errors.New("task and Agent immutable identities are required for an external v2 binding")
	}
	if agent.Spec.Runtime == nil || agent.Spec.Runtime.RuntimeRef == nil || strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) == "" {
		return nil, permanentACPAgentConfiguration(errors.New("external v2 binding requires Agent.spec.runtime.runtimeRef"))
	}
	reader := uncachedReader(r.APIReader, r.Client)
	if reader == nil {
		return nil, errors.New("API reader is required for external v2 binding")
	}

	namespace, runtime, err := resolveExternalBindingTargets(ctx, reader, task, agent)
	if err != nil {
		return nil, err
	}
	profile, external, err := r.resolveExternalAgentRuntimeSnapshot(ctx, task, runtime)
	if err != nil {
		return nil, err
	}
	task, err = r.projectACPReplyPolicy(ctx, task, agent, true)
	if err != nil {
		return nil, err
	}
	registry := r.MCPRegistry
	if registry == nil {
		registry = tools.DefaultRegistry
	}
	linkedBuiltins, err := r.checkExternalConnectorTools(ctx, reader, task, agent, runtime, profile.ProviderKind, registry)
	if err != nil {
		return nil, err
	}
	mcpConfiguration, err := buildExternalRuntimeSessionMCPConfigurationWithRegistry(
		ctx, reader, task, agent, runtime, profile, registry,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve frozen external v2 MCP configuration: %w", err)
	}
	if runtime.Status.ObservedCapabilities.MCPToolDescriptorDigest != mcpConfiguration.ToolPolicy.DescriptorDigest {
		return nil, errors.New("external AgentRuntime MCP tool descriptors have not passed current conformance")
	}
	var frozenConnections []agentExecutionSnapshotConnection
	if len(linkedBuiltins) > 0 {
		frozenConnections, err = freezeRequesterConnections(ctx, reader, r.MCPRegistry, task, mcpConfiguration)
		if err != nil {
			return nil, fmt.Errorf("freeze requester connections: %w", err)
		}
		if len(frozenConnections) != len(linkedBuiltins) {
			return nil, fmt.Errorf("the requester's linked account changed while the task was being bound; retrying")
		}
	}

	body := agentExecutionSnapshotBody{
		SchemaVersion:   store.AgentExecutionSnapshotSchemaVersion,
		ContractVersion: string(corev1alpha1.AgentRuntimeContractHarnessV2),
		Backend:         string(corev1alpha1.AgentExecutionBackendExternalEndpoint),
		Connections:     frozenConnections,
		Agent: agentExecutionSnapshotAgent{
			Namespace: agent.Namespace, Name: agent.Name, UID: string(agent.UID), Generation: agent.Generation,
		},
		RuntimeProfile:   profile,
		ProfileDigest:    runtime.Spec.Capabilities.Profile.Digest,
		MCPConfiguration: &mcpConfiguration,
		Prompt:           task.Spec.Prompt,
		RetryPolicy:      task.Spec.RetryPolicy.DeepCopy(),
		SessionRef:       task.Spec.SessionRef.DeepCopy(),
		Workspace:        task.Spec.Workspace.DeepCopy(),
		RuntimeOverride:  task.Spec.AgentRuntime.DeepCopy(),
		ExternalRuntime:  external,
	}
	if task.Spec.Timeout != nil {
		body.Timeout = task.Spec.Timeout.Duration.String()
	}
	if agent.Spec.Runtime.DefaultAllowedTools != nil || agent.Spec.Runtime.DefaultAllowBash != nil {
		body.DefaultTools = &agentExecutionSnapshotToolPolicy{
			AllowedToolsOmitted: agent.Spec.Runtime.DefaultAllowedTools == nil,
			AllowedTools:        append([]string(nil), agent.Spec.Runtime.DefaultAllowedTools...),
			AllowBash:           agent.Spec.Runtime.DefaultAllowBash,
		}
	}
	body.GatewayGrant, err = r.freezeGatewayTaskGrant(ctx, task, agent, mcpConfiguration)
	if err != nil {
		return nil, err
	}
	body.Teammate, err = r.freezeACPTeammateTurn(ctx, task, agent, body)
	if err != nil {
		return nil, err
	}
	encoded, err := canonicalAgentExecutionSnapshotBody(body)
	if err != nil {
		return nil, err
	}
	snapshotDigest := store.CanonicalAgentExecutionSnapshotDigest(encoded)
	identity, err := r.agentExecutionIdentity(ctx, task, agent)
	if err != nil {
		return nil, err
	}
	binding := corev1alpha1.AgentExecutionBinding{
		SchemaVersion:   1,
		ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2,
		Backend:         corev1alpha1.AgentExecutionBackendExternalEndpoint,
		Task: corev1alpha1.AgentExecutionBindingTaskRef{
			NamespaceUID: namespace.UID, UID: task.UID, BoundSpecGeneration: task.Generation,
		},
		Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace: agent.Namespace, Name: agent.Name, UID: agent.UID, Generation: agent.Generation,
			Identity: identity,
		},
		Snapshot: corev1alpha1.AgentExecutionSnapshotRef{
			ID: string(task.UID) + "/" + snapshotDigest, Digest: snapshotDigest,
			SchemaVersion: store.AgentExecutionSnapshotSchemaVersion,
		},
		RuntimeRef: &corev1alpha1.AgentExecutionRuntimeRef{
			Name: runtime.Name, UID: runtime.UID, Generation: runtime.Generation,
		},
		RuntimeProfileDigest:              runtime.Spec.Capabilities.Profile.Digest,
		RuntimeProfileDigestSchemaVersion: int32(harnessv2.ProfileDigestSchemaVersion),
	}
	binding.BindingDigest, err = canonicalAgentExecutionBindingDigest(binding)
	if err != nil {
		return nil, err
	}
	binding.BoundAt = metav1.Now()
	return &agentExecutionCandidate{binding: binding, snapshotBody: encoded}, nil
}

//nolint:gocyclo // External runtime admission keeps every registered, observed, and secret-authority check in one fail-closed boundary.
func (r *TaskReconciler) resolveExternalAgentRuntimeSnapshot(
	ctx context.Context,
	task *corev1alpha1.Task,
	runtime *corev1alpha1.AgentRuntime,
) (harnessv2.RuntimeProfile, *agentExecutionSnapshotExternalRuntime, error) {
	return r.resolveExternalAgentRuntimeSnapshotWithReadyRequirement(ctx, task, runtime, true)
}

//nolint:gocyclo // This keeps the existing fail-closed registration, observation, epoch, and Secret checks in one boundary while varying only admission readiness.
func (r *TaskReconciler) resolveExternalAgentRuntimeSnapshotWithReadyRequirement(
	ctx context.Context,
	task *corev1alpha1.Task,
	runtime *corev1alpha1.AgentRuntime,
	requireReady bool,
) (harnessv2.RuntimeProfile, *agentExecutionSnapshotExternalRuntime, error) {
	if runtime == nil {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime is required")
	}
	if err := validateAgentRuntimeSpec(runtime); err != nil {
		return harnessv2.RuntimeProfile{}, nil, permanentACPAgentConfiguration(err)
	}
	if err := externalAgentRuntimeConformanceError(task, runtime, requireReady); err != nil {
		return harnessv2.RuntimeProfile{}, nil, err
	}
	capabilities := runtime.Spec.Capabilities
	observed := runtime.Status.ObservedCapabilities
	if capabilities == nil || capabilities.Profile == nil || capabilities.Limits == nil ||
		capabilities.WorkspaceGovernance == nil || observed == nil || observed.Limits == nil || observed.WorkspaceGovernance == nil {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime current-generation conformance record is incomplete")
	}
	currentFence, err := r.ControllerEpochManager.CurrentFence(ctx)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, fmt.Errorf("resolve current controller epoch for external AgentRuntime binding: %w", err)
	}
	if observed.ControllerEpoch != currentFence.Epoch {
		return harnessv2.RuntimeProfile{}, nil, fmt.Errorf(
			"external AgentRuntime is fenced to controller epoch %d, current epoch is %d",
			observed.ControllerEpoch, currentFence.Epoch,
		)
	}
	profile, err := agentRuntimeProfile(*capabilities.Profile)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, permanentACPAgentConfiguration(err)
	}
	limits, err := agentRuntimeProtocolLimits(*capabilities.Limits)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, permanentACPAgentConfiguration(err)
	}
	observedLimits, err := agentRuntimeProtocolLimits(*observed.Limits)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime observed protocol limits are invalid")
	}
	governance, err := agentRuntimeWorkspaceGovernance(*capabilities.WorkspaceGovernance)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, permanentACPAgentConfiguration(err)
	}
	observedGovernance, err := agentRuntimeWorkspaceGovernance(*observed.WorkspaceGovernance)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime observed workspace governance is invalid")
	}
	if observed.ProtocolVersion != harnessv2.ProtocolVersion || observed.Transport != "http+ndjson" ||
		observed.ACPVersion != harnessv2.ACPProfileV1 || observed.RuntimeInstanceID != capabilities.RuntimeInstanceID ||
		observed.RuntimeProfileDigest != capabilities.Profile.Digest ||
		observed.ProfileDigestSchemaVersion != capabilities.Profile.DigestSchemaVersion ||
		observed.AdapterName != capabilities.Profile.AdapterName || observed.AdapterDigest != capabilities.Profile.AdapterDigest ||
		observed.ProviderKind != capabilities.Profile.ProviderKind || observed.Model != capabilities.Profile.Model ||
		observedLimits != limits || observedGovernance != governance ||
		observed.SupportsDrain != capabilities.SupportsDrain ||
		observed.SupportsPublicationFinalization != capabilities.SupportsPublicationFinalization {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime observed capabilities do not exactly match its registered v2 claims")
	}
	if !governance.Strict() {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime does not provide strict workspace governance")
	}
	if err := capabilities.ValidateStrictWorkspaceIntent(corev1alpha1.WorkspaceIntent(profile.WorkspaceIntent)); err != nil {
		return harnessv2.RuntimeProfile{}, nil, permanentACPAgentConfiguration(err)
	}
	reconciler := &AgentRuntimeReconciler{Client: r.Client, APIReader: r.APIReader}
	auth, err := reconciler.agentRuntimeAuthMaterial(ctx, runtime)
	if err != nil {
		return harnessv2.RuntimeProfile{}, nil, err
	}
	if runtime.Status.ObservedControllerAuthRefResourceVersion != auth.controllerResourceVersion ||
		runtime.Status.ObservedOperationCapabilityRefResourceVersion != auth.capabilityResourceVersion {
		return harnessv2.RuntimeProfile{}, nil, errors.New("external AgentRuntime authentication material changed after conformance")
	}
	controllerRef := runtime.Spec.ClientAuth.ControllerBearerTokenSecretRef
	capabilityRef := runtime.Spec.ClientAuth.OperationCapabilitySecretRef
	external := &agentExecutionSnapshotExternalRuntime{
		KubernetesRecovery:              runtime.Spec.Deployment.KubernetesRecovery,
		Namespace:                       runtime.Namespace,
		Endpoint:                        strings.TrimSpace(runtime.Spec.Deployment.Endpoint),
		RuntimeInstanceID:               capabilities.RuntimeInstanceID,
		Limits:                          limits,
		WorkspaceGovernance:             governance,
		SupportsDrain:                   capabilities.SupportsDrain,
		SupportsPublicationFinalization: capabilities.SupportsPublicationFinalization,
		ControllerAuth: agentExecutionSnapshotSecretRef{
			Role: "controller-auth", Namespace: runtime.Namespace, Name: controllerRef.Name,
			UID: string(auth.controllerSecretUID), ResourceVersion: auth.controllerResourceVersion, Keys: []string{controllerRef.Key},
		},
		OperationCapability: agentExecutionSnapshotSecretRef{
			Role: "operation-capability", Namespace: runtime.Namespace, Name: capabilityRef.Name,
			UID: string(auth.capabilitySecretUID), ResourceVersion: auth.capabilityResourceVersion, Keys: []string{capabilityRef.Key},
		},
	}
	return profile, external, nil
}

func permanentACPWorkspaceSessionPlanningError(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrValidation)
}

func classifyACPWorkspaceClassResolutionError(err error) error {
	if isRetryableACPWorkspaceClassResolutionError(err) || errors.Is(err, errACPWorkspacePlanningTransient) {
		return err
	}
	return permanentACPAgentConfiguration(err)
}

func canonicalAgentExecutionBindingDigest(binding corev1alpha1.AgentExecutionBinding) (string, error) {
	normalized := *binding.DeepCopy()
	normalized.BindingDigest = ""
	normalized.BoundAt = metav1.Time{}
	return acpDomainDigest("agent-execution-binding", normalized)
}

func canonicalAgentExecutionSnapshotBody(body agentExecutionSnapshotBody) ([]byte, error) {
	encoded, err := harnessv2.CanonicalValue(body)
	if err != nil {
		return nil, fmt.Errorf("canonicalize snapshot body: %w", err)
	}
	return encoded, nil
}

func (r *TaskReconciler) persistAgentExecutionSnapshot(
	ctx context.Context,
	task *corev1alpha1.Task,
	candidate *agentExecutionCandidate,
) error {
	return r.AgentExecutionSnapshots.PersistAgentExecutionSnapshot(ctx, store.AgentExecutionSnapshot{
		TaskUID:       string(task.UID),
		Digest:        candidate.binding.Snapshot.Digest,
		SchemaVersion: candidate.binding.Snapshot.SchemaVersion,
		Body:          candidate.snapshotBody,
	})
}

type errAgentExecutionBindingConflict struct {
	existingDigest  string
	candidateDigest string
}

func (e *errAgentExecutionBindingConflict) Error() string {
	return fmt.Sprintf("task already carries immutable execution binding %s; refusing to replace it with %s",
		e.existingDigest, e.candidateDigest)
}

func (r *TaskReconciler) persistAgentExecutionBinding(
	ctx context.Context,
	task *corev1alpha1.Task,
	candidate *agentExecutionCandidate,
) (*corev1alpha1.AgentExecutionBinding, error) {
	reader := uncachedReader(r.APIReader, r.Client)
	current := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, current); err != nil {
		return nil, fmt.Errorf("uncached task read before binding: %w", err)
	}
	if current.UID != task.UID {
		return nil, fmt.Errorf("task UID changed from %s to %s; never dispatching", task.UID, current.UID)
	}
	if existing := current.Status.AgentExecutionBinding; existing != nil {
		if existing.BindingDigest == candidate.binding.BindingDigest {
			current.DeepCopyInto(task)
			return task.Status.AgentExecutionBinding, nil
		}
		return nil, &errAgentExecutionBindingConflict{
			existingDigest:  existing.BindingDigest,
			candidateDigest: candidate.binding.BindingDigest,
		}
	}
	if current.Generation != candidate.binding.Task.BoundSpecGeneration {
		return nil, fmt.Errorf("task spec generation changed from bound candidate %d to %d; refusing stale binding",
			candidate.binding.Task.BoundSpecGeneration, current.Generation)
	}
	if !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("task is deleting; a deleting task may be classified only for cleanup and never dispatches")
	}
	if !controllerutil.ContainsFinalizer(current, labels.TaskFinalizer) {
		return nil, errors.New("task cleanup finalizer is missing; refusing to persist an executable binding")
	}
	base := current.DeepCopy()
	current.Status.AgentExecutionBinding = candidate.binding.DeepCopy()
	if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		latest := &corev1alpha1.Task{}
		if readErr := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, latest); readErr == nil &&
			latest.UID == task.UID {
			if existing := latest.Status.AgentExecutionBinding; existing != nil {
				if existing.BindingDigest == candidate.binding.BindingDigest {
					latest.DeepCopyInto(task)
					return task.Status.AgentExecutionBinding, nil
				}
				return nil, &errAgentExecutionBindingConflict{
					existingDigest:  existing.BindingDigest,
					candidateDigest: candidate.binding.BindingDigest,
				}
			}
		}
		return nil, fmt.Errorf("write-once binding patch: %w", err)
	}
	current.DeepCopyInto(task)
	return task.Status.AgentExecutionBinding, nil
}

func decodeAgentExecutionSnapshot(body []byte) (agentExecutionSnapshotBody, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var decoded agentExecutionSnapshotBody
	if err := decoder.Decode(&decoded); err != nil {
		return agentExecutionSnapshotBody{}, fmt.Errorf("decode agent execution snapshot: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return agentExecutionSnapshotBody{}, errors.New("decode agent execution snapshot: multiple JSON values")
		}
		return agentExecutionSnapshotBody{}, fmt.Errorf("decode agent execution snapshot trailer: %w", err)
	}
	return decoded, nil
}

//nolint:gocyclo // Snapshot validation intentionally checks every immutable v2 execution field together.
func validateAgentExecutionSnapshot(
	binding *corev1alpha1.AgentExecutionBinding,
	snapshot *store.AgentExecutionSnapshot,
	body agentExecutionSnapshotBody,
) (ACPRuntimePlan, harnessv2.AgentSessionConfiguration, harnessv2.MCPPolicyConfiguration, error) {
	if binding == nil || snapshot == nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("binding and execution snapshot are required")
	}
	key := store.AgentExecutionSnapshotKey{TaskUID: string(binding.Task.UID), Digest: binding.Snapshot.Digest}
	if binding.Snapshot.ID != key.ID() || snapshot.TaskUID != key.TaskUID || snapshot.Digest != key.Digest {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot identity does not exactly match the binding")
	}
	if binding.Snapshot.SchemaVersion != store.AgentExecutionSnapshotSchemaVersion ||
		snapshot.SchemaVersion != binding.Snapshot.SchemaVersion || body.SchemaVersion != binding.Snapshot.SchemaVersion {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("unsupported or mismatched execution snapshot schema version")
	}
	if binding.SchemaVersion != 1 || binding.RuntimeProfileDigestSchemaVersion != 1 {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("unsupported execution binding or RuntimeProfile digest schema version")
	}
	if computed := store.CanonicalAgentExecutionSnapshotDigest(snapshot.Body); computed != binding.Snapshot.Digest {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("execution snapshot body digest %s does not match binding digest %s", computed, binding.Snapshot.Digest)
	}
	canonicalBody, err := canonicalAgentExecutionSnapshotBody(body)
	if err != nil || !bytes.Equal(canonicalBody, snapshot.Body) {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot body is not canonical")
	}
	if body.ContractVersion != string(binding.ContractVersion) || body.Backend != string(binding.Backend) ||
		body.RuntimeType != string(binding.RuntimeType) || binding.Agent == nil ||
		body.Agent.Namespace != binding.Agent.Namespace || body.Agent.Name != binding.Agent.Name ||
		body.Agent.UID != string(binding.Agent.UID) || body.Agent.Generation != binding.Agent.Generation {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot route or Agent identity does not exactly match the binding")
	}
	if body.Timeout != "" {
		if _, err := time.ParseDuration(body.Timeout); err != nil {
			return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("validate frozen Task timeout: %w", err)
		}
	}
	if err := body.RuntimeProfile.Validate(); err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("validate frozen RuntimeProfile: %w", err)
	}
	if body.MCPConfiguration == nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot is missing the frozen MCP policy configuration")
	}
	mcpConfiguration := *body.MCPConfiguration
	if err := mcpConfiguration.ValidateProfile(body.RuntimeProfile); err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("validate frozen MCP policy configuration: %w", err)
	}
	profileDigest, err := harnessv2.CanonicalProfileDigest(body.RuntimeProfile)
	if err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("digest frozen RuntimeProfile: %w", err)
	}
	if string(profileDigest) != body.ProfileDigest || body.ProfileDigest != binding.RuntimeProfileDigest {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("frozen RuntimeProfile digest does not exactly match the binding")
	}
	if err := validateFrozenNativePermissions(binding.Backend, body.RuntimeOverride, mcpConfiguration.NativePermissions); err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, err
	}
	if err := validateFrozenACPTeammate(body); err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, err
	}
	room, err := frozenACPRoomIdentity(body)
	if err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("validate frozen room: %w", err)
	}
	if binding.Backend == corev1alpha1.AgentExecutionBackendExternalEndpoint {
		if err := validateExternalAgentExecutionSnapshot(binding, body); err != nil {
			return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, err
		}
		return ACPRuntimePlan{Profile: body.RuntimeProfile, Digest: profileDigest},
			harnessv2.AgentSessionConfiguration{}, mcpConfiguration, nil
	}
	if binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool || binding.RuntimeRef != nil || body.ExternalRuntime != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot has an unsupported or inconsistent ACP backend")
	}
	configuration := harnessv2.AgentSessionConfiguration{
		AgentUID: body.Configuration.AgentUID, AgentGeneration: body.Configuration.AgentGeneration,
		ProviderKind: body.Configuration.ProviderKind, Model: body.Configuration.Model,
		MaxTurns: body.Configuration.MaxTurns, ReasoningEffort: body.Configuration.ReasoningEffort,
		SystemPrompt: body.Configuration.SystemPrompt, ToolOutputTokenLimit: body.Configuration.ToolOutputTokenLimit,
		AutoCompactTokenLimit: body.Configuration.AutoCompactTokenLimit,
	}
	if configuration.AgentUID != body.Agent.UID || configuration.AgentGeneration != body.Agent.Generation {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot configuration Agent identity is inconsistent")
	}
	if body.RuntimeType != body.Configuration.ProviderKind || body.RuntimeType != body.RuntimeProfile.ProviderKind {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("execution snapshot runtime type is inconsistent with the frozen configuration/profile")
	}
	if err := configuration.ValidateProfile(body.RuntimeProfile); err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, fmt.Errorf("validate frozen Agent configuration: %w", err)
	}
	if !ACPRuntimeImageAvailable(body.RuntimeImage) {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("frozen runtime image is not digest pinned")
	}
	wantPlan, err := acpRuntimePlanWithImage(ACPRuntimePlan{
		Profile: body.RuntimeProfile, Digest: profileDigest, Teammate: body.Teammate.runtimeTeammate(), Room: room,
	}, body.RuntimeImage)
	if err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, err
	}
	wantPoolName := wantPlan.PoolName
	workspaceBinding, err := verifiedSnapshotWorkspaceBinding(binding, body)
	if err != nil {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, err
	}
	if workspaceBinding != nil {
		workspacePlan, workspaceErr := applyACPWorkspaceBindingToPlan(ACPRuntimePlan{
			PoolName: wantPoolName, Image: body.RuntimeImage, Profile: body.RuntimeProfile, Digest: profileDigest,
		}, workspaceBinding)
		if workspaceErr != nil {
			return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, workspaceErr
		}
		wantPoolName = workspacePlan.PoolName
	}
	if strings.TrimSpace(body.PoolName) == "" || body.PoolName != wantPoolName {
		return ACPRuntimePlan{}, harnessv2.AgentSessionConfiguration{}, harnessv2.MCPPolicyConfiguration{}, errors.New("frozen RuntimePool identity is inconsistent")
	}
	return ACPRuntimePlan{
		PoolName: body.PoolName, Image: body.RuntimeImage, Profile: body.RuntimeProfile, Digest: profileDigest,
		Workspace: workspaceBinding, Teammate: body.Teammate.runtimeTeammate(), Room: room,
	}, configuration, mcpConfiguration, nil
}

func validateFrozenNativePermissions(
	backend corev1alpha1.AgentExecutionBackend,
	runtimeOverride *corev1alpha1.AgentRuntimeSpec,
	mode harnessv2.NativePermissionMode,
) error {
	want := taskNativePermissions(runtimeOverride)
	if backend != corev1alpha1.AgentExecutionBackendRuntimePool && want != harnessv2.NativePermissionsPreapproved {
		return errors.New("execution snapshot asks for requester permission decisions on a backend that cannot ask before each tool")
	}
	if mode != want {
		return errors.New("frozen MCP policy native permission mode does not match the frozen permission decisions")
	}
	return nil
}

func validateExternalAgentExecutionSnapshot(
	binding *corev1alpha1.AgentExecutionBinding,
	body agentExecutionSnapshotBody,
) error {
	external := body.ExternalRuntime
	if binding == nil || binding.RuntimeRef == nil || external == nil {
		return errors.New("external v2 execution snapshot is missing its frozen AgentRuntime authority")
	}
	if binding.RuntimeType != "" || body.RuntimeType != "" || body.RuntimeImage != "" || body.PoolName != "" ||
		body.ExecutionWorkspace != nil || body.Configuration != (agentExecutionSnapshotConfig{}) {
		return errors.New("external v2 execution snapshot carries RuntimePool or adapter-owned configuration")
	}
	if strings.TrimSpace(binding.RuntimeRef.Name) == "" || binding.RuntimeRef.UID == "" || binding.RuntimeRef.Generation < 1 {
		return errors.New("external v2 execution binding has an incomplete AgentRuntime identity")
	}
	if strings.TrimSpace(external.Namespace) == "" || strings.TrimSpace(external.Endpoint) == "" ||
		strings.TrimSpace(external.RuntimeInstanceID) == "" {
		return errors.New("external v2 execution snapshot has an incomplete endpoint or runtime identity")
	}
	if err := validateAgentRuntimeEndpointSpec(external.Endpoint); err != nil {
		return fmt.Errorf("validate frozen external AgentRuntime endpoint: %w", err)
	}
	if err := external.Limits.Validate(); err != nil {
		return fmt.Errorf("validate frozen external AgentRuntime limits: %w", err)
	}
	if !external.WorkspaceGovernance.Strict() {
		return errors.New("external v2 execution snapshot does not provide strict workspace governance")
	}
	if body.RuntimeProfile.WorkspaceIntent == harnessv2.WorkspaceIntentWrite && !external.SupportsPublicationFinalization {
		return errors.New("external v2 execution snapshot does not support controller-owned publication finalization")
	}
	if err := validateExternalAgentRuntimeSnapshotSecret(external.Namespace, "controller-auth", external.ControllerAuth); err != nil {
		return err
	}
	return validateExternalAgentRuntimeSnapshotSecret(external.Namespace, "operation-capability", external.OperationCapability)
}

func validateExternalAgentRuntimeSnapshotSecret(namespace, role string, ref agentExecutionSnapshotSecretRef) error {
	if ref.Role != role || ref.Namespace != namespace || strings.TrimSpace(ref.Name) == "" || strings.TrimSpace(ref.UID) == "" ||
		strings.TrimSpace(ref.ResourceVersion) == "" || len(ref.Keys) != 1 || strings.TrimSpace(ref.Keys[0]) == "" {
		return fmt.Errorf("frozen external AgentRuntime %s Secret identity is incomplete", role)
	}
	return nil
}

func snapshotWorkspaceClassFromBinding(class *ACPWorkspaceClassBinding) *agentExecutionSnapshotWorkspaceClass {
	if class == nil {
		return nil
	}
	frozen := &agentExecutionSnapshotWorkspaceClass{
		Name:                     class.Name,
		UID:                      class.UID,
		Generation:               class.Generation,
		ProfileHash:              class.ProfileHash,
		ProviderName:             class.ProviderName,
		ProviderUID:              class.ProviderUID,
		ProviderGeneration:       class.ProviderGeneration,
		ProviderConfigUID:        class.ProviderConfigUID,
		ControllerName:           class.ControllerName,
		LifecycleContractVersion: class.LifecycleContractVersion,
		ProviderConfigRef:        class.ProviderConfigRef.DeepCopy(),
		ProviderConfigBinding:    class.ProviderConfigBinding.DeepCopy(),
		ParametersRef:            class.ParametersRef.DeepCopy(),
		ParametersBinding:        class.ParametersBinding.DeepCopy(),
		EffectiveOnDetach:        class.EffectiveOnDetach,
		SuspendMode:              class.SuspendMode,
		SuspendAfterDetach:       class.SuspendAfterDetach,
		DefaultOnDetach:          class.DefaultOnDetach,
		AllowedOnDetach:          append([]string(nil), class.AllowedOnDetach...),
		DetachTimeout:            class.DetachTimeout,
		IdleTimeout:              class.IdleTimeout,
		MaxLifetime:              class.MaxLifetime,
	}
	if class.SandboxVolume != nil {
		frozen.SandboxVolume = &agentExecutionSnapshotSandboxVolume{
			StorageClassName: class.SandboxVolume.StorageClassName,
			StorageClassUID:  class.SandboxVolume.StorageClassUID,
			AccessModes:      append([]string(nil), class.SandboxVolume.AccessModes...),
			Capacity:         class.SandboxVolume.Capacity,
		}
	}
	if class.MaxSuspendedWorkspaces != nil {
		limit := *class.MaxSuspendedWorkspaces
		frozen.MaxSuspended = &limit
	}
	frozen.DeletionPolicy.ProviderResources = class.DeletionPolicy.ProviderResources
	frozen.DeletionPolicy.PersistentVolumes = class.DeletionPolicy.PersistentVolumes
	frozen.DeletionPolicy.Checkpoints = class.DeletionPolicy.Checkpoints
	return frozen
}

func workspaceClassBindingFromSnapshot(class *agentExecutionSnapshotWorkspaceClass) *ACPWorkspaceClassBinding {
	if class == nil {
		return nil
	}
	return &ACPWorkspaceClassBinding{
		Name:                     class.Name,
		UID:                      class.UID,
		Generation:               class.Generation,
		ProfileHash:              class.ProfileHash,
		ProviderName:             class.ProviderName,
		ProviderUID:              class.ProviderUID,
		ProviderGeneration:       class.ProviderGeneration,
		ProviderConfigUID:        class.ProviderConfigUID,
		ControllerName:           class.ControllerName,
		LifecycleContractVersion: class.LifecycleContractVersion,
		ProviderConfigRef:        class.ProviderConfigRef.DeepCopy(),
		ProviderConfigBinding:    class.ProviderConfigBinding.DeepCopy(),
		ParametersRef:            class.ParametersRef.DeepCopy(),
		ParametersBinding:        class.ParametersBinding.DeepCopy(),
		EffectiveOnDetach:        class.EffectiveOnDetach,
		SuspendMode:              class.SuspendMode,
		SuspendAfterDetach:       class.SuspendAfterDetach,
		DefaultOnDetach:          class.DefaultOnDetach,
		AllowedOnDetach:          append([]string(nil), class.AllowedOnDetach...),
		DetachTimeout:            class.DetachTimeout,
		IdleTimeout:              class.IdleTimeout,
		MaxLifetime:              class.MaxLifetime,
		SandboxVolume:            sandboxVolumeFromSnapshot(class.SandboxVolume),
		MaxSuspendedWorkspaces: func() *int32 {
			if class.MaxSuspended == nil {
				return nil
			}
			limit := *class.MaxSuspended
			return &limit
		}(),
		DeletionPolicy: ACPWorkspaceClassDeletionPolicy{
			ProviderResources: class.DeletionPolicy.ProviderResources,
			PersistentVolumes: class.DeletionPolicy.PersistentVolumes,
			Checkpoints:       class.DeletionPolicy.Checkpoints,
		},
	}
}

func sandboxVolumeFromSnapshot(volume *agentExecutionSnapshotSandboxVolume) *ACPSandboxDurableVolume {
	if volume == nil {
		return nil
	}
	return &ACPSandboxDurableVolume{
		StorageClassName: volume.StorageClassName,
		StorageClassUID:  volume.StorageClassUID,
		AccessModes:      append([]string(nil), volume.AccessModes...),
		Capacity:         volume.Capacity,
	}
}

func verifiedSnapshotWorkspaceBinding(
	binding *corev1alpha1.AgentExecutionBinding,
	body agentExecutionSnapshotBody,
) (*ACPRuntimeWorkspaceBinding, error) {
	if body.ExecutionWorkspace == nil {
		return nil, nil
	}
	frozen := &ACPRuntimeWorkspaceBinding{
		Provider:          corev1alpha1.WorkspaceProvider(body.ExecutionWorkspace.Provider),
		ReusePolicy:       corev1alpha1.WorkspaceReusePolicy(body.ExecutionWorkspace.ReusePolicy),
		CleanupPolicy:     corev1alpha1.WorkspaceCleanupPolicy(body.ExecutionWorkspace.CleanupPolicy),
		WorkspaceSlot:     body.ExecutionWorkspace.WorkspaceSlot,
		SessionUID:        body.ExecutionWorkspace.SessionUID,
		SessionKey:        body.ExecutionWorkspace.SessionKey,
		TemplateNamespace: body.ExecutionWorkspace.TemplateNamespace,
		TemplateName:      body.ExecutionWorkspace.TemplateName,
		Class:             workspaceClassBindingFromSnapshot(body.ExecutionWorkspace.Class),
		RestoreFrom:       body.ExecutionWorkspace.RestoreFrom.DeepCopy(),
		BindingDigest:     body.ExecutionWorkspace.BindingDigest,
	}
	if err := validateSnapshotACPWorkspaceBindingValues(frozen); err != nil {
		return nil, err
	}
	wantSessionKey := "task:" + string(binding.Task.UID)
	if frozen.ReusePolicy == corev1alpha1.WorkspaceReusePolicySession {
		if body.SessionRef == nil || strings.TrimSpace(body.SessionRef.Name) == "" {
			return nil, errors.New("frozen execution workspace session reuse is missing the frozen sessionRef")
		}
		wantSessionKey = "session:" + frozen.SessionUID
	}
	if frozen.SessionKey != wantSessionKey {
		return nil, errors.New("frozen execution workspace session key does not match the immutable Task and session identity")
	}
	return frozen, nil
}

func (r *TaskReconciler) loadVerifiedACPWorkspaceBindingForSettlement(
	ctx context.Context,
	task *corev1alpha1.Task,
) (*ACPRuntimeWorkspaceBinding, error) {
	if task == nil {
		return nil, nil
	}
	reader := uncachedReader(r.APIReader, r.Client)
	current := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("uncached Task read before execution workspace settlement: %w", err)
	}
	if current.UID != task.UID {
		return nil, nil
	}
	binding := current.Status.AgentExecutionBinding
	if binding == nil || binding.ContractVersion != corev1alpha1.AgentRuntimeContractHarnessV2 ||
		binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool {
		return nil, nil
	}
	if binding.Task.UID != current.UID {
		return nil, errors.New("execution workspace settlement binding does not belong to the current Task UID")
	}
	canonicalDigest, err := canonicalAgentExecutionBindingDigest(*binding)
	if err != nil || canonicalDigest != binding.BindingDigest {
		return nil, errors.New("execution workspace settlement binding failed canonical integrity verification")
	}
	if r.AgentExecutionSnapshots == nil {
		return nil, errors.New("encrypted agent execution snapshot store is required for execution workspace settlement")
	}
	snapshot, err := r.AgentExecutionSnapshots.GetAgentExecutionSnapshot(ctx, store.AgentExecutionSnapshotKey{
		TaskUID: string(binding.Task.UID), Digest: binding.Snapshot.Digest,
	})
	if err != nil {
		return nil, fmt.Errorf("load immutable execution snapshot for workspace settlement: %w", err)
	}
	body, err := decodeAgentExecutionSnapshot(snapshot.Body)
	if err != nil {
		return nil, err
	}
	plan, _, _, err := validateAgentExecutionSnapshot(binding, snapshot, body)
	if err != nil {
		return nil, err
	}
	return plan.Workspace, nil
}

func frozenTaskFromAgentExecutionSnapshot(task *corev1alpha1.Task, binding *corev1alpha1.AgentExecutionBinding, body agentExecutionSnapshotBody) *corev1alpha1.Task {
	frozen := task.DeepCopy()
	frozen.Generation = binding.Task.BoundSpecGeneration
	frozen.Spec.Prompt = body.Prompt
	frozen.Spec.Timeout = nil
	if body.Timeout != "" {
		if duration, err := time.ParseDuration(body.Timeout); err == nil {
			frozen.Spec.Timeout = &metav1.Duration{Duration: duration}
		}
	}
	frozen.Spec.SessionRef = body.SessionRef.DeepCopy()
	frozen.Spec.Workspace = body.Workspace.DeepCopy()
	frozen.Spec.AgentRuntime = body.RuntimeOverride.DeepCopy()
	frozen.Spec.RetryPolicy = body.RetryPolicy.DeepCopy()
	return frozen
}

func (r *TaskReconciler) loadVerifiedBoundExecution(
	ctx context.Context,
	task *corev1alpha1.Task,
	binding *corev1alpha1.AgentExecutionBinding,
) (*verifiedAgentExecution, error) {
	return r.loadVerifiedBoundExecutionWithReadyRequirement(ctx, task, binding, true)
}

func (r *TaskReconciler) loadVerifiedBoundExecutionForActiveSession(
	ctx context.Context,
	task *corev1alpha1.Task,
	binding *corev1alpha1.AgentExecutionBinding,
) (*verifiedAgentExecution, error) {
	return r.loadVerifiedBoundExecutionWithReadyRequirement(ctx, task, binding, false)
}

//nolint:gocyclo // This keeps the existing immutable binding and snapshot verification in one boundary while varying only external admission readiness.
func (r *TaskReconciler) loadVerifiedBoundExecutionWithReadyRequirement(
	ctx context.Context,
	task *corev1alpha1.Task,
	binding *corev1alpha1.AgentExecutionBinding,
	requireExternalRuntimeReady bool,
) (*verifiedAgentExecution, error) {
	if r.AgentExecutionSnapshots == nil {
		return nil, errors.New("encrypted agent execution snapshot store is required; execution fails closed")
	}
	if task == nil || binding == nil {
		return nil, errors.New("task and execution binding are required")
	}
	reader := uncachedReader(r.APIReader, r.Client)
	current := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, current); err != nil {
		return nil, fmt.Errorf("uncached task read before executor side effect: %w", err)
	}
	if current.UID != task.UID {
		return nil, fmt.Errorf("task UID changed after binding; never dispatching")
	}
	if !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("task began deleting after binding; dispatch is cancelled")
	}
	if !requireExternalRuntimeReady && (current.Status.Execution == nil ||
		(current.Status.Execution.State != corev1alpha1.TaskExecutionStateSubmitting &&
			current.Status.Execution.State != corev1alpha1.TaskExecutionStateAccepted &&
			current.Status.Execution.State != corev1alpha1.TaskExecutionStateRunning)) {
		return nil, errors.New("active external RuntimeSession execution is unavailable")
	}
	persisted := current.Status.AgentExecutionBinding
	if persisted == nil || persisted.BindingDigest != binding.BindingDigest {
		return nil, fmt.Errorf("persisted binding does not match the verified candidate; refusing to dispatch")
	}
	canonicalDigest, err := canonicalAgentExecutionBindingDigest(*persisted)
	if err != nil || canonicalDigest != persisted.BindingDigest {
		return nil, fmt.Errorf("persisted binding failed canonical integrity verification")
	}
	if persisted.Task.UID != current.UID || persisted.Task.BoundSpecGeneration != current.Generation {
		return nil, fmt.Errorf("task UID/spec generation no longer exactly matches the immutable binding")
	}
	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, types.NamespacedName{Name: current.Namespace}, namespace); err != nil {
		return nil, fmt.Errorf("uncached namespace identity read before executor side effect: %w", err)
	}
	if namespace.UID == "" || namespace.UID != persisted.Task.NamespaceUID {
		return nil, errors.New("task namespace identity no longer exactly matches the immutable binding")
	}
	if persisted.ContractVersion != corev1alpha1.AgentRuntimeContractHarnessV2 ||
		(persisted.Backend != corev1alpha1.AgentExecutionBackendRuntimePool &&
			persisted.Backend != corev1alpha1.AgentExecutionBackendExternalEndpoint) {
		return nil, fmt.Errorf("binding route %s/%s is not dispatchable by the ACP executor", persisted.ContractVersion, persisted.Backend)
	}
	validated, err := r.loadValidatedAgentExecutionSnapshot(ctx, persisted)
	if err != nil {
		return nil, err
	}
	snapshot, body, plan := validated.snapshot, validated.body, validated.plan
	configuration, mcpConfiguration := validated.configuration, validated.mcpConfiguration
	if err := requireFrozenACPTeammateTurn(current, body.Teammate); err != nil {
		return nil, err
	}
	if err := requireFrozenACPRoom(current, body.Room); err != nil {
		return nil, err
	}
	var externalRuntime *corev1alpha1.AgentRuntime
	if persisted.Backend == corev1alpha1.AgentExecutionBackendExternalEndpoint {
		if persisted.RuntimeRef == nil || body.ExternalRuntime == nil || body.ExternalRuntime.Namespace != current.Namespace {
			return nil, errors.New("external v2 binding does not match the Task namespace")
		}
		runtime := &corev1alpha1.AgentRuntime{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: current.Namespace, Name: persisted.RuntimeRef.Name}, runtime); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, frozenExternalRuntimeBindingDrift(fmt.Errorf("load frozen external AgentRuntime: %w", err))
			}
			return nil, fmt.Errorf("load frozen external AgentRuntime: %w", err)
		}
		if runtime.Name != persisted.RuntimeRef.Name || runtime.UID != persisted.RuntimeRef.UID ||
			runtime.Generation != persisted.RuntimeRef.Generation {
			return nil, frozenExternalRuntimeBindingDrift(errors.New("external AgentRuntime identity or generation changed after binding"))
		}
		observed := runtime.Status.ObservedCapabilities
		if observed == nil || observed.MCPToolDescriptorDigest != mcpConfiguration.ToolPolicy.DescriptorDigest {
			return nil, frozenExternalRuntimeBindingDrift(errExternalAgentRuntimeMCPToolDescriptorsNotConformed)
		}
		reconciler := &AgentRuntimeReconciler{Client: r.Client, APIReader: r.APIReader}
		currentAuth, err := reconciler.agentRuntimeAuthMaterial(ctx, runtime)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, frozenExternalRuntimeBindingDrift(errors.New("external AgentRuntime authentication authority changed after binding"))
			}
			return nil, fmt.Errorf("revalidate frozen external AgentRuntime authentication authority: %w", err)
		}
		if string(currentAuth.controllerSecretUID) != body.ExternalRuntime.ControllerAuth.UID ||
			currentAuth.controllerResourceVersion != body.ExternalRuntime.ControllerAuth.ResourceVersion ||
			string(currentAuth.capabilitySecretUID) != body.ExternalRuntime.OperationCapability.UID ||
			currentAuth.capabilityResourceVersion != body.ExternalRuntime.OperationCapability.ResourceVersion {
			return nil, frozenExternalRuntimeBindingDrift(errors.New("external AgentRuntime authentication authority changed after binding"))
		}
		currentProfile, currentExternal, err := r.resolveExternalAgentRuntimeSnapshotWithReadyRequirement(
			ctx, current, runtime, requireExternalRuntimeReady,
		)
		if err != nil {
			return nil, fmt.Errorf("revalidate frozen external AgentRuntime: %w", err)
		}
		currentProfileDigest, err := harnessv2.CanonicalProfileDigest(currentProfile)
		if err != nil || currentProfileDigest != plan.Digest {
			return nil, frozenExternalRuntimeBindingDrift(errors.New("external AgentRuntime profile changed after binding"))
		}
		frozenAuthority, err := harnessv2.CanonicalValue(body.ExternalRuntime)
		if err != nil {
			return nil, fmt.Errorf("canonicalize frozen external AgentRuntime authority: %w", err)
		}
		currentAuthority, err := harnessv2.CanonicalValue(currentExternal)
		if err != nil || !bytes.Equal(frozenAuthority, currentAuthority) {
			return nil, frozenExternalRuntimeBindingDrift(errors.New("external AgentRuntime endpoint, capabilities, or authentication authority changed after binding"))
		}
		externalRuntime = runtime.DeepCopy()
	}
	return &verifiedAgentExecution{
		binding: persisted.DeepCopy(), snapshot: snapshot, body: body, plan: plan,
		externalRuntime: externalRuntime,
		frozenTask:      frozenTaskFromAgentExecutionSnapshot(current, persisted, body), configuration: configuration,
		mcpConfiguration: mcpConfiguration,
	}, nil
}

func (r *TaskReconciler) verifyBoundExecution(
	ctx context.Context,
	task *corev1alpha1.Task,
	binding *corev1alpha1.AgentExecutionBinding,
) error {
	verified, err := r.loadVerifiedBoundExecution(ctx, task, binding)
	if err == nil {
		handOnValidatedAgentExecutionSnapshot(ctx, verified)
	}
	return err
}

type validatedAgentExecutionSnapshotKey struct {
	taskUID        types.UID
	bindingDigest  string
	snapshotDigest string
}

type validatedAgentExecutionSnapshot struct {
	key              validatedAgentExecutionSnapshotKey
	snapshot         *store.AgentExecutionSnapshot
	body             agentExecutionSnapshotBody
	plan             ACPRuntimePlan
	configuration    harnessv2.AgentSessionConfiguration
	mcpConfiguration harnessv2.MCPPolicyConfiguration
}

type validatedAgentExecutionSnapshotPass struct {
	mu       sync.Mutex
	handed   *validatedAgentExecutionSnapshot
	verified *verifiedAgentExecution
}

type validatedAgentExecutionSnapshotPassKey struct{}

func withValidatedAgentExecutionSnapshotPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, validatedAgentExecutionSnapshotPassKey{}, &validatedAgentExecutionSnapshotPass{})
}

func validatedAgentExecutionSnapshotPassFrom(ctx context.Context) *validatedAgentExecutionSnapshotPass {
	pass, _ := ctx.Value(validatedAgentExecutionSnapshotPassKey{}).(*validatedAgentExecutionSnapshotPass)
	return pass
}

func validatedAgentExecutionSnapshotKeyFor(binding *corev1alpha1.AgentExecutionBinding) validatedAgentExecutionSnapshotKey {
	return validatedAgentExecutionSnapshotKey{
		taskUID: binding.Task.UID, bindingDigest: binding.BindingDigest, snapshotDigest: binding.Snapshot.Digest,
	}
}

func handOnValidatedAgentExecutionSnapshot(ctx context.Context, verified *verifiedAgentExecution) {
	pass := validatedAgentExecutionSnapshotPassFrom(ctx)
	if pass == nil || verified == nil || verified.binding == nil || verified.snapshot == nil {
		return
	}
	pass.mu.Lock()
	defer pass.mu.Unlock()
	pass.handed = &validatedAgentExecutionSnapshot{
		key: validatedAgentExecutionSnapshotKeyFor(verified.binding), snapshot: verified.snapshot, body: verified.body,
		plan: verified.plan, configuration: verified.configuration, mcpConfiguration: verified.mcpConfiguration,
	}
	pass.verified = verified
}

func (r *TaskReconciler) boundExecutionForQueuePass(ctx context.Context, task *corev1alpha1.Task) (*verifiedAgentExecution, error) {
	binding := task.Status.AgentExecutionBinding
	if task.Status.Execution != nil && !taskExecutionStateTerminal(task.Status.Execution.State) {
		if verified := takeVerifiedAgentExecution(ctx, task.UID, binding); verified != nil {
			return verified, nil
		}
	}
	return r.loadVerifiedBoundExecution(ctx, task, binding)
}

func takeVerifiedAgentExecution(
	ctx context.Context,
	taskUID types.UID,
	binding *corev1alpha1.AgentExecutionBinding,
) *verifiedAgentExecution {
	pass := validatedAgentExecutionSnapshotPassFrom(ctx)
	if pass == nil {
		return nil
	}
	pass.mu.Lock()
	defer pass.mu.Unlock()
	verified := pass.verified
	pass.verified = nil
	if verified == nil || binding == nil || binding.Task.UID != taskUID ||
		validatedAgentExecutionSnapshotKeyFor(verified.binding) != validatedAgentExecutionSnapshotKeyFor(binding) {
		return nil
	}
	pass.handed = nil
	return verified
}

func takeValidatedAgentExecutionSnapshot(ctx context.Context, key validatedAgentExecutionSnapshotKey) *validatedAgentExecutionSnapshot {
	pass := validatedAgentExecutionSnapshotPassFrom(ctx)
	if pass == nil {
		return nil
	}
	pass.mu.Lock()
	defer pass.mu.Unlock()
	handed := pass.handed
	pass.handed, pass.verified = nil, nil
	if handed == nil || handed.key != key {
		return nil
	}
	return handed
}

func (r *TaskReconciler) loadValidatedAgentExecutionSnapshot(
	ctx context.Context,
	persisted *corev1alpha1.AgentExecutionBinding,
) (*validatedAgentExecutionSnapshot, error) {
	key := validatedAgentExecutionSnapshotKeyFor(persisted)
	if handed := takeValidatedAgentExecutionSnapshot(ctx, key); handed != nil {
		return handed, nil
	}
	snapshot, err := r.AgentExecutionSnapshots.GetAgentExecutionSnapshot(ctx, store.AgentExecutionSnapshotKey{
		TaskUID: string(persisted.Task.UID), Digest: persisted.Snapshot.Digest,
	})
	if err != nil {
		return nil, fmt.Errorf("load immutable execution snapshot: %w", err)
	}
	body, err := decodeAgentExecutionSnapshot(snapshot.Body)
	if err != nil {
		return nil, err
	}
	plan, configuration, mcpConfiguration, err := validateAgentExecutionSnapshot(persisted, snapshot, body)
	if err != nil {
		return nil, err
	}
	return &validatedAgentExecutionSnapshot{
		key: key, snapshot: snapshot, body: body, plan: plan, configuration: configuration, mcpConfiguration: mcpConfiguration,
	}, nil
}

func (r *TaskReconciler) handleAgentExecutionBindingVerificationFailure(
	ctx context.Context,
	task *corev1alpha1.Task,
	err error,
	logMessage string,
) (ctrl.Result, error) {
	if task.Status.Execution == nil && isFrozenExternalRuntimeBindingDrift(err) {
		return r.failACPPlanningTask(
			ctx, task, corev1alpha1.TaskExecutionReason("InvalidRuntimeProfile"), err.Error(),
		)
	}
	if execution := task.Status.Execution; execution == nil || execution.State == corev1alpha1.TaskExecutionStateQueued ||
		execution.State == corev1alpha1.TaskExecutionStateReserved {
		if result, settleErr, handled := r.settleACPTeammateAdmissionError(ctx, task, err); handled {
			return result, settleErr
		}
		if errors.Is(err, errACPRoomBindingChanged) {
			return r.failACPPlanningTask(ctx, task, acpInvalidRuntimeProfileReason, err.Error())
		}
	}
	logf.FromContext(ctx).Error(err, logMessage)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func agentCacheBehind(ctx context.Context, reader client.Reader, agent *corev1alpha1.Agent) time.Duration {
	if agent == nil {
		return 0
	}
	log := logf.FromContext(ctx)
	live := &corev1alpha1.Agent{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name}, live)
	switch {
	case apierrors.IsNotFound(err):
		return 0
	case err != nil:
		log.Error(err, "uncached Agent read before execution binding")
		return 2 * time.Second
	case live.UID != agent.UID || live.Generation != agent.Generation:
		log.Info("execution binding waits for the Agent cache", "agent", agent.Name,
			"cachedGeneration", agent.Generation, "liveGeneration", live.Generation)
		return time.Second
	}
	return 0
}

func taskAdvancedPastBindingPass(decided, fresh *corev1alpha1.Task) bool {
	return fresh.Status.Phase != decided.Status.Phase ||
		fresh.DeletionTimestamp.IsZero() != decided.DeletionTimestamp.IsZero() ||
		(decided.Status.Execution == nil && fresh.Status.Execution != nil)
}

func (r *TaskReconciler) handleAgentExecutionCandidateFailure(
	ctx context.Context,
	task *corev1alpha1.Task,
	err error,
) (ctrl.Result, error) {
	if result, settleErr, settled := r.settleACPTeammateAdmissionError(ctx, task, err); settled {
		return result, settleErr
	}
	if isPermanentACPAgentConfigurationError(err) {
		return r.failACPPlanningTask(
			ctx, task, corev1alpha1.TaskExecutionReason("InvalidRuntimeProfile"), err.Error(),
		)
	}
	logf.FromContext(ctx).Error(err, "agent execution candidate resolution failed")
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func (r *TaskReconciler) ensureAgentExecutionBinding(
	ctx context.Context,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
) (ctrl.Result, error, bool) {
	log := logf.FromContext(ctx)
	if task == nil {
		return ctrl.Result{}, errors.New("task is required for execution binding"), true
	}
	reader := uncachedReader(r.APIReader, r.Client)
	if task.Status.AgentExecutionBinding == nil {
		current := &corev1alpha1.Task{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, current); err != nil {
			log.Error(err, "uncached Task read before execution binding")
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil, true
		}
		if current.UID != task.UID {
			log.Error(errors.New("task UID changed"), "execution binding withheld")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil, true
		}
		if current.Status.AgentExecutionBinding != nil {
			if taskAdvancedPastBindingPass(task, current) {
				return ctrl.Result{RequeueAfter: time.Second}, nil, true
			}
			current.DeepCopyInto(task)
		}
	}
	if existing := task.Status.AgentExecutionBinding; existing != nil {
		if err := r.verifyBoundExecution(ctx, task, existing); err != nil {
			result, handleErr := r.handleAgentExecutionBindingVerificationFailure(
				ctx, task, err, "bound execution verification failed",
			)
			return result, handleErr, true
		}
		if result, err, handled := r.requireBoundIdentityClaim(ctx, task, existing); handled {
			return result, err, true
		}
		return r.requireBoundAgentCeiling(ctx, task, reader, existing)
	}

	if wait := agentCacheBehind(ctx, reader, agent); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil, true
	}

	candidate, err := r.resolveAgentExecutionCandidate(ctx, task, agent)
	if errors.Is(err, errSessionOwnedByGateway) {
		result, failErr := r.failACPPlanningTask(ctx, task, gatewaySessionReason, gatewaySessionMessage)
		return result, failErr, true
	}
	if err != nil {
		result, handleErr := r.handleAgentExecutionCandidateFailure(ctx, task, err)
		return result, handleErr, true
	}
	if err := r.persistAgentExecutionSnapshot(ctx, task, candidate); err != nil {
		log.Error(err, "immutable execution snapshot persistence failed")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil, true
	}
	if candidate.workspaceSessionUID != "" {
		sessionUID, sessionErr := r.ensureACPWorkspaceSessionUID(ctx, task, candidate.workspaceSessionUID)
		if errors.Is(sessionErr, errSessionOwnedByGateway) {
			result, failErr := r.failACPPlanningTask(ctx, task, gatewaySessionReason, gatewaySessionMessage)
			return result, failErr, true
		}
		if sessionErr != nil {
			log.Error(sessionErr, "execution-workspace Session identity establishment failed")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil, true
		}
		if sessionUID != candidate.workspaceSessionUID {
			candidate, err = r.resolveAgentExecutionCandidateWithWorkspaceSessionUID(ctx, task, agent, sessionUID)
			if err != nil {
				if isPermanentACPAgentConfigurationError(err) {
					result, failErr := r.failACPPlanningTask(
						ctx, task, corev1alpha1.TaskExecutionReason("InvalidRuntimeProfile"), err.Error(),
					)
					return result, failErr, true
				}
				log.Error(err, "agent execution candidate rebuild after concurrent Session creation failed")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil, true
			}
			if err := r.persistAgentExecutionSnapshot(ctx, task, candidate); err != nil {
				log.Error(err, "immutable execution snapshot persistence failed after concurrent Session creation")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil, true
			}
		}
	}
	firstBinding := task.Status.AgentExecutionBinding == nil
	beforeBinding := task.DeepCopy()
	binding, err := r.persistAgentExecutionBinding(ctx, task, candidate)
	if err == nil && firstBinding {
		acpPreDispatch.mark(task, acpPreDispatchExecutionBound)
		r.recordAgentExecutionSettings(task, candidate)
	}
	if err != nil {
		conflict := &errAgentExecutionBindingConflict{}
		if errors.As(err, &conflict) {
			if r.Recorder != nil {
				r.Recorder.Eventf(task, corev1.EventTypeWarning, agentExecutionBindingConflictReason, "%s", err.Error())
			}
			result, failErr := r.failTask(ctx, task, err.Error())
			return result, failErr, true
		}
		log.Error(err, "write-once binding persistence failed")
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil, true
	}
	if taskAdvancedPastBindingPass(beforeBinding, task) {
		return ctrl.Result{RequeueAfter: time.Second}, nil, true
	}
	task.Status.AgentExecutionBinding = binding
	if err := r.verifyBoundExecution(ctx, task, binding); err != nil {
		result, handleErr := r.handleAgentExecutionBindingVerificationFailure(
			ctx, task, err, "bound execution verification failed after binding",
		)
		return result, handleErr, true
	}
	if result, err, handled := r.requireBoundIdentityClaim(ctx, task, binding); handled {
		return result, err, true
	}
	return r.requireBoundAgentCeiling(ctx, task, reader, binding)
}

func (r *TaskReconciler) requireBoundAgentCeiling(
	ctx context.Context,
	task *corev1alpha1.Task,
	reader client.Reader,
	binding *corev1alpha1.AgentExecutionBinding,
) (ctrl.Result, error, bool) {
	if task.Status.Execution != nil || binding == nil || binding.Agent == nil {
		return ctrl.Result{}, nil, false
	}
	live := &corev1alpha1.Agent{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: binding.Agent.Namespace, Name: binding.Agent.Name}, live)
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, nil, false
	case err != nil:
		logf.FromContext(ctx).Error(err, "uncached Agent read after execution binding")
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil, true
	case live.UID != binding.Agent.UID || live.Generation == binding.Agent.Generation:
		return ctrl.Result{}, nil, false
	case live.Spec.Runtime != nil && live.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(live.Spec.Runtime.RuntimeRef.Name) != "":
		return ctrl.Result{}, nil, false
	}
	if err := validateAgentRuntimeCeiling(task, live); err != nil {
		result, failErr := r.failTask(ctx, task, fmt.Sprintf("the Agent's ceiling changed while the Task was bound: %v", err))
		return result, failErr, true
	}
	return ctrl.Result{}, nil, false
}

func checkExternalLinkedBuiltins(
	ctx context.Context,
	reader client.Reader,
	registry *tools.Registry,
	task *corev1alpha1.Task,
	runtime *corev1alpha1.AgentRuntime,
	candidates []string,
) error {
	visible, connectorWrite, err := FilterBrokeredConnectorToolsForRequester(ctx, reader, registry, task, candidates)
	if err != nil {
		if permanent := permanentLinkedBuiltinError(err); permanent != err {
			return permanent
		}
		return fmt.Errorf("apply connector tool visibility: %w", err)
	}
	if hidden := withoutTools(candidates, visible); len(hidden) > 0 {
		return permanentACPAgentConfiguration(fmt.Errorf(
			"built-in tools %s run only under the requester's linked account, and the registered external AgentRuntime policy cannot be narrowed per person; link the account (readWrite for write tools) before creating the task",
			strings.Join(hidden, ", "),
		))
	}
	var registeredApprovals []string
	if runtime != nil && runtime.Spec.Capabilities != nil && runtime.Spec.Capabilities.MCPPolicy != nil {
		registeredApprovals = runtime.Spec.Capabilities.MCPPolicy.ApprovalRequiredTools
	}
	for _, name := range connectorWrite {
		if !slices.Contains(registeredApprovals, name) {
			return permanentACPAgentConfiguration(fmt.Errorf(
				"write tool %q runs under the requester's linked account and must be in the external AgentRuntime's registered approvalRequiredTools", name,
			))
		}
	}
	return nil
}

func (r *TaskReconciler) checkExternalConnectorTools(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	runtime *corev1alpha1.AgentRuntime,
	providerKind string,
	registry *tools.Registry,
) (linkedBuiltins []string, err error) {
	var runtimeAllowed, runtimeDisallowed []string
	if runtime.Spec.Capabilities.MCPPolicy != nil {
		runtimeAllowed = runtime.Spec.Capabilities.MCPPolicy.AllowedTools
		runtimeDisallowed = runtime.Spec.Capabilities.MCPPolicy.DisallowedTools
	}
	if task.Spec.AgentRuntime != nil {
		for _, denied := range brokeredLinkedBuiltins(r.MCPRegistry, task.Spec.AgentRuntime.DisallowedTools) {
			if slices.Contains(runtimeAllowed, denied) && !slices.Contains(runtimeDisallowed, denied) {
				return nil, permanentACPAgentConfiguration(fmt.Errorf(
					"task disallowedTools names %q, which the registered external AgentRuntime MCP policy exposes; a linked built-in cannot be narrowed per task", denied))
			}
		}
	}
	candidates := connectorCandidateTools(task, agent, runtimeDisallowed)
	custom := brokeredCustomCandidates(candidates, providerKind, registry)
	if connectorTools, err := classifyConnectorTools(ctx, reader, r.MCPRegistry, task.Namespace, custom, connectorScope{strictPolicies: true}); err != nil {
		return nil, err
	} else if len(connectorTools) > 0 {
		return nil, permanentACPAgentConfiguration(errors.New("connector-backed tools are not supported on external v2 AgentRuntimes"))
	}
	linkedBuiltins = brokeredLinkedBuiltins(r.MCPRegistry, candidates)
	if len(linkedBuiltins) > 0 {
		if err := checkExternalLinkedBuiltins(ctx, reader, r.MCPRegistry, task, runtime, candidates); err != nil {
			return nil, err
		}
	}
	return linkedBuiltins, nil
}

func brokeredCustomCandidates(names []string, providerKind string, registry *tools.Registry) []string {
	native := providerNativeTools[strings.ToLower(providerKind)]
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if registry != nil {
			if _, builtin := registry.Get(name); builtin {
				continue
			}
		}
		if _, isNative := native[strings.ToLower(name)]; isNative {
			continue
		}
		kept = append(kept, name)
	}
	return kept
}

func (r *TaskReconciler) recordAgentExecutionSettings(task *corev1alpha1.Task, candidate *agentExecutionCandidate) {
	if r.Recorder == nil || candidate == nil || candidate.binding.RuntimeType == "" {
		return
	}
	effort := candidate.reasoningEffort
	if effort == "" {
		effort = "runtime default"
	}
	r.Recorder.Eventf(task, corev1.EventTypeNormal, agentExecutionSettingsReason,
		"Runtime %s, model %s, reasoning effort %s", candidate.binding.RuntimeType, candidate.model, effort)
}

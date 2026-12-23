/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TaskType defines the type of task
// +kubebuilder:validation:Enum=container;ai;agent
type TaskType string

const (
	TaskTypeContainer TaskType = "container"
	TaskTypeAI        TaskType = "ai"
	TaskTypeAgent     TaskType = "agent"
)

// TaskPhase defines the phase of task execution
// +kubebuilder:validation:Enum=Pending;Running;Finalizing;Succeeded;Failed;Scheduled;Cancelled
type TaskPhase string

const (
	TaskPhasePending    TaskPhase = "Pending"
	TaskPhaseRunning    TaskPhase = "Running"
	TaskPhaseFinalizing TaskPhase = "Finalizing"
	TaskPhaseSucceeded  TaskPhase = "Succeeded"
	TaskPhaseFailed     TaskPhase = "Failed"
	TaskPhaseScheduled  TaskPhase = "Scheduled"
	TaskPhaseCancelled  TaskPhase = "Cancelled"
)

func (p TaskPhase) IsActiveOrUnset() bool {
	switch p {
	case "", TaskPhasePending, TaskPhaseRunning, TaskPhaseFinalizing:
		return true
	case TaskPhaseScheduled, TaskPhaseSucceeded, TaskPhaseFailed, TaskPhaseCancelled:
	}
	return false
}

func (p TaskPhase) IsTerminal() bool {
	switch p {
	case TaskPhaseSucceeded, TaskPhaseFailed, TaskPhaseCancelled:
		return true
	case TaskPhasePending, TaskPhaseRunning, TaskPhaseFinalizing, TaskPhaseScheduled:
	}
	return false
}

// ConcurrencyPolicy describes how the controller will handle concurrent scheduled runs.
// +kubebuilder:validation:Enum=Allow;Forbid
type ConcurrencyPolicy string

const (
	AllowConcurrent  ConcurrencyPolicy = "Allow"
	ForbidConcurrent ConcurrencyPolicy = "Forbid"
)

// RequestedBy records the verified identity that requested a task.
type RequestedBy struct {
	// Subject is the verified subject claim.
	// +optional
	Subject string `json:"subject,omitempty"`

	// Issuer is the token issuer that authenticated the requester.
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// Username is the verified username, if present.
	// +optional
	Username string `json:"username,omitempty"`

	// Email is the email claim, if present.
	// +optional
	Email string `json:"email,omitempty"`

	// Groups are verified group values, if present.
	// +optional
	Groups []string `json:"groups,omitempty"`

	// Roles are verified role or scope values, if present.
	// +optional
	Roles []string `json:"roles,omitempty"`
}

// TaskTransaction records safe, verified transaction-token metadata for audit correlation.
type TaskTransaction struct {
	// Profile is the context-token profile that authenticated the request.
	// +optional
	Profile string `json:"profile,omitempty"`

	// ID is the verified transaction identifier claim.
	// +optional
	ID string `json:"id,omitempty"`

	// Issuer is the token issuer that authenticated the transaction.
	// +optional
	Issuer string `json:"issuer,omitempty"`

	// Audience lists the verified token audience values.
	// +optional
	Audience []string `json:"audience,omitempty"`

	// Subject is the verified subject claim.
	// +optional
	Subject string `json:"subject,omitempty"`

	// RequestingWorkload is the verified workload that requested the transaction.
	// +optional
	RequestingWorkload string `json:"requestingWorkload,omitempty"`

	// Scope is the original verified scope string.
	// +optional
	Scope string `json:"scope,omitempty"`

	// Scopes lists parsed scope values from the verified scope string.
	// +optional
	Scopes []string `json:"scopes,omitempty"`

	// ContextDigest is a SHA256 digest of the full transaction context.
	// +optional
	ContextDigest string `json:"contextDigest,omitempty"`

	// RequesterContextDigest is a SHA256 digest of the full requester context.
	// +optional
	RequesterContextDigest string `json:"requesterContextDigest,omitempty"`

	// Context contains allowlisted, non-sensitive transaction context fields for audit.
	// +optional
	Context map[string]string `json:"context,omitempty"`
}

// TaskWebhookEvent is an opt-in, non-terminal webhook event (ADR 0053).
// +kubebuilder:validation:Enum=task.approval_requested;task.approval_resolved
type TaskWebhookEvent string

const (
	TaskWebhookEventApprovalRequested TaskWebhookEvent = "task.approval_requested"
	TaskWebhookEventApprovalResolved  TaskWebhookEvent = "task.approval_resolved"
)

// TaskSpec defines the desired state of Task
// +kubebuilder:validation:XValidation:rule="has(self.requestedBy) == has(oldSelf.requestedBy) && (!has(self.requestedBy) || self.requestedBy == oldSelf.requestedBy)",message="requestedBy is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.transaction) == has(oldSelf.transaction) && (!has(self.transaction) || self.transaction == oldSelf.transaction)",message="transaction is immutable"
// +kubebuilder:validation:XValidation:rule="self.type == oldSelf.type",message="type is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.workspace) && has(self.workspace.intent) ? self.workspace.intent : (self.type == 'agent' ? 'read' : self.type)) == (has(oldSelf.workspace) && has(oldSelf.workspace.intent) ? oldSelf.workspace.intent : (oldSelf.type == 'agent' ? 'read' : oldSelf.type))",message="effective workspace intent is immutable"
// +kubebuilder:validation:XValidation:rule="self.type != 'agent' || (has(self.prompt) == has(oldSelf.prompt) && (!has(self.prompt) || self.prompt == oldSelf.prompt))",message="agent prompt is immutable"
// +kubebuilder:validation:XValidation:rule="self.type != 'agent' || (has(self.agentRef) == has(oldSelf.agentRef) && (!has(self.agentRef) || self.agentRef == oldSelf.agentRef))",message="agentRef is immutable for agent Tasks"
// +kubebuilder:validation:XValidation:rule="self.type != 'agent' || (has(self.agentRuntime) == has(oldSelf.agentRuntime) && (!has(self.agentRuntime) || self.agentRuntime == oldSelf.agentRuntime))",message="agentRuntime is immutable for agent Tasks"
// +kubebuilder:validation:XValidation:rule="has(self.sessionRef) == has(oldSelf.sessionRef) && (!has(self.sessionRef) || self.sessionRef == oldSelf.sessionRef)",message="sessionRef is immutable"
// +kubebuilder:validation:XValidation:rule="self.type != 'agent' || (has(self.workspace) == has(oldSelf.workspace) && (!has(self.workspace) || self.workspace == oldSelf.workspace))",message="workspace is immutable for agent Tasks"
// +kubebuilder:validation:XValidation:rule="self.type != 'agent' || (has(self.timeout) == has(oldSelf.timeout) && (!has(self.timeout) || self.timeout == oldSelf.timeout))",message="timeout is immutable for agent Tasks"
// +kubebuilder:validation:XValidation:rule="!has(self.execution) || !has(self.execution.workspace) || self.execution.workspace.reusePolicy != 'session' || has(self.sessionRef)",message="session workspace reuse requires spec.sessionRef"
// +kubebuilder:validation:XValidation:rule="self.type != 'container' || !has(self.workspace) || !has(self.workspace.expectedRemoteSHA)",message="container Tasks do not support workspace.expectedRemoteSHA"
// +kubebuilder:validation:XValidation:rule="self.type != 'container' || !has(self.workspace) || (!has(self.workspace.createPR) || !self.workspace.createPR)",message="container Tasks do not support workspace.createPR"
// +kubebuilder:validation:XValidation:rule="self.type != 'container' || !has(self.workspace) || (!has(self.workspace.maxChangedFiles) && (!has(self.workspace.allowedPaths) || self.workspace.allowedPaths.size() == 0) && (!has(self.workspace.denyRepositoryControlPaths) || !self.workspace.denyRepositoryControlPaths) && (!has(self.workspace.rejectBinaryFiles) || !self.workspace.rejectBinaryFiles) && (!has(self.workspace.rejectSecretLikeContent) || !self.workspace.rejectSecretLikeContent))",message="container Tasks do not support clean-room workspace publication policies"
// +kubebuilder:validation:XValidation:rule="self.type != 'container' || !has(self.workspace) || !has(self.workspace.pushBranch) || self.workspace.pushBranch.size() == 0 || !has(self.image) || self.image.size() == 0",message="custom-image container Tasks do not support workspace.pushBranch publication"
// +kubebuilder:validation:XValidation:rule="!has(self.execution) || !has(self.execution.workspace) || self.type == 'agent'",message="execution.workspace is only supported for agent Tasks"
// +kubebuilder:validation:XValidation:rule="self.type == 'agent' || !has(self.workspace) || (!has(self.workspace.mergeSHA) && !has(self.workspace.publication))",message="workspace.mergeSHA and workspace.publication are only supported for agent Tasks"
// +kubebuilder:validation:XValidation:rule="self.type == 'agent' || !has(self.agentRuntime) || !has(self.agentRuntime.permissionDecisions) || self.agentRuntime.permissionDecisions != 'Requester'",message="agentRuntime.permissionDecisions Requester is only supported for agent Tasks"
// +kubebuilder:validation:XValidation:rule="!has(self.webhookEvents) || size(self.webhookEvents) == 0 || (has(self.webhookURL) && size(self.webhookURL) > 0)",message="webhookEvents requires webhookURL"
// +kubebuilder:validation:XValidation:rule="!has(self.ai) || !has(self.ai.memoryConsolidation) || (self.type == 'ai' && !has(self.sessionRef))",message="ai.memoryConsolidation requires an ai Task without sessionRef"
// +kubebuilder:validation:XValidation:rule="(has(self.ai) && has(self.ai.memoryConsolidation)) == (has(oldSelf.ai) && has(oldSelf.ai.memoryConsolidation)) && (!has(self.ai) || !has(self.ai.memoryConsolidation) || self.ai.memoryConsolidation == oldSelf.ai.memoryConsolidation)",message="ai.memoryConsolidation is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.delegationBudget) || (self.type == 'agent' && (!has(self.schedule) || size(self.schedule) == 0))",message="delegationBudget requires an unscheduled agent Task"
type TaskSpec struct {
	// Type specifies the task type: "container" or "ai"
	// +kubebuilder:validation:Required
	Type TaskType `json:"type"`

	// Image is the container image to run for the task
	// +optional
	Image string `json:"image,omitempty"`

	// Command is the command to run in the container
	// +optional
	Command []string `json:"command,omitempty"`

	// Args are the arguments to pass to the command
	// +optional
	Args []string `json:"args,omitempty"`

	// Env is a list of environment variables to set in the container
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// Timeout is the maximum duration for the task
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Priority is the queue priority (0-1000, higher = more urgent)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=500
	// +optional
	Priority *int32 `json:"priority,omitempty"`

	// RetryPolicy defines the retry behavior for failed tasks
	// +optional
	RetryPolicy *RetryPolicy `json:"retryPolicy,omitempty"`

	// WebhookURL is the URL to call when the task completes
	// +optional
	WebhookURL string `json:"webhookURL,omitempty"`

	// WebhookEvents opts spec.webhookURL into non-terminal notices (ADR 0053).
	// Terminal notices (task.succeeded, task.failed, task.cancelled) are always
	// sent and cannot be listed here; empty or absent keeps terminal notices
	// only. Selecting any approval event also enables the task.approval_overflow
	// notice. Requires webhookURL.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=2
	WebhookEvents []TaskWebhookEvent `json:"webhookEvents,omitempty"`

	// SecretRef references a Kubernetes Secret containing credentials
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`

	// SessionRef references a session for conversation continuity.
	// It is immutable after Task creation because it bounds transcript access.
	// +optional
	SessionRef *SessionReference `json:"sessionRef,omitempty"`

	// Resources defines the compute resources for the task
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Execution defines worker pod runtime and placement settings.
	// +optional
	Execution *ExecutionSpec `json:"execution,omitempty"`

	// Schedule is a cron expression for recurring tasks (e.g., "0 */6 * * *").
	// When set, the controller creates child Task CRs on each cron tick.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// TimeZone is the IANA time zone for the schedule (e.g., "America/New_York").
	// Defaults to UTC if not set.
	// +optional
	TimeZone *string `json:"timeZone,omitempty"`

	// ConcurrencyPolicy specifies how to treat concurrent runs (Allow or Forbid).
	// +kubebuilder:default="Forbid"
	// +optional
	ConcurrencyPolicy ConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`

	// StartingDeadlineSeconds is the deadline in seconds for starting a missed scheduled run.
	// If the schedule is missed by more than this many seconds, the run is skipped.
	// +kubebuilder:default=100
	// +optional
	StartingDeadlineSeconds *int64 `json:"startingDeadlineSeconds,omitempty"`

	// SuccessfulRunsHistoryLimit is the number of successful child tasks to retain.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=3
	// +optional
	SuccessfulRunsHistoryLimit *int32 `json:"successfulRunsHistoryLimit,omitempty"`

	// FailedRunsHistoryLimit is the number of failed child tasks to retain.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	FailedRunsHistoryLimit *int32 `json:"failedRunsHistoryLimit,omitempty"`

	// Suspend tells the controller to suspend subsequent scheduled runs.
	// It does not apply to already started child tasks. Defaults to false.
	// +optional
	Suspend *bool `json:"suspend,omitempty"`

	// AI contains AI-specific configuration (when type is "ai")
	// +optional
	AI *AISpec `json:"ai,omitempty"`

	// AgentRef references an Agent CRD for configuration
	// +optional
	AgentRef *AgentReference `json:"agentRef,omitempty"`

	// Prompt is the task-specific prompt (used with agentRef)
	// +optional
	Prompt string `json:"prompt,omitempty"`

	// AgentRuntime contains task-level overrides for agent runtime configuration (when type is "agent")
	// +optional
	AgentRuntime *AgentRuntimeSpec `json:"agentRuntime,omitempty"`

	// Workspace defines the canonical repository workspace, intent, credentials,
	// and publication request. Agent Tasks that omit intent are interpreted as
	// read by controller logic; an omitted intent preserves existing container behavior.
	// +optional
	Workspace *WorkspaceConfig `json:"workspace,omitempty"`

	// PriorTaskRef references a previously completed task whose diff should be
	// applied to the workspace before this task begins execution.
	// +optional
	PriorTaskRef *PriorTaskReference `json:"priorTaskRef,omitempty"`

	// +optional
	DelegationBudget *DelegationBudget `json:"delegationBudget,omitempty"`

	// RequestedBy records the verified identity that created the task.
	// This field is populated by the API server and is immutable.
	// +optional
	RequestedBy *RequestedBy `json:"requestedBy,omitempty"`

	// Transaction records verified transaction-token metadata for audit correlation.
	// This field is populated by the API server and is immutable.
	// +optional
	Transaction *TaskTransaction `json:"transaction,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(self.maxChildTasks == 0 && self.maxChildTurns == 0) || (self.maxChildTasks > 0 && self.maxChildTurns >= self.maxChildTasks)",message="delegationBudget must set both limits to zero, or both positive with maxChildTurns at least maxChildTasks"
type DelegationBudget struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	MaxChildTasks int32 `json:"maxChildTasks"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128000
	MaxChildTurns int32 `json:"maxChildTurns"`
}

// RetryPolicy defines retry behavior for failed tasks
type RetryPolicy struct {
	// MaxRetries is the maximum number of retry attempts
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	MaxRetries int32 `json:"maxRetries,omitempty"`

	// BackoffMultiplier is the exponential backoff multiplier
	// +kubebuilder:default=2
	// +optional
	BackoffMultiplier float64 `json:"backoffMultiplier,omitempty"`

	// InitialDelay is the initial delay before the first retry
	// +optional
	InitialDelay *metav1.Duration `json:"initialDelay,omitempty"`
}

// SecretReference references a Kubernetes Secret
type SecretReference struct {
	// Name is the name of the Secret
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the Secret (defaults to Task namespace)
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// SessionReference references a session for conversation continuity
type SessionReference struct {
	// Name is the session identifier (ConfigMap: session-<name>)
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Create indicates whether to create the session if it doesn't exist
	// +kubebuilder:default=false
	// +optional
	Create bool `json:"create,omitempty"`

	// Append indicates whether to append task messages to the session transcript
	// +kubebuilder:default=true
	// +optional
	Append bool `json:"append"`

	// MaxMessages is the maximum number of messages to load from session
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=50
	// +optional
	MaxMessages int32 `json:"maxMessages,omitempty"`

	// ThroughMessageID limits transcript loading to the logical history at and before this stable message ID.
	// Gateway-created Tasks use it so later queued user messages cannot enter an earlier turn.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	ThroughMessageID string `json:"throughMessageId,omitempty"`

	// PromptIncluded reports that the current Task prompt is already the final user message in the bounded transcript.
	// Workers must not append prompt a second time when this is true.
	// +optional
	PromptIncluded bool `json:"promptIncluded,omitempty"`
}

// AgentReference references an Agent CRD
type AgentReference struct {
	// Name is the name of the Agent
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the Agent (defaults to Task namespace)
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// PriorTaskReference references a previously completed task whose diff should be
// applied to the workspace before this task begins execution.
type PriorTaskReference struct {
	// Name is the name of the prior task
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the prior task (defaults to Task namespace)
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ProviderReference references a Provider CRD
type ProviderReference struct {
	// Name is the name of the Provider
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the Provider (defaults to Task namespace)
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AISpec defines AI-specific configuration
type AISpec struct {
	// ProviderRef references a Provider CRD for LLM configuration
	// If set, provider and model fields are optional (defaults from Provider)
	// +optional
	ProviderRef *ProviderReference `json:"providerRef,omitempty"`

	// Provider is the LLM provider (anthropic, openai) - required if providerRef not set
	// +kubebuilder:validation:Enum=anthropic;openai
	// +optional
	Provider string `json:"provider,omitempty"`

	// Model is the model identifier - required if providerRef not set
	// +optional
	Model string `json:"model,omitempty"`

	// Prompt is the user prompt for the AI task
	// +optional
	Prompt string `json:"prompt,omitempty"`

	// SystemPrompt is an optional system prompt
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`

	// Temperature controls randomness in generation
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2
	// +optional
	Temperature *float64 `json:"temperature,omitempty"`

	// MaxTokens limits the response length
	// +optional
	MaxTokens *int32 `json:"maxTokens,omitempty"`

	// Skills references Skill CRDs to inject into the agent's system prompt
	// +optional
	Skills []SkillReference `json:"skills,omitempty"`

	// Tools lists the tools available for this task
	// +optional
	Tools []string `json:"tools,omitempty"`

	// MemoryConsolidation makes this Task a memory consolidation run: it reads
	// the namespace's current memories and recently changed Sessions and
	// reports, or proposes, merges, supersessions and retirements for review
	// (ADR 0051). The run uses a fixed Orka system prompt and no other tools;
	// Prompt, when set, steers what it focuses on. Creating such a Task, or
	// changing its spec, requires list and get on sessions and list on
	// memories in the namespace, and in Propose mode create on
	// memoryproposals.
	// +optional
	MemoryConsolidation *MemoryConsolidationSpec `json:"memoryConsolidation,omitempty"`
}

// MemoryConsolidationMode selects what a memory consolidation run does with
// the operations it finds.
// +kubebuilder:validation:Enum=DryRun;Propose
type MemoryConsolidationMode string

const (
	MemoryConsolidationDryRun  MemoryConsolidationMode = "DryRun"
	MemoryConsolidationPropose MemoryConsolidationMode = "Propose"
)

// MemoryConsolidationSpec configures a memory consolidation run.
type MemoryConsolidationSpec struct {
	// Mode is DryRun, the default, or Propose.
	// +kubebuilder:default=DryRun
	// +optional
	Mode MemoryConsolidationMode `json:"mode,omitempty"`

	// MinNewSessions is the fewest Sessions that must have changed since the
	// last completed run for this run to call the model. Fewer skips the run.
	// Defaults to 5.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +optional
	MinNewSessions *int32 `json:"minNewSessions,omitempty"`

	// MaxOperations is the most operations one run reports or proposes.
	// Defaults to 10.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	MaxOperations *int32 `json:"maxOperations,omitempty"`

	// Lookback is how far back the first run of its mode in a namespace
	// reads. Later runs start where the latest completed run ended. Defaults
	// to 168h; at most 720h.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h') && duration(self) <= duration('720h')",message="lookback must be between 1h and 720h"
	// +optional
	Lookback *metav1.Duration `json:"lookback,omitempty"`
}

func (in AISpec) MarshalJSON() ([]byte, error) {
	type aiSpecJSON AISpec
	if in.Tools == nil || len(in.Tools) > 0 {
		return json.Marshal(aiSpecJSON(in))
	}
	return json.Marshal(struct {
		aiSpecJSON
		Tools []string `json:"tools"`
	}{aiSpecJSON: aiSpecJSON(in), Tools: in.Tools})
}

// SkillReference references a Skill CRD by name or inline skill content from a ConfigMap key.
type SkillReference struct {
	// Name references a Skill CR by name
	// +optional
	Name string `json:"name,omitempty"`

	// ConfigMapRef references a ConfigMap key containing skill text
	// +optional
	ConfigMapRef *ConfigMapKeySelector `json:"configMapRef,omitempty"`
}

// TaskStatus defines the observed state of Task
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.executionOutcome) || self.executionOutcome == oldSelf.executionOutcome",message="executionOutcome is immutable once recorded"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.agentExecutionBinding) || (has(self.agentExecutionBinding) && self.agentExecutionBinding == oldSelf.agentExecutionBinding)",message="agentExecutionBinding is write-once and immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.soulBinding) || (has(self.soulBinding) && self.soulBinding == oldSelf.soulBinding)",message="soulBinding is write-once and immutable"
// Unknown fields reach admission so removed fields are rejected.
// +kubebuilder:pruning:PreserveUnknownFields
type TaskStatus struct {
	// Phase is the current phase of the task
	// +optional
	Phase TaskPhase `json:"phase,omitempty"`

	// StartTime is when the task started running
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is when the task completed
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// Attempts is the number of attempts made
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// Iteration is the current autonomous loop iteration (0-based).
	// Only used when the task's coordination config has autonomous mode enabled.
	// +optional
	Iteration int32 `json:"iteration,omitempty"`

	// JobName is the name of the Kubernetes Job running the task
	// +optional
	JobName string `json:"jobName,omitempty"`

	// JobUID is the immutable identity returned when the controller creates the
	// current Job. A Job with the same name and a different UID has no worker authority.
	// +optional
	JobUID string `json:"jobUID,omitempty"`

	// ResultRef indicates whether a result is available
	// +optional
	ResultRef *ResultReference `json:"resultRef,omitempty"`

	// Execution reports the durable execution state and terminal outcome for the
	// current attempt. Phase remains the compatibility projection.
	// +optional
	Execution *TaskExecutionStatus `json:"execution,omitempty"`

	// Delivery reports trusted workspace validation and publication reconciliation.
	// +optional
	Delivery *TaskDeliveryStatus `json:"delivery,omitempty"`

	// AgentExecutionBinding is the authoritative, write-once, immutable
	// execution route for this agent Task.
	// +optional
	AgentExecutionBinding *AgentExecutionBinding `json:"agentExecutionBinding,omitempty"`

	// SoulBinding pins an AI Task's resolved persona and role prompt. It contains
	// digests only, never prompt text. Retries reject configuration drift.
	// +optional
	SoulBinding *TaskSoulBinding `json:"soulBinding,omitempty"`

	// ConnectionBindings freezes, for native type: ai Tasks, the identity of
	// the requester's Connection behind each connection-mode
	// OutboundAccessPolicy at Job creation. Connector-backed tool calls from
	// the worker are honored only while the live Connection still matches.
	// No token material is ever recorded.
	// +optional
	ConnectionBindings []ConnectionBinding `json:"connectionBindings,omitempty"`

	// ExecutionOutcome records the immutable outcome of a non-ACP workload before
	// provider-neutral execution-workspace finalization completes.
	// +optional
	ExecutionOutcome *TaskWorkloadExecutionOutcome `json:"executionOutcome,omitempty"`

	// ExecutionWorkspace reports the provider-neutral lifecycle state for a
	// requested execution workspace. Provider-native identifiers and credentials
	// are intentionally omitted.
	// +optional
	ExecutionWorkspace *ExecutionWorkspaceStatus `json:"executionWorkspace,omitempty"`

	// WebhookDelivered indicates whether the webhook was successfully called
	// +optional
	WebhookDelivered bool `json:"webhookDelivered,omitempty"`

	// WebhookDelivery records the durable state of the signed terminal webhook
	// notice for spec.webhookURL. Only one notice is pending per Task; a newer
	// terminal state supersedes it before delivery. No URL, token, or signature
	// material is recorded.
	// +optional
	WebhookDelivery *TaskWebhookDelivery `json:"webhookDelivery,omitempty"`

	// ApprovalWebhooks records the opt-in approval notices selected by
	// spec.webhookEvents (ADR 0053): a bounded queue projected from the Task's
	// durable approval events, and the projection cursor that keeps a
	// transition from ever being notified twice. It is independent of the
	// terminal notice in webhookDelivery.
	// +optional
	ApprovalWebhooks *TaskApprovalWebhooks `json:"approvalWebhooks,omitempty"`

	// Message provides additional status information
	// +optional
	Message string `json:"message,omitempty"`

	// ChildTasks tracks delegated child tasks (for coordinator agents)
	// +optional
	ChildTasks []ChildTaskStatus `json:"childTasks,omitempty"`

	// +optional
	DelegationUsage *DelegationUsage `json:"delegationUsage,omitempty"`

	// Wait records a data-only park requested by this Task's agent turn: the
	// awaited event, its deadline, and the continuation Task that resumes the
	// Session once the event arrives. Process memory is never preserved.
	// +optional
	Wait *TaskWaitStatus `json:"wait,omitempty"`

	// Conditions represent the current state of the Task
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastScheduleTime is the schedule's progress cursor: the last time a
	// child task was created, or — when a run was missed past
	// startingDeadlineSeconds (for example while suspended) — the time the
	// skipped window was re-anchored so the schedule resumes from the
	// present instead of replaying missed runs.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// NextScheduleTime is the next time a child task will be created.
	// +optional
	NextScheduleTime *metav1.Time `json:"nextScheduleTime,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.childTurns >= self.childTasks",message="delegationUsage.childTurns must be at least childTasks"
type DelegationUsage struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=128
	ChildTasks int32 `json:"childTasks"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=128000
	ChildTurns int32 `json:"childTurns"`
}

// TaskSoulBinding is the non-secret, write-once identity of AI prompt configuration.
type TaskSoulBinding struct {
	// TaskGeneration is the Task spec generation whose prompt was resolved.
	// +kubebuilder:validation:Minimum=1
	TaskGeneration int64 `json:"taskGeneration"`
	// AgentUID and AgentGeneration identify the exact Agent revision.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	AgentUID string `json:"agentUID"`
	// +kubebuilder:validation:Minimum=1
	AgentGeneration int64 `json:"agentGeneration"`
	// SoulDigest identifies the exact persona source bytes.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	SoulDigest string `json:"soulDigest"`
	// PromptDigest identifies the composed role and persona prompt.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	PromptDigest string `json:"promptDigest"`
	// InputsDigest identifies the Task execution inputs, the spec without its
	// control fields, that the binding froze. After the first binding it,
	// rather than TaskGeneration, proves the inputs are unchanged, so a
	// control-field edit such as spec.suspend keeps the binding valid.
	// Bindings recorded before this field existed keep the generation check.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +optional
	InputsDigest string `json:"inputsDigest,omitempty"`
}

// TaskWebhookDeliveryState is the lifecycle state of a Task webhook notice.
// +kubebuilder:validation:Enum=Pending;Delivered;Failed
type TaskWebhookDeliveryState string

const (
	TaskWebhookDeliveryPending   TaskWebhookDeliveryState = "Pending"
	TaskWebhookDeliveryDelivered TaskWebhookDeliveryState = "Delivered"
	TaskWebhookDeliveryFailed    TaskWebhookDeliveryState = "Failed"
)

// TaskWebhookDelivery is the durable, provider-neutral record of one signed
// webhook notice. The record doubles as the delivery lease: an attempt is
// claimed by persisting it with optimistic concurrency before any request is
// sent, so a restarted or replacement controller never sends concurrently and
// never exceeds the attempt bound.
type TaskWebhookDelivery struct {
	// DeliveryID is the stable idempotency key sent with every attempt of this
	// notice. Receivers should deduplicate on it.
	// +kubebuilder:validation:MaxLength=64
	DeliveryID string `json:"deliveryID"`

	// EventType is the notice event, such as task.succeeded.
	// +kubebuilder:validation:MaxLength=64
	EventType string `json:"eventType"`

	// OccurredAt is the notice creation time carried in the payload.
	OccurredAt metav1.Time `json:"occurredAt"`

	// PayloadSHA256 is the lowercase hex SHA-256 digest of the exact request
	// body. A different digest for the same Task means newer state superseded
	// the pending notice.
	// +kubebuilder:validation:MaxLength=64
	PayloadSHA256 string `json:"payloadSHA256"`

	// State is the notice lifecycle state.
	State TaskWebhookDeliveryState `json:"state"`

	// Attempts counts claimed delivery attempts, including any attempt
	// interrupted by a controller restart.
	// +kubebuilder:validation:Minimum=0
	Attempts int32 `json:"attempts"`

	// Superseded counts earlier pending notices for this Task that newer state
	// replaced before they were delivered.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Superseded int32 `json:"superseded,omitempty"`

	// LastAttemptTime is when the latest attempt was claimed.
	// +optional
	LastAttemptTime *metav1.Time `json:"lastAttemptTime,omitempty"`

	// NextAttemptTime is the earliest time another attempt may be claimed.
	// While an attempt is in flight it is the lease expiry.
	// +optional
	NextAttemptTime *metav1.Time `json:"nextAttemptTime,omitempty"`

	// LastStatusCode is the HTTP status of the latest completed attempt.
	// +optional
	LastStatusCode int32 `json:"lastStatusCode,omitempty"`

	// LastError is a bounded, credential-free description of the latest failure.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	LastError string `json:"lastError,omitempty"`
}

// TaskApprovalWebhookTransition is the approval change an approval notice
// reports.
// +kubebuilder:validation:Enum=Requested;Resolved;Overflow
type TaskApprovalWebhookTransition string

const (
	TaskApprovalWebhookRequested TaskApprovalWebhookTransition = "Requested"
	TaskApprovalWebhookResolved  TaskApprovalWebhookTransition = "Resolved"
	TaskApprovalWebhookOverflow  TaskApprovalWebhookTransition = "Overflow"
)

const MaxTaskApprovalWebhookNotices = 16

// TaskApprovalWebhooks is the durable projection of a Task's approval events
// into signed webhook notices.
type TaskApprovalWebhooks struct {
	// ProjectedSeq is the projection cursor: the highest approval event stream
	// sequence already projected. A transition at or below it is never
	// projected again, so a delivered or pruned notice is never regenerated.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ProjectedSeq int64 `json:"projectedSeq,omitempty"`

	// Tracking records that projectedSeq has followed the approval events
	// since the Task selected an approval event. The controller sets it when
	// it initializes the status of a Task that selects one. Otherwise, the
	// first projection raises projectedSeq to the stream's high-water mark
	// before setting it, so history from before the selection, or from while
	// the Task selected no approval event, is never notified. It is cleared
	// when the Task selects no approval event.
	// +optional
	Tracking bool `json:"tracking,omitempty"`

	// Notices are the retained notices in stream order. Pending notices are
	// never removed; settled ones are pruned, oldest first, to make room.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Notices []TaskApprovalWebhookNotice `json:"notices,omitempty"`

	// Pruned counts settled notices removed to make room.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Pruned int32 `json:"pruned,omitempty"`

	// Overflowed is set once the queue was full of pending notices. A single
	// overflow notice is then recorded and no later transition is notified.
	// +optional
	Overflowed bool `json:"overflowed,omitempty"`

	// Omitted counts approval transitions not notified because of overflow.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Omitted int32 `json:"omitted,omitempty"`
}

// TaskApprovalWebhookNotice is one approval notice and its delivery record.
// It holds only the safe identifiers the payload carries; the payload is
// rendered from this record alone, so every attempt sends identical bytes.
type TaskApprovalWebhookNotice struct {
	TaskWebhookDelivery `json:",inline"`

	// Transition is the approval change this notice reports.
	Transition TaskApprovalWebhookTransition `json:"transition"`

	// StreamSeq is the approval event stream sequence of the transition. For
	// the overflow notice it is the first transition that was not notified.
	// +kubebuilder:validation:Minimum=0
	StreamSeq int64 `json:"streamSeq"`

	// ApprovalID identifies the approval. Empty for the overflow notice.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	ApprovalID string `json:"approvalID,omitempty"`

	// Resolution is how a resolved approval ended.
	// +optional
	// +kubebuilder:validation:Enum=approved;declined;expired;cancelled
	Resolution string `json:"resolution,omitempty"`

	// TargetTool is the tool name the approval gates, when it has one.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	TargetTool string `json:"targetTool,omitempty"`

	// Severity is the approval's severity label.
	// +optional
	// +kubebuilder:validation:MaxLength=16
	Severity string `json:"severity,omitempty"`

	// ExpiresAt is the enforced approval deadline, when the approval has one.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// SigningDeadline is the latest time the notice may wait for webhook signing
	// keys. It is set when the notice is queued. While the keys are
	// unavailable at or after it, the notice is retired unsent so later
	// notices can proceed. It is not part of the payload.
	// +optional
	SigningDeadline *metav1.Time `json:"signingDeadline,omitempty"`

	// Parked reports a parked-turn sign-off approval (ADR 0041).
	// +optional
	Parked bool `json:"parked,omitempty"`
}

// TaskWorkloadExecutionOutcome records the immutable result of non-ACP workload
// execution before provider-neutral workspace finalization. ACP agent attempts use
// TaskStatus.Execution, whose stronger fencing and OutcomeUnknown semantics are
// defined in task_runtime_types.go.
type TaskWorkloadExecutionOutcome struct {
	// Phase is the terminal workload execution phase.
	// +kubebuilder:validation:Enum=Succeeded;Failed;Cancelled
	Phase TaskPhase `json:"phase"`

	// Attempt is the Task attempt that produced this outcome.
	// +kubebuilder:validation:Minimum=1
	Attempt int32 `json:"attempt"`

	// ResultRef indicates whether the corresponding result was persisted.
	// +optional
	ResultRef *ResultReference `json:"resultRef,omitempty"`

	// RecordedAt is when Orka durably recorded the execution outcome.
	RecordedAt metav1.Time `json:"recordedAt"`

	// Message contains sanitized execution context.
	// +optional
	Message string `json:"message,omitempty"`

	// ExitCode is the exit code of the terminated worker container. It is
	// recorded only for repository validation Tasks whose command executed and failed.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=255
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`

	// TerminationReason is the kubelet's reason for the worker container's
	// termination, for example OOMKilled or Error. It is recorded only for
	// repository validation Tasks whose command executed and failed.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*$`
	// +optional
	TerminationReason string `json:"terminationReason,omitempty"`
}

// ResultReference indicates whether a result is available for the task
type ResultReference struct {
	// Available indicates whether a result has been stored for this task
	Available bool `json:"available"`
}

// WorkspaceObjectReference identifies a concrete workspace without exposing provider-native IDs.
type WorkspaceObjectReference struct {
	// Name is the ExecutionWorkspace name.
	Name string `json:"name"`

	// UID is the immutable ExecutionWorkspace UID.
	// +optional
	UID string `json:"uid,omitempty"`
}

// ExecutionWorkspaceStatus is the safe status surface for execution workspace lifecycle.
type ExecutionWorkspaceStatus struct {
	// ClassRef is the provider-neutral class selected for controller-first execution.
	// +optional
	ClassRef *WorkspaceClassReference `json:"classRef,omitempty"`

	// WorkspaceRef identifies the concrete ExecutionWorkspace in the Task namespace.
	// +optional
	WorkspaceRef *WorkspaceObjectReference `json:"workspaceRef,omitempty"`

	// State is the provider-neutral concrete workspace state.
	// +optional
	State string `json:"state,omitempty"`

	// AttachedEpoch is the attachment epoch enforced for this Task.
	// +optional
	AttachedEpoch int64 `json:"attachedEpoch,omitempty"`

	// Conditions project generic workspace admission, readiness, attachment, and finalization state.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Provider is the resolved legacy workspace backend.
	// +optional
	Provider WorkspaceProvider `json:"provider,omitempty"`

	// TemplateRef is the resolved workspace template.
	// +optional
	TemplateRef *WorkspaceTemplateReference `json:"templateRef,omitempty"`

	// Phase is the provider-neutral lifecycle phase.
	// +optional
	Phase ExecutionWorkspacePhase `json:"phase,omitempty"`

	// Reason is the provider-neutral lifecycle reason.
	// +optional
	Reason ExecutionWorkspaceReason `json:"reason,omitempty"`

	// ReusePolicy is the resolved reuse policy.
	// +optional
	ReusePolicy WorkspaceReusePolicy `json:"reusePolicy,omitempty"`

	// CleanupPolicy is the resolved cleanup policy.
	// +optional
	CleanupPolicy WorkspaceCleanupPolicy `json:"cleanupPolicy,omitempty"`

	// Reused reports whether an existing workspace was reattached.
	// +optional
	Reused bool `json:"reused,omitempty"`

	// Placement reports non-secret runtime placement metadata for the workspace.
	// +optional
	Placement *ExecutionWorkspacePlacementStatus `json:"placement,omitempty"`

	// Density reports non-secret actor and worker counts for the workspace provider.
	// +optional
	Density *ExecutionWorkspaceDensityStatus `json:"density,omitempty"`

	// ResumeLatency is the observed time spent resuming the workspace until it was ready.
	// +optional
	ResumeLatency *metav1.Duration `json:"resumeLatency,omitempty"`

	// Message contains sanitized lifecycle context.
	// +optional
	Message string `json:"message,omitempty"`

	// LastUpdateTime is the last time workspace status was updated.
	// +optional
	LastUpdateTime *metav1.Time `json:"lastUpdateTime,omitempty"`
}

// ExecutionWorkspacePlacementStatus is the safe placement surface for an execution workspace.
type ExecutionWorkspacePlacementStatus struct {
	// WorkerNamespace is the namespace containing the selected worker pod.
	// +optional
	WorkerNamespace string `json:"workerNamespace,omitempty"`

	// WorkerPool is the provider's worker-pool name when available.
	// +optional
	WorkerPool string `json:"workerPool,omitempty"`

	// WorkerPodName is the selected worker pod name when available.
	// +optional
	WorkerPodName string `json:"workerPodName,omitempty"`
}

// ExecutionWorkspaceDensityStatus reports provider-level actor density.
type ExecutionWorkspaceDensityStatus struct {
	// WorkerCount is the number of workers reported by the provider.
	// +optional
	WorkerCount int32 `json:"workerCount,omitempty"`

	// ActorCount is the number of actors reported by the provider.
	// +optional
	ActorCount int32 `json:"actorCount,omitempty"`

	// RunningActorCount is the number of actors currently running on workers.
	// +optional
	RunningActorCount int32 `json:"runningActorCount,omitempty"`

	// SuspendedActorCount is the number of actors currently suspended.
	// +optional
	SuspendedActorCount int32 `json:"suspendedActorCount,omitempty"`

	// ActorsPerWorker is ActorCount divided by WorkerCount, formatted as a decimal string.
	// +optional
	ActorsPerWorker string `json:"actorsPerWorker,omitempty"`
}

// ChildTaskStatus tracks the status of a delegated child task
type ChildTaskStatus struct {
	// Name is the name of the child task
	Name string `json:"name"`

	// Agent is the agent handling the child task
	Agent string `json:"agent"`

	// Phase is the current phase of the child task
	Phase TaskPhase `json:"phase"`

	// Result is the result from the child task (if completed)
	// +optional
	Result string `json:"result,omitempty"`
}

// ConnectionBinding is one frozen person-to-provider link for a policy.
type ConnectionBinding struct {
	// PolicyName is the connection-mode OutboundAccessPolicy.
	PolicyName string `json:"policyName"`
	// Provider is the ConnectorProvider the policy selects.
	Provider string `json:"provider"`
	// ConnectionName is the requester's Connection for that provider.
	ConnectionName string `json:"connectionName"`
	// UID and Generation pin the Connection as it was when frozen.
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	// GrantSequence is the Connection's consent count when frozen; a
	// re-link of the same object raises it and invalidates this binding.
	GrantSequence int64 `json:"grantSequence"`
	// Mode is the Connection mode at freeze time.
	Mode string `json:"mode"`
	// PolicyUID and PolicyGeneration pin the policy object the binding was
	// frozen under, so a policy deleted and recreated, or edited, after
	// dispatch is refused rather than executed under the old binding.
	// +optional
	PolicyUID string `json:"policyUID,omitempty"`
	// +optional
	PolicyGeneration int64 `json:"policyGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:metadata:annotations=gateway.orka.ai/session-cutoff-schema=v1
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Priority",type=integer,JSONPath=`.spec.priority`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:selectablefield:JSONPath=.spec.sessionRef.name
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || ((!has(oldSelf.status.agentExecutionBinding) && !has(oldSelf.status.soulBinding)) || self.spec == oldSelf.spec || (!has(oldSelf.status.agentExecutionBinding) && (has(self.spec.type) == has(oldSelf.spec.type) && (!has(self.spec.type) || self.spec.type == oldSelf.spec.type) && has(self.spec.image) == has(oldSelf.spec.image) && (!has(self.spec.image) || self.spec.image == oldSelf.spec.image) && has(self.spec.command) == has(oldSelf.spec.command) && (!has(self.spec.command) || self.spec.command == oldSelf.spec.command) && has(self.spec.args) == has(oldSelf.spec.args) && (!has(self.spec.args) || self.spec.args == oldSelf.spec.args) && has(self.spec.env) == has(oldSelf.spec.env) && (!has(self.spec.env) || self.spec.env == oldSelf.spec.env) && has(self.spec.timeout) == has(oldSelf.spec.timeout) && (!has(self.spec.timeout) || self.spec.timeout == oldSelf.spec.timeout) && has(self.spec.priority) == has(oldSelf.spec.priority) && (!has(self.spec.priority) || self.spec.priority == oldSelf.spec.priority) && has(self.spec.retryPolicy) == has(oldSelf.spec.retryPolicy) && (!has(self.spec.retryPolicy) || self.spec.retryPolicy == oldSelf.spec.retryPolicy) && has(self.spec.webhookURL) == has(oldSelf.spec.webhookURL) && (!has(self.spec.webhookURL) || self.spec.webhookURL == oldSelf.spec.webhookURL) && has(self.spec.webhookEvents) == has(oldSelf.spec.webhookEvents) && (!has(self.spec.webhookEvents) || self.spec.webhookEvents == oldSelf.spec.webhookEvents) && has(self.spec.secretRef) == has(oldSelf.spec.secretRef) && (!has(self.spec.secretRef) || self.spec.secretRef == oldSelf.spec.secretRef) && has(self.spec.sessionRef) == has(oldSelf.spec.sessionRef) && (!has(self.spec.sessionRef) || self.spec.sessionRef == oldSelf.spec.sessionRef) && has(self.spec.resources) == has(oldSelf.spec.resources) && (!has(self.spec.resources) || self.spec.resources == oldSelf.spec.resources) && has(self.spec.execution) == has(oldSelf.spec.execution) && (!has(self.spec.execution) || self.spec.execution == oldSelf.spec.execution) && has(self.spec.schedule) == has(oldSelf.spec.schedule) && (!has(self.spec.schedule) || self.spec.schedule == oldSelf.spec.schedule) && has(self.spec.timeZone) == has(oldSelf.spec.timeZone) && (!has(self.spec.timeZone) || self.spec.timeZone == oldSelf.spec.timeZone) && has(self.spec.concurrencyPolicy) == has(oldSelf.spec.concurrencyPolicy) && (!has(self.spec.concurrencyPolicy) || self.spec.concurrencyPolicy == oldSelf.spec.concurrencyPolicy) && has(self.spec.startingDeadlineSeconds) == has(oldSelf.spec.startingDeadlineSeconds) && (!has(self.spec.startingDeadlineSeconds) || self.spec.startingDeadlineSeconds == oldSelf.spec.startingDeadlineSeconds) && has(self.spec.successfulRunsHistoryLimit) == has(oldSelf.spec.successfulRunsHistoryLimit) && (!has(self.spec.successfulRunsHistoryLimit) || self.spec.successfulRunsHistoryLimit == oldSelf.spec.successfulRunsHistoryLimit) && has(self.spec.failedRunsHistoryLimit) == has(oldSelf.spec.failedRunsHistoryLimit) && (!has(self.spec.failedRunsHistoryLimit) || self.spec.failedRunsHistoryLimit == oldSelf.spec.failedRunsHistoryLimit) && has(self.spec.ai) == has(oldSelf.spec.ai) && (!has(self.spec.ai) || self.spec.ai == oldSelf.spec.ai) && has(self.spec.agentRef) == has(oldSelf.spec.agentRef) && (!has(self.spec.agentRef) || self.spec.agentRef == oldSelf.spec.agentRef) && has(self.spec.prompt) == has(oldSelf.spec.prompt) && (!has(self.spec.prompt) || self.spec.prompt == oldSelf.spec.prompt) && has(self.spec.agentRuntime) == has(oldSelf.spec.agentRuntime) && (!has(self.spec.agentRuntime) || self.spec.agentRuntime == oldSelf.spec.agentRuntime) && has(self.spec.workspace) == has(oldSelf.spec.workspace) && (!has(self.spec.workspace) || self.spec.workspace == oldSelf.spec.workspace) && has(self.spec.priorTaskRef) == has(oldSelf.spec.priorTaskRef) && (!has(self.spec.priorTaskRef) || self.spec.priorTaskRef == oldSelf.spec.priorTaskRef) && has(self.spec.delegationBudget) == has(oldSelf.spec.delegationBudget) && (!has(self.spec.delegationBudget) || self.spec.delegationBudget == oldSelf.spec.delegationBudget) && has(self.spec.requestedBy) == has(oldSelf.spec.requestedBy) && (!has(self.spec.requestedBy) || self.spec.requestedBy == oldSelf.spec.requestedBy) && has(self.spec.transaction) == has(oldSelf.spec.transaction) && (!has(self.spec.transaction) || self.spec.transaction == oldSelf.spec.transaction))))",message="Task spec is immutable after execution authority is recorded"
// +kubebuilder:validation:XValidation:rule="(has(self.spec) && has(self.spec.delegationBudget)) == (has(oldSelf.spec) && has(oldSelf.spec.delegationBudget)) && (!has(self.spec) || !has(self.spec.delegationBudget) || self.spec.delegationBudget == oldSelf.spec.delegationBudget)",message="delegationBudget is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.status) || !has(self.status.delegationUsage) || (has(self.spec) && has(self.spec.delegationBudget) && self.status.delegationUsage.childTasks <= self.spec.delegationBudget.maxChildTasks && self.status.delegationUsage.childTurns <= self.spec.delegationBudget.maxChildTurns)",message="delegationUsage requires spec.delegationBudget and must not exceed it"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.delegationUsage) || (has(self.status) && has(self.status.delegationUsage) && self.status.delegationUsage.childTasks >= oldSelf.status.delegationUsage.childTasks && self.status.delegationUsage.childTurns >= oldSelf.status.delegationUsage.childTurns)",message="delegationUsage cannot be removed or decreased"

// Task is the Schema for the tasks API
type Task struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TaskSpec   `json:"spec,omitempty"`
	Status TaskStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TaskList contains a list of Task
type TaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Task `json:"items"`
}

// AgentRuntimeType defines the agent runtime to use
// +kubebuilder:validation:Enum=claude;codex;copilot;opencode
type AgentRuntimeType string

const (
	AgentRuntimeCopilot  AgentRuntimeType = "copilot"
	AgentRuntimeClaude   AgentRuntimeType = "claude"
	AgentRuntimeCodex    AgentRuntimeType = "codex"
	AgentRuntimeOpencode AgentRuntimeType = "opencode"
)

// PermissionDecisionMode selects who answers an agent's permission requests.
// +kubebuilder:validation:Enum=Policy;Requester
type PermissionDecisionMode string

const (
	PermissionDecisionsPolicy    PermissionDecisionMode = "Policy"
	PermissionDecisionsRequester PermissionDecisionMode = "Requester"
)

// AgentRuntimeSpec defines task-level overrides for agent runtime configuration.
// Runtime type and credentials come from the referenced Agent CRD.
// Unknown fields reach admission so removed fields are rejected.
// +kubebuilder:pruning:PreserveUnknownFields
type AgentRuntimeSpec struct {
	// MaxTurns limits the number of agent loop iterations
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MaxTurns *int32 `json:"maxTurns,omitempty"`

	// AllowedTools lists the tools the agent is allowed to use (overrides Agent defaults)
	// +optional
	AllowedTools []string `json:"allowedTools,omitempty"`

	// DisallowedTools lists tools the agent is not allowed to use
	// +optional
	DisallowedTools []string `json:"disallowedTools,omitempty"`

	// AllowBash enables the agent to run bash commands (overrides Agent default)
	// +optional
	AllowBash *bool `json:"allowBash,omitempty"`

	// PermissionDecisions selects who answers the permission requests an ACP
	// runtime sends before running a tool. Policy, the default, answers each
	// request from the frozen tool policy, and built-in runtimes run the native
	// tools that policy allows without asking. Requester launches the built-in
	// runtime so it asks before every shell command and file change the policy
	// allows; it still refuses what that policy refuses, but holds every request
	// it would allow for the Task's verified requester to approve or decline
	// through the Task approvals API. A request nobody answers before it expires
	// is refused. Requester requires a built-in runtime on the harness v2 path;
	// other Tasks are rejected. It never enters the runtime profile, but a
	// Session's runtime session is launched in one mode: a turn with the other
	// value starts a new runtime session from the Session transcript.
	// +optional
	PermissionDecisions PermissionDecisionMode `json:"permissionDecisions,omitempty"`
}

func (in AgentRuntimeSpec) MarshalJSON() ([]byte, error) {
	type agentRuntimeSpecJSON struct {
		MaxTurns            *int32                 `json:"maxTurns,omitempty"`
		AllowedTools        *[]string              `json:"allowedTools,omitempty"`
		DisallowedTools     []string               `json:"disallowedTools,omitempty"`
		AllowBash           *bool                  `json:"allowBash,omitempty"`
		PermissionDecisions PermissionDecisionMode `json:"permissionDecisions,omitempty"`
	}
	var allowedTools *[]string
	if in.AllowedTools != nil {
		tools := append([]string{}, in.AllowedTools...)
		allowedTools = &tools
	}
	return json.Marshal(agentRuntimeSpecJSON{
		MaxTurns:            in.MaxTurns,
		AllowedTools:        allowedTools,
		DisallowedTools:     in.DisallowedTools,
		AllowBash:           in.AllowBash,
		PermissionDecisions: in.PermissionDecisions,
	})
}

// WorkspaceConfig defines repository workspace, validation, and publication intent.
// +kubebuilder:validation:XValidation:rule="!self.createPR || self.intent == 'write'",message="createPR requires write workspace intent"
// +kubebuilder:validation:XValidation:rule="!has(self.gitRepo) || (!self.gitRepo.matches('(?i)^[A-Za-z][A-Za-z0-9+.-]*://[^/]*@') && !self.gitRepo.contains('?') && !self.gitRepo.contains('#'))",message="gitRepo must not contain embedded credentials, query parameters, or fragments"
// +kubebuilder:validation:XValidation:rule="!has(self.publicationGitRepo) || (!self.publicationGitRepo.matches('(?i)^[A-Za-z][A-Za-z0-9+.-]*://[^/]*@') && !self.publicationGitRepo.contains('?') && !self.publicationGitRepo.contains('#'))",message="publicationGitRepo must not contain embedded credentials, query parameters, or fragments"
// +kubebuilder:validation:XValidation:rule="!has(self.mergeSHA) || (has(self.intent) && self.intent == 'write')",message="mergeSHA requires write workspace intent"
// +kubebuilder:validation:XValidation:rule="!has(self.mergeSHA) || (has(self.expectedRemoteSHA) && self.mergeSHA != self.expectedRemoteSHA)",message="mergeSHA requires expectedRemoteSHA and must differ from it"
// +kubebuilder:validation:XValidation:rule="!has(self.mergeSHA) || !has(self.expectedRemoteSHA) || size(self.mergeSHA) == size(self.expectedRemoteSHA)",message="mergeSHA and expectedRemoteSHA must use the same object format"
// +kubebuilder:validation:XValidation:rule="!has(self.mergeSHA) || (has(self.prBaseBranch) && self.prBaseBranch.size() > 0)",message="mergeSHA requires prBaseBranch"
// +kubebuilder:validation:XValidation:rule="!has(self.publication) || !has(self.publication.comment) || (has(self.intent) && self.intent == 'write')",message="publication.comment requires write workspace intent"
// +kubebuilder:validation:XValidation:rule="!has(self.publication) || !has(self.publication.comment) || (has(self.createPR) && self.createPR) != has(self.publication.comment.pullRequestNumber)",message="publication.comment requires exactly one pull request target: createPR or pullRequestNumber"
// +kubebuilder:validation:XValidation:rule="!has(self.publication) || !has(self.publication.comment) || has(self.forgeCredentialRef)",message="publication.comment requires forgeCredentialRef"
// +kubebuilder:validation:XValidation:rule="!has(self.publication) || !has(self.publication.validation) || (has(self.intent) && self.intent == 'write' && has(self.ref) && has(self.expectedRemoteSHA) && self.ref == self.expectedRemoteSHA && !has(self.publicationCredentialRef) && !has(self.publication.comment) && !has(self.subPath) && !has(self.branch))",message="publication.validation requires a write workspace at expectedRemoteSHA without branch, subPath, comment or a separate publicationCredentialRef"
type WorkspaceConfig struct {
	// Intent declares whether the verified workspace must remain unchanged or may
	// produce a publication artifact. It is immutable for the lifetime of the Task.
	// Agent Tasks that omit intent are interpreted as read by controller logic;
	// omitted intent preserves the existing behavior of container Tasks.
	// +optional
	Intent WorkspaceIntent `json:"intent,omitempty"`

	// GitRepo is the source repository URL cloned by the clean-room workspace boundary.
	// Credentials must not be embedded in the URL.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="gitRepo must not start with '-'"
	// +optional
	GitRepo string `json:"gitRepo,omitempty"`

	// SourceRepository is the optional URL-derived identity for GitRepo. When set,
	// it must match the normalized credential-free URL; for GitHub, use provider
	// "github" and ID "github.com/owner/repo".
	// +optional
	SourceRepository *RepositoryIdentity `json:"sourceRepository,omitempty"`

	// Branch is the source branch to check out.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +optional
	Branch string `json:"branch,omitempty"`

	// Ref is a specific source git ref, commit SHA, or tag to check out.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="ref must not start with '-'"
	// +optional
	Ref string `json:"ref,omitempty"`

	// ReadCredentialRef references the one-operation clone/read credential Secret.
	// The Secret is resolved only by the clean-room workspace boundary.
	// +optional
	ReadCredentialRef *WorkspaceCredentialReference `json:"readCredentialRef,omitempty"`

	// PublicationGitRepo is the repository URL whose branch receives an exact CAS publication.
	// Credentials must not be embedded in the URL.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="publicationGitRepo must not start with '-'"
	// +optional
	PublicationGitRepo string `json:"publicationGitRepo,omitempty"`

	// PublicationRepository is the optional URL-derived identity for
	// PublicationGitRepo. When set, it must match the normalized credential-free
	// URL; for GitHub, use provider "github" and ID "github.com/owner/repo".
	// +optional
	PublicationRepository *RepositoryIdentity `json:"publicationRepository,omitempty"`

	// PublicationReadCredentialRef references the target-repository read
	// credential used only for preflight and independent post-push verification.
	// +optional
	PublicationReadCredentialRef *WorkspaceCredentialReference `json:"publicationReadCredentialRef,omitempty"`

	// PublicationCredentialRef references the target-repository write credential
	// used only for the exact CAS push. It is never used to clone the source.
	// +optional
	PublicationCredentialRef *WorkspaceCredentialReference `json:"publicationCredentialRef,omitempty"`

	// ForgeCredentialRef references the forge API credential used only for pull
	// request reconciliation when createPR=true and for the publication comment.
	// +optional
	ForgeCredentialRef *WorkspaceCredentialReference `json:"forgeCredentialRef,omitempty"`

	// CommitSigningCredentialRef references a Kubernetes Secret containing an
	// unencrypted OpenSSH private key used only during clean-room publication
	// preparation to sign the prepared Git commit (SSHSIG). Set Key to the
	// Secret data key holding the private key (for example "signingKey").
	// +optional
	CommitSigningCredentialRef *WorkspaceCredentialReference `json:"commitSigningCredentialRef,omitempty"`

	// CommitAuthorName overrides the Git author and committer name on the
	// published commit. Defaults to "Orka Publisher".
	// +kubebuilder:validation:MaxLength=256
	// +optional
	CommitAuthorName string `json:"commitAuthorName,omitempty"`

	// CommitAuthorEmail overrides the Git author and committer email on the
	// published commit. Defaults to "publisher@orka.ai".
	// +kubebuilder:validation:MaxLength=256
	// +optional
	CommitAuthorEmail string `json:"commitAuthorEmail,omitempty"`

	// SubPath is a subdirectory within the source repository used as workspace root.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// PRBaseBranch is the upstream branch targeted when CreatePR is true, and the
	// branch MergeSHA must be reachable from.
	// +kubebuilder:validation:MaxLength=255
	// +optional
	PRBaseBranch string `json:"prBaseBranch,omitempty"`

	// PRTitle is the pull request title supplied by the Task author. When empty,
	// the controller uses the prompt's first nonblank line, limited to 256 characters.
	// An empty or whitespace-only prompt falls back to the publication generation title.
	// Nonempty whitespace-only titles are rejected. Secret-like titles, including
	// prompt-derived titles, are rejected at runtime before publication.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self == '' || self.trim() != ''",message="prTitle must not be whitespace-only"
	// +optional
	PRTitle string `json:"prTitle,omitempty"`

	// PRBody is the pull request body supplied by the Task author. When empty,
	// the publisher describes the publication and identifies the Task. Publication
	// generation and reconciliation markers are appended to either body.
	// Orka reconciliation comments are reserved and must not be included.
	// Secret-like text is rejected at runtime before publication.
	// +kubebuilder:validation:MaxLength=32768
	// +kubebuilder:validation:XValidation:rule="!self.contains('<!-- orka.publisher.pr-')",message="prBody must not contain reserved publisher reconciliation markers"
	// +optional
	PRBody string `json:"prBody,omitempty"`

	// CommitMessage is the message of the commit that publishes the Task's
	// changes. When empty, the commit is titled "orka: apply agent task <name>".
	// Trailing newlines are normalized. Secret-like text is rejected at runtime
	// before publication.
	// +kubebuilder:validation:MaxLength=4000
	// +kubebuilder:validation:XValidation:rule="self == '' || self.trim() != ''",message="commitMessage must not be whitespace-only"
	// +kubebuilder:validation:XValidation:rule="!self.contains('\\r')",message="commitMessage must not contain carriage returns"
	// +optional
	CommitMessage string `json:"commitMessage,omitempty"`

	// PushBranch is the publication branch. For write Tasks the controller derives
	// a full-entropy Task- or Session-owned branch when this is omitted.
	// +kubebuilder:validation:MaxLength=255
	// +optional
	PushBranch string `json:"pushBranch,omitempty"`

	// ExpectedRemoteSHA requires the publication branch to exist at this exact
	// commit before publication. Empty means the branch must be absent. It is
	// supported only for agent Tasks using the trusted ACP publisher boundary.
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	// +optional
	ExpectedRemoteSHA string `json:"expectedRemoteSHA,omitempty"`

	// MergeSHA opts the publication into a base merge: the base commit the
	// publisher merges into the head in its clean room and records as the second
	// parent of the published commit, after the head baseline. It must be
	// reachable from PRBaseBranch when the publisher checks it before pushing, and
	// the head update stays a fast-forward under ExpectedRemoteSHA; nothing is
	// rebased or force-pushed. Requires write workspace intent, ExpectedRemoteSHA
	// and PRBaseBranch, and must differ from ExpectedRemoteSHA in the same
	// object format. Omitted keeps single-parent publication. It is supported
	// only for agent Tasks using the trusted ACP publisher boundary, and a Task
	// fails before its prompt with PublicationCapabilityUnavailable while the
	// publisher does not support base-merge publication.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	// +optional
	MergeSHA string `json:"mergeSHA,omitempty"`

	// MaxChangedFiles bounds the total changed, deleted, and symlink paths accepted
	// from the trusted supervisor before publication. Zero uses the runtime limit.
	// It is not supported for container Tasks.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedFiles *int32 `json:"maxChangedFiles,omitempty"`

	// AllowedPaths restricts publishable workspace changes to these path globs or
	// directory prefixes ending in /**. Empty allows every otherwise-safe path.
	// It is not supported for container Tasks.
	// +kubebuilder:validation:MaxItems=256
	// +optional
	AllowedPaths []string `json:"allowedPaths,omitempty"`

	// DenyRepositoryControlPaths rejects workflow, RBAC, and chart-secret paths
	// before publication even when AllowedPaths is empty or otherwise matches.
	// It is not supported for container Tasks.
	// +optional
	DenyRepositoryControlPaths bool `json:"denyRepositoryControlPaths,omitempty"`

	// RejectBinaryFiles rejects changed file content that is not valid text. It is
	// not supported for container Tasks.
	// +optional
	RejectBinaryFiles bool `json:"rejectBinaryFiles,omitempty"`

	// RejectSecretLikeContent applies Orka's generic secret detector to changed
	// paths and file contents before publication. It is not supported for container Tasks.
	// +optional
	RejectSecretLikeContent bool `json:"rejectSecretLikeContent,omitempty"`

	// CreatePR explicitly requests pull request reconciliation after branch publication.
	// Branch push remains the minimum durable delivery when false. It is supported only
	// for agent Tasks using the trusted ACP publisher boundary.
	// +kubebuilder:default=false
	// +optional
	CreatePR bool `json:"createPR,omitempty"`

	// Publication configures optional effects the publisher performs after
	// branch delivery. Omitted keeps branch and pull request delivery unchanged.
	// It is supported only for agent Tasks using the trusted ACP publisher boundary.
	// +optional
	Publication *TaskPublicationSpec `json:"publication,omitempty"`
}

// TaskPublicationSpec configures optional publisher effects after branch delivery.
type TaskPublicationSpec struct {
	Validation *TaskPublicationValidationSpec `json:"validation,omitempty"`

	// Comment opts the publication into one pull request comment whose body comes
	// from a declared Task result field.
	// +optional
	Comment *TaskPublicationCommentSpec `json:"comment,omitempty"`
}

// TaskPublicationCommentSource names the Task result field a publication
// comment body is taken from.
// +kubebuilder:validation:Enum=TaskResult
type TaskPublicationCommentSource string

const (
	TaskPublicationCommentSourceTaskResult TaskPublicationCommentSource = "TaskResult"
)

// TaskPublicationCommentSpec declares one publisher-owned pull request comment.
// The publisher posts it with ForgeCredentialRef after a delivered or no-change
// publication; the runtime never receives that credential and never chooses the
// body, target or timing. The body is redacted and bounded before posting. A
// Task fails before its prompt with PublicationCapabilityUnavailable while the
// publisher does not support publication comments.
type TaskPublicationCommentSpec struct {
	// Source is the declared Task result field that supplies the comment body.
	// TaskResult is the Task's stored result.
	// +kubebuilder:validation:Required
	Source TaskPublicationCommentSource `json:"source"`

	// PullRequestNumber targets an existing pull request in the source
	// repository whose head is the publication branch. Exactly one of
	// PullRequestNumber and CreatePR selects the target pull request.
	// +kubebuilder:validation:Minimum=1
	// +optional
	PullRequestNumber int64 `json:"pullRequestNumber,omitempty"`

	// MaxBytes caps the comment body in bytes after redaction; a longer body is
	// truncated. Omitted uses 65536, the forge's comment size limit.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65536
	// +optional
	MaxBytes *int32 `json:"maxBytes,omitempty"`
}

type TaskPublicationValidationSpec struct {
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^\s@]+@sha256:[a-f0-9]{64}$`
	Image                    string                       `json:"image"`
	PublicationCredentialRef WorkspaceCredentialReference `json:"publicationCredentialRef"`
}

func (w *WorkspaceConfig) PublicationWriteCredential() *WorkspaceCredentialReference {
	if w == nil {
		return nil
	}
	if w.Publication != nil && w.Publication.Validation != nil {
		if w.PublicationCredentialRef != nil {
			return nil
		}
		return &w.Publication.Validation.PublicationCredentialRef
	}
	return w.PublicationCredentialRef
}

func init() {
	SchemeBuilder.Register(&Task{}, &TaskList{})
}

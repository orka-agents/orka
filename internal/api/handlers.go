/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/gofiber/fiber/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	"github.com/orka-agents/orka/internal/ahphost"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/executionmode"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/k8scaps"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/liveevents"
	"github.com/orka-agents/orka/internal/outboundaccess"
	"github.com/orka-agents/orka/internal/remediation/contract"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/tracing"
	workerexecutor "github.com/orka-agents/orka/internal/worker"
)

const (
	apiFieldType        = "type"
	apiFieldCode        = "code"
	apiFieldDescription = "description"
	apiFieldChecks      = "checks"
	apiFieldItems       = "items"
)

const queryTrue = "true"

var builtinToolsList = []fiber.Map{
	builtinToolResponse(tools.NewWebSearchTool()),
	builtinToolResponse(tools.NewCodeExecTool()),
	builtinToolResponse(tools.NewFileReadTool()),
	builtinToolResponse(tools.NewWebFetchTool()),
	builtinToolResponse(tools.NewFileWriteTool()),
	builtinToolResponse(tools.NewRequestApprovalTool()),
	builtinToolResponse(tools.NewReplyInConversationTool()),
}

var builtinToolsMap = func() map[string]fiber.Map {
	m := make(map[string]fiber.Map, len(builtinToolsList))
	for _, t := range builtinToolsList {
		m[t[apiFieldName].(string)] = t
	}
	return m
}()

func builtinToolResponse(tool tools.Tool) fiber.Map {
	var parameters any = fiber.Map{}
	if raw := tool.Parameters(); len(raw) > 0 {
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err == nil {
			parameters = parsed
		}
	}

	return fiber.Map{
		apiFieldName:        tool.Name(),
		"builtin":           true,
		apiFieldDescription: tool.Description(),
		"parameters":        parameters,
	}
}

func toolSpecHTTPURL(tool *corev1alpha1.Tool) string {
	if tool == nil || tool.Spec.HTTP == nil {
		return ""
	}
	return tool.Spec.HTTP.URL
}

type Handlers struct {
	githubWebhookSecret       *githubWebhookSecretSource
	client                    client.Client
	apiReader                 client.Reader
	clientset                 kubernetes.Interface
	watchNamespace            string
	executionMode             executionmode.Mode
	enforceNamespaceIsolation bool
	contextTokenAuthorization ContextTokenAuthorizationConfig
	resultStore               store.ResultStore
	sessionStore              store.SessionStore
	nativeSessionStore        store.NativeSessionImportStore
	nativeSessionMaxBytes     int
	nativeSessionConfigErr    error
	sessionManager            *controller.SessionManager
	planStore                 store.PlanStore
	healthChecker             store.HealthChecker
	artifactStore             store.ArtifactStore
	memoryStore               store.MemoryStore
	memoryProposalStore       store.MemoryProposalStore
	memoryConsolidationStore  store.MemoryConsolidationStore
	securityStore             store.SecurityStore
	repositoryMonitorStore    store.RepositoryMonitorStore
	executionEventStore       store.ExecutionEventStore
	liveEvents                *liveevents.Broker
	gatewayEventStore         store.GatewayEventStore
	gatewayDeliveryStore      store.GatewayDeliveryStore
	gatewayService            *gatewayruntime.Service
	remediationService        contract.Service
	gatewayIngressLimiter     *gatewayIngressLimiter
	eventStreamPollInterval   time.Duration
	eventStreamHeartbeatEvery time.Duration
	connectors                ConnectorConfig
	githubSignIn              GitHubSignInConfig
	signInLimiter             *gatewayIngressLimiter
	invites                   *githubInvites
	oidcEnabled               bool
	oidcIssuer                string
	oidcAudience              string
	oidcScopes                []string
	ahp                       *ahphost.Host
	completionLocks           *completionLocks
	substrateMCPRouter        *workerexecutor.SubstrateMCPRouter
	chatTurns                 chatTurnStopper
	attentionBounds           attentionBounds
	agentIdentityAudit        outboundaccess.AgentIdentityAuditReader
	clusterCapabilities       k8scaps.Capabilities

	namespaceIsolationObservers NamespaceIsolationObservers
	observerAuditLog            logr.Logger
}

type HandlersConfig struct {
	Client                    client.Client
	APIReader                 client.Reader
	WatchNamespace            string
	ExecutionMode             executionmode.Mode
	EnforceNamespaceIsolation bool
	ContextTokenAuthorization ContextTokenAuthorizationConfig
	ResultStore               store.ResultStore
	SessionStore              store.SessionStore
	NativeSessionMaxBytes     int
	SessionManager            *controller.SessionManager
	PlanStore                 store.PlanStore
	KubeClient                kubernetes.Interface
	HealthChecker             store.HealthChecker
	ArtifactStore             store.ArtifactStore
	MemoryStore               store.MemoryStore
	MemoryProposalStore       store.MemoryProposalStore
	MemoryConsolidationStore  store.MemoryConsolidationStore
	SecurityStore             store.SecurityStore
	RepositoryMonitorStore    store.RepositoryMonitorStore
	ExecutionEventStore       store.ExecutionEventStore
	LiveEvents                *liveevents.Broker
	GatewayEventStore         store.GatewayEventStore
	GatewayDeliveryStore      store.GatewayDeliveryStore
	GatewayService            *gatewayruntime.Service
	RemediationService        contract.Service
	Connectors                ConnectorConfig
	GitHubSignIn              GitHubSignInConfig
	OIDCEnabled               bool
	OIDCIssuer                string
	OIDCAudience              string
	OIDCScopes                []string
	AHP                       *ahphost.Host
	SubstrateMCPProxy         SubstrateMCPProxyConfig
	AgentIdentityAudit        outboundaccess.AgentIdentityAuditReader
	ClusterCapabilities       k8scaps.Capabilities

	NamespaceIsolationObservers        NamespaceIsolationObservers
	NamespaceIsolationObserverAuditLog logr.Logger
}

func NewHandlers(cfg HandlersConfig) *Handlers {
	nativeSessions, _ := cfg.SessionStore.(store.NativeSessionImportStore)
	nativeSessionMaxBytes, nativeSessionConfigErr := harnessv2.NormalizeNativeSessionMaxBytes(cfg.NativeSessionMaxBytes)
	return &Handlers{
		client:                    cfg.Client,
		apiReader:                 cfg.APIReader,
		clientset:                 cfg.KubeClient,
		watchNamespace:            cfg.WatchNamespace,
		executionMode:             cfg.ExecutionMode,
		enforceNamespaceIsolation: cfg.EnforceNamespaceIsolation,
		contextTokenAuthorization: cfg.ContextTokenAuthorization,
		resultStore:               cfg.ResultStore,
		sessionStore:              cfg.SessionStore,
		nativeSessionStore:        nativeSessions,
		nativeSessionMaxBytes:     nativeSessionMaxBytes,
		nativeSessionConfigErr:    nativeSessionConfigErr,
		sessionManager:            cfg.SessionManager,
		planStore:                 cfg.PlanStore,
		healthChecker:             cfg.HealthChecker,
		artifactStore:             cfg.ArtifactStore,
		memoryStore:               cfg.MemoryStore,
		memoryProposalStore:       cfg.MemoryProposalStore,
		memoryConsolidationStore:  cfg.MemoryConsolidationStore,
		securityStore:             cfg.SecurityStore,
		repositoryMonitorStore:    cfg.RepositoryMonitorStore,
		executionEventStore:       cfg.ExecutionEventStore,
		liveEvents:                cfg.LiveEvents,
		gatewayEventStore:         cfg.GatewayEventStore,
		gatewayDeliveryStore:      cfg.GatewayDeliveryStore,
		gatewayService:            cfg.GatewayService,
		remediationService:        cfg.RemediationService,
		gatewayIngressLimiter:     newGatewayIngressLimiter(),
		eventStreamPollInterval:   defaultEventStreamPollInterval,
		eventStreamHeartbeatEvery: defaultEventStreamHeartbeatEvery,
		connectors:                cfg.Connectors,
		githubSignIn:              cfg.GitHubSignIn,
		signInLimiter:             newGitHubSignInLimiter(),
		invites:                   &githubInvites{},
		oidcEnabled:               cfg.OIDCEnabled,
		oidcIssuer:                cfg.OIDCIssuer,
		oidcAudience:              cfg.OIDCAudience,
		oidcScopes:                cfg.OIDCScopes,
		ahp:                       cfg.AHP,
		substrateMCPRouter:        cfg.SubstrateMCPProxy.Router,
		completionLocks:           newCompletionLocks(),
		agentIdentityAudit:        cfg.AgentIdentityAudit,
		clusterCapabilities:       cfg.ClusterCapabilities,

		namespaceIsolationObservers: cfg.NamespaceIsolationObservers,
		observerAuditLog:            cfg.NamespaceIsolationObserverAuditLog,
	}
}

type MetadataRequest struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

func objectMetaFromRequest(name, namespace string, metadata MetadataRequest) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:        name,
		Namespace:   namespace,
		Labels:      metadata.Labels,
		Annotations: metadata.Annotations,
	}
}

func (h *Handlers) resolveNamespace(c fiber.Ctx, explicit string) (string, error) {
	var ns string
	if h.watchNamespace != "" {
		if explicit != "" && explicit != h.watchNamespace {
			log.Info("namespace access denied: watchNamespace mismatch",
				"requestedNamespace", explicit,
				"allowedNamespace", h.watchNamespace,
				"ip", c.IP(),
			)
			return "", fiber.NewError(fiber.StatusForbidden, "namespace not allowed")
		}
		ns = h.watchNamespace
	} else if explicit != "" {
		ns = explicit
	} else {
		ns = GetEffectiveNamespace(c, "")
	}

	if h.enforceNamespaceIsolation {
		ui := GetUserInfo(c)
		if ui != nil && ui.Namespace == "" {
			log.Info("namespace access denied: namespace-less identity",
				"username", ui.Username,
				"authType", ui.AuthType,
				"requestedNamespace", ns,
				"ip", c.IP(),
			)
			return "", fiber.NewError(fiber.StatusForbidden, "namespace-bound identity required")
		}
		if ui != nil && ns != ui.Namespace {
			if !h.observerReadRelaxes(c, ui, ns) {
				log.Info("namespace access denied: isolation violation",
					"username", ui.Username,
					"userNamespace", ui.Namespace,
					"requestedNamespace", ns,
					"ip", c.IP(),
				)
				return "", fiber.NewError(fiber.StatusForbidden,
					fmt.Sprintf("namespace %q not allowed, restricted to %q", ns, ui.Namespace))
			}
			c.Locals(observerReadRelaxedLocalKey{}, ns)
		}
	}

	c.Locals(resolvedNamespaceLocalKey, ns)
	return ns, nil
}

type CreateAgentRequest struct {
	Name      string                 `json:"name"`
	Namespace string                 `json:"namespace"`
	Metadata  MetadataRequest        `json:"metadata"`
	Spec      corev1alpha1.AgentSpec `json:"spec"`
}

type UpdateAgentRequest struct {
	Spec corev1alpha1.AgentSpec `json:"spec"`
}

type CreateTaskRequest struct {
	Name              string                           `json:"name"`
	Namespace         string                           `json:"namespace"`
	Metadata          MetadataRequest                  `json:"metadata"`
	Spec              *corev1alpha1.TaskSpec           `json:"spec,omitempty"`
	Annotations       map[string]string                `json:"annotations,omitempty"`
	Type              corev1alpha1.TaskType            `json:"type"`
	Image             string                           `json:"image,omitempty"`
	Command           []string                         `json:"command,omitempty"`
	Args              []string                         `json:"args,omitempty"`
	Env               []corev1.EnvVar                  `json:"env,omitempty"`
	Timeout           string                           `json:"timeout,omitempty"`
	Priority          *int32                           `json:"priority,omitempty"`
	RetryPolicy       *corev1alpha1.RetryPolicy        `json:"retryPolicy,omitempty"`
	WebhookURL        string                           `json:"webhookURL,omitempty"`
	WebhookEvents     []corev1alpha1.TaskWebhookEvent  `json:"webhookEvents,omitempty"`
	SecretRef         *corev1alpha1.SecretReference    `json:"secretRef,omitempty"`
	SessionRef        *corev1alpha1.SessionReference   `json:"sessionRef,omitempty"`
	AI                *corev1alpha1.AISpec             `json:"ai,omitempty"`
	AgentRef          *corev1alpha1.AgentReference     `json:"agentRef,omitempty"`
	Prompt            string                           `json:"prompt,omitempty"`
	AgentRuntime      *corev1alpha1.AgentRuntimeSpec   `json:"agentRuntime,omitempty"`
	Execution         *corev1alpha1.ExecutionSpec      `json:"execution,omitempty"`
	Workspace         *corev1alpha1.WorkspaceConfig    `json:"workspace,omitempty"`
	PriorTaskRef      *corev1alpha1.PriorTaskReference `json:"priorTaskRef,omitempty"`
	Schedule          string                           `json:"schedule,omitempty"`
	TimeZone          *string                          `json:"timeZone,omitempty"`
	ConcurrencyPolicy string                           `json:"concurrencyPolicy,omitempty"`
	Suspend           *bool                            `json:"suspend,omitempty"`
}

func (in *CreateTaskRequest) UnmarshalJSON(data []byte) error {
	var status struct {
		Status corev1alpha1.TaskStatus `json:"status"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return err
	}
	type plain CreateTaskRequest
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*in = CreateTaskRequest(value)
	return nil
}

func applyFlatTaskRequest(spec *corev1alpha1.TaskSpec, req CreateTaskRequest) {
	if req.Type != "" {
		spec.Type = req.Type
	}
	if req.Image != "" {
		spec.Image = req.Image
	}
	if req.Command != nil {
		spec.Command = req.Command
	}
	if req.Args != nil {
		spec.Args = req.Args
	}
	if req.Env != nil {
		spec.Env = req.Env
	}
	if req.Priority != nil {
		spec.Priority = req.Priority
	}
	if req.RetryPolicy != nil {
		spec.RetryPolicy = req.RetryPolicy
	}
	if req.WebhookURL != "" {
		spec.WebhookURL = req.WebhookURL
	}
	if req.WebhookEvents != nil {
		spec.WebhookEvents = req.WebhookEvents
	}
	if req.SecretRef != nil {
		spec.SecretRef = req.SecretRef
	}
	if req.SessionRef != nil {
		spec.SessionRef = req.SessionRef
	}
	if req.AI != nil {
		spec.AI = req.AI
	}
	if req.AgentRef != nil {
		spec.AgentRef = req.AgentRef
	}
	if req.Prompt != "" {
		spec.Prompt = req.Prompt
	}
	if req.AgentRuntime != nil {
		spec.AgentRuntime = req.AgentRuntime
	}
	if req.Execution != nil {
		spec.Execution = req.Execution.DeepCopy()
	}
	if req.Workspace != nil {
		spec.Workspace = req.Workspace
	}
	if req.PriorTaskRef != nil {
		spec.PriorTaskRef = req.PriorTaskRef
	}
	if req.Schedule != "" {
		spec.Schedule = req.Schedule
	}
	if req.TimeZone != nil {
		spec.TimeZone = req.TimeZone
	}
	if req.ConcurrencyPolicy != "" {
		spec.ConcurrencyPolicy = corev1alpha1.ConcurrencyPolicy(req.ConcurrencyPolicy)
	}
	if req.Suspend != nil {
		spec.Suspend = req.Suspend
	}
}

type ListResponse struct {
	Items    any      `json:"items"`
	Metadata ListMeta `json:"metadata"`
}

type ListMeta struct {
	Continue           string `json:"continue,omitempty"`
	RemainingItemCount *int64 `json:"remainingItemCount,omitempty"`
}

func (h *Handlers) Healthz(c fiber.Ctx) error {
	return c.JSON(fiber.Map{apiFieldStatus: "ok"})
}

func (h *Handlers) Readyz(c fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
	defer cancel()

	checks := fiber.Map{}

	if h.healthChecker != nil {
		if err := h.healthChecker.HealthCheck(ctx); err != nil {
			checks["store"] = "unhealthy"
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
				apiFieldStatus: "not ready",
				apiFieldChecks: checks,
			})
		}
		checks["store"] = "ok"
	}

	reader := h.apiReader
	if reader == nil {
		reader = h.client
	}
	if reader != nil {
		var err error
		if h.watchNamespace != "" {
			err = reader.Get(ctx, client.ObjectKey{Name: h.watchNamespace}, &corev1.Namespace{})
		} else {
			err = reader.List(ctx, &corev1.NamespaceList{}, client.Limit(1))
		}
		if err != nil {
			checks["kubernetes"] = "unhealthy"
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
				apiFieldStatus: "not ready",
				apiFieldChecks: checks,
			})
		}
		checks["kubernetes"] = "ok"
	}

	return c.JSON(fiber.Map{
		apiFieldStatus: "ok",
		apiFieldChecks: checks,
	})
}

func jsonObjectHasField(object map[string]json.RawMessage, field string) bool {
	for key := range object {
		if strings.EqualFold(key, field) {
			return true
		}
	}
	return false
}

func rejectRequestedByTampering(body []byte) error {
	if len(body) == 0 {
		return nil
	}

	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(body, &topLevel); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}

	if jsonObjectHasField(topLevel, "requestedBy") {
		return fiber.NewError(fiber.StatusBadRequest, "requestedBy cannot be set by clients")
	}
	if jsonObjectHasField(topLevel, "transaction") {
		return fiber.NewError(fiber.StatusBadRequest, "transaction cannot be set by clients")
	}

	for topKey, specRaw := range topLevel {
		if !strings.EqualFold(topKey, "spec") {
			continue
		}
		var spec map[string]json.RawMessage
		if err := json.Unmarshal(specRaw, &spec); err == nil {
			if jsonObjectHasField(spec, "requestedBy") {
				return fiber.NewError(fiber.StatusBadRequest, "spec.requestedBy cannot be set by clients")
			}
			if jsonObjectHasField(spec, "transaction") {
				return fiber.NewError(fiber.StatusBadRequest, "spec.transaction cannot be set by clients")
			}
		}
	}

	return nil
}

var reservedTaskMetadataPrefixes = []string{"orka.ai/", "acp.workspace.orka.ai/"}

func rejectReservedTaskAnnotations(annotations map[string]string) error {
	for key := range annotations {
		for _, prefix := range reservedTaskMetadataPrefixes {
			if strings.HasPrefix(key, prefix) {
				return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("annotation %q is reserved", key))
			}
		}
	}
	return nil
}

func rejectReservedTaskLabels(taskLabels map[string]string) error {
	for key := range taskLabels {
		for _, prefix := range reservedTaskMetadataPrefixes {
			if strings.HasPrefix(key, prefix) {
				return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("label %q is reserved", key))
			}
		}
	}
	return nil
}

func (h *Handlers) CreateTask(c fiber.Ctx) error {
	if err := rejectRequestedByTampering(c.Body()); err != nil {
		return err
	}

	var req CreateTaskRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	name := req.Name
	if name == "" {
		name = req.Metadata.Name
	}
	if name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "name is required")
	}

	annotations := req.Annotations
	if annotations == nil {
		annotations = req.Metadata.Annotations
	}
	if err := rejectReservedTaskAnnotations(annotations); err != nil {
		return err
	}
	if err := rejectReservedTaskLabels(req.Metadata.Labels); err != nil {
		return err
	}

	explicitNamespace := req.Namespace
	if explicitNamespace == "" {
		explicitNamespace = req.Metadata.Namespace
	}
	namespace, err := h.resolveNamespace(c, explicitNamespace)
	if err != nil {
		return err
	}

	spec := corev1alpha1.TaskSpec{}
	if req.Spec != nil {
		spec = *req.Spec.DeepCopy()
	}
	applyFlatTaskRequest(&spec, req)
	spec.RequestedBy = nil
	spec.Transaction = nil
	if spec.Type == "" {
		return fiber.NewError(fiber.StatusBadRequest, "type is required")
	}
	if spec.SessionRef != nil {
		hidden, err := ahpSessionHiddenIn(c.Context(), h.client, GetUserInfo(c), namespace, spec.SessionRef.Name)
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to look up the session's owner: %v", err))
		}
		if hidden {
			return fiber.NewError(fiber.StatusNotFound, "session not found")
		}
		if ahpSessionContinuation(spec.SessionRef) {
			return fiber.NewError(fiber.StatusBadRequest, errAHPSessionContinuation)
		}
	}
	objectMeta := objectMetaFromRequest(name, namespace, req.Metadata)
	objectMeta.Annotations = annotations
	task := &corev1alpha1.Task{
		ObjectMeta: objectMeta,
		Spec:       spec,
	}
	authReq := createTaskRequestFromTask(task)
	if req.Timeout != "" {
		authReq.Timeout = req.Timeout
	}
	if err := h.authorizeContextTokenTaskCreate(c, authReq, namespace); err != nil {
		return err
	}

	stampTaskRequesterFromUserInfo(task, GetUserInfo(c))
	tracing.StampTaskTraceContext(c.Context(), task)

	if req.Timeout != "" {
		duration, err := parseDuration(req.Timeout)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid timeout: %v", err))
		}
		task.Spec.Timeout = duration
	}
	if task.Spec.Timeout != nil && task.Spec.Timeout.Duration <= 0 {
		return fiber.NewError(fiber.StatusBadRequest, "invalid timeout: must be greater than zero")
	}

	ctx := c.Context()
	if err := h.authorizeTaskCreate(ctx, c, task); err != nil {
		return err
	}

	createErr := h.client.Create(ctx, task)
	if createErr == nil {
		sealRequesterStamp(ctx, h.client, task)
	}
	if err := createErr; err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fiber.NewError(fiber.StatusConflict, "task already exists")
		}
		if invalid := invalidObjectError("task", err); invalid != nil {
			return invalid
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to create task: %v", err))
	}

	return c.Status(fiber.StatusCreated).JSON(task)
}

func (h *Handlers) authorizeTaskCreate(ctx context.Context, c fiber.Ctx, task *corev1alpha1.Task) error {
	return authorizeKubernetesTaskCreate(ctx, h.uncachedReader(), h.clientset, GetUserInfo(c), task)
}

func (h *Handlers) ListTasks(c fiber.Ctx) error {
	explicitNS := c.Query(toolNamespaceArg, "")
	limit := c.Query("limit", "100")
	continueToken := c.Query("continue", "")

	opts := &client.ListOptions{}

	namespace, err := h.resolveNamespace(c, explicitNS)
	if err != nil {
		return err
	}
	opts.Namespace = namespace
	if err := h.authorizeContextTokenAction(c, "listTasks", h.contextTokenAuthorization.TaskListScopes); err != nil {
		return err
	}
	if rawSelector := strings.TrimSpace(c.Query("labelSelector", "")); rawSelector != "" {
		selector, err := k8slabels.Parse(rawSelector)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid labelSelector: %v", err))
		}
		opts.LabelSelector = selector
	}

	if limit == "0" {
		if continueToken != "" {
			return fiber.NewError(fiber.StatusBadRequest, "continue cannot be used with limit=0")
		}
	} else {
		pagination, err := ParsePagination(limit, continueToken)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		opts.Limit = pagination.Limit
		opts.Continue = pagination.Continue
	}

	ctx := c.Context()
	filteredList := false
	var remainingItemCount *int64
	gatewayAuthorizations := map[gatewayTaskAuthorizationKey]bool{}
	items, continueToken, err := collectAuthorizedPages(opts.Limit, opts.Continue, func(continueToken string, pageLimit int64) ([]corev1alpha1.Task, string, error) {
		taskList := &corev1alpha1.TaskList{}
		pageOpts := *opts
		pageOpts.Continue = continueToken
		pageOpts.Limit = pageLimit
		if err := h.listPage(ctx, taskList, &pageOpts, "tasks"); err != nil {
			return nil, "", err
		}
		remainingItemCount = taskList.RemainingItemCount
		var candidates []*corev1alpha1.Task
		for i := range taskList.Items {
			task := &taskList.Items[i]
			allowed := true
			if h.contextTokenAuthorization.Enabled() {
				allowed, err = h.contextTokenAllowsLoadedTask(c, "listTasks", task)
				if err != nil {
					return nil, "", err
				}
			}
			if allowed && !ahpTaskHidden(GetUserInfo(c), task) {
				candidates = append(candidates, task)
			}
		}
		h.prefetchGatewayTaskEvents(c, candidates)
		filtered := make([]corev1alpha1.Task, 0, len(candidates))
		for _, task := range candidates {
			allowed, err := h.taskAccess().gatewayTaskReadableCached(c, "listTasks", task, gatewayAuthorizations)
			if err != nil {
				return nil, "", err
			}
			if allowed {
				task.ManagedFields = nil
				filtered = append(filtered, *task)
			}
		}
		if len(filtered) != len(taskList.Items) {
			filteredList = true
		}
		return filtered, taskList.Continue, nil
	})
	if err != nil {
		return err
	}
	if filteredList {
		remainingItemCount = nil
	}

	response := ListResponse{
		Items: items,
		Metadata: ListMeta{
			Continue:           NormalizeListContinue(continueToken),
			RemainingItemCount: remainingItemCount,
		},
	}

	return c.JSON(response)
}

func (h *Handlers) GetTask(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "getTask", namespace, id)
	if err != nil {
		return err
	}

	type planResponse struct {
		Summary      string `json:"summary"`
		ProgressPct  int    `json:"progressPct"`
		GoalComplete bool   `json:"goalComplete"`
		PlanDocument string `json:"planDocument,omitempty"`
		Iteration    int    `json:"iteration"`
	}
	type taskResponse struct {
		corev1alpha1.Task `json:",inline"`
		Plan              *planResponse `json:"plan,omitempty"`
	}

	resp := taskResponse{Task: *task}
	resp.ManagedFields = nil
	if h.planStore != nil {
		if plan, planErr := h.planStore.GetPlan(ctx, task.Namespace, task.Name); planErr == nil {
			resp.Plan = &planResponse{
				Summary:      plan.Summary,
				ProgressPct:  plan.ProgressPct,
				GoalComplete: plan.GoalComplete,
				PlanDocument: plan.PlanDocument,
				Iteration:    plan.Iteration,
			}
		}
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	return c.JSON(resp)
}

const taskUIDQueryParam = "uid"

func taskMatchesExpectedUID(c fiber.Ctx, task *corev1alpha1.Task) bool {
	expected := c.Query(taskUIDQueryParam)
	return expected == "" || string(task.UID) == expected
}

func (h *Handlers) DeleteTask(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "deleteTask", h.contextTokenAuthorization.TaskDeleteScopes); err != nil {
		return err
	}

	task := &corev1alpha1.Task{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: id, Namespace: namespace}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "task not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get task: %v", err))
	}
	if err := h.authorizeContextTokenLoadedTask(c, "deleteTask", task); err != nil {
		return err
	}
	if err := h.taskAccess().authorizeGatewayTaskOperate(c, "deleteTask", task); err != nil {
		return err
	}
	if !taskMatchesExpectedUID(c, task) {
		return fiber.NewError(fiber.StatusNotFound, "task not found")
	}

	uid := task.UID
	if err := h.client.Delete(ctx, task, client.Preconditions{UID: &uid}); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return fiber.NewError(fiber.StatusNotFound, "task not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to delete task: %v", err))
	}

	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handlers) GetTaskLogs(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "getTaskLogs", namespace, id)
	if err != nil {
		return err
	}

	if task.Status.ResultRef != nil && task.Status.ResultRef.Available {
		data, err := h.resultStore.GetResult(ctx, namespace, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fiber.NewError(fiber.StatusNotFound, "logs not found in result store")
			}
			return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get logs: %v", err))
		}
		if err := h.taskAccess().confirmCurrent(c, task); err != nil {
			return err
		}
		return c.JSON(fiber.Map{
			"logs": string(data),
		})
	}

	if task.Spec.Schedule != "" {
		return fiber.NewError(fiber.StatusNotFound, "task runs on a schedule and has no logs of its own; each scheduled run is a child task with its own logs")
	}
	if task.Status.JobName == "" {
		return fiber.NewError(fiber.StatusNotFound, "task is pending, no logs available yet")
	}

	if h.clientset == nil {
		return c.JSON(fiber.Map{
			apiFieldMessage: "live log streaming not available",
			"jobName":       task.Status.JobName,
		})
	}

	pods, err := h.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", task.Status.JobName),
	})
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to list pods: %v", err))
	}
	if len(pods.Items) == 0 {
		return fiber.NewError(fiber.StatusNotFound, "no pods found for task job")
	}

	selectedPod, _ := k8scaps.SelectJobPod(pods.Items)
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}
	podName := selectedPod.Name
	follow := c.Query("follow") == queryTrue
	logStreamSelector, err := parseTaskLogStream(c.Query("stream"))
	if err != nil {
		return err
	}

	if follow {
		streamCtx, streamCancel := context.WithCancel(context.Background())
		stream, err := streamPodLogsWithStream(streamCtx, h.clientset, namespace, podName, "worker", logStreamSelector, h.clusterCapabilities.PodLogsSplitStreams)
		if err != nil {
			streamCancel()
			return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to stream logs: %v", err))
		}

		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("Connection", "keep-alive")

		return c.SendStreamWriter(func(w *bufio.Writer) {
			defer streamCancel()
			defer func() { _ = stream.Close() }()
			scanner := bufio.NewScanner(stream)
			for scanner.Scan() {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", scanner.Text())
				if err := w.Flush(); err != nil {
					return
				}
			}
		})
	}

	tailLines, err := parseTaskLogTailLines(c.Query("tailLines"))
	if err != nil {
		return err
	}
	opts := &corev1.PodLogOptions{
		Container: "worker",
		TailLines: &tailLines,
	}
	logStream, err := openPodLogsWithStreamFallback(ctx, h.clientset, namespace, podName, opts, logStreamSelector, h.clusterCapabilities.PodLogsSplitStreams)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get logs: %v", err))
	}
	defer func() { _ = logStream.Close() }()

	logs, err := readBoundedTailLogLines(logStream, tailLines, maxTaskLogReadBytes)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to read logs: %v", err))
	}
	return c.JSON(fiber.Map{
		"logs": logs,
	})
}

const maxTaskLogReadBytes int64 = 4 << 20

func parseTaskLogStream(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "all":
		return corev1.LogStreamAll, nil
	case "stdout":
		return corev1.LogStreamStdout, nil
	case "stderr":
		return corev1.LogStreamStderr, nil
	default:
		return "", fiber.NewError(fiber.StatusBadRequest, "stream must be one of all, stdout, or stderr")
	}
}

func openPodLogsWithStreamFallback(
	ctx context.Context,
	clientset kubernetes.Interface,
	namespace, podName string,
	baseOpts *corev1.PodLogOptions,
	streamSelector string,
	splitStreamsSupported bool,
) (io.ReadCloser, error) {
	opts := baseOpts.DeepCopy()
	if streamSelector != "" && splitStreamsSupported {
		splitOpts := opts.DeepCopy()
		splitOpts.Stream = new(streamSelector)
		if streamSelector == corev1.LogStreamStdout || streamSelector == corev1.LogStreamStderr {
			splitOpts.TailLines = nil
		}
		stream, err := clientset.CoreV1().Pods(namespace).GetLogs(podName, splitOpts).Stream(ctx)
		if err == nil {
			return stream, nil
		}
		if !apierrors.IsBadRequest(err) && !apierrors.IsInvalid(err) {
			return nil, err
		}
	}
	return clientset.CoreV1().Pods(namespace).GetLogs(podName, opts).Stream(ctx)
}

func streamPodLogsWithStream(
	ctx context.Context,
	clientset kubernetes.Interface,
	namespace, podName, containerName, streamSelector string,
	splitStreamsSupported bool,
) (io.ReadCloser, error) {
	opts := &corev1.PodLogOptions{
		Container: containerName,
		Follow:    true,
	}
	return openPodLogsWithStreamFallback(ctx, clientset, namespace, podName, opts, streamSelector, splitStreamsSupported)
}

func readBoundedTailLogLines(r io.Reader, tailLines, maxBytes int64) (string, error) {
	if maxBytes <= 0 {
		maxBytes = maxTaskLogReadBytes
	}
	if tailLines <= 0 {
		tailLines = defaultTaskLogTailLines
	}
	if tailLines > maxTaskLogTailLines {
		tailLines = maxTaskLogTailLines
	}
	br := bufio.NewReaderSize(r, 32*1024)
	ring := make([]string, tailLines)
	var head int64
	var count int64
	var retainedBytes int64

	pushLine := func(line string) {
		if int64(len(line)) > maxBytes {
			line = line[int64(len(line))-maxBytes:]
		}
		if count < tailLines {
			ring[(head+count)%tailLines] = line
			count++
			retainedBytes += int64(len(line))
		} else {
			retainedBytes -= int64(len(ring[head]))
			ring[head] = line
			retainedBytes += int64(len(line))
			head = (head + 1) % tailLines
		}
		for retainedBytes > maxBytes && count > 1 {
			retainedBytes -= int64(len(ring[head]))
			ring[head] = ""
			head = (head + 1) % tailLines
			count--
		}
	}

	cur := tailLineBuffer{maxBytes: maxBytes}
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			cur.write(frag)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if cur.len() > 0 {
			pushLine(cur.takeString())
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if count == 0 {
		return "", nil
	}
	var out strings.Builder
	out.Grow(int(retainedBytes))
	for i := range count {
		out.WriteString(ring[(head+i)%tailLines])
	}
	return out.String(), nil
}

type tailLineBuffer struct {
	buf      []byte
	maxBytes int64
	writePos int64
	full     bool
}

func (b *tailLineBuffer) len() int64 {
	if b.full {
		return int64(len(b.buf))
	}
	return b.writePos
}

func (b *tailLineBuffer) write(src []byte) {
	if len(src) == 0 || b.maxBytes <= 0 {
		return
	}
	if int64(len(src)) >= b.maxBytes {
		tail := src[int64(len(src))-b.maxBytes:]
		if int64(len(b.buf)) < b.maxBytes {
			b.buf = make([]byte, b.maxBytes)
		}
		copy(b.buf, tail)
		b.writePos = 0
		b.full = true
		return
	}
	if !b.full && b.writePos+int64(len(src)) <= b.maxBytes {
		b.buf = append(b.buf[:b.writePos], src...)
		b.writePos += int64(len(src))
		if b.writePos == b.maxBytes {
			b.writePos = 0
			b.full = true
		}
		return
	}
	if int64(len(b.buf)) < b.maxBytes {
		grown := make([]byte, b.maxBytes)
		copy(grown, b.buf[:b.writePos])
		b.buf = grown
	}
	remaining := src
	for len(remaining) > 0 {
		space := b.maxBytes - b.writePos
		n := copy(b.buf[b.writePos:b.writePos+space], remaining)
		b.writePos += int64(n)
		if b.writePos == b.maxBytes {
			b.writePos = 0
			b.full = true
		}
		remaining = remaining[n:]
	}
}

func (b *tailLineBuffer) takeString() string {
	defer func() {
		b.writePos = 0
		b.full = false
		b.buf = b.buf[:0]
	}()
	if !b.full {
		return string(b.buf[:b.writePos])
	}
	var sb strings.Builder
	sb.Grow(len(b.buf))
	sb.Write(b.buf[b.writePos:])
	sb.Write(b.buf[:b.writePos])
	return sb.String()
}

const (
	defaultTaskLogTailLines int64 = 100
	maxTaskLogTailLines     int64 = 10000
)

func parseTaskLogTailLines(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultTaskLogTailLines, nil
	}
	tailLines, err := strconv.ParseInt(raw, 10, 64)
	if errors.Is(err, strconv.ErrRange) && tailLines > 0 {
		err = nil
	}
	if err != nil || tailLines < 1 {
		return 0, fiber.NewError(fiber.StatusBadRequest, "tailLines must be a positive integer")
	}
	return min(tailLines, maxTaskLogTailLines), nil
}

func (h *Handlers) GetTaskResult(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "private, no-store")
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "getTaskResult", namespace, id)
	if err != nil {
		return err
	}
	if !taskMatchesExpectedUID(c, task) {
		return fiber.NewError(fiber.StatusNotFound, "task not found")
	}

	if task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return fiber.NewError(fiber.StatusNotFound, "task has no result")
	}

	data, err := h.resultStore.GetResult(ctx, namespace, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "result not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get result: %v", err))
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	return c.JSON(fiber.Map{
		"result": string(data),
	})
}

func (h *Handlers) GetTaskPlan(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "getTaskPlan", namespace, id)
	if err != nil {
		return err
	}

	if h.planStore == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "plan store not configured")
	}

	plan, planErr := h.planStore.GetPlan(ctx, task.Namespace, task.Name)
	if planErr != nil {
		if errors.Is(planErr, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "no plan found for this task")
		}
		return storageFailure(planErr, fmt.Sprintf("failed to get plan: %v", planErr))
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	return c.JSON(plan)
}

type sessionListCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	Name      string    `json:"name"`
}

func encodeSessionListCursor(position store.SessionPageCursor) string {
	data, _ := json.Marshal(sessionListCursor(position))
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeSessionListCursor(raw string) (*store.SessionPageCursor, error) {
	if raw == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	var cursor sessionListCursor
	if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.Name == "" {
		return nil, errors.New("invalid continue token")
	}
	position := store.SessionPageCursor(cursor)
	return &position, nil
}

func (h *Handlers) ListSessions(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSessions", h.contextTokenAuthorization.SessionReadScopes); err != nil {
		return err
	}
	if err := h.authorizeCoreResourceAction(c, "list", "sessions", namespace, ""); err != nil {
		return err
	}

	pagination, err := ParsePagination(c.Query("limit", ""), c.Query("continue", ""))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	ctx := c.Context()
	sessionCursor, err := decodeSessionListCursor(strings.TrimSpace(c.Query("continue", "")))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	limit := pagination.Limit
	pageLimit := int(MaxLimit)
	if limit <= MaxLimit {
		pageLimit = int(limit)
	}
	ui := GetUserInfo(c)
	items := make([]fiber.Map, 0, pageLimit)
	continueToken := ""
	cursor := sessionCursor
	for len(items) < pageLimit {
		sessions, more, err := h.sessionStore.ListSessionsPage(ctx, namespace, cursor, pageLimit, store.SessionTypeGateway)
		if err != nil {
			return storageFailure(err, fmt.Sprintf("failed to list sessions: %v", err))
		}
		var ahpOwners map[string]*corev1alpha1.Task
		if ahpPerson(ui) {
			names := make([]string, 0, len(sessions))
			for _, s := range sessions {
				names = append(names, s.Name)
			}
			if ahpOwners, err = ahpSessionOwnersIn(ctx, h.client, namespace, names); err != nil {
				return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to look up session owners: %v", err))
			}
		}
		for i, s := range sessions {
			if ahpSessionHiddenBy(ui, s.Name, ahpOwners) {
				continue
			}
			items = append(items, fiber.Map{
				"id":             s.Name,
				apiFieldName:     s.Name,
				toolNamespaceArg: namespace,
				"sessionType":    s.SessionType,
				"messageCount":   s.MessageCount,
				"inputTokens":    s.InputTokens,
				"outputTokens":   s.OutputTokens,
				"activeTask":     s.ActiveTask,
				"createdAt":      s.CreatedAt.Format(time.RFC3339),
				"updatedAt":      s.UpdatedAt.Format(time.RFC3339),
			})
			if len(items) == pageLimit {
				if more || i < len(sessions)-1 {
					continueToken = encodeSessionListCursor(store.SessionPageCursor{CreatedAt: s.CreatedAt, Name: s.Name})
				}
				break
			}
		}
		if !more || len(sessions) == 0 {
			break
		}
		last := sessions[len(sessions)-1]
		cursor = &store.SessionPageCursor{CreatedAt: last.CreatedAt, Name: last.Name}
	}

	response := ListResponse{
		Items:    items,
		Metadata: ListMeta{Continue: continueToken},
	}

	return c.JSON(response)
}

func (h *Handlers) GetSession(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSession", h.contextTokenAuthorization.SessionReadScopes); err != nil {
		return err
	}
	if err := h.authorizeCoreResourceAction(c, "get", "sessions", namespace, id); err != nil {
		return err
	}

	ctx := c.Context()
	sessionType, err := transcriptSessionType(ctx, h.sessionStore, namespace, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "session not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get session type: %v", err))
	}
	if sessionType == store.SessionTypeGateway {
		return fiber.NewError(fiber.StatusNotFound, "session not found")
	}
	session, err := h.sessionStore.GetSession(ctx, namespace, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "session not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get session: %v", err))
	}
	if session.SessionType == store.SessionTypeGateway {
		return fiber.NewError(fiber.StatusNotFound, "session not found")
	}

	executionControl, err := h.getSessionExecutionControl(ctx, namespace, id)
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to get session execution control: %v", err))
	}

	var transcript string
	if len(session.Messages) > 0 {
		lines := make([]string, 0, len(session.Messages))
		for _, msg := range session.Messages {
			b, err := json.Marshal(sessionTranscriptMessage(msg))
			if err != nil {
				continue
			}
			lines = append(lines, string(b))
		}
		transcript = strings.Join(lines, "\n")
	}

	response := fiber.Map{
		apiFieldName:     id,
		toolNamespaceArg: namespace,
		"transcript":     transcript,
		"messageCount":   session.MessageCount,
		"inputTokens":    session.InputTokens,
		"outputTokens":   session.OutputTokens,
		"activeTask":     session.ActiveTask,
		"createdAt":      session.CreatedAt.Format(time.RFC3339),
		"updatedAt":      session.UpdatedAt.Format(time.RFC3339),
	}
	if executionControl != nil {
		response["executionControl"] = executionControl
	}

	return c.JSON(response)
}

func (h *Handlers) getSessionExecutionControl(
	ctx context.Context,
	namespace, sessionName string,
) (fiber.Map, error) {
	reader := h.apiReader
	if reader == nil {
		reader = h.client
	}
	if reader == nil {
		return nil, nil
	}

	control := &corev1alpha1.RuntimeSessionControl{}
	key := client.ObjectKey{
		Namespace: namespace,
		Name:      storekube.RuntimeSessionControlObjectName(sessionName),
	}
	if err := reader.Get(ctx, key, control); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if control.Spec.SessionName != sessionName {
		return nil, fmt.Errorf("control record %s/%s has a mismatched immutable Session name", namespace, control.Name)
	}

	projection := fiber.Map{
		"resourceVersion":         control.ResourceVersion,
		"sessionUID":              control.Spec.SessionUID,
		"runtimePoolRef":          control.Spec.RuntimePoolRef,
		"runtimeProfileDigest":    control.Spec.RuntimeProfileDigest,
		"generation":              control.Status.Generation,
		"lifecycle":               control.Status.Lifecycle,
		"availability":            control.Status.Availability,
		"mutationLeaseGeneration": control.Status.MutationLeaseGeneration,
		"blockedReason":           control.Status.BlockedReason,
		"relatedPromptAttemptID":  control.Status.RelatedPromptAttemptID,
		"relatedPublicationID":    control.Status.RelatedPublicationID,
	}
	if control.Status.Lineage != nil {
		projection["lineage"] = fiber.Map{
			"namespaceUID":    control.Status.Lineage.NamespaceUID,
			"sessionUID":      control.Status.Lineage.SessionUID,
			"contractVersion": control.Status.Lineage.ContractVersion,
			"generation":      control.Status.Lineage.Generation,
			"runtimeIdentity": control.Status.Lineage.RuntimeIdentity,
			"configDigest":    control.Status.Lineage.ConfigDigest,
			"establishedAt":   control.Status.Lineage.EstablishedAt,
		}
	}

	return projection, nil
}

func (h *Handlers) DeleteSession(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "deleteSession", h.contextTokenAuthorization.SessionWriteScopes); err != nil {
		return err
	}
	if err := h.authorizeCoreResourceAction(c, "delete", "sessions", namespace, id); err != nil {
		return err
	}

	ctx := c.Context()
	deleteSession := func(ctx context.Context, namespace, name string) error {
		return h.sessionStore.DeleteSession(ctx, namespace, name, time.Now().UTC())
	}
	if h.sessionManager != nil {
		deleteSession = h.sessionManager.DeleteSession
	}
	if err := deleteSession(ctx, namespace, id); err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrGatewayOwnedSession) {
			return fiber.NewError(fiber.StatusNotFound, "session not found")
		}
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotReady) {
			return fiber.NewError(fiber.StatusConflict, "session has active or unsettled work")
		}
		return storageFailure(err, fmt.Sprintf("failed to delete session: %v", err))
	}

	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handlers) ListTools(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listTools", h.contextTokenAuthorization.ToolReadScopes); err != nil {
		return err
	}
	limit := c.Query("limit", "100")
	continueToken := c.Query("continue", "")

	opts := &client.ListOptions{Namespace: namespace}

	pagination, err := ParsePagination(limit, continueToken)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	opts.Limit = pagination.Limit
	opts.Continue = pagination.Continue

	ctx := c.Context()

	toolItems := make([]fiber.Map, 0)
	if pagination.Continue == "" {
		for _, tool := range builtinToolsList {
			name, _ := tool[apiFieldName].(string)
			allowed, err := contextTokenAllowsToolMetadata(c, h.contextTokenAuthorization, "listTools", name)
			if err != nil {
				return err
			}
			if allowed {
				toolItems = append(toolItems, tool)
			}
		}
	}

	toolsFiltered := false
	var toolRemaining *int64
	crdTools, continueToken, err := collectAuthorizedPages(pagination.Limit, pagination.Continue, func(continueToken string, pageLimit int64) ([]fiber.Map, string, error) {
		toolList := &corev1alpha1.ToolList{}
		pageOpts := *opts
		pageOpts.Continue = continueToken
		pageOpts.Limit = pageLimit
		if err := h.listPage(ctx, toolList, &pageOpts, "tools"); err != nil {
			return nil, "", err
		}
		toolRemaining = toolList.RemainingItemCount
		page := make([]fiber.Map, 0, len(toolList.Items))
		for _, tool := range toolList.Items {
			allowed, err := contextTokenAllowsToolMetadata(c, h.contextTokenAuthorization, "listTools", tool.Name)
			if err != nil {
				return nil, "", err
			}
			if !allowed {
				toolsFiltered = true
				continue
			}
			page = append(page, fiber.Map{
				apiFieldName:        tool.Name,
				toolNamespaceArg:    tool.Namespace,
				"builtin":           false,
				apiFieldDescription: tool.Spec.Description,
				"available":         tool.Status.Available,
				"url":               toolSpecHTTPURL(&tool),
			})
		}
		return page, toolList.Continue, nil
	})
	if err != nil {
		return err
	}
	toolItems = append(toolItems, crdTools...)
	if toolsFiltered {
		toolRemaining = nil
	}
	response := ListResponse{
		Items: toolItems,
		Metadata: ListMeta{
			Continue:           NormalizeListContinue(continueToken),
			RemainingItemCount: toolRemaining,
		},
	}

	return c.JSON(response)
}

func (h *Handlers) GetTool(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getTool", h.contextTokenAuthorization.ToolReadScopes); err != nil {
		return err
	}

	if builtin, ok := builtinToolsMap[name]; ok {
		if err := authorizeContextTokenToolMetadata(c, h.contextTokenAuthorization, "getTool", name); err != nil {
			return err
		}
		return c.JSON(builtin)
	}

	tool := &corev1alpha1.Tool{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, tool); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "tool not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get tool: %v", err))
	}
	if err := authorizeContextTokenToolMetadata(c, h.contextTokenAuthorization, "getTool", tool.Name); err != nil {
		return err
	}

	return c.JSON(tool)
}

func (h *Handlers) ListAgents(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listAgents", h.contextTokenAuthorization.AgentReadScopes); err != nil {
		return err
	}
	limit := c.Query("limit", "100")
	continueToken := c.Query("continue", "")

	opts := &client.ListOptions{Namespace: namespace}

	pagination, err := ParsePagination(limit, continueToken)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	opts.Limit = pagination.Limit
	opts.Continue = pagination.Continue

	ctx := c.Context()
	agentsFiltered := false
	var remainingItemCount *int64
	items, continueToken, err := collectAuthorizedPages(pagination.Limit, pagination.Continue, func(continueToken string, pageLimit int64) ([]corev1alpha1.Agent, string, error) {
		agentList := &corev1alpha1.AgentList{}
		pageOpts := *opts
		pageOpts.Continue = continueToken
		pageOpts.Limit = pageLimit
		if err := h.listPage(ctx, agentList, &pageOpts, "agents"); err != nil {
			return nil, "", err
		}
		remainingItemCount = agentList.RemainingItemCount
		if !h.contextTokenAuthorization.Enabled() {
			return agentList.Items, agentList.Continue, nil
		}
		filtered := agentList.Items[:0]
		for i := range agentList.Items {
			agent := &agentList.Items[i]
			allowed, err := contextTokenAllowsAgentContext(c, h.contextTokenAuthorization, "listAgents", agent.Namespace, agent.Name)
			if err != nil {
				return nil, "", err
			}
			if allowed {
				filtered = append(filtered, *agent)
			}
		}
		if len(filtered) != len(agentList.Items) {
			agentsFiltered = true
		}
		return filtered, agentList.Continue, nil
	})
	if err != nil {
		return err
	}
	if agentsFiltered {
		remainingItemCount = nil
	}

	response := ListResponse{
		Items: items,
		Metadata: ListMeta{
			Continue:           NormalizeListContinue(continueToken),
			RemainingItemCount: remainingItemCount,
		},
	}

	return c.JSON(response)
}

func (h *Handlers) GetAgent(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getAgent", h.contextTokenAuthorization.AgentReadScopes); err != nil {
		return err
	}

	agent := &corev1alpha1.Agent{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, agent); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "agent not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get agent: %v", err))
	}
	if err := authorizeContextTokenAgentContext(c, h.contextTokenAuthorization, "getAgent", agent.Namespace, agent.Name); err != nil {
		return err
	}

	return c.JSON(agent)
}

type AgentSystemPromptResponse struct {
	ConfigMapRef corev1alpha1.ConfigMapKeySelector `json:"configMapRef"`
	Content      string                            `json:"content"`
}

func (h *Handlers) GetAgentSystemPrompt(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getAgentSystemPrompt", h.contextTokenAuthorization.AgentReadScopes); err != nil {
		return err
	}

	agent := &corev1alpha1.Agent{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, agent); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "agent not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get agent: %v", err))
	}
	if err := authorizeContextTokenAgentContext(c, h.contextTokenAuthorization, "getAgentSystemPrompt", agent.Namespace, agent.Name); err != nil {
		return err
	}
	if agent.Spec.SystemPrompt == nil || agent.Spec.SystemPrompt.ConfigMapRef == nil {
		return fiber.NewError(fiber.StatusNotFound, "agent has no ConfigMap system prompt")
	}
	ref := *agent.Spec.SystemPrompt.ConfigMapRef
	if err := h.authorizeContextTokenPolicyConfigMapName(c, "getAgentSystemPrompt", agent.Namespace, ref.Name); err != nil {
		return err
	}
	if err := authorizeKubernetesResourceAction(ctx, h.clientset, GetUserInfo(c),
		agent.Namespace, "get", "", "configmaps", ref.Name); err != nil {
		return err
	}

	configMap := &corev1.ConfigMap{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: agent.Namespace}, configMap); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "system prompt ConfigMap not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get system prompt ConfigMap: %v", err))
	}
	content, ok := configMap.Data[ref.Key]
	if !ok {
		return fiber.NewError(fiber.StatusNotFound, "key not found in system prompt ConfigMap")
	}
	return c.JSON(AgentSystemPromptResponse{ConfigMapRef: ref, Content: content})
}

func (h *Handlers) CreateAgent(c fiber.Ctx) error {
	var req CreateAgentRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}

	name := req.Name
	if name == "" {
		name = req.Metadata.Name
	}
	if name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "name is required")
	}

	explicitNS := req.Namespace
	if explicitNS == "" {
		explicitNS = req.Metadata.Namespace
	}
	namespace, err := h.resolveNamespace(c, explicitNS)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "createAgent", h.contextTokenAuthorization.AgentWriteScopes); err != nil {
		return err
	}

	if err := validateAgentSpec(req.Spec); err != nil {
		return err
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: objectMetaFromRequest(name, namespace, req.Metadata),
		Spec:       req.Spec,
	}
	if err := executionmode.DefaultBuiltInAgentContract(agent, h.executionMode); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if err := agentcontext.ValidateAgentWrite(agent); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if err := authorizeContextTokenAgentContext(c, h.contextTokenAuthorization, "createAgent", agent.Namespace, agent.Name); err != nil {
		return err
	}
	if err := authorizeContextTokenAgentSpec(c.Context(), h.uncachedReader(), contextTokenFromUserInfo(GetUserInfo(c)), h.contextTokenAuthorization, "createAgent", agent); err != nil {
		return err
	}
	if err := authorizeAgentIdentityBind(c.Context(), h.clientset, GetUserInfo(c), agent, nil); err != nil {
		return err
	}
	if err := authorizeAgentProviderRefsUse(c.Context(), h.clientset, GetUserInfo(c), agent, nil); err != nil {
		return err
	}

	ctx := c.Context()
	if err := h.client.Create(ctx, agent); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fiber.NewError(fiber.StatusConflict, "agent already exists")
		}
		if invalid := invalidObjectError("agent", err); invalid != nil {
			return invalid
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to create agent: %v", err))
	}

	return c.Status(fiber.StatusCreated).JSON(agent)
}

func (h *Handlers) UpdateAgent(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "updateAgent", h.contextTokenAuthorization.AgentWriteScopes); err != nil {
		return err
	}

	var req UpdateAgentRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
	}
	if err := validateAgentSpec(req.Spec); err != nil {
		return err
	}

	return h.updateAgentSpec(c, namespace, req.Spec, nil)
}

func (h *Handlers) updateAgentSpec(c fiber.Ctx, namespace string, spec corev1alpha1.AgentSpec, expected *UpdateAgentSpecRequest) error {
	name := c.Params(apiFieldName)
	ctx := c.Context()
	token := contextTokenFromUserInfo(GetUserInfo(c))
	var reader client.Reader = h.client
	if expected != nil {
		reader = h.uncachedReader()
	}

	var agent *corev1alpha1.Agent
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &corev1alpha1.Agent{}
		if err := reader.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, current); err != nil {
			return err
		}
		if err := authorizeContextTokenAgentContext(c, h.contextTokenAuthorization, "updateAgent", current.Namespace, current.Name); err != nil {
			return err
		}

		if expected != nil && (string(current.UID) != expected.ExpectedUID || current.Generation != expected.ExpectedGeneration) {
			return fiber.NewError(fiber.StatusConflict, "agent UID or generation does not match")
		}
		patchBase := current.DeepCopy()
		current.Spec = spec
		if err := executionmode.DefaultBuiltInAgentContract(current, h.executionMode); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err := agentcontext.ValidateAgentWrite(current); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err := authorizeContextTokenAgentSpec(ctx, h.uncachedReader(), token, h.contextTokenAuthorization, "updateAgent", current); err != nil {
			return err
		}
		if err := authorizeAgentIdentityBind(ctx, h.clientset, GetUserInfo(c), current, patchBase); err != nil {
			return err
		}
		if err := authorizeAgentProviderRefsUse(ctx, h.clientset, GetUserInfo(c), current, patchBase); err != nil {
			return err
		}
		if err := h.client.Patch(ctx, current, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		agent = current
		return nil
	})
	if err != nil {
		if _, ok := errors.AsType[*fiber.Error](err); ok {
			return err
		}
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "agent not found")
		}
		if apierrors.IsConflict(err) {
			return fiber.NewError(fiber.StatusConflict, "agent was modified concurrently")
		}
		if invalid := invalidObjectError("agent", err); invalid != nil {
			return invalid
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to update agent: %v", err))
	}

	return c.JSON(agent)
}

func (h *Handlers) DeleteAgent(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "deleteAgent", h.contextTokenAuthorization.AgentWriteScopes); err != nil {
		return err
	}

	agent := &corev1alpha1.Agent{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, agent); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "agent not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get agent: %v", err))
	}
	if err := authorizeContextTokenAgentContext(c, h.contextTokenAuthorization, "deleteAgent", agent.Namespace, agent.Name); err != nil {
		return err
	}

	if err := h.client.Delete(ctx, agent); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to delete agent: %v", err))
	}

	return c.SendStatus(fiber.StatusNoContent)
}

type CreateSkillRequest struct {
	Name      string                 `json:"name"`
	Namespace string                 `json:"namespace"`
	Metadata  MetadataRequest        `json:"metadata"`
	Spec      corev1alpha1.SkillSpec `json:"spec"`
}

type UpdateSkillRequest struct {
	Spec corev1alpha1.SkillSpec `json:"spec"`
}

func (h *Handlers) ListSkills(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSkills", h.contextTokenAuthorization.SkillReadScopes); err != nil {
		return err
	}
	limit := c.Query("limit", "100")
	continueToken := c.Query("continue", "")

	opts := &client.ListOptions{Namespace: namespace}

	pagination, err := ParsePagination(limit, continueToken)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	opts.Limit = pagination.Limit
	opts.Continue = pagination.Continue

	skillList := &corev1alpha1.SkillList{}
	ctx := c.Context()
	if err := h.listPage(ctx, skillList, opts, "skills"); err != nil {
		return err
	}

	skills := make([]fiber.Map, 0, len(skillList.Items))
	for _, skill := range skillList.Items {
		skills = append(skills, fiber.Map{
			apiFieldName:        skill.Name,
			toolNamespaceArg:    skill.Namespace,
			"displayName":       skill.Spec.DisplayName,
			apiFieldDescription: skill.Spec.Description,
			"version":           skill.Spec.Version,
			"author":            skill.Spec.Author,
			"tags":              skill.Spec.Tags,
			"phase":             skill.Status.Phase,
		})
	}

	response := ListResponse{
		Items: skills,
		Metadata: ListMeta{
			Continue:           NormalizeListContinue(skillList.Continue),
			RemainingItemCount: skillList.RemainingItemCount,
		},
	}

	return c.JSON(response)
}

func (h *Handlers) GetSkill(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSkill", h.contextTokenAuthorization.SkillReadScopes); err != nil {
		return err
	}

	skill := &corev1alpha1.Skill{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, skill); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "skill not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get skill: %v", err))
	}

	return c.JSON(skill)
}

func (h *Handlers) GetSkillContent(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "getSkillContent", h.contextTokenAuthorization.SkillReadScopes); err != nil {
		return err
	}

	skill := &corev1alpha1.Skill{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, skill); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "skill not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get skill: %v", err))
	}

	c.Set("Content-Type", "text/markdown")
	return c.SendString(skill.Spec.Content.Inline)
}

func (h *Handlers) CreateSkill(c fiber.Ctx) error {
	var req CreateSkillRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}

	name := req.Name
	if name == "" {
		name = req.Metadata.Name
	}
	if name == "" {
		return fiber.NewError(fiber.StatusBadRequest, "name is required")
	}

	explicitNS := req.Namespace
	if explicitNS == "" {
		explicitNS = req.Metadata.Namespace
	}
	namespace, err := h.resolveNamespace(c, explicitNS)
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "createSkill", h.contextTokenAuthorization.SkillWriteScopes); err != nil {
		return err
	}

	skill := &corev1alpha1.Skill{
		ObjectMeta: objectMetaFromRequest(name, namespace, req.Metadata),
		Spec:       req.Spec,
	}

	ctx := c.Context()
	if err := h.client.Create(ctx, skill); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fiber.NewError(fiber.StatusConflict, "skill already exists")
		}
		if invalid := invalidObjectError("skill", err); invalid != nil {
			return invalid
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to create skill: %v", err))
	}

	return c.Status(fiber.StatusCreated).JSON(skill)
}

func (h *Handlers) UpdateSkill(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "updateSkill", h.contextTokenAuthorization.SkillWriteScopes); err != nil {
		return err
	}

	skill := &corev1alpha1.Skill{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, skill); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "skill not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get skill: %v", err))
	}

	var req UpdateSkillRequest
	if err := c.Bind().JSON(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}

	skill.Spec = req.Spec
	if err := h.client.Update(ctx, skill); err != nil {
		if invalid := invalidObjectError("skill", err); invalid != nil {
			return invalid
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to update skill: %v", err))
	}

	return c.JSON(skill)
}

func (h *Handlers) DeleteSkill(c fiber.Ctx) error {
	name := c.Params(apiFieldName)
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "deleteSkill", h.contextTokenAuthorization.SkillWriteScopes); err != nil {
		return err
	}

	skill := &corev1alpha1.Skill{}
	ctx := c.Context()
	if err := h.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, skill); err != nil {
		if apierrors.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "skill not found")
		}
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to get skill: %v", err))
	}

	if err := h.client.Delete(ctx, skill); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to delete skill: %v", err))
	}

	return c.SendStatus(fiber.StatusNoContent)
}

type SecretNameResponse struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Type      string `json:"type"`
}

func (h *Handlers) ListSecretNames(c fiber.Ctx) error {
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenAction(c, "listSecrets", h.contextTokenAuthorization.SecretReadScopes()); err != nil {
		return err
	}

	secretList := &corev1.SecretList{}
	ctx := c.Context()
	opts := &client.ListOptions{Namespace: namespace}
	if err := h.client.List(ctx, secretList, opts); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to list secrets: %v", err))
	}

	names := make([]SecretNameResponse, 0, len(secretList.Items))
	for _, s := range secretList.Items {
		if s.Type == corev1.SecretTypeServiceAccountToken || s.Type == "kubernetes.io/service-account-token" {
			continue
		}
		names = append(names, SecretNameResponse{
			Name:      s.Name,
			Namespace: s.Namespace,
			Type:      string(s.Type),
		})
	}

	return c.JSON(fiber.Map{apiFieldItems: names})
}

func StreamPodLogs(ctx context.Context, clientset kubernetes.Interface, namespace, podName, containerName string) (io.ReadCloser, error) {
	opts := &corev1.PodLogOptions{
		Container: containerName,
		Follow:    true,
	}

	req := clientset.CoreV1().Pods(namespace).GetLogs(podName, opts)
	return req.Stream(ctx)
}

func parseDuration(s string) (*metav1.Duration, error) {
	duration, err := time.ParseDuration(s)
	if err != nil {
		return nil, err
	}
	return &metav1.Duration{Duration: duration}, nil
}

func (h *Handlers) GetTaskChildren(c fiber.Ctx) error {
	taskName := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	if err := h.authorizeContextTokenTaskRead(c, "getTaskChildren", namespace, taskName); err != nil {
		return err
	}

	ctx := c.Context()
	if _, err := h.taskAccess().loadReadableForContextToken(c, "getTaskChildren", namespace, taskName); err != nil {
		return err
	}

	var taskList corev1alpha1.TaskList
	if err := h.client.List(ctx, &taskList,
		client.InNamespace(namespace),
		client.MatchingLabels{labels.LabelParentTask: labels.SelectorValue(taskName)},
	); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to list child tasks: %v", err))
	}
	filtered := taskList.Items[:0]
	gatewayAuthorizations := map[gatewayTaskAuthorizationKey]bool{}
	for i := range taskList.Items {
		child := &taskList.Items[i]
		allowed := true
		if h.contextTokenAuthorization.Enabled() {
			allowed, err = h.contextTokenAllowsLoadedTaskWithIdentity(c, "getTaskChildren", child, false)
			if err != nil {
				return err
			}
		}
		if allowed {
			allowed, err = h.taskAccess().gatewayTaskReadableCached(c, "getTaskChildren", child, gatewayAuthorizations)
			if err != nil {
				return err
			}
		}
		if allowed {
			filtered = append(filtered, *child)
		}
	}
	taskList.Items = filtered

	return c.JSON(ListResponse{
		Items:    taskList.Items,
		Metadata: ListMeta{},
	})
}

func (h *Handlers) ListTaskArtifacts(c fiber.Ctx) error {
	id := c.Params("id")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "listTaskArtifacts", namespace, id)
	if err != nil {
		return err
	}

	if h.artifactStore == nil {
		return c.JSON(fiber.Map{"artifacts": []any{}})
	}

	artifacts, err := h.artifactStore.ListArtifacts(ctx, store.ArtifactOwner{Namespace: namespace, TaskName: id, TaskUID: string(task.UID)})
	if err != nil {
		return storageFailure(err, fmt.Sprintf("failed to list artifacts: %v", err))
	}

	if artifacts == nil {
		artifacts = []store.ArtifactMetadata{}
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	return c.JSON(fiber.Map{"artifacts": artifacts})
}

func (h *Handlers) DownloadTaskArtifact(c fiber.Ctx) error {
	id := c.Params("id")
	filename := c.Params("filename")
	namespace, err := h.resolveNamespace(c, c.Query(toolNamespaceArg, ""))
	if err != nil {
		return err
	}
	ctx := c.Context()
	task, err := h.taskAccess().loadReadable(c, "downloadTaskArtifact", namespace, id)
	if err != nil {
		return err
	}

	if h.artifactStore == nil {
		return fiber.NewError(fiber.StatusNotFound, "artifact store not configured")
	}

	data, contentType, err := h.artifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: namespace, TaskName: id, TaskUID: string(task.UID)}, Filename: filename})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "artifact not found")
		}
		return storageFailure(err, fmt.Sprintf("failed to get artifact: %v", err))
	}
	if err := h.taskAccess().confirmCurrent(c, task); err != nil {
		return err
	}

	safeFilename := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r == '\r' || r == '\n' {
			return '_'
		}
		return r
	}, filename)
	c.Set("Content-Type", contentType)
	c.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeFilename))
	return c.Send(data)
}

func (s *Server) handleAuthValidate(c fiber.Ctx) error {
	return c.JSON(fiber.Map{"authenticated": true})
}

func validateAgentSpec(spec corev1alpha1.AgentSpec) error {
	if spec.TTLAfterLastTask != nil && spec.TTLAfterLastTask.Duration < 0 {
		return fiber.NewError(fiber.StatusBadRequest, "spec.ttlAfterLastTask must not be negative")
	}
	return nil
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package workerenv

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	TaskName       = "ORKA_TASK_NAME"
	TaskNamespace  = "ORKA_TASK_NAMESPACE"
	ResultEndpoint = "ORKA_RESULT_ENDPOINT"
	ResultStdout   = "ORKA_RESULT_STDOUT"
	ControllerURL  = "ORKA_CONTROLLER_URL"
	Command        = "ORKA_COMMAND"
	AgentName      = "ORKA_AGENT_NAME"

	PriorTask           = "ORKA_PRIOR_TASK"
	PriorTaskNamespace  = "ORKA_PRIOR_TASK_NAMESPACE"
	PriorTaskDiffSHA256 = "ORKA_PRIOR_TASK_DIFF_SHA256"
	ParentTask          = "ORKA_PARENT_TASK"

	TransactionID                              = "ORKA_TRANSACTION_ID"
	TransactionProfile                         = "ORKA_TRANSACTION_PROFILE"
	TransactionIssuer                          = "ORKA_TRANSACTION_ISSUER"
	TransactionSubject                         = "ORKA_TRANSACTION_SUBJECT"
	TransactionRequestingWorkload              = "ORKA_TRANSACTION_REQUESTING_WORKLOAD"
	TransactionScope                           = "ORKA_TRANSACTION_SCOPE"
	TransactionScopes                          = "ORKA_TRANSACTION_SCOPES"
	TransactionContextDigest                   = "ORKA_TRANSACTION_CONTEXT_DIGEST"
	TransactionRequesterContextDigest          = "ORKA_TRANSACTION_REQUESTER_CONTEXT_DIGEST"
	TransactionCredentialSecret                = "ORKA_TRANSACTION_CREDENTIAL_SECRET"
	TransactionCredentialReadScopes            = "ORKA_TRANSACTION_CREDENTIAL_READ_SCOPES"
	TransactionCredentialAuthorizationEnforced = "ORKA_TRANSACTION_CREDENTIAL_AUTHORIZATION_ENFORCED"
	TransactionTokenFile                       = "ORKA_TRANSACTION_TOKEN_FILE"
	ContextTokenTTSEndpoint                    = "ORKA_CONTEXT_TOKEN_TTS_ENDPOINT"
	ContextTokenTTSAudience                    = "ORKA_CONTEXT_TOKEN_TTS_AUDIENCE"
	ContextTokenTTSTimeout                     = "ORKA_CONTEXT_TOKEN_TTS_TIMEOUT"
	ContextTokenTTSTokenSource                 = "ORKA_CONTEXT_TOKEN_TTS_TOKEN_SOURCE"
	ContextTokenSubjectTokenFile               = "ORKA_CONTEXT_TOKEN_SUBJECT_TOKEN_FILE"
	ContextTokenSubjectTokenType               = "ORKA_CONTEXT_TOKEN_SUBJECT_TOKEN_TYPE"
	ContextTokenOutboundScope                  = "ORKA_CONTEXT_TOKEN_OUTBOUND_SCOPE"
	ContextTokenChildScope                     = "ORKA_CONTEXT_TOKEN_CHILD_SCOPE"
	ContextTokenChildTokenTTL                  = "ORKA_CONTEXT_TOKEN_CHILD_TOKEN_TTL"
	ContextTokenToolTokenTTL                   = "ORKA_CONTEXT_TOKEN_TOOL_TOKEN_TTL"
	OutboundAccessTrustedGatewayServices       = "ORKA_OUTBOUND_ACCESS_TRUSTED_GATEWAY_SERVICES"
	OutboundAccessTrustedTokenEndpointServices = "ORKA_OUTBOUND_ACCESS_TRUSTED_TOKEN_ENDPOINT_SERVICES"
	AllowPrivateToolEndpoints                  = "ORKA_ALLOW_PRIVATE_TOOL_ENDPOINTS"

	AIProvider              = "ORKA_AI_PROVIDER"
	AIModel                 = "ORKA_AI_MODEL"
	AITemperature           = "ORKA_AI_TEMPERATURE"
	AIMaxTokens             = "ORKA_AI_MAX_TOKENS"
	AIPrompt                = "ORKA_AI_PROMPT"
	AISystemPrompt          = "ORKA_AI_SYSTEM_PROMPT"
	AIBaseURL               = "ORKA_AI_BASE_URL"
	AIAzureAPIVersion       = "ORKA_AI_AZURE_API_VERSION"
	AIAzureDeploymentName   = "ORKA_AI_AZURE_DEPLOYMENT_NAME"
	AITools                 = "ORKA_AI_TOOLS"
	AIDeprecatedMemoryTools = "ORKA_AI_DEPRECATED_MEMORY_TOOLS"
	GatewayReplyEnabled     = "ORKA_GATEWAY_REPLY_ENABLED"
	AIFallbackCount         = "ORKA_AI_FALLBACK_COUNT"
	AIFallbackEnvPrefix     = "ORKA_AI_FALLBACK_"
	ControllerMode          = "ORKA_CONTROLLER_MODE"

	EnableTelemetry = "ORKA_ENABLE_TELEMETRY"
	TraceParent     = "ORKA_TRACEPARENT"
	TraceState      = "ORKA_TRACESTATE"
	TraceBaggage    = "ORKA_BAGGAGE"

	CoordinationEnabled       = "ORKA_COORDINATION_ENABLED"
	CoordinationMaxDepth      = "ORKA_COORDINATION_MAX_DEPTH"
	CoordinationMaxChildren   = "ORKA_COORDINATION_MAX_CHILDREN"
	CoordinationAllowedAgents = "ORKA_COORDINATION_ALLOWED_AGENTS"
	CoordinationDepth         = "ORKA_COORDINATION_DEPTH"
	AutonomousMode            = "ORKA_AUTONOMOUS_MODE"
	AutonomousIteration       = "ORKA_AUTONOMOUS_ITERATION"
	AutonomousMaxIterations   = "ORKA_AUTONOMOUS_MAX_ITERATIONS"
	TaskUID                   = "ORKA_TASK_UID"
	ApprovalRequiredTools     = "ORKA_APPROVAL_REQUIRED_TOOLS"
	ConnectorToolDigests      = "ORKA_CONNECTOR_TOOL_DIGESTS"
	ConnectionBindings        = "ORKA_CONNECTION_BINDINGS"
	ResolvedApprovals         = "ORKA_RESOLVED_APPROVALS"

	SessionName           = "ORKA_SESSION_NAME"
	SessionPromptIncluded = "ORKA_SESSION_PROMPT_INCLUDED"
	AnthropicBaseURL      = "ANTHROPIC_BASE_URL"
	OpenAIBaseURL         = "OPENAI_BASE_URL"
	AnthropicAPIKey       = "ANTHROPIC_API_KEY"
	OpenAIAPIKey          = "OPENAI_API_KEY"
	CodexAPIKey           = "CODEX_API_KEY"
	GitHubToken           = "GITHUB_TOKEN"
	GitToken              = "GIT_TOKEN"
	GitAskpass            = "GIT_ASKPASS"
	GitUsername           = "GIT_USERNAME"

	SearchAPIKey = "SEARCH_API_KEY"
	SearchAPIURL = "SEARCH_API_URL"

	PodNamespace = "POD_NAMESPACE"
	Namespace    = "NAMESPACE"

	CodeExecEnvPrefix               = "ORKA_CODE_EXEC_"
	CodeExecBackend                 = "ORKA_CODE_EXEC_BACKEND"
	CodeExecLocalCPUSeconds         = "ORKA_CODE_EXEC_LOCAL_CPU_SECONDS"
	CodeExecLocalMemoryKB           = "ORKA_CODE_EXEC_LOCAL_MEMORY_KB"
	CodeExecLocalMaxProcesses       = "ORKA_CODE_EXEC_LOCAL_MAX_PROCESSES"
	CodeExecKubernetesImage         = "ORKA_CODE_EXEC_K8S_IMAGE"
	CodeExecKubernetesPythonImage   = "ORKA_CODE_EXEC_K8S_PYTHON_IMAGE"
	CodeExecKubernetesNodeImage     = "ORKA_CODE_EXEC_K8S_NODE_IMAGE"
	CodeExecKubernetesBashImage     = "ORKA_CODE_EXEC_K8S_BASH_IMAGE"
	CodeExecKubernetesCPURequest    = "ORKA_CODE_EXEC_K8S_CPU_REQUEST"
	CodeExecKubernetesCPULimit      = "ORKA_CODE_EXEC_K8S_CPU_LIMIT"
	CodeExecKubernetesMemoryRequest = "ORKA_CODE_EXEC_K8S_MEMORY_REQUEST"
	CodeExecKubernetesMemoryLimit   = "ORKA_CODE_EXEC_K8S_MEMORY_LIMIT"
	CodeExecKubernetesNetworkPolicy = "ORKA_CODE_EXEC_K8S_NETWORK_POLICY"
	CodeExecKubernetesRuntimeClass  = "ORKA_CODE_EXEC_K8S_RUNTIME_CLASS_NAME"
	CodeExecKubernetesAppArmor      = "ORKA_CODE_EXEC_K8S_APPARMOR_PROFILE"
	CodeExecKubernetesHostUsers     = "ORKA_CODE_EXEC_K8S_HOST_USERS"
	CodeExecKubernetesSuppStrict    = "ORKA_CODE_EXEC_K8S_SUPPLEMENTAL_GROUPS_STRICT"

	CodeExecKubernetesDefaultCPURequest    = "50m"
	CodeExecKubernetesDefaultCPULimit      = "500m"
	CodeExecKubernetesDefaultMemoryRequest = "64Mi"
	CodeExecKubernetesDefaultMemoryLimit   = "256Mi"
	OrkaNamespace                          = "ORKA_NAMESPACE"

	GitRepo              = "ORKA_GIT_REPO"
	GitBranch            = "ORKA_GIT_BRANCH"
	GitRef               = "ORKA_GIT_REF"
	GitRefShallow        = "ORKA_GIT_REF_SHALLOW"
	WorkspaceSubpath     = "ORKA_WORKSPACE_SUBPATH"
	ForkRepo             = "ORKA_FORK_REPO"
	PRBaseBranch         = "ORKA_PR_BASE_BRANCH"
	PRBaseRepo           = "ORKA_PR_BASE_REPO"
	PRBaseSHA            = "ORKA_PR_BASE_SHA"
	PushBranch           = "ORKA_PUSH_BRANCH"
	RequirePushBranch    = "ORKA_REQUIRE_PUSH_BRANCH"
	AllowEmptyPushBranch = "ORKA_ALLOW_EMPTY_PUSH_BRANCH"
	WorkDir              = "ORKA_WORK_DIR"
	SkillsDir            = "ORKA_SKILLS_DIR"

	WorkspaceBootstrapToken = "ORKA_WORKSPACE_BOOTSTRAP_TOKEN"

	GitConfigCount  = "GIT_CONFIG_COUNT"
	GitConfigKey0   = "GIT_CONFIG_KEY_0"
	GitConfigValue0 = "GIT_CONFIG_VALUE_0"

	MemoryContextEnabled    = "ORKA_MEMORY_CONTEXT_ENABLED"
	MemoryContextLimit      = "ORKA_MEMORY_CONTEXT_LIMIT"
	MemoryContextMaxChars   = "ORKA_MEMORY_CONTEXT_MAX_CHARS"
	ServiceAccountToken     = "ORKA_SA_TOKEN"
	ServiceAccountTokenPath = "ORKA_SA_TOKEN_PATH"

	MemoryConsolidationMode = "ORKA_MEMORY_CONSOLIDATION_MODE"

	ServiceAccountTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"

	ResultStdoutPrefix = "ORKA_RESULT_B64:"

	RepositoryValidationUnavailableExitCode = 125

	RepositoryValidationMaxProcesses = 512

	RepositoryValidationMaxCommandBytes = 8192

	RepositoryValidationMaxOutputTailBytes = 4096

	RepositoryValidationOutputTailFlag  = "--output-tail-bytes"
	VerificationCompactGoTestOutputFlag = "--compact-go-test-output"
)

const trueString = "true"

func Env(name, value string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, Value: value}
}

func AppendIfSet(envVars []corev1.EnvVar, name, value string) []corev1.EnvVar {
	if value == "" {
		return envVars
	}
	return append(envVars, Env(name, value))
}

func IsTrue(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), trueString)
}

func SplitCSV(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func ReadTokenFile(path, description string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("%s file path is empty", description)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read %s file: %w", description, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("%s file %q is empty", description, path)
	}
	return token, nil
}

func ReadTokenFileEnv(envName, description string) (string, bool, error) {
	path := strings.TrimSpace(os.Getenv(envName))
	if path == "" {
		return "", false, nil
	}
	token, err := ReadTokenFile(path, description)
	return token, true, err
}

func RequireTokenFileEnv(envName, description string) (string, error) {
	token, ok, err := ReadTokenFileEnv(envName, description)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%s is required", envName)
	}
	return token, nil
}

func JoinCSV(values []string) string {
	return strings.Join(values, ",")
}

type BaseEnv struct {
	TaskName           string
	TaskNamespace      string
	TaskUID            string
	ResultEndpoint     string
	ControllerURL      string
	AgentName          string
	TransactionID      string
	TransactionProfile string
}

func (e BaseEnv) EnvVars() []corev1.EnvVar {
	envVars := []corev1.EnvVar{
		Env(TaskName, e.TaskName),
		Env(TaskNamespace, e.TaskNamespace),
		Env(ResultEndpoint, e.ResultEndpoint),
		Env(ControllerURL, e.ControllerURL),
	}
	envVars = AppendIfSet(envVars, TaskUID, e.TaskUID)
	envVars = AppendIfSet(envVars, AgentName, e.AgentName)
	envVars = AppendIfSet(envVars, TransactionID, e.TransactionID)
	envVars = AppendIfSet(envVars, TransactionProfile, e.TransactionProfile)
	return envVars
}

func ParseBaseEnv(getenv func(string) string) BaseEnv {
	return BaseEnv{
		TaskName:           getenv(TaskName),
		TaskNamespace:      getenv(TaskNamespace),
		TaskUID:            getenv(TaskUID),
		ResultEndpoint:     getenv(ResultEndpoint),
		ControllerURL:      getenv(ControllerURL),
		AgentName:          getenv(AgentName),
		TransactionID:      getenv(TransactionID),
		TransactionProfile: getenv(TransactionProfile),
	}
}

func TransactionLogFields(transactionID, profile string) string {
	fields := []string{}
	if transactionID != "" {
		fields = append(fields, "transactionID="+strconv.Quote(transactionID))
	}
	if profile != "" {
		fields = append(fields, "contextTokenProfile="+strconv.Quote(profile))
	}
	if len(fields) == 0 {
		return ""
	}
	return " " + strings.Join(fields, " ")
}

type FallbackProviderEnv struct {
	Provider            string
	APIKey              string
	Model               string
	BaseURL             string
	AzureAPIVersion     string
	AzureDeploymentName string
}

func FallbackPrefix(i int) string {
	return fmt.Sprintf("%s%d", AIFallbackEnvPrefix, i)
}

func FallbackProviderKey(i int) string        { return FallbackPrefix(i) + "_PROVIDER" }
func FallbackAPIKeyKey(i int) string          { return FallbackPrefix(i) + "_API_KEY" }
func FallbackModelKey(i int) string           { return FallbackPrefix(i) + "_MODEL" }
func FallbackBaseURLKey(i int) string         { return FallbackPrefix(i) + "_BASE_URL" }
func FallbackAzureAPIVersionKey(i int) string { return FallbackPrefix(i) + "_AZURE_API_VERSION" }
func FallbackAzureDeploymentNameKey(i int) string {
	return FallbackPrefix(i) + "_AZURE_DEPLOYMENT_NAME"
}

func (e FallbackProviderEnv) EnvVars(i int) []corev1.EnvVar {
	envVars := []corev1.EnvVar{
		Env(FallbackProviderKey(i), e.Provider),
		Env(FallbackModelKey(i), e.Model),
	}
	envVars = AppendIfSet(envVars, FallbackBaseURLKey(i), e.BaseURL)
	envVars = AppendIfSet(envVars, FallbackAzureAPIVersionKey(i), e.AzureAPIVersion)
	envVars = AppendIfSet(envVars, FallbackAzureDeploymentNameKey(i), e.AzureDeploymentName)
	if e.APIKey != "" {
		envVars = append(envVars, Env(FallbackAPIKeyKey(i), e.APIKey))
	}
	return envVars
}

func ParseFallbackProviderEnv(getenv func(string) string, i int) FallbackProviderEnv {
	return FallbackProviderEnv{
		Provider:            getenv(FallbackProviderKey(i)),
		APIKey:              getenv(FallbackAPIKeyKey(i)),
		Model:               getenv(FallbackModelKey(i)),
		BaseURL:             getenv(FallbackBaseURLKey(i)),
		AzureAPIVersion:     getenv(FallbackAzureAPIVersionKey(i)),
		AzureDeploymentName: getenv(FallbackAzureDeploymentNameKey(i)),
	}
}

func ParseFallbacks(getenv func(string) string) []FallbackProviderEnv {
	countStr := strings.TrimSpace(getenv(AIFallbackCount))
	if countStr == "" {
		return nil
	}
	count, err := strconv.Atoi(countStr)
	if err != nil || count <= 0 {
		return nil
	}
	fallbacks := make([]FallbackProviderEnv, 0, count)
	for i := range count {
		fallbacks = append(fallbacks, ParseFallbackProviderEnv(getenv, i))
	}
	return fallbacks
}

type AIWorkerEnv struct {
	BaseEnv
	Provider                         string
	Model                            string
	Temperature                      string
	MaxTokens                        string
	Prompt                           string
	SystemPrompt                     string
	BaseURL                          string
	AzureAPIVersion                  string
	AzureDeploymentName              string
	Tools                            []string
	DeprecatedMemoryTools            []string
	GatewayReplyEnabled              bool
	Fallbacks                        []FallbackProviderEnv
	EnforceTransactionCredentialAuth bool
	TransactionCredentialReadScopes  []string
	EnableTelemetry                  bool
	TraceParent                      string
	TraceState                       string
	TraceBaggage                     string
	ControllerMode                   string
}

func (e AIWorkerEnv) EnvVars() []corev1.EnvVar {
	envVars := make([]corev1.EnvVar, 0, 8+len(e.Fallbacks)*4)
	if e.BaseEnv != (BaseEnv{}) {
		envVars = append(envVars, e.BaseEnv.EnvVars()...)
	}
	envVars = append(envVars,
		Env(AIProvider, e.Provider),
		Env(AIModel, e.Model),
		Env(AITemperature, e.Temperature),
		Env(AIMaxTokens, e.MaxTokens),
		Env(AIPrompt, e.Prompt),
		Env(AISystemPrompt, e.SystemPrompt),
	)
	envVars = AppendIfSet(envVars, AIBaseURL, e.BaseURL)
	envVars = AppendIfSet(envVars, AIAzureAPIVersion, e.AzureAPIVersion)
	envVars = AppendIfSet(envVars, AIAzureDeploymentName, e.AzureDeploymentName)
	if e.GatewayReplyEnabled {
		envVars = append(envVars, Env(GatewayReplyEnabled, "true"))
	}
	if len(e.Tools) > 0 {
		envVars = append(envVars, Env(AITools, JoinCSV(e.Tools)))
	}
	if len(e.DeprecatedMemoryTools) > 0 {
		envVars = append(envVars, Env(AIDeprecatedMemoryTools, JoinCSV(e.DeprecatedMemoryTools)))
	}
	if e.EnforceTransactionCredentialAuth {
		envVars = append(envVars, Env(TransactionCredentialAuthorizationEnforced, "true"))
	}
	if len(e.TransactionCredentialReadScopes) > 0 {
		envVars = append(envVars, Env(TransactionCredentialReadScopes, JoinCSV(e.TransactionCredentialReadScopes)))
	}
	if e.EnableTelemetry {
		envVars = append(envVars, Env(EnableTelemetry, "true"))
	}
	envVars = AppendIfSet(envVars, TraceParent, e.TraceParent)
	envVars = AppendIfSet(envVars, TraceState, e.TraceState)
	envVars = AppendIfSet(envVars, TraceBaggage, e.TraceBaggage)
	envVars = AppendIfSet(envVars, ControllerMode, e.ControllerMode)
	if len(e.Fallbacks) > 0 {
		envVars = append(envVars, Env(AIFallbackCount, strconv.Itoa(len(e.Fallbacks))))
		for i, fallback := range e.Fallbacks {
			envVars = append(envVars, fallback.EnvVars(i)...)
		}
	}
	return envVars
}

func ParseAIWorkerEnv(getenv func(string) string) AIWorkerEnv {
	return AIWorkerEnv{
		BaseEnv:                          ParseBaseEnv(getenv),
		Provider:                         getenv(AIProvider),
		Model:                            getenv(AIModel),
		Temperature:                      getenv(AITemperature),
		MaxTokens:                        getenv(AIMaxTokens),
		Prompt:                           getenv(AIPrompt),
		SystemPrompt:                     getenv(AISystemPrompt),
		BaseURL:                          getenv(AIBaseURL),
		AzureAPIVersion:                  getenv(AIAzureAPIVersion),
		AzureDeploymentName:              getenv(AIAzureDeploymentName),
		Tools:                            SplitCSV(getenv(AITools)),
		DeprecatedMemoryTools:            SplitCSV(getenv(AIDeprecatedMemoryTools)),
		GatewayReplyEnabled:              IsTrue(getenv(GatewayReplyEnabled)),
		Fallbacks:                        ParseFallbacks(getenv),
		EnforceTransactionCredentialAuth: IsTrue(getenv(TransactionCredentialAuthorizationEnforced)),
		TransactionCredentialReadScopes:  SplitCSV(getenv(TransactionCredentialReadScopes)),
		EnableTelemetry:                  IsTrue(getenv(EnableTelemetry)),
		TraceParent:                      getenv(TraceParent),
		TraceState:                       getenv(TraceState),
		TraceBaggage:                     getenv(TraceBaggage),
		ControllerMode:                   getenv(ControllerMode),
	}
}

func (e AIWorkerEnv) ValidateRequired(hasSessionPrompt bool) error {
	if e.Provider == "" {
		return fmt.Errorf("%s is required", AIProvider)
	}
	if e.Model == "" {
		return fmt.Errorf("%s is required", AIModel)
	}
	if e.Prompt == "" && !hasSessionPrompt {
		return fmt.Errorf("%s is required", AIPrompt)
	}
	return nil
}

type CoordinationEnv struct {
	Enabled       bool
	MaxDepth      int
	MaxChildren   int
	AllowedAgents []string
	Depth         string

	AutonomousMode          bool
	AutonomousIteration     int
	AutonomousMaxIterations int
	ApprovalRequiredTools   []string
}

func (e CoordinationEnv) EnvVars() []corev1.EnvVar {
	if !e.Enabled {
		return nil
	}
	envVars := []corev1.EnvVar{
		Env(CoordinationEnabled, trueString),
		Env(CoordinationMaxDepth, strconv.Itoa(e.MaxDepth)),
		Env(CoordinationMaxChildren, strconv.Itoa(e.MaxChildren)),
	}
	if len(e.AllowedAgents) > 0 {
		envVars = append(envVars, Env(CoordinationAllowedAgents, JoinCSV(e.AllowedAgents)))
	}
	if e.Depth != "" {
		envVars = append(envVars, Env(CoordinationDepth, e.Depth))
	}
	if e.AutonomousMode {
		envVars = append(envVars,
			Env(AutonomousMode, trueString),
			Env(AutonomousIteration, strconv.Itoa(e.AutonomousIteration)),
		)
		if e.AutonomousMaxIterations > 0 {
			envVars = append(envVars, Env(AutonomousMaxIterations, strconv.Itoa(e.AutonomousMaxIterations)))
		}
	}
	if len(e.ApprovalRequiredTools) > 0 {
		envVars = append(envVars, Env(ApprovalRequiredTools, JoinCSV(e.ApprovalRequiredTools)))
	}
	return envVars
}

func ParseCoordinationEnv(getenv func(string) string) CoordinationEnv {
	return CoordinationEnv{
		Enabled:                 IsTrue(getenv(CoordinationEnabled)),
		MaxDepth:                parsePositiveInt(getenv(CoordinationMaxDepth)),
		MaxChildren:             parsePositiveInt(getenv(CoordinationMaxChildren)),
		AllowedAgents:           SplitCSV(getenv(CoordinationAllowedAgents)),
		Depth:                   getenv(CoordinationDepth),
		AutonomousMode:          IsTrue(getenv(AutonomousMode)),
		AutonomousIteration:     parsePositiveInt(getenv(AutonomousIteration)),
		AutonomousMaxIterations: parsePositiveInt(getenv(AutonomousMaxIterations)),
		ApprovalRequiredTools:   SplitCSV(getenv(ApprovalRequiredTools)),
	}
}

func parsePositiveInt(value string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0
	}
	return parsed
}

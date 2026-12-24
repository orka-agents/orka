package supervisor

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orka-agents/orka/internal/acp"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/envutil"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	openCodeToolEdit = "edit"
)

const (
	openCodeToolBash       = "bash"
	openCodeToolApplyPatch = "apply_patch"
	openCodeToolGlob       = "glob"
	openCodeToolGrep       = "grep"
	openCodeToolWrite      = "write"
	noBrowserEnv           = "NO_BROWSER"
	protocolNameField      = "name"
)

const (
	providerKindCodex            = "codex"
	providerKindClaude           = "claude"
	providerKindCopilot          = "copilot"
	providerKindOpencode         = "opencode"
	providerToolBash             = "Bash"
	providerToolEdit             = "Edit"
	providerToolGlob             = "Glob"
	providerToolGrep             = "Grep"
	providerToolRead             = "Read"
	providerToolWebFetch         = "WebFetch"
	providerToolWebSearch        = "WebSearch"
	providerToolWrite            = "Write"
	architectureARM64            = "arm64"
	acpCommandProtocol           = "acp"
	EnvListenAddress             = "ORKA_ACP_LISTEN_ADDRESS"
	EnvNativeSessionMaxBytes     = "ORKA_NATIVE_SESSION_MAX_BYTES"
	EnvRuntimeInstanceID         = "ORKA_ACP_RUNTIME_INSTANCE_ID"
	EnvSupervisorBootID          = "ORKA_ACP_SUPERVISOR_BOOT_ID"
	EnvPodUID                    = "ORKA_ACP_POD_UID"
	EnvControllerEpoch           = "ORKA_ACP_CONTROLLER_EPOCH"
	EnvRuntimePoolUID            = "ORKA_ACP_RUNTIME_POOL_UID"
	EnvRuntimePoolGeneration     = "ORKA_ACP_RUNTIME_POOL_GENERATION"
	EnvProvider                  = "ORKA_ACP_PROVIDER"
	EnvModel                     = "ORKA_ACP_MODEL"
	EnvModelContextLimit         = "ORKA_ACP_MODEL_CONTEXT_LIMIT"
	EnvModelOutputLimit          = "ORKA_ACP_MODEL_OUTPUT_LIMIT"
	EnvWorkspaceIntent           = "ORKA_ACP_WORKSPACE_INTENT"
	EnvAgentConfigurationDigest  = "ORKA_ACP_AGENT_CONFIGURATION_DIGEST"
	EnvToolPolicyDigest          = "ORKA_ACP_TOOL_POLICY_DIGEST"
	EnvApprovalPolicyDigest      = "ORKA_ACP_APPROVAL_POLICY_DIGEST"
	EnvMCPConfigurationDigest    = "ORKA_ACP_MCP_CONFIGURATION_DIGEST"
	EnvProxyCredentialRole       = "ORKA_ACP_PROXY_CREDENTIAL_ROLE"
	EnvProxyCredentialScope      = "ORKA_ACP_PROXY_CREDENTIAL_SCOPE"
	EnvResourceClass             = "ORKA_ACP_RESOURCE_CLASS"
	EnvProviderProxyBaseURL      = "ORKA_ACP_PROVIDER_PROXY_BASE_URL"
	EnvCodex429RetryBaseURL      = "ORKA_ACP_CODEX_429_RETRY_BASE_URL"
	EnvCodex429RetryModel        = "ORKA_ACP_CODEX_429_RETRY_MODEL"
	EnvProviderTokenFile         = "ORKA_ACP_PROVIDER_TOKEN_FILE"
	EnvArtifactAPIURL            = "ORKA_ACP_ARTIFACT_API_URL"
	EnvWorkspaceArtifactMaxBytes = "ORKA_ACP_WORKSPACE_MAX_ARTIFACT_BYTES"
	EnvMCPBrokerURL              = "ORKA_ACP_MCP_BROKER_URL"
	EnvTrustNamespace            = "ORKA_ACP_TRUST_NAMESPACE"
	EnvControllerTokenFile       = "ORKA_ACP_CONTROLLER_TOKEN_FILE"
	EnvCapabilitySecretFile      = "ORKA_ACP_CAPABILITY_SECRET_FILE"
	EnvControllerTokenBootstrap  = "ORKA_ACP_CONTROLLER_TOKEN_BOOTSTRAP"
	EnvCapabilitySecretBootstrap = "ORKA_ACP_CAPABILITY_SECRET_BOOTSTRAP"
	EnvProviderTokenBootstrap    = "ORKA_ACP_PROVIDER_TOKEN_BOOTSTRAP"
	EnvSessionBaseDir            = "ORKA_ACP_SESSION_BASE_DIR"
	EnvDurableWorkspaceDir       = "ORKA_ACP_DURABLE_WORKSPACE_DIR"
	EnvDurableWorkspaceKey       = "ORKA_ACP_DURABLE_WORKSPACE_KEY"
	EnvMaxResidentSessions       = "ORKA_ACP_MAX_RESIDENT_SESSIONS"
	EnvMaxConcurrentPrompts      = "ORKA_ACP_MAX_CONCURRENT_PROMPTS"
	EnvFirstSessionUID           = "ORKA_ACP_FIRST_SESSION_UID"
	EnvLastSessionUID            = "ORKA_ACP_LAST_SESSION_UID"
	EnvSessionGID                = "ORKA_ACP_SESSION_GID"
	EnvE2EPromptWriteAmbiguity   = "ORKA_ACP_E2E_PROMPT_WRITE_AMBIGUITY_MARKER"
	EnvToolboxes                 = "ORKA_ACP_TOOLBOXES"
	EnvToolboxMountMethod        = "ORKA_ACP_TOOLBOX_MOUNT_METHOD"
	EnvSkills                    = "ORKA_ACP_SKILLS"

	openCodeProviderID          = "orka"
	openCodeProviderEnvName     = "ORKA_OPENCODE_PROVIDER_TOKEN"
	openCodePermissionAllow     = "allow"
	openCodePermissionAsk       = "ask"
	openCodePermissionDeny      = "deny"
	openCodeRootInstructionPath = "/opt/opencode/AGENTS.md"

	runtimeMaxUpdateEventsPerSecond       = 1000
	supervisorMaxBufferedPromptEvents     = 16_384
	supervisorMaxBufferedPromptEventBytes = 32 << 20

	defaultWorkspaceArtifactDownloadBytes int64 = artifactcap.DefaultWorkspaceArtifactMaxBytes
	defaultWorkspaceDeltaUploadBytes      int64 = 100 << 20
)

const EnvPermissionTimeout = "ORKA_ACP_PERMISSION_TIMEOUT"

const EnvBrokeredToolApprovalProfileDigest = "ORKA_ACP_BROKERED_TOOL_APPROVAL_PROFILE_DIGEST"

const EnvFoundryRecoveryProfileDigest = "ORKA_ACP_FOUNDRY_RECOVERY_PROFILE_DIGEST"

//nolint:gocyclo // Keep environment defaults, overrides, and derived runtime limits together.
func LoadConfigFromEnv() (Config, error) {
	nativeSessionMaxBytes, err := nativeSessionMaxBytesFromEnv()
	if err != nil {
		return Config{}, err
	}
	profile, err := runtimeProfileFromEnv()
	if err != nil {
		return Config{}, err
	}
	providerKind, model, intent, modelLimits := profile.ProviderKind, profile.Model, profile.WorkspaceIntent, profile.ModelLimits
	providerBaseURL := envutil.String(EnvProviderProxyBaseURL, defaultProxyBaseURL())
	modelOutputLimit := int64(0)
	if modelLimits != nil {
		modelOutputLimit = modelLimits.Output
	}
	provider, err := providerProfile(providerKind, model, intent, modelLimits)
	if err != nil {
		return Config{}, err
	}
	profile.AdapterDigests = providerAdapterDigests(providerKind)
	if err := profile.Validate(); err != nil {
		return Config{}, fmt.Errorf("runtime profile: %w", err)
	}
	profileDigest, err := harnessv2.CanonicalProfileDigest(profile)
	if err != nil {
		return Config{}, err
	}
	providerCaps := providerCapabilities(providerKind, model)
	brokeredApprovals, err := profileQualifiedFromEnv(
		EnvBrokeredToolApprovalProfileDigest, profileDigest, providerKind, providerKindAgentKit, providerKindFoundry,
	)
	if err != nil {
		return Config{}, err
	}
	if brokeredApprovals {
		providerCaps.SupportsBrokeredToolApprovals = true
	}
	foundryRecovery, err := profileQualifiedFromEnv(
		EnvFoundryRecoveryProfileDigest, profileDigest, providerKind, providerKindFoundry,
	)
	if err != nil {
		return Config{}, err
	}
	providerHostedTools, err := providerHostedToolsFromEnv(providerKind, profileDigest)
	if err != nil {
		return Config{}, err
	}
	limits := defaultProtocolLimits()
	limits.MaxNativeSessionBytes = nativeSessionMaxBytes
	if err := applyCapacityFromEnv(&limits); err != nil {
		return Config{}, err
	}
	durableWorkspaceKey := strings.TrimSpace(os.Getenv(EnvDurableWorkspaceKey))
	if durableWorkspaceKey != "" {
		limits.MaxResidentSessions = 1
		limits.MaxConcurrentPrompts = 1
	}
	controllerEpoch, err := parsePositiveUint(EnvControllerEpoch, requiredEnv(EnvControllerEpoch))
	if err != nil {
		return Config{}, err
	}
	poolGeneration, err := parsePositiveUint(EnvRuntimePoolGeneration, requiredEnv(EnvRuntimePoolGeneration))
	if err != nil {
		return Config{}, err
	}
	allocator, err := sessionUIDAllocatorFromEnv()
	if err != nil {
		return Config{}, err
	}
	controllerToken, err := readRequiredSecret(EnvControllerTokenFile, EnvControllerTokenBootstrap)
	if err != nil {
		return Config{}, err
	}
	capabilitySecret, err := readRequiredSecret(EnvCapabilitySecretFile, EnvCapabilitySecretBootstrap)
	if err != nil {
		return Config{}, err
	}
	workspaceMaterializer, artifactUploader, err := workspaceArtifactsFromEnv(
		controllerToken, []byte(capabilitySecret), limits.MaxWorkspaceDeltaBytes,
	)
	if err != nil {
		return Config{}, err
	}
	mcpBrokerURL := strings.TrimSpace(os.Getenv(EnvMCPBrokerURL))
	if mcpBrokerURL == "" {
		mcpBrokerURL = strings.TrimSpace(os.Getenv(EnvArtifactAPIURL))
	}
	mcpBroker, err := NewControllerMCPBrokerClient(
		mcpBrokerURL, requiredEnv(EnvTrustNamespace), controllerToken, []byte(capabilitySecret),
	)
	if err != nil {
		return Config{}, err
	}
	durableWorkspaceDir := strings.TrimSpace(os.Getenv(EnvDurableWorkspaceDir))
	e2ePromptWriteAmbiguityMarker := strings.TrimSpace(os.Getenv(EnvE2EPromptWriteAmbiguity))
	var e2ePromptWriteFaultRecorder E2EPromptWriteFaultRecorder
	if e2ePromptWriteAmbiguityMarker != "" && durableWorkspaceDir == "" {
		e2ePromptWriteFaultRecorder, err = NewControllerE2EPromptWriteFaultRecorder(
			mcpBrokerURL, requiredEnv(EnvTrustNamespace), controllerToken, []byte(capabilitySecret),
		)
		if err != nil {
			return Config{}, err
		}
	}
	providerToken, err := readRequiredSecret(EnvProviderTokenFile, EnvProviderTokenBootstrap)
	if err != nil {
		return Config{}, err
	}
	permissionTimeout, err := permissionTimeoutFromEnv()
	if err != nil {
		return Config{}, err
	}
	bootID, runtimeInstanceID := supervisorIdentityFromEnv()
	capabilities := harnessv2.CapabilitiesResponse{
		Protocol: harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
		RuntimeProfileDigest: profileDigest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		AdapterDigests: profile.AdapterDigests, Limits: limits, SupportsDrain: true, SupportsPublicationFinalization: true,
		SupportsAgentSessionConfiguration: !isExternalACPProvider(providerKind),
		SupportsNativeSessions:            providerKind == providerKindCodex,
		SupportsWorkspaceMerge:            true,
		SupportsFoundryRecovery:           foundryRecovery,
		SupportsOperatorAccess:            operatorAccessSupported(providerKind, os.Geteuid()),
		ProviderHostedTools:               providerHostedTools,
		Provider:                          providerCaps,
		WorkspaceGovernance:               harnessv2.StrictWorkspaceGovernanceCapabilities(),
	}
	cfg := Config{
		ListenAddress: envutil.String(EnvListenAddress, ":8080"),
		Fence: harnessv2.Fence{
			RuntimeInstanceID: harnessv2.RuntimeInstanceID(runtimeInstanceID),
			SupervisorBootID:  harnessv2.SupervisorBootID(bootID), ControllerEpoch: controllerEpoch,
			RuntimePoolUID: harnessv2.RuntimePoolUID(requiredEnv(EnvRuntimePoolUID)), RuntimePoolGeneration: poolGeneration,
			RuntimeProfileDigest: profileDigest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		},
		Capabilities: capabilities, Provider: provider,
		ControllerBearerToken: controllerToken, CapabilitySecret: []byte(capabilitySecret), RequireCapabilities: true,
		SessionBaseDir:      envutil.String(EnvSessionBaseDir, "/sessions"),
		DurableWorkspaceDir: durableWorkspaceDir,
		DurableWorkspaceKey: durableWorkspaceKey,
		UIDAllocator:        allocator,
		ProviderProxy: ProviderProxyConfig{
			UpstreamBaseURL: providerUpstreamBaseURL(providerKind, providerBaseURL), UpstreamBearerToken: providerToken,
			ProviderKind: providerKind, Model: model,
			Codex429RetryBaseURL: os.Getenv(EnvCodex429RetryBaseURL), Codex429RetryModel: os.Getenv(EnvCodex429RetryModel),
		},
		MCPBroker:                     mcpBroker,
		WorkspaceMaterializer:         workspaceMaterializer,
		ArtifactUploader:              artifactUploader,
		E2EPromptWriteFaultRecorder:   e2ePromptWriteFaultRecorder,
		E2EPromptWriteAmbiguityMarker: e2ePromptWriteAmbiguityMarker,
		Toolboxes:                     harnessv2.CloneRuntimeToolboxes(profile.Toolboxes),
		ToolboxMountMethod:            strings.TrimSpace(os.Getenv(EnvToolboxMountMethod)),
		PermissionTimeout:             permissionTimeout,
		Skills:                        harnessv2.CloneRuntimeSkills(profile.Skills),
	}
	cfg.ProviderProxy.ModelOutputLimit = modelOutputLimit
	cfg.ProviderProxy.DenyProviderHostedTools = !providerHostedTools.IsZero()
	if providerKind == providerKindFoundry {
		cfg.CancelGrace = foundryCleanupTimeout
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func runtimeProfileFromEnv() (harnessv2.RuntimeProfile, error) {
	providerKind := requiredEnv(EnvProvider)
	model := requiredEnv(EnvModel)
	intent := harnessv2.WorkspaceIntent(requiredEnv(EnvWorkspaceIntent))
	modelLimits, err := modelTokenLimitsFromEnv()
	if err != nil {
		return harnessv2.RuntimeProfile{}, err
	}
	toolboxes, err := toolboxesFromEnv()
	if err != nil {
		return harnessv2.RuntimeProfile{}, err
	}
	skills, err := skillsFromEnv()
	if err != nil {
		return harnessv2.RuntimeProfile{}, err
	}
	return harnessv2.RuntimeProfile{
		ACPProfile:               harnessv2.ACPProfileV1,
		ProviderKind:             providerKind,
		Model:                    model,
		ModelLimits:              modelLimits,
		AgentConfigurationDigest: requiredEnv(EnvAgentConfigurationDigest),
		ToolPolicyDigest:         requiredEnv(EnvToolPolicyDigest),
		ApprovalPolicyDigest:     requiredEnv(EnvApprovalPolicyDigest),
		MCPConfigurationDigest:   requiredEnv(EnvMCPConfigurationDigest),
		WorkspaceIntent:          intent,
		ProxyCredentialRole:      requiredEnv(EnvProxyCredentialRole),
		ProxyCredentialScope:     requiredEnv(EnvProxyCredentialScope),
		ResourceClass:            envutil.String(EnvResourceClass, "standard"),
		Toolboxes:                toolboxes,
		Skills:                   skills,
	}, nil
}

func profileQualifiedFromEnv(
	name string,
	profileDigest harnessv2.ProfileDigest,
	providerKind string,
	supportedProviders ...string,
) (bool, error) {
	qualifiedDigest := strings.TrimSpace(os.Getenv(name))
	if qualifiedDigest == "" {
		return false, nil
	}
	if !slices.Contains(supportedProviders, providerKind) {
		return false, fmt.Errorf("%s is unsupported for provider %q", name, providerKind)
	}
	if err := harnessv2.ValidateProfileDigest(harnessv2.ProfileDigest(qualifiedDigest)); err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	if qualifiedDigest != string(profileDigest) {
		return false, fmt.Errorf("%s does not match runtime profile digest", name)
	}
	return true, nil
}

func sessionUIDAllocatorFromEnv() (*acp.UIDAllocator, error) {
	firstUID, err := parsePositiveInt(EnvFirstSessionUID, envutil.String(EnvFirstSessionUID, "20000"))
	if err != nil {
		return nil, err
	}
	lastUID, err := parsePositiveInt(EnvLastSessionUID, envutil.String(EnvLastSessionUID, "29999"))
	if err != nil {
		return nil, err
	}
	firstGID, err := parsePositiveInt(EnvSessionGID, envutil.String(EnvSessionGID, "20000"))
	if err != nil {
		return nil, err
	}
	return acp.NewUIDAllocator(firstUID, lastUID, firstGID)
}

func workspaceArtifactsFromEnv(
	controllerToken string,
	capabilitySecret []byte,
	maxWorkspaceDeltaBytes int64,
) (WorkspaceMaterializer, *RemoteArtifactUploader, error) {
	artifactAPIURL := strings.TrimSpace(os.Getenv(EnvArtifactAPIURL))
	if artifactAPIURL == "" {
		return EmptyWorkspaceMaterializer(), nil, nil
	}
	authorizationProvider, providerErr := NewBrokerArtifactAuthorizationProvider(
		artifactAPIURL, requiredEnv(EnvTrustNamespace), controllerToken, capabilitySecret,
	)
	if providerErr != nil {
		return nil, nil, providerErr
	}
	maxWorkspaceArtifactBytes, limitErr := workspaceArtifactDownloadLimitFromEnv()
	if limitErr != nil {
		return nil, nil, limitErr
	}
	artifactClient, clientErr := newArtifactClient(
		artifactAPIURL, nil, authorizationProvider, artifactClientLimits{
			MaxDownloadBytes: maxWorkspaceArtifactBytes,
			MaxUploadBytes:   maxWorkspaceDeltaBytes,
		},
	)
	if clientErr != nil {
		return nil, nil, clientErr
	}
	workspaceMaterializer, clientErr := NewRemoteWorkspaceMaterializer(artifactClient)
	if clientErr != nil {
		return nil, nil, clientErr
	}
	artifactUploader, clientErr := NewRemoteArtifactUploader(artifactClient)
	if clientErr != nil {
		return nil, nil, clientErr
	}
	return workspaceMaterializer, artifactUploader, nil
}

func supervisorIdentityFromEnv() (string, string) {
	bootID := strings.TrimSpace(os.Getenv(EnvSupervisorBootID))
	if bootID == "" {
		bootID = uuid.NewString()
	}
	runtimeInstanceID := strings.TrimSpace(os.Getenv(EnvRuntimeInstanceID))
	if runtimeInstanceID == "" {
		podUID := requiredEnv(EnvPodUID)
		runtimeInstanceID = podUID + "." + bootID
	}
	return bootID, runtimeInstanceID
}

func providerAdapterDigests(provider string) map[string]string {
	if adapter, ok := externalACPAdapterFor(provider); ok {
		return adapter.adapterDigests()
	}
	return acp.BuiltInRuntimeAdapterDigests(provider)
}

const claudeSkillToolName = "Skill"

const codexAgentModeOrkaExternal = "orka-external"

const codexAgentModeOrkaExternalAsk = "orka-external-ask"

const codexAskApprovalPolicy = "untrusted"

var providerNativeToolNames = []string{
	providerToolBash, providerToolEdit, providerToolGlob, providerToolGrep,
	providerToolRead, providerToolWebFetch, providerToolWebSearch, providerToolWrite,
}

type providerNativePolicy struct {
	unrestricted bool
	allowed      map[string]struct{}
}

func (p providerNativePolicy) allows(name string) bool {
	_, ok := p.allowed[name]
	return ok
}

func (p providerNativePolicy) grants(name string) bool {
	return p.unrestricted || p.allows(name)
}

func nativePermissionsAsk(request harnessv2.CreateRuntimeSessionRequest) bool {
	return request.MCPConfiguration.NativePermissions == harnessv2.NativePermissionsAsk
}

func providerSessionPolicy(
	request harnessv2.CreateRuntimeSessionRequest,
	provider string,
	model string,
) (providerNativePolicy, error) {
	if request.AgentConfiguration == nil {
		return providerNativePolicy{}, fmt.Errorf("agent session configuration is required")
	}
	if err := request.MCPConfiguration.ValidateProfile(request.Profile); err != nil {
		return providerNativePolicy{}, fmt.Errorf("MCP policy configuration: %w", err)
	}
	if err := request.AgentConfiguration.ValidateProfileOrLegacy(request.Profile, request.MCPConfiguration.ToolPolicy.AllowBash); err != nil {
		return providerNativePolicy{}, fmt.Errorf("agent session configuration: %w", err)
	}
	if request.Profile.ProviderKind != provider || request.AgentConfiguration.ProviderKind != provider ||
		request.Profile.Model != model || request.AgentConfiguration.Model != model {
		return providerNativePolicy{}, fmt.Errorf("provider session configuration does not match runtime profile")
	}
	return nativePolicyFor(provider, request.MCPConfiguration.ToolPolicy)
}

func nativePolicyFor(provider string, toolPolicy harnessv2.MCPToolPolicy) (providerNativePolicy, error) {
	unrestricted := toolPolicy.AllowedToolNames == nil && len(toolPolicy.DisallowedToolNames) == 0 && toolPolicy.AllowBash
	if provider == providerKindCodex || provider == providerKindCopilot {
		unrestricted = acp.BuiltInRuntimeNativePolicyUnrestricted(provider, toolPolicy.AllowedToolNames, toolPolicy.DisallowedToolNames, toolPolicy.AllowBash)
	}
	policy := providerNativePolicy{unrestricted: unrestricted, allowed: make(map[string]struct{}, len(providerNativeToolNames))}
	for _, descriptor := range toolPolicy.Tools {
		if descriptor.Source != harnessv2.MCPToolSourceProviderNative {
			continue
		}
		name, ok := canonicalProviderNativeToolName(descriptor.Name)
		if !ok {
			return providerNativePolicy{}, fmt.Errorf("provider-native tool %q is not supported by the %s projection", descriptor.Name, provider)
		}
		if _, duplicate := policy.allowed[name]; duplicate {
			return providerNativePolicy{}, fmt.Errorf("provider-native tool %q is duplicated after canonicalization", descriptor.Name)
		}
		policy.allowed[name] = struct{}{}
	}
	return policy, nil
}

func canonicalProviderNativeToolName(value string) (string, bool) {
	for _, name := range providerNativeToolNames {
		if strings.EqualFold(value, name) {
			return name, true
		}
	}
	return "", false
}

func providerNativePolicyLists(policy providerNativePolicy) ([]string, []string) {
	allowed := make([]string, 0, len(providerNativeToolNames))
	disallowed := make([]string, 0, len(providerNativeToolNames))
	for _, name := range providerNativeToolNames {
		if policy.grants(name) {
			allowed = append(allowed, name)
		} else {
			disallowed = append(disallowed, name)
		}
	}
	return allowed, disallowed
}

func codexSessionProjection(
	request harnessv2.CreateRuntimeSessionRequest,
	paths acp.SessionPaths,
	proxy ProviderProxyBinding,
	model string,
) (ProviderSessionProjection, error) {
	policy, err := providerSessionPolicy(request, providerKindCodex, model)
	if err != nil {
		return ProviderSessionProjection{}, err
	}
	if !policy.unrestricted && !codexReadOnlySessionPolicy(request, policy) {
		return ProviderSessionProjection{}, fmt.Errorf("codex ACP runtime cannot exactly enforce provider-native tool restrictions")
	}
	ask := nativePermissionsAsk(request) && codexLaunchesAsk(policy)
	config := codexBaseConfig(model, proxy.BaseURL)
	if request.NativeRestore != nil {
		config["approval_policy"] = "on-request"
		if ask {
			config["approval_policy"] = codexAskApprovalPolicy
		}
		config["sandbox_mode"] = "read-only"
	}
	if systemPrompt := request.AgentConfiguration.SystemPrompt; systemPrompt != "" {
		config["developer_instructions"] = systemPrompt
	}
	if effort := request.AgentConfiguration.ReasoningEffort; effort != "" {
		config["model_reasoning_effort"] = effort
	}
	if limit := request.AgentConfiguration.ToolOutputTokenLimit; limit != 0 {
		config["tool_output_token_limit"] = limit
	}
	if limit := request.AgentConfiguration.AutoCompactTokenLimit; limit != 0 {
		config["model_auto_compact_token_limit"] = limit
	}
	if ask {
		config["features"] = map[string]any{"unified_exec_tty": false}
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return ProviderSessionProjection{}, err
	}
	const maxCodexConfigEnvironmentBytes = 96 << 10
	if len(encoded) > maxCodexConfigEnvironmentBytes {
		return ProviderSessionProjection{}, fmt.Errorf("codex session configuration exceeds the safe environment limit")
	}
	projection := ProviderSessionProjection{Environment: map[string]string{"CODEX_CONFIG": string(encoded)}}
	if ask {
		projection.Environment["INITIAL_AGENT_MODE"] = codexAgentModeOrkaExternalAsk
		projection.RequiredModeID = codexAgentModeOrkaExternalAsk
	}
	if brokeredWaitAllowed(request) {
		if err := appendCodexMCPToolTimeout(paths, brokeredWaitCallTimeout(request)); err != nil {
			return ProviderSessionProjection{}, err
		}
		projection.Environment[codexDisableMCPConfigFilteringEnv] = supervisorTelemetryTrueValue
	}
	return projection, nil
}

func brokeredWaitAllowed(request harnessv2.CreateRuntimeSessionRequest) bool {
	descriptor, ok := request.MCPConfiguration.ToolPolicy.Descriptor(brokeredWaitToolName)
	return ok && descriptor.Source.Brokered()
}

func brokeredWaitCallTimeout(request harnessv2.CreateRuntimeSessionRequest) time.Duration {
	if !brokeredWaitAllowed(request) {
		return 0
	}
	if len(request.MCPConfiguration.ApprovalPolicy.RequiredTools) > 0 {
		return harnessv2.MCPApprovalCallTimeout
	}
	return harnessv2.MCPBrokeredWaitClientTimeout
}

func appendCodexMCPToolTimeout(paths acp.SessionPaths, timeout time.Duration) error {
	if strings.TrimSpace(paths.Home) == "" {
		return fmt.Errorf("codex session home is required")
	}
	file, err := os.OpenFile(filepath.Join(paths.Home, ".codex", "config.toml"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open codex session configuration: %w", err)
	}
	if _, err := file.WriteString(codexMCPToolTimeoutTOML(timeout)); err != nil {
		_ = file.Close()
		return fmt.Errorf("write codex MCP tool timeout: %w", err)
	}
	return file.Close()
}

func codexMCPToolTimeoutTOML(timeout time.Duration) string {
	return fmt.Sprintf(
		"[mcp_servers.%s]\nurl = %q\ntool_timeout_sec = %d\n",
		supervisorMCPServerName, codexMCPPlaceholderURL, int(timeout/time.Second),
	)
}

func codexBaseConfig(model, baseURL string) map[string]any {
	return map[string]any{
		"model": model, "model_provider": codexProviderID, "check_for_update_on_startup": false,
		"model_providers": map[string]any{
			codexProviderID: codexProviderDefinition(baseURL),
		},
	}
}

const (
	codexProviderID                   = "orka"
	codexDisableMCPConfigFilteringEnv = "DISABLE_MCP_CONFIG_FILTERING"
	codexMCPPlaceholderURL            = "http://127.0.0.1:1/"
	brokeredWaitToolName              = "wait_for_tasks"
	claudeMCPToolTimeoutEnv           = "MCP_TOOL_TIMEOUT"
)

func codexProviderDefinition(baseURL string) map[string]any {
	return map[string]any{
		codexProviderNameKey:  "Orka provider proxy",
		"base_url":            baseURL,
		"wire_api":            "responses",
		"env_key":             "CODEX_API_KEY",
		"request_max_retries": 0,
		"stream_max_retries":  0,
	}
}

const codexProviderNameKey = "name"

func codexReadOnlySessionPolicy(request harnessv2.CreateRuntimeSessionRequest, policy providerNativePolicy) bool {
	if request.Profile.WorkspaceIntent != harnessv2.WorkspaceIntentRead {
		return false
	}
	if len(policy.allowed) != 3 {
		return false
	}
	return policy.allows(providerToolGlob) && policy.allows(providerToolGrep) && policy.allows(providerToolRead)
}

func claudeSessionProjection(
	request harnessv2.CreateRuntimeSessionRequest,
	paths acp.SessionPaths,
	_ ProviderProxyBinding,
	model string,
) (ProviderSessionProjection, error) {
	policy, err := providerSessionPolicy(request, providerKindClaude, model)
	if err != nil {
		return ProviderSessionProjection{}, err
	}
	options := map[string]any{
		"maxTurns":       request.AgentConfiguration.MaxTurns,
		"settingSources": []string{},
	}
	var environment map[string]string
	if effort := request.AgentConfiguration.ReasoningEffort; effort != "" {
		options["effort"] = effort
	} else {
		environment = map[string]string{"CLAUDE_CODE_EFFORT_LEVEL": "unset"}
	}
	ask := nativePermissionsAsk(request)
	skills := harnessv2.RuntimeSkillNames(request.Profile.Skills)
	if !policy.unrestricted || ask {
		allowed, disallowed := providerNativePolicyLists(policy)
		if len(skills) > 0 {
			allowed = append(allowed, claudeSkillToolName)
		}
		options["tools"] = allowed
		options["disallowedTools"] = disallowed
	}
	settings := map[string]any{}
	if ask {
		settings["permissions"] = map[string]any{"ask": claudeAskTools}
	}
	if len(skills) > 0 {
		if !filepath.IsAbs(paths.Root) {
			return ProviderSessionProjection{}, fmt.Errorf("claude skills require an absolute session root")
		}
		options["plugins"] = []map[string]any{{"type": "local", "path": claudeSkillPluginRoot(paths), "skipMcpDiscovery": true}}
		qualified := make([]string, 0, len(skills))
		for _, name := range skills {
			qualified = append(qualified, claudeSkillPluginName+":"+name)
		}
		options["skills"] = qualified
		settings["disableSkillShellExecution"] = true
	}
	if len(settings) > 0 {
		options["settings"] = settings
	}
	meta := acp.Meta{"claudeCode": map[string]any{"options": options}}
	if systemPrompt := request.AgentConfiguration.SystemPrompt; systemPrompt != "" {
		meta["systemPrompt"] = systemPrompt
	}
	return ProviderSessionProjection{Environment: environment, NewSessionMeta: meta}, nil
}

var claudeAskTools = []string{providerToolBash, providerToolEdit, providerToolWrite}

var copilotToolIDs = map[string][]string{
	providerToolBash:      {openCodeToolBash, "list_bash", "read_bash", "stop_bash", "write_bash"},
	providerToolEdit:      {openCodeToolEdit, "str_replace_editor", openCodeToolApplyPatch},
	providerToolGlob:      {openCodeToolGlob},
	providerToolGrep:      {openCodeToolGrep, "rg"},
	providerToolRead:      {"view"},
	providerToolWebFetch:  {"web_fetch"},
	providerToolWebSearch: {"web_search"},
	providerToolWrite:     {"create"},
}

var copilotAlwaysExcludedToolIDs = []string{"list_agents", "read_agent", "skill", "sql", "task", "write_agent"}

func copilotSessionProjection(
	request harnessv2.CreateRuntimeSessionRequest,
	_ acp.SessionPaths,
	_ ProviderProxyBinding,
	model string,
) (ProviderSessionProjection, error) {
	policy, err := providerSessionPolicy(request, providerKindCopilot, model)
	if err != nil {
		return ProviderSessionProjection{}, err
	}
	if err := acp.ValidateCopilotInstructions(request.AgentConfiguration.SystemPrompt); err != nil {
		return ProviderSessionProjection{}, err
	}
	if request.AgentConfiguration.ReasoningEffort != "" {
		return ProviderSessionProjection{}, fmt.Errorf("copilot ACP runtime cannot enforce reasoning effort")
	}
	excluded := append([]string(nil), copilotAlwaysExcludedToolIDs...)
	if !policy.unrestricted {
		if policy.allows(providerToolWebSearch) {
			return ProviderSessionProjection{}, fmt.Errorf("copilot ACP runtime cannot exactly enforce the WebSearch provider-native tool")
		}
		for _, name := range providerNativeToolNames {
			if policy.allows(name) {
				continue
			}
			excluded = append(excluded, copilotToolIDs[name]...)
		}
	}
	args := []string{"--excluded-tools=" + strings.Join(excluded, ",")}
	if !nativePermissionsAsk(request) {
		if policy.grants(providerToolBash) {
			args = append(args, "--allow-tool=shell")
		}
		if policy.grants(providerToolEdit) || policy.grants(providerToolWrite) {
			args = append(args, "--allow-tool=write")
		}
	}
	for _, descriptor := range request.MCPConfiguration.ToolPolicy.Tools {
		if descriptor.Source.Brokered() {
			args = append(args, "--allow-tool=orka")
			break
		}
	}
	projection := ProviderSessionProjection{
		AdditionalArgs:        args,
		AgentDiagnosticFilter: &AgentDiagnosticFilter{Startup: copilotStartupDiagnostic(excluded)},
	}
	if prompt := request.AgentConfiguration.SystemPrompt; prompt != "" {
		projection.Instructions = nativeInstructionProjection(providerKindCopilot, prompt)
	}
	return projection, nil
}

func openCodeSessionProjection(
	request harnessv2.CreateRuntimeSessionRequest,
	_ acp.SessionPaths,
	_ ProviderProxyBinding,
	model string,
) (ProviderSessionProjection, error) {
	if request.AgentConfiguration == nil {
		return ProviderSessionProjection{}, fmt.Errorf("agent session configuration is required")
	}
	if err := request.MCPConfiguration.ValidateProfile(request.Profile); err != nil {
		return ProviderSessionProjection{}, fmt.Errorf("MCP policy configuration: %w", err)
	}
	if err := request.AgentConfiguration.ValidateProfileOrLegacy(
		request.Profile,
		request.MCPConfiguration.ToolPolicy.AllowBash,
	); err != nil {
		return ProviderSessionProjection{}, fmt.Errorf("agent session configuration: %w", err)
	}
	if request.Profile.ProviderKind != providerKindOpencode ||
		request.AgentConfiguration.ProviderKind != providerKindOpencode ||
		request.Profile.Model != model || request.AgentConfiguration.Model != model {
		return ProviderSessionProjection{}, fmt.Errorf("provider session configuration does not match runtime profile")
	}

	if request.AgentConfiguration.ReasoningEffort != "" {
		return ProviderSessionProjection{}, fmt.Errorf("opencode ACP runtime cannot enforce reasoning effort")
	}
	for _, descriptor := range request.MCPConfiguration.ToolPolicy.Tools {
		if descriptor.Source != harnessv2.MCPToolSourceProviderNative {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(descriptor.Name)) {
		case openCodeToolApplyPatch, openCodeToolBash, openCodeToolEdit, openCodeToolGlob, openCodeToolGrep, "read", openCodeToolWrite:
		default:
			return ProviderSessionProjection{}, fmt.Errorf(
				"provider-native tool %q is not supported by the opencode projection",
				descriptor.Name,
			)
		}
	}
	projection := ProviderSessionProjection{}
	if prompt := request.AgentConfiguration.SystemPrompt; prompt != "" {
		projection.Instructions = nativeInstructionProjection(providerKindOpencode, prompt)
	}
	return projection, nil
}

func providerProfile(
	kind, model string, intent harnessv2.WorkspaceIntent,
	modelLimitOptions ...*harnessv2.ModelTokenLimits,
) (ProviderProfile, error) {
	var modelLimits *harnessv2.ModelTokenLimits
	if len(modelLimitOptions) > 0 {
		modelLimits = modelLimitOptions[0]
	}
	switch kind {
	case providerKindCodex:
		return ProviderProfile{
			Kind: kind, Model: model, Command: "/usr/bin/node", Args: []string{"/opt/codex-acp/dist/index.js"},
			AuthMethodID: "api-key", AdapterName: "codex-acp-orka-dist", AdapterDigest: "sha256:" + acp.CodexACPOrkaDistSHA256,
			ProjectSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (ProviderSessionProjection, error) {
				return codexSessionProjection(request, paths, proxy, model)
			},
			EnvironmentForSession: func(_ harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (map[string]string, error) {
				mode := codexAgentModeOrkaExternal
				config, err := json.Marshal(codexBaseConfig(model, proxy.BaseURL))
				if err != nil {
					return nil, err
				}
				return map[string]string{
					noBrowserEnv: "1", "CODEX_PATH": "/opt/codex/bin/codex", "CODEX_HOME": filepath.Join(paths.Home, ".codex"),
					"CODEX_CONFIG": string(config), "MODEL_PROVIDER": codexProviderID,
					"INITIAL_AGENT_MODE": mode, "CODEX_API_KEY": proxy.Credential,
				}, nil
			},
			PrepareSession: prepareCodexHome,
			BindProviderProxy: func(paths acp.SessionPaths, proxy ProviderProxyBinding) error {
				return writeCodexHomeConfig(paths, proxy.BaseURL)
			},
		}, nil
	case providerKindClaude:
		return ProviderProfile{
			Kind: kind, Model: model, Command: "/usr/bin/node", Args: []string{"/opt/claude-agent-acp/dist/index.js", "--hide-claude-auth"},
			AdapterName: "claude-agent-acp", AdapterDigest: "sha256:" + acp.ClaudeACPTarSHA256,
			ProjectSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (ProviderSessionProjection, error) {
				return claudeSessionProjection(request, paths, proxy, model)
			},
			EnvironmentForSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (map[string]string, error) {
				environment := map[string]string{
					"CLAUDE_CONFIG_DIR": filepath.Join(paths.Home, ".claude"), "CLAUDE_CODE_EXECUTABLE": "/opt/claude/bin/claude",
					noBrowserEnv: "1", "DISABLE_UPDATES": "1", "DISABLE_AUTOUPDATER": "1", "DISABLE_INSTALLATION_CHECKS": "1",
					"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_TELEMETRY": "1", "DISABLE_ERROR_REPORTING": "1",
					"CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL": "1",
					"ANTHROPIC_BASE_URL": proxy.BaseURL, "ANTHROPIC_API_KEY": proxy.Credential, "ANTHROPIC_MODEL": model,
				}
				if timeout := brokeredWaitCallTimeout(request); timeout > 0 {
					environment[claudeMCPToolTimeoutEnv] = strconv.FormatInt(timeout.Milliseconds(), 10)
				}
				return environment, nil
			},
		}, nil
	case providerKindCopilot:
		adapterName, adapterDigest, err := copilotAdapterIdentity(runtime.GOARCH)
		if err != nil {
			return ProviderProfile{}, err
		}
		return ProviderProfile{
			Kind: kind, Model: model, Command: "/opt/copilot/bin/copilot",
			Args:        []string{"--acp", "--stdio", "--no-auto-update", "--disable-builtin-mcps", "--no-custom-instructions", "--no-experimental", "--no-remote", "--no-remote-export", "--no-ask-user", "--no-bash-env", "--disallow-temp-dir", "--no-color", "--log-level", "none"},
			AdapterName: adapterName, AdapterDigest: adapterDigest,
			ProjectSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (ProviderSessionProjection, error) {
				return copilotSessionProjection(request, paths, proxy, model)
			},
			EnvironmentForSession: func(_ harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (map[string]string, error) {
				return map[string]string{
					"COPILOT_AUTO_UPDATE": "false", "CI": "true", "COPILOT_HOME": filepath.Join(paths.Home, ".copilot"),
					"COPILOT_PROVIDER_BASE_URL": proxy.BaseURL, "COPILOT_PROVIDER_BEARER_TOKEN": proxy.Credential, "COPILOT_PROVIDER_TYPE": "openai",
					"COPILOT_PROVIDER_WIRE_API": "responses", "COPILOT_MODEL": model,
				}, nil
			},
		}, nil
	case providerKindOpencode:
		if modelLimits == nil {
			return ProviderProfile{}, fmt.Errorf("OpenCode model token limits are required")
		}
		if err := modelLimits.Validate(); err != nil {
			return ProviderProfile{}, fmt.Errorf("OpenCode model token limits: %w", err)
		}
		if strings.ContainsAny(model, "{}") {
			return ProviderProfile{}, fmt.Errorf("OpenCode model must not contain substitution braces")
		}
		providerID, modelID, valid := strings.Cut(strings.TrimSpace(model), "/")
		if !valid || strings.TrimSpace(providerID) == "" || strings.TrimSpace(modelID) == "" {
			return ProviderProfile{}, fmt.Errorf("OpenCode model must use provider/model form")
		}
		return ProviderProfile{
			Kind: kind, Model: model, Command: "/opt/opencode/bin/opencode",
			Args:        []string{"--pure", acpCommandProtocol, "--hostname", "127.0.0.1", "--port", "0", "--no-mdns"},
			AdapterName: openCodeAdapterName(), AdapterDigest: openCodeAdapterDigest(),
			ProjectSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (ProviderSessionProjection, error) {
				return openCodeSessionProjection(request, paths, proxy, model)
			},
			EnvironmentForSession: func(request harnessv2.CreateRuntimeSessionRequest, paths acp.SessionPaths, proxy ProviderProxyBinding) (map[string]string, error) {
				config, err := openCodeSessionConfig(model, modelLimits, intent, request, paths, proxy)
				if err != nil {
					return nil, err
				}
				return map[string]string{
					"CI":                                        "true",
					noBrowserEnv:                                "1",
					"OPENCODE_AUTH_CONTENT":                     "{}",
					"OPENCODE_CONFIG_CONTENT":                   string(config),
					"OPENCODE_CONFIG_DIR":                       filepath.Join(paths.Config, "opencode"),
					"OPENCODE_DISABLE_AUTOUPDATE":               "1",
					"OPENCODE_DISABLE_CLAUDE_CODE":              "1",
					"OPENCODE_DISABLE_DEFAULT_PLUGINS":          "1",
					"OPENCODE_DISABLE_EMBEDDED_WEB_UI":          "1",
					"OPENCODE_DISABLE_EXTERNAL_SKILLS":          "1",
					"OPENCODE_DISABLE_LSP_DOWNLOAD":             "1",
					"OPENCODE_DISABLE_MODELS_FETCH":             "1",
					"OPENCODE_DISABLE_PROJECT_CONFIG":           "1",
					"OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER": "1",
					"OPENCODE_PURE":                             "1",
					"OPENCODE_SERVER_PASSWORD":                  openCodeServerPassword(proxy.Credential),
					"OPENCODE_SERVER_USERNAME":                  "orka",
					openCodeProviderEnvName:                     proxy.Credential,
				}, nil
			},
			ValidateWorkspace: validateOpenCodeSession,
			PrepareSession:    prepareOpenCodeConfig,
		}, nil
	case providerKindAgentKit, providerKindFoundry:
		adapter, _ := externalACPAdapterFor(kind)
		return adapter.profile(model)
	default:
		return ProviderProfile{}, fmt.Errorf("unsupported ACP provider %q", kind)
	}
}

var openCodeProjectConfigNames = []string{".opencode", "opencode.json", "opencode.jsonc"}

func rejectOpenCodeProjectConfiguration(paths acp.SessionPaths) error {
	if strings.TrimSpace(paths.Workspace) == "" {
		return fmt.Errorf("OpenCode workspace path is required")
	}
	if info, err := os.Lstat(paths.Workspace); err != nil {
		return fmt.Errorf("inspect OpenCode workspace: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("OpenCode workspace is not a directory")
	}
	var found []string
	for directory := filepath.Clean(paths.Workspace); ; directory = filepath.Dir(directory) {
		for _, name := range openCodeProjectConfigNames {
			candidate := filepath.Join(directory, name)
			if _, err := os.Lstat(candidate); err == nil {
				found = append(found, candidate)
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("inspect OpenCode project configuration: %w", err)
			}
		}
		if parent := filepath.Dir(directory); parent == directory {
			break
		}
	}
	if len(found) == 0 {
		return nil
	}
	for index, candidate := range found {
		if relative, err := filepath.Rel(paths.Workspace, candidate); err == nil && filepath.IsLocal(relative) {
			found[index] = relative
		}
	}
	return &workspaceRejectedError{
		publicMessage: acp.OpenCodeProjectConfigurationRejectedMessage,
		detail: fmt.Sprintf(
			"OpenCode %s loads project plugins even when project configuration is disabled; found %s",
			acp.OpenCodeVersion, strings.Join(found, ", "),
		),
	}
}

func validateOpenCodeSession(paths acp.SessionPaths) error {
	if err := rejectOpenCodeProjectConfiguration(paths); err != nil {
		return err
	}
	return rejectOpenCodeSessionConfiguration(paths)
}

func rejectOpenCodeSessionConfiguration(paths acp.SessionPaths) error {
	if _, err := os.Lstat(filepath.Join(paths.Home, ".opencode")); err == nil {
		return fmt.Errorf("OpenCode home configuration folder exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect OpenCode home configuration: %w", err)
	}
	dir := filepath.Join(paths.Config, "opencode")
	relative, err := filepath.Rel(paths.Root, dir)
	if strings.TrimSpace(paths.Root) == "" || err != nil || !filepath.IsLocal(relative) {
		return fmt.Errorf("OpenCode configuration folder must be inside the session root")
	}
	current := paths.Root
	for part := range strings.SplitSeq(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect OpenCode configuration folder: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("OpenCode configuration path is not a directory")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list OpenCode configuration folder: %w", err)
	}
	expected := openCodeConfigFiles()
	for _, entry := range entries {
		name := entry.Name()
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("inspect OpenCode configuration entry: %w", err)
		}
		switch want, prepared := expected[name]; {
		case prepared:
			if !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
				return fmt.Errorf("OpenCode configuration file %s changed", name)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return fmt.Errorf("read OpenCode configuration file %s: %w", name, err)
			}
			if !bytes.Equal(data, want) {
				return fmt.Errorf("OpenCode configuration file %s changed", name)
			}
		case name == "node_modules" || name == "skills":
			if !info.IsDir() {
				return fmt.Errorf("OpenCode configuration entry %s is not a directory", name)
			}
		case name == ".gitignore":
			if !info.Mode().IsRegular() {
				return fmt.Errorf("OpenCode configuration entry %s is not a regular file", name)
			}
		default:
			return fmt.Errorf("OpenCode configuration folder holds unexpected entry %q", name)
		}
	}
	return nil
}

func openCodeConfigFiles() map[string][]byte {
	return map[string][]byte{
		"package.json": fmt.Appendf(nil,
			"{\n  \"private\": true,\n  \"dependencies\": {\n    \"@opencode-ai/plugin\": %q\n  }\n}\n",
			acp.OpenCodeVersion,
		),
		"package-lock.json": fmt.Appendf(nil,
			"{\n  \"name\": \"orka-opencode-runtime\",\n  \"lockfileVersion\": 3,\n  \"requires\": true,\n  \"packages\": {\n    \"\": {\n      \"dependencies\": {\n        \"@opencode-ai/plugin\": %q\n      }\n    }\n  }\n}\n",
			acp.OpenCodeVersion,
		),
	}
}

func prepareOpenCodeConfig(paths acp.SessionPaths) error {
	configDir := filepath.Join(paths.Config, "opencode")
	if err := os.MkdirAll(filepath.Join(configDir, "node_modules"), 0o700); err != nil {
		return err
	}
	for name, data := range openCodeConfigFiles() {
		if err := os.WriteFile(filepath.Join(configDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func openCodeSessionConfig(
	model string,
	modelLimits *harnessv2.ModelTokenLimits,
	intent harnessv2.WorkspaceIntent,
	request harnessv2.CreateRuntimeSessionRequest,
	paths acp.SessionPaths,
	proxy ProviderProxyBinding,
) ([]byte, error) {
	if modelLimits == nil {
		return nil, fmt.Errorf("OpenCode model token limits are required")
	}
	if err := modelLimits.Validate(); err != nil {
		return nil, fmt.Errorf("OpenCode model token limits: %w", err)
	}
	providerID, modelID, ok := strings.Cut(strings.TrimSpace(model), "/")
	if !ok || providerID == "" || modelID == "" {
		return nil, fmt.Errorf("OpenCode model must use provider/model form")
	}
	model = providerID + "/" + modelID
	toolPolicy := request.MCPConfiguration.ToolPolicy
	permissions := map[string]any{
		"*":                  openCodePermissionDeny,
		"doom_loop":          openCodePermissionDeny,
		"external_directory": openCodePermissionDeny,
		"list":               openCodePermissionDeny,
		"lsp":                openCodePermissionDeny,
		"question":           openCodePermissionDeny,
		"skill":              openCodePermissionDeny,
		"task":               openCodePermissionDeny,
		"todowrite":          openCodePermissionDeny,
		"webfetch":           openCodePermissionDeny,
		"websearch":          openCodePermissionDeny,
	}
	actingAction := openCodePermissionAllow
	if nativePermissionsAsk(request) {
		actingAction = openCodePermissionAsk
	}
	for _, permission := range []string{openCodeToolBash, openCodeToolGlob, openCodeToolGrep, "read"} {
		switch {
		case !openCodeToolPolicyAllows(toolPolicy, permission):
			permissions[permission] = openCodePermissionDeny
		case permission == openCodeToolBash:
			permissions[permission] = actingAction
		default:
			permissions[permission] = openCodePermissionAllow
		}
	}
	mutationAction := openCodePermissionDeny
	if openCodeMutationPolicyAllows(toolPolicy) {
		mutationAction = actingAction
	}
	for _, permission := range []string{openCodeToolApplyPatch, openCodeToolEdit, openCodeToolWrite} {
		permissions[permission] = mutationAction
	}
	brokeredPermissions, err := openCodeBrokeredPermissions(toolPolicy)
	if err != nil {
		return nil, err
	}
	for permission, allowed := range brokeredPermissions {
		if allowed {
			permissions[permission] = openCodePermissionAllow
		} else {
			permissions[permission] = openCodePermissionDeny
		}
	}
	if permissions["read"] == openCodePermissionAllow {
		permissions["read"] = map[string]string{
			"*":             openCodePermissionAllow,
			"*.env":         openCodePermissionDeny,
			"*.env.*":       openCodePermissionDeny,
			"*.env.example": openCodePermissionAllow,
		}
	}
	if skills := harnessv2.RuntimeSkillNames(request.Profile.Skills); len(skills) > 0 {
		skillPermissions := map[string]string{}
		for _, name := range skills {
			skillPermissions[name] = openCodePermissionAllow
		}
		permissions["skill"] = skillPermissions
		dir, err := nativeSkillsDir(providerKindOpencode, paths)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("OpenCode skills folder %q must be absolute", dir)
		}
		if mutationAction != openCodePermissionAllow || intent == harnessv2.WorkspaceIntentRead || !openCodeUsesApplyPatch(model) {
			externalDirectory := map[string]string{"*": openCodePermissionDeny}
			for _, name := range skills {
				externalDirectory[filepath.Join(dir, name, "*")] = openCodePermissionAllow
			}
			permissions["external_directory"] = externalDirectory
		}
		if mutationAction == openCodePermissionAllow {
			editRules, err := openCodeSkillEditRules(paths.Workspace, dir, skills)
			if err != nil {
				return nil, err
			}
			permissions[openCodeToolEdit] = editRules
		}
	}
	if intent == harnessv2.WorkspaceIntentRead {
		permissions[openCodeToolApplyPatch] = openCodePermissionDeny
		permissions[openCodeToolBash] = openCodePermissionDeny
		permissions[openCodeToolEdit] = openCodePermissionDeny
		permissions[openCodeToolGrep] = openCodePermissionDeny
		permissions[openCodeToolWrite] = openCodePermissionDeny
	}
	instructions := []string{openCodeRootInstructionPath, filepath.Join(paths.Workspace, "AGENTS.md")}
	if request.AgentConfiguration != nil && request.AgentConfiguration.SystemPrompt != "" {
		instructions = append(instructions, filepath.Join(paths.Home, ".orka", "agent-instructions.md"))
	}
	config := map[string]any{
		"agent":             map[string]any{"title": map[string]bool{"disable": true}},
		"$schema":           "https://opencode.ai/config.json",
		"autoupdate":        false,
		"enabled_providers": []string{openCodeProviderID},
		"formatter":         false,
		"instructions":      instructions,
		"lsp":               false,
		"mcp":               map[string]any{},
		"model":             openCodeProviderID + "/" + model,
		"permission":        permissions,
		"plugin":            []string{},
		"share":             "disabled",
		"small_model":       openCodeProviderID + "/" + model,
		"snapshot":          false,
		"subagent_depth":    0,
		"provider": map[string]any{
			openCodeProviderID: map[string]any{
				"env":             []string{},
				protocolNameField: "Orka session proxy",
				"npm":             "@ai-sdk/openai-compatible",
				"whitelist":       []string{model},
				"models": map[string]any{
					model: map[string]any{
						"limit": map[string]int64{
							"context": modelLimits.Context,
							"output":  modelLimits.Output,
						},
					},
				},
				"options": map[string]any{
					"apiKey":  "{env:" + openCodeProviderEnvName + "}",
					"baseURL": proxy.BaseURL,
				},
			},
		},
	}
	if timeout := brokeredWaitCallTimeout(request); timeout > 0 {
		config["experimental"] = map[string]any{"mcp_timeout": timeout.Milliseconds()}
	}
	return json.Marshal(config)
}

func openCodeBrokeredPermissions(policy harnessv2.MCPToolPolicy) (map[string]bool, error) {
	permissions := make(map[string]bool)
	owners := make(map[string]string)
	for _, descriptor := range policy.Tools {
		if !descriptor.Source.Brokered() || descriptor.Forward != nil {
			continue
		}
		name := "orka_" + strings.Map(func(value rune) rune {
			if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
				value >= '0' && value <= '9' || value == '_' || value == '-' {
				return value
			}
			return '_'
		}, descriptor.Name)
		if owner, exists := owners[name]; exists && owner != descriptor.Name {
			return nil, fmt.Errorf("brokered tools %q and %q collide in OpenCode permission name %q", owner, descriptor.Name, name)
		}
		owners[name] = descriptor.Name
		permissions[name] = openCodeToolPolicyAllows(policy, descriptor.Name)
	}
	return permissions, nil
}

func openCodeUsesApplyPatch(model string) bool {
	return strings.Contains(model, "gpt-") && !strings.Contains(model, "oss") && !strings.Contains(model, "gpt-4")
}

func openCodeSkillEditRules(workspace, skillsDir string, skills []string) (map[string]string, error) {
	rules := map[string]string{"*": openCodePermissionAllow}
	for _, name := range skills {
		folder := filepath.Join(skillsDir, name)
		fromWorkspace, err := filepath.Rel(workspace, folder)
		if err != nil {
			return nil, fmt.Errorf("locate OpenCode skill %q from the workspace: %w", name, err)
		}
		for _, relative := range []string{fromWorkspace, strings.TrimPrefix(folder, string(filepath.Separator))} {
			pattern := filepath.ToSlash(filepath.Join(relative, "*"))
			if pattern <= "*" || strings.HasPrefix(pattern, "~") {
				return nil, fmt.Errorf("OpenCode skill %q cannot be protected from edits at %q", name, folder)
			}
			rules[pattern] = openCodePermissionDeny
		}
	}
	return rules, nil
}

func openCodeMutationPolicyAllows(policy harnessv2.MCPToolPolicy) bool {
	mutationPermissions := []string{openCodeToolApplyPatch, openCodeToolEdit, openCodeToolWrite}
	for _, denied := range policy.DisallowedToolNames {
		for _, permission := range mutationPermissions {
			if strings.EqualFold(denied, permission) {
				return false
			}
		}
	}
	for _, permission := range mutationPermissions {
		if openCodeToolPolicyAllows(policy, permission) {
			return true
		}
	}
	return false
}

func openCodeToolPolicyAllows(policy harnessv2.MCPToolPolicy, permission string) bool {
	for _, denied := range policy.DisallowedToolNames {
		if strings.EqualFold(denied, permission) {
			return false
		}
	}
	for _, allowed := range policy.AllowedToolNames {
		if strings.EqualFold(allowed, permission) && policy.Allows(allowed) {
			return true
		}
	}
	return false
}

func openCodeServerPassword(credential string) string {
	digest := sha256.Sum256([]byte("orka-opencode-server\x00" + credential))
	return fmt.Sprintf("%x", digest[:])
}

func openCodeAdapterName() string {
	if runtime.GOARCH == architectureARM64 {
		return "opencode-cli-linux-arm64"
	}
	return "opencode-cli-linux-amd64"
}

func openCodeAdapterDigest() string {
	if runtime.GOARCH == architectureARM64 {
		return "sha256:" + acp.OpenCodeLinuxARM64BinarySHA256
	}
	return "sha256:" + acp.OpenCodeLinuxX64BinarySHA256
}

func prepareCodexHome(paths acp.SessionPaths) error {
	return writeCodexHomeConfig(paths, "")
}

func writeCodexHomeConfig(paths acp.SessionPaths, baseURL string) error {
	if strings.TrimSpace(paths.Home) == "" {
		return fmt.Errorf("codex session home is required")
	}
	dir := filepath.Join(paths.Home, ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	config := codexHomeConfigTOML
	if baseURL != "" {
		provider, err := codexDefaultProviderTOML(baseURL)
		if err != nil {
			return err
		}
		config += provider
	}
	return os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o600)
}

func codexDefaultProviderTOML(baseURL string) (string, error) {
	var builder strings.Builder
	builder.WriteString("model_provider = \"" + codexProviderID + "\"\n")
	definition := codexProviderDefinition(baseURL)
	keys := slices.Sorted(maps.Keys(definition))
	for _, key := range keys {
		encoded, err := json.Marshal(definition[key])
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&builder, "model_providers.%s.%s = %s\n", codexProviderID, key, encoded)
	}
	return builder.String(), nil
}

const codexHomeConfigTOML = `check_for_update_on_startup = false
analytics.enabled = false
features.unbounded_connection_retries = false
features.plugins = false
features.apps = false
features.guardian_approval = false
features.memories = false
otel.exporter = "none"
otel.trace_exporter = "none"
otel.metrics_exporter = "none"
`

func openAIProxyURL(base string) string {
	base = strings.TrimSuffix(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/v1") {
		return base
	}
	return base + "/v1"
}

func defaultProxyBaseURL() string {
	return "http://vekil.vekil-system.svc:1337"
}

func providerUpstreamBaseURL(provider, base string) string {
	base = strings.TrimSuffix(strings.TrimSpace(base), "/")
	if provider == providerKindCodex || provider == providerKindCopilot || provider == providerKindOpencode || provider == providerKindAgentKit || provider == providerKindFoundry {
		return openAIProxyURL(base)
	}
	return base
}

func copilotAdapterIdentity(goarch string) (string, string, error) {
	switch goarch {
	case "amd64":
		return "copilot-cli-linux-amd64", "sha256:" + acp.CopilotCLILinuxX64SHA256, nil
	case "arm64":
		return "copilot-cli-linux-arm64", "sha256:" + acp.CopilotCLILinuxARM64SHA256, nil
	default:
		return "", "", fmt.Errorf("unsupported Copilot runtime architecture %q", goarch)
	}
}

func defaultProtocolLimits() harnessv2.ProtocolLimits {
	maxUpdates := runtimeMaxUpdateEventsPerSecond
	return harnessv2.ProtocolLimits{
		MaxResidentSessions: 10, MaxConcurrentPrompts: 4, MaxRequestBytes: 2 << 20,
		MaxEventLineBytes: 1 << 20, MaxTerminalResultBytes: 1 << 20, MaxBufferedEvents: supervisorMaxBufferedPromptEvents,
		MaxUpdateEventsPerSecond: maxUpdates, MinPromptLeaseMillis: 5_000, MaxPromptLeaseMillis: 120_000,
		MaxPendingPermissions: 32, MaxWorkspaceDeltaBytes: defaultWorkspaceDeltaUploadBytes,
		MaxNativeSessionBytes: harnessv2.DefaultMaxNativeSessionBytes,
	}
}

func permissionTimeoutFromEnv() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(EnvPermissionTimeout))
	if raw == "" {
		return 0, nil
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration", EnvPermissionTimeout)
	}
	if err := acp.ValidatePermissionTimeout(timeout); err != nil {
		return 0, fmt.Errorf("%s: %w", EnvPermissionTimeout, err)
	}
	return timeout, nil
}

const maxRuntimeCapacity = 1000

func applyCapacityFromEnv(limits *harnessv2.ProtocolLimits) error {
	sessions, err := optionalCapacityFromEnv(EnvMaxResidentSessions, limits.MaxResidentSessions)
	if err != nil {
		return err
	}
	prompts, err := optionalCapacityFromEnv(EnvMaxConcurrentPrompts, limits.MaxConcurrentPrompts)
	if err != nil {
		return err
	}
	if prompts > sessions {
		return fmt.Errorf("%s cannot exceed %s", EnvMaxConcurrentPrompts, EnvMaxResidentSessions)
	}
	limits.MaxResidentSessions, limits.MaxConcurrentPrompts = sessions, prompts
	return nil
}

func optionalCapacityFromEnv(name string, fallback uint32) (uint32, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > maxRuntimeCapacity {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d", name, maxRuntimeCapacity)
	}
	return uint32(value), nil
}

func nativeSessionMaxBytesFromEnv() (int, error) {
	raw := strings.TrimSpace(os.Getenv(EnvNativeSessionMaxBytes))
	if raw == "" {
		return harnessv2.DefaultMaxNativeSessionBytes, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", EnvNativeSessionMaxBytes)
	}
	limit, err = harnessv2.NormalizeNativeSessionMaxBytes(limit)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", EnvNativeSessionMaxBytes, err)
	}
	return limit, nil
}

func workspaceArtifactDownloadLimitFromEnv() (int64, error) {
	raw := strings.TrimSpace(os.Getenv(EnvWorkspaceArtifactMaxBytes))
	if raw == "" {
		return 0, fmt.Errorf("%s is required when the artifact API is configured", EnvWorkspaceArtifactMaxBytes)
	}
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", EnvWorkspaceArtifactMaxBytes)
	}
	return limit, nil
}

func requiredEnv(name string) string { return strings.TrimSpace(os.Getenv(name)) }

func toolboxesFromEnv() ([]harnessv2.RuntimeToolbox, error) {
	raw := strings.TrimSpace(os.Getenv(EnvToolboxes))
	if raw == "" {
		return nil, nil
	}
	var toolboxes []harnessv2.RuntimeToolbox
	if err := json.Unmarshal([]byte(raw), &toolboxes); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvToolboxes, err)
	}
	if len(toolboxes) == 0 {
		return nil, nil
	}
	if err := harnessv2.ValidateRuntimeToolboxes(toolboxes); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvToolboxes, err)
	}
	return toolboxes, nil
}

func modelTokenLimitsFromEnv() (*harnessv2.ModelTokenLimits, error) {
	contextValue := strings.TrimSpace(os.Getenv(EnvModelContextLimit))
	outputValue := strings.TrimSpace(os.Getenv(EnvModelOutputLimit))
	if contextValue == "" && outputValue == "" {
		return nil, nil
	}
	if contextValue == "" || outputValue == "" {
		return nil, fmt.Errorf("%s and %s must be set together", EnvModelContextLimit, EnvModelOutputLimit)
	}
	contextLimit, err := strconv.ParseInt(contextValue, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", EnvModelContextLimit)
	}
	outputLimit, err := strconv.ParseInt(outputValue, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", EnvModelOutputLimit)
	}
	limits := &harnessv2.ModelTokenLimits{Context: contextLimit, Output: outputLimit}
	if err := limits.Validate(); err != nil {
		return nil, fmt.Errorf("model token limits: %w", err)
	}
	return limits, nil
}

func parsePositiveUint(name, value string) (uint64, error) {
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || parsed == 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func parsePositiveInt(name, value string) (int, error) {
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func readRequiredSecret(fileEnvName, bootstrapEnvName string) (string, error) {
	value := strings.TrimSpace(os.Getenv(bootstrapEnvName))
	_ = os.Unsetenv(bootstrapEnvName)
	if strings.TrimSpace(os.Getenv(fileEnvName)) != "" {
		return readRequiredSecretFile(fileEnvName)
	}
	if value == "" {
		return "", fmt.Errorf("%s must name an absolute file, or %s must carry the read-once bootstrap secret", fileEnvName, bootstrapEnvName)
	}
	return value, nil
}

func readRequiredSecretFile(envName string) (string, error) {
	path := requiredEnv(envName)
	if path == "" || !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must name an absolute file", envName)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", envName, err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%s file is empty", envName)
	}
	return value, nil
}

func nativeInstructionProjection(provider, prompt string) *acp.InstructionProjection {
	if prompt == "" {
		return nil
	}
	switch provider {
	case providerKindCopilot:
		return &acp.InstructionProjection{RelativePath: ".copilot/copilot-instructions.md", Content: prompt}
	case providerKindOpencode:
		return &acp.InstructionProjection{RelativePath: ".orka/agent-instructions.md", Content: prompt}
	default:
		return nil
	}
}

var operatorAccessPlatform = runtime.GOOS == "linux"

func operatorAccessSupported(providerKind string, euid int) bool {
	return operatorAccessPlatform && euid == 0 && !isExternalACPProvider(providerKind)
}

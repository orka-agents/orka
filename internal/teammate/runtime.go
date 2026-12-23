package teammate

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const RuntimeReadToolName = "teammate_read"

const (
	runtimeRememberToolName       = "remember"
	runtimeDefaultMaxTurns  int32 = 50
)

type RuntimeReason string

const (
	RuntimeReasonNotReady           RuntimeReason = "RuntimeNotReady"
	RuntimeReasonIncompatible       RuntimeReason = "RuntimeIncompatible"
	RuntimeReasonShellRequired      RuntimeReason = "RuntimeShellRequired"
	RuntimeReasonUnsafePermissions  RuntimeReason = "RuntimeUnsafePermissions"
	RuntimeReasonToolNotAllowed     RuntimeReason = "RuntimeToolNotAllowed"
	RuntimeReasonHostedToolsUnknown RuntimeReason = "RuntimeHostedToolsUnknown"
	RuntimeReasonHostedToolsPresent RuntimeReason = "RuntimeHostedToolsPresent"
)

type RuntimeError struct {
	Reason  RuntimeReason
	Message string
}

func (e *RuntimeError) Error() string { return e.Message }

func runtimeErrorf(reason RuntimeReason, format string, args ...any) error {
	return &RuntimeError{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

type RuntimeRequest struct {
	Agent          *corev1alpha1.Agent
	Runtime        *corev1alpha1.AgentRuntime
	Tools          []corev1alpha1.Tool
	WorkspaceFiles bool
}

type RuntimePolicy struct {
	ProviderKind  string
	External      bool
	ProfileDigest string
	NativeTools   []string
	BrokeredTools []string
	Withheld      []string
	MaxTurns      *int32
}

type RuntimeDispatch struct {
	Profile             harnessv2.RuntimeProfile
	Capabilities        harnessv2.CapabilitiesResponse
	Configuration       harnessv2.MCPPolicyConfiguration
	ProviderHostedTools []string
}

var runtimeFileTools = map[corev1alpha1.AgentRuntimeType][]string{
	corev1alpha1.AgentRuntimeClaude:   {readGlob, readGrep, nativeRead},
	corev1alpha1.AgentRuntimeCopilot:  {readGlob, readGrep, nativeRead},
	corev1alpha1.AgentRuntimeOpencode: {readGlob, nativeRead},
}

var runtimeBrokeredOnlyAdapters = map[string]string{
	"agentkit": "agentkit-serve-acp",
	"foundry":  "foundry-serve-acp",
}

func CheckRuntime(request RuntimeRequest) (RuntimePolicy, error) {
	if err := checkRuntimeAgent(request.Agent); err != nil {
		return RuntimePolicy{}, err
	}
	if request.Agent.Spec.Runtime.RuntimeRef != nil {
		return externalRuntimePolicy(request)
	}
	return builtInRuntimePolicy(request)
}

func CheckProviderHostedTools(tools []string) error {
	if tools == nil {
		return runtimeErrorf(RuntimeReasonHostedToolsUnknown, "runtime does not report its provider-hosted tools")
	}
	if len(tools) > 0 {
		return runtimeErrorf(RuntimeReasonHostedToolsPresent, "runtime reports %d provider-hosted tools outside the broker", len(tools))
	}
	return nil
}

func (p RuntimePolicy) AllowedTools() []string {
	allowed := make([]string, 0, len(p.NativeTools)+len(p.BrokeredTools))
	allowed = append(allowed, p.NativeTools...)
	allowed = append(allowed, p.BrokeredTools...)
	slices.Sort(allowed)
	return slices.Compact(allowed)
}

func (p RuntimePolicy) TaskRuntime() *corev1alpha1.AgentRuntimeSpec {
	runtime := &corev1alpha1.AgentRuntimeSpec{AllowedTools: p.AllowedTools()}
	if p.External {
		return runtime
	}
	allowBash := false
	runtime.AllowBash = &allowBash
	if p.MaxTurns != nil {
		turns := *p.MaxTurns
		runtime.MaxTurns = &turns
	}
	return runtime
}

func (p RuntimePolicy) CheckDispatch(dispatch RuntimeDispatch) error {
	if err := p.checkDispatchProfile(dispatch.Profile, dispatch.Capabilities); err != nil {
		return err
	}
	if err := p.checkDispatchConfiguration(dispatch.Configuration, dispatch.Profile); err != nil {
		return err
	}
	return CheckProviderHostedTools(dispatch.ProviderHostedTools)
}

func (p RuntimePolicy) AuthorizeCall(descriptor harnessv2.MCPToolDescriptor) error {
	if !descriptor.Source.Brokered() {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "tool %q is not brokered", descriptor.Name)
	}
	return p.checkTool(descriptor)
}

func checkRuntimeAgent(agent *corev1alpha1.Agent) error {
	if agent == nil {
		return runtimeErrorf(RuntimeReasonNotReady, "Agent is not resolved")
	}
	if !agent.DeletionTimestamp.IsZero() {
		return runtimeErrorf(RuntimeReasonNotReady, "Agent %q is being deleted", agent.Name)
	}
	runtime := agent.Spec.Runtime
	if runtime == nil {
		return runtimeErrorf(RuntimeReasonIncompatible, "Agent %q does not use an ACP runtime", agent.Name)
	}
	if (runtime.Type != "") == (runtime.RuntimeRef != nil) {
		return runtimeErrorf(RuntimeReasonIncompatible, "Agent %q must select exactly one of runtime.type or runtime.runtimeRef", agent.Name)
	}
	if len(agent.Spec.Skills) > 0 || len(runtime.Skills) > 0 {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Agent %q declares skills, which add an implicit native tool", agent.Name)
	}
	if len(runtime.Toolboxes) > 0 {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Agent %q declares command-line toolboxes", agent.Name)
	}
	for _, tool := range agent.Spec.Tools {
		if tool.Enabled == nil || *tool.Enabled {
			return runtimeErrorf(RuntimeReasonToolNotAllowed, "Agent %q enables tool %q outside the Teammate purview", agent.Name, tool.Name)
		}
	}
	if coordination := agent.Spec.Coordination; coordination != nil &&
		(coordination.Enabled || coordination.Autonomous || len(coordination.AllowedAgents) > 0 ||
			len(coordination.ApprovalRequiredTools) > 0 || len(coordination.DelegatedGatewayTools) > 0) {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Agent %q configures coordination", agent.Name)
	}
	return nil
}

func builtInRuntimePolicy(request RuntimeRequest) (RuntimePolicy, error) {
	runtime := request.Agent.Spec.Runtime
	if request.Runtime != nil {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "built-in runtime %q must not resolve an AgentRuntime", runtime.Type)
	}
	if runtime.ContractVersion != nil && *runtime.ContractVersion != corev1alpha1.AgentRuntimeContractHarnessV2 {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "built-in runtime %q requires contractVersion %s", runtime.Type, corev1alpha1.AgentRuntimeContractHarnessV2)
	}
	if runtimeRequiresShell(string(runtime.Type)) {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonShellRequired, "runtime %q requires a native shell in every session", runtime.Type)
	}
	files, supported := runtimeFileTools[runtime.Type]
	if !supported {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "runtime %q has no enforceable shell-free policy", runtime.Type)
	}
	granted, err := grantedRuntimeTools(request)
	if err != nil {
		return RuntimePolicy{}, err
	}
	if !request.WorkspaceFiles {
		files = nil
	}
	native, withheldNative := applyRuntimeCeiling(runtime.Ceiling, files)
	brokered, withheldBrokered := applyRuntimeCeiling(runtime.Ceiling, granted)
	return RuntimePolicy{
		ProviderKind:  string(runtime.Type),
		NativeTools:   native,
		BrokeredTools: brokered,
		Withheld:      append(withheldNative, withheldBrokered...),
		MaxTurns:      RuntimeMaxTurns(runtime),
	}, nil
}

func externalRuntimePolicy(request RuntimeRequest) (RuntimePolicy, error) {
	runtime := request.Runtime
	if runtime == nil {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonNotReady, "referenced AgentRuntime is not resolved")
	}
	agent := request.Agent
	if runtime.Name == "" || runtime.Name != strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) || runtime.Namespace != agent.Namespace {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "resolved AgentRuntime does not match the Agent %q runtimeRef", agent.Name)
	}
	registered, err := agentruntimepolicy.PolicyForRuntime(runtime)
	if err != nil {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "%v", err)
	}
	capabilities := runtime.Spec.Capabilities
	if err := checkRegisteredRuntimePermissions(runtime.Name, registered, capabilities); err != nil {
		return RuntimePolicy{}, err
	}
	granted, err := grantedRuntimeTools(request)
	if err != nil {
		return RuntimePolicy{}, err
	}
	for _, name := range registered.AllowedTools {
		if !slices.Contains(granted, name) {
			return RuntimePolicy{}, runtimeErrorf(RuntimeReasonToolNotAllowed, "AgentRuntime %q exposes tool %q outside the Teammate purview", runtime.Name, name)
		}
		if slices.Contains(registered.DisallowedTools, name) {
			return RuntimePolicy{}, runtimeErrorf(RuntimeReasonIncompatible, "AgentRuntime %q both allows and denies tool %q", runtime.Name, name)
		}
	}
	allowed, excess := applyRuntimeCeiling(agent.Spec.Runtime.Ceiling, registered.AllowedTools)
	if len(excess) > 0 {
		return RuntimePolicy{}, runtimeErrorf(RuntimeReasonToolNotAllowed, "AgentRuntime %q exposes tool %q above the Agent ceiling", runtime.Name, excess[0])
	}
	if err := checkRegisteredRuntimeReady(runtime); err != nil {
		return RuntimePolicy{}, err
	}
	return RuntimePolicy{
		ProviderKind:  registered.ProviderKind,
		External:      true,
		ProfileDigest: capabilities.Profile.Digest,
		NativeTools:   []string{},
		BrokeredTools: allowed,
		Withheld: slices.DeleteFunc(granted, func(name string) bool {
			return slices.Contains(allowed, name)
		}),
	}, nil
}

func checkRegisteredRuntimePermissions(
	name string,
	registered *agentruntimepolicy.RuntimeRefPolicy,
	capabilities *corev1alpha1.AgentRuntimeCapabilitiesSpec,
) error {
	adapterName := capabilities.Profile.AdapterName
	if runtimeRequiresShell(registered.ProviderKind) || runtimeRequiresShell(adapterName) {
		return runtimeErrorf(RuntimeReasonShellRequired, "AgentRuntime %q requires a native shell in every session", name)
	}
	adapter, supported := runtimeBrokeredOnlyAdapters[registered.ProviderKind]
	if !supported || adapter != adapterName {
		return runtimeErrorf(RuntimeReasonIncompatible, "AgentRuntime %q provider and adapter have no enforceable shell-free policy", name)
	}
	if registered.AllowBash {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "AgentRuntime %q allows Bash", name)
	}
	if len(capabilities.MCPPolicy.ApprovalRequiredTools) > 0 {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "AgentRuntime %q requires tool approvals, which a Teammate turn cannot delegate", name)
	}
	if err := capabilities.ValidateStrictWorkspaceIntent(corev1alpha1.WorkspaceIntentRead); err != nil {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "AgentRuntime %q: %v", name, err)
	}
	return nil
}

func checkRegisteredRuntimeReady(runtime *corev1alpha1.AgentRuntime) error {
	observed := runtime.Status.ObservedCapabilities
	if !runtime.DeletionTimestamp.IsZero() || !runtime.Status.Ready ||
		runtime.Status.ObservedGeneration != runtime.Generation || observed == nil {
		return runtimeErrorf(RuntimeReasonNotReady, "AgentRuntime %q has not passed conformance at its current generation", runtime.Name)
	}
	capabilities := runtime.Spec.Capabilities
	if observed.RuntimeInstanceID == "" || observed.RuntimeInstanceID != capabilities.RuntimeInstanceID ||
		observed.RuntimeProfileDigest == "" || observed.RuntimeProfileDigest != capabilities.Profile.Digest {
		return runtimeErrorf(RuntimeReasonNotReady, "AgentRuntime %q does not have the registered instance and profile", runtime.Name)
	}
	if observed.WorkspaceGovernance == nil || !observed.WorkspaceGovernance.Strict() {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "AgentRuntime %q does not advertise strict workspace governance", runtime.Name)
	}
	return nil
}

func grantedRuntimeTools(request RuntimeRequest) ([]string, error) {
	granted := make([]string, 0, len(request.Tools)+1)
	granted = append(granted, RuntimeReadToolName)
	for i := range request.Tools {
		if err := checkRuntimeTool(request.Agent.Namespace, &request.Tools[i]); err != nil {
			return nil, err
		}
		granted = append(granted, request.Tools[i].Name)
	}
	slices.Sort(granted)
	return slices.Compact(granted), nil
}

func checkRuntimeTool(namespace string, tool *corev1alpha1.Tool) error {
	if tool.Namespace != namespace || len(validation.IsDNS1123Subdomain(tool.Name)) > 0 || runtimeToolNameReserved(tool.Name) {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Tool %q cannot be identified as a brokered custom tool", tool.Name)
	}
	if !tool.DeletionTimestamp.IsZero() {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Tool %q is being deleted", tool.Name)
	}
	if tool.Spec.BrokeredToolClass != corev1alpha1.AgentRuntimeBrokeredToolClassRead {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Tool %q does not declare brokeredToolClass read", tool.Name)
	}
	if tool.Spec.MCP != nil && tool.Spec.MCP.Remote != nil {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Tool %q uses a remote MCP server, which ACP runtimes cannot broker", tool.Name)
	}
	if http := tool.Spec.HTTP; http != nil && (http.Forward != nil || http.GatewayTaskPass) {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "Tool %q forwards client requests or gateway authority", tool.Name)
	}
	return nil
}

func runtimeToolNameReserved(name string) bool {
	if name == runtimeRememberToolName {
		return true
	}
	return slices.ContainsFunc([]corev1alpha1.AgentRuntimeType{
		corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCodex,
		corev1alpha1.AgentRuntimeCopilot, corev1alpha1.AgentRuntimeOpencode,
	}, func(kind corev1alpha1.AgentRuntimeType) bool {
		return acp.IsBuiltInRuntimeNativeTool(string(kind), name)
	})
}

func runtimeRequiresShell(identity string) bool {
	return strings.Contains(strings.ToLower(identity), string(corev1alpha1.AgentRuntimeCodex))
}

func applyRuntimeCeiling(ceiling *corev1alpha1.AgentRuntimeCeiling, names []string) (allowed, withheld []string) {
	allowed = make([]string, 0, len(names))
	for _, name := range names {
		if ceiling == nil || ceiling.AllowedTools == nil || slices.ContainsFunc(ceiling.AllowedTools, func(entry string) bool {
			return strings.EqualFold(strings.TrimSpace(entry), name)
		}) {
			allowed = append(allowed, name)
			continue
		}
		withheld = append(withheld, name)
	}
	return allowed, withheld
}

func RuntimeMaxTurns(runtime *corev1alpha1.AgentCLIRuntime) *int32 {
	if runtime.Ceiling == nil || runtime.Ceiling.MaxTurns == nil {
		return nil
	}
	turns := runtimeDefaultMaxTurns
	if runtime.DefaultMaxTurns != nil {
		turns = *runtime.DefaultMaxTurns
	}
	turns = min(turns, *runtime.Ceiling.MaxTurns)
	return &turns
}

func (p RuntimePolicy) checkDispatchProfile(
	profile harnessv2.RuntimeProfile,
	capabilities harnessv2.CapabilitiesResponse,
) error {
	if p.ProviderKind == "" || profile.ProviderKind != p.ProviderKind ||
		!slices.Contains(capabilities.Provider.ProviderKinds, p.ProviderKind) {
		return runtimeErrorf(RuntimeReasonIncompatible, "selected runtime does not serve the checked provider")
	}
	if err := profile.Validate(); err != nil {
		return runtimeErrorf(RuntimeReasonIncompatible, "selected runtime profile is invalid: %v", err)
	}
	digest, err := harnessv2.CanonicalProfileDigest(profile)
	if err != nil {
		return runtimeErrorf(RuntimeReasonIncompatible, "selected runtime profile has no canonical digest: %v", err)
	}
	if capabilities.RuntimeProfileDigest != digest || (p.External && p.ProfileDigest != string(digest)) {
		return runtimeErrorf(RuntimeReasonIncompatible, "selected runtime does not serve the checked profile")
	}
	if profile.WorkspaceIntent != harnessv2.WorkspaceIntentRead {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "selected runtime profile is not read-only")
	}
	if len(profile.Toolboxes) > 0 || len(profile.Skills) > 0 {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "selected runtime profile adds toolboxes or skills")
	}
	if !capabilities.WorkspaceGovernance.Strict() || !capabilities.Provider.SupportsTools {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "selected runtime does not enforce brokered tools")
	}
	return nil
}

func (p RuntimePolicy) checkDispatchConfiguration(
	configuration harnessv2.MCPPolicyConfiguration,
	profile harnessv2.RuntimeProfile,
) error {
	tools := configuration.ToolPolicy
	if tools.AllowedToolNames == nil || tools.AllowBash {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "effective tool policy is unrestricted or allows Bash")
	}
	if configuration.NativePermissions != harnessv2.NativePermissionsPreapproved || len(configuration.ApprovalPolicy.RequiredTools) > 0 {
		return runtimeErrorf(RuntimeReasonUnsafePermissions, "effective tool policy depends on approvals")
	}
	if err := configuration.ValidateProfile(profile); err != nil {
		return runtimeErrorf(RuntimeReasonIncompatible, "effective tool policy does not match the selected runtime: %v", err)
	}
	for _, name := range tools.AllowedToolNames {
		if !slices.Contains(p.BrokeredTools, name) && !p.grantsNative(name) {
			return runtimeErrorf(RuntimeReasonToolNotAllowed, "effective tool policy adds tool %q", name)
		}
	}
	for _, descriptor := range tools.Tools {
		if err := p.checkTool(descriptor); err != nil {
			return err
		}
	}
	return nil
}

func (p RuntimePolicy) checkTool(descriptor harnessv2.MCPToolDescriptor) error {
	granted := false
	switch descriptor.Source {
	case harnessv2.MCPToolSourceProviderNative:
		granted = p.grantsNative(descriptor.Name)
	case harnessv2.MCPToolSourceBrokeredBuiltin:
		granted = descriptor.Name == RuntimeReadToolName && slices.Contains(p.BrokeredTools, descriptor.Name)
	case harnessv2.MCPToolSourceBrokeredCustom:
		granted = descriptor.Name != RuntimeReadToolName && slices.Contains(p.BrokeredTools, descriptor.Name)
	}
	if !granted {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "tool %q is outside the Teammate purview", descriptor.Name)
	}
	if descriptor.Effect != harnessv2.MCPToolEffectReadOnly || descriptor.Forward != nil {
		return runtimeErrorf(RuntimeReasonToolNotAllowed, "tool %q is not a read-only tool", descriptor.Name)
	}
	return nil
}

func (p RuntimePolicy) grantsNative(name string) bool {
	return slices.ContainsFunc(p.NativeTools, func(native string) bool { return strings.EqualFold(native, name) })
}

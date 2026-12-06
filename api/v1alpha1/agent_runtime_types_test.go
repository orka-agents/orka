/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

const (
	testAgentRuntimeControllerKey  = "controller-token"
	testAgentRuntimeCapabilityKey  = "capability-secret"
	testAgentRuntimeInstanceID     = "runtime-instance-1"
	testAgentRuntimeAuthSecretName = "runtime-auth"
)

func TestTaskTypeConstants(t *testing.T) {
	tests := []struct {
		name     string
		constant TaskType
		want     string
	}{
		{"container", TaskTypeContainer, "container"},
		{"ai", TaskTypeAI, "ai"},
		{"agent", TaskTypeAgent, "agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if string(tt.constant) != tt.want {
				t.Errorf("TaskType constant %s = %q, want %q", tt.name, tt.constant, tt.want)
			}
		})
	}
}

func TestAgentRuntimeTypeConstants(t *testing.T) {
	tests := []struct {
		name     string
		constant AgentRuntimeType
		want     string
	}{
		{"copilot", AgentRuntimeCopilot, "copilot"},
		{"claude", AgentRuntimeClaude, "claude"},
		{"codex", AgentRuntimeCodex, "codex"},
		{"opencode", AgentRuntimeOpencode, "opencode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if string(tt.constant) != tt.want {
				t.Errorf("AgentRuntimeType %s = %q, want %q", tt.name, tt.constant, tt.want)
			}
		})
	}
}

func readTaskTypesSource(t *testing.T) []byte {
	t.Helper()
	_, testFile, _, ok := goruntime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	paths := []string{filepath.Join(filepath.Dir(testFile), "task_types.go"), "task_types.go"}
	var lastErr error
	for _, path := range paths {
		source, err := os.ReadFile(path)
		if err == nil {
			return source
		}
		lastErr = err
	}
	t.Fatalf("read task_types.go: %v", lastErr)
	return nil
}

func TestAgentRuntimeTypeKubebuilderEnumIncludesSupportedBuiltIns(t *testing.T) {
	source := readTaskTypesSource(t)
	const marker = "// +kubebuilder:validation:Enum=claude;codex;copilot"
	if !strings.Contains(string(source), marker) {
		t.Fatalf("AgentRuntimeType marker does not include all supported built-ins: want %q", marker)
	}
}

func TestAgentPromptImmutabilityMarkerHandlesOmittedPrompt(t *testing.T) {
	source := readTaskTypesSource(t)
	const marker = "has(self.prompt) == has(oldSelf.prompt)"
	if !strings.Contains(string(source), marker) {
		t.Fatalf("agent prompt immutability marker is not presence-aware: want %q", marker)
	}
}

func TestAgentCLIRuntimeJSONPreservesExplicitEmptyAllowedTools(t *testing.T) {
	omitted, err := json.Marshal(AgentCLIRuntime{Type: AgentRuntimeOpencode})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(omitted), `"defaultAllowedTools"`) {
		t.Fatalf("omitted runtime JSON = %s, want no defaultAllowedTools field", omitted)
	}

	explicit, err := json.Marshal(AgentCLIRuntime{
		Type:                   AgentRuntimeOpencode,
		DefaultAllowedTools:    []string{},
		DefaultReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(explicit), `"defaultAllowedTools":[]`) {
		t.Fatalf("explicit empty runtime JSON = %s, want defaultAllowedTools:[]", explicit)
	}
	var roundTrip AgentCLIRuntime
	if err := json.Unmarshal(explicit, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.DefaultAllowedTools == nil || len(roundTrip.DefaultAllowedTools) != 0 {
		t.Fatalf("round-trip defaultAllowedTools = %#v, want explicit empty slice", roundTrip.DefaultAllowedTools)
	}
	if roundTrip.DefaultReasoningEffort != "high" {
		t.Fatalf("round-trip defaultReasoningEffort = %q, want high", roundTrip.DefaultReasoningEffort)
	}
}

func TestAgentRuntimeCRDSpecFields(t *testing.T) {
	strict := AgentRuntimeWorkspaceGovernanceCapabilities{
		Mode:                            AgentRuntimeWorkspaceGovernanceStrict,
		OrkaOwnedWorkspaceDeltas:        true,
		PromptScopedBrokerAuthorization: true,
		NoDirectSCMPublication:          true,
		OrkaOwnedCleanRoomPublication:   true,
		ExactInstanceFencing:            true,
		DuplicateSafeMutations:          true,
		CancellationSettlement:          true,
	}
	runtime := AgentRuntime{
		Spec: AgentRuntimeRegistrySpec{
			ContractVersion: new(AgentRuntimeContractHarnessV2),
			Deployment: AgentRuntimeDeploymentSpec{
				Mode:     AgentRuntimeDeploymentModeExternalEndpoint,
				Endpoint: "https://runtime.example.com",
			},
			ClientAuth: AgentRuntimeClientAuth{
				ControllerBearerTokenSecretRef: &AgentRuntimeSecretKeyReference{Name: testAgentRuntimeAuthSecretName, Key: testAgentRuntimeControllerKey},
				OperationCapabilitySecretRef:   &AgentRuntimeSecretKeyReference{Name: testAgentRuntimeAuthSecretName, Key: testAgentRuntimeCapabilityKey},
			},
			Capabilities: &AgentRuntimeCapabilitiesSpec{
				RuntimeInstanceID: testAgentRuntimeInstanceID,
				Profile: &AgentRuntimeProfileSpec{
					Digest: "sha256:" + strings.Repeat("a", 64), DigestSchemaVersion: 1,
					ACPProfile: "acp.v1", AdapterName: "codex", AdapterDigest: "sha256:" + strings.Repeat("b", 64),
					ProviderKind: "codex", Model: "gpt-test",
					AgentConfigurationDigest: "sha256:" + strings.Repeat("c", 64),
					ToolPolicyDigest:         "sha256:" + strings.Repeat("d", 64), ApprovalPolicyDigest: "sha256:" + strings.Repeat("e", 64),
					MCPConfigurationDigest: "sha256:" + strings.Repeat("f", 64), WorkspaceIntent: WorkspaceIntentRead,
					ProxyCredentialRole: "provider-proxy", ProxyCredentialScope: "session-and-prompt", ResourceClass: "standard",
				},
				Limits: &AgentRuntimeProtocolLimits{
					MaxResidentSessions: 10, MaxConcurrentPrompts: 4, MaxRequestBytes: 1 << 20,
					MaxEventLineBytes: 1 << 20, MaxTerminalResultBytes: 1 << 20, MaxBufferedEvents: 256,
					MaxUpdateEventsPerSecond: 100, MinPromptLeaseMillis: 5000, MaxPromptLeaseMillis: 120000,
					MaxPendingPermissions: 32, MaxWorkspaceDeltaBytes: 512 << 20,
				},
				SupportsDrain:       true,
				WorkspaceGovernance: &strict,
			},
		},
	}
	if runtime.RegisteredContractVersion() != AgentRuntimeContractHarnessV2 {
		t.Fatalf("ContractVersion = %q", runtime.RegisteredContractVersion())
	}
	if runtime.Spec.ClientAuth.ControllerBearerTokenSecretRef.Key != testAgentRuntimeControllerKey ||
		runtime.Spec.ClientAuth.OperationCapabilitySecretRef.Key != testAgentRuntimeCapabilityKey {
		t.Fatalf("ClientAuth = %#v", runtime.Spec.ClientAuth)
	}
	if !runtime.Spec.Capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentRead) {
		t.Fatal("strict read profile was not eligible for strict read intent")
	}
	if runtime.Spec.Capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentWrite) {
		t.Fatal("exact read profile was incorrectly eligible for strict write intent")
	}
}

func TestAgentRuntimeWriteIntentRequiresPublicationFinalization(t *testing.T) {
	capabilities := AgentRuntimeCapabilitiesSpec{
		Profile: &AgentRuntimeProfileSpec{WorkspaceIntent: WorkspaceIntentWrite},
		WorkspaceGovernance: &AgentRuntimeWorkspaceGovernanceCapabilities{
			Mode: AgentRuntimeWorkspaceGovernanceStrict, OrkaOwnedWorkspaceDeltas: true, PromptScopedBrokerAuthorization: true,
			NoDirectSCMPublication: true, OrkaOwnedCleanRoomPublication: true, ExactInstanceFencing: true,
			DuplicateSafeMutations: true, CancellationSettlement: true,
		},
	}
	if capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentWrite) {
		t.Fatal("write runtime without publication finalization was strict-write eligible")
	}
	if err := capabilities.ValidateStrictWorkspaceIntent(WorkspaceIntentWrite); err == nil || !strings.Contains(err.Error(), "publication finalization") {
		t.Fatalf("ValidateStrictWorkspaceIntent(write) = %v, want publication-finalization rejection", err)
	}
	capabilities.SupportsPublicationFinalization = true
	if !capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentWrite) {
		t.Fatal("write runtime with publication finalization was not strict-write eligible")
	}
	if err := capabilities.ValidateStrictWorkspaceIntent(WorkspaceIntentWrite); err != nil {
		t.Fatalf("ValidateStrictWorkspaceIntent(write) = %v", err)
	}
}

func TestAgentRuntimeTrustedNonGovernedIsNeverStrictEligible(t *testing.T) {
	capabilities := AgentRuntimeCapabilitiesSpec{
		Profile: &AgentRuntimeProfileSpec{WorkspaceIntent: WorkspaceIntentRead},
		WorkspaceGovernance: &AgentRuntimeWorkspaceGovernanceCapabilities{
			Mode:    AgentRuntimeWorkspaceGovernanceTrusted,
			Trusted: true,
		},
	}
	if capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentRead) || capabilities.SupportsStrictWorkspaceIntent(WorkspaceIntentWrite) {
		t.Fatal("trusted non-governed runtime was eligible for strict workspace intent")
	}
	for _, intent := range []WorkspaceIntent{WorkspaceIntentRead, WorkspaceIntentWrite} {
		if err := capabilities.ValidateStrictWorkspaceIntent(intent); err == nil || !strings.Contains(err.Error(), "trusted-non-governed") {
			t.Fatalf("ValidateStrictWorkspaceIntent(%q) = %v, want explicit trusted rejection", intent, err)
		}
	}
}

func TestAgentRuntimeV1CapabilityFieldsAreAbsentFromSerializedCRDSurface(t *testing.T) {
	digest := func(char string) string { return "sha256:" + strings.Repeat(char, 64) }
	profile := AgentRuntimeProfileSpec{
		Digest: digest("a"), DigestSchemaVersion: 1, ACPProfile: "acp.v1", AdapterName: "codex", AdapterDigest: digest("b"),
		ProviderKind: "codex", Model: "gpt-test", AgentConfigurationDigest: digest("c"), ToolPolicyDigest: digest("d"),
		ApprovalPolicyDigest: digest("e"), MCPConfigurationDigest: digest("f"), WorkspaceIntent: WorkspaceIntentRead,
		ProxyCredentialRole: "provider-proxy", ProxyCredentialScope: "model:gpt-test", ResourceClass: "standard",
	}
	claims := AgentRuntimeWorkspaceGovernanceCapabilities{
		Mode: AgentRuntimeWorkspaceGovernanceStrict, OrkaOwnedWorkspaceDeltas: true, PromptScopedBrokerAuthorization: true,
		NoDirectSCMPublication: true, OrkaOwnedCleanRoomPublication: true, ExactInstanceFencing: true,
		DuplicateSafeMutations: true, CancellationSettlement: true,
	}
	limits := AgentRuntimeProtocolLimits{
		MaxResidentSessions: 10, MaxConcurrentPrompts: 4, MaxRequestBytes: 1 << 20, MaxEventLineBytes: 1 << 20,
		MaxTerminalResultBytes: 1 << 20, MaxBufferedEvents: 256, MaxUpdateEventsPerSecond: 100,
		MinPromptLeaseMillis: 5000, MaxPromptLeaseMillis: 120000, MaxPendingPermissions: 32, MaxWorkspaceDeltaBytes: 100 << 20,
	}
	spec := AgentRuntimeRegistrySpec{
		ContractVersion: new(AgentRuntimeContractHarnessV2),
		ClientAuth: AgentRuntimeClientAuth{
			ControllerBearerTokenSecretRef: &AgentRuntimeSecretKeyReference{Name: testAgentRuntimeAuthSecretName, Key: testAgentRuntimeControllerKey},
			OperationCapabilitySecretRef:   &AgentRuntimeSecretKeyReference{Name: testAgentRuntimeAuthSecretName, Key: testAgentRuntimeCapabilityKey},
		},
		Capabilities: &AgentRuntimeCapabilitiesSpec{RuntimeInstanceID: testAgentRuntimeInstanceID, Profile: &profile, Limits: &limits, SupportsDrain: true, WorkspaceGovernance: &claims},
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	serialized := string(encoded)
	for _, forbidden := range []string{"orka.harness.v1", "bearerTokenSecretRef", "toolExecutionModes", "brokeredToolClasses", "supportsContinuation", "supportsRuntimeSessions", "supportsArtifacts"} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("serialized AgentRuntime still contains v1-only field %q: %s", forbidden, serialized)
		}
	}
	for _, required := range []string{"orka.harness.v2", "controllerBearerTokenSecretRef", "operationCapabilitySecretRef", "runtimeInstanceID", "workspaceGovernance"} {
		if !strings.Contains(serialized, required) {
			t.Fatalf("serialized AgentRuntime is missing v2 field %q: %s", required, serialized)
		}
	}
}

func TestAgentRuntimeSpecJSONPreservesExplicitEmptyAllowedTools(t *testing.T) {
	omitted, err := json.Marshal(AgentRuntimeSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(omitted), `"allowedTools"`) {
		t.Fatalf("omitted runtime JSON = %s, want no allowedTools field", omitted)
	}

	explicit, err := json.Marshal(AgentRuntimeSpec{AllowedTools: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(explicit), `"allowedTools":[]`) {
		t.Fatalf("explicit empty runtime JSON = %s, want allowedTools:[]", explicit)
	}
	var roundTrip AgentRuntimeSpec
	if err := json.Unmarshal(explicit, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.AllowedTools == nil || len(roundTrip.AllowedTools) != 0 {
		t.Fatalf("round-trip allowedTools = %#v, want explicit empty slice", roundTrip.AllowedTools)
	}
}

func TestAgentRuntimeSpecJSONKeepsPermissionDecisions(t *testing.T) {
	encoded, err := json.Marshal(AgentRuntimeSpec{PermissionDecisions: PermissionDecisionsRequester})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"permissionDecisions":"Requester"`) {
		t.Fatalf("runtime JSON = %s, want permissionDecisions", encoded)
	}
	var roundTrip AgentRuntimeSpec
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.PermissionDecisions != PermissionDecisionsRequester {
		t.Fatalf("round-trip permissionDecisions = %q, want Requester", roundTrip.PermissionDecisions)
	}
}

func TestModelConfigTokenLimitsJSONRoundTrip(t *testing.T) {
	contextWindow := int32(32768)
	maxTokens := int32(4096)
	original := ModelConfig{
		Name:          "openai/gpt-test",
		ContextWindow: &contextWindow,
		MaxTokens:     &maxTokens,
	}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ModelConfig
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ContextWindow == nil || *decoded.ContextWindow != contextWindow ||
		decoded.MaxTokens == nil || *decoded.MaxTokens != maxTokens {
		t.Fatalf("round-trip model limits = %#v", decoded)
	}
	copy := original.DeepCopy()
	*copy.ContextWindow++
	if *original.ContextWindow != contextWindow {
		t.Fatal("ModelConfig.DeepCopy shared contextWindow storage")
	}
}

package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/tools"
)

type providerKindProbeTool struct {
	seen *tools.ToolContext
}

func (p *providerKindProbeTool) Name() string        { return "probe_provider_kind" }
func (p *providerKindProbeTool) Description() string { return "probe" }
func (p *providerKindProbeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (p *providerKindProbeTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	p.seen = tools.GetToolContext(ctx)
	return `{"success":true}`, nil
}

func TestRegistryACPMCPToolExecutorCarriesRuntimeProviderKind(t *testing.T) {
	probe := &providerKindProbeTool{}
	registry := tools.NewRegistry()
	registry.Register(probe)
	executor := RegistryACPMCPToolExecutor{
		Registry: registry,
		ContextFactory: func(context.Context, harnessv2.MCPBrokerCallRequest) (*tools.ToolContext, error) {
			return &tools.ToolContext{Brokered: true}, nil
		},
	}
	request := harnessv2.MCPBrokerCallRequest{Namespace: "team-a"}
	request.Metadata.TaskUID = "task-uid"
	request.Call = harnessv2.MCPToolCall{CallID: "call-1", ToolName: probe.Name(), Arguments: json.RawMessage(`{}`)}
	descriptor := harnessv2.MCPToolDescriptor{Name: probe.Name(), Source: harnessv2.MCPToolSourceBrokeredBuiltin, Effect: harnessv2.MCPToolEffectReadOnly}
	ctx := withACPMCPAuthenticatedTask(t.Context(), ACPMCPAuthenticatedTask{
		Name: "review", Namespace: "team-a", UID: "task-uid", ProviderKind: "codex",
	})
	if _, err := executor.ExecuteACPMCPTool(ctx, request, descriptor); err != nil {
		t.Fatal(err)
	}
	if probe.seen == nil || probe.seen.RuntimeProviderKind != "codex" {
		t.Fatalf("tool context = %#v, want runtime provider kind codex", probe.seen)
	}
}

func TestACPMCPBrokerAuthenticatesRuntimeProviderKindFromTheProfile(t *testing.T) {
	effects, fence := newMCPBrokerControlStore(t)
	request, profile := testMCPBrokerRequest(t, harnessv2.MCPToolEffectReadOnly)
	profile.ProviderKind = "opencode"
	bearer := strings.Repeat("b", 32)
	capability := []byte(strings.Repeat("c", 32))
	var seen string
	broker := &ACPMCPBroker{
		Credentials: ACPMCPBrokerCredentialResolverFunc(func(_ context.Context, got harnessv2.MCPBrokerCallRequest) (ACPMCPBrokerCredentials, error) {
			return ACPMCPBrokerCredentials{
				ControllerBearerToken: bearer, CapabilitySecret: capability,
				ExpectedFence: got.Metadata.Fence, RuntimeProfile: profile, ControllerFence: fence,
				Task: ACPMCPAuthenticatedTask{Name: "review", Namespace: request.Namespace, UID: string(request.Metadata.TaskUID)},
			}, nil
		}),
		Prompts: ACPMCPPromptAuthorizerFunc(func(context.Context, harnessv2.MCPBrokerCallRequest) error { return nil }),
		Executor: ACPMCPToolExecutorFunc(func(ctx context.Context, _ harnessv2.MCPBrokerCallRequest, _ harnessv2.MCPToolDescriptor) (json.RawMessage, error) {
			authenticated, _ := ACPMCPAuthenticatedTaskFromContext(ctx)
			seen = authenticated.ProviderKind
			return json.RawMessage(`{"success":true}`), nil
		}),
		Effects: effects,
	}
	performMCPBrokerCall(t, broker, request, bearer, capability)
	if seen != "opencode" {
		t.Fatalf("executor saw runtime provider kind %q, want opencode", seen)
	}
}

package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const EnvProviderHostedToolsDeniedProfileDigest = "ORKA_ACP_PROVIDER_HOSTED_TOOLS_DENIED_PROFILE_DIGEST"

const (
	providerToolTypeField  = "type"
	providerMCPServerField = "mcp_servers"
	providerContainerField = "container"
	providerCustomToolType = `"custom"`
)

var errProviderHostedToolRequest = errors.New("provider request can invoke a provider-hosted tool")

func providerHostedToolsFromEnv(providerKind string, profileDigest harnessv2.ProfileDigest) (harnessv2.ProviderHostedTools, error) {
	deniedDigest := strings.TrimSpace(os.Getenv(EnvProviderHostedToolsDeniedProfileDigest))
	if deniedDigest == "" {
		return harnessv2.ProviderHostedTools{}, nil
	}
	if providerKind != providerKindClaude {
		return harnessv2.ProviderHostedTools{}, fmt.Errorf("%s is unsupported for provider %q", EnvProviderHostedToolsDeniedProfileDigest, providerKind)
	}
	if err := harnessv2.ValidateProfileDigest(harnessv2.ProfileDigest(deniedDigest)); err != nil {
		return harnessv2.ProviderHostedTools{}, fmt.Errorf("%s: %w", EnvProviderHostedToolsDeniedProfileDigest, err)
	}
	if deniedDigest != string(profileDigest) {
		return harnessv2.ProviderHostedTools{}, fmt.Errorf("%s does not match runtime profile digest", EnvProviderHostedToolsDeniedProfileDigest)
	}
	return harnessv2.EnumeratedProviderHostedTools(), nil
}

func (c Config) validateProviderHostedTools() error {
	if c.Capabilities.ProviderHostedTools.IsZero() {
		if c.ProviderProxy.DenyProviderHostedTools {
			return fmt.Errorf("denied provider-hosted tools must be advertised as an empty list")
		}
		return nil
	}
	names, enumerated := c.Capabilities.ProviderHostedTools.Names()
	if !enumerated || len(names) != 0 || !c.ProviderProxy.DenyProviderHostedTools ||
		c.Provider.Kind != providerKindClaude || strings.TrimSpace(c.ProviderProxy.ProviderKind) != providerKindClaude {
		return fmt.Errorf("provider-hosted tools can only be advertised as an empty list enforced by the Claude provider proxy")
	}
	return nil
}

func (s *Server) validateProviderHostedToolPolicy(toolPolicy harnessv2.MCPToolPolicy) error {
	if s.cfg.Capabilities.ProviderHostedTools.IsZero() {
		return nil
	}
	policy, err := nativePolicyFor(s.cfg.Provider.Kind, toolPolicy)
	if err != nil {
		return err
	}
	if policy.grants(providerToolWebFetch) || policy.grants(providerToolWebSearch) {
		return fmt.Errorf("tool policy grants web tools to a runtime that denies provider-hosted tools")
	}
	return nil
}

func (p *providerProxy) validateRequest(requestPath, method string, body []byte) (providerRequestClass, error) {
	class, err := validateProviderRequest(p.providerKind, p.model, requestPath, method, body)
	if err != nil || !p.denyProviderHostedTools || class != providerRequestInference {
		return class, err
	}
	return class, validateNoProviderHostedTools(body)
}

func validateNoProviderHostedTools(body []byte) error {
	request, err := decodeGuardedProviderObject(body, providerToolsField, providerMCPServerField, providerContainerField)
	if err != nil {
		return err
	}
	for _, name := range []string{providerMCPServerField, providerContainerField} {
		switch string(bytes.TrimSpace(request[name])) {
		case "", "null", "[]":
		default:
			return errProviderHostedToolRequest
		}
	}
	rawTools, ok := request[providerToolsField]
	if !ok {
		return nil
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(rawTools, &tools); err != nil {
		return fmt.Errorf("provider request tools must be an array")
	}
	for _, raw := range tools {
		tool, err := decodeGuardedProviderObject(raw, providerToolTypeField)
		if err != nil {
			return err
		}
		if kind, declared := tool[providerToolTypeField]; declared && string(bytes.TrimSpace(kind)) != providerCustomToolType {
			return errProviderHostedToolRequest
		}
	}
	return nil
}

func decodeGuardedProviderObject(raw []byte, guarded ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if opening, err := decoder.Token(); err != nil || opening != json.Delim('{') {
		return nil, fmt.Errorf("provider request must contain JSON objects")
	}
	fields := make(map[string]json.RawMessage, len(guarded))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("provider request contains invalid JSON")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("provider request contains invalid JSON")
		}
		name, _ := token.(string)
		for _, field := range guarded {
			if !strings.EqualFold(name, field) {
				continue
			}
			if _, duplicate := fields[field]; duplicate || name != field {
				return nil, fmt.Errorf("provider request contains an ambiguous %s field", field)
			}
			fields[field] = value
		}
	}
	if _, err := decoder.Token(); err != nil {
		return nil, fmt.Errorf("provider request contains invalid JSON")
	}
	if err := ensureProviderJSONEOF(decoder); err != nil {
		return nil, err
	}
	return fields, nil
}

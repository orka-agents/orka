package v2

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

const (
	ProviderHostedToolsHeader = "X-Orka-Provider-Hosted-Tools"

	maxProviderHostedTools = 256
)

var (
	ErrProviderHostedToolsUnknown = errors.New("runtime did not enumerate its provider-hosted tools")
	ErrProviderHostedToolsPresent = errors.New("runtime can invoke provider-hosted tools outside the broker")
)

type ProviderHostedTools struct {
	present bool
	names   []string
}

func EnumeratedProviderHostedTools(names ...string) ProviderHostedTools {
	return ProviderHostedTools{present: true, names: append([]string{}, names...)}
}

func (t ProviderHostedTools) IsZero() bool { return !t.present }

func (t ProviderHostedTools) IsNull() bool { return t.present && t.names == nil }

func (t ProviderHostedTools) Names() (names []string, enumerated bool) {
	return slices.Clone(t.names), t.names != nil
}

func (t ProviderHostedTools) Validate() error {
	return validateUniqueStrings("provider-hosted tool", t.names, maxProviderHostedTools)
}

func (t ProviderHostedTools) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.names)
}

func (t *ProviderHostedTools) UnmarshalJSON(raw []byte) error {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return fmt.Errorf("provider-hosted tools must be an array of strings: %w", err)
	}
	*t = ProviderHostedTools{present: true, names: names}
	return nil
}

func (r CapabilitiesResponse) RequireNoProviderHostedTools(expected ProfileDigest) error {
	if err := ValidateProfileDigest(expected); err != nil {
		return fmt.Errorf("expected runtime profile digest: %w", err)
	}
	if r.RuntimeProfileDigest != expected {
		return fmt.Errorf("runtime profile digest %q does not match expected %q", r.RuntimeProfileDigest, expected)
	}
	names, enumerated := r.ProviderHostedTools.Names()
	if !enumerated {
		return ErrProviderHostedToolsUnknown
	}
	if len(names) != 0 {
		return fmt.Errorf("%w: %d advertised", ErrProviderHostedToolsPresent, len(names))
	}
	return nil
}

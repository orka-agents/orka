package wire

import (
	"fmt"
	"maps"
	"slices"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type Provider struct {
	*Client
	unserved
}

var (
	_ storagev1.StateProvider    = (*Provider)(nil)
	_ storagev1.ArtifactProvider = (*Provider)(nil)
)

func NewProvider(client *Client) *Provider {
	return &Provider{Client: client}
}

func UnservedFamilies(serverRevision int) []string {
	if serverRevision == 0 {
		serverRevision = ProtocolRevision
	}
	families := slices.Clone(unservedFamilies)
	for family, since := range familyRevisions {
		if since > serverRevision {
			families = append(families, family)
		}
	}
	slices.Sort(families)
	return families
}

func WiredFamilies() []string {
	return slices.Sorted(maps.Keys(familyRevisions))
}

type PartialProvider interface {
	UnimplementedMethods() []string
}

func implementedFamilies(state storagev1.StateProvider, artifacts storagev1.ArtifactProvider) ([]string, error) {
	unimplemented := map[string]bool{}
	for _, provider := range []any{state, artifacts} {
		partial, ok := provider.(PartialProvider)
		if !ok {
			continue
		}
		for _, name := range partial.UnimplementedMethods() {
			if _, known := storagev1.LookupMethod(name); !known {
				return nil, fmt.Errorf("storage provider reports %q as unimplemented, which is not a contract method", name)
			}
			unimplemented[name] = true
		}
	}
	missing := map[string]bool{}
	for _, m := range methodsByFullName {
		withoutProvider := (m.contract == storagev1.StateContract && state == nil) ||
			(m.contract == storagev1.ArtifactsContract && artifacts == nil)
		if withoutProvider || unimplemented[m.name] {
			missing[m.family] = true
		}
	}
	return slices.DeleteFunc(WiredFamilies(), func(family string) bool { return missing[family] }), nil
}

type UnservedFamilyError struct {
	Family         string
	Method         string
	ServerRevision int
	Undeclared     bool
}

func (e UnservedFamilyError) Error() string {
	if e.Undeclared {
		return fmt.Sprintf("%v: the storage adapter does not implement the %s family (%s)",
			storagev1.ErrIncompatible, e.Family, e.Method)
	}
	if e.ServerRevision > 0 {
		return fmt.Sprintf("%v: storage server protocol revision %d does not serve the %s family (%s)",
			storagev1.ErrIncompatible, e.ServerRevision, e.Family, e.Method)
	}
	return fmt.Sprintf("%v: the storage wire does not carry the %s family yet (%s)",
		storagev1.ErrIncompatible, e.Family, e.Method)
}

func (e UnservedFamilyError) Is(target error) bool {
	return target == storagev1.ErrIncompatible
}

func unservedFamily(family, method string) error {
	return UnservedFamilyError{Family: family, Method: method}
}

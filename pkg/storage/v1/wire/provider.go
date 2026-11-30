package wire

import (
	"fmt"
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

type UnservedFamilyError struct {
	Family         string
	Method         string
	ServerRevision int
}

func (e UnservedFamilyError) Error() string {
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

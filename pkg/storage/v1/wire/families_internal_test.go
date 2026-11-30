package wire

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func TestEveryWiredMethodIsAContractMethod(t *testing.T) {
	for _, m := range methodsByFullName {
		_, ok := storagev1.LookupMethod(m.name)
		require.True(t, ok, "%s is not a contract method, so a provider cannot report it", m.name)
		_, wired := familyRevisions[m.family]
		require.True(t, wired || slices.Contains(unservedFamilies, m.family), m.family)
	}
}

func TestServerInfoFamiliesAreSortedBoundedAndClean(t *testing.T) {
	many := make([]string, 300)
	for index := range many {
		many[index] = fmt.Sprintf("Family%03d", index)
	}
	sent := append([]string{"Zeta\n", "", "Alpha", "Alpha"}, many...)
	families := serverInfoFromWire(&storagepb.ServerInfo{Families: sent}).Families
	require.True(t, slices.IsSorted(families))
	require.LessOrEqual(t, len(families), maxServerInfoFamilies)
	require.Equal(t, []string{"Alpha", "Family000"}, families[:2])
	require.Equal(t, "Zeta", families[len(families)-1])
	require.NotContains(t, families, "")
	require.Nil(t, serverInfoFromWire(&storagepb.ServerInfo{}).Families, "a server that predates the list declares nothing")
}

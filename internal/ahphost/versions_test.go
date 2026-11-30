/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package ahphost

import (
	"os"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/require"
)

func TestVersionTablesMatchTheProtocolModule(t *testing.T) {
	src, err := os.ReadFile("versions_generated.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "the Agent Host Protocol "+ahptypes.ProtocolVersion+" TypeScript sources",
		"run make generate-ahp-versions after changing the agent-host-protocol module version")
	require.Len(t, clientDispatchable, len(actionIntroducedIn))
	for action, version := range actionIntroducedIn {
		require.LessOrEqual(t, compareVersions(version, ahptypes.ProtocolVersion), 0, action)
		_, listed := clientDispatchable[action]
		require.True(t, listed, action)
	}
}

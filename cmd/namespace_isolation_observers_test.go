package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/api"
)

func TestNamespaceIsolationObserverReservedNamespaces(t *testing.T) {
	t.Parallel()
	reserved := namespaceIsolationObserverReservedNamespaces("orka-system", "orka-controller", "orka-runtimes",
		"orka-agent-hosts", "orka-ahp-workspaces", "", "", defaultTaskWebhookSigningNamespace)
	require.Equal(t, []string{"orka-system", "orka-controller", "orka-runtimes", "orka-agent-hosts",
		"orka-ahp-workspaces"}, reserved,
		"an unset provider proxy namespace, and the signing namespace without a signing Secret, are not reserved")

	reserved = namespaceIsolationObserverReservedNamespaces("orka-system", "orka-controller", "orka-runtimes",
		"orka-agent-hosts", "orka-ahp-workspaces", " provider-proxy ", "signing-keys", "signing-namespace")
	require.Equal(t, []string{"orka-system", "orka-controller", "orka-runtimes", "orka-agent-hosts",
		"orka-ahp-workspaces", "provider-proxy", "signing-namespace"}, reserved)

	for _, namespace := range reserved {
		_, err := api.ParseNamespaceIsolationObservers(namespace+"/observer", reserved...)
		require.Error(t, err, "an observer in %q must fail startup", namespace)
	}
	observers, err := api.ParseNamespaceIsolationObservers("audit/collector", reserved...)
	require.NoError(t, err)
	require.Equal(t, []string{"system:serviceaccount:audit:collector"}, observers.Usernames())
}

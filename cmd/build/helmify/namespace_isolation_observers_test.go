package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStaticChartNamespaceIsolationObservers(t *testing.T) {
	t.Parallel()
	t.Run("empty by default renders no flag", func(t *testing.T) {
		t.Parallel()
		deployment, err := helmTemplateStaticChart(t, "--show-only", "templates/deployment.yaml")
		require.NoError(t, err, "%s", deployment)
		require.Contains(t, deployment, "--enforce-namespace-isolation=true")
		require.NotContains(t, deployment, "--namespace-isolation-observers")
	})

	t.Run("an explicit empty list renders no flag", func(t *testing.T) {
		t.Parallel()
		deployment, err := helmTemplateStaticChart(t,
			"--set-json", "controller.namespaceIsolation.observers=[]", "--show-only", "templates/deployment.yaml")
		require.NoError(t, err, "%s", deployment)
		require.NotContains(t, deployment, "--namespace-isolation-observers")
	})

	t.Run("listed observers render one flag in order", func(t *testing.T) {
		t.Parallel()
		deployment, err := helmTemplateStaticChart(t,
			"--set-json", `controller.namespaceIsolation.observers=["audit/collector","siem/exporter"]`,
			"--show-only", "templates/deployment.yaml")
		require.NoError(t, err, "%s", deployment)
		require.Equal(t, 1, strings.Count(deployment, "--namespace-isolation-observers"))
		require.Contains(t, deployment, `- "--namespace-isolation-observers=audit/collector,siem/exporter"`)
	})
}

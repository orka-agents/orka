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

	for name, value := range map[string]string{
		"an entry hiding two observers": `["audit/collector,siem/exporter"]`,
		"an empty entry":                `[""]`,
		"an empty entry beside another": `["audit/collector",""]`,
		"a trailing comma":              `["audit/collector,"]`,
		"a non-string entry":            `[1]`,
		"an object entry":               `[{"namespace":"audit"}]`,
		"a string instead of a list":    `"audit/collector"`,
	} {
		t.Run(name+" fails rendering", func(t *testing.T) {
			t.Parallel()
			output, err := helmTemplateStaticChart(t,
				"--set-json", "controller.namespaceIsolation.observers="+value, "--show-only", "templates/deployment.yaml")
			require.Error(t, err, "%s", output)
			require.Contains(t, output, "controller.namespaceIsolation.observers")
			require.NotContains(t, output, "--namespace-isolation-observers=")
		})
	}
}

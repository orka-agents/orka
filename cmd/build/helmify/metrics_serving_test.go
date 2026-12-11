package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestChartServesControllerMetricsWithAuthentication(t *testing.T) {
	t.Parallel()
	rendered := requireHelmRender(t, "--show-only", "templates/deployment.yaml")
	var deployment appsv1.Deployment
	for document := range strings.SplitSeq(rendered, "\n---\n") {
		var candidate appsv1.Deployment
		require.NoError(t, yaml.Unmarshal([]byte(document), &candidate))
		if candidate.Kind == "Deployment" {
			deployment = candidate
			break
		}
	}
	require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
	args := deployment.Spec.Template.Spec.Containers[0].Args
	require.Contains(t, args, "--metrics-bind-address=:8081")
	for _, arg := range args {
		require.False(t, strings.HasPrefix(arg, "--metrics-secure"),
			"the chart must keep the controller's authenticated HTTPS metrics default, got %q", arg)
	}
}

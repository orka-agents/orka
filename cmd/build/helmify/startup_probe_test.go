package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

func TestControllerStartupProbe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		source     string
		args       []string
		timing     [3]int32
		healthPort int32
	}{
		{name: "kustomize", source: "../../../config/manager/manager.yaml", timing: [3]int32{60, 10, 1}, healthPort: 8081},
		{name: "helm default", timing: [3]int32{60, 10, 1}, healthPort: 8082},
		{name: "helm override", timing: [3]int32{120, 15, 3}, healthPort: 18082, args: []string{
			"--set", "controller.startupProbe.failureThreshold=120",
			"--set", "controller.startupProbe.periodSeconds=15",
			"--set", "controller.startupProbe.timeoutSeconds=3",
			"--set", "controller.healthPort=18082",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rendered string
			if tc.source != "" {
				data, err := os.ReadFile(tc.source)
				require.NoError(t, err)
				rendered = string(data)
			} else {
				rendered = requireHelmRender(t, append([]string{"--show-only", "templates/deployment.yaml"}, tc.args...)...)
			}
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
			controller := deployment.Spec.Template.Spec.Containers[0]
			require.NotNil(t, controller.StartupProbe, "initialization must have its own startup allowance")
			require.NotNil(t, controller.StartupProbe.HTTPGet)
			require.Equal(t, "/healthz", controller.StartupProbe.HTTPGet.Path)
			require.Equal(t, tc.timing, [3]int32{
				controller.StartupProbe.FailureThreshold,
				controller.StartupProbe.PeriodSeconds,
				controller.StartupProbe.TimeoutSeconds,
			})
			require.Equal(t, controller.LivenessProbe.HTTPGet, controller.StartupProbe.HTTPGet)
			require.Contains(t, controller.Args, fmt.Sprintf("--health-probe-bind-address=:%d", tc.healthPort))
			if tc.source == "" {
				require.Equal(t, intstr.FromString("health"), controller.StartupProbe.HTTPGet.Port)
				var healthPort int32
				for _, port := range controller.Ports {
					if port.Name == "health" {
						healthPort = port.ContainerPort
					}
				}
				require.Equal(t, tc.healthPort, healthPort)
			} else {
				require.Equal(t, intstr.FromInt32(tc.healthPort), controller.StartupProbe.HTTPGet.Port)
			}
			require.Equal(t, int32(15), controller.LivenessProbe.InitialDelaySeconds)
			require.Equal(t, int32(20), controller.LivenessProbe.PeriodSeconds)
			require.Equal(t, int32(5), controller.ReadinessProbe.InitialDelaySeconds)
			require.Equal(t, int32(10), controller.ReadinessProbe.PeriodSeconds)
		})
	}
}

func TestControllerStartupProbeReusedValues(t *testing.T) {
	t.Parallel()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for startup probe render tests")
	}
	defaults, err := os.ReadFile("static/values.yaml")
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		settings map[string]any
		timing   [3]int32
	}{
		{name: "absent settings", timing: [3]int32{60, 10, 1}},
		{name: "empty settings", settings: map[string]any{}, timing: [3]int32{60, 10, 1}},
		{name: "partial settings", settings: map[string]any{"periodSeconds": 15}, timing: [3]int32{60, 15, 1}},
		{
			name:     "zero period",
			settings: map[string]any{"periodSeconds": 0, "failureThreshold": 120},
			timing:   [3]int32{120, 10, 1},
		},
		{
			name:     "zero failure threshold",
			settings: map[string]any{"periodSeconds": 15, "failureThreshold": 0},
			timing:   [3]int32{60, 15, 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chartDir := filepath.Join(t.TempDir(), "chart")
			require.NoError(t, os.CopyFS(chartDir, os.DirFS("static")))
			forceStaticChartNamespaceMode(t, chartDir, "harness-v2")
			var values map[string]any
			require.NoError(t, yaml.Unmarshal(defaults, &values))
			controller, ok := values["controller"].(map[string]any)
			require.True(t, ok, "controller values must be a map")
			delete(controller, "startupProbe")
			if tc.settings != nil {
				controller["startupProbe"] = tc.settings
			}
			retained, err := yaml.Marshal(values)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(chartDir, "values.yaml"), retained, 0o600))
			args := append([]string{
				"template", "test", chartDir, "--namespace", "orka-test", "--is-upgrade",
			}, staticChartDefaultArgs()...)
			args = append(args, "--show-only", "templates/deployment.yaml")
			rendered, err := exec.Command(helm, args...).CombinedOutput()
			require.NoError(t, err, "%s", rendered)
			var deployment appsv1.Deployment
			require.NoError(t, yaml.Unmarshal(rendered, &deployment))
			require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
			probe := deployment.Spec.Template.Spec.Containers[0].StartupProbe
			require.NotNil(t, probe)
			require.Equal(t, tc.timing, [3]int32{probe.FailureThreshold, probe.PeriodSeconds, probe.TimeoutSeconds})
		})
	}
}

func TestSingleNodeProbes(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"deployment", "publisher-deployment", "scm-egress-proxy-deployment"} {
		t.Run(file, func(t *testing.T) {
			render := func(args ...string) appsv1.Deployment {
				t.Helper()
				text := requireHelmRender(t, append([]string{"--show-only", "templates/" + file + ".yaml"}, args...)...)
				var d appsv1.Deployment
				require.NoError(t, yaml.Unmarshal([]byte(text), &d))
				require.Equal(t, "Deployment", d.Kind)
				return d
			}
			normal := render().Spec.Template.Spec.Containers[0]
			guest := render("--set", "singleNode.enabled=true").Spec.Template.Spec.Containers[0]
			require.Equal(t, normal.LivenessProbe, guest.LivenessProbe)
			require.Equal(t, normal.ReadinessProbe.HTTPGet, guest.ReadinessProbe.HTTPGet)
			require.Equal(t, int32(1), guest.ReadinessProbe.PeriodSeconds)
			require.Zero(t, guest.ReadinessProbe.InitialDelaySeconds)
			if file == "deployment" {
				require.Equal(t, int32(1), guest.StartupProbe.PeriodSeconds)
				require.Equal(t, int32(600), guest.StartupProbe.FailureThreshold)
				settings := "singleNode.enabled=true,controller.startupProbe.failureThreshold=120"
				slow := render("--set", settings).Spec.Template.Spec.Containers[0]
				require.Equal(t, int32(10), slow.StartupProbe.PeriodSeconds)
				require.Equal(t, int32(120), slow.StartupProbe.FailureThreshold)
			}
		})
	}
}

func TestSingleNodeRejectsNonBoolean(t *testing.T) {
	t.Parallel()
	output, err := helmTemplateStaticChart(t, "--set", "singleNode.enabled=mistyped")
	require.Error(t, err)
	require.Contains(t, output, "singleNode.enabled must be a boolean")
}

func TestSingleNodeRejectsInvalidStartupProbeTimings(t *testing.T) {
	t.Parallel()
	for field, fractional := range map[string]string{"periodSeconds": "10.5", "failureThreshold": "60.5"} {
		for _, value := range []string{fractional, "0", "-1"} {
			key := "controller.startupProbe." + field
			output, err := helmTemplateStaticChart(t, "--set", "singleNode.enabled=true", "--set-json", key+"="+value)
			require.Error(t, err, "%s=%s", key, value)
			require.Contains(t, output, key+" must be a positive integer")
		}
	}
}

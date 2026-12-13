package charttest

import (
	"os/exec"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const mcpFlag = "--mcp-server-enabled"

func TestControllerHelmOverrides(t *testing.T) {
	t.Parallel()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for controller chart render tests")
	}

	defaults := requireController(t, helm)
	require.NotContains(t, defaults.Args, mcpFlag)
	require.Equal(t, defaults, requireController(t, helm, "--set", "controller.mcp.enabled=false"))

	args := []string{"--mcp-max-concurrent=8", "--mcp-resource-url=https://orka.example.invalid/mcp"}
	enabled := requireController(t, helm,
		"--set", "controller.mcp.enabled=true",
		"--set-json", `controller.extraArgs=["--mcp-max-concurrent=8","--mcp-resource-url=https://orka.example.invalid/mcp"]`,
		"--set-json", `controller.extraEnv=[{"name":"EXAMPLE_MODE","value":"demo"},`+
			`{"name":"EXAMPLE_CREDENTIAL","valueFrom":{"secretKeyRef":{"name":"example-secret","key":"credential"}}}]`,
	)
	require.Contains(t, enabled.Args, mcpFlag)
	wantArgs := append(slices.Clone(defaults.Args), args...)
	require.Equal(t, wantArgs, slices.DeleteFunc(slices.Clone(enabled.Args), func(arg string) bool { return arg == mcpFlag }))
	wantEnv := append(slices.Clone(defaults.Env),
		corev1.EnvVar{Name: "EXAMPLE_MODE", Value: "demo"},
		corev1.EnvVar{Name: "EXAMPLE_CREDENTIAL", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "example-secret"}, Key: "credential"},
		}},
	)
	require.Equal(t, wantEnv, enabled.Env)

	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{"duplicate env", `extraEnv=[{"name":"EXAMPLE_MODE"},{"name":"EXAMPLE_MODE"}]`, `duplicate name "EXAMPLE_MODE"`},
		{"reserved env", `extraEnv=[{"name":"ORKA_AI_WORKER_CLUSTER_ROLE_NAME"}]`, `name "ORKA_AI_WORKER_CLUSTER_ROLE_NAME" is reserved`},
		{"disabled webhook env", `extraEnv=[{"name":"ORKA_GITHUB_WEBHOOK_SECRET"}]`, `name "ORKA_GITHUB_WEBHOOK_SECRET" is reserved`},
		{"generated env", `extraEnv=[{"name":"ORKA_CODE_EXEC_EXAMPLE"}]`, `name "ORKA_CODE_EXEC_EXAMPLE" is reserved`},
		{"MCP env", `extraEnv=[{"name":"ORKA_MCP_SERVER_ENABLED"}]`, `name "ORKA_MCP_SERVER_ENABLED" is reserved`},
		{"reserved flag", `extraArgs=["--api-port=9999"]`, `flag "--api-port" is reserved`},
		{"disabled MCP flag", `extraArgs=["--mcp-server-enabled"]`, `flag "--mcp-server-enabled" is reserved`},
		{"preStop drain trigger flag", `extraArgs=["--acp-upgrade-drain-trigger-url=http://127.0.0.1:1/x"]`, `flag "--acp-upgrade-drain-trigger-url" is reserved`},
		{"duplicate flag", `extraArgs=["--mcp-max-concurrent=8","--mcp-max-concurrent=9"]`, `duplicate flag "--mcp-max-concurrent"`},
		{"invalid token", `extraArgs=["--mcp-max-concurrent 8"]`, `must be a single --name or --name=value token`},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := renderController(helm, "--set-json", "controller."+test.value)
			require.Error(t, err, "%s", output)
			require.Contains(t, string(output), test.want)
			require.NotContains(t, string(output), "9999")
		})
	}
}

func requireController(t *testing.T, helm string, settings ...string) corev1.Container {
	t.Helper()
	output, err := renderController(helm, settings...)
	require.NoError(t, err, "%s", output)
	var deployment appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(output, &deployment))
	require.Equal(t, "Deployment", deployment.Kind)
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "controller" {
			return container
		}
	}
	t.Fatal("rendered Deployment is missing the controller container")
	return corev1.Container{}
}

func renderController(helm string, settings ...string) ([]byte, error) {
	args := make([]string, 0, 7+len(settings))
	args = append(args, "template", "test", "../../manifest_staging/charts/orka", "--namespace", "orka-test",
		"--show-only", "templates/deployment.yaml")
	args = append(args, settings...)
	return exec.Command(helm, args...).CombinedOutput()
}

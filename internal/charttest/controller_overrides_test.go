package charttest

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const (
	mcpFlag         = "--mcp-server-enabled"
	controllerChart = "../../manifest_staging/charts/orka"
)

func TestControllerHelmOverrides(t *testing.T) {
	t.Parallel()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for controller chart render tests")
	}

	defaults := requireController(t, helm)
	baselineData, err := os.ReadFile("testdata/controller-defaults.yaml")
	require.NoError(t, err)
	var baseline corev1.Container
	require.NoError(t, yaml.Unmarshal(baselineData, &baseline))
	require.Equal(t, baseline.Args, defaults.Args)
	require.Equal(t, baseline.Env, defaults.Env)
	require.Equal(t, defaults, requireController(t, helm, "--set", "controller.mcp.enabled=false"))
	t.Run("reuse values from before controller overrides", func(t *testing.T) {
		legacy := requireController(t, helm, "--set-json", "controller.mcp=null",
			"--set-json", "controller.extraEnv=null", "--set-json", "controller.extraArgs=null")
		require.Equal(t, defaults, legacy)
	})

	args := []string{"--mcp-max-concurrent=8", "--mcp-resource-url=https://orka.example.invalid/mcp"}
	enabled := requireController(t, helm,
		"--set", "controller.mcp.enabled=true",
		"--set-json", `controller.extraArgs=["--mcp-max-concurrent=8","--mcp-resource-url=https://orka.example.invalid/mcp"]`,
		"--set-json", `controller.extraEnv=[{"name":"ORKA_MCP_RESOURCE_URL","value":"https://orka.example.invalid/mcp"},`+
			`{"name":"EXAMPLE_CREDENTIAL","valueFrom":{"secretKeyRef":{"name":"example-secret","key":"credential"}}}]`,
	)
	require.Contains(t, enabled.Args, mcpFlag)
	require.Len(t, enabled.Args, len(defaults.Args)+len(args)+1)
	wantArgs := append(slices.Clone(defaults.Args), args...)
	require.Equal(t, wantArgs, slices.DeleteFunc(slices.Clone(enabled.Args), func(arg string) bool { return arg == mcpFlag }))
	wantEnv := append(slices.Clone(defaults.Env),
		corev1.EnvVar{Name: "ORKA_MCP_RESOURCE_URL", Value: "https://orka.example.invalid/mcp"},
		corev1.EnvVar{Name: "EXAMPLE_CREDENTIAL", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "example-secret"}, Key: "credential"},
		}},
	)
	require.Equal(t, wantEnv, enabled.Env)
}

func TestControllerHelmRejectsOverrides(t *testing.T) {
	t.Parallel()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for controller chart render tests")
	}

	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{"MCP string false", `mcp.enabled="false"`, "controller.mcp.enabled must be a boolean"},
		{"MCP numeric", `mcp.enabled=1`, "controller.mcp.enabled must be a boolean"},
		{"skills env fallback", `extraEnv=[{"name":"ORKA_ACP_SKILLS_ENABLED","value":"true"}]`, `name "ORKA_ACP_SKILLS_ENABLED" is reserved`},
		{"runtime class env", `extraEnv=[{"name":"ORKA_ACP_RUNTIME_CLASS_NAME"}]`, `name "ORKA_ACP_RUNTIME_CLASS_NAME" is reserved`},
		{"observer flag", `extraArgs=["--namespace-isolation-observers=audit/collector"]`, `flag "--namespace-isolation-observers" is reserved`},
		{"single dash flag", `extraArgs=["-mcp-server-enabled=true"]`, "must be a single --name=value token"},
		{"bare last flag", `extraArgs=["--mcp-max-concurrent"]`, "must be a single --name=value token"},
		{"false env list", `extraEnv=false`, "controller.extraEnv must be a list"},
		{"empty env map", `extraEnv={}`, "controller.extraEnv must be a list"},
		{"env map", `extraEnv={"name":"EXAMPLE_MODE"}`, "controller.extraEnv must be a list"},
		{"false args list", `extraArgs=false`, "controller.extraArgs must be a list"},
		{"empty args map", `extraArgs={}`, "controller.extraArgs must be a list"},
		{"args string", `extraArgs="--chat-model=test"`, "controller.extraArgs must be a list"},
		{"missing env name", `extraEnv=[{}]`, "must have a nonempty string name"},
		{"empty env name", `extraEnv=[{"name":""}]`, "must have a nonempty string name"},
		{"numeric env name", `extraEnv=[{"name":8}]`, "must have a nonempty string name"},
		{"numeric env value", `extraEnv=[{"name":"EXAMPLE_MODE","value":8}]`, ".value must be a string"},
		{"both env sources", `extraEnv=[{"name":"EXAMPLE_MODE","value":"demo","valueFrom":{"fieldRef":{"fieldPath":"metadata.name"}}}]`, "cannot set both value and valueFrom"},
		{"duplicate env", `extraEnv=[{"name":"EXAMPLE_MODE"},{"name":"EXAMPLE_MODE"}]`, `duplicate name "EXAMPLE_MODE"`},
		{"reserved env", `extraEnv=[{"name":"ORKA_AI_WORKER_CLUSTER_ROLE_NAME"}]`, `name "ORKA_AI_WORKER_CLUSTER_ROLE_NAME" is reserved`},
		{"disabled webhook env", `extraEnv=[{"name":"ORKA_GITHUB_WEBHOOK_SECRET"}]`, `name "ORKA_GITHUB_WEBHOOK_SECRET" is reserved`},
		{"disabled webhook file", `extraEnv=[{"name":"ORKA_GITHUB_WEBHOOK_SECRET_FILE"}]`, `name "ORKA_GITHUB_WEBHOOK_SECRET_FILE" is reserved`},
		{"disabled workspace alias", `extraEnv=[{"name":"ORKA_ACP_WORKSPACE_ALLOW_PROVIDER_TOKEN_IN_SANDBOX"}]`, `name "ORKA_ACP_WORKSPACE_ALLOW_PROVIDER_TOKEN_IN_SANDBOX" is reserved`},
		{"disabled connectors alias", `extraEnv=[{"name":"ORKA_CONNECTORS_ENABLED"}]`, `name "ORKA_CONNECTORS_ENABLED" is reserved`},
		{"connectors private endpoints", `extraEnv=[{"name":"ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS"}]`, `name "ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS" is reserved`},
		{"direct secret mounts", `extraEnv=[{"name":"ORKA_AGENT_DIRECT_SECRET_MOUNTS"}]`, `name "ORKA_AGENT_DIRECT_SECRET_MOUNTS" is reserved`},
		{"generated env", `extraEnv=[{"name":"ORKA_CODE_EXEC_EXAMPLE"}]`, `name "ORKA_CODE_EXEC_EXAMPLE" is reserved`},
		{"MCP env", `extraEnv=[{"name":"ORKA_MCP_SERVER_ENABLED"}]`, `name "ORKA_MCP_SERVER_ENABLED" is reserved`},
		{"reserved flag", `extraArgs=["--api-port=9999"]`, `flag "--api-port" is reserved`},
		{"disabled MCP flag", `extraArgs=["--mcp-server-enabled=true"]`, `flag "--mcp-server-enabled" is reserved`},
		{"preStop drain trigger flag", `extraArgs=["--acp-upgrade-drain-trigger-url=http://127.0.0.1:1/x"]`, `flag "--acp-upgrade-drain-trigger-url" is reserved`},
		{"duplicate flag", `extraArgs=["--mcp-max-concurrent=8","--mcp-max-concurrent=9"]`, `duplicate flag "--mcp-max-concurrent"`},
		{"bare flag consumes next token", `extraArgs=["--chat-model","--mcp-max-concurrent=8"]`, "must be a single --name=value token"},
		{"invalid token", `extraArgs=["--mcp-max-concurrent 8"]`, `must be a single --name=value token`},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := renderController(helm, "--set-json", "controller."+test.value)
			require.Error(t, err, "%s", output)
			require.Contains(t, string(output), test.want)
			require.NotContains(t, string(output), "9999")
		})
	}
}

func TestControllerHelmRenderedSettingsAreReserved(t *testing.T) {
	t.Parallel()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is required for controller chart render tests")
	}
	controller := requireController(t, helm,
		"--set", "publisher.enabled=true,controller.mcp.enabled=true,controller.dashboard.enabled=true",
		"--set", "controller.connectors.enabled=true,controller.connectors.callbackBaseUrl=https://orka.example.invalid",
		"--set", "controller.executionWorkspace.dispatchEnabled=true,controller.executionWorkspace.allowProviderTokenInSandbox=true",
		"--set", "controller.substrate.mcpToolsEnabled=true,controller.substrate.podCertificate.enabled=true",
		"--set", "github.webhook.secretName=example-webhook,workers.ai.codeExecEnv.ORKA_CODE_EXEC_EXAMPLE=example",
		"--set", "controller.oidc.issuer=https://issuer.example.invalid,controller.oidc.audience=orka",
		"--set", "controller.contextToken.profile=transaction-token,controller.contextToken.issuer=https://issuer.example.invalid,controller.contextToken.audience=orka",
		"--set", "controller.acpRuntime.toolboxes.enabled=true,controller.acpRuntime.skills.enabled=true",
		"--set", "controller.acpRuntime.nodeSelector.pool=workers,controller.acpRuntime.runtimeClassName=kata",
		"--set-json", `controller.acpRuntime.tolerations=[{"key":"pool","operator":"Exists"}]`,
		"--set-json", `controller.namespaceIsolation.observers=["audit/collector"]`,
	)
	args := controller.Args
	if controller.Lifecycle != nil && controller.Lifecycle.PreStop != nil && controller.Lifecycle.PreStop.Exec != nil {
		args = slices.Concat(args, controller.Lifecycle.PreStop.Exec.Command)
	}
	envNames := make(map[string]struct{}, len(args)+len(controller.Env))
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		if !strings.HasPrefix(flag, "--") {
			continue
		}
		envNames["ORKA_"+strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(flag, "--"), "-", "_"))] = struct{}{}
		t.Run(flag, func(t *testing.T) {
			output, err := renderController(helm, "--set-json", fmt.Sprintf("controller.extraArgs=[%q]", flag+"=test"))
			require.Error(t, err, "%s", output)
			require.Contains(t, string(output), fmt.Sprintf("flag %q is reserved", flag))
		})
	}
	for _, entry := range controller.Env {
		envNames[entry.Name] = struct{}{}
	}
	for name := range envNames {
		t.Run(name, func(t *testing.T) {
			output, err := renderController(helm, "--set-json", fmt.Sprintf(`controller.extraEnv=[{"name":%q}]`, name))
			require.Error(t, err, "%s", output)
			require.Contains(t, string(output), fmt.Sprintf("name %q is reserved", name))
		})
	}
}

func TestControllerTemplateReservations(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(controllerChart + "/templates/deployment.yaml")
	require.NoError(t, err)
	guard, deployment, found := strings.Cut(string(data), "\napiVersion:")
	require.True(t, found)
	reservedArgs := regexp.MustCompile("\\$reservedArgs := [^\x60]+\x60([^\x60]+)\x60").FindStringSubmatch(guard)
	require.Len(t, reservedArgs, 2)
	reservedEnv := regexp.MustCompile("\\$reservedEnv := [^\x60]+\x60([^\x60]+)\x60").FindStringSubmatch(guard)
	require.Len(t, reservedEnv, 2)
	flags := strings.Fields(reservedArgs[1])
	names := strings.Fields(reservedEnv[1])
	for _, flag := range regexp.MustCompile(`(?m)^ +-(?: | {{ printf ")(--[a-z0-9-]+)`).FindAllStringSubmatch(deployment, -1) {
		require.Contains(t, flags, flag[1])
	}
	for _, entry := range regexp.MustCompile(`(?m)^ +- name: (ORKA_[A-Z0-9_]+)$`).FindAllStringSubmatch(deployment, -1) {
		flag := "--" + strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(entry[1], "ORKA_"), "_", "-"))
		if !slices.Contains(flags, flag) {
			require.Contains(t, names, entry[1])
		}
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
	args = append(args, "template", "test", controllerChart, "--namespace", "orka-test",
		"--show-only", "templates/deployment.yaml")
	args = append(args, settings...)
	return exec.Command(helm, args...).CombinedOutput()
}

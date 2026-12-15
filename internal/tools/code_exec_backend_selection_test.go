/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	scopedSelectionTenant   = "tenant-a"
	scopedSelectionProvider = "provider-a"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "orka-code-exec-token-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	codeExecServiceAccountTokenFile = filepath.Join(dir, "absent-token")
	_ = os.Unsetenv(workerenv.ServiceAccountToken)
	_ = os.Unsetenv(workerenv.ServiceAccountTokenPath)
	code := m.Run()
	_ = os.Remove(dir)
	os.Exit(code)
}

func scopedCodeExecEnvNames(name string) []string {
	return []string{
		name + "_PROVIDER_PROVIDER_A_TENANT_TENANT_A",
		name + "_TENANT_TENANT_A",
		name + "_PROVIDER_PROVIDER_A",
	}
}

func setScopedCodeExecEnv(t *testing.T, name, value string) {
	t.Helper()
	t.Setenv(name, "")
	for _, scoped := range scopedCodeExecEnvNames(name) {
		t.Setenv(scoped, value)
	}
}

func useCodeExecWorkerMode(t *testing.T) {
	t.Helper()
	UseCodeExecWorkerMode()
	t.Cleanup(func() { codeExecWorkerMode.Store(false) })
}

func clearInProcessTokenSources(t *testing.T) {
	t.Helper()
	t.Setenv(workerenv.ServiceAccountToken, "")
	t.Setenv(workerenv.ServiceAccountTokenPath, "")
	previous := codeExecServiceAccountTokenFile
	codeExecServiceAccountTokenFile = filepath.Join(t.TempDir(), "absent-token")
	t.Cleanup(func() { codeExecServiceAccountTokenFile = previous })
}

func scopedSelectionContext() context.Context {
	return WithToolContext(context.Background(), &ToolContext{
		Tenant:   scopedSelectionTenant,
		Provider: scopedSelectionProvider,
	})
}

func TestCodeExecToolInWorkerModeIgnoresScopedBackendVariants(t *testing.T) {
	useCodeExecWorkerMode(t)
	setScopedCodeExecEnv(t, codeExecBackendEnv, "in-process")

	recorder := &recordingCodeExecutor{result: CodeExecResult{Output: "from configured executor"}}
	tool := &CodeExecTool{
		workDir:      t.TempDir(),
		timeout:      time.Second,
		allowedLangs: defaultCodeExecAllowedLangs(),
		denyPatterns: defaultDenyPatterns,
		executor:     recorder,
		backend:      codeExecBackendKubernetes,
	}

	if _, err := tool.Execute(scopedSelectionContext(), json.RawMessage(`{"language":"bash","code":"echo scoped"}`)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if recorder.calls != 1 {
		t.Fatalf("configured executor calls = %d, want 1: a scoped backend variant must not change the backend", recorder.calls)
	}
	if recorder.req.Backend != codeExecBackendKubernetes {
		t.Fatalf("request backend = %q, want %q", recorder.req.Backend, codeExecBackendKubernetes)
	}
}

func setScopedSandboxEnv(t *testing.T) {
	t.Helper()
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesNetworkPolicy, "false")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesRuntimeClass, "permissive")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesAppArmor, "unconfined")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesImage, "registry.example.test/tenant:latest")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesPythonImage, "registry.example.test/tenant-python:latest")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesCPULimit, "64")
	setScopedCodeExecEnv(t, workerenv.CodeExecKubernetesMemoryLimit, "512Gi")
}

func buildScopedSandboxResources(t *testing.T) *kubernetesCodeExecResources {
	t.Helper()
	res, err := (&KubernetesJobCodeExecutor{}).buildResourcesWithJobName(testNamespace, CodeExecutionRequest{
		Backend:  codeExecBackendKubernetes,
		Language: codeLanguagePython,
		Code:     "print('hi')",
		Timeout:  defaultCodeExecTimeout,
		Tenant:   scopedSelectionTenant,
		Provider: scopedSelectionProvider,
	}, "orka-code-exec-scoped")
	if err != nil {
		t.Fatalf("buildResourcesWithJobName() error = %v", err)
	}
	return res
}

func TestCodeExecKubernetesScopedSandboxVariantsApplyOutsideWorkerMode(t *testing.T) {
	setScopedSandboxEnv(t)
	res := buildScopedSandboxResources(t)
	if res.networkPolicy != nil {
		t.Fatal("code_exec NetworkPolicy created, want the scoped variant to disable it in the controller process")
	}
	if got := res.job.Spec.Template.Spec.Containers[0].Image; got != "registry.example.test/tenant:latest" {
		t.Fatalf("code_exec image = %q, want the scoped variant", got)
	}
}

func TestCodeExecKubernetesInWorkerModeIgnoresScopedSandboxVariants(t *testing.T) {
	useCodeExecWorkerMode(t)
	setScopedSandboxEnv(t)
	res := buildScopedSandboxResources(t)
	if res.networkPolicy == nil {
		t.Fatal("code_exec NetworkPolicy = nil, want the default deny policy")
	}
	podSpec := res.job.Spec.Template.Spec
	if podSpec.RuntimeClassName != nil {
		t.Fatalf("code_exec RuntimeClassName = %q, want unset", *podSpec.RuntimeClassName)
	}
	container := podSpec.Containers[0]
	if container.Image != "python:3.12-alpine" {
		t.Fatalf("code_exec image = %q, want the default python image", container.Image)
	}
	if container.SecurityContext != nil && container.SecurityContext.AppArmorProfile != nil {
		t.Fatalf("code_exec AppArmorProfile = %#v, want unset", container.SecurityContext.AppArmorProfile)
	}
	if podSpec.SecurityContext != nil && podSpec.SecurityContext.AppArmorProfile != nil {
		t.Fatalf("code_exec pod AppArmorProfile = %#v, want unset", podSpec.SecurityContext.AppArmorProfile)
	}
	if got := container.Resources.Limits[corev1.ResourceCPU]; got.String() != "500m" {
		t.Fatalf("code_exec CPU limit = %s, want 500m", got.String())
	}
	if got := container.Resources.Limits[corev1.ResourceMemory]; got.String() != "256Mi" {
		t.Fatalf("code_exec memory limit = %s, want 256Mi", got.String())
	}
}

func TestInProcessCodeExecInWorkerModeIgnoresScopedLocalLimitVariants(t *testing.T) {
	useCodeExecWorkerMode(t)
	setScopedCodeExecEnv(t, codeExecLocalCPUSecondsEnv, "999999")
	setScopedCodeExecEnv(t, codeExecLocalMemoryKBEnv, "999999999")
	setScopedCodeExecEnv(t, codeExecLocalMaxProcessesEnv, "999999")

	req := CodeExecutionRequest{
		Backend:  codeExecBackendInProcess,
		Tenant:   scopedSelectionTenant,
		Provider: scopedSelectionProvider,
	}
	if err := populateCodeExecRequestResourceAudit(&req); err != nil {
		t.Fatalf("populateCodeExecRequestResourceAudit() error = %v", err)
	}
	want := map[string]string{
		"cpu_seconds_limit": strconv.FormatInt(defaultCodeExecLocalCPUSeconds, 10),
		"memory_kb_limit":   strconv.FormatInt(defaultCodeExecLocalMemoryKB, 10),
		"max_processes":     strconv.FormatInt(defaultCodeExecLocalMaxProcesses, 10),
	}
	for key, value := range want {
		if got := req.ResourceAudit[key]; got != value {
			t.Errorf("local %s = %q, want default %q", key, got, value)
		}
	}
}

func assertInProcessFallsBackToKubernetes(t *testing.T, reason string) {
	t.Helper()
	t.Setenv(codeExecBackendEnv, "in-process")
	marker := filepath.Join(t.TempDir(), "ran")
	recorder := &recordingCodeExecutor{result: CodeExecResult{Output: "from kubernetes"}}
	tool := &CodeExecTool{
		workDir:      t.TempDir(),
		timeout:      5 * time.Second,
		allowedLangs: defaultCodeExecAllowedLangs(),
		denyPatterns: defaultDenyPatterns,
		executor:     recorder,
		backend:      codeExecBackendKubernetes,
	}
	args, err := json.Marshal(CodeExecArgs{Language: codeLanguageBash, Code: "touch " + marker})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var result CodeExecResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if recorder.calls != 1 || recorder.req.Backend != codeExecBackendKubernetes {
		t.Fatalf("kubernetes executor calls = %d backend = %q, want one kubernetes call", recorder.calls, recorder.req.Backend)
	}
	if result.Error != "" || result.Output != "from kubernetes" || !strings.Contains(result.Notice, reason) {
		t.Fatalf("result = %+v, want the kubernetes result with a notice mentioning %q", result, reason)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("in-process code ran although in-process is unavailable")
	}
}

func TestInProcessExecutorRefusesWhenServiceAccountTokenMounted(t *testing.T) {
	clearInProcessTokenSources(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("token"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	codeExecServiceAccountTokenFile = tokenFile
	marker := filepath.Join(t.TempDir(), "ran")
	result := (&InProcessCodeExecutor{}).Execute(context.Background(), CodeExecutionRequest{
		Language: codeLanguageBash,
		Code:     "touch " + marker,
		WorkDir:  t.TempDir(),
	})
	if result.ExitCode != -1 || !strings.Contains(result.Error, "ServiceAccount token") {
		t.Fatalf("result = %+v, want a refusal naming the ServiceAccount token", result)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("in-process code ran although a ServiceAccount token is available")
	}
}

func TestInProcessCodeExecFallsBackWhenServiceAccountTokenMounted(t *testing.T) {
	clearInProcessTokenSources(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("token"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	codeExecServiceAccountTokenFile = tokenFile
	assertInProcessFallsBackToKubernetes(t, "ServiceAccount token")
}

func TestInProcessCodeExecFallsBackWhenServiceAccountTokenPathReadable(t *testing.T) {
	clearInProcessTokenSources(t)
	tokenFile := filepath.Join(t.TempDir(), "projected-token")
	if err := os.WriteFile(tokenFile, []byte("token"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv(workerenv.ServiceAccountTokenPath, tokenFile)
	assertInProcessFallsBackToKubernetes(t, "ServiceAccount token")
}

func TestInProcessCodeExecFallsBackWhenServiceAccountTokenInEnv(t *testing.T) {
	clearInProcessTokenSources(t)
	t.Setenv(workerenv.ServiceAccountToken, "token")
	assertInProcessFallsBackToKubernetes(t, "ServiceAccount token")
}

func TestInProcessCodeExecRunsWithoutServiceAccountToken(t *testing.T) {
	clearInProcessTokenSources(t)
	tool := newInProcessCodeExecTestTool(t.TempDir(), 5*time.Second, nil)
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"language":"bash","code":"echo ok"}`))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var result CodeExecResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result.ExitCode != 0 || result.Output != "ok\n" {
		t.Fatalf("result = %+v, want ok", result)
	}
}

func TestInProcessCodeExecFallsBackInWorkerMode(t *testing.T) {
	clearInProcessTokenSources(t)
	useCodeExecWorkerMode(t)
	assertInProcessFallsBackToKubernetes(t, "AI workers run code_exec only with the kubernetes backend")
}

func TestCodeExecKubernetesDefaultImages(t *testing.T) {
	setKubernetesCodeExecTestEnv(t)
	tests := []struct {
		language string
		want     string
	}{
		{codeLanguagePython, "python:3.12-alpine"},
		{python3BinaryName, "python:3.12-alpine"},
		{codeLanguageJavaScript, "node:24-alpine"},
		{codeLanguageNode, "node:24-alpine"},
		{codeLanguageBash, "bash:5.2"},
		{codeLanguageShell, "bash:5.2"},
	}
	for _, tt := range tests {
		got, err := codeExecKubernetesImageForScope(tt.language, "", "")
		if err != nil {
			t.Fatalf("%s: %v", tt.language, err)
		}
		if got != tt.want {
			t.Fatalf("%s default image = %q, want %q", tt.language, got, tt.want)
		}
	}

	t.Setenv(codeExecKubernetesNodeImageEnv, "registry.example.test/node:custom")
	if got, _ := codeExecKubernetesImageForScope(codeLanguageNode, "", ""); got != "registry.example.test/node:custom" {
		t.Fatalf("node override = %q, want the env override", got)
	}
	t.Setenv(codeExecKubernetesImageEnv, "registry.example.test/all:custom")
	if got, _ := codeExecKubernetesImageForScope(codeLanguageNode, "", ""); got != "registry.example.test/all:custom" {
		t.Fatalf("generic override = %q, want the generic env override", got)
	}
}

func TestCodeExecKubernetesScopedImagePrecedence(t *testing.T) {
	setScopedCodeExecEnv(t, codeExecKubernetesNodeImageEnv, "")
	setScopedCodeExecEnv(t, codeExecKubernetesImageEnv, "")

	const (
		providerSuffix = "_PROVIDER_PROVIDER_A"
		tenantSuffix   = "_TENANT_TENANT_A"
	)
	for _, override := range []struct {
		env string
		tag string
	}{
		{codeExecKubernetesNodeImageEnv, "node"},
		{codeExecKubernetesNodeImageEnv + providerSuffix, "node-provider"},
		{codeExecKubernetesNodeImageEnv + tenantSuffix, "node-tenant"},
		{codeExecKubernetesNodeImageEnv + providerSuffix + tenantSuffix, "node-provider-tenant"},
		{codeExecKubernetesImageEnv, "generic"},
		{codeExecKubernetesImageEnv + providerSuffix, "generic-provider"},
		{codeExecKubernetesImageEnv + tenantSuffix, "generic-tenant"},
		{codeExecKubernetesImageEnv + providerSuffix + tenantSuffix, "generic-provider-tenant"},
	} {
		want := "registry.example.test/code-exec:" + override.tag
		t.Setenv(override.env, want)
		got, err := codeExecKubernetesImageForScope(codeLanguageNode, scopedSelectionProvider, scopedSelectionTenant)
		if err != nil || got != want {
			t.Fatalf("after setting %s: image = %q, error = %v; want %q", override.env, got, err, want)
		}
	}
}

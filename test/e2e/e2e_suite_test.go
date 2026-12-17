//go:build e2e
// +build e2e

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/orka-agents/orka/test/utils"
)

var (
	managerImage = "ghcr.io/orka-agents/orka:latest"

	aiWorkerImage                = "ghcr.io/orka-agents/orka/ai-worker:latest"
	generalWorkerImage           = "ghcr.io/orka-agents/orka/general-worker:latest"
	acpCodexRuntimeImage         = "ghcr.io/orka-agents/orka/acp-codex-runtime:e2e"
	acpClaudeRuntimeImage        = "ghcr.io/orka-agents/orka/acp-claude-runtime:e2e"
	acpCopilotRuntimeImage       = "ghcr.io/orka-agents/orka/acp-copilot-runtime:e2e"
	acpOpencodeRuntimeImage      = "ghcr.io/orka-agents/orka/acp-opencode-runtime:e2e"
	workspacePublisherImage      = "ghcr.io/orka-agents/orka/workspace-publisher:e2e"
	gatewayReferenceAdapterImage = "ghcr.io/orka-agents/orka/gateway-reference-adapter:e2e"
	gatewayNativeWorkerImage     = "ghcr.io/orka-agents/orka/gateway-e2e-worker:e2e"
	harnessV2FixtureImage        = "ghcr.io/orka-agents/orka/harness-v2-e2e-fixture:e2e"
	gatewayE2EEnvVar             = "E2E_GATEWAY"
	e2ePrebuiltImagesEnvVar      = "E2E_PREBUILT_IMAGES"
	managerRef                   string
	aiWorkerRef                  string
	generalWorkerRef             string
	gatewayNativeWorkerRef       string
	acpCodexRuntimeRef           string
	acpClaudeRuntimeRef          string
	acpCopilotRuntimeRef         string
	acpOpencodeRuntimeRef        string
	workspacePublisherRef        string
	e2eRegistryContainerName     string
	e2eRegistryAddress           string

	e2eOpenAIAPIKey            string
	e2eOpenAIBaseURL           string
	e2eOpenAIModel             string
	e2eAnthropicAPIKey         string
	e2eAnthropicBaseURL        string
	e2eAnthropicModel          string
	e2eGitHubToken             string
	e2eLiveCopilotProxyBaseURL string
	e2eACPIdlePoolTTL          time.Duration
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting orka e2e test suite\n")
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	By("loading e2e environment file")
	earlyEnvProjectDir, _ := utils.GetProjectDir()
	loadEnvFile(filepath.Join(earlyEnvProjectDir, "test", "e2e", ".env"))

	By("building all Docker images")
	buildE2EImages(e2eImageBuilds())

	By("loading all images into Kind cluster")

	images := []string{
		managerImage,
		aiWorkerImage,
		generalWorkerImage,
		harnessV2FixtureImage,
	}
	if !gatewayE2EEnabled() {
		images = append(images,
			fakeForgeImage,
			mockLLMCaptureImage,
			aimockAuthorityImage,
			fakeEntraImage,
		)
	}
	if gatewayE2EEnabled() {
		images = append(images, gatewayReferenceAdapterImage, gatewayNativeWorkerImage)
	}
	loadErrs := make([]error, len(images))
	var loadWG sync.WaitGroup
	for i, img := range images {
		loadWG.Go(func() {
			if err := utils.LoadImageToKindClusterWithName(img); err != nil {
				loadErrs[i] = fmt.Errorf("load image %s into Kind: %w", img, err)
			}
		})
	}
	loadWG.Wait()
	ExpectWithOffset(1, errors.Join(loadErrs...)).NotTo(HaveOccurred(), "Failed to load images into Kind")

	By("publishing digest-pinned platform images to a Kind-local registry")
	registry, registryContainer, err := prepareKindLocalRegistry()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to prepare Kind-local registry")
	e2eRegistryContainerName = registryContainer
	e2eRegistryAddress = registry
	type registryPush struct {
		source string
		target string
		dest   *string
	}
	pushes := []registryPush{
		{managerImage, "orka/controller:e2e", &managerRef},
		{aiWorkerImage, "orka/ai-worker:e2e", &aiWorkerRef},
		{generalWorkerImage, "orka/general-worker:e2e", &generalWorkerRef},
		{workspacePublisherImage, "orka/workspace-publisher:e2e", &workspacePublisherRef},
	}
	if gatewayE2EEnabled() {
		pushes = append(pushes, registryPush{gatewayNativeWorkerImage, "orka/gateway-e2e-worker:e2e", &gatewayNativeWorkerRef})
		placeholderDigest := "@sha256:" + strings.Repeat("0", 64)
		acpCodexRuntimeRef = "example.invalid/orka/acp-codex-runtime" + placeholderDigest
		acpClaudeRuntimeRef = "example.invalid/orka/acp-claude-runtime" + placeholderDigest
		acpCopilotRuntimeRef = "example.invalid/orka/acp-copilot-runtime" + placeholderDigest
		acpOpencodeRuntimeRef = "example.invalid/orka/acp-opencode-runtime" + placeholderDigest
	} else {
		pushes = append(pushes,
			registryPush{acpCodexRuntimeImage, "orka/acp-codex-runtime:e2e", &acpCodexRuntimeRef},
			registryPush{acpClaudeRuntimeImage, "orka/acp-claude-runtime:e2e", &acpClaudeRuntimeRef},
			registryPush{acpCopilotRuntimeImage, "orka/acp-copilot-runtime:e2e", &acpCopilotRuntimeRef},
			registryPush{acpOpencodeRuntimeImage, "orka/acp-opencode-runtime:e2e", &acpOpencodeRuntimeRef},
		)
	}
	pushErrs := make([]error, len(pushes))
	var pushWG sync.WaitGroup
	for i, push := range pushes {
		pushWG.Go(func() {
			ref, pushErr := pushImageToLocalRegistry(registry, push.source, push.target)
			if pushErr != nil {
				pushErrs[i] = fmt.Errorf("publish %s: %w", push.target, pushErr)
				return
			}
			*push.dest = ref
		})
	}
	pushWG.Wait()
	ExpectWithOffset(1, errors.Join(pushErrs...)).NotTo(HaveOccurred(), "Failed to publish platform images")

	By("loading e2e environment configuration")
	projectDir, _ := utils.GetProjectDir()
	loadEnvFile(filepath.Join(projectDir, "test", "e2e", ".env"))
	e2eOpenAIAPIKey = os.Getenv("E2E_OPENAI_API_KEY")
	e2eOpenAIBaseURL = os.Getenv("E2E_OPENAI_BASE_URL")
	e2eOpenAIModel = os.Getenv("E2E_OPENAI_MODEL")
	e2eAnthropicAPIKey = os.Getenv("E2E_ANTHROPIC_API_KEY")
	e2eAnthropicBaseURL = os.Getenv("E2E_ANTHROPIC_BASE_URL")
	e2eAnthropicModel = os.Getenv("E2E_ANTHROPIC_MODEL")
	e2eGitHubToken = os.Getenv("E2E_GITHUB_TOKEN")
	e2eLiveCopilotProxyBaseURL = firstSetEnv(
		"E2E_LIVE_COPILOT_PROXY_BASE_URL",
		"E2E_COPILOT_PROXY_BASE_URL",
		"COPILOT_PROXY_BASE_URL",
	)
	configureMockLLMCredentials()

	By("bootstrapping manager namespace identity")
	cmd := exec.Command("bash", filepath.Join(projectDir, "scripts", "lib", "ensure-static-mode-namespace.sh"),
		"kubectl", namespace, "harness-v2")
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to bootstrap manager namespace identity")

	By("labeling the namespace to enforce the restricted security policy")
	cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
		"pod-security.kubernetes.io/enforce=restricted")
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

	By("creating the Vekil namespace required by the production ingress policy")
	cmd = exec.Command("kubectl", "create", "namespace", "vekil-system", "--dry-run=client", "-o", "yaml")
	vekilNamespace, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to render the Vekil namespace")
	cmd = exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(vekilNamespace)
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to create the Vekil namespace")

	if e2eMockLLMEnabled() && !gatewayE2EEnabled() {
		By("deploying the aimock mock LLM for providers without a live key")
		suiteMockLLM.deploy(projectDir)
	}

	By("creating e2e K8s secrets from environment variables")
	if e2eOpenAIAPIKey != "" {
		err = createK8sSecret("e2e-openai-secret", namespace, map[string]string{"api-key": e2eOpenAIAPIKey})
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to create OpenAI secret")
		_, _ = fmt.Fprintf(GinkgoWriter, "Created e2e-openai-secret\n")
	}
	if e2eAnthropicAPIKey != "" {
		anthropicSecretData := map[string]string{"ANTHROPIC_API_KEY": e2eAnthropicAPIKey}
		if e2eAnthropicBaseURL != "" {
			anthropicSecretData["ANTHROPIC_BASE_URL"] = e2eAnthropicBaseURL
		}
		err = createK8sSecret("e2e-anthropic-secret", namespace, anthropicSecretData)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to create Anthropic secret")
		_, _ = fmt.Fprintf(GinkgoWriter, "Created e2e-anthropic-secret\n")
	}
	if e2eGitHubToken != "" {
		err = createK8sSecret("e2e-github-secret", namespace, map[string]string{"GITHUB_TOKEN": e2eGitHubToken})
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to create GitHub secret")
		_, _ = fmt.Fprintf(GinkgoWriter, "Created e2e-github-secret\n")
	}

	By("installing CRDs")
	cmd = exec.Command("make", "install")
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to install CRDs")

	By("waiting for CRDs to be established")
	requiredCRDs := []string{
		"tasks.core.orka.ai",
		"agents.core.orka.ai",
		"agentruntimes.core.orka.ai",
		"runtimepools.core.orka.ai",
		"tools.core.orka.ai",
		"providers.core.orka.ai",
		"skills.core.orka.ai",
		"repositoryscans.core.orka.ai",
		"repositorymonitors.core.orka.ai",
		"substrateactorpools.core.orka.ai",
	}
	if gatewayE2EEnabled() {
		requiredCRDs = append(requiredCRDs,
			"gatewayclasses.gateway.orka.ai",
			"gateways.gateway.orka.ai",
			"gatewaybindings.gateway.orka.ai",
		)
	}
	Eventually(func(g Gomega) {
		for _, crd := range requiredCRDs {

			cmd := exec.Command("kubectl", "wait", "--for=condition=Established",
				"crd/"+crd, "--timeout=30s")
			_, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred(), "CRD %s not established", crd)
		}
	}, 60*time.Second, time.Second).Should(Succeed())

	By("bootstrapping test-only admission TLS")
	cmd = exec.Command("bash", filepath.Join(projectDir, "scripts", "lib", "e2e-admission-tls.sh"))
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to bootstrap admission TLS")

	if e2eLiveCopilotProxyBaseURL == "" && !e2eFlagEnabled(mockLLMDisableEnvVar) {
		By("seeding the mock upstream proxy bearer before controller and pool creation")
		err = createK8sSecret("provider-auth-proxy", namespace, map[string]string{"token": mockLLMProviderCanary})
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to seed mock proxy bearer")
	}

	By("deploying the controller-manager")
	cmd = exec.Command("make", "deploy",
		fmt.Sprintf("IMG=%s", managerRef),
		fmt.Sprintf("AI_WORKER_IMG=%s", aiWorkerRef),
		fmt.Sprintf("GENERAL_WORKER_IMG=%s", generalWorkerRef),
		fmt.Sprintf("ACP_CODEX_RUNTIME_IMG=%s", acpCodexRuntimeRef),
		fmt.Sprintf("ACP_CLAUDE_RUNTIME_IMG=%s", acpClaudeRuntimeRef),
		fmt.Sprintf("ACP_COPILOT_RUNTIME_IMG=%s", acpCopilotRuntimeRef),
		fmt.Sprintf("ACP_OPENCODE_RUNTIME_IMG=%s", acpOpencodeRuntimeRef),
		fmt.Sprintf("WORKSPACE_PUBLISHER_IMG=%s", workspacePublisherRef),
	)
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

	By("granting the E2E caller access to the external API")
	cmd = exec.Command("kubectl", "create", "rolebinding", "e2e-api-editor",
		"-n", namespace, "--clusterrole=orka-api-editor-role",
		fmt.Sprintf("--serviceaccount=%s:%s", namespace, serviceAccountName),
		"--dry-run=client", "-o", "yaml")
	apiRoleBinding, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to render E2E API RoleBinding")
	cmd = exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(apiRoleBinding)
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to apply E2E API RoleBinding")

	By("resolving the controller-manager deployment name")
	var controllerManagerDeployment string
	Eventually(func(g Gomega) {
		name, err := controllerManagerDeploymentName()
		g.Expect(err).NotTo(HaveOccurred(), "Failed to resolve the controller-manager deployment")
		g.Expect(name).NotTo(BeEmpty(), "controller-manager deployment name was empty")
		controllerManagerDeployment = name
	}, 30*time.Second, time.Second).Should(Succeed())
	_, _ = fmt.Fprintf(GinkgoWriter, "Resolved controller-manager deployment: %s\n", controllerManagerDeployment)

	By("verifying the Task provenance webhook is installed")
	cmd = exec.Command("kubectl", "get", "validatingwebhookconfiguration", "orka-admission",
		"-o", "jsonpath={.webhooks[*].clientConfig.service.path}")
	webhookPaths, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to read the orka-admission webhooks")
	ExpectWithOffset(1, webhookPaths).To(ContainSubstring("/validate-core-orka-ai-v1alpha1-task-provenance"))

	By("patching the controller-manager deployment to use kind-loaded images")
	idleTTL := strings.TrimSpace(os.Getenv("E2E_ACP_IDLE_POOL_TTL"))
	if idleTTL == "" {
		idleTTL = "5s"
	}
	e2eACPIdlePoolTTL, err = time.ParseDuration(idleTTL)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "E2E_ACP_IDLE_POOL_TTL must be a Go duration")
	cmd = exec.Command(
		"kubectl", "patch", "deployment", controllerManagerDeployment, "-n", namespace, "--type=strategic",
		"-p", `{"spec":{"template":{"spec":{"containers":[{"name":"manager","imagePullPolicy":"IfNotPresent","env":[`+
			`{"name":"ORKA_ACP_IDLE_POOL_TTL","value":"`+e2eACPIdlePoolTTL.String()+`"},`+
			`{"name":"ORKA_TASK_PROVENANCE_ADMISSION_EXTERNAL","value":"true"},`+
			`{"name":"ORKA_ENABLE_WORKSPACE_PROVIDER_API","value":"true"},`+
			`{"name":"ORKA_WORKSPACE_CLASS_USE_ADMISSION_ENABLED","value":"true"},`+
			`{"name":"ORKA_ACP_WORKSPACE_DISPATCH_ENABLED","value":"true"},`+
			`{"name":"ORKA_ACP_TOOLBOXES_ENABLED","value":"true"},`+
			`{"name":"ORKA_ACP_TOOLBOX_ALLOWED_REGISTRIES","value":"`+e2eRegistryAddress+"/"+repositoryConfigSkillRegistryPath+`"},`+
			`{"name":"ORKA_ACP_SKILLS_ENABLED","value":"true"},`+
			`{"name":"ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS","value":"i-understand-tokens-may-leave-the-cluster"},`+
			`{"name":"ORKA_CONNECTOR_CALLBACK_BASE_URL","value":"http://localhost:18080"}],`+
			`"volumeMounts":[{"name":"e2e-workspace-webhook-tls",`+
			`"mountPath":"/tmp/k8s-webhook-server/serving-certs","readOnly":true}]}],`+
			`"volumes":[{"name":"e2e-workspace-webhook-tls","secret":{"secretName":"orka-admission-tls"}}]}}}}`,
	)
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to patch controller-manager imagePullPolicy")

	By("waiting for controller-manager to be ready")
	cmd = exec.Command("kubectl", "rollout", "status", "deployment/"+controllerManagerDeployment,
		"-n", namespace, "--timeout="+controllerRolloutTimeout(controllerManagerDeployment).String())
	_, err = utils.Run(cmd)
	if err != nil {
		dumpControllerManagerDiagnostics()
	}
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed waiting for the controller-manager rollout")
	waitControllerWriteFencesOpen()
})

var _ = AfterSuite(func() {
	report := e2eSuiteCleanupEvidence{SchemaVersion: 1, StartedAt: time.Now().UTC()}
	defer func() {
		report.FinishedAt = time.Now().UTC()
		Expect(saveE2ESuiteCleanup(report)).To(Succeed(), "Failed to preserve suite cleanup evidence")
	}()
	step := func(name string, cleanup func() error) {
		By(name)
		report.Stage = name
		Expect(saveE2ESuiteCleanup(report)).To(Succeed())
		ExpectWithOffset(1, cleanup()).To(Succeed(), "Normal E2E cleanup must complete before cluster teardown")
		report.Completed = append(report.Completed, name)
	}
	step("cleaning up the curl pod for metrics", func() error {
		return runBoundedE2ECleanup(30*time.Second, "kubectl", "delete", "pod", "curl-metrics",
			"-n", namespace, "--ignore-not-found", "--wait=true", "--timeout=20s")
	})
	step("finalizing exact Tasks and archiving Sessions before runtime owners", cleanupRemainingE2ETasks)
	step("deleting Tools before execution workspaces and actor pools", func() error {
		return deleteAllE2EResources("tools.core.orka.ai", true, 45*time.Second)
	})
	step("deleting execution workspaces before workspace classes and providers", func() error {
		return deleteAllE2EResources("executionworkspaces.workspace.orka.ai", true, 45*time.Second)
	})
	step("deleting Agents before their runtime owners", func() error {
		return deleteAllE2EResources("agents.core.orka.ai", true, 45*time.Second)
	})
	step("finalizing external AgentRuntime registrations while the controller is still running", func() error {
		return deleteAllE2EResources("agentruntimes.core.orka.ai", true, 2*time.Minute)
	})
	step("deleting ACP RuntimePools while the controller is still running", func() error {
		return deleteAllE2EResources("runtimepools.core.orka.ai", true, 2*time.Minute)
	})
	for _, resource := range []string{
		"substrateactorpools.core.orka.ai",
		"outboundaccesspolicies.core.orka.ai",
		"connections.core.orka.ai",
		"connectorproviders.core.orka.ai",
		"executionworkspacepools.workspace.orka.ai",
		"executionworkspaceclasses.workspace.orka.ai",
	} {
		step("deleting "+resource, func() error {
			return deleteAllE2EResources(resource, true, 45*time.Second)
		})
	}
	step("deleting cluster-scoped execution workspace providers last", func() error {
		return deleteAllE2EResources("executionworkspaceproviders.workspace.orka.ai", false, 45*time.Second)
	})
	for _, s := range []string{"e2e-openai-secret", "e2e-anthropic-secret", "e2e-github-secret"} {
		step("deleting "+s, func() error {
			return runBoundedE2ECleanup(30*time.Second, "kubectl", "delete", "secret", s,
				"-n", namespace, "--ignore-not-found", "--wait=true", "--timeout=20s")
		})
	}
	if e2eMockLLMEnabled() && !gatewayE2EEnabled() {
		step("deleting the aimock mock LLM", suiteMockLLM.delete)
	}
	step("undeploying the controller-manager", func() error {
		return runBoundedE2ECleanup(2*time.Minute, "make", "undeploy", "ignore-not-found=true")
	})
	step("uninstalling CRDs", func() error {
		return runBoundedE2ECleanup(2*time.Minute, "make", "uninstall", "ignore-not-found=true")
	})
	step("removing manager namespace", func() error {
		return runBoundedE2ECleanup(60*time.Second, "kubectl", "delete", "ns", namespace,
			"--ignore-not-found", "--wait=true", "--timeout=45s")
	})
	if e2eRegistryContainerName != "" {
		step("removing the Kind-local image registry", func() error {
			return runBoundedE2ECleanup(30*time.Second, "docker", "rm", "-f", e2eRegistryContainerName)
		})
	}
	report.Stage, report.Passed = "complete", true
})

func deleteAllE2EResources(resource string, namespaced bool, timeout time.Duration) error {
	args := []string{
		"delete", resource, "--all", "--ignore-not-found", "--wait=true", "--timeout=" + timeout.String(),
	}
	if namespaced {
		args = append(args, "-n", namespace)
	}
	return runBoundedE2ECleanup(timeout+10*time.Second, "kubectl", args...)
}

func runBoundedE2ECleanup(timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("cleanup command %s exceeded %s: %w", name, timeout, ctx.Err())
		}
		return fmt.Errorf("cleanup command %s failed; output omitted", name)
	}
	return nil
}

func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "No .env file at %s (using environment directly)\n", path)
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		if os.Getenv(key) == "" {
			os.Setenv(key, val)
		}
	}
}

func dumpControllerManagerDiagnostics() {
	By("dumping controller-manager diagnostics")

	for _, args := range [][]string{
		{"get", "pods", "-l", "control-plane=controller-manager", "-n", namespace, "-o", "wide"},
		{"describe", "pods", "-l", "control-plane=controller-manager", "-n", namespace},
		{"logs", "-l", "control-plane=controller-manager", "-n", namespace, "--all-containers=true", "--prefix=true", "--tail=500"},
		{"get", "lease", "03b49a10.orka.ai", "-n", namespace, "-o", "yaml"},
		{"get", "controllerepoch", "-n", namespace, "-o", "yaml"},
		{"get", "events", "-n", namespace, "--sort-by=.lastTimestamp"},
		{"get", "deployments", "-l", "control-plane=controller-manager", "-n", namespace, "-o", "yaml"},
	} {
		cmd := exec.Command("kubectl", args...)
		output, err := utils.Run(cmd)
		if err != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "diagnostic command failed: kubectl %s\n%v\n", strings.Join(args, " "), err)
			continue
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "diagnostic output: kubectl %s\n%s\n", strings.Join(args, " "), output)
	}
}

func controllerManagerDeploymentName() (string, error) {
	cmd := exec.Command("kubectl", "get", "deployments", "-l", "control-plane=controller-manager",
		"-n", namespace, "-o", "jsonpath={.items[0].metadata.name}")
	output, err := utils.Run(cmd)
	if err != nil {
		return "", err
	}

	name := strings.TrimSpace(output)
	if name == "" {
		return "", fmt.Errorf("no controller-manager deployment found")
	}

	return name, nil
}

const controllerRolloutStartupMargin = 3 * time.Minute

const controllerRolloutMinimumTimeout = 5 * time.Minute

func controllerRolloutTimeout(deployment string) time.Duration {
	output, err := utils.Run(exec.Command("kubectl", "get", "deployment", deployment, "-n", namespace,
		"-o", "jsonpath={.spec.template.spec.terminationGracePeriodSeconds}"))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "failed to read the controller-manager termination grace period")
	grace := int64(corev1.DefaultTerminationGracePeriodSeconds)
	if value := strings.TrimSpace(output); value != "" {
		grace, err = strconv.ParseInt(value, 10, 64)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "invalid controller-manager termination grace period %q", value)
	}
	return max(time.Duration(grace)*time.Second+controllerRolloutStartupMargin, controllerRolloutMinimumTimeout)
}

func createK8sSecret(name, ns string, data map[string]string) error {
	secret := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]string{
			"name":      name,
			"namespace": ns,
		},
		"type":       "Opaque",
		"stringData": data,
	}
	manifest, err := json.Marshal(secret)
	if err != nil {
		return fmt.Errorf("failed to marshal secret: %w", err)
	}

	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(string(manifest))
	_, err = utils.Run(cmd)
	return err
}

func prepareKindLocalRegistry() (string, string, error) {
	cluster := strings.TrimSpace(os.Getenv("KIND_CLUSTER"))
	if cluster == "" {
		cluster = "kind"
	}
	containerName := sanitizeDockerName(cluster + "-e2e-registry")
	_, _ = utils.Run(exec.Command("docker", "rm", "-f", containerName))
	if output, err := utils.Run(exec.Command(
		"docker", "run", "-d", "--name", containerName, "--network", "kind", "-p", "127.0.0.1::5000", "registry:2",
	)); err != nil {
		return "", "", fmt.Errorf("start local registry: %s: %w", strings.TrimSpace(output), err)
	}

	output, err := utils.Run(exec.Command("docker", "port", containerName, "5000/tcp"))
	if err != nil {
		return "", "", err
	}
	hostPort := strings.TrimSpace(output)
	if comma := strings.IndexByte(hostPort, ','); comma >= 0 {
		hostPort = hostPort[:comma]
	}
	colon := strings.LastIndexByte(hostPort, ':')
	if colon < 0 || colon == len(hostPort)-1 {
		return "", "", fmt.Errorf("unexpected registry port mapping %q", hostPort)
	}
	registry := "localhost:" + hostPort[colon+1:]
	client := http.Client{Timeout: time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, requestErr := client.Get("http://" + registry + "/v2/")
		if requestErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			return "", "", fmt.Errorf("local registry %s did not become ready", registry)
		}
		time.Sleep(250 * time.Millisecond)
	}

	kindBinary := firstSetEnv("KIND")
	if kindBinary == "" {
		kindBinary = "kind"
	}
	nodesOutput, err := utils.Run(exec.Command(kindBinary, "get", "nodes", "--name", cluster))
	if err != nil {
		return "", "", err
	}
	hosts := fmt.Sprintf(`server = "http://%s"
[host."http://%s:5000"]
  capabilities = ["pull", "resolve"]
`, registry, containerName)
	for _, node := range utils.GetNonEmptyLines(nodesOutput) {
		dir := "/etc/containerd/certs.d/" + registry
		if _, err := utils.Run(exec.Command("docker", "exec", node, "mkdir", "-p", dir)); err != nil {
			return "", "", err
		}
		cmd := exec.Command("docker", "exec", "-i", node, "sh", "-c", "cat > "+dir+"/hosts.toml")
		cmd.Stdin = strings.NewReader(hosts)
		if _, err := utils.Run(cmd); err != nil {
			return "", "", err
		}
	}
	return registry, containerName, nil
}

func pushImageToLocalRegistry(registry, sourceImage, targetPath string) (string, error) {
	target := registry + "/" + targetPath
	if _, err := utils.Run(exec.Command("docker", "tag", sourceImage, target)); err != nil {
		return "", err
	}
	if _, err := utils.Run(exec.Command("docker", "push", target)); err != nil {
		return "", err
	}
	output, err := utils.Run(exec.Command("docker", "image", "inspect", "--format", `{{range .RepoDigests}}{{println .}}{{end}}`, target))
	if err != nil {
		return "", err
	}
	prefix := strings.TrimSuffix(target, ":e2e") + "@sha256:"
	for _, line := range utils.GetNonEmptyLines(output) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return line, nil
		}
	}
	return "", fmt.Errorf("no digest reference found for %s", target)
}

func sanitizeDockerName(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_.")

}

type e2eImageBuild struct {
	image string
	args  []string
}

func e2eImageBuilds() []e2eImageBuild {
	makeTarget := func(target, variable, image string) e2eImageBuild {
		return e2eImageBuild{image: image, args: []string{"make", target, variable + "=" + image}}
	}
	dockerBuild := func(image, dockerfile string) e2eImageBuild {
		return e2eImageBuild{image: image, args: []string{"docker", "build", "-t", image, "-f", dockerfile, "."}}
	}
	builds := []e2eImageBuild{
		makeTarget("docker-build", "IMG", managerImage),
		makeTarget("docker-build-ai-worker", "AI_WORKER_IMG", aiWorkerImage),
		makeTarget("docker-build-general-worker", "GENERAL_WORKER_IMG", generalWorkerImage),
		makeTarget("docker-build-workspace-publisher", "WORKSPACE_PUBLISHER_IMG", workspacePublisherImage),
		dockerBuild(harnessV2FixtureImage, "cmd/orka-harness-v2-e2e-fixture/Dockerfile"),
	}
	if gatewayE2EEnabled() {
		builds = append(builds,
			dockerBuild(gatewayReferenceAdapterImage, "cmd/orka-gateway-reference-adapter/Dockerfile"),
			dockerBuild(gatewayNativeWorkerImage, "cmd/orka-gateway-e2e-worker/Dockerfile"),
		)
		return builds
	}
	builds = append(builds,
		makeTarget("docker-build-acp-codex-runtime", "ACP_CODEX_RUNTIME_IMG", acpCodexRuntimeImage),
		makeTarget("docker-build-acp-claude-runtime", "ACP_CLAUDE_RUNTIME_IMG", acpClaudeRuntimeImage),
		makeTarget("docker-build-acp-copilot-runtime", "ACP_COPILOT_RUNTIME_IMG", acpCopilotRuntimeImage),
		makeTarget("docker-build-acp-opencode-runtime", "ACP_OPENCODE_RUNTIME_IMG", acpOpencodeRuntimeImage),
		dockerBuild(fakeForgeImage, "test/fixtures/fakeforge/Dockerfile"),
		dockerBuild(mockLLMCaptureImage, "test/fixtures/aimockcapture/Dockerfile"),
		dockerBuild(aimockAuthorityImage, "test/fixtures/aimockauthority/Dockerfile"),
		dockerBuild(fakeEntraImage, "test/fixtures/fakeentra/Dockerfile"),
	)
	return builds
}

func buildE2EImages(builds []e2eImageBuild) {
	if e2eFlagEnabled(e2ePrebuiltImagesEnvVar) {
		for _, build := range builds {
			_, err := utils.Run(exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", build.image))
			ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Prebuilt image %s is not loaded into Docker", build.image)
		}
		return
	}
	jobs := 3
	if value := strings.TrimSpace(os.Getenv("E2E_IMAGE_BUILD_JOBS")); value != "" {
		parsed, err := strconv.Atoi(value)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "E2E_IMAGE_BUILD_JOBS must be an integer")
		ExpectWithOffset(1, parsed).To(BeNumerically(">=", 1), "E2E_IMAGE_BUILD_JOBS must be at least 1")
		jobs = parsed
	}
	cacheSrc := strings.TrimSpace(os.Getenv("E2E_BUILDX_CACHE_SRC"))
	cacheDest := strings.TrimSpace(os.Getenv("E2E_BUILDX_CACHE_DEST"))
	start := time.Now()
	slots := make(chan struct{}, jobs)
	errs := make([]error, len(builds))
	var wg sync.WaitGroup
	for i, build := range builds {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			began := time.Now()
			args := build.args
			if cacheSrc != "" || cacheDest != "" {
				args = e2eBuildxLocalCommand(build, cacheSrc, cacheDest)
			}
			if _, err := utils.Run(exec.Command(args[0], args[1:]...)); err != nil {
				errs[i] = fmt.Errorf("build %s: %w", build.image, err)
				return
			}
			_, _ = fmt.Fprintf(GinkgoWriter, "built %s in %s\n", build.image, time.Since(began).Round(time.Second))
		})
	}
	wg.Wait()
	_, _ = fmt.Fprintf(GinkgoWriter, "built %d images in %s with %d jobs\n",
		len(builds), time.Since(start).Round(time.Second), jobs)
	ExpectWithOffset(1, errors.Join(errs...)).NotTo(HaveOccurred(), "Failed to build Docker images")
}

func e2eBuildxLocalCommand(build e2eImageBuild, cacheSrc, cacheDest string) []string {
	dockerfile, ok := e2eBuildDockerfile(build)
	if !ok {
		return build.args
	}
	scope := sanitizeDockerName(build.image)
	args := []string{"docker", "buildx", "build", "--load", "-t", build.image, "-f", dockerfile}
	if cacheSrc != "" {
		scopeSrc := filepath.Join(cacheSrc, scope)
		if _, err := os.Stat(filepath.Join(scopeSrc, "index.json")); err == nil {
			args = append(args, "--cache-from", "type=local,src="+scopeSrc)
		}
	}
	if cacheDest != "" && !strings.HasPrefix(dockerfile, "workers/acp/images/") {
		scopeDest := filepath.Join(cacheDest, scope)
		if err := os.MkdirAll(scopeDest, 0o755); err == nil {
			args = append(args, "--cache-to", "type=local,dest="+scopeDest+",mode=min,compression=zstd")
		}
	}
	args = append(args, ".")
	return args
}

func e2eBuildDockerfile(build e2eImageBuild) (string, bool) {
	args := build.args
	if len(args) == 3 && args[0] == "make" {
		dockerfile, ok := map[string]string{
			"docker-build":                      "Dockerfile",
			"docker-build-ai-worker":            "workers/ai/Dockerfile",
			"docker-build-general-worker":       "workers/general/Dockerfile",
			"docker-build-acp-codex-runtime":    "workers/acp/images/codex/Dockerfile",
			"docker-build-acp-claude-runtime":   "workers/acp/images/claude/Dockerfile",
			"docker-build-acp-copilot-runtime":  "workers/acp/images/copilot/Dockerfile",
			"docker-build-acp-opencode-runtime": "workers/acp/images/opencode/Dockerfile",
			"docker-build-workspace-publisher":  "workers/publisher/Dockerfile",
		}[args[1]]
		return dockerfile, ok
	}
	if len(args) == 7 && args[0] == "docker" && args[1] == "build" && args[2] == "-t" && args[4] == "-f" && args[6] == "." {
		return args[5], true
	}
	return "", false
}

func gatewayE2EEnabled() bool {
	return e2eFlagEnabled(gatewayE2EEnvVar)
}

func e2eFlagEnabled(name string) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	return value == "1" || value == "true" || value == "yes"

}

func firstSetEnv(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

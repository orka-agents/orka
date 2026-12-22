/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	orkaadmission "github.com/orka-agents/orka/internal/admission"
	"github.com/orka-agents/orka/internal/agenthost"
	"github.com/orka-agents/orka/internal/agentidentity"
	"github.com/orka-agents/orka/internal/ahphost"
	"github.com/orka-agents/orka/internal/api"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/connectors"
	"github.com/orka-agents/orka/internal/connectors/credential"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/entraclient"
	"github.com/orka-agents/orka/internal/envutil"
	"github.com/orka-agents/orka/internal/executionmode"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/githubauth"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/k8scaps"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/liveevents"
	_ "github.com/orka-agents/orka/internal/llm/anthropic"
	_ "github.com/orka-agents/orka/internal/llm/openai"
	_ "github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/outboundaccess"
	"github.com/orka-agents/orka/internal/provideridentity"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/storageconfig"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"

	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/taskwebhook"
	"github.com/orka-agents/orka/internal/teammate"
	"github.com/orka-agents/orka/internal/tokenexchange"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/tracing"
	"github.com/orka-agents/orka/internal/usage"
	"github.com/orka-agents/orka/internal/worker"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/internal/workspace"
	"github.com/orka-agents/orka/internal/workspacecredential"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	// +kubebuilder:scaffold:imports
)

const (
	taskResourceKind            = "Task"
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	serviceAccountTokenFile     = "/var/run/secrets/kubernetes.io/serviceaccount/token" // #nosec G101 -- a path, not a credential.
	controllerLeaderElectionID  = "03b49a10.orka.ai"
	storageConfigResolveTimeout = 30 * time.Second
)

var (
	scheme                       = runtime.NewScheme()
	setupLog                     = ctrl.Log.WithName("setup")
	controllerProcessIncarnation = uuid.NewString()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))

	utilruntime.Must(corev1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1alpha1.AddToScheme(scheme))
	utilruntime.Must(workspacev1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func splitCommaList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func validateAgentIdentityProvenance(config agentidentity.Config, provenanceProtected bool) error {
	if config.Entra != nil && !provenanceProtected {
		return fmt.Errorf("an Agent identity issuer requires Task provenance admission (--task-provenance-admission-enabled or --task-provenance-admission-external) to protect how Tasks record who created them")
	}
	return nil
}

func validateWorkspaceProviderSecurityConfig(apiEnabled, classUseAdmissionEnabled, provenanceProtected bool) error {
	if apiEnabled && !classUseAdmissionEnabled {
		return fmt.Errorf("workspace provider API requires workspace class use admission")
	}
	if apiEnabled && !provenanceProtected {
		return fmt.Errorf("workspace provider API requires Task provenance admission (--task-provenance-admission-enabled or --task-provenance-admission-external) to protect the reserved workspace settlement metadata")
	}
	return nil
}

func validateOperatorAccessSecurityConfig(enabled, provenanceProtected bool) error {
	if enabled && !provenanceProtected {
		return fmt.Errorf("--operator-workspace-access-enabled requires Task provenance admission (--task-provenance-admission-enabled or --task-provenance-admission-external) to protect the operator taint")
	}
	return nil
}

func validateStaticTrustedServiceReferences(
	watchNamespace string,
	trust outboundaccess.TrustConfig,
) error {
	watchNamespace = strings.TrimSpace(watchNamespace)
	for _, ref := range append(trust.Gateways.References(), trust.TokenEndpoints.References()...) {
		if ref.Namespace != watchNamespace {
			return fmt.Errorf(
				"trusted Service %s/%s:%d must be in controller watch namespace %q",
				ref.Namespace,
				ref.Name,
				ref.Port,
				watchNamespace,
			)
		}
	}
	return nil
}

func workspaceCleanupAPIsInstalled(mapper meta.RESTMapper) (bool, error) {
	for _, gvk := range []schema.GroupVersionKind{
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceProvider"),
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspacePool"),
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceClass"),
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspace"),
	} {
		if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			if meta.IsNoMatchError(err) {
				return false, nil
			}
			return false, fmt.Errorf("discover %s: %w", gvk.String(), err)
		}
	}
	return true, nil
}

func workspaceCheckpointAPIInstalled(mapper meta.RESTMapper) (bool, error) {
	gvk := workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceCheckpoint")
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("discover %s: %w", gvk.String(), err)
	}
	return true, nil
}

func managerWebhookAdmissionEnabled(taskProvenanceEnabled, workspaceClassUseEnabled bool) bool {
	return taskProvenanceEnabled || workspaceClassUseEnabled
}

func validateDisabledSubstrateRecoveryConfig(
	ctx context.Context,
	reader crclient.Reader,
	watchNamespace string,
	cfg controller.SubstrateConfig,
	configErr error,
) error {
	if reader == nil {
		return fmt.Errorf("kubernetes reader is required to discover existing substrate resources")
	}

	recoveryState, routerRequired, err := controller.FindSubstrateMCPRecoveryState(ctx, reader, watchNamespace)
	if err != nil {
		return err
	}
	if recoveryState == "" {
		return nil
	}
	if configErr != nil {
		return fmt.Errorf("parse substrate recovery configuration for existing %s: %w", recoveryState, configErr)
	}
	validate := cfg.ValidateControl
	if routerRequired {
		validate = cfg.ValidateMCPTools
	}
	if err := validate(); err != nil {
		return fmt.Errorf("existing substrate %s requires valid recovery configuration: %w", recoveryState, err)
	}
	return nil
}

func validateSubstrateStartupConfig(mcpToolsEnabled bool, cfg controller.SubstrateConfig, configErr error) error {
	if errors.Is(configErr, controller.ErrRemovedSubstrateSetting) {
		return configErr
	}
	if !mcpToolsEnabled {
		return nil
	}
	if configErr != nil {
		return fmt.Errorf("invalid substrate configuration from environment: %w", configErr)
	}
	if err := cfg.ValidateMCPTools(); err != nil {
		return fmt.Errorf("invalid substrate configuration: %w", err)
	}
	return nil
}

// nolint:gocyclo
func main() {
	acpUpgradeDrainOptions := controller.DefaultACPUpgradeDrainOptions()
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookCertRotationSecret, webhookCertRotationWebhook, webhookCertRotationDNSName string
	var taskProvenanceAdmissionEnabled bool
	var taskProvenanceAdmissionExternal bool
	var workspaceClassUseAdmissionEnabled bool
	var agentUseAuthorizationEnabled bool
	var providerUseAuthorizationEnabled bool
	var containerTaskSecretUseEnabled bool
	var containerTaskSecretUsePolicyName string
	var agentIdentityEntraTenantID, agentIdentityEntraBlueprintClientID string
	var agentIdentityEntraAuthority, agentIdentityTokenFile string
	var providerIdentitiesValue, providerIdentityTokenFile string
	var agentIdentityMaxDelegationAge time.Duration
	var taskProvenanceAdmissionTrustedUsers string
	var taskProvenanceAdmissionTrustedServiceAccounts string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var apiPort int
	var nativeSessionMaxBytes int
	var watchNamespace string
	var generalWorkerImage string
	var sessionLoaderImage string
	var aiWorkerServiceAccountName string
	var vendorWorkerServiceAccountName string
	var containerWorkerServiceAccountName string
	var aiWorkerClusterRoleName string
	var vendorWorkerClusterRoleName string
	var containerWorkerClusterRoleName string
	var workerRoleBindingNamePrefix string
	var chatEnabled bool
	var chatProvider string
	var chatModel string
	var chatMaxIterations int
	var chatMaxDuration time.Duration
	var chatToolTimeout time.Duration
	var chatMaxConcurrent int
	var chatMaxTasksPerTurn int
	var chatMaxSessionSize int
	var chatMaxPrematureEndRetries int
	var gatewayEnabled bool
	var connectorsEnabled bool
	var githubSignInEnabled, githubSignInCreateHosts bool
	var githubSignInProvider, githubSignInAllowedOrgs, githubSignInAllowedTeams string
	var ahpAPIEnabled bool
	var ahpTokenMaxTTL time.Duration
	var ahpBackendConfig api.AHPBackendConfig
	var ahpWorkspaceConnectorProvider string
	var dashboardEnabled bool
	var mcpServerEnabled bool
	var mcpMaxConcurrent int
	var mcpResourceURL string
	var connectorCallbackBaseURL string
	var connectorsAllowPrivateEndpointsAck string
	var gatewayPendingPerSession int
	var gatewayMaxRecordsPerGateway int
	var gatewayMaxRejectedRecordsPerGateway int
	var gatewayEventExpiry time.Duration
	var gatewayTerminalRetention time.Duration
	var gatewayDeliveryTimeout time.Duration
	var gatewayDeliveryMaxAttempts int
	var gatewayInterimMessagesPerTask int
	var gatewayClaimLease time.Duration
	var gatewayPollInterval time.Duration
	var gatewayBatchSize int
	var aiWorkerImage string
	var storageFlags storageconfig.Flags
	var usageRetention time.Duration
	var agentExecutionSnapshotKeyFile string
	var gatewayTaskPassCredentialsFile, teammateRoomLinksFile, teammateRoomPolicyDir string
	var agentExecutionSnapshotSecret, agentExecutionSnapshotSecretKey string
	var taskWebhookSigningSecret string
	var taskWebhookDeliveryWorkers int
	var taskMaxConcurrentReconciles int
	var controllerEpochInterlockHold bool
	var runtimePoolMaxConcurrentReconciles int
	var taskWebhookSigningNamespace string
	var agentExecutionSnapshotRetention time.Duration
	var agentExecutionSnapshotRetentionInterval time.Duration
	var controllerURL string
	var enforceNamespaceIsolation bool
	var namespaceIsolationObserversValue string
	var maxTasksPerNamespace int
	var repositoryMonitorCommentAssetBaseURL string
	var controllerModeValue string
	var claimNamespaceModeEnabled bool
	var executionModeControllerUsernames string
	var acpIdlePoolTTL time.Duration
	var acpPermissionTimeout time.Duration
	var acpCodexRuntimeImage string
	var acpClaudeRuntimeImage string
	var acpCopilotRuntimeImage string
	var acpOpencodeRuntimeImage string
	var acpRuntimeNamespace string
	var acpWorkspaceAllowProviderTokenInSandbox bool
	var acpWorkspaceDefaultSuspendAfterDetach time.Duration
	var acpProviderProxyNamespace string
	var acpProviderProxyBaseURL string
	var acpProviderProxyEntraIdentity string
	var acpRuntimePoolMaxRunningPrompts, acpRuntimePoolMaxResidentSessions, acpDispatchMaxConcurrentTasks int
	var acpRuntimePoolClusterDNS bool
	var acpProviderProxyPodLabels string
	var acpProviderProxyTokenFile string
	var acpE2EPromptWriteAmbiguityMarker string
	var acpToolboxesEnabled bool
	var acpToolboxAllowedRegistries string
	var acpToolboxImagePullSecrets string
	var acpToolboxNodeSelector string
	var acpToolboxMountMethod string
	var acpRuntimeNodeSelector string
	var acpRuntimeTolerations string
	var acpRuntimeClassName string
	var acpSkillsEnabled bool
	var acpWorkspaceDispatchEnabled bool
	var operatorWorkspaceAccessEnabled bool
	var teammates teammateOptions
	teammates.register(flag.CommandLine)
	var oidcIssuer string
	var oidcAudience string
	var oidcJWKSURL string
	var oidcAllowedSubjects string
	var oidcNamespace string
	var oidcScopes string
	var contextTokenProfile string
	var contextTokenIssuer string
	var contextTokenAudience string
	var contextTokenJWKSURL string
	var contextTokenHeaders string
	var contextTokenAuthzMode string
	var contextTokenTaskCreateScopes string
	var contextTokenTaskReadScopes string
	var contextTokenTaskListScopes string
	var contextTokenTaskDeleteScopes string
	var contextTokenTaskUpdateScopes string
	var contextTokenToolReadScopes string
	var contextTokenToolUseScopes string
	var contextTokenProviderUseScopes string
	var contextTokenSecretReadScopes string
	var contextTokenSecretCredentialReadScopes string
	var contextTokenConfigMapReadScopes string
	var contextTokenAgentReadScopes string
	var contextTokenAgentWriteScopes string
	var contextTokenMemoryReadScopes string
	var contextTokenMemoryWriteScopes string
	var contextTokenSessionReadScopes string
	var contextTokenSessionWriteScopes string
	var contextTokenSecurityReadScopes string
	var contextTokenSecurityWriteScopes string
	var contextTokenMonitorReadScopes string
	var contextTokenMonitorWriteScopes string
	var contextTokenMonitorOperateScopes string
	var contextTokenConnectorReadScopes string
	var contextTokenConnectorManageScopes string
	var contextTokenSkillReadScopes string
	var contextTokenSkillWriteScopes string
	var contextTokenGatewayReadScopes string
	var contextTokenGatewayOperateScopes string
	var contextTokenTTSEndpoint string
	var contextTokenTTSAudience string
	var contextTokenTTSTimeout string
	var contextTokenTTSTokenSource string
	var contextTokenSubjectTokenType string
	var contextTokenChildScope string
	var contextTokenOutboundScope string
	var contextTokenChildTokenTTL string
	var contextTokenToolTokenTTL string
	var outboundAccessTrustedGatewayServices string
	var aiWorkerCodeExecAllowedRuntimeClasses string
	var aiWorkerCodeExecAllowedAppArmorProfiles string
	var outboundAccessTrustedTokenEndpointServices string
	var enableTracing bool
	var runtimeTelemetryCollectorEgress bool
	var workspaceProviderAPIEnabled bool
	var agentHostsEnabled bool
	var agentHostNamespace string
	var agentHostAgentImage string
	var agentHostControllerPodLabels string
	var podUserNamespacesEnabled bool
	var podSupplementalGroupsStrictEnabled bool
	var tlsOpts []func(*tls.Config)

	acpWorkspaceDispatchEnabled = strings.EqualFold(os.Getenv("ORKA_ACP_WORKSPACE_DISPATCH_ENABLED"), "true")
	substrateMCPToolsEnabled := strings.EqualFold(os.Getenv("ORKA_SUBSTRATE_MCP_TOOLS_ENABLED"), "true")
	substrateConfig, substrateConfigErr := controller.SubstrateConfigFromEnv(os.Getenv)
	substrateCleanupPolicy := string(substrateConfig.CleanupPolicy)

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&controllerModeValue, "controller-mode", envutil.String("ORKA_CONTROLLER_MODE", string(executionmode.HarnessV2)),
		"Controller execution identity. Only harness-v2 is supported.")
	flag.BoolVar(&claimNamespaceModeEnabled, "claim-namespace-mode", true,
		"Label an unlabeled watched namespace with orka.ai/controller-mode=<controller-mode> at startup. "+
			"A namespace already claimed by another mode still fails startup. Set false to require an "+
			"operator-applied label.")
	flag.StringVar(&executionModeControllerUsernames, "execution-mode-controller-usernames",
		os.Getenv("ORKA_EXECUTION_MODE_CONTROLLER_USERNAMES"),
		"Comma-separated exact Kubernetes usernames authorized for controller-owned admission writes.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&webhookCertRotationSecret, "webhook-cert-rotation-secret", "",
		"Name of a Secret in the controller Pod namespace that the controller fills with a self-signed CA and "+
			"webhook serving certificate. The controller watches the Secret and writes the pair to a writable "+
			"--webhook-cert-path, then injects the CA into --webhook-cert-rotation-webhook. "+
			"Empty means the operator supplies the mounted certificate.")
	flag.StringVar(&webhookCertRotationWebhook, "webhook-cert-rotation-webhook", "",
		"Name of the ValidatingWebhookConfiguration whose caBundle the controller keeps in sync when "+
			"--webhook-cert-rotation-secret is set.")
	flag.StringVar(&webhookCertRotationDNSName, "webhook-cert-rotation-dns-name", "",
		"Service DNS name, such as orka-webhook.orka-system.svc, that the generated serving certificate must authenticate.")
	flag.BoolVar(&taskProvenanceAdmissionEnabled, "task-provenance-admission-enabled",
		envBool("ORKA_TASK_PROVENANCE_ADMISSION_ENABLED"),
		"Enable validating admission that rejects untrusted direct Task writes to Orka-managed "+
			"provenance fields. Requires removal of Tasks whose ancestry predates authenticated admission.")
	flag.BoolVar(&taskProvenanceAdmissionExternal, "task-provenance-admission-external",
		envBool("ORKA_TASK_PROVENANCE_ADMISSION_EXTERNAL"),
		"Task provenance is protected by a separately deployed fail-closed admission webhook. "+
			"Requires removal of Tasks whose ancestry predates authenticated admission.")
	flag.StringVar(&taskProvenanceAdmissionTrustedUsers, "task-provenance-admission-trusted-users",
		os.Getenv("ORKA_TASK_PROVENANCE_ADMISSION_TRUSTED_USERS"),
		"Comma-separated Kubernetes usernames trusted to set Orka-managed Task provenance fields. "+
			"Defaults to the controller ServiceAccount usernames in the controller namespace.")
	flag.StringVar(&taskProvenanceAdmissionTrustedServiceAccounts,
		"task-provenance-admission-trusted-service-accounts",
		os.Getenv("ORKA_TASK_PROVENANCE_ADMISSION_TRUSTED_SERVICE_ACCOUNTS"),
		"Comma-separated ServiceAccount names trusted in the target Task namespace to set "+
			"Orka-managed Task provenance fields. Defaults to the configured AI and vendor worker ServiceAccounts.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.IntVar(&apiPort, "api-port", 8080, "The port the REST API server binds to.")
	nativeSessionMaxBytesDefault, nativeSessionMaxBytesErr := nativeSessionMaxBytesFromEnv()
	flag.IntVar(&nativeSessionMaxBytes, "native-session-max-bytes", nativeSessionMaxBytesDefault,
		"Maximum encoded native session bundle bytes (default 8 MiB, maximum 64 MiB).")
	flag.StringVar(&watchNamespace, "watch-namespace", "", "Required single namespace to watch for resources.")
	flag.BoolVar(&workspaceProviderAPIEnabled, "enable-workspace-provider-api",
		envBool("ORKA_ENABLE_WORKSPACE_PROVIDER_API"),
		"Enable workspace.orka.ai provider/class/pool/workspace coordination controllers.")
	flag.BoolVar(&workspaceClassUseAdmissionEnabled, "workspace-class-use-admission-enabled",
		envBool("ORKA_WORKSPACE_CLASS_USE_ADMISSION_ENABLED"),
		"Enable fail-closed Task and Tool admission checks for ExecutionWorkspaceClass use.")
	flag.BoolVar(&podUserNamespacesEnabled, "pod-user-namespaces-enabled",
		envBool("ORKA_POD_USER_NAMESPACES_ENABLED"),
		"Set spec.hostUsers=false on controller-managed RuntimePool, Task, AgentHost, and AHP workspace Pods. Requires Kubernetes 1.33+ and Linux kernel 6.3+ with idmap-capable container runtime on worker nodes. The manager refuses to start if it cannot confirm Kubernetes 1.33+. Native-process workspace workloads are not Pods and do not receive this setting.")
	flag.BoolVar(&podSupplementalGroupsStrictEnabled, "pod-supplemental-groups-strict-enabled",
		envBool("ORKA_POD_SUPPLEMENTAL_GROUPS_STRICT_ENABLED"),
		"Set spec.securityContext.supplementalGroupsPolicy=Strict on controller-managed Pods. Requires Kubernetes 1.33+ and container runtime support (containerd 2.0+ or CRI-O 1.31+) on worker nodes. The manager refuses to start if it cannot confirm Kubernetes 1.33+. Native-process workspace workloads are not Pods and do not receive this setting.")
	flag.StringVar(&agentIdentityEntraTenantID, "agent-identity-entra-tenant-id",
		os.Getenv("ORKA_AGENT_IDENTITY_ENTRA_TENANT_ID"),
		"Entra tenant ID of the agent identity blueprint that Agent.spec.identity.entra identities belong to.")
	flag.StringVar(&agentIdentityEntraBlueprintClientID, "agent-identity-entra-blueprint-client-id",
		os.Getenv("ORKA_AGENT_IDENTITY_ENTRA_BLUEPRINT_CLIENT_ID"),
		"Client ID of the Entra agent identity blueprint. Set together with --agent-identity-entra-tenant-id.")
	flag.StringVar(&agentIdentityEntraAuthority, "agent-identity-entra-authority",
		envStringDefault("ORKA_AGENT_IDENTITY_ENTRA_AUTHORITY", agentidentity.DefaultEntraAuthority),
		"Entra authority URL used for agent identity tokens, for example a sovereign cloud's login endpoint.")
	flag.StringVar(&agentIdentityTokenFile, "agent-identity-token-file",
		envStringDefault("ORKA_AGENT_IDENTITY_TOKEN_FILE", agentidentity.DefaultTokenFile),
		"Projected ServiceAccount token, audienced to api://AzureADTokenExchange, that the controller presents as the blueprint's federated credential.")
	flag.StringVar(&providerIdentitiesValue, "provider-identities",
		os.Getenv("ORKA_PROVIDER_IDENTITIES"),
		"JSON list of Entra workload identities that keyless Providers name in spec.auth.entra.identity: "+
			`{"tokenAudience":"api://AzureADTokenExchange","identities":[{"name":"models","tenantID":"...","clientID":"...",`+
			`"cloud":"AzurePublic","scope":"https://ai.azure.com/.default","allowedEndpoints":["https://<resource>.openai.azure.com"]}]}.`)
	flag.StringVar(&providerIdentityTokenFile, "provider-identity-token-file",
		envStringDefault("ORKA_PROVIDER_IDENTITY_TOKEN_FILE", provideridentity.DefaultTokenFile),
		"Projected ServiceAccount token, audienced to the Provider identities' tokenAudience, that the controller presents as their federated credential.")
	flag.DurationVar(&agentIdentityMaxDelegationAge, "agent-identity-max-delegation-age",
		envDurationDefault("ORKA_AGENT_IDENTITY_MAX_DELEGATION_AGE", outboundaccess.DefaultMaxDelegationAgeCap),
		"Longest maxDelegationAge any Delegated agentIdentity policy may use.")
	flag.BoolVar(&agentUseAuthorizationEnabled, "agent-use-authorization-enabled",
		envBool("ORKA_AGENT_USE_AUTHORIZATION_ENABLED"),
		"Require the `use` verb on an Agent before API callers create or edit Tasks, RepositoryScans, or RepositoryMonitors naming it. Pair with the agent-use ValidatingAdmissionPolicy for direct Kubernetes writes.")
	flag.BoolVar(&providerUseAuthorizationEnabled, "provider-use-authorization-enabled",
		envBool("ORKA_PROVIDER_USE_AUTHORIZATION_ENABLED"),
		"Require the `use` verb on a Provider before API callers create a Task or create or edit an Agent naming it, or send a chat request through it. Pair with the provider-use ValidatingAdmissionPolicy for direct Kubernetes writes.")
	flag.BoolVar(&containerTaskSecretUseEnabled, "container-task-secret-use-authorization-enabled",
		envBool("ORKA_CONTAINER_TASK_SECRET_USE_AUTHORIZATION_ENABLED"),
		"Deliver the Secrets a container Task names only when the identity that wrote it holds the `use` verb on each Secret. Requires the container-task-secret-use ValidatingAdmissionPolicy; cannot be combined with ORKA_AGENT_DIRECT_SECRET_MOUNTS.")
	flag.StringVar(&containerTaskSecretUsePolicyName, "container-task-secret-use-policy-name",
		envutil.String("ORKA_CONTAINER_TASK_SECRET_USE_POLICY_NAME", controller.DefaultContainerTaskSecretUsePolicyName),
		"Name of the container Task Secret use ValidatingAdmissionPolicy and its binding, which the controller confirms before it delivers a Secret.")
	flag.StringVar(&aiWorkerImage, "ai-worker-image",
		controller.DefaultAIWorkerImage, "Container image for AI worker.")
	flag.StringVar(&generalWorkerImage, "general-worker-image",
		controller.DefaultGeneralWorkerImage, "Container image for general worker.")
	flag.StringVar(&sessionLoaderImage, "session-loader-image", controller.DefaultInitImage,
		"SHA256-digest-pinned session transcript fetcher (requires BusyBox-compatible sh, cat, wget, rm, mv, and sleep).")
	flag.StringVar(&aiWorkerServiceAccountName, "ai-worker-service-account-name",
		controller.AIWorkerServiceAccount, "ServiceAccount name for AI worker tasks.")
	flag.StringVar(&vendorWorkerServiceAccountName, "vendor-worker-service-account-name",
		controller.VendorWorkerServiceAccount, "ServiceAccount name for vendor worker tasks.")
	flag.StringVar(&containerWorkerServiceAccountName, "container-worker-service-account-name",
		controller.ContainerWorkerServiceAccount, "ServiceAccount name for container worker tasks.")
	flag.StringVar(&aiWorkerClusterRoleName, "ai-worker-cluster-role-name",
		controller.DefaultAIWorkerClusterRoleName, "ClusterRole name for AI worker tasks.")
	flag.StringVar(&vendorWorkerClusterRoleName, "vendor-worker-cluster-role-name",
		controller.DefaultVendorWorkerClusterRoleName, "ClusterRole name for vendor worker tasks.")
	flag.StringVar(&containerWorkerClusterRoleName, "container-worker-cluster-role-name",
		controller.DefaultContainerWorkerClusterRoleName, "ClusterRole name for container worker tasks.")
	flag.StringVar(&workerRoleBindingNamePrefix, "worker-role-binding-prefix",
		os.Getenv("ORKA_WORKER_ROLE_BINDING_PREFIX"),
		"Prefix for per-namespace worker RoleBinding names. Empty uses the 'orka' prefix.")
	flag.BoolVar(&chatEnabled, "chat-enabled", true, "Enable the chat endpoint.")
	flag.StringVar(&chatProvider, "chat-provider", "", "Default Provider CRD name for chat.")
	flag.StringVar(&chatModel, "chat-model", "", "Default model for chat.")
	flag.IntVar(&chatMaxIterations, "chat-max-iterations", 50, "Max tool execution loops per chat request.")
	flag.DurationVar(&chatMaxDuration, "chat-max-duration", 30*time.Minute, "Max wall-clock time per chat request.")
	flag.DurationVar(&chatToolTimeout, "chat-tool-timeout", 60*time.Second, "Max time for a single tool execution.")
	flag.IntVar(&chatMaxConcurrent, "chat-max-concurrent", 10, "Max concurrent chat sessions.")
	flag.IntVar(&chatMaxTasksPerTurn, "chat-max-tasks-per-turn", 5, "Max tasks created per chat turn.")
	flag.IntVar(&chatMaxSessionSize, "chat-max-session-size", 500*1024,
		"Soft limit for session ConfigMap size before truncation (bytes).")
	flag.IntVar(&chatMaxPrematureEndRetries, "chat-max-premature-end-retries", 3,
		"How many times to re-prompt the coordinator with 'continue with tool_use' before accepting a "+
			"no-tool-use response as the final turn. The model must emit the GOAL_STATE sentinel on its true "+
			"final turn — see coordinatorSystemPrompt.")
	flag.BoolVar(&gatewayEnabled, "gateway-enabled", true, "Enable generic gateway reconciliation and ingress.")
	flag.BoolVar(&connectorsEnabled, "connectors-enabled", envBool("ORKA_CONNECTORS_ENABLED"),
		"Enable per-user connector reconciliation (ConnectorProvider and Connection).")
	flag.BoolVar(&githubSignInEnabled, "github-sign-in-enabled", false,
		"Sign people in with GitHub (orka login) and issue Orka sessions. Needs --connectors-enabled and an allow-list.")
	flag.StringVar(&githubSignInProvider, "github-sign-in-provider", "github",
		"ConnectorProvider in the watch namespace whose GitHub App signs people in; a sign-in links the person through it.")
	flag.StringVar(&githubSignInAllowedOrgs, "github-sign-in-allowed-orgs", "",
		"Comma-separated GitHub orgs whose active members may sign in.")
	flag.StringVar(&githubSignInAllowedTeams, "github-sign-in-allowed-teams", "",
		"Comma-separated org/team slugs whose active members may sign in.")
	flag.BoolVar(&githubSignInCreateHosts, "github-sign-in-create-hosts", true,
		"Give each person who signs in with GitHub an agent host; false records every sign-in as declining one.")
	flag.BoolVar(&ahpAPIEnabled, "enable-ahp-api", envBool("ORKA_ENABLE_AHP_API"),
		"Serve the Agent Host Protocol at /ahp and the AHP connection token routes, offering Orka's built-in runtimes as AHP agents. "+
			"Requires Task provenance admission (--task-provenance-admission-enabled or --task-provenance-admission-external).")
	flag.DurationVar(&ahpTokenMaxTTL, "ahp-token-max-ttl", ahphost.DefaultMaxTokenTTL,
		"Longest lifetime an AHP connection token may be minted with.")
	flag.StringVar(&ahpBackendConfig.GitCredentialSecret, "ahp-git-credential-secret", os.Getenv("ORKA_AHP_GIT_CREDENTIAL_SECRET"),
		"Secret in each AHP user's namespace whose token key clones and publishes their github.com repositories; it is never sent to another host. Without it, AHP sessions clone public repositories read-only.")
	flag.StringVar(&ahpBackendConfig.WorkspaceClass, "ahp-workspace-class", os.Getenv("ORKA_AHP_WORKSPACE_CLASS"),
		"ExecutionWorkspaceClass for session-scoped AHP workspaces, so a session's files stay warm between turns. Empty publishes each write turn and starts the next from it.")
	flag.DurationVar(&ahpBackendConfig.TurnTimeout, "ahp-turn-timeout", 2*time.Hour,
		"Timeout of each AHP turn's Task.")
	flag.StringVar(&ahpBackendConfig.WorkspaceNamespace, "ahp-workspace-namespace",
		envutil.String("ORKA_AHP_WORKSPACE_NAMESPACE", "orka-ahp-workspaces"),
		"Namespace for AHP users' workspace Pods: git checkouts of their projects and sessions, and their terminals.")
	flag.StringVar(&ahpBackendConfig.WorkspaceImage, "ahp-workspace-image", os.Getenv("ORKA_AHP_WORKSPACE_IMAGE"),
		"Digest-pinned image with sh, git and the common tools Orka's scripts run there (cat, dirname, find, grep, head, ls, mkdir, mktemp, mv, readlink, rm, sed, sleep, stat) for AHP workspaces. Empty disables workspaces and terminals.")
	flag.DurationVar(&ahpBackendConfig.WorkspaceIdleTimeout, "ahp-workspace-idle-timeout", 4*time.Hour,
		"Remove an AHP workspace this long after its last use when no shell or turn runs and nothing in it is unpushed. Zero keeps workspaces until their user's last session and shell end.")
	flag.StringVar(&ahpWorkspaceConnectorProvider, "ahp-workspace-connector-provider", os.Getenv("ORKA_AHP_WORKSPACE_CONNECTOR_PROVIDER"),
		"ConnectorProvider, in each user's namespace, whose github.com links give that user's AHP workspace read access to their private repositories. Requires --connectors-enabled. Empty keeps workspaces to public repositories.")
	flag.BoolVar(&dashboardEnabled, "dashboard-enabled", envBool("ORKA_DASHBOARD_ENABLED"),
		"Serve the embedded web dashboard on the API port. The API, the CLI, and connector consent work without it.")
	flag.BoolVar(&mcpServerEnabled, "mcp-server-enabled", envBool("ORKA_MCP_SERVER_ENABLED"),
		"Serve the control-plane MCP endpoint at /mcp on the API port. Every tool runs with the caller's own REST API permissions.")
	flag.IntVar(&mcpMaxConcurrent, "mcp-max-concurrent", api.DefaultMCPMaxConcurrent,
		"Max concurrent MCP requests per API replica; waiting tools use a separate pool of half as many wait slots.")
	flag.StringVar(&mcpResourceURL, "mcp-resource-url", os.Getenv("ORKA_MCP_RESOURCE_URL"),
		"External URL of the MCP endpoint, such as https://orka.example.com/mcp. With --mcp-server-enabled and OIDC, "+
			"serves OAuth protected-resource metadata naming --oidc-issuer, so MCP clients can sign in there. Requires https, or http only for localhost.")
	flag.StringVar(&connectorsAllowPrivateEndpointsAck, "connectors-allow-private-endpoints", os.Getenv("ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS"),
		"FIXTURE USE ONLY: accept private, loopback, and cluster-local connector provider and Tool endpoints, including plain HTTP Tools, "+
			"and let Tool calls, linked-account and Agent identity requests reach them. A person's or an Agent's token would be sent to such an address, so the flag takes only the literal "+
			ConnectorPrivateEndpointsAcknowledgement+" and only with a plain-http localhost --connector-callback-base-url; never enable this in production.")
	flag.StringVar(&connectorCallbackBaseURL, "connector-callback-base-url", os.Getenv("ORKA_CONNECTOR_CALLBACK_BASE_URL"),
		"Absolute origin the OAuth provider redirects back to for connector consent, for example https://orka.example.com. "+
			"The provider must register exactly this origin plus /api/v1/connections/callback.")
	flag.IntVar(&gatewayPendingPerSession, "gateway-pending-per-session", 100,
		"Maximum pending gateway events per Session.")
	flag.IntVar(&gatewayMaxRecordsPerGateway, "gateway-max-records-per-gateway", 1000,
		"Maximum retained gateway event records per Gateway before ingress is throttled.")
	flag.IntVar(&gatewayMaxRejectedRecordsPerGateway, "gateway-max-rejected-records-per-gateway", 250,
		"Maximum retained rejected event audit records per Gateway.")
	flag.DurationVar(&gatewayEventExpiry, "gateway-event-expiry", 24*time.Hour,
		"Maximum age for queued events and delivery retries.")
	flag.DurationVar(&gatewayTerminalRetention, "gateway-terminal-retention", 30*24*time.Hour,
		"Retention for terminal gateway events and deliveries.")
	flag.DurationVar(&usageRetention, "usage-retention", 90*24*time.Hour,
		"Retention for inactive usage reporting cohorts; 0 retains records indefinitely.")
	flag.DurationVar(&gatewayDeliveryTimeout, "gateway-delivery-timeout", 15*time.Second,
		"Timeout for one synchronous adapter delivery call.")
	flag.IntVar(&gatewayInterimMessagesPerTask, "gateway-interim-messages-per-task", 10,
		"Maximum distinct accepted interim gateway messages per Task.")
	flag.IntVar(&gatewayDeliveryMaxAttempts, "gateway-delivery-max-attempts", 10,
		"Maximum adapter delivery attempts before dead-lettering.")
	flag.DurationVar(&gatewayClaimLease, "gateway-claim-lease", time.Minute,
		"Lease duration for gateway event and delivery claims.")
	flag.DurationVar(&gatewayPollInterval, "gateway-poll-interval", 500*time.Millisecond,
		"Gateway dispatcher and delivery poll interval.")
	flag.IntVar(&gatewayBatchSize, "gateway-batch-size", 25,
		"Maximum gateway events, deliveries, Session cleanup candidates, or Task cleanup receipts processed per iteration (capped at 100).")
	flag.StringVar(&teammateRoomPolicyDir, "teammate-room-policy-dir", "", "Mounted Secret directory for Teammate room reply checks.")
	flag.StringVar(&teammateRoomLinksFile, "teammate-room-links-file", "", "Operator-managed JSON array of pinned Teammate room links. Requires gateways and Teammates.")
	flag.StringVar(&gatewayTaskPassCredentialsFile, "gateway-task-pass-credentials-file", "",
		"Controller-only mounted JSON map of Gateway UID to {endpoint,token} for task passes. Endpoint pins the trusted HTTPS origin. Never mount in workers or use delivery bearers.")
	storageFlags.AddFlags(flag.CommandLine)
	flag.StringVar(&agentExecutionSnapshotKeyFile, "agent-execution-snapshot-key-file", "",
		"Path to the 32-byte (raw or base64) AES-256 key encrypting immutable agent execution snapshots. "+
			"When set, executable agent Tasks freeze a write-once binding and encrypted snapshot before dispatch.")
	flag.StringVar(&agentExecutionSnapshotSecret, "agent-execution-snapshot-secret", "",
		"Name of a chart-created Secret in the controller Pod namespace that holds the snapshot key. When set, "+
			"the controller mints a 32-byte key into it on first start and reuses it afterwards; the key file is "+
			"then the kubelet's projection of that Secret. Empty means the operator supplies the mounted key file.")
	flag.StringVar(&agentExecutionSnapshotSecretKey, "agent-execution-snapshot-secret-key", "key",
		"Item inside --agent-execution-snapshot-secret that holds the key.")
	flag.StringVar(&taskWebhookSigningSecret, "task-webhook-signing-secret", "orka-task-webhook-signing",
		"Name of the Secret in --task-webhook-signing-namespace that holds the Ed25519 keys signing Task webhook "+
			"deliveries (items \"current\" and optional \"previous\", PEM PKCS#8). The controller creates it and "+
			"mints \"current\" when missing. Empty disables delivery: webhooks are never sent unsigned.")
	flag.IntVar(&taskWebhookDeliveryWorkers, "task-webhook-delivery-workers", controller.DefaultTaskWebhookDeliveryWorkers,
		fmt.Sprintf("Task webhook attempts the controller sends at once (1-%d). Delivery runs outside Task reconciliation, "+
			"so slow receivers only delay other webhook notices once this many attempts are in flight.", controller.MaxTaskWebhookDeliveryWorkers))
	flag.IntVar(&runtimePoolMaxConcurrentReconciles, "runtime-pool-max-concurrent-reconciles",
		controller.DefaultRuntimePoolMaxConcurrentReconciles,
		fmt.Sprintf("Different RuntimePools the RuntimePool controller reconciles at once (1-%d); a pool is never "+
			"reconciled concurrently with itself, so concurrent cold starts publish their workloads without "+
			"queueing behind each other.", controller.MaxRuntimePoolMaxConcurrentReconciles))
	registerControllerEpochInterlockFlag(flag.CommandLine, &controllerEpochInterlockHold)
	flag.IntVar(&taskMaxConcurrentReconciles, "task-max-concurrent-reconciles", controller.DefaultTaskMaxConcurrentReconciles,
		fmt.Sprintf("Different Tasks the Task controller reconciles at once (1-%d); a Task is never reconciled "+
			"concurrently with itself, and --max-tasks-per-namespace and coordination maxConcurrentChildren "+
			"grant slots through a resourceVersion-checked ledger, so they stay exact.", controller.MaxTaskMaxConcurrentReconciles))
	flag.StringVar(&taskWebhookSigningNamespace, "task-webhook-signing-namespace", defaultTaskWebhookSigningNamespace,
		"Namespace holding --task-webhook-signing-secret. It must hold nothing else: Task and Agent secretRefs and "+
			"worker roles reach Secrets in the watch namespace, so it must differ from --watch-namespace, the "+
			"controller Pod namespace, --acp-runtime-namespace and --agent-host-namespace.")
	flag.DurationVar(&agentExecutionSnapshotRetention, "agent-execution-snapshot-retention",
		envDurationDefault("ORKA_AGENT_EXECUTION_SNAPSHOT_RETENTION", controller.DefaultAgentExecutionSnapshotRetention),
		"Minimum audit/backup retention period for encrypted execution snapshots after all references disappear.")
	flag.DurationVar(&agentExecutionSnapshotRetentionInterval, "agent-execution-snapshot-retention-interval",
		envDurationDefault("ORKA_AGENT_EXECUTION_SNAPSHOT_RETENTION_INTERVAL", controller.DefaultAgentExecutionSnapshotRetentionInterval),
		"Interval between reference-aware encrypted execution snapshot retention scans.")
	flag.StringVar(&controllerURL, "controller-url", "",
		"Base URL for the controller API, used by workers. E.g. http://orka-controller.orka-system.svc:8080")
	flag.BoolVar(&enforceNamespaceIsolation, "enforce-namespace-isolation", false,
		"When true, restrict users to their ServiceAccount's namespace for all operations.")
	flag.StringVar(&namespaceIsolationObserversValue, api.NamespaceIsolationObserversFlag, "",
		"Comma-separated exact <namespace>/<serviceaccount> observers that may use the observer-readable Task read "+
			"routes in --watch-namespace from their own namespace, as Kubernetes RBAC grants. Each must run in a "+
			"namespace Orka does not use.")
	flag.IntVar(&maxTasksPerNamespace, "max-tasks-per-namespace", 0,
		fmt.Sprintf("Maximum admitted tasks per namespace (0 = unlimited, at most %d).", controller.MaxTaskAdmissionSlots))
	flag.StringVar(&repositoryMonitorCommentAssetBaseURL, "repository-monitor-comment-asset-base-url",
		envLookupDefault("ORKA_REPOSITORY_MONITOR_COMMENT_ASSET_BASE_URL", controller.RepositoryMonitorDefaultCommentAssetBaseURL),
		"Public https base URL of the badge and status-panel images in repository monitor comments. "+
			"An empty or invalid value renders text labels instead of images.")
	flag.DurationVar(&acpIdlePoolTTL, "acp-idle-pool-ttl", envDurationDefault("ORKA_ACP_IDLE_POOL_TTL", controller.DefaultACPIdlePoolTTL),
		"Scale an idle ACP RuntimePool to zero after this duration.")
	flag.DurationVar(&acpPermissionTimeout, "acp-permission-timeout", envDurationDefault("ORKA_ACP_PERMISSION_TIMEOUT", 0),
		"How long an ACP runtime waits for the answer to a permission request, between 1m and 1h. "+
			"Tasks whose requester decides permission requests get at most this long to answer. Zero keeps the 5m default.")
	flag.StringVar(&acpCodexRuntimeImage, "acp-codex-runtime-image", os.Getenv("ORKA_ACP_CODEX_RUNTIME_IMAGE"),
		"Codex ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flag.StringVar(&acpClaudeRuntimeImage, "acp-claude-runtime-image", os.Getenv("ORKA_ACP_CLAUDE_RUNTIME_IMAGE"),
		"Claude ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flag.StringVar(&acpCopilotRuntimeImage, "acp-copilot-runtime-image", os.Getenv("ORKA_ACP_COPILOT_RUNTIME_IMAGE"),
		"Copilot ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flag.StringVar(&acpOpencodeRuntimeImage, "acp-opencode-runtime-image", os.Getenv("ORKA_ACP_OPENCODE_RUNTIME_IMAGE"),
		"OpenCode ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flag.StringVar(&acpRuntimeNamespace, "acp-runtime-namespace", envutil.String("ORKA_ACP_RUNTIME_NAMESPACE", "orka-runtimes"),
		"Physical namespace for managed ACP runtime Pods.")
	flag.StringVar(&acpProviderProxyNamespace, "acp-provider-proxy-namespace", os.Getenv("ORKA_ACP_PROVIDER_PROXY_NAMESPACE"),
		"Namespace containing the approved credential-injecting provider proxy.")
	flag.StringVar(&acpProviderProxyBaseURL, "acp-provider-proxy-base-url", os.Getenv("ORKA_ACP_PROVIDER_PROXY_BASE_URL"),
		"Cluster-local base URL of the authenticated provider proxy boundary.")
	flag.IntVar(&acpRuntimePoolMaxRunningPrompts, "acp-runtime-pool-max-running-prompts", int(corev1alpha1.DefaultRuntimePoolMaxRunningPrompts),
		"Concurrent prompts each new built-in runtime RuntimePool runs (1-1000, at most --acp-runtime-pool-max-resident-sessions).")
	flag.BoolVar(&acpRuntimePoolClusterDNS, "acp-runtime-pool-cluster-dns", false,
		"Give ACP runtime Pods the cluster DNS resolver and allow their DNS egress to kube-dns. Off by default: runtime Pods "+
			"have no resolver and reach the controller API and provider proxy through host aliases. Turning this on re-opens "+
			"recursive DNS from runtime Pods, so any process in them can send data to an outside nameserver through lookups. "+
			"Enable it only when --controller-url uses a short Service name or an operator-added egress route is reached by "+
			"host name. Changing it rolls every RuntimePool through drain and replacement.")
	flag.IntVar(&acpRuntimePoolMaxResidentSessions, "acp-runtime-pool-max-resident-sessions", int(corev1alpha1.DefaultRuntimePoolMaxResidentSessions),
		"Resident RuntimeSessions each new built-in runtime RuntimePool keeps (1-1000).")
	flag.IntVar(&acpDispatchMaxConcurrentTasks, "acp-dispatch-max-concurrent-tasks", controller.DefaultACPDispatchWorkers,
		"Agent Tasks the controller runs through ACP runtimes at once across all RuntimePools (1-1000). A coordinator waiting on ACP child Tasks keeps its place.")
	flag.StringVar(&acpProviderProxyPodLabels, "acp-provider-proxy-pod-labels", envutil.String("ORKA_ACP_PROVIDER_PROXY_POD_LABELS", "orka.ai/network-role=provider-auth-proxy"),
		"Comma-separated exact Pod labels selected by RuntimePool provider-proxy egress policy.")
	flag.StringVar(&acpProviderProxyTokenFile, "acp-provider-proxy-token-file", os.Getenv("ORKA_ACP_PROVIDER_PROXY_TOKEN_FILE"),
		"Mounted file containing the authenticated provider proxy bearer token.")
	flag.StringVar(&acpProviderProxyEntraIdentity, "acp-provider-proxy-entra-identity", os.Getenv("ORKA_ACP_PROVIDER_PROXY_ENTRA_IDENTITY"),
		"Entra identity the provider auth proxy authenticates its Azure OpenAI upstream with. While set, built-in claude agent Tasks are refused, because that upstream does not serve the Anthropic Messages API.")
	flag.StringVar(&acpE2EPromptWriteAmbiguityMarker, "acp-e2e-prompt-write-ambiguity-marker", os.Getenv("ORKA_ACP_E2E_PROMPT_WRITE_AMBIGUITY_MARKER"),
		"Test-only exact prompt marker that aborts a fully validated ACP prompt request before acceptance is recorded.")
	flag.BoolVar(&acpToolboxesEnabled, "acp-toolboxes-enabled", strings.EqualFold(os.Getenv("ORKA_ACP_TOOLBOXES_ENABLED"), "true"),
		"Allow built-in Agents to declare runtime.toolboxes (read-only tool images bound into runtime Pods). Off by default.")
	flag.StringVar(&acpToolboxAllowedRegistries, "acp-toolbox-allowed-registries", os.Getenv("ORKA_ACP_TOOLBOX_ALLOWED_REGISTRIES"),
		"Comma-separated registry hosts or host/path prefixes toolbox images may come from. Empty allows nothing.")
	flag.StringVar(&acpToolboxImagePullSecrets, "acp-toolbox-image-pull-secrets", os.Getenv("ORKA_ACP_TOOLBOX_IMAGE_PULL_SECRETS"),
		"Comma-separated Secret names in the runtime namespace added to runtime Pod imagePullSecrets when toolboxes are bound.")
	flag.StringVar(&acpToolboxNodeSelector, "acp-toolbox-node-selector", os.Getenv("ORKA_ACP_TOOLBOX_NODE_SELECTOR"),
		"Comma-separated key=value node selector merged into runtime Pods that bind toolboxes.")
	flag.StringVar(&acpToolboxMountMethod, "acp-toolbox-mount-method", envutil.String("ORKA_ACP_TOOLBOX_MOUNT_METHOD", string(controller.ACPToolboxMountCopy)),
		"How toolbox files reach runtime Pods: copy (init-container copier, every Kubernetes version) or imageVolume (Kubernetes 1.36+ with containerd 2.2+ or CRI-O 1.33+).")
	flag.StringVar(&acpRuntimeNodeSelector, "acp-runtime-node-selector", os.Getenv("ORKA_ACP_RUNTIME_NODE_SELECTOR"),
		"Comma-separated key=value node selector merged into built-in RuntimePool Pods. kubernetes.io/os=linux is always kept and cannot be overridden.")
	flag.StringVar(&acpRuntimeTolerations, "acp-runtime-tolerations", os.Getenv("ORKA_ACP_RUNTIME_TOLERATIONS"),
		"JSON array of Kubernetes tolerations added to built-in RuntimePool Pods.")
	flag.StringVar(&acpRuntimeClassName, "acp-runtime-class-name", os.Getenv("ORKA_ACP_RUNTIME_CLASS_NAME"),
		"RuntimeClass name set on built-in RuntimePool Pods. Empty uses the cluster default.")
	flag.BoolVar(&operatorWorkspaceAccessEnabled, "operator-workspace-access-enabled", false,
		"Serve the operator workspace debugging API (orka task exec / orka task cp). Each call additionally "+
			"requires the ExecutionWorkspaceClass acp.workspace.orka.ai/operator-access opt-in and the dedicated "+
			"tasks/exec or tasks/files permission. Write-capable access taints the session so it is never published, "+
			"reused, checkpointed, or continued.")
	flag.BoolVar(&acpSkillsEnabled, "acp-skills-enabled", strings.EqualFold(os.Getenv("ORKA_ACP_SKILLS_ENABLED"), "true"),
		"Allow built-in Agents to declare runtime.skills (Agent Skills read from digest-pinned images). Off by default; requires --acp-toolboxes-enabled, whose registry allowlist, pull secrets, node selector, and mount method skills reuse.")
	flag.BoolVar(&acpWorkspaceDispatchEnabled, "acp-workspace-dispatch-enabled", acpWorkspaceDispatchEnabled,
		"Admit registered external workspace provider ACP RuntimeSession dispatch; when false, Task.spec.execution.workspace agent Tasks fail closed.")
	flag.DurationVar(&acpWorkspaceDefaultSuspendAfterDetach, "acp-workspace-default-suspend-after-detach",
		controller.DefaultACPWorkspaceSuspendAfterDetach,
		"Warm-detach window frozen into each new session-reused Substrate workspace whose profile sets no "+
			"spec.retention.suspendAfterDetach (ADR 0057). Existing workspaces keep what they froze. 0 disables only the controller default; "+
			"the ExecutionWorkspaceClass annotation "+controller.ACPWorkspaceClassDefaultSuspendAfterDetachAnnotation+
			" still sets a per-class window, and \"disabled\" opts a class out.")
	flag.BoolVar(&acpWorkspaceAllowProviderTokenInSandbox, "acp-workspace-allow-provider-token-in-sandbox", strings.EqualFold(os.Getenv("ORKA_ACP_WORKSPACE_ALLOW_PROVIDER_TOKEN_IN_SANDBOX"), "true"),
		"Deliver the provider-proxy token into gateway-enforced native workspace runtimes when their provider cannot inject it at the egress gateway; when false, such workspaces fail admission.")
	flag.BoolVar(&substrateMCPToolsEnabled, "substrate-mcp-tools-enabled", substrateMCPToolsEnabled,
		"Enable in-tree Substrate MCP Tool actors and actor pools.")
	flag.StringVar(&substrateConfig.APIEndpoint, "substrate-api-endpoint", substrateConfig.APIEndpoint,
		"Substrate native control API endpoint.")
	flag.StringVar(&substrateConfig.APICAFile, "substrate-api-ca-file", substrateConfig.APICAFile,
		"CA bundle file for the Substrate control API.")
	flag.StringVar(&substrateConfig.APICertFile, "substrate-api-cert-file", substrateConfig.APICertFile,
		"Rotating client certificate file for authenticated Substrate control calls.")
	flag.StringVar(&substrateConfig.APIKeyFile, "substrate-api-key-file", substrateConfig.APIKeyFile,
		"Rotating client private-key file for authenticated Substrate control calls.")
	flag.StringVar(&substrateConfig.APIBearerTokenFile, "substrate-api-bearer-token-file", substrateConfig.APIBearerTokenFile,
		"Rotating bearer token file for Substrate control calls (alternative to client TLS).")
	flag.BoolVar(&substrateConfig.APIInsecureSkipVerify, "substrate-api-insecure-skip-verify",
		substrateConfig.APIInsecureSkipVerify,
		"Skip Substrate control API certificate verification. Only for local smoke tests.")
	flag.StringVar(&substrateConfig.RouterURL, "substrate-router-url", substrateConfig.RouterURL,
		"Substrate router base URL for Actor traffic.")
	flag.StringVar(&substrateConfig.DefaultTemplate, "substrate-default-template", substrateConfig.DefaultTemplate,
		"Default Substrate ActorTemplate for direct administrator integrations. Task workspaces select a class.")
	flag.StringVar(&substrateConfig.DefaultTemplateNS, "substrate-default-template-namespace",
		substrateConfig.DefaultTemplateNS,
		"Default Substrate ActorTemplate namespace for direct administrator integrations.")
	flag.StringVar(&substrateConfig.BootstrapSecretName, "substrate-bootstrap-token-secret-name",
		substrateConfig.BootstrapSecretName,
		"Kubernetes Secret name containing the Substrate workspace daemon bootstrap token in each Task namespace.")
	flag.StringVar(&substrateConfig.BootstrapSecretKey, "substrate-bootstrap-token-secret-key",
		substrateConfig.BootstrapSecretKey,
		"Kubernetes Secret key containing the Substrate workspace daemon bootstrap token.")
	flag.DurationVar(&substrateConfig.ClaimTimeout, "substrate-claim-timeout", substrateConfig.ClaimTimeout,
		"Timeout for Substrate actor claim, readiness, release, retain, and delete operations.")
	flag.DurationVar(&substrateConfig.CommandTimeout, "substrate-command-timeout", substrateConfig.CommandTimeout,
		"Timeout for agent runtime execution inside the Substrate actor.")
	flag.DurationVar(&substrateConfig.EgressPolicyPropagation, "substrate-egress-policy-propagation",
		substrateConfig.EgressPolicyPropagation,
		"How long a Substrate MCP Tool stays unavailable, with its Actor stopped, after the Actor's egress policy is "+
			"replaced or the Actor is created, because the Substrate egress gateway may still apply earlier rules. Set "+
			"it to the gateway's --egress-policy-cache-ttl plus 4s. 0 does not wait and is correct only with that "+
			"cache disabled.")
	flag.StringVar(&substrateCleanupPolicy, "substrate-cleanup-policy", substrateCleanupPolicy,
		"Default Substrate workspace cleanup policy (delete, retain).")
	flag.StringVar(&substrateConfig.EgressCredentialProvider, "substrate-egress-credential-provider",
		substrateConfig.EgressCredentialProvider,
		"Credential provider class the Substrate egress gateway was installed with (only k8s.io). Enables MCP Tool egress credentials; empty makes Tools that request one fail closed.")
	flag.StringVar(&oidcIssuer, "oidc-issuer", os.Getenv("ORKA_OIDC_ISSUER"),
		"OIDC issuer URL for authenticating external API requests. Requires --oidc-audience when set.")
	flag.StringVar(&oidcAudience, "oidc-audience", os.Getenv("ORKA_OIDC_AUDIENCE"),
		"OIDC audience expected in external API bearer tokens. Requires --oidc-issuer when set.")
	flag.StringVar(&oidcJWKSURL, "oidc-jwks-url", os.Getenv("ORKA_OIDC_JWKS_URL"),
		"Optional OIDC JWKS URL. When empty, it is discovered from the issuer metadata.")
	flag.StringVar(&oidcAllowedSubjects, "oidc-allowed-subjects", os.Getenv("ORKA_OIDC_ALLOWED_SUBJECTS"),
		"Comma-separated OIDC subject allowlist patterns. Required when OIDC is enabled; supports shell-style wildcards.")
	flag.StringVar(&oidcNamespace, "oidc-namespace", os.Getenv("ORKA_OIDC_NAMESPACE"),
		"Namespace assigned to authorized OIDC callers for namespace isolation. Defaults to default.")
	flag.StringVar(&oidcScopes, "oidc-scopes", os.Getenv("ORKA_OIDC_SCOPES"),
		"Space- or comma-separated OAuth scopes clients request when they sign in with OIDC, advertised to the CLI and to MCP clients. "+
			"Empty lets the CLI choose and has MCP clients request openid profile email offline_access.")
	flag.StringVar(&contextTokenProfile, "context-token-profile", os.Getenv("ORKA_CONTEXT_TOKEN_PROFILE"),
		"Context-token profile for external API requests (supported: transaction-token).")
	flag.StringVar(&contextTokenIssuer, "context-token-issuer", os.Getenv("ORKA_CONTEXT_TOKEN_ISSUER"),
		"Context-token issuer URL. Requires --context-token-profile and --context-token-audience when set.")
	flag.StringVar(&contextTokenAudience, "context-token-audience", os.Getenv("ORKA_CONTEXT_TOKEN_AUDIENCE"),
		"Context-token audience expected in external API tokens. "+
			"Requires --context-token-profile and --context-token-issuer when set.")
	flag.StringVar(&contextTokenJWKSURL, "context-token-jwks-url", os.Getenv("ORKA_CONTEXT_TOKEN_JWKS_URL"),
		"Optional context-token JWKS URL. For transaction-token, defaults to <issuer>/.well-known/jwks.json.")
	flag.StringVar(&contextTokenHeaders, "context-token-headers", os.Getenv("ORKA_CONTEXT_TOKEN_HEADERS"),
		"Comma-separated context-token headers. Use Header for raw tokens or Header:Scheme for scheme-prefixed "+
			"tokens (default for transaction-token: Txn-Token; bearer opt-in: Txn-Token,Authorization:Bearer).")
	flag.StringVar(&contextTokenAuthzMode, "context-token-authz-mode", os.Getenv("ORKA_CONTEXT_TOKEN_AUTHZ_MODE"),
		"Context-token authorization mode: off, audit, or enforce. Empty defaults to off.")
	flag.StringVar(&contextTokenTaskCreateScopes, "context-token-task-create-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_CREATE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task creation. Defaults to orka:tasks:create.")
	flag.StringVar(&contextTokenTaskReadScopes, "context-token-task-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Task reads and related data. Defaults to orka:tasks:get.")
	flag.StringVar(&contextTokenTaskListScopes, "context-token-task-list-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_LIST_SCOPES"),
		"Comma-separated context-token scopes that authorize Task listing. Defaults to orka:tasks:list.")
	flag.StringVar(&contextTokenTaskDeleteScopes, "context-token-task-delete-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_DELETE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task deletion. Defaults to orka:tasks:delete.")
	flag.StringVar(&contextTokenTaskUpdateScopes, "context-token-task-update-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_UPDATE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task-adjacent mutations. Defaults to orka:tasks:update.")
	flag.StringVar(&contextTokenToolReadScopes, "context-token-tool-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Tool reads. Defaults to orka:tools:read.")
	flag.StringVar(&contextTokenToolUseScopes, "context-token-tool-use-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_USE_SCOPES"),
		"Comma-separated context-token scopes that authorize Orka-managed tool execution. Defaults to orka:tools:use.")
	flag.StringVar(&contextTokenProviderUseScopes, "context-token-provider-use-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_PROVIDER_USE_SCOPES"),
		"Comma-separated context-token scopes that authorize model provider use and listing. Defaults to orka:providers:use.")
	flag.StringVar(&contextTokenSecretReadScopes, "context-token-secret-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECRET_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Secret metadata reads. Defaults to orka:secrets:read.")
	flag.StringVar(&contextTokenSecretCredentialReadScopes, "context-token-secret-credential-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECRET_CREDENTIAL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize using Secret data or ServiceAccount tokens "+
			"as outbound credentials. Defaults to orka:secrets:credentials:read.")
	flag.StringVar(&contextTokenConfigMapReadScopes, "context-token-configmap-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONFIGMAP_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize ConfigMap reads used as operation inputs. "+
			"Defaults to orka:configmaps:read.")
	flag.StringVar(&contextTokenAgentReadScopes, "context-token-agent-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_AGENT_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Agent reads. Defaults to orka:agents:read.")
	flag.StringVar(&contextTokenAgentWriteScopes, "context-token-agent-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_AGENT_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize Agent writes. Defaults to orka:agents:write.")
	flag.StringVar(&contextTokenMemoryReadScopes, "context-token-memory-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MEMORY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize memory reads. Defaults to orka:memory:read.")
	flag.StringVar(&contextTokenMemoryWriteScopes, "context-token-memory-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MEMORY_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize memory writes. Defaults to orka:memory:write.")
	flag.StringVar(&contextTokenSessionReadScopes, "context-token-session-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SESSION_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize session reads. Defaults to orka:sessions:read.")
	flag.StringVar(&contextTokenSessionWriteScopes, "context-token-session-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SESSION_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize session writes. Defaults to orka:sessions:write.")
	flag.StringVar(&contextTokenSecurityReadScopes, "context-token-security-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECURITY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize security scan reads. Defaults to orka:security:read.")
	flag.StringVar(&contextTokenSecurityWriteScopes, "context-token-security-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECURITY_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize security scan writes. Defaults to orka:security:write.")
	flag.StringVar(&contextTokenMonitorReadScopes, "context-token-monitor-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor reads. Defaults to orka:monitors:read.")
	flag.StringVar(&contextTokenMonitorWriteScopes, "context-token-monitor-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor writes. Defaults to orka:monitors:write.")
	flag.StringVar(&contextTokenMonitorOperateScopes, "context-token-monitor-operate-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_OPERATE_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor operations. "+
			"Defaults to orka:monitors:operate.")
	flag.StringVar(&contextTokenSkillReadScopes, "context-token-skill-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SKILL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Skill reads. Defaults to orka:skills:read.")
	flag.StringVar(&contextTokenSkillWriteScopes, "context-token-skill-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SKILL_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize Skill writes. Defaults to orka:skills:write.")
	flag.StringVar(&contextTokenGatewayReadScopes, "context-token-gateway-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_GATEWAY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize gateway reads. Defaults to orka:gateways:read.")
	flag.StringVar(&contextTokenGatewayOperateScopes, "context-token-gateway-operate-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_GATEWAY_OPERATE_SCOPES"),
		"Comma-separated context-token scopes that authorize delivery retries. Defaults to orka:gateways:operate.")
	flag.StringVar(&contextTokenTTSEndpoint, "context-token-tts-endpoint", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_ENDPOINT"),
		"Exact transaction-token TTS OAuth endpoint for optional token exchange/replacement.")
	flag.StringVar(&contextTokenTTSAudience, "context-token-tts-audience", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_AUDIENCE"),
		"Audience to request from transaction-token TTS exchanges.")
	flag.StringVar(&contextTokenTTSTimeout, "context-token-tts-timeout", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_TIMEOUT"),
		"Timeout for transaction-token TTS exchanges. Defaults to 5s when TTS is enabled.")
	flag.StringVar(&contextTokenTTSTokenSource, "context-token-tts-token-source",
		os.Getenv("ORKA_CONTEXT_TOKEN_TTS_TOKEN_SOURCE"),
		"Subject token source for transaction-token TTS exchanges: serviceAccount, incoming, or none.")
	flag.StringVar(&contextTokenSubjectTokenType, "context-token-subject-token-type",
		os.Getenv("ORKA_CONTEXT_TOKEN_SUBJECT_TOKEN_TYPE"),
		"Subject token type for worker-side transaction-token TTS exchanges. Defaults from token source when empty.")
	flag.StringVar(&contextTokenChildScope, "context-token-child-scope", os.Getenv("ORKA_CONTEXT_TOKEN_CHILD_SCOPE"),
		"Scope workers request for child delegated TxTokens when TTS is configured.")
	flag.StringVar(&contextTokenOutboundScope, "context-token-outbound-scope",
		os.Getenv("ORKA_CONTEXT_TOKEN_OUTBOUND_SCOPE"),
		"Scope workers request for outbound HTTP Tool TxTokens when TTS is configured.")
	flag.StringVar(&contextTokenChildTokenTTL, "context-token-child-token-ttl",
		os.Getenv("ORKA_CONTEXT_TOKEN_CHILD_TOKEN_TTL"),
		"Requested TTL for child delegation TxTokens. Defaults to 5m when TTS is enabled.")
	flag.StringVar(&contextTokenToolTokenTTL, "context-token-tool-token-ttl",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_TOKEN_TTL"),
		"Requested TTL for outbound tool TxTokens. Defaults to 2m when TTS is enabled.")
	flag.StringVar(&aiWorkerCodeExecAllowedAppArmorProfiles, "ai-worker-code-exec-allowed-apparmor-profiles", "",
		"Comma-separated localhost AppArmor profile names an Agent Secret may select for AI worker code_exec Jobs through ORKA_CODE_EXEC_K8S_APPARMOR_PROFILE.")
	flag.StringVar(&aiWorkerCodeExecAllowedRuntimeClasses, "ai-worker-code-exec-allowed-runtime-classes", "",
		"Comma-separated RuntimeClass names an Agent Secret may select for AI worker code_exec Jobs through ORKA_CODE_EXEC_K8S_RUNTIME_CLASS_NAME.")
	flag.StringVar(&outboundAccessTrustedGatewayServices, "outbound-access-trusted-gateway-services",
		os.Getenv("ORKA_OUTBOUND_ACCESS_TRUSTED_GATEWAY_SERVICES"),
		"Comma-separated exact namespace/name:port Service references allowed for cross-namespace outbound gateways.")
	flag.StringVar(&outboundAccessTrustedTokenEndpointServices, "outbound-access-trusted-token-endpoint-services",
		os.Getenv("ORKA_OUTBOUND_ACCESS_TRUSTED_TOKEN_ENDPOINT_SERVICES"),
		"Comma-separated exact namespace/name:port Service references allowed for cross-namespace token endpoints.")
	flag.BoolVar(&enableTracing, "enable-telemetry", false,
		"Enable OpenTelemetry tracing and metrics. Configure endpoint via OTEL_EXPORTER_OTLP_ENDPOINT env var.")
	flag.BoolVar(&enableTracing, "enable-tracing", false,
		"Alias for --enable-telemetry; enables OpenTelemetry traces and metrics.")
	flag.BoolVar(&runtimeTelemetryCollectorEgress, "runtime-telemetry-collector-egress",
		strings.EqualFold(os.Getenv("ORKA_RUNTIME_TELEMETRY_COLLECTOR_EGRESS"), "true"),
		"Admit the OTLP collector endpoints projected into ACP supervisors to the egress allowlist of "+
			"gateway-enforced native runtimes (Agent Substrate). Requires --enable-telemetry and absolute "+
			"http(s) collector URLs with fully qualified DNS hosts.")
	flag.StringVar(&contextTokenConnectorReadScopes, "context-token-connector-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONNECTOR_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize reading a person's own connector Connections. "+
			"Defaults to orka:connectors:read.")
	flag.StringVar(&contextTokenConnectorManageScopes, "context-token-connector-manage-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONNECTOR_MANAGE_SCOPES"),
		"Comma-separated context-token scopes that authorize linking, updating, and disconnecting a person's own connector Connections. "+
			"Defaults to orka:connectors:manage.")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	acpUpgradeDrainOptions.BindFlags(flag.CommandLine)
	flag.BoolVar(&agentHostsEnabled, "enable-agent-hosts", envBool("ORKA_ENABLE_AGENT_HOSTS"),
		"Enable AgentHost and AgentHostTemplate: long-lived, single-user agent hosts on Orka-owned Pods.")
	flag.StringVar(&agentHostNamespace, "agent-host-namespace",
		envutil.String("ORKA_AGENT_HOST_NAMESPACE", "orka-agent-hosts"),
		"Namespace for agent-host Pods, volumes, NetworkPolicies and Secrets; must differ from --watch-namespace.")
	flag.StringVar(&agentHostAgentImage, "agent-host-agent-image", os.Getenv("ORKA_AGENT_HOST_AGENT_IMAGE"),
		"Digest-pinned image with the orka-host-agent binary, normally the controller image; required with --enable-agent-hosts.")
	flag.StringVar(&agentHostControllerPodLabels, "agent-host-controller-pod-labels",
		envutil.String("ORKA_AGENT_HOST_CONTROLLER_POD_LABELS", "orka.ai/network-role=controller"),
		"Comma-separated key=value labels of the controller Pods that may read agent-host status.")
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	nativeSessionMaxBytes, nativeSessionMaxBytesErr = effectiveNativeSessionMaxBytes(flag.CommandLine, nativeSessionMaxBytes, nativeSessionMaxBytesErr)
	if nativeSessionMaxBytesErr != nil {
		setupLog.Error(nativeSessionMaxBytesErr, "invalid native session size configuration")
		os.Exit(1)
	}
	if err := controller.ValidateACPWorkspaceDefaultSuspendAfterDetach(acpWorkspaceDefaultSuspendAfterDetach); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --acp-workspace-default-suspend-after-detach: %v\n", err)
		os.Exit(1)
	}
	taskProvenanceProtected := taskProvenanceAdmissionEnabled || taskProvenanceAdmissionExternal
	teammateOwners, err := teammates.registry(oidcIssuer, oidcAudience, taskProvenanceProtected)
	if err != nil {
		setupLog.Error(err, "invalid Teammate configuration")
		os.Exit(1)
	}
	agentIdentityConfig := agentidentity.Config{AgentUseAuthorization: agentUseAuthorizationEnabled}
	agentIdentityEntraTenantID = strings.TrimSpace(agentIdentityEntraTenantID)
	agentIdentityEntraBlueprintClientID = strings.TrimSpace(agentIdentityEntraBlueprintClientID)
	if agentIdentityEntraTenantID != "" || agentIdentityEntraBlueprintClientID != "" {
		agentIdentityConfig.Entra = &agentidentity.EntraConfig{
			TenantID: agentIdentityEntraTenantID, BlueprintClientID: agentIdentityEntraBlueprintClientID,
			Authority: strings.TrimSpace(agentIdentityEntraAuthority),
		}
	}
	if err := agentIdentityConfig.Validate(); err != nil {
		setupLog.Error(err, "invalid agent identity configuration")
		os.Exit(1)
	}
	if err := validateAgentIdentityProvenance(agentIdentityConfig, taskProvenanceProtected); err != nil {
		setupLog.Error(err, "invalid agent identity configuration")
		os.Exit(1)
	}
	controllerServiceAccount, controllerServiceAccountErr := currentServiceAccount()
	if controllerServiceAccountErr != nil && agentIdentityConfig.Entra != nil {
		setupLog.Error(controllerServiceAccountErr, "agent identities require the controller to know its own ServiceAccount")
		os.Exit(1)
	}
	providerIdentityConfig, err := provideridentity.Parse(providerIdentitiesValue)
	if err != nil {
		setupLog.Error(err, "invalid Provider identity configuration")
		os.Exit(1)
	}
	if controllerServiceAccountErr != nil && len(providerIdentityConfig.Identities) > 0 {
		setupLog.Error(controllerServiceAccountErr, "Provider identities require the controller to know its own ServiceAccount")
		os.Exit(1)
	}
	providerIdentitySource, err := provideridentity.NewSource(providerIdentityConfig, entraclient.FileCredential(providerIdentityTokenFile))
	if err != nil {
		setupLog.Error(err, "invalid Provider identity configuration")
		os.Exit(1)
	}
	var providerIdentityVerifier controller.ProviderIdentityVerifier
	var providerIdentityTokens api.ProviderIdentityTokenSource
	if providerIdentitySource != nil {
		providerIdentityVerifier = providerIdentitySource
		providerIdentityTokens = providerIdentitySource
	}
	var agentIdentitySource *agentidentity.Source
	if agentIdentityConfig.Entra != nil {
		agentIdentitySource = &agentidentity.Source{
			Config: agentIdentityConfig,
			Entra: &agentidentity.EntraIssuer{
				Config:     *agentIdentityConfig.Entra,
				Credential: agentidentity.FileCredential(agentIdentityTokenFile),
			},
		}
	}
	mode, err := executionmode.Parse(controllerModeValue)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if handled, err := controller.RunACPUpgradeDrainTriggerMode(context.Background(), acpUpgradeDrainOptions); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "ACP planned-upgrade drain trigger failed")
			os.Exit(1)
		}
		return
	}
	sessionLoaderImage, loaderImageErr := normalizeSessionLoaderImage(sessionLoaderImage)
	if loaderImageErr != nil {
		fmt.Fprintln(os.Stderr, loaderImageErr)
		os.Exit(1)
	}
	watchNamespace = strings.TrimSpace(watchNamespace)
	if watchNamespace == "" {
		fmt.Fprintln(os.Stderr, "--watch-namespace is required; controllers cannot use a cluster-wide watch")
		os.Exit(1)
	}
	acpUpgradeDrainOptions.WatchNamespace = watchNamespace
	if !enforceNamespaceIsolation {
		fmt.Fprintln(os.Stderr, "--enforce-namespace-isolation=true is required for a static controller installation")
		os.Exit(1)
	}
	if err := validateAgentHostConfig(agentHostsEnabled, agentHostNamespace, agentHostAgentImage,
		watchNamespace, acpRuntimeNamespace, currentPodNamespace()); err != nil {
		setupLog.Error(err, "invalid agent host configuration")
		os.Exit(1)
	}
	if err := validateTaskWebhookSigningNamespace(taskWebhookSigningSecret, taskWebhookSigningNamespace,
		watchNamespace, currentPodNamespace(), acpRuntimeNamespace, agentHostNamespace); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	namespaceIsolationObservers, err := api.ParseNamespaceIsolationObservers(namespaceIsolationObserversValue,
		namespaceIsolationObserverReservedNamespaces(watchNamespace, currentPodNamespace(), acpRuntimeNamespace,
			agentHostNamespace, ahpBackendConfig.WorkspaceNamespace, acpProviderProxyNamespace,
			taskWebhookSigningSecret, taskWebhookSigningNamespace)...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if namespaceIsolationObservers.Len() > 0 {
		setupLog.Info("namespace isolation observers may read observer-readable Task routes in the watched namespace",
			"observers", namespaceIsolationObservers.Usernames())
	}
	if taskWebhookDeliveryWorkers < 1 || taskWebhookDeliveryWorkers > controller.MaxTaskWebhookDeliveryWorkers {
		fmt.Fprintf(os.Stderr, "invalid --task-webhook-delivery-workers %d: must be between 1 and %d\n",
			taskWebhookDeliveryWorkers, controller.MaxTaskWebhookDeliveryWorkers)
		os.Exit(1)
	}
	if runtimePoolMaxConcurrentReconciles < 1 || runtimePoolMaxConcurrentReconciles > controller.MaxRuntimePoolMaxConcurrentReconciles {
		fmt.Fprintf(os.Stderr, "invalid --runtime-pool-max-concurrent-reconciles %d: must be between 1 and %d\n",
			runtimePoolMaxConcurrentReconciles, controller.MaxRuntimePoolMaxConcurrentReconciles)
		os.Exit(1)
	}
	if taskMaxConcurrentReconciles < 1 || taskMaxConcurrentReconciles > controller.MaxTaskMaxConcurrentReconciles {
		fmt.Fprintf(os.Stderr, "invalid --task-max-concurrent-reconciles %d: must be between 1 and %d\n",
			taskMaxConcurrentReconciles, controller.MaxTaskMaxConcurrentReconciles)
		os.Exit(1)
	}

	if !enableLeaderElection {
		fmt.Fprintln(os.Stderr, "--leader-elect=true is required for an isolated controller installation")
		os.Exit(1)
	}
	if len(splitCommaList(executionModeControllerUsernames)) == 0 {
		fmt.Fprintln(os.Stderr, "--execution-mode-controller-usernames must contain at least one exact username")
		os.Exit(1)
	}
	if err := validateAgentExecutionSnapshotOptions(
		agentExecutionSnapshotKeyFile,
		agentExecutionSnapshotRetention,
		agentExecutionSnapshotRetentionInterval,
	); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	agentExecutionSnapshotSecretOpts := agentExecutionSnapshotSecretOptions{
		Name: agentExecutionSnapshotSecret,
		Key:  agentExecutionSnapshotSecretKey,
	}
	if err := validateAgentExecutionSnapshotSecretOptions(agentExecutionSnapshotSecretOpts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	webhookCertRotation := webhookCertRotationOptions{
		SecretName:  webhookCertRotationSecret,
		WebhookName: webhookCertRotationWebhook,
		DNSName:     webhookCertRotationDNSName,
		CertDir:     webhookCertPath,
		CertName:    webhookCertName,
		KeyName:     webhookCertKey,
	}
	if err := validateWebhookCertRotationOptions(webhookCertRotation); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if aiWorkerServiceAccountName == "" {
		aiWorkerServiceAccountName = controller.AIWorkerServiceAccount
	}
	if vendorWorkerServiceAccountName == "" {
		vendorWorkerServiceAccountName = controller.VendorWorkerServiceAccount
	}
	if containerWorkerServiceAccountName == "" {
		containerWorkerServiceAccountName = controller.ContainerWorkerServiceAccount
	}
	if len(workerenv.SplitCSV(taskProvenanceAdmissionTrustedServiceAccounts)) == 0 {
		taskProvenanceAdmissionTrustedServiceAccounts = strings.Join([]string{
			aiWorkerServiceAccountName,
			vendorWorkerServiceAccountName,
		}, ",")
	}
	api.SetWorkerServiceAccountNames(orkaadmission.WorkerServiceAccountNames(
		workerenv.SplitCSV(taskProvenanceAdmissionTrustedServiceAccounts),
		[]string{aiWorkerServiceAccountName, vendorWorkerServiceAccountName}))

	agentIdentityAuditLog := agentIdentityAuditLogger(opts)
	setupLog.Info("configured isolated controller mode", "mode", mode, "namespace", watchNamespace)
	storageConfig, err := storageFlags.Load()
	if err != nil {
		setupLog.Error(err, "invalid storage configuration")
		os.Exit(1)
	}

	substrateConfig.CleanupPolicy = corev1alpha1.WorkspaceCleanupPolicy(substrateCleanupPolicy)
	substrateConfig.EnableTelemetry = enableTracing
	if err := controller.ValidateRuntimeTelemetryCollectorEgress(enableTracing, runtimeTelemetryCollectorEgress, os.Getenv); err != nil {
		setupLog.Error(err, "invalid runtime telemetry collector egress configuration")
		os.Exit(1)
	}
	substrateConfig = substrateConfig.WithDefaults()
	if err := validateSubstrateStartupConfig(substrateMCPToolsEnabled, substrateConfig, substrateConfigErr); err != nil {
		setupLog.Error(err, "invalid substrate configuration")
		os.Exit(1)
	}
	var substrateMCPRouter *worker.SubstrateMCPRouter
	if substrateMCPToolsEnabled {
		routerHTTP, err := workspace.NewSubstrateRouterHTTPClient(substrateConfig.WorkspaceClientConfig())
		if err != nil {
			setupLog.Error(err, "invalid substrate router client configuration")
			os.Exit(1)
		}
		substrateMCPRouter, err = worker.NewSubstrateMCPRouter(substrateConfig.RouterURL, routerHTTP)
		if err != nil {
			setupLog.Error(err, "invalid substrate router configuration")
			os.Exit(1)
		}
	}

	contextTokenConfig, err := api.NewContextTokenConfig(
		contextTokenProfile,
		contextTokenIssuer,
		contextTokenAudience,
		contextTokenJWKSURL,
		contextTokenHeaders,
	)
	if err != nil {
		setupLog.Error(err, "invalid context token configuration")
		os.Exit(1)
	}
	contextTokenAuthzConfig, err := api.NewContextTokenAuthorizationConfig(api.ContextTokenAuthorizationConfigOptions{
		Mode:                       contextTokenAuthzMode,
		TaskCreateScopes:           contextTokenTaskCreateScopes,
		TaskReadScopes:             contextTokenTaskReadScopes,
		TaskListScopes:             contextTokenTaskListScopes,
		TaskDeleteScopes:           contextTokenTaskDeleteScopes,
		TaskUpdateScopes:           contextTokenTaskUpdateScopes,
		ToolReadScopes:             contextTokenToolReadScopes,
		ToolUseScopes:              contextTokenToolUseScopes,
		ProviderUseScopes:          contextTokenProviderUseScopes,
		SecretReadScopes:           contextTokenSecretReadScopes,
		SecretCredentialReadScopes: contextTokenSecretCredentialReadScopes,
		ConfigMapReadScopes:        contextTokenConfigMapReadScopes,
		AgentReadScopes:            contextTokenAgentReadScopes,
		AgentWriteScopes:           contextTokenAgentWriteScopes,
		MemoryReadScopes:           contextTokenMemoryReadScopes,
		MemoryWriteScopes:          contextTokenMemoryWriteScopes,
		SessionReadScopes:          contextTokenSessionReadScopes,
		SessionWriteScopes:         contextTokenSessionWriteScopes,
		SecurityReadScopes:         contextTokenSecurityReadScopes,
		SecurityWriteScopes:        contextTokenSecurityWriteScopes,
		MonitorReadScopes:          contextTokenMonitorReadScopes,
		MonitorWriteScopes:         contextTokenMonitorWriteScopes,
		MonitorOperateScopes:       contextTokenMonitorOperateScopes,
		ConnectorReadScopes:        contextTokenConnectorReadScopes,
		ConnectorManageScopes:      contextTokenConnectorManageScopes,
		SkillReadScopes:            contextTokenSkillReadScopes,
		SkillWriteScopes:           contextTokenSkillWriteScopes,
		GatewayReadScopes:          contextTokenGatewayReadScopes,
		GatewayOperateScopes:       contextTokenGatewayOperateScopes,
	})
	if err != nil {
		setupLog.Error(err, "invalid context token authorization configuration")
		os.Exit(1)
	}
	contextTokenTTSConfig, err := api.NewContextTokenTTSConfig(
		contextTokenTTSEndpoint,
		contextTokenTTSAudience,
		contextTokenTTSTimeout,
		contextTokenTTSTokenSource,
		contextTokenChildTokenTTL,
		contextTokenToolTokenTTL,
	)
	if err != nil {
		setupLog.Error(err, "invalid context token TTS configuration")
		os.Exit(1)
	}
	trustedGateways, err := outboundaccess.ParseTrustedServiceReferences(outboundAccessTrustedGatewayServices)
	if err != nil {
		setupLog.Error(err, "invalid trusted outbound gateway Service references")
		os.Exit(1)
	}
	trustedTokenEndpoints, err := outboundaccess.ParseTrustedServiceReferences(outboundAccessTrustedTokenEndpointServices)
	if err != nil {
		setupLog.Error(err, "invalid trusted token endpoint Service references")
		os.Exit(1)
	}
	outboundAccessTrust := outboundaccess.TrustConfig{
		Gateways:       trustedGateways,
		TokenEndpoints: trustedTokenEndpoints,
		PlatformServiceAccounts: outboundaccess.PlatformServiceAccountSet(
			splitCommaList(executionModeControllerUsernames), watchNamespace,
			aiWorkerServiceAccountName, vendorWorkerServiceAccountName, containerWorkerServiceAccountName),
	}
	if err := validateStaticTrustedServiceReferences(watchNamespace, outboundAccessTrust); err != nil {
		setupLog.Error(err, "invalid static-controller outbound trust configuration")
		os.Exit(1)
	}

	if err := validateWorkspaceProviderSecurityConfig(
		workspaceProviderAPIEnabled,
		workspaceClassUseAdmissionEnabled,
		taskProvenanceProtected,
	); err != nil {
		setupLog.Error(err, "invalid workspace provider security configuration")
		os.Exit(1)
	}
	if err := validateOperatorAccessSecurityConfig(operatorWorkspaceAccessEnabled, taskProvenanceProtected); err != nil {
		setupLog.Error(err, "operator workspace access fails closed without Task provenance admission")
		os.Exit(1)
	}
	managerAdmissionEnabled := managerWebhookAdmissionEnabled(
		taskProvenanceAdmissionEnabled,
		workspaceClassUseAdmissionEnabled,
	)

	tracingShutdown, err := tracing.Init("orka-controller", enableTracing)
	if err != nil {
		setupLog.Error(err, "failed to initialize tracing")
		os.Exit(1)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracingShutdown(shutdownCtx); err != nil {
			setupLog.Error(err, "failed to shutdown tracing")
		}
	}()

	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookTLSOpts := slices.Clone(tlsOpts)
	certificateSyncer := &webhookCertSyncer{options: webhookCertRotation}
	if webhookCertRotation.enabled() {
		webhookTLSOpts = append(webhookTLSOpts, func(c *tls.Config) {
			c.GetCertificate = certificateSyncer.GetCertificate
			c.SessionTicketsDisabled = true
		})
	}
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	processCtx, stopProcess := context.WithCancel(ctrl.SetupSignalHandler())
	defer stopProcess()
	restConfig := ctrl.GetConfigOrDie()
	acpToolboxPolicy, err := resolveACPToolboxPolicy(acpToolboxesEnabled, acpToolboxAllowedRegistries,
		acpToolboxImagePullSecrets, acpToolboxNodeSelector, acpToolboxMountMethod)
	if err != nil {
		setupLog.Error(err, "invalid ACP toolbox configuration")
		os.Exit(1)
	}
	if acpSkillsEnabled && !acpToolboxesEnabled {
		setupLog.Error(errors.New("--acp-skills-enabled requires --acp-toolboxes-enabled"), "invalid ACP skill configuration")
		os.Exit(1)
	}
	acpToolboxPolicy.SkillsEnabled = acpSkillsEnabled
	acpRuntimeScheduling, err := resolveACPRuntimeScheduling(acpRuntimeNodeSelector, acpRuntimeTolerations, acpRuntimeClassName,
		acpToolboxPolicy.NodeSelector)
	if err != nil {
		setupLog.Error(err, "invalid ACP runtime scheduling configuration")
		os.Exit(1)
	}
	mgrOptions := ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsServerOptions,
		WebhookServer:                 webhookServer,
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeaderElection,
		LeaderElectionID:              controllerLeaderElectionID,
		LeaderElectionNamespace:       watchNamespace,
		LeaderElectionReleaseOnCancel: true,
	}

	runtimeCacheNamespace := acpRuntimeNamespace
	controllerCacheNamespace := currentPodNamespace()

	mgrOptions.Cache = managerCacheOptions(
		watchNamespace,
		runtimeCacheNamespace,
		controllerCacheNamespace,
	)
	if agentHostsEnabled {
		mgrOptions.Cache = agentHostCacheOptions(mgrOptions.Cache, agentHostNamespace)
	}
	if !acpRuntimePoolClusterDNS {
		for name, raw := range map[string]string{"--controller-url": controllerURL, "--acp-provider-proxy-base-url": acpProviderProxyBaseURL} {
			if err := controller.ValidateRuntimePoolEndpointURL(raw); err != nil {
				setupLog.Error(err, "invalid runtime endpoint URL", "flag", name)
				os.Exit(1)
			}
		}
	}
	if !acpRuntimePoolClusterDNS && len(mgrOptions.Cache.DefaultNamespaces) > 0 {
		namespaces := runtimeEndpointServiceNamespaces(controllerURL, acpProviderProxyBaseURL, controllerCacheNamespace)
		if clientset, err := kubernetes.NewForConfig(restConfig); err != nil {
			setupLog.Error(err, "runtime endpoint Services will not be watched; Service changes reach RuntimePools on their next reconcile")
		} else {
			namespaces = watchableServiceNamespaces(processCtx, clientset.AuthorizationV1().SelfSubjectAccessReviews(), namespaces)
			mgrOptions.Cache = runtimeEndpointServiceCacheOptions(mgrOptions.Cache, namespaces)
		}
	}

	startupRetries := newStartupRetry(setupLog, time.Now())
	mgr, err := retryStartupStep(processCtx, startupRetries, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			return ctrl.NewManager(restConfig, mgrOptions)
		})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	clusterCaps, err := detectClusterCapabilities(processCtx, startupRetries, restConfig,
		podUserNamespacesEnabled, podSupplementalGroupsStrictEnabled)
	if err != nil {
		setupLog.Error(err, "unable to apply the requested Pod isolation settings")
		os.Exit(1)
	}
	acpToolboxPolicy = checkACPToolboxImageVolumeSupport(restConfig, acpToolboxPolicy)
	leaderLease, err := agentUseLeaderLease(enableLeaderElection, watchNamespace)
	if err != nil {
		setupLog.Error(err, "unable to identify the leader election Lease")
		os.Exit(1)
	}
	if err := establishAgentUseEnforcementPeriod(processCtx, startupRetries, mgr, restConfig, watchNamespace, leaderLease, &agentIdentityConfig); err != nil {
		setupLog.Error(err, "unable to record the Agent use enforcement period")
		os.Exit(1)
	}
	webhookCertsReady, err := setupWebhookCertRotation(mgr, currentPodNamespace(), webhookCertRotation)
	if err != nil {
		setupLog.Error(err, "unable to set up webhook certificate rotation")
		os.Exit(1)
	}
	if webhookCertRotation.enabled() {
		if err := setupWebhookCertSyncer(mgr, currentPodNamespace(), certificateSyncer); err != nil {
			setupLog.Error(err, "unable to set up webhook certificate synchronization")
			os.Exit(1)
		}
		setupLog.Info("controller-managed webhook certificate rotation enabled",
			"secret", webhookCertRotation.SecretName,
			"webhook", webhookCertRotation.WebhookName,
			"dnsName", webhookCertRotation.DNSName)
	}
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes clientset")
		os.Exit(1)
	}
	if err := claimNamespaceMode(
		context.Background(), kubeClient.CoreV1().Namespaces(), watchNamespace, mode, claimNamespaceModeEnabled,
	); err != nil {
		setupLog.Error(err, "controller-mode namespace claim failed", "namespace", watchNamespace, "mode", mode)
		os.Exit(1)
	}
	if !substrateMCPToolsEnabled {
		checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := validateDisabledSubstrateRecoveryConfig(
			checkCtx,
			mgr.GetAPIReader(),
			watchNamespace,
			substrateConfig,
			substrateConfigErr,
		)
		cancel()
		if err != nil {
			setupLog.Error(err, "disabled substrate recovery configuration is unusable")
			os.Exit(1)
		}
	}
	controllerHolderID := currentControllerHolderID()
	if gatewayEnabled {
		checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := gatewayruntime.WaitForGatewayPrerequisites(checkCtx, mgr.GetAPIReader(), 500*time.Millisecond)
		cancel()
		if err != nil {
			if gatewayruntime.GatewayPrerequisiteErrorIsTransient(err) {
				setupLog.Error(err, "gateway prerequisite verification failed")
				os.Exit(1)
			}
			setupLog.Error(err, "gateway prerequisites are unavailable; disabling generic gateway")
			gatewayEnabled = false
		}
	}

	agentIdentityAuditBuffer := outboundaccess.NewAgentIdentityAuditBuffer(0)
	outboundAccessResolver := &outboundaccess.KubernetesResolver{
		Reader:                 mgr.GetAPIReader(),
		ReservedServiceAccount: controllerServiceAccount,
		KubeClient:             kubeClient,
		Trust:                  outboundAccessTrust,
		Exchanger:              tokenexchange.NewClient(tokenexchange.ClientOptions{}),
		AuditLog:               agentIdentityAuditLog,
		AuditSink:              agentIdentityAuditBuffer,
	}
	if agentIdentitySource != nil {
		outboundAccessResolver.AgentIdentities = agentIdentitySource
		outboundAccessResolver.MaxDelegationAge = agentIdentityMaxDelegationAge
		outboundAccessResolver.IdentityEnforcementStart = agentIdentityConfig.EnforcementStart
	}
	var brokeredTransactionExchange *worker.TransactionExchangeConfig
	var brokeredTTSExchanger contexttoken.Exchanger
	if contextTokenTTSConfig.Enabled() {
		sharedTTSClient, clientErr := contexttoken.NewTTSClient(contextTokenTTSConfig)
		if clientErr != nil {
			setupLog.Error(clientErr, "unable to create brokered transaction-token exchanger")
			os.Exit(1)
		}
		brokeredTTSExchanger = sharedTTSClient
		brokeredTransactionExchange = &worker.TransactionExchangeConfig{
			TTS:              contextTokenTTSConfig,
			Exchanger:        sharedTTSClient,
			SubjectTokenType: contextTokenSubjectTokenType,
			OutboundScope:    contextTokenOutboundScope,
		}
	}
	acpMCPRegistry := tools.NewRegistry()
	acpMCPRegistry.Register(tools.NewReplyInConversationTool())
	if err := tools.RegisterBrokeredWebTools(acpMCPRegistry); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker web tools")
		os.Exit(1)
	}
	if err := tools.RegisterBrokeredCoordinationTools(acpMCPRegistry, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker coordination tools")
		os.Exit(1)
	}
	if connectorsEnabled {
		if err := tools.RegisterBrokeredConnectionTools(acpMCPRegistry); err != nil {
			setupLog.Error(err, "unable to register ACP MCP broker connection tools")
			os.Exit(1)
		}
		if err := tools.RegisterBrokeredGitHubTools(acpMCPRegistry, mgr.GetClient()); err != nil {
			setupLog.Error(err, "unable to register ACP MCP broker GitHub tools")
			os.Exit(1)
		}
	}
	if err := tools.RegisterBrokeredDelegateTaskTool(
		acpMCPRegistry,
		mgr.GetClient(),
		tools.BrokeredDelegateTaskTransactionExchangeConfig{
			TTS:                 contextTokenTTSConfig,
			Exchanger:           brokeredTTSExchanger,
			SubjectTokenType:    contextTokenSubjectTokenType,
			ChildScope:          contextTokenChildScope,
			ResolveSubjectToken: newBrokeredDelegateTaskSubjectTokenResolver(mgr.GetAPIReader(), workerenv.ServiceAccountTokenFile),
		},
	); err != nil {
		setupLog.Error(err, "unable to register configured ACP delegate_task broker")
		os.Exit(1)
	}

	storageLog := setupLog.WithValues("source", storageConfig.Source, "digest", storageConfig.Digest,
		"state", storageConfig.Bindings[storagev1.StateContract].Backend,
		"artifacts", storageConfig.Bindings[storagev1.ArtifactsContract].Backend)
	resolveCtx, cancelResolve := context.WithTimeout(context.Background(), storageConfigResolveTimeout)
	resolvedStorage, err := storageConfig.Resolve(resolveCtx, mgr.GetAPIReader(), currentPodNamespace())
	cancelResolve()
	if err != nil {
		storageLog.Error(err, "unable to resolve the storage configuration")
		os.Exit(1)
	}
	storagePlan, err := storageConfig.Plan()
	if err != nil {
		storageLog.Error(err, "unsupported storage configuration")
		os.Exit(1)
	}
	storageLog.Info("storage configuration loaded")

	var appStorage *storageclient.Client
	var snapshotKey []byte
	if storagePlan.Adapter == nil {
		storePath := storagePlan.SQLitePath
		sqliteSynchronous, err := sqlite.ParseSynchronous(storageFlags.SQLiteSynchronous)
		if err != nil {
			setupLog.Error(err, "invalid --store-sqlite-synchronous")
			os.Exit(1)
		}
		var sqliteStore *sqlite.Store
		sqliteStore, appStorage, snapshotKey, err = openControllerSQLiteStore(storePath, func(info sqlite.DatasetInfo) ([]byte, error) {
			if agentExecutionSnapshotSecretOpts.enabled() {
				return ensureAgentExecutionSnapshotKey(context.Background(), mgr.GetAPIReader(), mgr.GetClient(),
					currentPodNamespace(), agentExecutionSnapshotSecretOpts, info.CanBootstrapSnapshotKey)
			}
			return loadAgentExecutionSnapshotKey(agentExecutionSnapshotKeyFile)
		}, sqlite.WithSynchronous(sqliteSynchronous))
		if err != nil {
			setupLog.Error(err, "unable to initialize the exclusive SQLite dataset and snapshot key", "path", storePath)
			os.Exit(1)
		}
		if err := mgr.Add(sqliteStore); err != nil {
			setupLog.Error(err, "unable to add SQLite store as runnable")
			os.Exit(1)
		}
	} else {
		adapter := storagePlan.Adapter
		storageLog = storageLog.WithValues("adapter", adapter.Name)
		if storageConfig.AllowPartialWire {
			storageLog.Info("WARNING: --storage-allow-partial-wire is set; contract families the storage wire does not " +
				"carry yet fail as incompatible. This is experimental and must never be enabled in production")
		}
		adapterOptions, err := remote.NewOptions(storageConfig, adapter, resolvedStorage.Credentials[adapter.Name], currentPodNamespace())
		if err != nil {
			storageLog.Error(err, "invalid storage adapter configuration")
			os.Exit(1)
		}
		connection, client, key, err := openControllerAdapterStore(context.Background(), adapterOptions,
			partialWireFeatures(ahpAPIEnabled, githubSignInEnabled, connectorsEnabled, gatewayEnabled),
			func(info storagev1.ProviderInfo) ([]byte, error) {
				if agentExecutionSnapshotSecretOpts.enabled() {
					return ensureDatasetSnapshotKey(context.Background(), mgr.GetAPIReader(), mgr.GetClient(),
						currentPodNamespace(), agentExecutionSnapshotSecretOpts, canBootstrapRemoteSnapshotKey(info),
						fmt.Sprintf("dataset of storage adapter %q", adapter.Name))
				}
				return loadAgentExecutionSnapshotKey(agentExecutionSnapshotKeyFile)
			})
		if err != nil {
			storageLog.Error(err, "unable to connect to the storage adapter and activate the snapshot key")
			os.Exit(1)
		}
		appStorage, snapshotKey = client, key
		server := connection.Server()
		storageLog.Info("storage adapter connected", "dataset", connection.Info().DatasetID,
			"adapterName", server.AdapterName, "adapterVersion", server.AdapterVersion,
			"protocolRevision", server.ProtocolRevision, "unservedFamilies", connection.UnservedFamilies())
		if err := mgr.Add(connection); err != nil {
			setupLog.Error(err, "unable to add the storage adapter connection as runnable")
			os.Exit(1)
		}
	}
	if err := appStorage.SetNativeSessionMaxBytes(nativeSessionMaxBytes); err != nil {
		setupLog.Error(err, "unable to configure native session store limit")
		os.Exit(1)
	}
	auditKey, keyErr := hkdf.Key(sha256.New, snapshotKey, nil, agentIdentityAuditKeyInfo, 32)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the agent identity audit pseudonym key")
		os.Exit(1)
	}
	outboundAccessResolver.AuditPseudonymKey = auditKey
	workspaceCredentialFingerprintKey, keyErr := hkdf.Key(sha256.New, snapshotKey, nil, workspacecredential.FingerprintKeyInfo, 32)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the workspace credential fingerprint key")
		os.Exit(1)
	}
	if agentIdentitySource != nil {
		outboundAccessResolver.DelegationLive = controller.DelegationLiveness{
			Reader: mgr.GetAPIReader(), Sessions: appStorage,
		}.Check
	}
	if err := mgr.Add(&storageclient.ClockMonitor{Client: appStorage}); err != nil {
		setupLog.Error(err, "unable to add the storage clock monitor")
		os.Exit(1)
	}
	if usageRetention < 0 {
		setupLog.Error(fmt.Errorf("usage retention must not be negative"), "invalid usage retention")
		os.Exit(1)
	}
	if err := mgr.Add(&usage.Retention{Store: appStorage, Period: usageRetention}); err != nil {
		setupLog.Error(err, "unable to add usage retention")
		os.Exit(1)
	}
	agentExecutionSnapshotStore := appStorage
	connectorConfig := api.ConnectorConfig{Enabled: connectorsEnabled}
	connectorsAllowPrivateEndpoints, permitErr := connectorPrivateEndpointsPermitted(connectorsAllowPrivateEndpointsAck, connectorCallbackBaseURL)
	if permitErr != nil {
		setupLog.Error(permitErr, "refusing the private-endpoint allowance")
		os.Exit(1)
	}
	if connectorsAllowPrivateEndpoints {
		setupLog.Info("WARNING: --connectors-allow-private-endpoints is set; HTTP Tool, connector and Agent identity endpoints may be private or cluster-local. This is for local fixtures only and must never be enabled in production")
		connectors.SetAllowPrivateEndpoints(true)
		worker.SetAllowPrivateToolEndpoints(true)
	}
	connectorOAuthClient := connectors.NewOAuthClient(connectors.OAuthClientOptions{AllowPrivateEndpoints: connectorsAllowPrivateEndpoints})
	if connectorsEnabled {
		if !taskProvenanceProtected {
			setupLog.Error(errors.New("--connectors-enabled requires --task-provenance-admission-enabled or --task-provenance-admission-external"),
				"connectors fail closed without Task provenance admission")
			os.Exit(1)
		}
		stateKey, keyErr := deriveConnectorStateKey(snapshotKey)
		if keyErr != nil {
			setupLog.Error(keyErr, "unable to derive the connector state key; connectors fail closed")
			os.Exit(1)
		}
		stampKey, keyErr := deriveRequesterStampKey(snapshotKey)
		if keyErr != nil {
			setupLog.Error(keyErr, "unable to derive the requester stamp key; connectors fail closed")
			os.Exit(1)
		}
		api.SetRequesterStampKey(stampKey)
		controller.SetRequesterStampKey(stampKey)
		connectorConfig = api.ConnectorConfig{
			Enabled:         true,
			CallbackBaseURL: strings.TrimSpace(connectorCallbackBaseURL),
			StateKey:        stateKey,
			Credentials:     appStorage,
			Consents:        appStorage,
			OAuth:           connectorOAuthClient,
		}
		if err := api.ValidateConnectorConfig(connectorConfig); err != nil {
			setupLog.Error(err, "invalid connector configuration; set --connector-callback-base-url or disable --connectors-enabled")
			os.Exit(1)
		}
	}
	if strings.TrimSpace(ahpWorkspaceConnectorProvider) != "" && !connectorsEnabled {
		setupLog.Error(nil, "--ahp-workspace-connector-provider requires --connectors-enabled")
		os.Exit(1)
	}
	var chatLinkedAccounts api.LinkedAccountsFactory
	var hostCredentials controller.AgentHostCredentials
	if connectorsEnabled {
		connectionSource := &credential.Source{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			Credentials: appStorage,
			OAuth:       connectorOAuthClient,
		}
		outboundAccessResolver.Connections = connectionSource
		hostCredentials = connectionSource
		if provider := strings.TrimSpace(ahpWorkspaceConnectorProvider); provider != "" {
			ahpBackendConfig.RepositoryCredential = func(ctx context.Context, namespace, issuer, subject string) (string, error) {
				linked, err := connectionSource.ResolveGitHubPersonCredential(ctx, namespace, provider, issuer, subject, api.AHPWorkspaceTokenHorizon)
				return linked.AccessToken, err
			}
		}
		chatLinkedAccounts = func(namespace string, requester *corev1alpha1.RequestedBy) tools.LinkedAccountCredentials {
			return controller.LiveLinkedAccountsWithCache(mgr.GetAPIReader(), mgr.GetClient(), tools.DefaultRegistry, outboundAccessResolver.Connections, namespace, requester)
		}
	}
	var githubSignIn api.GitHubSignInConfig
	if githubSignInEnabled {
		allowed, err := githubauth.ParseAllowed(githubSignInAllowedOrgs, githubSignInAllowedTeams)
		switch {
		case err != nil:
			setupLog.Error(err, "invalid GitHub sign-in allow-list")
			os.Exit(1)
		case allowed.Empty():
			setupLog.Error(errors.New("no org or team is allowed"), "GitHub sign-in needs --github-sign-in-allowed-orgs or --github-sign-in-allowed-teams")
			os.Exit(1)
		case !connectorsEnabled || hostCredentials == nil:
			setupLog.Error(errors.New("connectors are disabled"), "GitHub sign-in needs --connectors-enabled: each sign-in links the person's account")
			os.Exit(1)
		case strings.TrimSpace(githubSignInProvider) == "":
			setupLog.Error(errors.New("no provider"), "GitHub sign-in needs --github-sign-in-provider")
			os.Exit(1)
		case githubSignInCreateHosts && !agentHostsEnabled:
			setupLog.Error(errors.New("agent hosts are disabled"),
				"GitHub sign-in creates agent hosts only with --enable-agent-hosts; pass --github-sign-in-create-hosts=false to sign in without them")
			os.Exit(1)
		}
		githubSignIn = api.GitHubSignInConfig{
			Enabled: true, Provider: strings.TrimSpace(githubSignInProvider), Allowed: allowed,
			CreateHosts: githubSignInCreateHosts, Sessions: appStorage, Credentials: hostCredentials,
		}
		setupLog.Info("GitHub sign-in enabled", "provider", githubSignIn.Provider,
			"allowedOrgs", len(allowed.Orgs), "allowedTeams", len(allowed.Teams))
	}
	setupLog.Info("agent execution binding stage enabled: executable agent Tasks freeze an immutable encrypted snapshot and write-once binding before dispatch")
	snapshotRetentionManager := &controller.AgentExecutionSnapshotRetentionManager{
		APIReader: mgr.GetAPIReader(),
		Store:     appStorage,
		Namespace: watchNamespace,
		Retention: agentExecutionSnapshotRetention,
		Interval:  agentExecutionSnapshotRetentionInterval,
	}
	if err := mgr.Add(snapshotRetentionManager); err != nil {
		setupLog.Error(err, "unable to add agent execution snapshot retention manager")
		os.Exit(1)
	}
	controlNamespace, err := acpControlNamespace(currentPodNamespace())
	if err != nil {
		setupLog.Error(err, "unable to configure Kubernetes ACP control store")
		os.Exit(1)
	}

	acpAdmissionGate := controller.NewACPAdmissionGate()
	sessionManager := controller.NewSessionManager(appStorage)
	acpPromptLeases := &controller.ACPMCPPromptLeaseRegistry{}
	liveEvents := liveevents.NewBroker(0)

	var runtimePoolSubstrateRouter *controller.RuntimePoolSubstrateRouter
	if strings.TrimSpace(substrateConfig.APICertFile) != "" {
		routerHTTP, err := workspace.NewSubstrateRouterHTTPClient(substrateConfig.WorkspaceClientConfig())
		if err != nil {
			setupLog.Error(err, "invalid substrate router client configuration for execution workspaces")
			os.Exit(1)
		}
		runtimePoolSubstrateRouter = &controller.RuntimePoolSubstrateRouter{URL: substrateConfig.RouterURL, HTTPClient: routerHTTP}
	}

	sessionCleanupDispatcher := &controller.ACPDispatcher{
		Identity: agentIdentityConfig,
		Client:   mgr.GetClient(), APIReader: mgr.GetAPIReader(), ResultStore: appStorage,
		Snapshots: agentExecutionSnapshotStore, SubstrateRouter: runtimePoolSubstrateRouter,
	}
	controlStoreOptions := []storekube.Option{
		storekube.WithControllerEpochInterlockHold(controllerEpochInterlockHold),
		storekube.WithAPIReader(mgr.GetAPIReader()),
		storekube.WithWatchNamespace(watchNamespace),
		storekube.WithSessionRuntimeCleanup(sessionCleanupDispatcher.CleanupSessionRuntime),
	}

	kubeControlStore, err := storekube.NewComposite(
		mgr.GetClient(), controlNamespace, appStorage, controlStoreOptions...,
	)
	if err != nil {
		setupLog.Error(err, "unable to configure Kubernetes ACP control store")
		os.Exit(1)
	}
	controllerEpochManager := controller.NewControllerEpochManager(kubeControlStore, controllerHolderID)
	for contract, dataset := range appStorage.Datasets() {
		controllerEpochManager.WithStorage(contract, dataset)
	}
	if err := appStorage.BindFences(controllerEpochManager); err != nil {
		setupLog.Error(err, "unable to bind the storage client to the controller epoch manager")
		os.Exit(1)
	}
	evidenceCallers, err := api.ParseTeammateEvidenceCallers(teammates.evidenceCallers)
	if err != nil || (teammates.enabled && taskProvenanceAdmissionExternal && len(evidenceCallers) == 0) {
		setupLog.Error(err, "configure exact admission ServiceAccount callers for external Teammate admission")
		os.Exit(1)
	}
	registerAdmissionWebhooks := func() {
		registered := false
		if workspaceClassUseAdmissionEnabled {
			registered = true
			orkaadmission.RegisterWorkspaceClassUseWebhooks(
				webhookServer,
				mgr.GetScheme(),
				controller.WorkspaceClassAuthorizer{Client: mgr.GetClient()},
			)
			setupLog.Info("registered Task and Tool workspace class use admission")
			if agentHostsEnabled {
				orkaadmission.RegisterAgentHostWebhook(
					webhookServer,
					mgr.GetScheme(),
					controller.AgentHostTemplateAuthorizer{Client: mgr.GetClient()},
					mgr.GetAPIReader(),
					orkaadmission.ExecutionModeConfig{ControllerUsernames: splitCommaList(executionModeControllerUsernames)},
				)
				setupLog.Info("registered AgentHost admission")
			}
		}

		if taskProvenanceAdmissionEnabled {
			registered = true
			admissionConfig := orkaadmission.NewTaskProvenanceConfig(
				true,
				executionModeControllerUsernames,
				taskProvenanceAdmissionTrustedUsers,
				taskProvenanceAdmissionTrustedServiceAccounts,
				currentPodNamespace(),
			)
			admissionConfig.WorkerServiceAccountNames = orkaadmission.WorkerServiceAccountNames(
				admissionConfig.TrustedServiceAccountNames, []string{aiWorkerServiceAccountName, vendorWorkerServiceAccountName})
			teammateAdmission := orkaadmission.TeammateAdmissionConfig{ControllerUsernames: splitCommaList(executionModeControllerUsernames)}
			if teammates.enabled {
				teammateAdmission.Owners = teammateOwners
				admissionConfig.TeammateTurns = appStorage
			}
			orkaadmission.RegisterTeammateWebhooks(webhookServer, mgr.GetScheme(), mgr.GetClient(), mgr.GetAPIReader(), teammateAdmission)
			orkaadmission.RegisterTaskProvenanceWebhook(webhookServer, mgr.GetScheme(), admissionConfig, mgr.GetAPIReader())
			setupLog.Info("enabled Task provenance validating admission",
				"trustedUsers", strings.Join(admissionConfig.TrustedUsernames, ","),
				"trustedServiceAccounts", strings.Join(admissionConfig.TrustedServiceAccountNames, ","),
			)
		}
		if managerAdmissionEnabled {
			registered = true
			orkaadmission.RegisterExecutionModeWebhooks(
				webhookServer,
				mgr.GetScheme(),
				mgr.GetAPIReader(),
				orkaadmission.ExecutionModeConfig{
					ControllerUsernames: splitCommaList(executionModeControllerUsernames),
				},
			)
			setupLog.Info("registered immutable namespace mode and execution-authority admission")
		}
		if registered {
			mgr.GetWebhookServer()
		}
	}
	if webhookCertRotation.enabled() {
		go func() {
			<-webhookCertsReady
			registerAdmissionWebhooks()
		}()
	} else {
		registerAdmissionWebhooks()
	}

	sessionCleanupDispatcher.Store = kubeControlStore
	sessionCleanupDispatcher.Epochs = controllerEpochManager
	sessionManager.SetACPSessionCleanup(kubeControlStore, controllerEpochManager)
	if err := mgr.Add(controllerEpochManager); err != nil {
		setupLog.Error(err, "unable to add controller epoch manager")
		os.Exit(1)
	}
	sessionCleanupRecovery := controller.NewSessionCleanupRecoveryManager(kubeControlStore, controllerEpochManager)
	if err := mgr.Add(sessionCleanupRecovery); err != nil {
		setupLog.Error(err, "unable to add Session cleanup recovery manager")
		os.Exit(1)
	}

	acpSessionContinuity, err := controller.NewACPSessionContinuity(controller.ACPSessionContinuityConfig{
		SessionControls: kubeControlStore, Transcripts: appStorage, Publications: kubeControlStore, BranchClaims: kubeControlStore,
		GatewayEvents: appStorage, Lineages: appStorage,
	})

	if err != nil {
		setupLog.Error(err, "unable to create shared agent Session continuity manager")
		os.Exit(1)
	}

	artifactRoot := strings.TrimSpace(os.Getenv("ORKA_ACP_ARTIFACT_ROOT"))
	if artifactRoot == "" {
		artifactRoot = artifactcap.DefaultRoot
	}
	artifactRetentionWiring, err := newACPArtifactRetentionWiring(artifactRoot)
	if err != nil {
		setupLog.Error(err, "unable to configure ACP artifact retention")
		os.Exit(1)
	}
	if err := mgr.Add(artifactRetentionWiring.collector); err != nil {
		setupLog.Error(err, "unable to add ACP artifact retention")
		os.Exit(1)
	}
	publisherClient, artifactCapabilitySecret, publisherWorkspaceArtifactMaxBytes, err := workspacePublisherClientFromEnv(
		processCtx, startupRetries)
	if err != nil {
		setupLog.Error(err, "unable to configure Workspace/Publisher client")
		os.Exit(1)
	}
	images, err := resolveACPRuntimeImagesOrDisable(processCtx, controller.ACPRuntimeImages{
		Codex: acpCodexRuntimeImage, Claude: acpClaudeRuntimeImage, Copilot: acpCopilotRuntimeImage,
		Opencode: acpOpencodeRuntimeImage,
	}, nil)
	if err != nil {
		setupLog.Error(err, "unable to resolve ACP runtime images; coding-agent runtimes are unavailable "+
			"for this controller process. Allow HTTPS access to the registry, pin the runtime images to "+
			"digests, or set them to empty strings to run without coding agents")
	}
	acpCodexRuntimeImage = images.Codex
	acpClaudeRuntimeImage = images.Claude
	acpCopilotRuntimeImage = images.Copilot
	acpOpencodeRuntimeImage = images.Opencode

	sessionManager.SetGatewayEventStore(appStorage)
	if maxTasksPerNamespace < 0 || maxTasksPerNamespace > controller.MaxTaskAdmissionSlots {
		setupLog.Error(nil, fmt.Sprintf("invalid --max-tasks-per-namespace: must be between 0 (unlimited) and %d", controller.MaxTaskAdmissionSlots),
			"maxTasksPerNamespace", maxTasksPerNamespace)
		os.Exit(1)
	}
	maxTasksPerNamespaceValue := int32(maxTasksPerNamespace) //nolint:gosec // validated to 0..MaxTaskAdmissionSlots
	gatewayConfig := gatewayruntime.Config{
		Enabled: gatewayEnabled, Namespace: watchNamespace, PendingPerSession: gatewayPendingPerSession,
		MaxTasksPerNamespace:         maxTasksPerNamespaceValue,
		MaxRecordsPerGateway:         gatewayMaxRecordsPerGateway,
		MaxRejectedRecordsPerGateway: gatewayMaxRejectedRecordsPerGateway,
		EventExpiry:                  gatewayEventExpiry,
		TerminalRetention:            gatewayTerminalRetention, DeliveryTimeout: gatewayDeliveryTimeout,
		DeliveryMaxAttempts: gatewayDeliveryMaxAttempts, ClaimLease: gatewayClaimLease,
		InterimMessagesPerTask: gatewayInterimMessagesPerTask,
		PollInterval:           gatewayPollInterval, BatchSize: gatewayBatchSize,
	}
	gatewayService := gatewayruntime.NewService(mgr.GetClient(), appStorage, appStorage, appStorage, gatewayConfig)
	gatewayService.TaskPassCredentials, err = gatewayruntime.LoadTaskPassCredentials(gatewayTaskPassCredentialsFile)
	if err != nil {
		setupLog.Error(err, "unable to load gateway task pass credentials")
		os.Exit(1)
	}
	gatewayService.APIReader = mgr.GetAPIReader()
	if teammateRoomLinksFile != "" || teammateRoomPolicyDir != "" {
		if !teammates.enabled || !gatewayEnabled {
			setupLog.Error(errors.New("gateways and teammates must be enabled"), "cannot configure room links")
			os.Exit(1)
		}
		if err := gatewayService.ConfigureRooms(teammateRoomLinksFile, teammateRoomPolicyDir, gatewayruntime.RoomScope{
			Reader: mgr.GetAPIReader(), OwnerEnrolled: teammateOwners.IsEnrolled,
			Inspect: func(ctx context.Context, ns, uid string) (storagev1.TeammateClaim, error) {
				return appStorage.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{Action: "inspect", TeammateScope: storagev1.TeammateScope{Namespace: ns, UID: uid}})
			},
		}); err != nil {
			setupLog.Error(err, "cannot configure room links")
			os.Exit(1)
		}
	}
	if kubeControlStore != nil {
		gatewayService.SessionCleanup = kubeControlStore
		gatewayService.SessionCleanupCandidates = appStorage
		gatewayService.SessionCleanupEpochs = controllerEpochManager
	}
	if gatewayEnabled {
		if err := mgr.Add(gatewayService); err != nil {
			setupLog.Error(err, "unable to add gateway service")
			os.Exit(1)
		}

	}
	webhookNotifier := controller.NewWebhookNotifier()
	webhookNotifier.SetKubeClient(mgr.GetClient())
	var taskWebhookKeys taskwebhook.KeySource
	if name := strings.TrimSpace(taskWebhookSigningSecret); name != "" {
		taskWebhookKeys = &taskwebhook.SecretKeySource{
			Reader:    mgr.GetAPIReader(),
			Writer:    mgr.GetClient(),
			Namespace: strings.TrimSpace(taskWebhookSigningNamespace),
			Name:      name,
		}
		webhookNotifier.SetKeySource(taskWebhookKeys)
	} else {
		setupLog.Info("Task webhook signing is disabled; Task webhooks will not be delivered")
	}
	jobBuilder := controller.NewJobBuilder(mgr.GetClient())
	jobBuilder.ControllerMode = mode
	jobBuilder.AIWorkerImage = aiWorkerImage
	jobBuilder.GeneralWorkerImage = generalWorkerImage
	jobBuilder.InitImage = sessionLoaderImage
	jobBuilder.AIWorkerServiceAccountName = aiWorkerServiceAccountName
	jobBuilder.ContainerWorkerServiceAccountName = containerWorkerServiceAccountName
	if containerTaskSecretUseEnabled {
		if jobBuilder.DirectSecretMountsEnabled() {
			setupLog.Error(errors.New("--container-task-secret-use-authorization-enabled cannot be combined with ORKA_AGENT_DIRECT_SECRET_MOUNTS"),
				"invalid container Task Secret configuration")
			os.Exit(1)
		}
		if controllerServiceAccountErr != nil {
			setupLog.Error(controllerServiceAccountErr,
				"container Task Secret use authorization requires the controller to know its own ServiceAccount")
			os.Exit(1)
		}
		controllerNamespace := controllerServiceAccount.Namespace
		if controllerNamespace == "" {
			controllerNamespace = currentPodNamespace()
		}
		jobBuilder.ContainerTaskSecretUse = controller.ContainerTaskSecretUsePolicy{
			Enabled:                  true,
			PolicyName:               containerTaskSecretUsePolicyName,
			Reader:                   mgr.GetAPIReader(),
			ControllerNamespace:      controllerNamespace,
			ControllerServiceAccount: controllerServiceAccount.Name,
		}
	}
	if contextTokenTTSConfig.Enabled() {
		jobBuilder.ContextTokenTTSEndpoint = contextTokenTTSConfig.Endpoint
		jobBuilder.ContextTokenTTSAudience = contextTokenTTSConfig.Audience
		jobBuilder.ContextTokenTTSTokenSource = contextTokenTTSConfig.TokenSource
		if contextTokenTTSConfig.Timeout > 0 {
			jobBuilder.ContextTokenTTSTimeout = contextTokenTTSConfig.Timeout.String()
		}
		if contextTokenTTSConfig.ChildTokenTTL > 0 {
			jobBuilder.ContextTokenChildTokenTTL = contextTokenTTSConfig.ChildTokenTTL.String()
		}
		if contextTokenTTSConfig.ToolTokenTTL > 0 {
			jobBuilder.ContextTokenToolTokenTTL = contextTokenTTSConfig.ToolTokenTTL.String()
		}
		jobBuilder.ContextTokenSubjectTokenType = contextTokenSubjectTokenType
		jobBuilder.ContextTokenChildScope = contextTokenChildScope
		jobBuilder.ContextTokenOutboundScope = contextTokenOutboundScope
	}
	setupLog.Info("worker images configured",
		"ai", aiWorkerImage,
		"general", generalWorkerImage,
		"sessionLoader", sessionLoaderImage,
	)
	jobBuilder.ControllerURL = controllerURL
	jobBuilder.EnableTelemetry = enableTracing
	jobBuilder.ClusterCapabilities = clusterCaps
	jobBuilder.AIWorkerCodeExecEnv = controller.AIWorkerCodeExecEnvFromProcess(os.Getenv)
	jobBuilder.AIWorkerCodeExecAllowedRuntimeClasses = splitCodeExecAllowlist(aiWorkerCodeExecAllowedRuntimeClasses)
	jobBuilder.AIWorkerCodeExecAllowedAppArmorProfiles = splitCodeExecAllowlist(aiWorkerCodeExecAllowedAppArmorProfiles)
	jobBuilder.EnforceTransactionCredentialAuth =
		contextTokenAuthzConfig.Mode == api.ContextTokenAuthorizationModeEnforce
	jobBuilder.TransactionCredentialReadScopes = append(
		[]string(nil),
		contextTokenAuthzConfig.SecretCredentialReadScopes()...,
	)
	jobBuilder.OutboundAccessTrustedGatewayServices = outboundAccessTrustedGatewayServices
	jobBuilder.OutboundAccessTrustedTokenEndpointServices = outboundAccessTrustedTokenEndpointServices
	jobBuilder.AllowPrivateToolEndpoints = connectorsAllowPrivateEndpoints
	if jobBuilder.ControllerURL == "" {
		ns := os.Getenv(workerenv.PodNamespace)
		if ns == "" {
			if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
				ns = strings.TrimSpace(string(data))
			}
		}
		if ns != "" {
			jobBuilder.ControllerURL = fmt.Sprintf("http://orka.%s.svc:%d", ns, apiPort)
			setupLog.Info("auto-discovered controller URL", "url", jobBuilder.ControllerURL)
		}
	}

	var runtimeAvailability api.ACPRuntimeAvailability
	runtimePoolReconciler := &controller.RuntimePoolReconciler{
		TeammateRuntimePools:    teammates.enabled,
		MaxConcurrentReconciles: runtimePoolMaxConcurrentReconciles,
		SubstrateRouter:         runtimePoolSubstrateRouter,
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		RuntimeNamespace:        acpRuntimeNamespace,
		WorkspaceCleanupOnly:    !workspaceProviderAPIEnabled,
	}
	providerProxyLabels, err := parseExactLabels(acpProviderProxyPodLabels)
	if err != nil {
		setupLog.Error(err, "unable to configure authenticated ACP provider proxy labels")
		os.Exit(1)
	}
	runtimePoolReconciler.ControllerNamespace = controlNamespace
	runtimePoolReconciler.ControllerAPIURL = jobBuilder.ControllerURL
	runtimePoolReconciler.ControllerAPIPort = int32(apiPort)
	runtimePoolReconciler.WorkspaceArtifactMaxBytes = publisherWorkspaceArtifactMaxBytes
	runtimePoolReconciler.NativeSessionMaxBytes = nativeSessionMaxBytes
	if acpPermissionTimeout != 0 {
		if err := acp.ValidatePermissionTimeout(acpPermissionTimeout); err != nil {
			setupLog.Error(err, "invalid --acp-permission-timeout")
			os.Exit(1)
		}
		runtimePoolReconciler.PermissionTimeout = acpPermissionTimeout
	}
	runtimePoolReconciler.AllowProviderTokenInSandbox = acpWorkspaceAllowProviderTokenInSandbox
	runtimePoolReconciler.ClusterDNS = acpRuntimePoolClusterDNS
	runtimePoolReconciler.ProviderProxy = controller.RuntimePoolProviderProxyConfig{
		BaseURL:         acpProviderProxyBaseURL,
		Namespace:       acpProviderProxyNamespace,
		PodLabels:       providerProxyLabels,
		BearerTokenFile: acpProviderProxyTokenFile,
	}
	runtimePoolReconciler.Epochs = controllerEpochManager
	runtimePoolReconciler.ControlStore = kubeControlStore
	runtimePoolReconciler.EnablePDB = true
	runtimePoolReconciler.EnableTelemetry = enableTracing
	runtimePoolReconciler.TelemetryCollectorEgress = runtimeTelemetryCollectorEgress
	runtimePoolReconciler.E2EPromptWriteAmbiguityMarker = acpE2EPromptWriteAmbiguityMarker
	runtimePoolReconciler.ToolboxPolicy = acpToolboxPolicy
	runtimePoolReconciler.Scheduling = acpRuntimeScheduling
	runtimePoolReconciler.ClusterCapabilities = clusterCaps

	runtimePoolReconciler.AllowedImages = controller.ACPRuntimeImages{
		Codex: acpCodexRuntimeImage, Claude: acpClaudeRuntimeImage, Copilot: acpCopilotRuntimeImage,
		Opencode: acpOpencodeRuntimeImage,
	}
	runtimeAvailability = configuredACPRuntimeAvailability(
		runtimePoolReconciler.AllowedImages, runtimePoolReconciler.ProviderProxy,
	)
	if err := runtimePoolReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RuntimePool")
		os.Exit(1)
	}

	if acpRuntimePoolMaxResidentSessions < 1 || acpRuntimePoolMaxResidentSessions > 1000 ||
		acpRuntimePoolMaxRunningPrompts < 1 || acpRuntimePoolMaxRunningPrompts > acpRuntimePoolMaxResidentSessions {
		setupLog.Error(nil, "invalid RuntimePool capacity: prompts must be between 1 and resident sessions, which must be between 1 and 1000",
			"maxRunningPrompts", acpRuntimePoolMaxRunningPrompts, "maxResidentSessions", acpRuntimePoolMaxResidentSessions)
		os.Exit(1)
	}
	if acpDispatchMaxConcurrentTasks < 1 || acpDispatchMaxConcurrentTasks > 1000 {
		setupLog.Error(nil, "invalid --acp-dispatch-max-concurrent-tasks: must be between 1 and 1000",
			"maxConcurrentTasks", acpDispatchMaxConcurrentTasks)
		os.Exit(1)
	}
	taskReconciler := &controller.TaskReconciler{
		Publisher: publisherClient,

		MonitorStore: appStorage,
		ACPRuntimePoolCapacity: corev1alpha1.RuntimePoolCapacitySpec{
			MaxRunningPrompts:   int32(acpRuntimePoolMaxRunningPrompts),
			MaxResidentSessions: int32(acpRuntimePoolMaxResidentSessions),
		},
		Client:                       mgr.GetClient(),
		APIReader:                    mgr.GetAPIReader(),
		Scheme:                       mgr.GetScheme(),
		JobBuilder:                   jobBuilder,
		TaskProvenanceProtected:      taskProvenanceProtected,
		GatewayService:               gatewayService,
		SessionManager:               sessionManager,
		WebhookNotifier:              webhookNotifier,
		WebhookDeliveryWorkers:       taskWebhookDeliveryWorkers,
		MaxConcurrentReconciles:      taskMaxConcurrentReconciles,
		KubeClient:                   kubeClient,
		ResultStore:                  appStorage,
		PlanStore:                    appStorage,
		MessageStore:                 appStorage,
		ArtifactStore:                appStorage,
		ExecutionEventStore:          appStorage,
		DurableControlStore:          kubeControlStore,
		AgentExecutionSnapshots:      agentExecutionSnapshotStore,
		RepositoryValidationBindings: appStorage,
		MCPRegistry:                  acpMCPRegistry,
		Mode:                         mode,
		ACPArtifactRetirer:           artifactRetentionWiring.taskCleanup,
		ACPPublicationReclaimer:      workspacePublicationReclaimer(publisherClient),
		ControllerEpochManager:       controllerEpochManager,
		ControllerNamespace:          controlNamespace,
		ACPAdmissionGate:             acpAdmissionGate,
		ACPRuntimeImages: controller.ACPRuntimeImages{
			Codex: acpCodexRuntimeImage, Claude: acpClaudeRuntimeImage, Copilot: acpCopilotRuntimeImage,
			Opencode: acpOpencodeRuntimeImage,
		},
		ACPRuntimeNamespace:         acpRuntimeNamespace,
		ACPToolboxPolicy:            acpToolboxPolicy,
		Identity:                    agentIdentityConfig,
		OutboundAccessResolver:      outboundAccessResolver,
		BrokeredTransactionExchange: brokeredTransactionExchange,

		EnforceNamespaceIsolation:     enforceNamespaceIsolation,
		ProviderUseAuthorization:      providerUseAuthorizationEnabled,
		ACPProviderProxyEntraIdentity: strings.TrimSpace(acpProviderProxyEntraIdentity),
		MaxTasksPerNamespace:          maxTasksPerNamespaceValue,
		WorkspaceProviderAPIEnabled:   workspaceProviderAPIEnabled,
		WorkspaceSettlementProtected:  taskProvenanceProtected,
		ACPWorkspaceDispatchEnabled:   acpWorkspaceDispatchEnabled,

		ACPWorkspaceDefaultSuspendAfterDetach: acpWorkspaceDefaultSuspendAfterDetach,
		WorkspaceCredentialFingerprintKey:     workspaceCredentialFingerprintKey,
		ArtifactCapabilitySecret:              artifactCapabilitySecret,

		AIWorkerServiceAccountName:        aiWorkerServiceAccountName,
		VendorWorkerServiceAccountName:    vendorWorkerServiceAccountName,
		ContainerWorkerServiceAccountName: containerWorkerServiceAccountName,
		AIWorkerClusterRoleName:           aiWorkerClusterRoleName,
		VendorWorkerClusterRoleName:       vendorWorkerClusterRoleName,
		ContainerWorkerClusterRoleName:    containerWorkerClusterRoleName,
		WorkerRoleBindingNamePrefix:       workerRoleBindingNamePrefix,
		EnforceTransactionCredentialAuth:  contextTokenAuthzConfig.Mode == api.ContextTokenAuthorizationModeEnforce,
		TransactionCredentialReadScopes: append(
			[]string(nil),
			contextTokenAuthzConfig.SecretCredentialReadScopes()...,
		),
		OutboundAccessTrust: outboundAccessTrust,
	}
	var privateTurns *controller.ACPTeammateTurns
	teammateKind := corev1alpha1.GroupVersion.WithKind("Teammate")
	_, mappingErr := mgr.GetRESTMapper().RESTMapping(teammateKind.GroupKind(), teammateKind.Version)
	if mappingErr != nil && (teammates.enabled || !meta.IsNoMatchError(mappingErr)) {
		setupLog.Error(mappingErr, "unable to discover the Teammate API")
		os.Exit(1)
	}
	if mappingErr == nil {
		hooks, err := controller.NewTeammateHooks(controller.TeammateHookOptions{
			Tasks: taskReconciler, Inbox: appStorage, Owners: teammateOwners, ProviderProxy: runtimePoolReconciler.ProviderProxy,
		})
		if err != nil {
			setupLog.Error(err, "unable to configure Teammate lifecycle")
			os.Exit(1)
		}
		privateTurns, err = controller.NewACPTeammateTurns(controller.ACPTeammateTurnDependencies{
			Enabled: teammates.enabled, Store: appStorage, Epochs: controllerEpochManager, Reader: mgr.GetAPIReader(), ReviewAccess: teammate.NewEligibilityAccessReview(kubeClient), Owners: teammateOwners,
		})
		if err != nil {
			setupLog.Error(err, "unable to configure private Teammate turns")
			os.Exit(1)
		}
		if err := (&controller.TeammateReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Inbox: appStorage, Epochs: controllerEpochManager, Hooks: hooks, Enabled: teammates.enabled, WatchNamespace: watchNamespace,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to register Teammate controller")
			os.Exit(1)
		}
	}
	taskReconciler.TeammateTurns = privateTurns
	if err := taskReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Task")
		os.Exit(1)
	}
	if err := (&controller.TaskWaitReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ExecutionEvents: appStorage,
		TaskProvenanceProtected: taskProvenanceProtected,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TaskWait")
		os.Exit(1)
	}

	agentOutboxProjector := &controller.ACPOutboxProjector{
		Client: mgr.GetClient(), Store: kubeControlStore, Epochs: controllerEpochManager, WorkerID: controllerHolderID + "-outbox",
	}
	if err := mgr.Add(agentOutboxProjector); err != nil {
		setupLog.Error(err, "unable to add agent outbox projector")
		os.Exit(1)
	}
	var branchRebaser controller.RepositoryMonitorBranchRebaser
	if publisherClient != nil {
		branchRebaser = publisherClient
	}
	monitorReconciler := &controller.RepositoryMonitorReconciler{
		Client:                    mgr.GetClient(),
		APIReader:                 mgr.GetAPIReader(),
		Scheme:                    mgr.GetScheme(),
		Store:                     appStorage,
		ResultStore:               appStorage,
		ArtifactStore:             appStorage,
		DurableControlStore:       kubeControlStore,
		SessionDeleter:            sessionManager,
		SessionCleanupCompletions: appStorage,
		SessionIdentity:           taskReconciler,
		ControllerEpochManager:    controllerEpochManager,
		EnforceNamespaceIsolation: enforceNamespaceIsolation,
		BranchRebaser:             branchRebaser,
		CommentAssetBaseURL:       repositoryMonitorCommentAssetBaseURL,
	}
	sessionCleanupDispatcher.TeammateTurns = privateTurns
	acpDispatcher := &controller.ACPDispatcher{
		GatewayService:                    gatewayService,
		TeammateTurns:                     privateTurns,
		MonitorPullRequestHead:            monitorReconciler.ReadPullRequestHead,
		ACPProviderProxyEntraIdentity:     strings.TrimSpace(acpProviderProxyEntraIdentity),
		WorkspaceCredentialFingerprintKey: workspaceCredentialFingerprintKey,

		Identity:        agentIdentityConfig,
		SubstrateRouter: runtimePoolSubstrateRouter,
		Client:          mgr.GetClient(), APIReader: mgr.GetAPIReader(), Store: kubeControlStore, ResultStore: appStorage,
		Informers:  mgr.GetCache(),
		EventStore: appStorage, Snapshots: agentExecutionSnapshotStore,
		Epochs: controllerEpochManager, Sessions: acpSessionContinuity,
		Publisher: publisherClient, ArtifactCapabilitySecret: artifactCapabilitySecret,
		ArtifactReservations: artifactRetentionWiring.collector,
		AdmissionGate:        acpAdmissionGate,
		IdlePoolTTL:          acpIdlePoolTTL,
		MaxConcurrent:        acpDispatchMaxConcurrentTasks,
		MCPRegistry:          acpMCPRegistry,
		PromptLeases:         acpPromptLeases,
		LiveEvents:           liveEvents,
		ACPRuntimeImages: controller.ACPRuntimeImages{
			Codex: acpCodexRuntimeImage, Claude: acpClaudeRuntimeImage, Copilot: acpCopilotRuntimeImage,
			Opencode: acpOpencodeRuntimeImage,
		},
	}
	if err := mgr.Add(acpDispatcher); err != nil {
		setupLog.Error(err, "unable to add ACP dispatcher")
		os.Exit(1)
	}
	if strings.TrimSpace(acpUpgradeDrainOptions.MarkerNamespace) == "" {
		acpUpgradeDrainOptions.MarkerNamespace = controlNamespace
	}
	upgradeDrain := controller.NewACPUpgradeDrainCoordinator(
		mgr.GetClient(), mgr.GetAPIReader(), controllerEpochManager, kubeControlStore,
		&controller.KubernetesACPUpgradeDrainBarrierObserver{Reader: mgr.GetAPIReader(), Outbox: appStorage},
		acpAdmissionGate, acpUpgradeDrainOptions,
	)

	upgradeDrain.ControllerNamespace = controlNamespace
	upgradeDrain.SubstrateRouter = runtimePoolSubstrateRouter
	if err := mgr.Add(upgradeDrain); err != nil {
		setupLog.Error(err, "unable to add ACP planned-upgrade drain coordinator")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("acp-upgrade-drain", upgradeDrain.ReadyzChecker()); err != nil {
		setupLog.Error(err, "unable to add ACP planned-upgrade readiness check")
		os.Exit(1)
	}

	if err := (&controller.OutboundAccessPolicyReconciler{
		Client:                     mgr.GetClient(),
		APIReader:                  mgr.GetAPIReader(),
		ReservedServiceAccount:     controllerServiceAccount,
		Scheme:                     mgr.GetScheme(),
		Trust:                      outboundAccessTrust,
		AIWorkerServiceAccountName: aiWorkerServiceAccountName,
		MaxDelegationAge:           agentIdentityMaxDelegationAge,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OutboundAccessPolicy")
		os.Exit(1)
	}

	{
		if err := (&controller.ConnectorProviderReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			KnownBuiltinTool: func(name string) bool {
				return slices.Contains(tools.KnownBuiltInToolNames(), name)
			},
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ConnectorProvider")
			os.Exit(1)
		}
	}
	connectionReconciler := &controller.ConnectionReconciler{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		Scheme:      mgr.GetScheme(),
		Credentials: appStorage,
		Consents:    appStorage,
	}
	connectionReconciler.Revoker = connectorOAuthClient
	if err := connectionReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Connection")
		os.Exit(1)
	}

	if err := (&controller.ToolReconciler{
		SubstrateMCPToolsEnabled: substrateMCPToolsEnabled,
		SubstrateConfig:          substrateConfig,
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),

		EnforceNamespaceIsolation:      enforceNamespaceIsolation,
		WorkspaceProviderAPIEnabled:    workspaceProviderAPIEnabled,
		OutboundAccessTrust:            outboundAccessTrust,
		AllowPrivateConnectorEndpoints: connectorsAllowPrivateEndpoints,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Tool")
		os.Exit(1)
	}

	if err := (&controller.SubstrateActorPoolReconciler{
		SubstrateMCPToolsEnabled: substrateMCPToolsEnabled,
		SubstrateConfig:          substrateConfig,
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SubstrateActorPool")
		os.Exit(1)
	}

	registerWorkspaceCoreControllers := workspaceProviderAPIEnabled
	if !workspaceProviderAPIEnabled {
		workspaceAPIsInstalled, err := workspaceCleanupAPIsInstalled(mgr.GetRESTMapper())
		if err != nil {
			setupLog.Error(err, "unable to discover workspace cleanup APIs")
			os.Exit(1)
		}
		registerWorkspaceCoreControllers = workspaceAPIsInstalled
		if !workspaceAPIsInstalled {
			setupLog.Info("workspace CRDs are not installed; skipping cleanup-only workspace controllers")
		}
		if workspaceAPIsInstalled && !taskProvenanceProtected {
			setupLog.Info("Task provenance admission is disabled; class-backed Task settlement runs non-destructively and workspaces require explicit deletion")
		}
	}
	if registerWorkspaceCoreControllers {
		if err := (&controller.ExecutionWorkspaceProviderReconciler{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			RESTMapper:  mgr.GetRESTMapper(),
			CleanupOnly: !workspaceProviderAPIEnabled,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceProviderCore")
			os.Exit(1)
		}
		if err := (&controller.ExecutionWorkspaceReconciler{
			Client:                  mgr.GetClient(),
			APIReader:               mgr.GetAPIReader(),
			RESTMapper:              mgr.GetRESTMapper(),
			AdmissionLeaseNamespace: currentPodNamespace(),
			CleanupOnly:             !workspaceProviderAPIEnabled,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceCore")
			os.Exit(1)
		}
		if err := (&controller.ExecutionWorkspaceClassReconciler{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			RESTMapper:  mgr.GetRESTMapper(),
			CleanupOnly: !workspaceProviderAPIEnabled,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceClassCore")
			os.Exit(1)
		}
	}
	if registerWorkspaceCoreControllers {
		checkpointAPIInstalled, err := workspaceCheckpointAPIInstalled(mgr.GetRESTMapper())
		if err != nil {
			setupLog.Error(err, "unable to discover workspace checkpoint API")
			os.Exit(1)
		}
		if checkpointAPIInstalled {
			if err := (&controller.WorkspaceCheckpointRoutingReconciler{
				Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), CleanupOnly: !workspaceProviderAPIEnabled,
			}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "WorkspaceCheckpointRouting")
				os.Exit(1)
			}
		} else {
			setupLog.Info("workspace checkpoint CRD is not installed; skipping checkpoint routing controller")
		}
		if err := (&controller.WorkspaceRuntimePoolReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "WorkspaceRuntimePool")
			os.Exit(1)
		}
		if err := (&controller.ACPWorkspaceRetentionReconciler{
			Client:              mgr.GetClient(),
			APIReader:           mgr.GetAPIReader(),
			DurableControlStore: kubeControlStore,
			Recorder:            mgr.GetEventRecorder("acp-workspace-retention"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ACPWorkspaceRetention")
			os.Exit(1)
		}
	}

	if agentHostsEnabled {
		controllerLabels, err := parseExactLabels(agentHostControllerPodLabels)
		if err != nil {
			setupLog.Error(fmt.Errorf("--agent-host-controller-pod-labels: %w", err), "invalid agent host configuration")
			os.Exit(1)
		}
		if err := (&controller.AgentHostReconciler{
			Client:              mgr.GetClient(),
			APIReader:           mgr.GetAPIReader(),
			Scheme:              mgr.GetScheme(),
			HostNamespace:       strings.TrimSpace(agentHostNamespace),
			AgentImage:          strings.TrimSpace(agentHostAgentImage),
			ClusterCapabilities: clusterCaps,
			Controller: agenthost.ControllerPeer{
				Namespace: currentPodNamespace(),
				PodLabels: controllerLabels,
			},
			IdleStatus:      agenthost.HTTPStatusReader{},
			HostCredentials: hostCredentials,
			GitHubAccounts:  agenthost.GitHubAccounts{},
			Membership:      agentHostMembership(githubSignIn),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AgentHost")
			os.Exit(1)
		}
		if hostCredentials != nil {
			if err := (&controller.AgentHostProvisioner{
				Client:          mgr.GetClient(),
				HostCredentials: hostCredentials,
				GitHubAccounts:  agenthost.GitHubAccounts{},
				Recorder:        mgr.GetEventRecorder("agenthost-provisioner"),
			}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "AgentHostProvisioner")
				os.Exit(1)
			}
		}
	}

	if err := (&controller.AgentReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Mode:          mode,
		ToolboxPolicy: acpToolboxPolicy,
		Identity:      agentIdentityConfig,
		APIReader:     mgr.GetAPIReader(),
		IdentityVerifier: func() controller.AgentIdentityVerifier {
			if agentIdentitySource == nil {
				return nil
			}
			return agentIdentitySource
		}(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Agent")
		os.Exit(1)
	}

	if err := (&controller.AgentRuntimeReconciler{
		Client:                 mgr.GetClient(),
		APIReader:              mgr.GetAPIReader(),
		Scheme:                 mgr.GetScheme(),
		MCPRegistry:            acpMCPRegistry,
		ControllerEpochManager: controllerEpochManager,
		ControlStore:           kubeControlStore,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentRuntime")
		os.Exit(1)
	}

	if gatewayEnabled {
		if err := (&controller.GatewayClassReconciler{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "GatewayClass")
			os.Exit(1)
		}
		if err := (&controller.GatewayReconciler{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Gateway")
			os.Exit(1)
		}
		if err := (&controller.GatewayBindingReconciler{
			GatewayService: gatewayService,
			Client:         mgr.GetClient(), Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "GatewayBinding")
			os.Exit(1)
		}
	}

	if err := (&controller.ProviderReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Identities: providerIdentityVerifier,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Provider")
		os.Exit(1)
	}

	if err := (&controller.SkillReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Skill")
		os.Exit(1)
	}

	if err := (&controller.RepositoryScanReconciler{
		Client:                        mgr.GetClient(),
		APIReader:                     mgr.GetAPIReader(),
		Scheme:                        mgr.GetScheme(),
		SecurityStore:                 appStorage,
		ArtifactStore:                 appStorage,
		ResultStore:                   appStorage,
		ACPDispatchMaxConcurrentTasks: acpDispatchMaxConcurrentTasks,
		PublicationStore:              kubeControlStore,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RepositoryScan")
		os.Exit(1)
	}

	if err := monitorReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RepositoryMonitor")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if managerAdmissionEnabled {
		if err := mgr.AddReadyzCheck("webhook", webhookReadyChecker(webhookCertsReady, certificateSyncer.ReadyChecker(webhookServer.StartedChecker()))); err != nil {
			setupLog.Error(err, "unable to set up webhook ready check")
			os.Exit(1)
		}
	}
	tools.RegisterProxyPRTools(mgr.GetClient())

	var publisherControllerEpochs api.ControllerEpochFenceSource
	var connectorToolEffects store.ExternalEffectStore
	if kubeControlStore != nil {
		publisherControllerEpochs = api.NewControllerEpochStoreFenceSource(kubeControlStore)
		connectorToolEffects = kubeControlStore
	}
	parsedOIDCScopes, err := api.ParseOIDCScopes(oidcScopes)
	if err != nil {
		setupLog.Error(err, "invalid --oidc-scopes")
		os.Exit(1)
	}
	oidcConfig := api.OIDCConfig{
		PersonalSignInClaim: teammates.claim, PersonalSignInValue: teammates.value,
		Issuer:          oidcIssuer,
		Audience:        oidcAudience,
		JWKSURL:         oidcJWKSURL,
		AllowedSubjects: splitCommaList(oidcAllowedSubjects),
		Namespace:       oidcNamespace,
		Scopes:          parsedOIDCScopes,
	}
	canonicalMCPResourceURL, err := api.ParseMCPResourceURL(mcpResourceURL)
	if err != nil {
		setupLog.Error(err, "invalid --mcp-resource-url")
		os.Exit(1)
	}
	mcpConfig := api.MCPServerConfig{Enabled: mcpServerEnabled, MaxConcurrent: mcpMaxConcurrent, ResourceURL: canonicalMCPResourceURL}
	if err := mcpConfig.ValidateOAuth(oidcConfig); err != nil {
		setupLog.Error(err, "invalid MCP configuration")
		os.Exit(1)
	}
	var ahpHost *ahphost.Host
	if ahpAPIEnabled {
		if err := validateAHPSignIn(oidcConfig); err != nil {
			setupLog.Error(err, "invalid AHP configuration")
			os.Exit(1)
		}
		if err := validateAHPProvenance(taskProvenanceProtected); err != nil {
			setupLog.Error(err, "invalid AHP configuration")
			os.Exit(1)
		}
		if err := validateAHPWorkspaceClass(ahpBackendConfig.WorkspaceClass, workspaceProviderAPIEnabled, acpWorkspaceDispatchEnabled); err != nil {
			setupLog.Error(err, "invalid AHP configuration")
			os.Exit(1)
		}
		if err := validateAHPWorkspace(ahpBackendConfig, watchNamespace, controlNamespace, acpRuntimeNamespace); err != nil {
			setupLog.Error(err, "invalid AHP workspace configuration")
			os.Exit(1)
		}
		ahpHost, err = newAHPHost(appStorage, ahpTokenMaxTTL, api.AHPTokenOwnerCheck(oidcConfig))
		if err != nil {
			setupLog.Error(err, "unable to set up the AHP host")
			os.Exit(1)
		}
		if err := mgr.Add(ahpHost); err != nil {
			setupLog.Error(err, "unable to add the AHP host")
			os.Exit(1)
		}
	}
	teammateAPI := api.TeammateAPIConfig{Enabled: teammates.enabled, Store: appStorage, OwnerEnrolled: teammateOwners.IsEnrolled}
	apiServer := api.NewServer(mgr.GetClient(), sessionManager, api.ServerConfig{
		TeammateEvidenceCallers:     evidenceCallers,
		Teammates:                   teammateAPI,
		TeammateTurns:               teammateAPI.TurnVerifier(mgr.GetAPIReader()),
		TeammateIdentities:          api.NewTeammateIdentityGuard(mgr.GetAPIReader(), watchNamespace),
		SubstrateMCPProxy:           api.SubstrateMCPProxyConfig{Router: substrateMCPRouter},
		Port:                        apiPort,
		NativeSessionMaxBytes:       nativeSessionMaxBytes,
		WatchNamespace:              watchNamespace,
		ExecutionMode:               mode,
		EnforceNamespaceIsolation:   enforceNamespaceIsolation,
		NamespaceIsolationObservers: namespaceIsolationObservers,
		NamespaceIsolationObserverAuditLog: agentIdentityAuditLogger(opts).WithName(
			"namespace-isolation-observer-audit"),
		OIDC:                      oidcConfig,
		ContextTokens:             contextTokenConfig,
		ContextTokenAuthorization: contextTokenAuthzConfig,
		ResultStore:               appStorage,
		SessionStore:              appStorage,
		PlanStore:                 appStorage,
		MessageStore:              appStorage,
		ArtifactStore:             appStorage,
		ArtifactReservations:      artifactRetentionWiring.runtimeReservations,
		AgentExecutionSnapshots:   agentExecutionSnapshotStore,
		ExternalEffects:           kubeControlStore,
		MemoryStore:               appStorage,
		MemoryProposalStore:       appStorage,
		MemoryConsolidationStore:  appStorage,
		SecurityStore:             appStorage,
		RepositoryMonitorStore:    appStorage,
		ExecutionEventStore:       appStorage,
		LiveEvents:                liveEvents,
		GatewayEventStore:         appStorage,
		GatewayDeliveryStore:      appStorage,
		GatewayService:            gatewayService,
		HealthChecker:             appStorage,
		Clientset:                 kubeClient,
		APIReader:                 mgr.GetAPIReader(),
		ControllerEpochs:          publisherControllerEpochs,
		TaskProvenanceProtected:   taskProvenanceProtected,
		E2EPromptFaultEnabled:     strings.TrimSpace(acpE2EPromptWriteAmbiguityMarker) != "",
		Connectors:                connectorConfig,
		GitHubSignIn:              githubSignIn,
		AHP:                       ahpHost,
		AHPBackend:                ahpBackendFor(ahpHost, ahpBackendConfig),
		RESTConfig:                mgr.GetConfig(),
		ConnectorTools: api.ConnectorToolExecutionConfig{
			Enabled:                          connectorsEnabled,
			OutboundAccess:                   outboundAccessResolver,
			KubeClient:                       kubeClient,
			TransactionExchange:              brokeredTransactionExchange,
			EnforceTransactionCredentialAuth: contextTokenAuthzConfig.Mode == api.ContextTokenAuthorizationModeEnforce,
			TransactionCredentialReadScopes:  contextTokenAuthzConfig.SecretCredentialReadScopes(),
			ExternalEffects:                  connectorToolEffects,
			ControllerEpochs:                 publisherControllerEpochs,
		},
		DashboardEnabled:         dashboardEnabled,
		AgentUseAuthorization:    agentUseAuthorizationEnabled,
		ProviderUseAuthorization: providerUseAuthorizationEnabled,
		OperatorAccess:           api.OperatorAccessConfig{Enabled: operatorWorkspaceAccessEnabled},
		MCP:                      mcpConfig,
		TaskWebhookKeys:          taskWebhookKeys,
		AgentIdentityAudit:       agentIdentityAuditBuffer,
		ClusterCapabilities:      clusterCaps,
		Chat: api.ChatConfig{
			LinkedAccounts:         chatLinkedAccounts,
			ConnectorsEnabled:      connectorsEnabled,
			Enabled:                chatEnabled,
			Provider:               chatProvider,
			Model:                  chatModel,
			MaxIterations:          chatMaxIterations,
			MaxDuration:            chatMaxDuration,
			ToolTimeout:            chatToolTimeout,
			MaxConcurrent:          chatMaxConcurrent,
			MaxTasksPerTurn:        chatMaxTasksPerTurn,
			MaxSessionSize:         chatMaxSessionSize,
			MaxPrematureEndRetries: chatMaxPrematureEndRetries,
			RuntimeAvailability:    runtimeAvailability,
			ProviderIdentities:     providerIdentityTokens,
		},
		WorkspaceCredentialFingerprintKey: workspaceCredentialFingerprintKey,
	})
	var brokerInbox controller.TeammateBrokerInbox
	var brokerMonitors controller.TeammateBrokerMonitorReader
	if teammates.enabled {
		brokerInbox = appStorage
		brokerMonitors = appStorage
	}
	mcpBroker, err := controller.NewProductionACPMCPBroker(controller.ACPMCPBrokerDependencies{
		TeammateInbox: brokerInbox, TeammateMonitors: brokerMonitors,
		TaskProvenanceProtected: taskProvenanceProtected,
		GatewayService:          gatewayService,
		SubstrateMCPRouter:      substrateMCPRouter,
		Reader:                  mgr.GetAPIReader(), Epochs: controllerEpochManager, ControlStore: kubeControlStore,
		AgentExecutionSnapshots: agentExecutionSnapshotStore,
		ExecutionEvents:         appStorage,
		PromptLeases:            acpPromptLeases,
		ValidationRefusals:      appStorage,
		KubeClient:              kubeClient, Registry: acpMCPRegistry,
		OutboundAccess: outboundAccessResolver, TransactionExchange: brokeredTransactionExchange,
		Connections:                      outboundAccessResolver.Connections,
		ConnectorReadScopes:              append([]string(nil), contextTokenAuthzConfig.ConnectorReadScopes...),
		EnforceTransactionCredentialAuth: contextTokenAuthzConfig.Mode == api.ContextTokenAuthorizationModeEnforce,
		TransactionCredentialReadScopes:  contextTokenAuthzConfig.SecretCredentialReadScopes(),
		ContextFactory: func(ctx context.Context, request harnessv2.MCPBrokerCallRequest) (*tools.ToolContext, error) {
			task, ok := controller.ACPMCPAuthenticatedTaskFromContext(ctx)
			if !ok || task.Namespace != request.Namespace || task.UID != string(request.Metadata.TaskUID) {
				return nil, fmt.Errorf("authenticated ACP MCP task context is unavailable")
			}
			dataGuard, ok := controller.ACPMCPTaskDataGuardFromContext(ctx)
			if !ok {
				return nil, fmt.Errorf("authenticated ACP MCP prompt data guard is unavailable")
			}
			var gatewayReplySender tools.GatewayReplySender
			if request.Call.ToolName == "reply_in_conversation" {
				gatewayReplySender = api.NewBrokeredGatewayReplySender(mgr.GetAPIReader(), gatewayService,
					crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, dataGuard)
			}
			return &tools.ToolContext{
				Client: mgr.GetClient(), PolicyReader: mgr.GetAPIReader(), KubeClient: kubeClient, Namespace: request.Namespace,
				SessionID: string(request.Authorization.RuntimeSessionUID), TaskID: task.Name,
				SealTaskCreate: controller.ACPChildTaskSealer(mgr.GetAPIReader(), task.Namespace, task.Name, task.UID),
				TaskUID:        task.UID, ParentTaskID: task.ParentTaskID, AgentName: task.AgentName, AgentUID: task.AgentUID,
				OperationID: string(request.Metadata.OperationID), ExternalEffects: kubeControlStore,
				ExecutionEvents: appStorage,
				Tenant:          request.Namespace, WatchNamespace: watchNamespace,
				EnforceNamespaceIsolation: enforceNamespaceIsolation, Brokered: true,
				TaskProvenanceProtected:      taskProvenanceProtected,
				RepositoryValidationBindings: appStorage,
				ResultStore:                  appStorage, SessionDeleter: sessionManager,
				MessageStore: api.NewTaskMessageStore(mgr.GetAPIReader(), appStorage,
					crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, taskProvenanceProtected, dataGuard),
				GatewayReplySender: gatewayReplySender,
				DashboardEnabled:   dashboardEnabled,
				MemoryReader:       appStorage, MemoryRecallRecorder: appStorage,
				MemoryProposalWriter: api.NewTaskMemoryProposalWriter(mgr.GetAPIReader(), appStorage,
					crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, dataGuard),
				TranscriptSearcher: api.NewTaskTranscriptSearcher(mgr.GetAPIReader(), appStorage, appStorage,
					crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, taskProvenanceProtected, dataGuard),
			}, nil
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to construct ACP MCP broker")
		os.Exit(1)
	}
	if err := apiServer.RegisterACPMCPBroker(mcpBroker); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker")
		os.Exit(1)
	}

	if err := mgr.Add(apiServer); err != nil {
		setupLog.Error(err, "unable to add API server")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := controller.ValidateExternalWorkspaceUpgrade(processCtx, mgr.GetAPIReader()); err != nil {
		setupLog.Error(err, "workspace upgrade preflight rejected startup")
		os.Exit(1)
	}
	if err := mgr.Start(processCtx); err != nil {
		stopProcess()
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func newBrokeredDelegateTaskSubjectTokenResolver(
	reader crclient.Reader,
	serviceAccountTokenFile string,
) tools.DelegateTaskSubjectTokenResolver {
	return func(ctx context.Context, parentTask *corev1alpha1.Task, tokenSource string) (string, error) {
		switch tokenSource {
		case contexttoken.TTSTokenSourceServiceAccount:
			return workerenv.ReadTokenFile(serviceAccountTokenFile, "controller service account token")
		case contexttoken.TTSTokenSourceIncoming:
			if reader == nil {
				return "", fmt.Errorf("kubernetes reader is required for incoming brokered transaction tokens")
			}
			if parentTask == nil || parentTask.UID == "" {
				return "", fmt.Errorf("authenticated parent Task identity is required for incoming brokered transaction tokens")
			}
			secretName := strings.TrimSpace(parentTask.Annotations[labels.AnnotationTransactionTokenSecret])
			if secretName == "" {
				return "", fmt.Errorf("authenticated parent Task does not reference an incoming transaction-token Secret")
			}
			secret := &corev1.Secret{}
			if err := reader.Get(ctx, crclient.ObjectKey{Name: secretName, Namespace: parentTask.Namespace}, secret); err != nil {
				return "", fmt.Errorf("read authenticated parent transaction-token Secret: %w", err)
			}
			if !secretOwnedByTask(secret, parentTask) {
				return "", fmt.Errorf("authenticated parent transaction-token Secret is not owned by the parent Task")
			}
			token := strings.TrimSpace(string(secret.Data["token"]))
			if token == "" {
				return "", fmt.Errorf("authenticated parent transaction-token Secret token is missing or empty")
			}
			return token, nil
		case contexttoken.TTSTokenSourceNone:
			return "", fmt.Errorf("context token TTS token source %q does not provide a subject token", tokenSource)
		default:
			return "", fmt.Errorf("unsupported context token TTS token source %q", tokenSource)
		}
	}
}

func secretOwnedByTask(secret *corev1.Secret, task *corev1alpha1.Task) bool {
	if secret == nil || task == nil || task.UID == "" || secret.Namespace != task.Namespace {
		return false
	}
	for _, owner := range secret.OwnerReferences {
		if owner.APIVersion == corev1alpha1.GroupVersion.String() && owner.Kind == taskResourceKind &&
			owner.Name == task.Name && owner.UID == task.UID {
			return true
		}
	}
	return false
}

func workspacePublicationReclaimer(publisherClient *publisherservice.Client) controller.ACPPublicationReclaimer {
	if publisherClient == nil {
		return nil
	}
	return publisherClient
}

func workspacePublisherClientFromEnv(
	ctx context.Context, retry startupRetry,
) (*publisherservice.Client, []byte, int64, error) {
	artifactSecretPath := strings.TrimSpace(os.Getenv("ORKA_ACP_ARTIFACT_CAPABILITY_SECRET_FILE"))
	var artifactSecret []byte
	if artifactSecretPath != "" {
		value, err := os.ReadFile(artifactSecretPath)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("read ACP artifact capability secret: %w", err)
		}
		artifactSecret = []byte(strings.TrimSpace(string(value)))
	}
	baseURL := strings.TrimSpace(os.Getenv("ORKA_WORKSPACE_PUBLISHER_URL"))
	if baseURL == "" {
		return nil, artifactSecret, artifactcap.DefaultWorkspaceArtifactMaxBytes, nil
	}
	bearerPath := strings.TrimSpace(os.Getenv("ORKA_WORKSPACE_PUBLISHER_CONTROLLER_TOKEN_FILE"))
	capabilityPath := strings.TrimSpace(os.Getenv("ORKA_WORKSPACE_PUBLISHER_CAPABILITY_SECRET_FILE"))
	if bearerPath == "" || capabilityPath == "" {
		return nil, nil, 0, fmt.Errorf("Workspace/Publisher auth file paths are required")
	}
	bearer, err := os.ReadFile(bearerPath)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read Workspace/Publisher controller token: %w", err)
	}
	capability, err := os.ReadFile(capabilityPath)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read Workspace/Publisher capability secret: %w", err)
	}
	client, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: baseURL, BearerToken: []byte(strings.TrimSpace(string(bearer))),
		CapabilitySecret: []byte(strings.TrimSpace(string(capability))),
	})
	if err != nil {
		return nil, nil, 0, err
	}
	retry = retry.forPublisher()
	probe := publisherProbe{window: publisherInitialWindow, initialDelay: retry.initialDelay}
	retry.afterTransient = probe.nextDelay
	capabilities, err := retryStartupStep(ctx, retry, "Workspace/Publisher", isTransientPublisherError,
		func() (publisherservice.CapabilitiesResponse, error) {
			readCtx, cancel := context.WithTimeout(ctx, retry.publisherReadTimeout(probe.window))
			defer cancel()
			return client.Capabilities(readCtx)
		})
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read Workspace/Publisher capabilities: %w", err)
	}
	if capabilities.Protocol != publisherservice.ProtocolVersion {
		return nil, nil, 0, fmt.Errorf("Workspace/Publisher protocol %q is incompatible", capabilities.Protocol)
	}
	maxArtifactBytes := capabilities.Limits.MaxWorkspaceArtifactBytes
	if maxArtifactBytes <= 0 || maxArtifactBytes == math.MaxInt64 {
		return nil, nil, 0, fmt.Errorf("Workspace/Publisher max workspace artifact bytes must be positive and less than %d", int64(math.MaxInt64))
	}
	return client, artifactSecret, maxArtifactBytes, nil
}

func envLookupDefault(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func envDurationDefault(name string, fallback time.Duration) time.Duration {
	value, err := envutil.Duration(name, fallback)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func resolveACPToolboxPolicy(
	enabled bool,
	allowedRegistries, imagePullSecrets, nodeSelector, mountMethod string,
) (controller.ACPToolboxPolicy, error) {
	method, err := controller.ParseACPToolboxMountMethod(mountMethod)
	if err != nil {
		return controller.ACPToolboxPolicy{}, err
	}
	policy := controller.ACPToolboxPolicy{
		Enabled:           enabled,
		AllowedRegistries: splitCommaList(allowedRegistries),
		ImagePullSecrets:  splitCommaList(imagePullSecrets),
		MountMethod:       method,
	}
	if strings.TrimSpace(nodeSelector) != "" {
		selector, err := parseExactLabels(nodeSelector)
		if err != nil {
			return controller.ACPToolboxPolicy{}, fmt.Errorf("--acp-toolbox-node-selector: %w", err)
		}
		if err := controller.ValidateACPToolboxNodeSelector(selector); err != nil {
			return controller.ACPToolboxPolicy{}, fmt.Errorf("--acp-toolbox-node-selector: %w", err)
		}
		policy.NodeSelector = selector
	}
	return policy, nil
}

func resolveACPRuntimeScheduling(
	nodeSelector, tolerations, runtimeClassName string, toolboxNodeSelector map[string]string,
) (controller.RuntimePoolScheduling, error) {
	var scheduling controller.RuntimePoolScheduling
	if strings.TrimSpace(nodeSelector) != "" {
		selector, err := parseLabelPairs(nodeSelector, true)
		if err != nil {
			return controller.RuntimePoolScheduling{}, fmt.Errorf("--acp-runtime-node-selector: %w", err)
		}
		for key, value := range selector {
			if toolboxValue, ok := toolboxNodeSelector[key]; ok && toolboxValue != value {
				return controller.RuntimePoolScheduling{}, fmt.Errorf(
					"--acp-runtime-node-selector %s=%q conflicts with --acp-toolbox-node-selector %s=%q", key, value, key, toolboxValue)
			}
		}
		scheduling.NodeSelector = selector
	}
	parsed, err := controller.ParseRuntimePoolTolerations(tolerations)
	if err != nil {
		return controller.RuntimePoolScheduling{}, fmt.Errorf("--acp-runtime-tolerations: %w", err)
	}
	scheduling.Tolerations = parsed
	scheduling.RuntimeClassName = strings.TrimSpace(runtimeClassName)
	if err := scheduling.Validate(); err != nil {
		return controller.RuntimePoolScheduling{}, err
	}
	return scheduling, nil
}

func detectClusterCapabilities(
	ctx context.Context, retry startupRetry, restConfig *rest.Config,
	podUserNamespacesEnabled, podSupplementalGroupsStrictEnabled bool,
) (k8scaps.Capabilities, error) {
	isolationRequested := podUserNamespacesEnabled || podSupplementalGroupsStrictEnabled
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		if isolationRequested {
			return k8scaps.Capabilities{}, fmt.Errorf("create discovery client for requested Pod isolation: %w", err)
		}
		setupLog.Error(err, "failed to create discovery client for Kubernetes capability detection; defaulting to minimum-compatible feature set")
		return k8scaps.Capabilities{}, nil
	}
	detected, detectErr := retryStartupStep(ctx, retry, "Kubernetes discovery", isTransientConnectError,
		func() (k8scaps.Capabilities, error) {
			return k8scaps.Detect(discoveryClient)
		})
	caps, err := resolveClusterCapabilities(detected, detectErr, podUserNamespacesEnabled, podSupplementalGroupsStrictEnabled)
	if err != nil {
		return k8scaps.Capabilities{}, err
	}
	setupLog.Info("detected Kubernetes cluster capabilities",
		"serverVersion", caps.ServerVersion,
		"supplementalGroupsStrict", caps.SupplementalGroupsStrict,
		"podLevelResources", caps.PodLevelResources,
		"podLogsSplitStreams", caps.PodLogsSplitStreams,
		"inPlacePodResize", caps.InPlacePodResize,
		"imageVolumes", caps.ImageVolumes,
		"podUserNamespaces", caps.PodUserNamespaces,
	)
	return caps, nil
}

func resolveClusterCapabilities(
	detected k8scaps.Capabilities, detectErr error,
	podUserNamespacesEnabled, podSupplementalGroupsStrictEnabled bool,
) (k8scaps.Capabilities, error) {
	var requested []string
	if podUserNamespacesEnabled {
		requested = append(requested, "--pod-user-namespaces-enabled")
	}
	if podSupplementalGroupsStrictEnabled {
		requested = append(requested, "--pod-supplemental-groups-strict-enabled")
	}
	if detectErr != nil {
		if len(requested) > 0 {
			return k8scaps.Capabilities{}, fmt.Errorf(
				"%s requires Kubernetes capability detection, which failed: %w", strings.Join(requested, " and "), detectErr)
		}
		setupLog.Error(detectErr, "failed to detect Kubernetes cluster capabilities; defaulting to minimum-compatible feature set")
		return k8scaps.Capabilities{}, nil
	}
	if len(requested) > 0 && !detected.MeetsVersion(k8scaps.MinSupportedServerVersion) {
		return k8scaps.Capabilities{}, fmt.Errorf(
			"%s requires Kubernetes %s or newer; the API server reports %q",
			strings.Join(requested, " and "), k8scaps.MinSupportedServerVersion, detected.ServerVersion)
	}
	return detected.
		WithPodUserNamespaces(podUserNamespacesEnabled).
		WithSupplementalGroupsStrict(podSupplementalGroupsStrictEnabled), nil
}

func checkACPToolboxImageVolumeSupport(
	restConfig *rest.Config, policy controller.ACPToolboxPolicy,
) controller.ACPToolboxPolicy {
	if !policy.Enabled || policy.MountMethod != controller.ACPToolboxMountImageVolume {
		return policy
	}
	unavailable := func(err error) controller.ACPToolboxPolicy {
		policy.UnavailableReason = fmt.Sprintf(
			"could not verify image-volume support from the API server version (%v); check the controller's API server connectivity and discovery access, then restart it, or use --acp-toolbox-mount-method=copy", err,
		)
		setupLog.Error(err, "toolbox image volumes are unavailable; Agents with toolboxes are rejected until the controller restarts")
		return policy
	}
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return unavailable(fmt.Errorf("create discovery client: %w", err))
	}
	serverVersion, err := discoveryClient.ServerVersion()
	if err != nil {
		return unavailable(fmt.Errorf("read API server version: %w", err))
	}
	parsed, err := version.ParseGeneric(serverVersion.GitVersion)
	if err != nil {
		return unavailable(fmt.Errorf("parse API server version %q: %w", serverVersion.GitVersion, err))
	}
	if parsed.LessThan(version.MustParseGeneric(controller.ACPToolboxImageVolumeMinimumServerVersion)) {
		policy.UnavailableReason = fmt.Sprintf(
			"image volumes need Kubernetes %s or newer; this API server is %s. Use --acp-toolbox-mount-method=copy or upgrade the cluster",
			controller.ACPToolboxImageVolumeMinimumServerVersion, serverVersion.GitVersion,
		)
		setupLog.Error(errors.New(policy.UnavailableReason), "toolbox image volumes are unavailable; Agents with toolboxes are rejected")
	}
	return policy
}

func parseExactLabels(raw string) (map[string]string, error) {
	return parseLabelPairs(raw, false)
}

func parseLabelPairs(raw string, allowEmptyValues bool) (map[string]string, error) {
	result := map[string]string{}
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, value, ok := strings.Cut(entry, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" || (!allowEmptyValues && value == "") {
			return nil, fmt.Errorf("label %q must be key=value", entry)
		}
		if problems := validation.IsQualifiedName(key); len(problems) > 0 {
			return nil, fmt.Errorf("label key %q: %s", key, strings.Join(problems, "; "))
		}
		if problems := validation.IsValidLabelValue(value); len(problems) > 0 {
			return nil, fmt.Errorf("label %q value %q: %s", key, value, strings.Join(problems, "; "))
		}
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("label %q is duplicated", key)
		}
		result[key] = value
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("at least one label is required")
	}
	return result, nil
}

var agentHostImagePattern = regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`)

func validateAgentHostConfig(enabled bool, hostNamespace, agentImage string, reserved ...string) error {
	if !enabled {
		return nil
	}
	hostNamespace = strings.TrimSpace(hostNamespace)
	if hostNamespace == "" {
		return fmt.Errorf("--agent-host-namespace is required with --enable-agent-hosts")
	}
	if problems := validation.IsDNS1123Label(hostNamespace); len(problems) > 0 {
		return fmt.Errorf("--agent-host-namespace %q is not a namespace name: %s", hostNamespace, strings.Join(problems, "; "))
	}
	for _, namespace := range reserved {
		if hostNamespace == strings.TrimSpace(namespace) {
			return fmt.Errorf("--agent-host-namespace %q is used by the controller or ACP runtimes", hostNamespace)
		}
	}
	if !agentHostImagePattern.MatchString(strings.TrimSpace(agentImage)) {
		return fmt.Errorf("--agent-host-agent-image must be pinned by digest with --enable-agent-hosts")
	}
	return nil
}

const defaultTaskWebhookSigningNamespace = "orka-task-webhook-signing"

func namespaceIsolationObserverReservedNamespaces(watchNamespace, controllerNamespace, acpRuntimeNamespace,
	agentHostNamespace, ahpWorkspaceNamespace, acpProviderProxyNamespace,
	taskWebhookSigningSecret, taskWebhookSigningNamespace string) []string {
	reserved := []string{watchNamespace, controllerNamespace, acpRuntimeNamespace, agentHostNamespace, ahpWorkspaceNamespace}
	if namespace := strings.TrimSpace(acpProviderProxyNamespace); namespace != "" {
		reserved = append(reserved, namespace)
	}
	if strings.TrimSpace(taskWebhookSigningSecret) != "" {
		reserved = append(reserved, taskWebhookSigningNamespace)
	}
	return reserved
}

func validateTaskWebhookSigningNamespace(secretName, namespace string, reserved ...string) error {
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		return nil
	}
	if problems := validation.IsDNS1123Subdomain(secretName); len(problems) > 0 {
		return fmt.Errorf("--task-webhook-signing-secret %q is not a Secret name: %s", secretName, strings.Join(problems, "; "))
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return fmt.Errorf("--task-webhook-signing-namespace is required while --task-webhook-signing-secret is set")
	}
	if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
		return fmt.Errorf("--task-webhook-signing-namespace %q is not a namespace name: %s", namespace, strings.Join(problems, "; "))
	}
	for _, other := range reserved {
		if namespace == strings.TrimSpace(other) {
			return fmt.Errorf("--task-webhook-signing-namespace %q is used by Tasks, the controller, ACP runtimes or agent hosts; "+
				"keep the signing key in a namespace that holds nothing else", namespace)
		}
	}
	return nil
}

func agentHostCacheOptions(options cache.Options, hostNamespace string) cache.Options {
	hostNamespace = strings.TrimSpace(hostNamespace)
	if hostNamespace == "" || len(options.DefaultNamespaces) == 0 {
		return options
	}
	if options.ByObject == nil {
		options.ByObject = make(map[crclient.Object]cache.ByObject)
	}
	for _, object := range []crclient.Object{
		&corev1.Pod{},
		&corev1.Secret{},
		&corev1.PersistentVolumeClaim{},
		&networkingv1.NetworkPolicy{},
	} {
		key := object
		namespaces := maps.Clone(options.DefaultNamespaces)
		for candidate, byObject := range options.ByObject {
			if reflect.TypeOf(candidate) == reflect.TypeOf(object) {
				key = candidate
				namespaces = maps.Clone(byObject.Namespaces)
				break
			}
		}
		namespaces[hostNamespace] = cache.Config{}
		options.ByObject[key] = cache.ByObject{Namespaces: namespaces}
	}
	return options
}

func runtimeEndpointServiceNamespaces(controllerURL, providerProxyBaseURL, controllerNamespace string) []string {
	var namespaces []string
	if strings.TrimSpace(controllerURL) == "" {
		if namespace := strings.TrimSpace(controllerNamespace); namespace != "" {
			namespaces = append(namespaces, namespace)
		}
	}
	for _, key := range controller.RuntimePoolEndpointServices(controllerURL, providerProxyBaseURL) {
		if !slices.Contains(namespaces, key.Namespace) {
			namespaces = append(namespaces, key.Namespace)
		}
	}
	return namespaces
}

type selfSubjectAccessReviewer interface {
	Create(context.Context, *authorizationv1.SelfSubjectAccessReview, metav1.CreateOptions) (*authorizationv1.SelfSubjectAccessReview, error)
}

func watchableServiceNamespaces(ctx context.Context, reviewer selfSubjectAccessReviewer, namespaces []string) []string {
	watchable := make([]string, 0, len(namespaces))
	for _, namespace := range namespaces {
		allowed := true
		for _, verb := range []string{"list", "watch"} {
			review, err := reviewer.Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: verb, Resource: "services"},
			}}, metav1.CreateOptions{})
			if err != nil || !review.Status.Allowed {
				allowed = false
				setupLog.Info("runtime endpoint Services in this namespace will not be watched; their changes reach RuntimePools on the next reconcile",
					"namespace", namespace, "verb", verb, "error", err)
				break
			}
		}
		if allowed {
			watchable = append(watchable, namespace)
		}
	}
	return watchable
}

func runtimeEndpointServiceCacheOptions(options cache.Options, namespaces []string) cache.Options {
	if len(namespaces) == 0 || len(options.DefaultNamespaces) == 0 {
		return options
	}
	if options.ByObject == nil {
		options.ByObject = make(map[crclient.Object]cache.ByObject)
	}
	var key crclient.Object = &corev1.Service{}
	cached := maps.Clone(options.DefaultNamespaces)
	for candidate, byObject := range options.ByObject {
		if reflect.TypeOf(candidate) == reflect.TypeOf(key) {
			key = candidate
			cached = maps.Clone(byObject.Namespaces)
			break
		}
	}
	for _, namespace := range namespaces {
		cached[namespace] = cache.Config{}
	}
	options.ByObject[key] = cache.ByObject{Namespaces: cached}
	return options
}

func establishAgentUseEnforcementPeriod(ctx context.Context, retry startupRetry, mgr ctrl.Manager, restConfig *rest.Config, namespace string, leader *agentidentity.LeaderLease, config *agentidentity.Config) error {
	directClient, err := crclient.New(restConfig, crclient.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	period := &agentidentity.EnforcementPeriod{}
	config.Enforcement = period
	if !config.AgentUseAuthorization {
		if _, err := retryStartupStep(ctx, retry, "Kubernetes API server", isTransientConnectError, func() (struct{}, error) {
			attemptCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return struct{}{}, agentidentity.EndEnforcementPeriod(attemptCtx, directClient, namespace)
		}); err != nil {
			return err
		}
		period.Start(time.Time{})
		return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			var err error
			for range 6 {
				if err = agentidentity.EndEnforcementPeriod(ctx, directClient, namespace); err == nil {
					return nil
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(5 * time.Second):
				}
			}
			return err
		}))
	}
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for {
			since, err := agentidentity.StartEnforcementPeriod(ctx, directClient, namespace, leader)
			if err == nil {
				period.Start(since)
				setupLog.Info("Agent use enforcement period started", "since", since)
				return nil
			}
			setupLog.Error(err, "unable to start the Agent use enforcement period; retrying")
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
			}
		}
	}))
}

func agentUseLeaderLease(leaderElection bool, watchNamespace string) (*agentidentity.LeaderLease, error) {
	if !leaderElection {
		return nil, nil
	}
	namespace := strings.TrimSpace(watchNamespace)
	if namespace == "" {
		namespace = currentPodNamespace()
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	return &agentidentity.LeaderLease{
		Key:          crclient.ObjectKey{Namespace: namespace, Name: controllerLeaderElectionID},
		HolderPrefix: hostname + "_",
	}, nil
}

func managerCacheOptions(watchNamespace, acpRuntimeNamespace, controllerNamespace string) cache.Options {
	watchNamespace = strings.TrimSpace(watchNamespace)
	if watchNamespace == "" {
		return cache.Options{}
	}

	options := cache.Options{
		DefaultNamespaces: map[string]cache.Config{watchNamespace: {}},
		ByObject:          make(map[crclient.Object]cache.ByObject),
	}
	if namespace := strings.TrimSpace(controllerNamespace); namespace != "" && namespace != watchNamespace {
		options.ByObject[&corev1.ConfigMap{}] = cache.ByObject{Namespaces: map[string]cache.Config{
			watchNamespace: {}, namespace: {},
		}}
	}
	runtimeNamespace := strings.TrimSpace(acpRuntimeNamespace)
	if runtimeNamespace == "" {
		return options
	}

	runtimeChildNamespaces := map[string]cache.Config{
		watchNamespace:   {},
		runtimeNamespace: {},
	}
	options.ByObject[&appsv1.Deployment{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&appsv1.ReplicaSet{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&corev1.Pod{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&corev1.Service{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&corev1.Secret{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&networkingv1.NetworkPolicy{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	options.ByObject[&policyv1.PodDisruptionBudget{}] = cache.ByObject{Namespaces: runtimeChildNamespaces}
	return options
}

func effectiveNativeSessionMaxBytes(flags *flag.FlagSet, value int, envErr error) (int, error) {
	explicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "native-session-max-bytes" {
			explicit = true
		}
	})
	if !explicit && envErr != nil {
		return 0, envErr
	}
	return harnessv2.NormalizeNativeSessionMaxBytes(value)
}

func nativeSessionMaxBytesFromEnv() (int, error) {
	raw := strings.TrimSpace(os.Getenv("ORKA_NATIVE_SESSION_MAX_BYTES"))
	if raw == "" {
		return harnessv2.DefaultMaxNativeSessionBytes, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("ORKA_NATIVE_SESSION_MAX_BYTES must be an integer")
	}
	limit, err = harnessv2.NormalizeNativeSessionMaxBytes(limit)
	if err != nil {
		return 0, fmt.Errorf("ORKA_NATIVE_SESSION_MAX_BYTES: %w", err)
	}
	return limit, nil
}

func envBool(name string) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return false
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid boolean %s=%q: %v\n", name, value, err)
		os.Exit(1)
	}
	return parsed
}

func acpControlNamespace(controllerNamespace string) (string, error) {
	controllerNamespace = strings.TrimSpace(controllerNamespace)
	if controllerNamespace == "" {
		return "", fmt.Errorf("controller namespace is unavailable")
	}
	return controllerNamespace, nil
}

type acpArtifactRetentionWiring struct {
	collector           *artifactcap.Collector
	taskCleanup         artifactcap.IdentityRetirer
	runtimeReservations artifactcap.CapabilityReservationRecorder
}

func newACPArtifactRetentionWiring(root string) (acpArtifactRetentionWiring, error) {
	collector, err := artifactcap.NewCollector(artifactcap.CollectorConfig{Root: root})
	if err != nil {
		return acpArtifactRetentionWiring{}, err
	}
	wiring := acpArtifactRetentionWiring{
		collector:           collector,
		taskCleanup:         collector,
		runtimeReservations: collector,
	}
	return wiring, nil
}

func currentControllerHolderID() string {
	if holder := strings.TrimSpace(os.Getenv("ORKA_CONTROLLER_HOLDER_ID")); holder != "" {
		return holder
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	return controllerHolderIDForIncarnation(hostname, controllerProcessIncarnation)
}

func controllerHolderIDForIncarnation(hostname, incarnation string) string {
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		hostname = "controller"
	}
	return hostname + "-" + strings.TrimSpace(incarnation)
}

func currentPodNamespace() string {
	if namespace := strings.TrimSpace(os.Getenv(workerenv.PodNamespace)); namespace != "" {
		return namespace
	}
	data, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func loadAgentExecutionSnapshotKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied key path.
	if err != nil {
		return nil, err
	}
	return decodeAgentExecutionSnapshotKey(raw)
}

const connectorStateKeyInfo = "orka.connector.state.v1"

func agentIdentityAuditLogger(opts zap.Options) logr.Logger {
	opts.Level = uberzap.LevelEnablerFunc(func(zapcore.Level) bool { return true })
	return zap.New(zap.UseFlagOptions(&opts))
}

const agentIdentityAuditKeyInfo = "orka.agent-identity.audit-pseudonym.v1"

const requesterStampKeyInfo = "orka.connector.requester-stamp.v1"

func deriveRequesterStampKey(controllerKey []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, controllerKey, nil, requesterStampKeyInfo, connectors.MinRequesterStampKeyBytes)
}

func deriveConnectorStateKey(controllerKey []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, controllerKey, nil, connectorStateKeyInfo, connectors.MinStateKeyBytes)
}

func validateAgentExecutionSnapshotOptions(
	keyFile string,
	retention time.Duration,
	interval time.Duration,
) error {
	if strings.TrimSpace(keyFile) == "" {
		return errors.New("--agent-execution-snapshot-key-file is required")
	}
	if retention <= 0 || interval <= 0 {
		return errors.New("agent execution snapshot retention and retention interval must be positive")
	}
	return nil
}

func currentServiceAccount() (outboundaccess.ReservedServiceAccount, error) {
	token, err := os.ReadFile(serviceAccountTokenFile)
	if err != nil {
		return outboundaccess.ReservedServiceAccount{}, fmt.Errorf("read the controller's ServiceAccount token: %w", err)
	}
	return outboundaccess.ServiceAccountFromToken(string(token))
}

func envStringDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func agentHostMembership(signIn api.GitHubSignInConfig) controller.GitHubMembershipChecker {
	if !signIn.Enabled {
		return nil
	}
	return func(ctx context.Context, token, login string) error {
		return signIn.GitHub.RequireMember(ctx, token, login, signIn.Allowed)
	}
}

func splitCodeExecAllowlist(value string) []string {
	var names []string
	for name := range strings.SplitSeq(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func registerControllerEpochInterlockFlag(flags *flag.FlagSet, enabled *bool) {
	flags.BoolVar(enabled, "controller-epoch-interlock-hold",
		strings.EqualFold(os.Getenv("ORKA_CONTROLLER_EPOCH_INTERLOCK_HOLD"), "true"),
		"Reuse a controller epoch mutation lock between eligible batches. Enable only after all controllers, including rollback targets, support cooperative handoff.")
}

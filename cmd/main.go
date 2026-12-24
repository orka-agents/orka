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
	"github.com/orka-agents/orka/internal/security"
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
	options := &controllerOptions{}
	options.register(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&options.logging)))

	config := &startupConfig{}
	resolveSessionOptions(options)
	resolveIdentities(options, config)
	resolveControllerMode(options, config)
	if runUpgradeDrainTrigger(options) {
		return
	}
	validateInstallation(options, config)
	applyWorkerServiceAccountDefaults(options)
	loadStorageConfig(options, config)
	resolveSubstrate(options, config)
	resolveContextTokens(options, config)
	resolveOutboundTrust(options, config)
	resolveVerificationProfiles(config)
	validateAdmissionProtection(options, config)

	tracingShutdown := startTracing(options)
	defer shutdownTracing(tracingShutdown)

	servers := newManagerServers(options)
	processCtx, stopProcess := context.WithCancel(ctrl.SetupSignalHandler())
	defer stopProcess()

	process := &controllerProcess{options: options, config: config}
	process.cluster = connectCluster(processCtx, options, config, servers)
	process.access = newBrokeredAccess(options, config, process.cluster)
	process.storage = openControllerStorage(options, config, process.cluster, process.access)
	process.links = newConnectorServices(options, config, process.cluster, process.access, process.storage)
	process.addSnapshotRetention()
	process.control = newControlPlane(options, config, process.cluster, process.storage)
	process.startAdmission()
	process.addSessionCleanup()
	process.publication = newPublicationServices(processCtx, process.cluster, process.control, process.storage)
	resolveRuntimeImages(processCtx, options)
	process.setupTaskExecution()
	process.setupControllers()
	process.addHealthChecks()
	process.serveAPI()

	mgr := process.cluster.mgr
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

type controllerOptions struct {
	logging          zap.Options
	upgradeDrain     controller.ACPUpgradeDrainOptions
	teammates        teammateOptions
	substrate        substrateOptions
	manager          managerOptions
	isolation        isolationOptions
	webhookCerts     webhookCertRotationOptions
	provenance       taskProvenanceOptions
	workspaces       workspaceOptions
	podIsolation     podIsolationOptions
	agentIdentity    agentIdentityOptions
	providerIdentity providerIdentityOptions
	taskSecretUse    containerTaskSecretUseOptions
	workers          workerOptions
	chat             api.ChatConfig
	connectors       connectorOptions
	githubSignIn     githubSignInOptions
	ahp              ahpOptions
	apiServer        apiServerOptions
	nativeSessions   nativeSessionOptions
	mcp              mcpOptions
	gateway          gatewayOptions
	storage          storageOptions
	snapshots        agentExecutionSnapshotOptions
	taskWebhooks     taskWebhookOptions
	reconcile        reconcileOptions
	acp              acpOptions
	providerProxy    acpProviderProxyOptions
	toolboxes        acpToolboxOptions
	oidc             oidcOptions
	contextTokens    contextTokenOptions
	outboundAccess   outboundAccessOptions
	telemetry        telemetryOptions
	agentHosts       agentHostOptions
}

func (o *controllerOptions) register(flags *flag.FlagSet) {
	o.upgradeDrain = controller.DefaultACPUpgradeDrainOptions()
	o.teammates.register(flags)
	o.substrate.register(flags)
	o.manager.register(flags)
	o.isolation.register(flags)
	o.webhookCerts.register(flags)
	o.provenance.register(flags)
	o.workspaces.register(flags)
	o.podIsolation.register(flags)
	o.agentIdentity.register(flags)
	o.providerIdentity.register(flags)
	o.taskSecretUse.register(flags)
	o.workers.register(flags)
	registerChatFlags(flags, &o.chat)
	o.connectors.register(flags)
	o.githubSignIn.register(flags)
	o.ahp.register(flags)
	o.apiServer.register(flags)
	o.nativeSessions.register(flags)
	o.mcp.register(flags)
	o.gateway.register(flags)
	o.storage.register(flags)
	o.snapshots.register(flags)
	o.taskWebhooks.register(flags)
	o.reconcile.register(flags)
	o.acp.register(flags)
	o.providerProxy.register(flags)
	o.toolboxes.register(flags)
	o.oidc.register(flags)
	o.contextTokens.register(flags)
	o.outboundAccess.register(flags)
	o.telemetry.register(flags)
	o.logging = zap.Options{
		Development: true,
	}
	o.logging.BindFlags(flags)
	o.upgradeDrain.BindFlags(flags)
	o.agentHosts.register(flags)
}

type substrateOptions struct {
	mcpToolsEnabled bool
	config          controller.SubstrateConfig
	configErr       error
	cleanupPolicy   string
}

func (o *substrateOptions) register(flags *flag.FlagSet) {
	o.mcpToolsEnabled = strings.EqualFold(os.Getenv("ORKA_SUBSTRATE_MCP_TOOLS_ENABLED"), "true")
	o.config, o.configErr = controller.SubstrateConfigFromEnv(os.Getenv)
	o.cleanupPolicy = string(o.config.CleanupPolicy)

	flags.BoolVar(&o.mcpToolsEnabled, "substrate-mcp-tools-enabled", o.mcpToolsEnabled,
		"Enable in-tree Substrate MCP Tool actors and actor pools.")
	flags.StringVar(&o.config.APIEndpoint, "substrate-api-endpoint", o.config.APIEndpoint,
		"Substrate native control API endpoint.")
	flags.StringVar(&o.config.APICAFile, "substrate-api-ca-file", o.config.APICAFile,
		"CA bundle file for the Substrate control API.")
	flags.StringVar(&o.config.APICertFile, "substrate-api-cert-file", o.config.APICertFile,
		"Rotating client certificate file for authenticated Substrate control calls.")
	flags.StringVar(&o.config.APIKeyFile, "substrate-api-key-file", o.config.APIKeyFile,
		"Rotating client private-key file for authenticated Substrate control calls.")
	flags.StringVar(&o.config.APIBearerTokenFile, "substrate-api-bearer-token-file", o.config.APIBearerTokenFile,
		"Rotating bearer token file for Substrate control calls (alternative to client TLS).")
	flags.BoolVar(&o.config.APIInsecureSkipVerify, "substrate-api-insecure-skip-verify",
		o.config.APIInsecureSkipVerify,
		"Skip Substrate control API certificate verification. Only for local smoke tests.")
	flags.StringVar(&o.config.RouterURL, "substrate-router-url", o.config.RouterURL,
		"Substrate router base URL for Actor traffic.")
	flags.StringVar(&o.config.DefaultTemplate, "substrate-default-template", o.config.DefaultTemplate,
		"Default Substrate ActorTemplate for direct administrator integrations. Task workspaces select a class.")
	flags.StringVar(&o.config.DefaultTemplateNS, "substrate-default-template-namespace",
		o.config.DefaultTemplateNS,
		"Default Substrate ActorTemplate namespace for direct administrator integrations.")
	flags.StringVar(&o.config.BootstrapSecretName, "substrate-bootstrap-token-secret-name",
		o.config.BootstrapSecretName,
		"Kubernetes Secret name containing the Substrate workspace daemon bootstrap token in each Task namespace.")
	flags.StringVar(&o.config.BootstrapSecretKey, "substrate-bootstrap-token-secret-key",
		o.config.BootstrapSecretKey,
		"Kubernetes Secret key containing the Substrate workspace daemon bootstrap token.")
	flags.DurationVar(&o.config.ClaimTimeout, "substrate-claim-timeout", o.config.ClaimTimeout,
		"Timeout for Substrate actor claim, readiness, release, retain, and delete operations.")
	flags.DurationVar(&o.config.CommandTimeout, "substrate-command-timeout", o.config.CommandTimeout,
		"Timeout for agent runtime execution inside the Substrate actor.")
	flags.DurationVar(&o.config.EgressPolicyPropagation, "substrate-egress-policy-propagation",
		o.config.EgressPolicyPropagation,
		"How long a Substrate MCP Tool stays unavailable, with its Actor stopped, after the Actor's egress policy is "+
			"replaced or the Actor is created, because the Substrate egress gateway may still apply earlier rules. Set "+
			"it to the gateway's --egress-policy-cache-ttl plus 4s. 0 does not wait and is correct only with that "+
			"cache disabled.")
	flags.StringVar(&o.cleanupPolicy, "substrate-cleanup-policy", o.cleanupPolicy,
		"Default Substrate workspace cleanup policy (delete, retain).")
	flags.StringVar(&o.config.EgressCredentialProvider, "substrate-egress-credential-provider",
		o.config.EgressCredentialProvider,
		"Credential provider class the Substrate egress gateway was installed with (only k8s.io). Enables MCP Tool egress credentials; empty makes Tools that request one fail closed.")
}

type managerOptions struct {
	metricsAddr     string
	secureMetrics   bool
	metricsCertPath string
	metricsCertName string
	metricsCertKey  string
	enableHTTP2     bool
	probeAddr       string
	leaderElection  bool
}

func (o *managerOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flags.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flags.BoolVar(&o.leaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flags.BoolVar(&o.secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flags.StringVar(&o.metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flags.StringVar(&o.metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flags.StringVar(&o.metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flags.BoolVar(&o.enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
}

type isolationOptions struct {
	controllerMode      string
	claimNamespaceMode  bool
	controllerUsernames string
	watchNamespace      string
	enforceNamespaces   bool
	namespaceObservers  string
}

func (o *isolationOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.controllerMode, "controller-mode", envutil.String("ORKA_CONTROLLER_MODE", string(executionmode.HarnessV2)),
		"Controller execution identity. Only harness-v2 is supported.")
	flags.BoolVar(&o.claimNamespaceMode, "claim-namespace-mode", true,
		"Label an unlabeled watched namespace with orka.ai/controller-mode=<controller-mode> at startup. "+
			"A namespace already claimed by another mode still fails startup. Set false to require an "+
			"operator-applied label.")
	flags.StringVar(&o.controllerUsernames, "execution-mode-controller-usernames",
		os.Getenv("ORKA_EXECUTION_MODE_CONTROLLER_USERNAMES"),
		"Comma-separated exact Kubernetes usernames authorized for controller-owned admission writes.")
	flags.StringVar(&o.watchNamespace, "watch-namespace", "", "Required single namespace to watch for resources.")
	flags.BoolVar(&o.enforceNamespaces, "enforce-namespace-isolation", false,
		"When true, restrict users to their ServiceAccount's namespace for all operations.")
	flags.StringVar(&o.namespaceObservers, api.NamespaceIsolationObserversFlag, "",
		"Comma-separated exact <namespace>/<serviceaccount> observers that may use the observer-readable Task read "+
			"routes in --watch-namespace from their own namespace, as Kubernetes RBAC grants. Each must run in a "+
			"namespace Orka does not use.")
}

func (o *webhookCertRotationOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.CertDir, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flags.StringVar(&o.CertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flags.StringVar(&o.KeyName, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flags.StringVar(&o.SecretName, "webhook-cert-rotation-secret", "",
		"Name of a Secret in the controller Pod namespace that the controller fills with a self-signed CA and "+
			"webhook serving certificate. The controller watches the Secret and writes the pair to a writable "+
			"--webhook-cert-path, then injects the CA into --webhook-cert-rotation-webhook. "+
			"Empty means the operator supplies the mounted certificate.")
	flags.StringVar(&o.WebhookName, "webhook-cert-rotation-webhook", "",
		"Name of the ValidatingWebhookConfiguration whose caBundle the controller keeps in sync when "+
			"--webhook-cert-rotation-secret is set.")
	flags.StringVar(&o.DNSName, "webhook-cert-rotation-dns-name", "",
		"Service DNS name, such as orka-webhook.orka-system.svc, that the generated serving certificate must authenticate.")
}

type taskProvenanceOptions struct {
	enabled                bool
	external               bool
	trustedUsers           string
	trustedServiceAccounts string
}

func (o *taskProvenanceOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "task-provenance-admission-enabled",
		envBool("ORKA_TASK_PROVENANCE_ADMISSION_ENABLED"),
		"Enable validating admission that rejects untrusted direct Task writes to Orka-managed "+
			"provenance fields. Requires removal of Tasks whose ancestry predates authenticated admission.")
	flags.BoolVar(&o.external, "task-provenance-admission-external",
		envBool("ORKA_TASK_PROVENANCE_ADMISSION_EXTERNAL"),
		"Task provenance is protected by a separately deployed fail-closed admission webhook. "+
			"Requires removal of Tasks whose ancestry predates authenticated admission.")
	flags.StringVar(&o.trustedUsers, "task-provenance-admission-trusted-users",
		os.Getenv("ORKA_TASK_PROVENANCE_ADMISSION_TRUSTED_USERS"),
		"Comma-separated Kubernetes usernames trusted to set Orka-managed Task provenance fields. "+
			"Defaults to the controller ServiceAccount usernames in the controller namespace.")
	flags.StringVar(&o.trustedServiceAccounts,
		"task-provenance-admission-trusted-service-accounts",
		os.Getenv("ORKA_TASK_PROVENANCE_ADMISSION_TRUSTED_SERVICE_ACCOUNTS"),
		"Comma-separated ServiceAccount names trusted in the target Task namespace to set "+
			"Orka-managed Task provenance fields. Defaults to the configured AI and vendor worker ServiceAccounts.")
}

type workspaceOptions struct {
	providerAPIEnabled          bool
	classUseAdmissionEnabled    bool
	operatorAccessEnabled       bool
	dispatchEnabled             bool
	defaultSuspendAfterDetach   time.Duration
	allowProviderTokenInSandbox bool
}

func (o *workspaceOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.providerAPIEnabled, "enable-workspace-provider-api",
		envBool("ORKA_ENABLE_WORKSPACE_PROVIDER_API"),
		"Enable workspace.orka.ai provider/class/pool/workspace coordination controllers.")
	flags.BoolVar(&o.classUseAdmissionEnabled, "workspace-class-use-admission-enabled",
		envBool("ORKA_WORKSPACE_CLASS_USE_ADMISSION_ENABLED"),
		"Enable fail-closed Task and Tool admission checks for ExecutionWorkspaceClass use.")
	flags.BoolVar(&o.operatorAccessEnabled, "operator-workspace-access-enabled", false,
		"Serve the operator workspace debugging API (orka task exec / orka task cp). Each call additionally "+
			"requires the ExecutionWorkspaceClass acp.workspace.orka.ai/operator-access opt-in and the dedicated "+
			"tasks/exec or tasks/files permission. Write-capable access taints the session so it is never published, "+
			"reused, checkpointed, or continued.")
	flags.BoolVar(&o.dispatchEnabled, "acp-workspace-dispatch-enabled",
		strings.EqualFold(os.Getenv("ORKA_ACP_WORKSPACE_DISPATCH_ENABLED"), "true"),
		"Admit registered external workspace provider ACP RuntimeSession dispatch; when false, Task.spec.execution.workspace agent Tasks fail closed.")
	flags.DurationVar(&o.defaultSuspendAfterDetach, "acp-workspace-default-suspend-after-detach",
		controller.DefaultACPWorkspaceSuspendAfterDetach,
		"Warm-detach window frozen into each new session-reused Substrate workspace whose profile sets no "+
			"spec.retention.suspendAfterDetach (ADR 0057). Existing workspaces keep what they froze. 0 disables only the controller default; "+
			"the ExecutionWorkspaceClass annotation "+controller.ACPWorkspaceClassDefaultSuspendAfterDetachAnnotation+
			" still sets a per-class window, and \"disabled\" opts a class out.")
	flags.BoolVar(&o.allowProviderTokenInSandbox, "acp-workspace-allow-provider-token-in-sandbox", strings.EqualFold(os.Getenv("ORKA_ACP_WORKSPACE_ALLOW_PROVIDER_TOKEN_IN_SANDBOX"), "true"),
		"Deliver the provider-proxy token into gateway-enforced native workspace runtimes when their provider cannot inject it at the egress gateway; when false, such workspaces fail admission.")
}

type podIsolationOptions struct {
	userNamespaces           bool
	supplementalGroupsStrict bool
}

func (o *podIsolationOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.userNamespaces, "pod-user-namespaces-enabled",
		envBool("ORKA_POD_USER_NAMESPACES_ENABLED"),
		"Set spec.hostUsers=false on controller-managed RuntimePool, Task, AgentHost, and AHP workspace Pods. Requires Kubernetes 1.33+ and Linux kernel 6.3+ with idmap-capable container runtime on worker nodes. The manager refuses to start if it cannot confirm Kubernetes 1.33+. Native-process workspace workloads are not Pods and do not receive this setting.")
	flags.BoolVar(&o.supplementalGroupsStrict, "pod-supplemental-groups-strict-enabled",
		envBool("ORKA_POD_SUPPLEMENTAL_GROUPS_STRICT_ENABLED"),
		"Set spec.securityContext.supplementalGroupsPolicy=Strict on controller-managed Pods. Requires Kubernetes 1.33+ and container runtime support (containerd 2.0+ or CRI-O 1.31+) on worker nodes. The manager refuses to start if it cannot confirm Kubernetes 1.33+. Native-process workspace workloads are not Pods and do not receive this setting.")
}

type agentIdentityOptions struct {
	entraTenantID           string
	entraBlueprintClientID  string
	entraAuthority          string
	tokenFile               string
	maxDelegationAge        time.Duration
	useAuthorizationEnabled bool
}

func (o *agentIdentityOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.entraTenantID, "agent-identity-entra-tenant-id",
		os.Getenv("ORKA_AGENT_IDENTITY_ENTRA_TENANT_ID"),
		"Entra tenant ID of the agent identity blueprint that Agent.spec.identity.entra identities belong to.")
	flags.StringVar(&o.entraBlueprintClientID, "agent-identity-entra-blueprint-client-id",
		os.Getenv("ORKA_AGENT_IDENTITY_ENTRA_BLUEPRINT_CLIENT_ID"),
		"Client ID of the Entra agent identity blueprint. Set together with --agent-identity-entra-tenant-id.")
	flags.StringVar(&o.entraAuthority, "agent-identity-entra-authority",
		envStringDefault("ORKA_AGENT_IDENTITY_ENTRA_AUTHORITY", agentidentity.DefaultEntraAuthority),
		"Entra authority URL used for agent identity tokens, for example a sovereign cloud's login endpoint.")
	flags.StringVar(&o.tokenFile, "agent-identity-token-file",
		envStringDefault("ORKA_AGENT_IDENTITY_TOKEN_FILE", agentidentity.DefaultTokenFile),
		"Projected ServiceAccount token, audienced to api://AzureADTokenExchange, that the controller presents as the blueprint's federated credential.")
	flags.DurationVar(&o.maxDelegationAge, "agent-identity-max-delegation-age",
		envDurationDefault("ORKA_AGENT_IDENTITY_MAX_DELEGATION_AGE", outboundaccess.DefaultMaxDelegationAgeCap),
		"Longest maxDelegationAge any Delegated agentIdentity policy may use.")
	flags.BoolVar(&o.useAuthorizationEnabled, "agent-use-authorization-enabled",
		envBool("ORKA_AGENT_USE_AUTHORIZATION_ENABLED"),
		"Require the `use` verb on an Agent before API callers create or edit Tasks, RepositoryScans, or RepositoryMonitors naming it. Pair with the agent-use ValidatingAdmissionPolicy for direct Kubernetes writes.")
}

type providerIdentityOptions struct {
	identities              string
	tokenFile               string
	useAuthorizationEnabled bool
}

func (o *providerIdentityOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.identities, "provider-identities",
		os.Getenv("ORKA_PROVIDER_IDENTITIES"),
		"JSON list of Entra workload identities that keyless Providers name in spec.auth.entra.identity: "+
			`{"tokenAudience":"api://AzureADTokenExchange","identities":[{"name":"models","tenantID":"...","clientID":"...",`+
			`"cloud":"AzurePublic","scope":"https://ai.azure.com/.default","allowedEndpoints":["https://<resource>.openai.azure.com"]}]}.`)
	flags.StringVar(&o.tokenFile, "provider-identity-token-file",
		envStringDefault("ORKA_PROVIDER_IDENTITY_TOKEN_FILE", provideridentity.DefaultTokenFile),
		"Projected ServiceAccount token, audienced to the Provider identities' tokenAudience, that the controller presents as their federated credential.")
	flags.BoolVar(&o.useAuthorizationEnabled, "provider-use-authorization-enabled",
		envBool("ORKA_PROVIDER_USE_AUTHORIZATION_ENABLED"),
		"Require the `use` verb on a Provider before API callers create a Task or create or edit an Agent naming it, or send a chat request through it. Pair with the provider-use ValidatingAdmissionPolicy for direct Kubernetes writes.")
}

type containerTaskSecretUseOptions struct {
	enabled    bool
	policyName string
}

func (o *containerTaskSecretUseOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "container-task-secret-use-authorization-enabled",
		envBool("ORKA_CONTAINER_TASK_SECRET_USE_AUTHORIZATION_ENABLED"),
		"Deliver the Secrets a container Task names only when the identity that wrote it holds the `use` verb on each Secret. Requires the container-task-secret-use ValidatingAdmissionPolicy; cannot be combined with ORKA_AGENT_DIRECT_SECRET_MOUNTS.")
	flags.StringVar(&o.policyName, "container-task-secret-use-policy-name",
		envutil.String("ORKA_CONTAINER_TASK_SECRET_USE_POLICY_NAME", controller.DefaultContainerTaskSecretUsePolicyName),
		"Name of the container Task Secret use ValidatingAdmissionPolicy and its binding, which the controller confirms before it delivers a Secret.")
}

type workerOptions struct {
	aiImage                         string
	generalImage                    string
	sessionLoaderImage              string
	aiServiceAccount                string
	vendorServiceAccount            string
	containerServiceAccount         string
	aiClusterRole                   string
	vendorClusterRole               string
	containerClusterRole            string
	roleBindingNamePrefix           string
	codeExecAllowedAppArmorProfiles string
	codeExecAllowedRuntimeClasses   string
}

func (o *workerOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.aiImage, "ai-worker-image",
		controller.DefaultAIWorkerImage, "Container image for AI worker.")
	flags.StringVar(&o.generalImage, "general-worker-image",
		controller.DefaultGeneralWorkerImage, "Container image for general worker.")
	flags.StringVar(&o.sessionLoaderImage, "session-loader-image", controller.DefaultInitImage,
		"SHA256-digest-pinned session transcript fetcher (requires BusyBox-compatible sh, cat, wget, rm, mv, and sleep).")
	flags.StringVar(&o.aiServiceAccount, "ai-worker-service-account-name",
		controller.AIWorkerServiceAccount, "ServiceAccount name for AI worker tasks.")
	flags.StringVar(&o.vendorServiceAccount, "vendor-worker-service-account-name",
		controller.VendorWorkerServiceAccount, "ServiceAccount name for vendor worker tasks.")
	flags.StringVar(&o.containerServiceAccount, "container-worker-service-account-name",
		controller.ContainerWorkerServiceAccount, "ServiceAccount name for container worker tasks.")
	flags.StringVar(&o.aiClusterRole, "ai-worker-cluster-role-name",
		controller.DefaultAIWorkerClusterRoleName, "ClusterRole name for AI worker tasks.")
	flags.StringVar(&o.vendorClusterRole, "vendor-worker-cluster-role-name",
		controller.DefaultVendorWorkerClusterRoleName, "ClusterRole name for vendor worker tasks.")
	flags.StringVar(&o.containerClusterRole, "container-worker-cluster-role-name",
		controller.DefaultContainerWorkerClusterRoleName, "ClusterRole name for container worker tasks.")
	flags.StringVar(&o.roleBindingNamePrefix, "worker-role-binding-prefix",
		os.Getenv("ORKA_WORKER_ROLE_BINDING_PREFIX"),
		"Prefix for per-namespace worker RoleBinding names. Empty uses the 'orka' prefix.")
	flags.StringVar(&o.codeExecAllowedAppArmorProfiles, "ai-worker-code-exec-allowed-apparmor-profiles", "",
		"Comma-separated localhost AppArmor profile names an Agent Secret may select for AI worker code_exec Jobs through ORKA_CODE_EXEC_K8S_APPARMOR_PROFILE.")
	flags.StringVar(&o.codeExecAllowedRuntimeClasses, "ai-worker-code-exec-allowed-runtime-classes", "",
		"Comma-separated RuntimeClass names an Agent Secret may select for AI worker code_exec Jobs through ORKA_CODE_EXEC_K8S_RUNTIME_CLASS_NAME.")
}

func registerChatFlags(flags *flag.FlagSet, o *api.ChatConfig) {
	flags.BoolVar(&o.Enabled, "chat-enabled", true, "Enable the chat endpoint.")
	flags.StringVar(&o.Provider, "chat-provider", "", "Default Provider CRD name for chat.")
	flags.StringVar(&o.Model, "chat-model", "", "Default model for chat.")
	flags.IntVar(&o.MaxIterations, "chat-max-iterations", 50, "Max tool execution loops per chat request.")
	flags.DurationVar(&o.MaxDuration, "chat-max-duration", 30*time.Minute, "Max wall-clock time per chat request.")
	flags.DurationVar(&o.ToolTimeout, "chat-tool-timeout", 60*time.Second, "Max time for a single tool execution.")
	flags.IntVar(&o.MaxConcurrent, "chat-max-concurrent", 10, "Max concurrent chat sessions.")
	flags.IntVar(&o.MaxTasksPerTurn, "chat-max-tasks-per-turn", 5, "Max tasks created per chat turn.")
	flags.IntVar(&o.MaxSessionSize, "chat-max-session-size", 500*1024,
		"Soft limit for session ConfigMap size before truncation (bytes).")
	flags.IntVar(&o.MaxPrematureEndRetries, "chat-max-premature-end-retries", 3,
		"How many times to re-prompt the coordinator with 'continue with tool_use' before accepting a "+
			"no-tool-use response as the final turn. The model must emit the GOAL_STATE sentinel on its true "+
			"final turn — see coordinatorSystemPrompt.")
}

type connectorOptions struct {
	enabled                  bool
	allowPrivateEndpointsAck string
	callbackBaseURL          string
}

func (o *connectorOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "connectors-enabled", envBool("ORKA_CONNECTORS_ENABLED"),
		"Enable per-user connector reconciliation (ConnectorProvider and Connection).")
	flags.StringVar(&o.allowPrivateEndpointsAck, "connectors-allow-private-endpoints", os.Getenv("ORKA_CONNECTORS_ALLOW_PRIVATE_ENDPOINTS"),
		"FIXTURE USE ONLY: accept private, loopback, and cluster-local connector provider and Tool endpoints, including plain HTTP Tools, "+
			"and let Tool calls, linked-account and Agent identity requests reach them. A person's or an Agent's token would be sent to such an address, so the flag takes only the literal "+
			ConnectorPrivateEndpointsAcknowledgement+" and only with a plain-http localhost --connector-callback-base-url; never enable this in production.")
	flags.StringVar(&o.callbackBaseURL, "connector-callback-base-url", os.Getenv("ORKA_CONNECTOR_CALLBACK_BASE_URL"),
		"Absolute origin the OAuth provider redirects back to for connector consent, for example https://orka.example.com. "+
			"The provider must register exactly this origin plus /api/v1/connections/callback.")
}

type githubSignInOptions struct {
	enabled      bool
	provider     string
	allowedOrgs  string
	allowedTeams string
	createHosts  bool
}

func (o *githubSignInOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "github-sign-in-enabled", false,
		"Sign people in with GitHub (orka login) and issue Orka sessions. Needs --connectors-enabled and an allow-list.")
	flags.StringVar(&o.provider, "github-sign-in-provider", "github",
		"ConnectorProvider in the watch namespace whose GitHub App signs people in; a sign-in links the person through it.")
	flags.StringVar(&o.allowedOrgs, "github-sign-in-allowed-orgs", "",
		"Comma-separated GitHub orgs whose active members may sign in.")
	flags.StringVar(&o.allowedTeams, "github-sign-in-allowed-teams", "",
		"Comma-separated org/team slugs whose active members may sign in.")
	flags.BoolVar(&o.createHosts, "github-sign-in-create-hosts", true,
		"Give each person who signs in with GitHub an agent host; false records every sign-in as declining one.")
}

type ahpOptions struct {
	enabled                    bool
	tokenMaxTTL                time.Duration
	backend                    api.AHPBackendConfig
	workspaceConnectorProvider string
}

func (o *ahpOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "enable-ahp-api", envBool("ORKA_ENABLE_AHP_API"),
		"Serve the Agent Host Protocol at /ahp and the AHP connection token routes, offering Orka's built-in runtimes as AHP agents. "+
			"Requires Task provenance admission (--task-provenance-admission-enabled or --task-provenance-admission-external).")
	flags.DurationVar(&o.tokenMaxTTL, "ahp-token-max-ttl", ahphost.DefaultMaxTokenTTL,
		"Longest lifetime an AHP connection token may be minted with.")
	flags.StringVar(&o.backend.GitCredentialSecret, "ahp-git-credential-secret", os.Getenv("ORKA_AHP_GIT_CREDENTIAL_SECRET"),
		"Secret in each AHP user's namespace whose token key clones and publishes their github.com repositories; it is never sent to another host. Without it, AHP sessions clone public repositories read-only.")
	flags.StringVar(&o.backend.WorkspaceClass, "ahp-workspace-class", os.Getenv("ORKA_AHP_WORKSPACE_CLASS"),
		"ExecutionWorkspaceClass for session-scoped AHP workspaces, so a session's files stay warm between turns. Empty publishes each write turn and starts the next from it.")
	flags.DurationVar(&o.backend.TurnTimeout, "ahp-turn-timeout", 2*time.Hour,
		"Timeout of each AHP turn's Task.")
	flags.StringVar(&o.backend.WorkspaceNamespace, "ahp-workspace-namespace",
		envutil.String("ORKA_AHP_WORKSPACE_NAMESPACE", "orka-ahp-workspaces"),
		"Namespace for AHP users' workspace Pods: git checkouts of their projects and sessions, and their terminals.")
	flags.StringVar(&o.backend.WorkspaceImage, "ahp-workspace-image", os.Getenv("ORKA_AHP_WORKSPACE_IMAGE"),
		"Digest-pinned image with sh, git and the common tools Orka's scripts run there (cat, dirname, find, grep, head, ls, mkdir, mktemp, mv, readlink, rm, sed, sleep, stat) for AHP workspaces. Empty disables workspaces and terminals.")
	flags.DurationVar(&o.backend.WorkspaceIdleTimeout, "ahp-workspace-idle-timeout", 4*time.Hour,
		"Remove an AHP workspace this long after its last use when no shell or turn runs and nothing in it is unpushed. Zero keeps workspaces until their user's last session and shell end.")
	flags.StringVar(&o.workspaceConnectorProvider, "ahp-workspace-connector-provider", os.Getenv("ORKA_AHP_WORKSPACE_CONNECTOR_PROVIDER"),
		"ConnectorProvider, in each user's namespace, whose github.com links give that user's AHP workspace read access to their private repositories. Requires --connectors-enabled. Empty keeps workspaces to public repositories.")
}

type apiServerOptions struct {
	port             int
	controllerURL    string
	dashboardEnabled bool
}

func (o *apiServerOptions) register(flags *flag.FlagSet) {
	flags.IntVar(&o.port, "api-port", 8080, "The port the REST API server binds to.")
	flags.BoolVar(&o.dashboardEnabled, "dashboard-enabled", envBool("ORKA_DASHBOARD_ENABLED"),
		"Serve the embedded web dashboard on the API port. The API, the CLI, and connector consent work without it.")
	flags.StringVar(&o.controllerURL, "controller-url", "",
		"Base URL for the controller API, used by workers. E.g. http://orka-controller.orka-system.svc:8080")
}

type nativeSessionOptions struct {
	maxBytes int
	envErr   error
}

func (o *nativeSessionOptions) register(flags *flag.FlagSet) {
	defaultMaxBytes, envErr := nativeSessionMaxBytesFromEnv()
	o.envErr = envErr
	flags.IntVar(&o.maxBytes, "native-session-max-bytes", defaultMaxBytes,
		"Maximum encoded native session bundle bytes (default 8 MiB, maximum 64 MiB).")
}

type mcpOptions struct {
	enabled       bool
	maxConcurrent int
	resourceURL   string
}

func (o *mcpOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "mcp-server-enabled", envBool("ORKA_MCP_SERVER_ENABLED"),
		"Serve the control-plane MCP endpoint at /mcp on the API port. Every tool runs with the caller's own REST API permissions.")
	flags.IntVar(&o.maxConcurrent, "mcp-max-concurrent", api.DefaultMCPMaxConcurrent,
		"Max concurrent MCP requests per API replica; waiting tools use a separate pool of half as many wait slots.")
	flags.StringVar(&o.resourceURL, "mcp-resource-url", os.Getenv("ORKA_MCP_RESOURCE_URL"),
		"External URL of the MCP endpoint, such as https://orka.example.com/mcp. With --mcp-server-enabled and OIDC, "+
			"serves OAuth protected-resource metadata naming --oidc-issuer, so MCP clients can sign in there. Requires https, or http only for localhost.")
}

type gatewayOptions struct {
	config                  gatewayruntime.Config
	taskPassCredentialsFile string
	teammateRoomLinksFile   string
	teammateRoomPolicyDir   string
}

func (o *gatewayOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.config.Enabled, "gateway-enabled", true, "Enable generic gateway reconciliation and ingress.")
	flags.IntVar(&o.config.PendingPerSession, "gateway-pending-per-session", 100,
		"Maximum pending gateway events per Session.")
	flags.IntVar(&o.config.MaxRecordsPerGateway, "gateway-max-records-per-gateway", 1000,
		"Maximum retained gateway event records per Gateway before ingress is throttled.")
	flags.IntVar(&o.config.MaxRejectedRecordsPerGateway, "gateway-max-rejected-records-per-gateway", 250,
		"Maximum retained rejected event audit records per Gateway.")
	flags.DurationVar(&o.config.EventExpiry, "gateway-event-expiry", 24*time.Hour,
		"Maximum age for queued events and delivery retries.")
	flags.DurationVar(&o.config.TerminalRetention, "gateway-terminal-retention", 30*24*time.Hour,
		"Retention for terminal gateway events and deliveries.")
	flags.DurationVar(&o.config.DeliveryTimeout, "gateway-delivery-timeout", 15*time.Second,
		"Timeout for one synchronous adapter delivery call.")
	flags.IntVar(&o.config.InterimMessagesPerTask, "gateway-interim-messages-per-task", 10,
		"Maximum distinct accepted interim gateway messages per Task.")
	flags.IntVar(&o.config.DeliveryMaxAttempts, "gateway-delivery-max-attempts", 10,
		"Maximum adapter delivery attempts before dead-lettering.")
	flags.DurationVar(&o.config.ClaimLease, "gateway-claim-lease", time.Minute,
		"Lease duration for gateway event and delivery claims.")
	flags.DurationVar(&o.config.PollInterval, "gateway-poll-interval", 500*time.Millisecond,
		"Gateway dispatcher and delivery poll interval.")
	flags.IntVar(&o.config.BatchSize, "gateway-batch-size", 25,
		"Maximum gateway events, deliveries, Session cleanup candidates, or Task cleanup receipts processed per iteration (capped at 100).")
	flags.StringVar(&o.teammateRoomPolicyDir, "teammate-room-policy-dir", "", "Mounted Secret directory for Teammate room reply checks.")
	flags.StringVar(&o.teammateRoomLinksFile, "teammate-room-links-file", "", "Operator-managed JSON array of pinned Teammate room links. Requires gateways and Teammates.")
	flags.StringVar(&o.taskPassCredentialsFile, "gateway-task-pass-credentials-file", "",
		"Controller-only mounted JSON map of Gateway UID to {endpoint,token} for task passes. Endpoint pins the trusted HTTPS origin. Never mount in workers or use delivery bearers.")
}

type storageOptions struct {
	flags          storageconfig.Flags
	usageRetention time.Duration
}

func (o *storageOptions) register(flags *flag.FlagSet) {
	o.flags.AddFlags(flags)
	flags.DurationVar(&o.usageRetention, "usage-retention", 90*24*time.Hour,
		"Retention for inactive usage reporting cohorts; 0 retains records indefinitely.")
}

type agentExecutionSnapshotOptions struct {
	keyFile           string
	secret            agentExecutionSnapshotSecretOptions
	retention         time.Duration
	retentionInterval time.Duration
}

func (o *agentExecutionSnapshotOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.keyFile, "agent-execution-snapshot-key-file", "",
		"Path to the 32-byte (raw or base64) AES-256 key encrypting immutable agent execution snapshots. "+
			"When set, executable agent Tasks freeze a write-once binding and encrypted snapshot before dispatch.")
	flags.StringVar(&o.secret.Name, "agent-execution-snapshot-secret", "",
		"Name of a chart-created Secret in the controller Pod namespace that holds the snapshot key. When set, "+
			"the controller mints a 32-byte key into it on first start and reuses it afterwards; the key file is "+
			"then the kubelet's projection of that Secret. Empty means the operator supplies the mounted key file.")
	flags.StringVar(&o.secret.Key, "agent-execution-snapshot-secret-key", "key",
		"Item inside --agent-execution-snapshot-secret that holds the key.")
	flags.DurationVar(&o.retention, "agent-execution-snapshot-retention",
		envDurationDefault("ORKA_AGENT_EXECUTION_SNAPSHOT_RETENTION", controller.DefaultAgentExecutionSnapshotRetention),
		"Minimum audit/backup retention period for encrypted execution snapshots after all references disappear.")
	flags.DurationVar(&o.retentionInterval, "agent-execution-snapshot-retention-interval",
		envDurationDefault("ORKA_AGENT_EXECUTION_SNAPSHOT_RETENTION_INTERVAL", controller.DefaultAgentExecutionSnapshotRetentionInterval),
		"Interval between reference-aware encrypted execution snapshot retention scans.")
}

type taskWebhookOptions struct {
	signingSecret    string
	signingNamespace string
	deliveryWorkers  int
}

func (o *taskWebhookOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.signingSecret, "task-webhook-signing-secret", "orka-task-webhook-signing",
		"Name of the Secret in --task-webhook-signing-namespace that holds the Ed25519 keys signing Task webhook "+
			"deliveries (items \"current\" and optional \"previous\", PEM PKCS#8). The controller creates it and "+
			"mints \"current\" when missing. Empty disables delivery: webhooks are never sent unsigned.")
	flags.IntVar(&o.deliveryWorkers, "task-webhook-delivery-workers", controller.DefaultTaskWebhookDeliveryWorkers,
		fmt.Sprintf("Task webhook attempts the controller sends at once (1-%d). Delivery runs outside Task reconciliation, "+
			"so slow receivers only delay other webhook notices once this many attempts are in flight.", controller.MaxTaskWebhookDeliveryWorkers))
	flags.StringVar(&o.signingNamespace, "task-webhook-signing-namespace", defaultTaskWebhookSigningNamespace,
		"Namespace holding --task-webhook-signing-secret. It must hold nothing else: Task and Agent secretRefs and "+
			"worker roles reach Secrets in the watch namespace, so it must differ from --watch-namespace, the "+
			"controller Pod namespace, --acp-runtime-namespace and --agent-host-namespace.")
}

type reconcileOptions struct {
	runtimePoolMaxConcurrent   int
	taskMaxConcurrent          int
	epochInterlockHold         bool
	maxTasksPerNamespace       int
	monitorCommentAssetBaseURL string
}

func (o *reconcileOptions) register(flags *flag.FlagSet) {
	registerControllerEpochInterlockFlag(flags, &o.epochInterlockHold)
	flags.IntVar(&o.runtimePoolMaxConcurrent, "runtime-pool-max-concurrent-reconciles",
		controller.DefaultRuntimePoolMaxConcurrentReconciles,
		fmt.Sprintf("Different RuntimePools the RuntimePool controller reconciles at once (1-%d); a pool is never "+
			"reconciled concurrently with itself, so concurrent cold starts publish their workloads without "+
			"queueing behind each other.", controller.MaxRuntimePoolMaxConcurrentReconciles))
	flags.IntVar(&o.taskMaxConcurrent, "task-max-concurrent-reconciles", controller.DefaultTaskMaxConcurrentReconciles,
		fmt.Sprintf("Different Tasks the Task controller reconciles at once (1-%d); a Task is never reconciled "+
			"concurrently with itself, and --max-tasks-per-namespace and coordination maxConcurrentChildren "+
			"grant slots through a resourceVersion-checked ledger, so they stay exact.", controller.MaxTaskMaxConcurrentReconciles))
	flags.IntVar(&o.maxTasksPerNamespace, "max-tasks-per-namespace", 0,
		fmt.Sprintf("Maximum admitted tasks per namespace (0 = unlimited, at most %d).", controller.MaxTaskAdmissionSlots))
	flags.StringVar(&o.monitorCommentAssetBaseURL, "repository-monitor-comment-asset-base-url",
		envLookupDefault("ORKA_REPOSITORY_MONITOR_COMMENT_ASSET_BASE_URL", controller.RepositoryMonitorDefaultCommentAssetBaseURL),
		"Public https base URL of the badge and status-panel images in repository monitor comments. "+
			"An empty or invalid value renders text labels instead of images.")
}

type acpOptions struct {
	idlePoolTTL                   time.Duration
	permissionTimeout             time.Duration
	images                        controller.ACPRuntimeImages
	runtimeNamespace              string
	maxRunningPrompts             int
	maxResidentSessions           int
	clusterDNS                    bool
	dispatchMaxConcurrentTasks    int
	e2ePromptWriteAmbiguityMarker string
	nodeSelector                  string
	tolerations                   string
	runtimeClassName              string
}

func (o *acpOptions) register(flags *flag.FlagSet) {
	flags.DurationVar(&o.idlePoolTTL, "acp-idle-pool-ttl", envDurationDefault("ORKA_ACP_IDLE_POOL_TTL", controller.DefaultACPIdlePoolTTL),
		"Scale an idle ACP RuntimePool to zero after this duration.")
	flags.DurationVar(&o.permissionTimeout, "acp-permission-timeout", envDurationDefault("ORKA_ACP_PERMISSION_TIMEOUT", 0),
		"How long an ACP runtime waits for the answer to a permission request, between 1m and 1h. "+
			"Tasks whose requester decides permission requests get at most this long to answer. Zero keeps the 5m default.")
	flags.StringVar(&o.images.Codex, "acp-codex-runtime-image", os.Getenv("ORKA_ACP_CODEX_RUNTIME_IMAGE"),
		"Codex ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flags.StringVar(&o.images.Claude, "acp-claude-runtime-image", os.Getenv("ORKA_ACP_CLAUDE_RUNTIME_IMAGE"),
		"Claude ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flags.StringVar(&o.images.Copilot, "acp-copilot-runtime-image", os.Getenv("ORKA_ACP_COPILOT_RUNTIME_IMAGE"),
		"Copilot ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flags.StringVar(&o.images.Opencode, "acp-opencode-runtime-image", os.Getenv("ORKA_ACP_OPENCODE_RUNTIME_IMAGE"),
		"OpenCode ACP runtime image with a tag or SHA256 digest. Tags resolve to digests at startup.")
	flags.StringVar(&o.runtimeNamespace, "acp-runtime-namespace", envutil.String("ORKA_ACP_RUNTIME_NAMESPACE", "orka-runtimes"),
		"Physical namespace for managed ACP runtime Pods.")
	flags.IntVar(&o.maxRunningPrompts, "acp-runtime-pool-max-running-prompts", int(corev1alpha1.DefaultRuntimePoolMaxRunningPrompts),
		"Concurrent prompts each new built-in runtime RuntimePool runs (1-1000, at most --acp-runtime-pool-max-resident-sessions).")
	flags.BoolVar(&o.clusterDNS, "acp-runtime-pool-cluster-dns", false,
		"Give ACP runtime Pods the cluster DNS resolver and allow their DNS egress to kube-dns. Off by default: runtime Pods "+
			"have no resolver and reach the controller API and provider proxy through host aliases. Turning this on re-opens "+
			"recursive DNS from runtime Pods, so any process in them can send data to an outside nameserver through lookups. "+
			"Enable it only when --controller-url uses a short Service name or an operator-added egress route is reached by "+
			"host name. Changing it rolls every RuntimePool through drain and replacement.")
	flags.IntVar(&o.maxResidentSessions, "acp-runtime-pool-max-resident-sessions", int(corev1alpha1.DefaultRuntimePoolMaxResidentSessions),
		"Resident RuntimeSessions each new built-in runtime RuntimePool keeps (1-1000).")
	flags.IntVar(&o.dispatchMaxConcurrentTasks, "acp-dispatch-max-concurrent-tasks", controller.DefaultACPDispatchWorkers,
		"Agent Tasks the controller runs through ACP runtimes at once across all RuntimePools (1-1000). A coordinator waiting on ACP child Tasks keeps its place.")
	flags.StringVar(&o.e2ePromptWriteAmbiguityMarker, "acp-e2e-prompt-write-ambiguity-marker", os.Getenv("ORKA_ACP_E2E_PROMPT_WRITE_AMBIGUITY_MARKER"),
		"Test-only exact prompt marker that aborts a fully validated ACP prompt request before acceptance is recorded.")
	flags.StringVar(&o.nodeSelector, "acp-runtime-node-selector", os.Getenv("ORKA_ACP_RUNTIME_NODE_SELECTOR"),
		"Comma-separated key=value node selector merged into built-in RuntimePool Pods. kubernetes.io/os=linux is always kept and cannot be overridden.")
	flags.StringVar(&o.tolerations, "acp-runtime-tolerations", os.Getenv("ORKA_ACP_RUNTIME_TOLERATIONS"),
		"JSON array of Kubernetes tolerations added to built-in RuntimePool Pods.")
	flags.StringVar(&o.runtimeClassName, "acp-runtime-class-name", os.Getenv("ORKA_ACP_RUNTIME_CLASS_NAME"),
		"RuntimeClass name set on built-in RuntimePool Pods. Empty uses the cluster default.")
}

type acpProviderProxyOptions struct {
	namespace     string
	baseURL       string
	podLabels     string
	tokenFile     string
	entraIdentity string
}

func (o *acpProviderProxyOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.namespace, "acp-provider-proxy-namespace", os.Getenv("ORKA_ACP_PROVIDER_PROXY_NAMESPACE"),
		"Namespace containing the approved credential-injecting provider proxy.")
	flags.StringVar(&o.baseURL, "acp-provider-proxy-base-url", os.Getenv("ORKA_ACP_PROVIDER_PROXY_BASE_URL"),
		"Cluster-local base URL of the authenticated provider proxy boundary.")
	flags.StringVar(&o.podLabels, "acp-provider-proxy-pod-labels", envutil.String("ORKA_ACP_PROVIDER_PROXY_POD_LABELS", "orka.ai/network-role=provider-auth-proxy"),
		"Comma-separated exact Pod labels selected by RuntimePool provider-proxy egress policy.")
	flags.StringVar(&o.tokenFile, "acp-provider-proxy-token-file", os.Getenv("ORKA_ACP_PROVIDER_PROXY_TOKEN_FILE"),
		"Mounted file containing the authenticated provider proxy bearer token.")
	flags.StringVar(&o.entraIdentity, "acp-provider-proxy-entra-identity", os.Getenv("ORKA_ACP_PROVIDER_PROXY_ENTRA_IDENTITY"),
		"Entra identity the provider auth proxy authenticates its Azure OpenAI upstream with. While set, built-in claude agent Tasks are refused, because that upstream does not serve the Anthropic Messages API.")
}

type acpToolboxOptions struct {
	enabled           bool
	allowedRegistries string
	imagePullSecrets  string
	nodeSelector      string
	mountMethod       string
	skillsEnabled     bool
}

func (o *acpToolboxOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "acp-toolboxes-enabled", strings.EqualFold(os.Getenv("ORKA_ACP_TOOLBOXES_ENABLED"), "true"),
		"Allow built-in Agents to declare runtime.toolboxes (read-only tool images bound into runtime Pods). Off by default.")
	flags.StringVar(&o.allowedRegistries, "acp-toolbox-allowed-registries", os.Getenv("ORKA_ACP_TOOLBOX_ALLOWED_REGISTRIES"),
		"Comma-separated registry hosts or host/path prefixes toolbox images may come from. Empty allows nothing.")
	flags.StringVar(&o.imagePullSecrets, "acp-toolbox-image-pull-secrets", os.Getenv("ORKA_ACP_TOOLBOX_IMAGE_PULL_SECRETS"),
		"Comma-separated Secret names in the runtime namespace added to runtime Pod imagePullSecrets when toolboxes are bound.")
	flags.StringVar(&o.nodeSelector, "acp-toolbox-node-selector", os.Getenv("ORKA_ACP_TOOLBOX_NODE_SELECTOR"),
		"Comma-separated key=value node selector merged into runtime Pods that bind toolboxes.")
	flags.StringVar(&o.mountMethod, "acp-toolbox-mount-method", envutil.String("ORKA_ACP_TOOLBOX_MOUNT_METHOD", string(controller.ACPToolboxMountCopy)),
		"How toolbox files reach runtime Pods: copy (init-container copier, every Kubernetes version) or imageVolume (Kubernetes 1.36+ with containerd 2.2+ or CRI-O 1.33+).")
	flags.BoolVar(&o.skillsEnabled, "acp-skills-enabled", strings.EqualFold(os.Getenv("ORKA_ACP_SKILLS_ENABLED"), "true"),
		"Allow built-in Agents to declare runtime.skills (Agent Skills read from digest-pinned images). Off by default; requires --acp-toolboxes-enabled, whose registry allowlist, pull secrets, node selector, and mount method skills reuse.")
}

type oidcOptions struct {
	issuer          string
	audience        string
	jwksURL         string
	allowedSubjects string
	namespace       string
	scopes          string
}

func (o *oidcOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.issuer, "oidc-issuer", os.Getenv("ORKA_OIDC_ISSUER"),
		"OIDC issuer URL for authenticating external API requests. Requires --oidc-audience when set.")
	flags.StringVar(&o.audience, "oidc-audience", os.Getenv("ORKA_OIDC_AUDIENCE"),
		"OIDC audience expected in external API bearer tokens. Requires --oidc-issuer when set.")
	flags.StringVar(&o.jwksURL, "oidc-jwks-url", os.Getenv("ORKA_OIDC_JWKS_URL"),
		"Optional OIDC JWKS URL. When empty, it is discovered from the issuer metadata.")
	flags.StringVar(&o.allowedSubjects, "oidc-allowed-subjects", os.Getenv("ORKA_OIDC_ALLOWED_SUBJECTS"),
		"Comma-separated OIDC subject allowlist patterns. Required when OIDC is enabled; supports shell-style wildcards.")
	flags.StringVar(&o.namespace, "oidc-namespace", os.Getenv("ORKA_OIDC_NAMESPACE"),
		"Namespace assigned to authorized OIDC callers for namespace isolation. Defaults to default.")
	flags.StringVar(&o.scopes, "oidc-scopes", os.Getenv("ORKA_OIDC_SCOPES"),
		"Space- or comma-separated OAuth scopes clients request when they sign in with OIDC, advertised to the CLI and to MCP clients. "+
			"Empty lets the CLI choose and has MCP clients request openid profile email offline_access.")
}

type contextTokenOptions struct {
	profile          string
	issuer           string
	audience         string
	jwksURL          string
	headers          string
	authz            api.ContextTokenAuthorizationConfigOptions
	ttsEndpoint      string
	ttsAudience      string
	ttsTimeout       string
	ttsTokenSource   string
	subjectTokenType string
	childScope       string
	outboundScope    string
	childTokenTTL    string
	toolTokenTTL     string
}

func (o *contextTokenOptions) register(flags *flag.FlagSet) {
	o.registerVerification(flags)
	o.registerAuthorization(flags)
	o.registerExchange(flags)
}

func (o *contextTokenOptions) registerVerification(flags *flag.FlagSet) {
	flags.StringVar(&o.profile, "context-token-profile", os.Getenv("ORKA_CONTEXT_TOKEN_PROFILE"),
		"Context-token profile for external API requests (supported: transaction-token).")
	flags.StringVar(&o.issuer, "context-token-issuer", os.Getenv("ORKA_CONTEXT_TOKEN_ISSUER"),
		"Context-token issuer URL. Requires --context-token-profile and --context-token-audience when set.")
	flags.StringVar(&o.audience, "context-token-audience", os.Getenv("ORKA_CONTEXT_TOKEN_AUDIENCE"),
		"Context-token audience expected in external API tokens. "+
			"Requires --context-token-profile and --context-token-issuer when set.")
	flags.StringVar(&o.jwksURL, "context-token-jwks-url", os.Getenv("ORKA_CONTEXT_TOKEN_JWKS_URL"),
		"Optional context-token JWKS URL. For transaction-token, defaults to <issuer>/.well-known/jwks.json.")
	flags.StringVar(&o.headers, "context-token-headers", os.Getenv("ORKA_CONTEXT_TOKEN_HEADERS"),
		"Comma-separated context-token headers. Use Header for raw tokens or Header:Scheme for scheme-prefixed "+
			"tokens (default for transaction-token: Txn-Token; bearer opt-in: Txn-Token,Authorization:Bearer).")
}

func (o *contextTokenOptions) registerAuthorization(flags *flag.FlagSet) {
	flags.StringVar(&o.authz.Mode, "context-token-authz-mode", os.Getenv("ORKA_CONTEXT_TOKEN_AUTHZ_MODE"),
		"Context-token authorization mode: off, audit, or enforce. Empty defaults to off.")
	flags.StringVar(&o.authz.TaskCreateScopes, "context-token-task-create-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_CREATE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task creation. Defaults to orka:tasks:create.")
	flags.StringVar(&o.authz.TaskReadScopes, "context-token-task-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Task reads and related data. Defaults to orka:tasks:get.")
	flags.StringVar(&o.authz.TaskListScopes, "context-token-task-list-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_LIST_SCOPES"),
		"Comma-separated context-token scopes that authorize Task listing. Defaults to orka:tasks:list.")
	flags.StringVar(&o.authz.TaskDeleteScopes, "context-token-task-delete-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_DELETE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task deletion. Defaults to orka:tasks:delete.")
	flags.StringVar(&o.authz.TaskUpdateScopes, "context-token-task-update-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TASK_UPDATE_SCOPES"),
		"Comma-separated context-token scopes that authorize Task-adjacent mutations. Defaults to orka:tasks:update.")
	flags.StringVar(&o.authz.ToolReadScopes, "context-token-tool-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Tool reads. Defaults to orka:tools:read.")
	flags.StringVar(&o.authz.ToolUseScopes, "context-token-tool-use-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_USE_SCOPES"),
		"Comma-separated context-token scopes that authorize Orka-managed tool execution. Defaults to orka:tools:use.")
	flags.StringVar(&o.authz.ProviderUseScopes, "context-token-provider-use-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_PROVIDER_USE_SCOPES"),
		"Comma-separated context-token scopes that authorize model provider use and listing. Defaults to orka:providers:use.")
	flags.StringVar(&o.authz.SecretReadScopes, "context-token-secret-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECRET_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Secret metadata reads. Defaults to orka:secrets:read.")
	flags.StringVar(&o.authz.SecretCredentialReadScopes, "context-token-secret-credential-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECRET_CREDENTIAL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize using Secret data or ServiceAccount tokens "+
			"as outbound credentials. Defaults to orka:secrets:credentials:read.")
	flags.StringVar(&o.authz.ConfigMapReadScopes, "context-token-configmap-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONFIGMAP_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize ConfigMap reads used as operation inputs. "+
			"Defaults to orka:configmaps:read.")
	flags.StringVar(&o.authz.AgentReadScopes, "context-token-agent-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_AGENT_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Agent reads. Defaults to orka:agents:read.")
	flags.StringVar(&o.authz.AgentWriteScopes, "context-token-agent-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_AGENT_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize Agent writes. Defaults to orka:agents:write.")
	flags.StringVar(&o.authz.MemoryReadScopes, "context-token-memory-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MEMORY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize memory reads. Defaults to orka:memory:read.")
	flags.StringVar(&o.authz.MemoryWriteScopes, "context-token-memory-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MEMORY_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize memory writes. Defaults to orka:memory:write.")
	flags.StringVar(&o.authz.SessionReadScopes, "context-token-session-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SESSION_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize session reads. Defaults to orka:sessions:read.")
	flags.StringVar(&o.authz.SessionWriteScopes, "context-token-session-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SESSION_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize session writes. Defaults to orka:sessions:write.")
	flags.StringVar(&o.authz.SecurityReadScopes, "context-token-security-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECURITY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize security scan reads. Defaults to orka:security:read.")
	flags.StringVar(&o.authz.SecurityWriteScopes, "context-token-security-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SECURITY_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize security scan writes. Defaults to orka:security:write.")
	flags.StringVar(&o.authz.MonitorReadScopes, "context-token-monitor-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor reads. Defaults to orka:monitors:read.")
	flags.StringVar(&o.authz.MonitorWriteScopes, "context-token-monitor-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor writes. Defaults to orka:monitors:write.")
	flags.StringVar(&o.authz.MonitorOperateScopes, "context-token-monitor-operate-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_MONITOR_OPERATE_SCOPES"),
		"Comma-separated context-token scopes that authorize repository monitor operations. "+
			"Defaults to orka:monitors:operate.")
	flags.StringVar(&o.authz.SkillReadScopes, "context-token-skill-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SKILL_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize Skill reads. Defaults to orka:skills:read.")
	flags.StringVar(&o.authz.SkillWriteScopes, "context-token-skill-write-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_SKILL_WRITE_SCOPES"),
		"Comma-separated context-token scopes that authorize Skill writes. Defaults to orka:skills:write.")
	flags.StringVar(&o.authz.GatewayReadScopes, "context-token-gateway-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_GATEWAY_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize gateway reads. Defaults to orka:gateways:read.")
	flags.StringVar(&o.authz.GatewayOperateScopes, "context-token-gateway-operate-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_GATEWAY_OPERATE_SCOPES"),
		"Comma-separated context-token scopes that authorize delivery retries. Defaults to orka:gateways:operate.")
	flags.StringVar(&o.authz.ConnectorReadScopes, "context-token-connector-read-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONNECTOR_READ_SCOPES"),
		"Comma-separated context-token scopes that authorize reading a person's own connector Connections. "+
			"Defaults to orka:connectors:read.")
	flags.StringVar(&o.authz.ConnectorManageScopes, "context-token-connector-manage-scopes",
		os.Getenv("ORKA_CONTEXT_TOKEN_CONNECTOR_MANAGE_SCOPES"),
		"Comma-separated context-token scopes that authorize linking, updating, and disconnecting a person's own connector Connections. "+
			"Defaults to orka:connectors:manage.")
}

func (o *contextTokenOptions) registerExchange(flags *flag.FlagSet) {
	flags.StringVar(&o.ttsEndpoint, "context-token-tts-endpoint", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_ENDPOINT"),
		"Exact transaction-token TTS OAuth endpoint for optional token exchange/replacement.")
	flags.StringVar(&o.ttsAudience, "context-token-tts-audience", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_AUDIENCE"),
		"Audience to request from transaction-token TTS exchanges.")
	flags.StringVar(&o.ttsTimeout, "context-token-tts-timeout", os.Getenv("ORKA_CONTEXT_TOKEN_TTS_TIMEOUT"),
		"Timeout for transaction-token TTS exchanges. Defaults to 5s when TTS is enabled.")
	flags.StringVar(&o.ttsTokenSource, "context-token-tts-token-source",
		os.Getenv("ORKA_CONTEXT_TOKEN_TTS_TOKEN_SOURCE"),
		"Subject token source for transaction-token TTS exchanges: serviceAccount, incoming, or none.")
	flags.StringVar(&o.subjectTokenType, "context-token-subject-token-type",
		os.Getenv("ORKA_CONTEXT_TOKEN_SUBJECT_TOKEN_TYPE"),
		"Subject token type for worker-side transaction-token TTS exchanges. Defaults from token source when empty.")
	flags.StringVar(&o.childScope, "context-token-child-scope", os.Getenv("ORKA_CONTEXT_TOKEN_CHILD_SCOPE"),
		"Scope workers request for child delegated TxTokens when TTS is configured.")
	flags.StringVar(&o.outboundScope, "context-token-outbound-scope",
		os.Getenv("ORKA_CONTEXT_TOKEN_OUTBOUND_SCOPE"),
		"Scope workers request for outbound HTTP Tool TxTokens when TTS is configured.")
	flags.StringVar(&o.childTokenTTL, "context-token-child-token-ttl",
		os.Getenv("ORKA_CONTEXT_TOKEN_CHILD_TOKEN_TTL"),
		"Requested TTL for child delegation TxTokens. Defaults to 5m when TTS is enabled.")
	flags.StringVar(&o.toolTokenTTL, "context-token-tool-token-ttl",
		os.Getenv("ORKA_CONTEXT_TOKEN_TOOL_TOKEN_TTL"),
		"Requested TTL for outbound tool TxTokens. Defaults to 2m when TTS is enabled.")
}

type outboundAccessOptions struct {
	trustedGatewayServices       string
	trustedTokenEndpointServices string
}

func (o *outboundAccessOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.trustedGatewayServices, "outbound-access-trusted-gateway-services",
		os.Getenv("ORKA_OUTBOUND_ACCESS_TRUSTED_GATEWAY_SERVICES"),
		"Comma-separated exact namespace/name:port Service references allowed for cross-namespace outbound gateways.")
	flags.StringVar(&o.trustedTokenEndpointServices, "outbound-access-trusted-token-endpoint-services",
		os.Getenv("ORKA_OUTBOUND_ACCESS_TRUSTED_TOKEN_ENDPOINT_SERVICES"),
		"Comma-separated exact namespace/name:port Service references allowed for cross-namespace token endpoints.")
}

type telemetryOptions struct {
	enabled                bool
	runtimeCollectorEgress bool
}

func (o *telemetryOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "enable-telemetry", false,
		"Enable OpenTelemetry tracing and metrics. Configure endpoint via OTEL_EXPORTER_OTLP_ENDPOINT env var.")
	flags.BoolVar(&o.enabled, "enable-tracing", false,
		"Alias for --enable-telemetry; enables OpenTelemetry traces and metrics.")
	flags.BoolVar(&o.runtimeCollectorEgress, "runtime-telemetry-collector-egress",
		strings.EqualFold(os.Getenv("ORKA_RUNTIME_TELEMETRY_COLLECTOR_EGRESS"), "true"),
		"Admit the OTLP collector endpoints projected into ACP supervisors to the egress allowlist of "+
			"gateway-enforced native runtimes (Agent Substrate). Requires --enable-telemetry and absolute "+
			"http(s) collector URLs with fully qualified DNS hosts.")
}

type agentHostOptions struct {
	enabled             bool
	namespace           string
	agentImage          string
	controllerPodLabels string
}

func (o *agentHostOptions) register(flags *flag.FlagSet) {
	flags.BoolVar(&o.enabled, "enable-agent-hosts", envBool("ORKA_ENABLE_AGENT_HOSTS"),
		"Enable AgentHost and AgentHostTemplate: long-lived, single-user agent hosts on Orka-owned Pods.")
	flags.StringVar(&o.namespace, "agent-host-namespace",
		envutil.String("ORKA_AGENT_HOST_NAMESPACE", "orka-agent-hosts"),
		"Namespace for agent-host Pods, volumes, NetworkPolicies and Secrets; must differ from --watch-namespace.")
	flags.StringVar(&o.agentImage, "agent-host-agent-image", os.Getenv("ORKA_AGENT_HOST_AGENT_IMAGE"),
		"Digest-pinned image with the orka-host-agent binary, normally the controller image; required with --enable-agent-hosts.")
	flags.StringVar(&o.controllerPodLabels, "agent-host-controller-pod-labels",
		envutil.String("ORKA_AGENT_HOST_CONTROLLER_POD_LABELS", "orka.ai/network-role=controller"),
		"Comma-separated key=value labels of the controller Pods that may read agent-host status.")
}

type startupConfig struct {
	mode                     executionmode.Mode
	provenanceProtected      bool
	managerAdmissionEnabled  bool
	teammateOwners           *teammate.Registry
	teammateEvidenceCallers  []string
	agentIdentity            agentidentity.Config
	agentIdentitySource      *agentidentity.Source
	serviceAccount           outboundaccess.ReservedServiceAccount
	serviceAccountErr        error
	providerIdentityVerifier controller.ProviderIdentityVerifier
	providerIdentityTokens   api.ProviderIdentityTokenSource
	namespaceObservers       api.NamespaceIsolationObservers
	identityAuditLog         logr.Logger
	storage                  *storageconfig.Config
	substrateMCPRouter       *worker.SubstrateMCPRouter
	contextTokens            api.ContextTokenConfig
	contextTokenAuthz        api.ContextTokenAuthorizationConfig
	contextTokenTTS          api.ContextTokenTTSConfig
	outboundTrust            outboundaccess.TrustConfig
	verificationProfiles     *security.VerificationProfileCatalog
}

func resolveVerificationProfiles(config *startupConfig) {
	catalog, err := security.DefaultVerificationProfileCatalogFromEnv()
	if err != nil {
		setupLog.Error(err, "invalid verification profile catalog configuration")
		os.Exit(1)
	}
	config.verificationProfiles = catalog
}

func resolveSessionOptions(options *controllerOptions) {
	options.nativeSessions.maxBytes, options.nativeSessions.envErr = effectiveNativeSessionMaxBytes(flag.CommandLine, options.nativeSessions.maxBytes, options.nativeSessions.envErr)
	if options.nativeSessions.envErr != nil {
		setupLog.Error(options.nativeSessions.envErr, "invalid native session size configuration")
		os.Exit(1)
	}
	if err := controller.ValidateACPWorkspaceDefaultSuspendAfterDetach(options.workspaces.defaultSuspendAfterDetach); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --acp-workspace-default-suspend-after-detach: %v\n", err)
		os.Exit(1)
	}
}

func resolveIdentities(options *controllerOptions, config *startupConfig) {
	config.provenanceProtected = options.provenance.enabled || options.provenance.external
	teammateOwners, err := options.teammates.registry(options.oidc.issuer, options.oidc.audience, config.provenanceProtected)
	if err != nil {
		setupLog.Error(err, "invalid Teammate configuration")
		os.Exit(1)
	}
	config.teammateOwners = teammateOwners
	resolveAgentIdentity(options, config)
	resolveProviderIdentities(options, config)
	if config.agentIdentity.Entra != nil {
		config.agentIdentitySource = &agentidentity.Source{
			Config: config.agentIdentity,
			Entra: &agentidentity.EntraIssuer{
				Config:     *config.agentIdentity.Entra,
				Credential: agentidentity.FileCredential(options.agentIdentity.tokenFile),
			},
		}
	}
}

func resolveAgentIdentity(options *controllerOptions, config *startupConfig) {
	config.agentIdentity = agentidentity.Config{AgentUseAuthorization: options.agentIdentity.useAuthorizationEnabled}
	options.agentIdentity.entraTenantID = strings.TrimSpace(options.agentIdentity.entraTenantID)
	options.agentIdentity.entraBlueprintClientID = strings.TrimSpace(options.agentIdentity.entraBlueprintClientID)
	if options.agentIdentity.entraTenantID != "" || options.agentIdentity.entraBlueprintClientID != "" {
		config.agentIdentity.Entra = &agentidentity.EntraConfig{
			TenantID: options.agentIdentity.entraTenantID, BlueprintClientID: options.agentIdentity.entraBlueprintClientID,
			Authority: strings.TrimSpace(options.agentIdentity.entraAuthority),
		}
	}
	if err := config.agentIdentity.Validate(); err != nil {
		setupLog.Error(err, "invalid agent identity configuration")
		os.Exit(1)
	}
	if err := validateAgentIdentityProvenance(config.agentIdentity, config.provenanceProtected); err != nil {
		setupLog.Error(err, "invalid agent identity configuration")
		os.Exit(1)
	}
	config.serviceAccount, config.serviceAccountErr = currentServiceAccount()
	if config.serviceAccountErr != nil && config.agentIdentity.Entra != nil {
		setupLog.Error(config.serviceAccountErr, "agent identities require the controller to know its own ServiceAccount")
		os.Exit(1)
	}
}

func resolveProviderIdentities(options *controllerOptions, config *startupConfig) {
	providerIdentityConfig, err := provideridentity.Parse(options.providerIdentity.identities)
	if err != nil {
		setupLog.Error(err, "invalid Provider identity configuration")
		os.Exit(1)
	}
	if config.serviceAccountErr != nil && len(providerIdentityConfig.Identities) > 0 {
		setupLog.Error(config.serviceAccountErr, "Provider identities require the controller to know its own ServiceAccount")
		os.Exit(1)
	}
	providerIdentitySource, err := provideridentity.NewSource(providerIdentityConfig, entraclient.FileCredential(options.providerIdentity.tokenFile))
	if err != nil {
		setupLog.Error(err, "invalid Provider identity configuration")
		os.Exit(1)
	}
	if providerIdentitySource != nil {
		config.providerIdentityVerifier = providerIdentitySource
		config.providerIdentityTokens = providerIdentitySource
	}
}

func resolveControllerMode(options *controllerOptions, config *startupConfig) {
	mode, err := executionmode.Parse(options.isolation.controllerMode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	config.mode = mode
}

func runUpgradeDrainTrigger(options *controllerOptions) bool {
	if handled, err := controller.RunACPUpgradeDrainTriggerMode(context.Background(), options.upgradeDrain); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "ACP planned-upgrade drain trigger failed")
			os.Exit(1)
		}
		return true
	}
	return false
}

func validateInstallation(options *controllerOptions, config *startupConfig) {
	sessionLoaderImage, loaderImageErr := normalizeSessionLoaderImage(options.workers.sessionLoaderImage)
	if loaderImageErr != nil {
		fmt.Fprintln(os.Stderr, loaderImageErr)
		os.Exit(1)
	}
	options.workers.sessionLoaderImage = sessionLoaderImage
	validateNamespaces(options, config)
	validateConcurrency(options)
	validateControllerAuthority(options)
	validateKeyAndCertificateOptions(options)
}

func validateNamespaces(options *controllerOptions, config *startupConfig) {
	options.isolation.watchNamespace = strings.TrimSpace(options.isolation.watchNamespace)
	if options.isolation.watchNamespace == "" {
		fmt.Fprintln(os.Stderr, "--watch-namespace is required; controllers cannot use a cluster-wide watch")
		os.Exit(1)
	}
	options.upgradeDrain.WatchNamespace = options.isolation.watchNamespace
	if !options.isolation.enforceNamespaces {
		fmt.Fprintln(os.Stderr, "--enforce-namespace-isolation=true is required for a static controller installation")
		os.Exit(1)
	}
	if err := validateAgentHostConfig(options.agentHosts.enabled, options.agentHosts.namespace, options.agentHosts.agentImage,
		options.isolation.watchNamespace, options.acp.runtimeNamespace, currentPodNamespace()); err != nil {
		setupLog.Error(err, "invalid agent host configuration")
		os.Exit(1)
	}
	if err := validateTaskWebhookSigningNamespace(options.taskWebhooks.signingSecret, options.taskWebhooks.signingNamespace,
		options.isolation.watchNamespace, currentPodNamespace(), options.acp.runtimeNamespace, options.agentHosts.namespace); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	namespaceIsolationObservers, err := api.ParseNamespaceIsolationObservers(options.isolation.namespaceObservers,
		namespaceIsolationObserverReservedNamespaces(options.isolation.watchNamespace, currentPodNamespace(), options.acp.runtimeNamespace,
			options.agentHosts.namespace, options.ahp.backend.WorkspaceNamespace, options.providerProxy.namespace,
			options.taskWebhooks.signingSecret, options.taskWebhooks.signingNamespace)...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	config.namespaceObservers = namespaceIsolationObservers
	if config.namespaceObservers.Len() > 0 {
		setupLog.Info("namespace isolation observers may read observer-readable Task routes in the watched namespace",
			"observers", config.namespaceObservers.Usernames())
	}
}

func validateConcurrency(options *controllerOptions) {
	if options.taskWebhooks.deliveryWorkers < 1 || options.taskWebhooks.deliveryWorkers > controller.MaxTaskWebhookDeliveryWorkers {
		fmt.Fprintf(os.Stderr, "invalid --task-webhook-delivery-workers %d: must be between 1 and %d\n",
			options.taskWebhooks.deliveryWorkers, controller.MaxTaskWebhookDeliveryWorkers)
		os.Exit(1)
	}
	if options.reconcile.runtimePoolMaxConcurrent < 1 || options.reconcile.runtimePoolMaxConcurrent > controller.MaxRuntimePoolMaxConcurrentReconciles {
		fmt.Fprintf(os.Stderr, "invalid --runtime-pool-max-concurrent-reconciles %d: must be between 1 and %d\n",
			options.reconcile.runtimePoolMaxConcurrent, controller.MaxRuntimePoolMaxConcurrentReconciles)
		os.Exit(1)
	}
	if options.reconcile.taskMaxConcurrent < 1 || options.reconcile.taskMaxConcurrent > controller.MaxTaskMaxConcurrentReconciles {
		fmt.Fprintf(os.Stderr, "invalid --task-max-concurrent-reconciles %d: must be between 1 and %d\n",
			options.reconcile.taskMaxConcurrent, controller.MaxTaskMaxConcurrentReconciles)
		os.Exit(1)
	}
}

func validateControllerAuthority(options *controllerOptions) {
	if !options.manager.leaderElection {
		fmt.Fprintln(os.Stderr, "--leader-elect=true is required for an isolated controller installation")
		os.Exit(1)
	}
	if len(splitCommaList(options.isolation.controllerUsernames)) == 0 {
		fmt.Fprintln(os.Stderr, "--execution-mode-controller-usernames must contain at least one exact username")
		os.Exit(1)
	}
}

func validateKeyAndCertificateOptions(options *controllerOptions) {
	if err := validateAgentExecutionSnapshotOptions(
		options.snapshots.keyFile,
		options.snapshots.retention,
		options.snapshots.retentionInterval,
	); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := validateAgentExecutionSnapshotSecretOptions(options.snapshots.secret); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := validateWebhookCertRotationOptions(options.webhookCerts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func applyWorkerServiceAccountDefaults(options *controllerOptions) {
	if options.workers.aiServiceAccount == "" {
		options.workers.aiServiceAccount = controller.AIWorkerServiceAccount
	}
	if options.workers.vendorServiceAccount == "" {
		options.workers.vendorServiceAccount = controller.VendorWorkerServiceAccount
	}
	if options.workers.containerServiceAccount == "" {
		options.workers.containerServiceAccount = controller.ContainerWorkerServiceAccount
	}
	if len(workerenv.SplitCSV(options.provenance.trustedServiceAccounts)) == 0 {
		options.provenance.trustedServiceAccounts = strings.Join([]string{
			options.workers.aiServiceAccount,
			options.workers.vendorServiceAccount,
		}, ",")
	}
	api.SetWorkerServiceAccountNames(orkaadmission.WorkerServiceAccountNames(
		workerenv.SplitCSV(options.provenance.trustedServiceAccounts),
		[]string{options.workers.aiServiceAccount, options.workers.vendorServiceAccount}))
}

func loadStorageConfig(options *controllerOptions, config *startupConfig) {
	config.identityAuditLog = agentIdentityAuditLogger(options.logging)
	setupLog.Info("configured isolated controller mode", "mode", config.mode, "namespace", options.isolation.watchNamespace)
	storageConfig, err := options.storage.flags.Load()
	if err != nil {
		setupLog.Error(err, "invalid storage configuration")
		os.Exit(1)
	}
	config.storage = storageConfig
}

func resolveSubstrate(options *controllerOptions, config *startupConfig) {
	options.substrate.config.CleanupPolicy = corev1alpha1.WorkspaceCleanupPolicy(options.substrate.cleanupPolicy)
	options.substrate.config.EnableTelemetry = options.telemetry.enabled
	if err := controller.ValidateRuntimeTelemetryCollectorEgress(options.telemetry.enabled, options.telemetry.runtimeCollectorEgress, os.Getenv); err != nil {
		setupLog.Error(err, "invalid runtime telemetry collector egress configuration")
		os.Exit(1)
	}
	options.substrate.config = options.substrate.config.WithDefaults()
	if err := validateSubstrateStartupConfig(options.substrate.mcpToolsEnabled, options.substrate.config, options.substrate.configErr); err != nil {
		setupLog.Error(err, "invalid substrate configuration")
		os.Exit(1)
	}
	if options.substrate.mcpToolsEnabled {
		routerHTTP, err := workspace.NewSubstrateRouterHTTPClient(options.substrate.config.WorkspaceClientConfig())
		if err != nil {
			setupLog.Error(err, "invalid substrate router client configuration")
			os.Exit(1)
		}
		router, err := worker.NewSubstrateMCPRouter(options.substrate.config.RouterURL, routerHTTP)
		if err != nil {
			setupLog.Error(err, "invalid substrate router configuration")
			os.Exit(1)
		}
		config.substrateMCPRouter = router
	}
}

func resolveContextTokens(options *controllerOptions, config *startupConfig) {
	contextTokenConfig, err := api.NewContextTokenConfig(
		options.contextTokens.profile,
		options.contextTokens.issuer,
		options.contextTokens.audience,
		options.contextTokens.jwksURL,
		options.contextTokens.headers,
	)
	if err != nil {
		setupLog.Error(err, "invalid context token configuration")
		os.Exit(1)
	}
	config.contextTokens = contextTokenConfig
	contextTokenAuthzConfig, err := api.NewContextTokenAuthorizationConfig(options.contextTokens.authz)
	if err != nil {
		setupLog.Error(err, "invalid context token authorization configuration")
		os.Exit(1)
	}
	config.contextTokenAuthz = contextTokenAuthzConfig
	contextTokenTTSConfig, err := api.NewContextTokenTTSConfig(
		options.contextTokens.ttsEndpoint,
		options.contextTokens.ttsAudience,
		options.contextTokens.ttsTimeout,
		options.contextTokens.ttsTokenSource,
		options.contextTokens.childTokenTTL,
		options.contextTokens.toolTokenTTL,
	)
	if err != nil {
		setupLog.Error(err, "invalid context token TTS configuration")
		os.Exit(1)
	}
	config.contextTokenTTS = contextTokenTTSConfig
}

func resolveOutboundTrust(options *controllerOptions, config *startupConfig) {
	trustedGateways, err := outboundaccess.ParseTrustedServiceReferences(options.outboundAccess.trustedGatewayServices)
	if err != nil {
		setupLog.Error(err, "invalid trusted outbound gateway Service references")
		os.Exit(1)
	}
	trustedTokenEndpoints, err := outboundaccess.ParseTrustedServiceReferences(options.outboundAccess.trustedTokenEndpointServices)
	if err != nil {
		setupLog.Error(err, "invalid trusted token endpoint Service references")
		os.Exit(1)
	}
	config.outboundTrust = outboundaccess.TrustConfig{
		Gateways:       trustedGateways,
		TokenEndpoints: trustedTokenEndpoints,
		PlatformServiceAccounts: outboundaccess.PlatformServiceAccountSet(
			splitCommaList(options.isolation.controllerUsernames), options.isolation.watchNamespace,
			options.workers.aiServiceAccount, options.workers.vendorServiceAccount, options.workers.containerServiceAccount),
	}
	if err := validateStaticTrustedServiceReferences(options.isolation.watchNamespace, config.outboundTrust); err != nil {
		setupLog.Error(err, "invalid static-controller outbound trust configuration")
		os.Exit(1)
	}
}

func validateAdmissionProtection(options *controllerOptions, config *startupConfig) {
	if err := validateWorkspaceProviderSecurityConfig(
		options.workspaces.providerAPIEnabled,
		options.workspaces.classUseAdmissionEnabled,
		config.provenanceProtected,
	); err != nil {
		setupLog.Error(err, "invalid workspace provider security configuration")
		os.Exit(1)
	}
	if err := validateOperatorAccessSecurityConfig(options.workspaces.operatorAccessEnabled, config.provenanceProtected); err != nil {
		setupLog.Error(err, "operator workspace access fails closed without Task provenance admission")
		os.Exit(1)
	}
	config.managerAdmissionEnabled = managerWebhookAdmissionEnabled(
		options.provenance.enabled,
		options.workspaces.classUseAdmissionEnabled,
	)
}

func startTracing(options *controllerOptions) func(context.Context) error {
	tracingShutdown, err := tracing.Init("orka-controller", options.telemetry.enabled)
	if err != nil {
		setupLog.Error(err, "failed to initialize tracing")
		os.Exit(1)
	}
	return tracingShutdown
}

func shutdownTracing(tracingShutdown func(context.Context) error) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tracingShutdown(shutdownCtx); err != nil {
		setupLog.Error(err, "failed to shutdown tracing")
	}
}

type managerServers struct {
	webhookServer     webhook.Server
	certificateSyncer *webhookCertSyncer
	metrics           metricsserver.Options
}

func newManagerServers(options *controllerOptions) managerServers {
	var tlsOpts []func(*tls.Config)
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !options.manager.enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookTLSOpts := slices.Clone(tlsOpts)
	certificateSyncer := &webhookCertSyncer{options: options.webhookCerts}
	if options.webhookCerts.enabled() {
		webhookTLSOpts = append(webhookTLSOpts, func(c *tls.Config) {
			c.GetCertificate = certificateSyncer.GetCertificate
			c.SessionTicketsDisabled = true
		})
	}
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(options.webhookCerts.CertDir) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", options.webhookCerts.CertDir, "webhook-cert-name", options.webhookCerts.CertName, "webhook-cert-key", options.webhookCerts.KeyName)

		webhookServerOptions.CertDir = options.webhookCerts.CertDir
		webhookServerOptions.CertName = options.webhookCerts.CertName
		webhookServerOptions.KeyName = options.webhookCerts.KeyName
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	metricsServerOptions := metricsserver.Options{
		BindAddress:   options.manager.metricsAddr,
		SecureServing: options.manager.secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if options.manager.secureMetrics {
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if len(options.manager.metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", options.manager.metricsCertPath, "metrics-cert-name", options.manager.metricsCertName, "metrics-cert-key", options.manager.metricsCertKey)

		metricsServerOptions.CertDir = options.manager.metricsCertPath
		metricsServerOptions.CertName = options.manager.metricsCertName
		metricsServerOptions.KeyName = options.manager.metricsCertKey
	}

	return managerServers{webhookServer: webhookServer, certificateSyncer: certificateSyncer, metrics: metricsServerOptions}
}

type controllerCluster struct {
	mgr               ctrl.Manager
	restConfig        *rest.Config
	retries           startupRetry
	kubeClient        *kubernetes.Clientset
	capabilities      k8scaps.Capabilities
	toolboxPolicy     controller.ACPToolboxPolicy
	runtimeScheduling controller.RuntimePoolScheduling
	webhookServer     webhook.Server
	certificateSyncer *webhookCertSyncer
	webhookCertsReady <-chan struct{}
	holderID          string
}

func connectCluster(
	ctx context.Context, options *controllerOptions, config *startupConfig, servers managerServers,
) *controllerCluster {
	cluster := &controllerCluster{
		restConfig:        ctrl.GetConfigOrDie(),
		webhookServer:     servers.webhookServer,
		certificateSyncer: servers.certificateSyncer,
	}
	resolveACPRuntimePolicy(options, cluster)
	mgrOptions := newManagerOptions(ctx, options, servers, cluster.restConfig)
	prepareClusterManager(ctx, options, cluster, mgrOptions)
	establishAgentUseEnforcement(ctx, options, config, cluster)
	setupWebhookCertificates(options, cluster)
	claimControllerNamespace(options, config, cluster)
	checkDisabledSubstrateRecovery(options, cluster)
	cluster.holderID = currentControllerHolderID()
	disableUnavailableGateway(options, cluster)
	return cluster
}

func resolveACPRuntimePolicy(options *controllerOptions, cluster *controllerCluster) {
	toolboxPolicy, err := resolveACPToolboxPolicy(options.toolboxes.enabled, options.toolboxes.allowedRegistries,
		options.toolboxes.imagePullSecrets, options.toolboxes.nodeSelector, options.toolboxes.mountMethod)
	if err != nil {
		setupLog.Error(err, "invalid ACP toolbox configuration")
		os.Exit(1)
	}
	if options.toolboxes.skillsEnabled && !options.toolboxes.enabled {
		setupLog.Error(errors.New("--acp-skills-enabled requires --acp-toolboxes-enabled"), "invalid ACP skill configuration")
		os.Exit(1)
	}
	toolboxPolicy.SkillsEnabled = options.toolboxes.skillsEnabled
	runtimeScheduling, err := resolveACPRuntimeScheduling(options.acp.nodeSelector, options.acp.tolerations, options.acp.runtimeClassName,
		toolboxPolicy.NodeSelector)
	if err != nil {
		setupLog.Error(err, "invalid ACP runtime scheduling configuration")
		os.Exit(1)
	}
	cluster.toolboxPolicy = toolboxPolicy
	cluster.runtimeScheduling = runtimeScheduling
}

func newManagerOptions(
	ctx context.Context, options *controllerOptions, servers managerServers, restConfig *rest.Config,
) ctrl.Options {
	mgrOptions := ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       servers.metrics,
		WebhookServer:                 servers.webhookServer,
		HealthProbeBindAddress:        options.manager.probeAddr,
		LeaderElection:                options.manager.leaderElection,
		LeaderElectionID:              controllerLeaderElectionID,
		LeaderElectionNamespace:       options.isolation.watchNamespace,
		LeaderElectionReleaseOnCancel: true,
	}

	runtimeCacheNamespace := options.acp.runtimeNamespace
	controllerCacheNamespace := currentPodNamespace()

	mgrOptions.Cache = managerCacheOptions(
		options.isolation.watchNamespace,
		runtimeCacheNamespace,
		controllerCacheNamespace,
	)
	if options.agentHosts.enabled {
		mgrOptions.Cache = agentHostCacheOptions(mgrOptions.Cache, options.agentHosts.namespace)
	}
	if !options.acp.clusterDNS {
		for name, raw := range map[string]string{"--controller-url": options.apiServer.controllerURL, "--acp-provider-proxy-base-url": options.providerProxy.baseURL} {
			if err := controller.ValidateRuntimePoolEndpointURL(raw); err != nil {
				setupLog.Error(err, "invalid runtime endpoint URL", "flag", name)
				os.Exit(1)
			}
		}
	}
	if !options.acp.clusterDNS && len(mgrOptions.Cache.DefaultNamespaces) > 0 {
		namespaces := runtimeEndpointServiceNamespaces(options.apiServer.controllerURL, options.providerProxy.baseURL, controllerCacheNamespace)
		if clientset, err := kubernetes.NewForConfig(restConfig); err != nil {
			setupLog.Error(err, "runtime endpoint Services will not be watched; Service changes reach RuntimePools on their next reconcile")
		} else {
			namespaces = watchableServiceNamespaces(ctx, clientset.AuthorizationV1().SelfSubjectAccessReviews(), namespaces)
			mgrOptions.Cache = runtimeEndpointServiceCacheOptions(mgrOptions.Cache, namespaces)
		}
	}
	return mgrOptions
}

func prepareClusterManager(ctx context.Context, options *controllerOptions, cluster *controllerCluster, mgrOptions ctrl.Options) {
	cluster.retries = newStartupRetry(setupLog, time.Now())
	mgr, err := retryStartupStep(ctx, cluster.retries, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			return ctrl.NewManager(cluster.restConfig, mgrOptions)
		})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	cluster.mgr = mgr
	capabilities, err := detectClusterCapabilities(ctx, cluster.retries, cluster.restConfig,
		options.podIsolation.userNamespaces, options.podIsolation.supplementalGroupsStrict)
	if err != nil {
		setupLog.Error(err, "unable to apply the requested Pod isolation settings")
		os.Exit(1)
	}
	cluster.capabilities = capabilities
	cluster.toolboxPolicy = checkACPToolboxImageVolumeSupport(cluster.restConfig, cluster.toolboxPolicy)
}

func establishAgentUseEnforcement(
	ctx context.Context, options *controllerOptions, config *startupConfig, cluster *controllerCluster,
) {
	leaderLease, err := agentUseLeaderLease(options.manager.leaderElection, options.isolation.watchNamespace)
	if err != nil {
		setupLog.Error(err, "unable to identify the leader election Lease")
		os.Exit(1)
	}
	if err := establishAgentUseEnforcementPeriod(ctx, cluster.retries, cluster.mgr, cluster.restConfig, options.isolation.watchNamespace, leaderLease, &config.agentIdentity); err != nil {
		setupLog.Error(err, "unable to record the Agent use enforcement period")
		os.Exit(1)
	}
}

func setupWebhookCertificates(options *controllerOptions, cluster *controllerCluster) {
	webhookCertsReady, err := setupWebhookCertRotation(cluster.mgr, currentPodNamespace(), options.webhookCerts)
	if err != nil {
		setupLog.Error(err, "unable to set up webhook certificate rotation")
		os.Exit(1)
	}
	cluster.webhookCertsReady = webhookCertsReady
	if options.webhookCerts.enabled() {
		if err := setupWebhookCertSyncer(cluster.mgr, currentPodNamespace(), cluster.certificateSyncer); err != nil {
			setupLog.Error(err, "unable to set up webhook certificate synchronization")
			os.Exit(1)
		}
		setupLog.Info("controller-managed webhook certificate rotation enabled",
			"secret", options.webhookCerts.SecretName,
			"webhook", options.webhookCerts.WebhookName,
			"dnsName", options.webhookCerts.DNSName)
	}
}

func claimControllerNamespace(options *controllerOptions, config *startupConfig, cluster *controllerCluster) {
	kubeClient, err := kubernetes.NewForConfig(cluster.restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes clientset")
		os.Exit(1)
	}
	cluster.kubeClient = kubeClient
	if err := claimNamespaceMode(
		context.Background(), kubeClient.CoreV1().Namespaces(), options.isolation.watchNamespace, config.mode, options.isolation.claimNamespaceMode,
	); err != nil {
		setupLog.Error(err, "controller-mode namespace claim failed", "namespace", options.isolation.watchNamespace, "mode", config.mode)
		os.Exit(1)
	}
}

func checkDisabledSubstrateRecovery(options *controllerOptions, cluster *controllerCluster) {
	if options.substrate.mcpToolsEnabled {
		return
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := validateDisabledSubstrateRecoveryConfig(
		checkCtx,
		cluster.mgr.GetAPIReader(),
		options.isolation.watchNamespace,
		options.substrate.config,
		options.substrate.configErr,
	)
	cancel()
	if err != nil {
		setupLog.Error(err, "disabled substrate recovery configuration is unusable")
		os.Exit(1)
	}
}

func disableUnavailableGateway(options *controllerOptions, cluster *controllerCluster) {
	if !options.gateway.config.Enabled {
		return
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := gatewayruntime.WaitForGatewayPrerequisites(checkCtx, cluster.mgr.GetAPIReader(), 500*time.Millisecond)
	cancel()
	if err != nil {
		if gatewayruntime.GatewayPrerequisiteErrorIsTransient(err) {
			setupLog.Error(err, "gateway prerequisite verification failed")
			os.Exit(1)
		}
		setupLog.Error(err, "gateway prerequisites are unavailable; disabling generic gateway")
		options.gateway.config.Enabled = false
	}
}

type brokeredAccess struct {
	resolver            *outboundaccess.KubernetesResolver
	auditBuffer         *outboundaccess.AgentIdentityAuditBuffer
	transactionExchange *worker.TransactionExchangeConfig
	ttsExchanger        contexttoken.Exchanger
	toolRegistry        *tools.Registry
}

func newBrokeredAccess(options *controllerOptions, config *startupConfig, cluster *controllerCluster) *brokeredAccess {
	access := &brokeredAccess{}
	configureOutboundAccess(options, config, cluster, access)
	configureTransactionExchange(options, config, access)
	registerBrokeredTools(options, config, cluster.mgr, access)
	return access
}

func configureOutboundAccess(
	options *controllerOptions, config *startupConfig, cluster *controllerCluster, access *brokeredAccess,
) {
	access.auditBuffer = outboundaccess.NewAgentIdentityAuditBuffer(0)
	access.resolver = &outboundaccess.KubernetesResolver{
		Reader:                 cluster.mgr.GetAPIReader(),
		ReservedServiceAccount: config.serviceAccount,
		KubeClient:             cluster.kubeClient,
		Trust:                  config.outboundTrust,
		Exchanger:              tokenexchange.NewClient(tokenexchange.ClientOptions{}),
		AuditLog:               config.identityAuditLog,
		AuditSink:              access.auditBuffer,
	}
	if config.agentIdentitySource != nil {
		access.resolver.AgentIdentities = config.agentIdentitySource
		access.resolver.MaxDelegationAge = options.agentIdentity.maxDelegationAge
		access.resolver.IdentityEnforcementStart = config.agentIdentity.EnforcementStart
	}
}

func configureTransactionExchange(options *controllerOptions, config *startupConfig, access *brokeredAccess) {
	if !config.contextTokenTTS.Enabled() {
		return
	}
	sharedTTSClient, clientErr := contexttoken.NewTTSClient(config.contextTokenTTS)
	if clientErr != nil {
		setupLog.Error(clientErr, "unable to create brokered transaction-token exchanger")
		os.Exit(1)
	}
	access.ttsExchanger = sharedTTSClient
	access.transactionExchange = &worker.TransactionExchangeConfig{
		TTS:              config.contextTokenTTS,
		Exchanger:        sharedTTSClient,
		SubjectTokenType: options.contextTokens.subjectTokenType,
		OutboundScope:    options.contextTokens.outboundScope,
	}
}

func registerBrokeredTools(
	options *controllerOptions, config *startupConfig, mgr ctrl.Manager, access *brokeredAccess,
) {
	access.toolRegistry = tools.NewRegistry()
	access.toolRegistry.Register(tools.NewReplyInConversationTool())
	if err := tools.RegisterBrokeredWebTools(access.toolRegistry); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker web tools")
		os.Exit(1)
	}
	if err := tools.RegisterBrokeredCoordinationTools(access.toolRegistry, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker coordination tools")
		os.Exit(1)
	}
	if options.connectors.enabled {
		if err := tools.RegisterBrokeredConnectionTools(access.toolRegistry); err != nil {
			setupLog.Error(err, "unable to register ACP MCP broker connection tools")
			os.Exit(1)
		}
		if err := tools.RegisterBrokeredGitHubTools(access.toolRegistry, mgr.GetClient()); err != nil {
			setupLog.Error(err, "unable to register ACP MCP broker GitHub tools")
			os.Exit(1)
		}
	}
	if err := tools.RegisterBrokeredDelegateTaskTool(
		access.toolRegistry,
		mgr.GetClient(),
		tools.BrokeredDelegateTaskTransactionExchangeConfig{
			TTS:                 config.contextTokenTTS,
			Exchanger:           access.ttsExchanger,
			SubjectTokenType:    options.contextTokens.subjectTokenType,
			ChildScope:          options.contextTokens.childScope,
			ResolveSubjectToken: newBrokeredDelegateTaskSubjectTokenResolver(mgr.GetAPIReader(), workerenv.ServiceAccountTokenFile),
		},
	); err != nil {
		setupLog.Error(err, "unable to register configured ACP delegate_task broker")
		os.Exit(1)
	}
}

type controllerStorage struct {
	client                            *storageclient.Client
	snapshotKey                       []byte
	workspaceCredentialFingerprintKey []byte
}

func openControllerStorage(
	options *controllerOptions, config *startupConfig, cluster *controllerCluster, access *brokeredAccess,
) *controllerStorage {
	mgr := cluster.mgr
	storageLog := setupLog.WithValues("source", config.storage.Source, "digest", config.storage.Digest,
		"state", config.storage.Bindings[storagev1.StateContract].Backend,
		"artifacts", config.storage.Bindings[storagev1.ArtifactsContract].Backend)
	resolveCtx, cancelResolve := context.WithTimeout(context.Background(), storageConfigResolveTimeout)
	resolvedStorage, err := config.storage.Resolve(resolveCtx, mgr.GetAPIReader(), currentPodNamespace())
	cancelResolve()
	if err != nil {
		storageLog.Error(err, "unable to resolve the storage configuration")
		os.Exit(1)
	}
	storagePlan, err := config.storage.Plan()
	if err != nil {
		storageLog.Error(err, "unsupported storage configuration")
		os.Exit(1)
	}
	storageLog.Info("storage configuration loaded")

	storage := &controllerStorage{}
	if storagePlan.Adapter == nil {
		storage.openSQLite(options, mgr, storagePlan.SQLitePath)
	} else {
		storage.openAdapter(options, config.storage, mgr, storagePlan.Adapter, resolvedStorage, storageLog)
	}
	storage.configure(options, config, mgr, access)
	return storage
}

func (s *controllerStorage) openSQLite(options *controllerOptions, mgr ctrl.Manager, storePath string) {
	sqliteSynchronous, err := sqlite.ParseSynchronous(options.storage.flags.SQLiteSynchronous)
	if err != nil {
		setupLog.Error(err, "invalid --store-sqlite-synchronous")
		os.Exit(1)
	}
	sqliteStore, client, snapshotKey, err := openControllerSQLiteStore(storePath, func(info sqlite.DatasetInfo) ([]byte, error) {
		if options.snapshots.secret.enabled() {
			return ensureAgentExecutionSnapshotKey(context.Background(), mgr.GetAPIReader(), mgr.GetClient(),
				currentPodNamespace(), options.snapshots.secret, info.CanBootstrapSnapshotKey)
		}
		return loadAgentExecutionSnapshotKey(options.snapshots.keyFile)
	}, sqlite.WithSynchronous(sqliteSynchronous))
	if err != nil {
		setupLog.Error(err, "unable to initialize the exclusive SQLite dataset and snapshot key", "path", storePath)
		os.Exit(1)
	}
	if err := mgr.Add(sqliteStore); err != nil {
		setupLog.Error(err, "unable to add SQLite store as runnable")
		os.Exit(1)
	}
	s.client, s.snapshotKey = client, snapshotKey
}

func (s *controllerStorage) openAdapter(
	options *controllerOptions, storageConfig *storageconfig.Config, mgr ctrl.Manager,
	adapter *storageconfig.AdapterPlan, resolvedStorage *storageconfig.Resolved, storageLog logr.Logger,
) {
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
		partialWireFeatures(options.ahp.enabled, options.githubSignIn.enabled, options.connectors.enabled, options.gateway.config.Enabled),
		func(info storagev1.ProviderInfo) ([]byte, error) {
			if options.snapshots.secret.enabled() {
				return ensureDatasetSnapshotKey(context.Background(), mgr.GetAPIReader(), mgr.GetClient(),
					currentPodNamespace(), options.snapshots.secret, canBootstrapRemoteSnapshotKey(info),
					fmt.Sprintf("dataset of storage adapter %q", adapter.Name))
			}
			return loadAgentExecutionSnapshotKey(options.snapshots.keyFile)
		})
	if err != nil {
		storageLog.Error(err, "unable to connect to the storage adapter and activate the snapshot key")
		os.Exit(1)
	}
	s.client, s.snapshotKey = client, key
	server := connection.Server()
	storageLog.Info("storage adapter connected", "dataset", connection.Info().DatasetID,
		"adapterName", server.AdapterName, "adapterVersion", server.AdapterVersion,
		"protocolRevision", server.ProtocolRevision, "unservedFamilies", connection.UnservedFamilies())
	if err := mgr.Add(connection); err != nil {
		setupLog.Error(err, "unable to add the storage adapter connection as runnable")
		os.Exit(1)
	}
}

func (s *controllerStorage) configure(
	options *controllerOptions, config *startupConfig, mgr ctrl.Manager, access *brokeredAccess,
) {
	appStorage, snapshotKey := s.client, s.snapshotKey
	if err := appStorage.SetNativeSessionMaxBytes(options.nativeSessions.maxBytes); err != nil {
		setupLog.Error(err, "unable to configure native session store limit")
		os.Exit(1)
	}
	auditKey, keyErr := hkdf.Key(sha256.New, snapshotKey, nil, agentIdentityAuditKeyInfo, 32)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the agent identity audit pseudonym key")
		os.Exit(1)
	}
	access.resolver.AuditPseudonymKey = auditKey
	fingerprintKey, keyErr := hkdf.Key(sha256.New, snapshotKey, nil, workspacecredential.FingerprintKeyInfo, 32)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the workspace credential fingerprint key")
		os.Exit(1)
	}
	s.workspaceCredentialFingerprintKey = fingerprintKey
	if config.agentIdentitySource != nil {
		access.resolver.DelegationLive = controller.DelegationLiveness{
			Reader: mgr.GetAPIReader(), Sessions: appStorage,
		}.Check
	}
	if err := mgr.Add(&storageclient.ClockMonitor{Client: appStorage}); err != nil {
		setupLog.Error(err, "unable to add the storage clock monitor")
		os.Exit(1)
	}
	if options.storage.usageRetention < 0 {
		setupLog.Error(fmt.Errorf("usage retention must not be negative"), "invalid usage retention")
		os.Exit(1)
	}
	if err := mgr.Add(&usage.Retention{Store: appStorage, Period: options.storage.usageRetention}); err != nil {
		setupLog.Error(err, "unable to add usage retention")
		os.Exit(1)
	}
}

type connectorServices struct {
	config                api.ConnectorConfig
	allowPrivateEndpoints bool
	oauth                 *connectors.OAuthClient
	chatAccounts          api.LinkedAccountsFactory
	hostCredentials       controller.AgentHostCredentials
	githubSignIn          api.GitHubSignInConfig
}

func newConnectorServices(
	options *controllerOptions, config *startupConfig, cluster *controllerCluster,
	access *brokeredAccess, storage *controllerStorage,
) *connectorServices {
	links := &connectorServices{}
	links.permitPrivateEndpoints(options)
	links.configureConsent(options, config, storage)
	links.linkAccounts(options, cluster.mgr, access, storage.client)
	links.configureGitHubSignIn(options, storage.client)
	return links
}

func (links *connectorServices) permitPrivateEndpoints(options *controllerOptions) {
	links.config = api.ConnectorConfig{Enabled: options.connectors.enabled}
	connectorsAllowPrivateEndpoints, permitErr := connectorPrivateEndpointsPermitted(options.connectors.allowPrivateEndpointsAck, options.connectors.callbackBaseURL)
	if permitErr != nil {
		setupLog.Error(permitErr, "refusing the private-endpoint allowance")
		os.Exit(1)
	}
	links.allowPrivateEndpoints = connectorsAllowPrivateEndpoints
	if links.allowPrivateEndpoints {
		setupLog.Info("WARNING: --connectors-allow-private-endpoints is set; HTTP Tool, connector and Agent identity endpoints may be private or cluster-local. This is for local fixtures only and must never be enabled in production")
		connectors.SetAllowPrivateEndpoints(true)
		worker.SetAllowPrivateToolEndpoints(true)
	}
	links.oauth = connectors.NewOAuthClient(connectors.OAuthClientOptions{AllowPrivateEndpoints: links.allowPrivateEndpoints})
}

func (links *connectorServices) configureConsent(
	options *controllerOptions, config *startupConfig, storage *controllerStorage,
) {
	if !options.connectors.enabled {
		return
	}
	appStorage := storage.client
	if !config.provenanceProtected {
		setupLog.Error(errors.New("--connectors-enabled requires --task-provenance-admission-enabled or --task-provenance-admission-external"),
			"connectors fail closed without Task provenance admission")
		os.Exit(1)
	}
	stateKey, keyErr := deriveConnectorStateKey(storage.snapshotKey)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the connector state key; connectors fail closed")
		os.Exit(1)
	}
	stampKey, keyErr := deriveRequesterStampKey(storage.snapshotKey)
	if keyErr != nil {
		setupLog.Error(keyErr, "unable to derive the requester stamp key; connectors fail closed")
		os.Exit(1)
	}
	api.SetRequesterStampKey(stampKey)
	controller.SetRequesterStampKey(stampKey)
	links.config = api.ConnectorConfig{
		Enabled:         true,
		CallbackBaseURL: strings.TrimSpace(options.connectors.callbackBaseURL),
		StateKey:        stateKey,
		Credentials:     appStorage,
		Consents:        appStorage,
		OAuth:           links.oauth,
	}
	if err := api.ValidateConnectorConfig(links.config); err != nil {
		setupLog.Error(err, "invalid connector configuration; set --connector-callback-base-url or disable --connectors-enabled")
		os.Exit(1)
	}
}

func (links *connectorServices) linkAccounts(
	options *controllerOptions, mgr ctrl.Manager, access *brokeredAccess, appStorage *storageclient.Client,
) {
	if strings.TrimSpace(options.ahp.workspaceConnectorProvider) != "" && !options.connectors.enabled {
		setupLog.Error(nil, "--ahp-workspace-connector-provider requires --connectors-enabled")
		os.Exit(1)
	}
	if !options.connectors.enabled {
		return
	}
	connectionSource := &credential.Source{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		Credentials: appStorage,
		OAuth:       links.oauth,
	}
	access.resolver.Connections = connectionSource
	links.hostCredentials = connectionSource
	if provider := strings.TrimSpace(options.ahp.workspaceConnectorProvider); provider != "" {
		options.ahp.backend.RepositoryCredential = func(ctx context.Context, namespace, issuer, subject string) (string, error) {
			linked, err := connectionSource.ResolveGitHubPersonCredential(ctx, namespace, provider, issuer, subject, api.AHPWorkspaceTokenHorizon)
			return linked.AccessToken, err
		}
	}
	links.chatAccounts = func(namespace string, requester *corev1alpha1.RequestedBy) tools.LinkedAccountCredentials {
		return controller.LiveLinkedAccountsWithCache(mgr.GetAPIReader(), mgr.GetClient(), tools.DefaultRegistry, access.resolver.Connections, namespace, requester)
	}
}

func (links *connectorServices) configureGitHubSignIn(options *controllerOptions, appStorage *storageclient.Client) {
	if !options.githubSignIn.enabled {
		return
	}
	allowed, err := githubauth.ParseAllowed(options.githubSignIn.allowedOrgs, options.githubSignIn.allowedTeams)
	switch {
	case err != nil:
		setupLog.Error(err, "invalid GitHub sign-in allow-list")
		os.Exit(1)
	case allowed.Empty():
		setupLog.Error(errors.New("no org or team is allowed"), "GitHub sign-in needs --github-sign-in-allowed-orgs or --github-sign-in-allowed-teams")
		os.Exit(1)
	case !options.connectors.enabled || links.hostCredentials == nil:
		setupLog.Error(errors.New("connectors are disabled"), "GitHub sign-in needs --connectors-enabled: each sign-in links the person's account")
		os.Exit(1)
	case strings.TrimSpace(options.githubSignIn.provider) == "":
		setupLog.Error(errors.New("no provider"), "GitHub sign-in needs --github-sign-in-provider")
		os.Exit(1)
	case options.githubSignIn.createHosts && !options.agentHosts.enabled:
		setupLog.Error(errors.New("agent hosts are disabled"),
			"GitHub sign-in creates agent hosts only with --enable-agent-hosts; pass --github-sign-in-create-hosts=false to sign in without them")
		os.Exit(1)
	}
	links.githubSignIn = api.GitHubSignInConfig{
		Enabled: true, Provider: strings.TrimSpace(options.githubSignIn.provider), Allowed: allowed,
		CreateHosts: options.githubSignIn.createHosts, Sessions: appStorage, Credentials: links.hostCredentials,
	}
	setupLog.Info("GitHub sign-in enabled", "provider", links.githubSignIn.Provider,
		"allowedOrgs", len(allowed.Orgs), "allowedTeams", len(allowed.Teams))
}

type controllerProcess struct {
	options     *controllerOptions
	config      *startupConfig
	cluster     *controllerCluster
	access      *brokeredAccess
	storage     *controllerStorage
	links       *connectorServices
	control     *controlPlane
	publication *publicationServices
	tasks       taskServices
}

func (p *controllerProcess) addSnapshotRetention() {
	options, mgr, appStorage := p.options, p.cluster.mgr, p.storage.client
	setupLog.Info("agent execution binding stage enabled: executable agent Tasks freeze an immutable encrypted snapshot and write-once binding before dispatch")
	snapshotRetentionManager := &controller.AgentExecutionSnapshotRetentionManager{
		APIReader: mgr.GetAPIReader(),
		Store:     appStorage,
		Namespace: options.isolation.watchNamespace,
		Retention: options.snapshots.retention,
		Interval:  options.snapshots.retentionInterval,
	}
	if err := mgr.Add(snapshotRetentionManager); err != nil {
		setupLog.Error(err, "unable to add agent execution snapshot retention manager")
		os.Exit(1)
	}
}

type controlPlane struct {
	namespace       string
	store           *storekube.Store
	epochs          *controller.ControllerEpochManager
	admissionGate   *controller.ACPAdmissionGate
	sessions        *controller.SessionManager
	promptLeases    *controller.ACPMCPPromptLeaseRegistry
	liveEvents      *liveevents.Broker
	substrateRouter *controller.RuntimePoolSubstrateRouter
	sessionCleanup  *controller.ACPDispatcher
}

func newControlPlane(
	options *controllerOptions, config *startupConfig, cluster *controllerCluster, storage *controllerStorage,
) *controlPlane {
	mgr, appStorage := cluster.mgr, storage.client
	controlNamespace, err := acpControlNamespace(currentPodNamespace())
	if err != nil {
		setupLog.Error(err, "unable to configure Kubernetes ACP control store")
		os.Exit(1)
	}
	control := &controlPlane{
		namespace:     controlNamespace,
		admissionGate: controller.NewACPAdmissionGate(),
		sessions:      controller.NewSessionManager(appStorage),
		promptLeases:  &controller.ACPMCPPromptLeaseRegistry{},
		liveEvents:    liveevents.NewBroker(0),
	}
	if strings.TrimSpace(options.substrate.config.APICertFile) != "" {
		routerHTTP, err := workspace.NewSubstrateRouterHTTPClient(options.substrate.config.WorkspaceClientConfig())
		if err != nil {
			setupLog.Error(err, "invalid substrate router client configuration for execution workspaces")
			os.Exit(1)
		}
		control.substrateRouter = &controller.RuntimePoolSubstrateRouter{URL: options.substrate.config.RouterURL, HTTPClient: routerHTTP}
	}

	control.sessionCleanup = &controller.ACPDispatcher{
		Identity: config.agentIdentity,
		Client:   mgr.GetClient(), APIReader: mgr.GetAPIReader(), ResultStore: appStorage,
		Snapshots: appStorage, SubstrateRouter: control.substrateRouter,
	}
	controlStoreOptions := []storekube.Option{
		storekube.WithControllerEpochInterlockHold(options.reconcile.epochInterlockHold),
		storekube.WithAPIReader(mgr.GetAPIReader()),
		storekube.WithWatchNamespace(options.isolation.watchNamespace),
		storekube.WithSessionRuntimeCleanup(control.sessionCleanup.CleanupSessionRuntime),
	}

	kubeControlStore, err := storekube.NewComposite(
		mgr.GetClient(), controlNamespace, appStorage, controlStoreOptions...,
	)
	if err != nil {
		setupLog.Error(err, "unable to configure Kubernetes ACP control store")
		os.Exit(1)
	}
	control.store = kubeControlStore
	controllerEpochManager := controller.NewControllerEpochManager(kubeControlStore, cluster.holderID)
	for contract, dataset := range appStorage.Datasets() {
		controllerEpochManager.WithStorage(contract, dataset)
	}
	if err := appStorage.BindFences(controllerEpochManager); err != nil {
		setupLog.Error(err, "unable to bind the storage client to the controller epoch manager")
		os.Exit(1)
	}
	control.epochs = controllerEpochManager
	evidenceCallers, err := api.ParseTeammateEvidenceCallers(options.teammates.evidenceCallers)
	if err != nil || (options.teammates.enabled && options.provenance.external && len(evidenceCallers) == 0) {
		setupLog.Error(err, "configure exact admission ServiceAccount callers for external Teammate admission")
		os.Exit(1)
	}
	config.teammateEvidenceCallers = evidenceCallers
	return control
}

func (p *controllerProcess) startAdmission() {
	options, cluster := p.options, p.cluster
	if options.webhookCerts.enabled() {
		go func() {
			<-cluster.webhookCertsReady
			p.registerAdmissionWebhooks()
		}()
	} else {
		p.registerAdmissionWebhooks()
	}
}

func (p *controllerProcess) registerAdmissionWebhooks() {
	options, config, cluster := p.options, p.config, p.cluster
	mgr, appStorage := cluster.mgr, p.storage.client
	registered := false
	if options.workspaces.classUseAdmissionEnabled {
		registered = true
		orkaadmission.RegisterWorkspaceClassUseWebhooks(
			cluster.webhookServer,
			mgr.GetScheme(),
			controller.WorkspaceClassAuthorizer{Client: mgr.GetClient()},
		)
		setupLog.Info("registered Task and Tool workspace class use admission")
		if options.agentHosts.enabled {
			orkaadmission.RegisterAgentHostWebhook(
				cluster.webhookServer,
				mgr.GetScheme(),
				controller.AgentHostTemplateAuthorizer{Client: mgr.GetClient()},
				mgr.GetAPIReader(),
				orkaadmission.ExecutionModeConfig{ControllerUsernames: splitCommaList(options.isolation.controllerUsernames)},
			)
			setupLog.Info("registered AgentHost admission")
		}
	}

	if options.provenance.enabled {
		registered = true
		admissionConfig := orkaadmission.NewTaskProvenanceConfig(
			true,
			options.isolation.controllerUsernames,
			options.provenance.trustedUsers,
			options.provenance.trustedServiceAccounts,
			currentPodNamespace(),
		)
		admissionConfig.WorkerServiceAccountNames = orkaadmission.WorkerServiceAccountNames(
			admissionConfig.TrustedServiceAccountNames, []string{options.workers.aiServiceAccount, options.workers.vendorServiceAccount})
		teammateAdmission := orkaadmission.TeammateAdmissionConfig{ControllerUsernames: splitCommaList(options.isolation.controllerUsernames)}
		if options.teammates.enabled {
			teammateAdmission.Owners = config.teammateOwners
			admissionConfig.TeammateTurns = appStorage
		}
		orkaadmission.RegisterTeammateWebhooks(cluster.webhookServer, mgr.GetScheme(), mgr.GetClient(), mgr.GetAPIReader(), teammateAdmission)
		orkaadmission.RegisterTaskProvenanceWebhook(cluster.webhookServer, mgr.GetScheme(), admissionConfig, mgr.GetAPIReader())
		setupLog.Info("enabled Task provenance validating admission",
			"trustedUsers", strings.Join(admissionConfig.TrustedUsernames, ","),
			"trustedServiceAccounts", strings.Join(admissionConfig.TrustedServiceAccountNames, ","),
		)
	}
	if config.managerAdmissionEnabled {
		registered = true
		orkaadmission.RegisterExecutionModeWebhooks(
			cluster.webhookServer,
			mgr.GetScheme(),
			mgr.GetAPIReader(),
			orkaadmission.ExecutionModeConfig{
				ControllerUsernames: splitCommaList(options.isolation.controllerUsernames),
			},
		)
		setupLog.Info("registered immutable namespace mode and execution-authority admission")
	}
	if registered {
		mgr.GetWebhookServer()
	}
}

func (p *controllerProcess) addSessionCleanup() {
	mgr, control := p.cluster.mgr, p.control
	control.sessionCleanup.Store = control.store
	control.sessionCleanup.Epochs = control.epochs
	control.sessions.SetACPSessionCleanup(control.store, control.epochs)
	if err := mgr.Add(control.epochs); err != nil {
		setupLog.Error(err, "unable to add controller epoch manager")
		os.Exit(1)
	}
	sessionCleanupRecovery := controller.NewSessionCleanupRecoveryManager(control.store, control.epochs)
	if err := mgr.Add(sessionCleanupRecovery); err != nil {
		setupLog.Error(err, "unable to add Session cleanup recovery manager")
		os.Exit(1)
	}
}

type publicationServices struct {
	continuity                *controller.ACPSessionContinuity
	artifacts                 acpArtifactRetentionWiring
	publisher                 *publisherservice.Client
	artifactCapabilitySecret  []byte
	workspaceArtifactMaxBytes int64
}

func newPublicationServices(
	ctx context.Context, cluster *controllerCluster, control *controlPlane, storage *controllerStorage,
) *publicationServices {
	mgr, appStorage := cluster.mgr, storage.client
	acpSessionContinuity, err := controller.NewACPSessionContinuity(controller.ACPSessionContinuityConfig{
		SessionControls: control.store, Transcripts: appStorage, Publications: control.store, BranchClaims: control.store,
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
		ctx, cluster.retries)
	if err != nil {
		setupLog.Error(err, "unable to configure Workspace/Publisher client")
		os.Exit(1)
	}
	return &publicationServices{
		continuity:                acpSessionContinuity,
		artifacts:                 artifactRetentionWiring,
		publisher:                 publisherClient,
		artifactCapabilitySecret:  artifactCapabilitySecret,
		workspaceArtifactMaxBytes: publisherWorkspaceArtifactMaxBytes,
	}
}

func resolveRuntimeImages(ctx context.Context, options *controllerOptions) {
	images, err := resolveACPRuntimeImagesOrDisable(ctx, options.acp.images, nil)
	if err != nil {
		setupLog.Error(err, "unable to resolve ACP runtime images; coding-agent runtimes are unavailable "+
			"for this controller process. Allow HTTPS access to the registry, pin the runtime images to "+
			"digests, or set them to empty strings to run without coding agents")
	}
	options.acp.images = images
}

type taskServices struct {
	gateway              *gatewayruntime.Service
	maxTasksPerNamespace int32
	webhookNotifier      *controller.WebhookNotifier
	webhookKeys          taskwebhook.KeySource
	jobBuilder           *controller.JobBuilder
	runtimePools         *controller.RuntimePoolReconciler
	runtimeAvailability  api.ACPRuntimeAvailability
	reconciler           *controller.TaskReconciler
	teammateTurns        *controller.ACPTeammateTurns
	monitors             *controller.RepositoryMonitorReconciler
}

func (p *controllerProcess) setupTaskExecution() {
	p.control.sessions.SetGatewayEventStore(p.storage.client)
	p.addGatewayService()
	p.configureTaskWebhooks()
	p.tasks.jobBuilder = p.newJobBuilder()
	p.setupRuntimePools()
	validateDispatchCapacity(p.options)
	p.tasks.reconciler = p.newTaskReconciler()
	p.setupTeammates()
	p.setupTaskControllers()
	p.addOutboxProjector()
	p.tasks.monitors = p.newMonitorReconciler()
	p.addDispatcher()
	p.addUpgradeDrain()
}

func (p *controllerProcess) addGatewayService() {
	options, mgr, control, tasks := p.options, p.cluster.mgr, p.control, &p.tasks
	appStorage := p.storage.client
	if options.reconcile.maxTasksPerNamespace < 0 || options.reconcile.maxTasksPerNamespace > controller.MaxTaskAdmissionSlots {
		setupLog.Error(nil, fmt.Sprintf("invalid --max-tasks-per-namespace: must be between 0 (unlimited) and %d", controller.MaxTaskAdmissionSlots),
			"maxTasksPerNamespace", options.reconcile.maxTasksPerNamespace)
		os.Exit(1)
	}
	tasks.maxTasksPerNamespace = int32(options.reconcile.maxTasksPerNamespace) //nolint:gosec // validated to 0..MaxTaskAdmissionSlots
	gatewayConfig := options.gateway.config
	gatewayConfig.Namespace = options.isolation.watchNamespace
	gatewayConfig.MaxTasksPerNamespace = tasks.maxTasksPerNamespace
	var err error
	tasks.gateway = gatewayruntime.NewService(mgr.GetClient(), appStorage, appStorage, appStorage, gatewayConfig)
	tasks.gateway.TaskPassCredentials, err = gatewayruntime.LoadTaskPassCredentials(options.gateway.taskPassCredentialsFile)
	if err != nil {
		setupLog.Error(err, "unable to load gateway task pass credentials")
		os.Exit(1)
	}
	tasks.gateway.APIReader = mgr.GetAPIReader()
	tasks.gateway.SessionCleanupCompletions = appStorage
	if options.gateway.teammateRoomLinksFile != "" || options.gateway.teammateRoomPolicyDir != "" {
		if !options.teammates.enabled || !options.gateway.config.Enabled {
			setupLog.Error(errors.New("gateways and teammates must be enabled"), "cannot configure room links")
			os.Exit(1)
		}
		if err := tasks.gateway.ConfigureRooms(options.gateway.teammateRoomLinksFile, options.gateway.teammateRoomPolicyDir, gatewayruntime.RoomScope{
			Reader: mgr.GetAPIReader(), OwnerEnrolled: p.config.teammateOwners.IsEnrolled,
			Inspect: func(ctx context.Context, ns, uid string) (storagev1.TeammateClaim, error) {
				return appStorage.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{Action: "inspect", TeammateScope: storagev1.TeammateScope{Namespace: ns, UID: uid}})
			},
		}); err != nil {
			setupLog.Error(err, "cannot configure room links")
			os.Exit(1)
		}
	}
	if control.store != nil {
		tasks.gateway.SessionCleanup = control.store
		tasks.gateway.SessionCleanupCandidates = appStorage
		tasks.gateway.SessionCleanupEpochs = control.epochs
	}
	if options.gateway.config.Enabled {
		if err := mgr.Add(tasks.gateway); err != nil {
			setupLog.Error(err, "unable to add gateway service")
			os.Exit(1)
		}
	}
}

func (p *controllerProcess) configureTaskWebhooks() {
	options, mgr, tasks := p.options, p.cluster.mgr, &p.tasks
	tasks.webhookNotifier = controller.NewWebhookNotifier()
	tasks.webhookNotifier.SetKubeClient(mgr.GetClient())
	if name := strings.TrimSpace(options.taskWebhooks.signingSecret); name != "" {
		tasks.webhookKeys = &taskwebhook.SecretKeySource{
			Reader:    mgr.GetAPIReader(),
			Writer:    mgr.GetClient(),
			Namespace: strings.TrimSpace(options.taskWebhooks.signingNamespace),
			Name:      name,
		}
		tasks.webhookNotifier.SetKeySource(tasks.webhookKeys)
	} else {
		setupLog.Info("Task webhook signing is disabled; Task webhooks will not be delivered")
	}
}

func (p *controllerProcess) newJobBuilder() *controller.JobBuilder {
	options, config, cluster, links := p.options, p.config, p.cluster, p.links
	mgr := cluster.mgr
	jobBuilder := controller.NewJobBuilder(mgr.GetClient())
	jobBuilder.ControllerMode = config.mode
	jobBuilder.AIWorkerImage = options.workers.aiImage
	jobBuilder.GeneralWorkerImage = options.workers.generalImage
	jobBuilder.InitImage = options.workers.sessionLoaderImage
	jobBuilder.AIWorkerServiceAccountName = options.workers.aiServiceAccount
	jobBuilder.ContainerWorkerServiceAccountName = options.workers.containerServiceAccount
	p.authorizeContainerTaskSecrets(jobBuilder)
	p.configureJobContextTokens(jobBuilder)
	setupLog.Info("worker images configured",
		"ai", options.workers.aiImage,
		"general", options.workers.generalImage,
		"sessionLoader", options.workers.sessionLoaderImage,
	)
	jobBuilder.ControllerURL = options.apiServer.controllerURL
	jobBuilder.EnableTelemetry = options.telemetry.enabled
	jobBuilder.ClusterCapabilities = cluster.capabilities
	jobBuilder.AIWorkerCodeExecEnv = controller.AIWorkerCodeExecEnvFromProcess(os.Getenv)
	jobBuilder.AIWorkerCodeExecAllowedRuntimeClasses = splitCodeExecAllowlist(options.workers.codeExecAllowedRuntimeClasses)
	jobBuilder.AIWorkerCodeExecAllowedAppArmorProfiles = splitCodeExecAllowlist(options.workers.codeExecAllowedAppArmorProfiles)
	jobBuilder.EnforceTransactionCredentialAuth =
		config.contextTokenAuthz.Mode == api.ContextTokenAuthorizationModeEnforce
	jobBuilder.TransactionCredentialReadScopes = append(
		[]string(nil),
		config.contextTokenAuthz.SecretCredentialReadScopes()...,
	)
	jobBuilder.OutboundAccessTrustedGatewayServices = options.outboundAccess.trustedGatewayServices
	jobBuilder.OutboundAccessTrustedTokenEndpointServices = options.outboundAccess.trustedTokenEndpointServices
	jobBuilder.AllowPrivateToolEndpoints = links.allowPrivateEndpoints
	discoverJobControllerURL(jobBuilder, options.apiServer.port)
	return jobBuilder
}

func (p *controllerProcess) authorizeContainerTaskSecrets(jobBuilder *controller.JobBuilder) {
	options, config, mgr := p.options, p.config, p.cluster.mgr
	if !options.taskSecretUse.enabled {
		return
	}
	if jobBuilder.DirectSecretMountsEnabled() {
		setupLog.Error(errors.New("--container-task-secret-use-authorization-enabled cannot be combined with ORKA_AGENT_DIRECT_SECRET_MOUNTS"),
			"invalid container Task Secret configuration")
		os.Exit(1)
	}
	if config.serviceAccountErr != nil {
		setupLog.Error(config.serviceAccountErr,
			"container Task Secret use authorization requires the controller to know its own ServiceAccount")
		os.Exit(1)
	}
	controllerNamespace := config.serviceAccount.Namespace
	if controllerNamespace == "" {
		controllerNamespace = currentPodNamespace()
	}
	jobBuilder.ContainerTaskSecretUse = controller.ContainerTaskSecretUsePolicy{
		Enabled:                  true,
		PolicyName:               options.taskSecretUse.policyName,
		Reader:                   mgr.GetAPIReader(),
		ControllerNamespace:      controllerNamespace,
		ControllerServiceAccount: config.serviceAccount.Name,
	}
}

func (p *controllerProcess) configureJobContextTokens(jobBuilder *controller.JobBuilder) {
	options, config := p.options, p.config
	if !config.contextTokenTTS.Enabled() {
		return
	}
	jobBuilder.ContextTokenTTSEndpoint = config.contextTokenTTS.Endpoint
	jobBuilder.ContextTokenTTSAudience = config.contextTokenTTS.Audience
	jobBuilder.ContextTokenTTSTokenSource = config.contextTokenTTS.TokenSource
	if config.contextTokenTTS.Timeout > 0 {
		jobBuilder.ContextTokenTTSTimeout = config.contextTokenTTS.Timeout.String()
	}
	if config.contextTokenTTS.ChildTokenTTL > 0 {
		jobBuilder.ContextTokenChildTokenTTL = config.contextTokenTTS.ChildTokenTTL.String()
	}
	if config.contextTokenTTS.ToolTokenTTL > 0 {
		jobBuilder.ContextTokenToolTokenTTL = config.contextTokenTTS.ToolTokenTTL.String()
	}
	jobBuilder.ContextTokenSubjectTokenType = options.contextTokens.subjectTokenType
	jobBuilder.ContextTokenChildScope = options.contextTokens.childScope
	jobBuilder.ContextTokenOutboundScope = options.contextTokens.outboundScope
}

func discoverJobControllerURL(jobBuilder *controller.JobBuilder, apiPort int) {
	if jobBuilder.ControllerURL != "" {
		return
	}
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

func (p *controllerProcess) setupRuntimePools() {
	options, cluster, control, publication := p.options, p.cluster, p.control, p.publication
	mgr, tasks := cluster.mgr, &p.tasks
	tasks.runtimePools = &controller.RuntimePoolReconciler{
		TeammateRuntimePools:    options.teammates.enabled,
		MaxConcurrentReconciles: options.reconcile.runtimePoolMaxConcurrent,
		SubstrateRouter:         control.substrateRouter,
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		RuntimeNamespace:        options.acp.runtimeNamespace,
		WorkspaceCleanupOnly:    !options.workspaces.providerAPIEnabled,
	}
	providerProxyLabels, err := parseExactLabels(options.providerProxy.podLabels)
	if err != nil {
		setupLog.Error(err, "unable to configure authenticated ACP provider proxy labels")
		os.Exit(1)
	}
	tasks.runtimePools.ControllerNamespace = control.namespace
	tasks.runtimePools.ControllerAPIURL = tasks.jobBuilder.ControllerURL
	tasks.runtimePools.ControllerAPIPort = int32(options.apiServer.port)
	tasks.runtimePools.WorkspaceArtifactMaxBytes = publication.workspaceArtifactMaxBytes
	tasks.runtimePools.NativeSessionMaxBytes = options.nativeSessions.maxBytes
	if options.acp.permissionTimeout != 0 {
		if err := acp.ValidatePermissionTimeout(options.acp.permissionTimeout); err != nil {
			setupLog.Error(err, "invalid --acp-permission-timeout")
			os.Exit(1)
		}
		tasks.runtimePools.PermissionTimeout = options.acp.permissionTimeout
	}
	tasks.runtimePools.AllowProviderTokenInSandbox = options.workspaces.allowProviderTokenInSandbox
	tasks.runtimePools.ClusterDNS = options.acp.clusterDNS
	tasks.runtimePools.ProviderProxy = controller.RuntimePoolProviderProxyConfig{
		BaseURL:         options.providerProxy.baseURL,
		Namespace:       options.providerProxy.namespace,
		PodLabels:       providerProxyLabels,
		BearerTokenFile: options.providerProxy.tokenFile,
	}
	tasks.runtimePools.Epochs = control.epochs
	tasks.runtimePools.ControlStore = control.store
	tasks.runtimePools.EnablePDB = true
	tasks.runtimePools.EnableTelemetry = options.telemetry.enabled
	tasks.runtimePools.TelemetryCollectorEgress = options.telemetry.runtimeCollectorEgress
	tasks.runtimePools.E2EPromptWriteAmbiguityMarker = options.acp.e2ePromptWriteAmbiguityMarker
	tasks.runtimePools.ToolboxPolicy = cluster.toolboxPolicy
	tasks.runtimePools.Scheduling = cluster.runtimeScheduling
	tasks.runtimePools.ClusterCapabilities = cluster.capabilities

	tasks.runtimePools.AllowedImages = options.acp.images
	tasks.runtimeAvailability = configuredACPRuntimeAvailability(
		tasks.runtimePools.AllowedImages, tasks.runtimePools.ProviderProxy,
	)
	if err := tasks.runtimePools.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RuntimePool")
		os.Exit(1)
	}
}

func validateDispatchCapacity(options *controllerOptions) {
	if options.acp.maxResidentSessions < 1 || options.acp.maxResidentSessions > 1000 ||
		options.acp.maxRunningPrompts < 1 || options.acp.maxRunningPrompts > options.acp.maxResidentSessions {
		setupLog.Error(nil, "invalid RuntimePool capacity: prompts must be between 1 and resident sessions, which must be between 1 and 1000",
			"maxRunningPrompts", options.acp.maxRunningPrompts, "maxResidentSessions", options.acp.maxResidentSessions)
		os.Exit(1)
	}
	if options.acp.dispatchMaxConcurrentTasks < 1 || options.acp.dispatchMaxConcurrentTasks > 1000 {
		setupLog.Error(nil, "invalid --acp-dispatch-max-concurrent-tasks: must be between 1 and 1000",
			"maxConcurrentTasks", options.acp.dispatchMaxConcurrentTasks)
		os.Exit(1)
	}
}

func (p *controllerProcess) newTaskReconciler() *controller.TaskReconciler {
	options, config, cluster, access := p.options, p.config, p.cluster, p.access
	control, publication, storage, tasks := p.control, p.publication, p.storage, &p.tasks
	mgr, appStorage := cluster.mgr, storage.client
	return &controller.TaskReconciler{
		Publisher: publication.publisher,

		MonitorStore: appStorage,
		ACPRuntimePoolCapacity: corev1alpha1.RuntimePoolCapacitySpec{
			MaxRunningPrompts:   int32(options.acp.maxRunningPrompts),
			MaxResidentSessions: int32(options.acp.maxResidentSessions),
		},
		Client:                       mgr.GetClient(),
		APIReader:                    mgr.GetAPIReader(),
		Scheme:                       mgr.GetScheme(),
		JobBuilder:                   tasks.jobBuilder,
		TaskProvenanceProtected:      config.provenanceProtected,
		GatewayService:               tasks.gateway,
		SessionManager:               control.sessions,
		WebhookNotifier:              tasks.webhookNotifier,
		WebhookDeliveryWorkers:       options.taskWebhooks.deliveryWorkers,
		MaxConcurrentReconciles:      options.reconcile.taskMaxConcurrent,
		KubeClient:                   cluster.kubeClient,
		ResultStore:                  appStorage,
		PlanStore:                    appStorage,
		MessageStore:                 appStorage,
		ArtifactStore:                appStorage,
		ExecutionEventStore:          appStorage,
		DurableControlStore:          control.store,
		AgentExecutionSnapshots:      appStorage,
		RepositoryValidationBindings: appStorage,
		MCPRegistry:                  access.toolRegistry,
		Mode:                         config.mode,
		ACPArtifactRetirer:           publication.artifacts.taskCleanup,
		ACPPublicationReclaimer:      workspacePublicationReclaimer(publication.publisher),
		ControllerEpochManager:       control.epochs,
		ControllerNamespace:          control.namespace,
		ACPAdmissionGate:             control.admissionGate,
		ACPRuntimeImages:             options.acp.images,
		ACPRuntimeNamespace:          options.acp.runtimeNamespace,
		ACPToolboxPolicy:             cluster.toolboxPolicy,
		Identity:                     config.agentIdentity,
		OutboundAccessResolver:       access.resolver,
		BrokeredTransactionExchange:  access.transactionExchange,

		EnforceNamespaceIsolation:     options.isolation.enforceNamespaces,
		ProviderUseAuthorization:      options.providerIdentity.useAuthorizationEnabled,
		ACPProviderProxyEntraIdentity: strings.TrimSpace(options.providerProxy.entraIdentity),
		MaxTasksPerNamespace:          tasks.maxTasksPerNamespace,
		WorkspaceProviderAPIEnabled:   options.workspaces.providerAPIEnabled,
		WorkspaceSettlementProtected:  config.provenanceProtected,
		ACPWorkspaceDispatchEnabled:   options.workspaces.dispatchEnabled,

		ACPWorkspaceDefaultSuspendAfterDetach: options.workspaces.defaultSuspendAfterDetach,
		WorkspaceCredentialFingerprintKey:     storage.workspaceCredentialFingerprintKey,
		ArtifactCapabilitySecret:              publication.artifactCapabilitySecret,

		AIWorkerServiceAccountName:        options.workers.aiServiceAccount,
		VendorWorkerServiceAccountName:    options.workers.vendorServiceAccount,
		ContainerWorkerServiceAccountName: options.workers.containerServiceAccount,
		AIWorkerClusterRoleName:           options.workers.aiClusterRole,
		VendorWorkerClusterRoleName:       options.workers.vendorClusterRole,
		ContainerWorkerClusterRoleName:    options.workers.containerClusterRole,
		WorkerRoleBindingNamePrefix:       options.workers.roleBindingNamePrefix,
		EnforceTransactionCredentialAuth:  config.contextTokenAuthz.Mode == api.ContextTokenAuthorizationModeEnforce,
		TransactionCredentialReadScopes: append(
			[]string(nil),
			config.contextTokenAuthz.SecretCredentialReadScopes()...,
		),
		OutboundAccessTrust: config.outboundTrust,
	}
}

func (p *controllerProcess) setupTeammates() {
	options, config, cluster, control := p.options, p.config, p.cluster, p.control
	mgr, appStorage, tasks := cluster.mgr, p.storage.client, &p.tasks
	teammateKind := corev1alpha1.GroupVersion.WithKind("Teammate")
	_, mappingErr := mgr.GetRESTMapper().RESTMapping(teammateKind.GroupKind(), teammateKind.Version)
	if mappingErr != nil && (options.teammates.enabled || !meta.IsNoMatchError(mappingErr)) {
		setupLog.Error(mappingErr, "unable to discover the Teammate API")
		os.Exit(1)
	}
	if mappingErr != nil {
		return
	}
	hooks, err := controller.NewTeammateHooks(controller.TeammateHookOptions{
		Tasks: tasks.reconciler, Inbox: appStorage, Owners: config.teammateOwners, ProviderProxy: tasks.runtimePools.ProviderProxy,
	})
	if err != nil {
		setupLog.Error(err, "unable to configure Teammate lifecycle")
		os.Exit(1)
	}
	privateTurns, err := controller.NewACPTeammateTurns(controller.ACPTeammateTurnDependencies{
		Enabled: options.teammates.enabled, Store: appStorage, Epochs: control.epochs, Reader: mgr.GetAPIReader(), ReviewAccess: teammate.NewEligibilityAccessReview(cluster.kubeClient), Owners: config.teammateOwners,
	})
	if err != nil {
		setupLog.Error(err, "unable to configure private Teammate turns")
		os.Exit(1)
	}
	if err := (&controller.TeammateReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Inbox: appStorage, Epochs: control.epochs, Hooks: hooks, Enabled: options.teammates.enabled, WatchNamespace: options.isolation.watchNamespace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to register Teammate controller")
		os.Exit(1)
	}
	tasks.teammateTurns = privateTurns
}

func (p *controllerProcess) setupTaskControllers() {
	config, mgr, tasks := p.config, p.cluster.mgr, &p.tasks
	appStorage := p.storage.client
	tasks.reconciler.TeammateTurns = tasks.teammateTurns
	if err := tasks.reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Task")
		os.Exit(1)
	}
	if err := (&controller.TaskWaitReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ExecutionEvents: appStorage,
		TaskProvenanceProtected: config.provenanceProtected,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TaskWait")
		os.Exit(1)
	}
}

func (p *controllerProcess) addOutboxProjector() {
	cluster, control := p.cluster, p.control
	mgr := cluster.mgr
	agentOutboxProjector := &controller.ACPOutboxProjector{
		Client: mgr.GetClient(), Store: control.store, Epochs: control.epochs, WorkerID: cluster.holderID + "-outbox",
	}
	if err := mgr.Add(agentOutboxProjector); err != nil {
		setupLog.Error(err, "unable to add agent outbox projector")
		os.Exit(1)
	}
}

func (p *controllerProcess) newMonitorReconciler() *controller.RepositoryMonitorReconciler {
	options, control, publication := p.options, p.control, p.publication
	mgr, appStorage, tasks := p.cluster.mgr, p.storage.client, &p.tasks
	var branchRebaser controller.RepositoryMonitorBranchRebaser
	if publication.publisher != nil {
		branchRebaser = publication.publisher
	}
	return &controller.RepositoryMonitorReconciler{
		Client:                    mgr.GetClient(),
		APIReader:                 mgr.GetAPIReader(),
		Scheme:                    mgr.GetScheme(),
		Store:                     appStorage,
		ResultStore:               appStorage,
		ArtifactStore:             appStorage,
		DurableControlStore:       control.store,
		SessionDeleter:            control.sessions,
		SessionCleanupCompletions: appStorage,
		SessionIdentity:           tasks.reconciler,
		ControllerEpochManager:    control.epochs,
		EnforceNamespaceIsolation: options.isolation.enforceNamespaces,
		BranchRebaser:             branchRebaser,
		CommentAssetBaseURL:       options.reconcile.monitorCommentAssetBaseURL,
	}
}

func (p *controllerProcess) addDispatcher() {
	options, config, access, control := p.options, p.config, p.access, p.control
	publication, storage, tasks := p.publication, p.storage, &p.tasks
	mgr, appStorage := p.cluster.mgr, storage.client
	control.sessionCleanup.TeammateTurns = tasks.teammateTurns
	acpDispatcher := &controller.ACPDispatcher{
		GatewayService:                    tasks.gateway,
		TeammateTurns:                     tasks.teammateTurns,
		VerificationProfileCatalog:        config.verificationProfiles,
		MonitorPullRequestHead:            tasks.monitors.ReadPullRequestHead,
		ACPProviderProxyEntraIdentity:     strings.TrimSpace(options.providerProxy.entraIdentity),
		WorkspaceCredentialFingerprintKey: storage.workspaceCredentialFingerprintKey,

		Identity:        config.agentIdentity,
		SubstrateRouter: control.substrateRouter,
		Client:          mgr.GetClient(), APIReader: mgr.GetAPIReader(), Store: control.store, ResultStore: appStorage,
		Informers:  mgr.GetCache(),
		EventStore: appStorage, Snapshots: appStorage,
		Epochs: control.epochs, Sessions: publication.continuity,
		Publisher: publication.publisher, ArtifactCapabilitySecret: publication.artifactCapabilitySecret,
		ArtifactReservations: publication.artifacts.collector,
		AdmissionGate:        control.admissionGate,
		IdlePoolTTL:          options.acp.idlePoolTTL,
		MaxConcurrent:        options.acp.dispatchMaxConcurrentTasks,
		MCPRegistry:          access.toolRegistry,
		PromptLeases:         control.promptLeases,
		LiveEvents:           control.liveEvents,
		ACPRuntimeImages:     options.acp.images,
	}
	if err := mgr.Add(acpDispatcher); err != nil {
		setupLog.Error(err, "unable to add ACP dispatcher")
		os.Exit(1)
	}
}

func (p *controllerProcess) addUpgradeDrain() {
	options, mgr, control := p.options, p.cluster.mgr, p.control
	appStorage := p.storage.client
	if strings.TrimSpace(options.upgradeDrain.MarkerNamespace) == "" {
		options.upgradeDrain.MarkerNamespace = control.namespace
	}
	upgradeDrain := controller.NewACPUpgradeDrainCoordinator(
		mgr.GetClient(), mgr.GetAPIReader(), control.epochs, control.store,
		&controller.KubernetesACPUpgradeDrainBarrierObserver{
			Reader: mgr.GetAPIReader(), Outbox: appStorage, Namespace: options.upgradeDrain.WatchNamespace,
		},
		control.admissionGate, options.upgradeDrain,
	)

	upgradeDrain.ControllerNamespace = control.namespace
	upgradeDrain.SubstrateRouter = control.substrateRouter
	if err := mgr.Add(upgradeDrain); err != nil {
		setupLog.Error(err, "unable to add ACP planned-upgrade drain coordinator")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("acp-upgrade-drain", upgradeDrain.ReadyzChecker()); err != nil {
		setupLog.Error(err, "unable to add ACP planned-upgrade readiness check")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupControllers() {
	p.setupAccessControllers()
	p.setupToolControllers()
	p.setupWorkspaceControllers()
	p.setupAgentHostControllers()
	p.setupAgentControllers()
	p.setupGatewayControllers()
	p.setupProviderSkillAndRepositoryControllers()
}

func (p *controllerProcess) setupAccessControllers() {
	options, config, links := p.options, p.config, p.links
	mgr, appStorage := p.cluster.mgr, p.storage.client
	if err := (&controller.OutboundAccessPolicyReconciler{
		Client:                     mgr.GetClient(),
		APIReader:                  mgr.GetAPIReader(),
		ReservedServiceAccount:     config.serviceAccount,
		Scheme:                     mgr.GetScheme(),
		Trust:                      config.outboundTrust,
		AIWorkerServiceAccountName: options.workers.aiServiceAccount,
		MaxDelegationAge:           options.agentIdentity.maxDelegationAge,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OutboundAccessPolicy")
		os.Exit(1)
	}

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
	connectionReconciler := &controller.ConnectionReconciler{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		Scheme:      mgr.GetScheme(),
		Credentials: appStorage,
		Consents:    appStorage,
	}
	connectionReconciler.Revoker = links.oauth
	if err := connectionReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Connection")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupToolControllers() {
	options, config, mgr, links := p.options, p.config, p.cluster.mgr, p.links
	if err := (&controller.ToolReconciler{
		SubstrateMCPToolsEnabled: options.substrate.mcpToolsEnabled,
		SubstrateConfig:          options.substrate.config,
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),

		EnforceNamespaceIsolation:      options.isolation.enforceNamespaces,
		WorkspaceProviderAPIEnabled:    options.workspaces.providerAPIEnabled,
		OutboundAccessTrust:            config.outboundTrust,
		AllowPrivateConnectorEndpoints: links.allowPrivateEndpoints,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Tool")
		os.Exit(1)
	}

	if err := (&controller.SubstrateActorPoolReconciler{
		SubstrateMCPToolsEnabled: options.substrate.mcpToolsEnabled,
		SubstrateConfig:          options.substrate.config,
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SubstrateActorPool")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupWorkspaceControllers() {
	if !p.workspaceControllersRequired() {
		return
	}
	p.setupWorkspaceLifecycleControllers()
	p.setupWorkspaceRuntimeControllers()
}

func (p *controllerProcess) workspaceControllersRequired() bool {
	options, config, mgr := p.options, p.config, p.cluster.mgr
	if options.workspaces.providerAPIEnabled {
		return true
	}
	workspaceAPIsInstalled, err := workspaceCleanupAPIsInstalled(mgr.GetRESTMapper())
	if err != nil {
		setupLog.Error(err, "unable to discover workspace cleanup APIs")
		os.Exit(1)
	}
	if !workspaceAPIsInstalled {
		setupLog.Info("workspace CRDs are not installed; skipping cleanup-only workspace controllers")
	}
	if workspaceAPIsInstalled && !config.provenanceProtected {
		setupLog.Info("Task provenance admission is disabled; class-backed Task settlement runs non-destructively and workspaces require explicit deletion")
	}
	return workspaceAPIsInstalled
}

func (p *controllerProcess) setupWorkspaceLifecycleControllers() {
	options, mgr := p.options, p.cluster.mgr
	if err := (&controller.ExecutionWorkspaceProviderReconciler{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		RESTMapper:  mgr.GetRESTMapper(),
		CleanupOnly: !options.workspaces.providerAPIEnabled,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceProviderCore")
		os.Exit(1)
	}
	if err := (&controller.ExecutionWorkspaceReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		RESTMapper:              mgr.GetRESTMapper(),
		AdmissionLeaseNamespace: currentPodNamespace(),
		CleanupOnly:             !options.workspaces.providerAPIEnabled,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceCore")
		os.Exit(1)
	}
	if err := (&controller.ExecutionWorkspaceClassReconciler{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		RESTMapper:  mgr.GetRESTMapper(),
		CleanupOnly: !options.workspaces.providerAPIEnabled,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ExecutionWorkspaceClassCore")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupWorkspaceRuntimeControllers() {
	options, mgr, control := p.options, p.cluster.mgr, p.control
	checkpointAPIInstalled, err := workspaceCheckpointAPIInstalled(mgr.GetRESTMapper())
	if err != nil {
		setupLog.Error(err, "unable to discover workspace checkpoint API")
		os.Exit(1)
	}
	if checkpointAPIInstalled {
		if err := (&controller.WorkspaceCheckpointRoutingReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), CleanupOnly: !options.workspaces.providerAPIEnabled,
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
		DurableControlStore: control.store,
		Recorder:            mgr.GetEventRecorder("acp-workspace-retention"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ACPWorkspaceRetention")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupAgentHostControllers() {
	options, cluster, links := p.options, p.cluster, p.links
	mgr := cluster.mgr
	if !options.agentHosts.enabled {
		return
	}
	controllerLabels, err := parseExactLabels(options.agentHosts.controllerPodLabels)
	if err != nil {
		setupLog.Error(fmt.Errorf("--agent-host-controller-pod-labels: %w", err), "invalid agent host configuration")
		os.Exit(1)
	}
	if err := (&controller.AgentHostReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Scheme:              mgr.GetScheme(),
		HostNamespace:       strings.TrimSpace(options.agentHosts.namespace),
		AgentImage:          strings.TrimSpace(options.agentHosts.agentImage),
		ClusterCapabilities: cluster.capabilities,
		Controller: agenthost.ControllerPeer{
			Namespace: currentPodNamespace(),
			PodLabels: controllerLabels,
		},
		IdleStatus:      agenthost.HTTPStatusReader{},
		HostCredentials: links.hostCredentials,
		GitHubAccounts:  agenthost.GitHubAccounts{},
		Membership:      agentHostMembership(links.githubSignIn),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentHost")
		os.Exit(1)
	}
	if links.hostCredentials != nil {
		if err := (&controller.AgentHostProvisioner{
			Client:          mgr.GetClient(),
			HostCredentials: links.hostCredentials,
			GitHubAccounts:  agenthost.GitHubAccounts{},
			Recorder:        mgr.GetEventRecorder("agenthost-provisioner"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AgentHostProvisioner")
			os.Exit(1)
		}
	}
}

func (p *controllerProcess) setupAgentControllers() {
	config, cluster, access, control := p.config, p.cluster, p.access, p.control
	mgr := cluster.mgr
	if err := (&controller.AgentReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Mode:          config.mode,
		ToolboxPolicy: cluster.toolboxPolicy,
		Identity:      config.agentIdentity,
		APIReader:     mgr.GetAPIReader(),
		IdentityVerifier: func() controller.AgentIdentityVerifier {
			if config.agentIdentitySource == nil {
				return nil
			}
			return config.agentIdentitySource
		}(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Agent")
		os.Exit(1)
	}

	if err := (&controller.AgentRuntimeReconciler{
		Client:                 mgr.GetClient(),
		APIReader:              mgr.GetAPIReader(),
		Scheme:                 mgr.GetScheme(),
		MCPRegistry:            access.toolRegistry,
		ControllerEpochManager: control.epochs,
		ControlStore:           control.store,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentRuntime")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupGatewayControllers() {
	if !p.options.gateway.config.Enabled {
		return
	}
	mgr := p.cluster.mgr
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
		GatewayService: p.tasks.gateway,
		Client:         mgr.GetClient(), Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GatewayBinding")
		os.Exit(1)
	}
}

func (p *controllerProcess) setupProviderSkillAndRepositoryControllers() {
	options, config, control, tasks := p.options, p.config, p.control, &p.tasks
	mgr, appStorage := p.cluster.mgr, p.storage.client
	if err := (&controller.ProviderReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Identities: config.providerIdentityVerifier,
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
		ACPDispatchMaxConcurrentTasks: options.acp.dispatchMaxConcurrentTasks,
		PublicationStore:              control.store,
		VerificationProfileCatalog:    config.verificationProfiles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RepositoryScan")
		os.Exit(1)
	}

	if err := tasks.monitors.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RepositoryMonitor")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder
}

func (p *controllerProcess) addHealthChecks() {
	config, cluster := p.config, p.cluster
	mgr := cluster.mgr
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if config.managerAdmissionEnabled {
		if err := mgr.AddReadyzCheck("webhook", webhookReadyChecker(cluster.webhookCertsReady, cluster.certificateSyncer.ReadyChecker(cluster.webhookServer.StartedChecker()))); err != nil {
			setupLog.Error(err, "unable to set up webhook ready check")
			os.Exit(1)
		}
	}
}

func (p *controllerProcess) serveAPI() {
	mgr := p.cluster.mgr
	tools.RegisterProxyPRTools(mgr.GetClient())
	apiServer := p.newAPIServer()
	p.registerMCPBroker(apiServer)
	if err := mgr.Add(apiServer); err != nil {
		setupLog.Error(err, "unable to add API server")
		os.Exit(1)
	}
}

func resolveOIDCConfig(options *controllerOptions) api.OIDCConfig {
	parsedOIDCScopes, err := api.ParseOIDCScopes(options.oidc.scopes)
	if err != nil {
		setupLog.Error(err, "invalid --oidc-scopes")
		os.Exit(1)
	}
	return api.OIDCConfig{
		PersonalSignInClaim: options.teammates.claim, PersonalSignInValue: options.teammates.value,
		Issuer:          options.oidc.issuer,
		Audience:        options.oidc.audience,
		JWKSURL:         options.oidc.jwksURL,
		AllowedSubjects: splitCommaList(options.oidc.allowedSubjects),
		Namespace:       options.oidc.namespace,
		Scopes:          parsedOIDCScopes,
	}
}

func resolveMCPServerConfig(options *controllerOptions, oidcConfig api.OIDCConfig) api.MCPServerConfig {
	canonicalMCPResourceURL, err := api.ParseMCPResourceURL(options.mcp.resourceURL)
	if err != nil {
		setupLog.Error(err, "invalid --mcp-resource-url")
		os.Exit(1)
	}
	mcpConfig := api.MCPServerConfig{Enabled: options.mcp.enabled, MaxConcurrent: options.mcp.maxConcurrent, ResourceURL: canonicalMCPResourceURL}
	if err := mcpConfig.ValidateOAuth(oidcConfig); err != nil {
		setupLog.Error(err, "invalid MCP configuration")
		os.Exit(1)
	}
	return mcpConfig
}

func (p *controllerProcess) addAHPHost(oidcConfig api.OIDCConfig) *ahphost.Host {
	options, config, mgr, control := p.options, p.config, p.cluster.mgr, p.control
	appStorage := p.storage.client
	if !options.ahp.enabled {
		return nil
	}
	if err := validateAHPSignIn(oidcConfig); err != nil {
		setupLog.Error(err, "invalid AHP configuration")
		os.Exit(1)
	}
	if err := validateAHPProvenance(config.provenanceProtected); err != nil {
		setupLog.Error(err, "invalid AHP configuration")
		os.Exit(1)
	}
	if err := validateAHPWorkspaceClass(options.ahp.backend.WorkspaceClass, options.workspaces.providerAPIEnabled, options.workspaces.dispatchEnabled); err != nil {
		setupLog.Error(err, "invalid AHP configuration")
		os.Exit(1)
	}
	if err := validateAHPWorkspace(options.ahp.backend, options.isolation.watchNamespace, control.namespace, options.acp.runtimeNamespace); err != nil {
		setupLog.Error(err, "invalid AHP workspace configuration")
		os.Exit(1)
	}
	ahpHost, err := newAHPHost(appStorage, options.ahp.tokenMaxTTL, api.AHPTokenOwnerCheck(oidcConfig))
	if err != nil {
		setupLog.Error(err, "unable to set up the AHP host")
		os.Exit(1)
	}
	if err := mgr.Add(ahpHost); err != nil {
		setupLog.Error(err, "unable to add the AHP host")
		os.Exit(1)
	}
	return ahpHost
}

func (p *controllerProcess) newAPIServer() *api.Server {
	options, config, cluster, access := p.options, p.config, p.cluster, p.access
	links, control, publication, tasks := p.links, p.control, p.publication, &p.tasks
	storage, appStorage := p.storage, p.storage.client
	mgr, watchNamespace := cluster.mgr, options.isolation.watchNamespace
	var publisherControllerEpochs api.ControllerEpochFenceSource
	var connectorToolEffects store.ExternalEffectStore
	if control.store != nil {
		publisherControllerEpochs = api.NewControllerEpochStoreFenceSource(control.store)
		connectorToolEffects = control.store
	}
	oidcConfig := resolveOIDCConfig(options)
	mcpConfig := resolveMCPServerConfig(options, oidcConfig)
	ahpHost := p.addAHPHost(oidcConfig)
	chatConfig := options.chat
	chatConfig.LinkedAccounts = links.chatAccounts
	chatConfig.ConnectorsEnabled = options.connectors.enabled
	chatConfig.RuntimeAvailability = tasks.runtimeAvailability
	chatConfig.ProviderIdentities = config.providerIdentityTokens
	teammateAPI := api.TeammateAPIConfig{Enabled: options.teammates.enabled, Store: appStorage, OwnerEnrolled: config.teammateOwners.IsEnrolled}
	return api.NewServer(mgr.GetClient(), control.sessions, api.ServerConfig{
		TeammateEvidenceCallers:     config.teammateEvidenceCallers,
		Teammates:                   teammateAPI,
		TeammateTurns:               teammateAPI.TurnVerifier(mgr.GetAPIReader()),
		TeammateIdentities:          api.NewTeammateIdentityGuard(mgr.GetAPIReader(), watchNamespace),
		SubstrateMCPProxy:           api.SubstrateMCPProxyConfig{Router: config.substrateMCPRouter},
		Port:                        options.apiServer.port,
		NativeSessionMaxBytes:       options.nativeSessions.maxBytes,
		WatchNamespace:              watchNamespace,
		ExecutionMode:               config.mode,
		EnforceNamespaceIsolation:   options.isolation.enforceNamespaces,
		NamespaceIsolationObservers: config.namespaceObservers,
		NamespaceIsolationObserverAuditLog: agentIdentityAuditLogger(options.logging).WithName(
			"namespace-isolation-observer-audit"),
		OIDC:                      oidcConfig,
		ContextTokens:             config.contextTokens,
		ContextTokenAuthorization: config.contextTokenAuthz,
		ResultStore:               appStorage,
		SessionStore:              appStorage,
		PlanStore:                 appStorage,
		MessageStore:              appStorage,
		ArtifactStore:             appStorage,
		ArtifactReservations:      publication.artifacts.runtimeReservations,
		AgentExecutionSnapshots:   appStorage,
		ExternalEffects:           control.store,
		MemoryStore:               appStorage,
		MemoryProposalStore:       appStorage,
		MemoryConsolidationStore:  appStorage,
		SecurityStore:             appStorage,
		RepositoryMonitorStore:    appStorage,
		ExecutionEventStore:       appStorage,
		LiveEvents:                control.liveEvents,
		GatewayEventStore:         appStorage,
		GatewayDeliveryStore:      appStorage,
		GatewayService:            tasks.gateway,
		HealthChecker:             appStorage,
		Clientset:                 cluster.kubeClient,
		APIReader:                 mgr.GetAPIReader(),
		ControllerEpochs:          publisherControllerEpochs,
		TaskProvenanceProtected:   config.provenanceProtected,
		E2EPromptFaultEnabled:     strings.TrimSpace(options.acp.e2ePromptWriteAmbiguityMarker) != "",
		Connectors:                links.config,
		GitHubSignIn:              links.githubSignIn,
		AHP:                       ahpHost,
		AHPBackend:                ahpBackendFor(ahpHost, options.ahp.backend),
		RESTConfig:                mgr.GetConfig(),
		ConnectorTools: api.ConnectorToolExecutionConfig{
			Enabled:                          options.connectors.enabled,
			OutboundAccess:                   access.resolver,
			KubeClient:                       cluster.kubeClient,
			TransactionExchange:              access.transactionExchange,
			EnforceTransactionCredentialAuth: config.contextTokenAuthz.Mode == api.ContextTokenAuthorizationModeEnforce,
			TransactionCredentialReadScopes:  config.contextTokenAuthz.SecretCredentialReadScopes(),
			ExternalEffects:                  connectorToolEffects,
			ControllerEpochs:                 publisherControllerEpochs,
		},
		DashboardEnabled:                  options.apiServer.dashboardEnabled,
		AgentUseAuthorization:             options.agentIdentity.useAuthorizationEnabled,
		ProviderUseAuthorization:          options.providerIdentity.useAuthorizationEnabled,
		OperatorAccess:                    api.OperatorAccessConfig{Enabled: options.workspaces.operatorAccessEnabled},
		MCP:                               mcpConfig,
		TaskWebhookKeys:                   tasks.webhookKeys,
		AgentIdentityAudit:                access.auditBuffer,
		ClusterCapabilities:               cluster.capabilities,
		Chat:                              chatConfig,
		WorkspaceCredentialFingerprintKey: storage.workspaceCredentialFingerprintKey,
	})
}

func (p *controllerProcess) registerMCPBroker(apiServer *api.Server) {
	options, config, cluster, access := p.options, p.config, p.cluster, p.access
	control, tasks := p.control, &p.tasks
	mgr, appStorage := cluster.mgr, p.storage.client
	var brokerInbox controller.TeammateBrokerInbox
	var brokerMonitors controller.TeammateBrokerMonitorReader
	if options.teammates.enabled {
		brokerInbox = appStorage
		brokerMonitors = appStorage
	}
	mcpBroker, err := controller.NewProductionACPMCPBroker(controller.ACPMCPBrokerDependencies{
		TeammateInbox: brokerInbox, TeammateMonitors: brokerMonitors,
		TaskProvenanceProtected: config.provenanceProtected,
		GatewayService:          tasks.gateway,
		SubstrateMCPRouter:      config.substrateMCPRouter,
		Reader:                  mgr.GetAPIReader(), Epochs: control.epochs, ControlStore: control.store,
		AgentExecutionSnapshots: appStorage,
		ExecutionEvents:         appStorage,
		PromptLeases:            control.promptLeases,
		ValidationRefusals:      appStorage,
		KubeClient:              cluster.kubeClient, Registry: access.toolRegistry,
		OutboundAccess: access.resolver, TransactionExchange: access.transactionExchange,
		Connections:                      access.resolver.Connections,
		ConnectorReadScopes:              append([]string(nil), config.contextTokenAuthz.ConnectorReadScopes...),
		EnforceTransactionCredentialAuth: config.contextTokenAuthz.Mode == api.ContextTokenAuthorizationModeEnforce,
		TransactionCredentialReadScopes:  config.contextTokenAuthz.SecretCredentialReadScopes(),
		ContextFactory:                   p.newBrokeredToolContext,
	})
	if err != nil {
		setupLog.Error(err, "unable to construct ACP MCP broker")
		os.Exit(1)
	}
	if err := apiServer.RegisterACPMCPBroker(mcpBroker); err != nil {
		setupLog.Error(err, "unable to register ACP MCP broker")
		os.Exit(1)
	}
}

func (p *controllerProcess) newBrokeredToolContext(
	ctx context.Context, request harnessv2.MCPBrokerCallRequest,
) (*tools.ToolContext, error) {
	options, config, cluster, control := p.options, p.config, p.cluster, p.control
	mgr, appStorage, tasks := cluster.mgr, p.storage.client, &p.tasks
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
		gatewayReplySender = api.NewBrokeredGatewayReplySender(mgr.GetAPIReader(), tasks.gateway,
			crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, dataGuard)
	}
	return &tools.ToolContext{
		Client: mgr.GetClient(), PolicyReader: mgr.GetAPIReader(), KubeClient: cluster.kubeClient, Namespace: request.Namespace,
		SessionID: string(request.Authorization.RuntimeSessionUID), TaskID: task.Name,
		SealTaskCreate: controller.ACPChildTaskSealer(mgr.GetAPIReader(), task.Namespace, task.Name, task.UID),
		TaskUID:        task.UID, ParentTaskID: task.ParentTaskID, AgentName: task.AgentName, AgentUID: task.AgentUID,
		OperationID: string(request.Metadata.OperationID), ExternalEffects: control.store,
		ExecutionEvents: appStorage,
		Tenant:          request.Namespace, WatchNamespace: options.isolation.watchNamespace,
		EnforceNamespaceIsolation: options.isolation.enforceNamespaces, Brokered: true,
		TaskProvenanceProtected:      config.provenanceProtected,
		RepositoryValidationBindings: appStorage,
		ResultStore:                  appStorage, SessionDeleter: control.sessions,
		MessageStore: api.NewTaskMessageStore(mgr.GetAPIReader(), appStorage,
			crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, config.provenanceProtected, dataGuard),
		GatewayReplySender: gatewayReplySender,
		DashboardEnabled:   options.apiServer.dashboardEnabled,
		MemoryReader:       appStorage, MemoryRecallRecorder: appStorage,
		MemoryProposalWriter: api.NewTaskMemoryProposalWriter(mgr.GetAPIReader(), appStorage,
			crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, dataGuard),
		TranscriptSearcher: api.NewTaskTranscriptSearcher(mgr.GetAPIReader(), appStorage, appStorage,
			crclient.ObjectKey{Namespace: task.Namespace, Name: task.Name}, task.UID, config.provenanceProtected, dataGuard),
	}, nil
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

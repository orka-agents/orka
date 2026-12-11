package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentidentity"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/outboundaccess"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
)

func TestManagerSchemeExcludesNativeProviderAPIs(t *testing.T) {
	for _, gvk := range []schema.GroupVersionKind{
		{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"},
		{Group: "acp.workspace.orka.ai", Version: "v1alpha1", Kind: "RuntimeProviderConfig"},
		{Group: "fake.workspace.orka.ai", Version: "v1alpha1", Kind: "FakeWorkspaceProfile"},
	} {
		if _, err := scheme.New(gvk); err == nil {
			t.Fatalf("Core registered provider API %s", gvk)
		}
	}
}

func TestBrokeredDelegateTaskSubjectTokenResolverUsesOwnedIncomingSecret(t *testing.T) {
	parent := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: "parent", Namespace: "team-a", UID: types.UID("parent-uid"),
		Annotations: map[string]string{labels.AnnotationTransactionTokenSecret: "parent-token"},
	}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "parent-token", Namespace: parent.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1alpha1.GroupVersion.String(), Kind: taskResourceKind, Name: parent.Name, UID: parent.UID,
			}},
		},
		Data: map[string][]byte{"token": []byte(" request-scoped-token ")},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	resolver := newBrokeredDelegateTaskSubjectTokenResolver(reader, "")

	token, err := resolver(context.Background(), parent, contexttoken.TTSTokenSourceIncoming)
	if err != nil {
		t.Fatalf("resolve incoming subject token: %v", err)
	}
	if token != "request-scoped-token" {
		t.Fatalf("resolved token = %q, want request-scoped token", token)
	}
}

func TestControllerHolderIDIsProcessIncarnationUnique(t *testing.T) {
	first := controllerHolderIDForIncarnation("workstation", "first-process")
	second := controllerHolderIDForIncarnation("workstation", "second-process")
	if first == second {
		t.Fatalf("holder IDs for distinct process incarnations match: %q", first)
	}
	if first == "workstation" || second == "workstation" {
		t.Fatal("holder ID omitted its process incarnation")
	}
}

func TestValidateDisabledSubstrateRecoveryConfig(t *testing.T) {
	validConfig := controller.SubstrateConfig{
		APIEndpoint:           "api.ate-system.svc:443",
		APIInsecureSkipVerify: true,
		APICertFile:           "/run/substrate-client/credential-bundle.pem",
		APIKeyFile:            "/run/substrate-client/credential-bundle.pem",
		RouterURL:             "https://atenet-router.ate-system.svc:443",
	}
	invalidConfig := validConfig
	invalidConfig.APIInsecureSkipVerify = false
	unauthenticatedConfig := validConfig
	unauthenticatedConfig.APICertFile, unauthenticatedConfig.APIKeyFile = "", ""
	bearerConfig := unauthenticatedConfig
	bearerConfig.APIBearerTokenFile = "/var/run/substrate/token"

	pool := func(name string, provider corev1alpha1.WorkspaceProvider) *corev1alpha1.RuntimePool {
		return &corev1alpha1.RuntimePool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"},
			Spec: corev1alpha1.RuntimePoolSpec{
				ExecutionWorkspace: &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{Provider: provider},
			},
		}
	}
	journal := func(label string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: "retained-native-data", Namespace: "controller-system", Labels: map[string]string{label: "true"},
		}}
	}
	actorPool := func(namespace string, owned bool) *corev1alpha1.SubstrateActorPool {
		pool := &corev1alpha1.SubstrateActorPool{
			ObjectMeta: metav1.ObjectMeta{Name: "native-mcp", Namespace: namespace},
		}
		if owned {
			pool.Finalizers = []string{"orka.ai/substrate-actor-pool-cleanup"}
		}
		return pool
	}
	mcpTool := func(namespace string, owned bool) *corev1alpha1.Tool {
		tool := &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Name: "native-tool", Namespace: namespace},
		}
		if owned {
			tool.Finalizers = []string{"orka.ai/substrate-mcp-tool-actor-cleanup"}
		}
		return tool
	}
	tests := []struct {
		name      string
		objects   []client.Object
		config    controller.SubstrateConfig
		configErr error
		wantError string
	}{
		{
			name:      "no existing pools ignores disabled provider configuration",
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},
		{
			name:    "agent sandbox pool does not require substrate recovery",
			objects: []client.Object{pool("sandbox", corev1alpha1.WorkspaceProviderAgentSandbox)},
			config:  invalidConfig,
		},

		{
			name:      "existing actor pool requires control authentication",
			objects:   []client.Object{actorPool("team-a", true)},
			config:    unauthenticatedConfig,
			wantError: "SubstrateActorPool team-a/native-mcp requires valid recovery configuration",
		},
		{
			name:      "existing actor pool preserves configuration parse failure",
			objects:   []client.Object{actorPool("team-a", true)},
			config:    validConfig,
			configErr: errors.New("invalid disabled-only duration"),
			wantError: "parse substrate recovery configuration for existing SubstrateActorPool",
		},
		{
			name:    "existing actor pool accepts valid recovery configuration",
			objects: []client.Object{actorPool("team-a", true)},
			config:  validConfig,
		},
		{
			name:    "existing actor pool accepts bearer control recovery configuration",
			objects: []client.Object{actorPool("team-a", true)},
			config:  bearerConfig,
		},
		{
			name:      "existing actor pool and MCP tool require the router identity",
			objects:   []client.Object{actorPool("team-a", true), mcpTool("team-a", true)},
			config:    bearerConfig,
			wantError: "Tool team-a/native-tool requires valid recovery configuration",
		},
		{
			name:      "actor pool outside the watch namespace is not managed",
			objects:   []client.Object{actorPool("team-b", true)},
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},
		{
			name:      "unused actor pool ignores disabled provider configuration",
			objects:   []client.Object{actorPool("team-a", false)},
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},
		{
			name:      "dedicated MCP tool requires control authentication",
			objects:   []client.Object{mcpTool("team-a", true)},
			config:    unauthenticatedConfig,
			wantError: "Tool team-a/native-tool requires valid recovery configuration",
		},
		{
			name:      "dedicated MCP tool preserves configuration parse failure",
			objects:   []client.Object{mcpTool("team-a", true)},
			config:    validConfig,
			configErr: errors.New("invalid disabled-only duration"),
			wantError: "parse substrate recovery configuration for existing Tool",
		},
		{
			name:      "dedicated MCP tool requires the router pod-certificate identity",
			objects:   []client.Object{mcpTool("team-a", true)},
			config:    bearerConfig,
			wantError: "pod-certificate identity",
		},
		{
			name:    "dedicated MCP tool accepts valid recovery configuration",
			objects: []client.Object{mcpTool("team-a", true)},
			config:  validConfig,
		},
		{
			name:      "unused MCP tool ignores disabled provider configuration",
			objects:   []client.Object{mcpTool("team-a", false)},
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},
		{
			name:      "MCP tool outside the watch namespace is not managed",
			objects:   []client.Object{mcpTool("team-b", true)},
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},

		{
			name:      "ordinary configmap does not require recovery credentials",
			objects:   []client.Object{journal("example.invalid/unrelated")},
			config:    invalidConfig,
			configErr: errors.New("invalid disabled-only duration"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reader client.Reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			err := validateDisabledSubstrateRecoveryConfig(
				context.Background(), reader, "team-a", tt.config, tt.configErr,
			)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("validate disabled substrate recovery config: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("validation error = %v, want substring %q", err, tt.wantError)
			}
		})
	}
}

func TestValidateSubstrateStartupConfigRejectsRemovedSettingsUnconditionally(t *testing.T) {
	_, removedErr := controller.SubstrateConfigFromEnv(func(key string) string {
		if key == "ORKA_SUBSTRATE_ACTOR_DNS_SUFFIX" {
			return "actors.example"
		}
		return ""
	})
	if !errors.Is(removedErr, controller.ErrRemovedSubstrateSetting) {
		t.Fatalf("removed setting error = %v", removedErr)
	}
	var empty controller.SubstrateConfig
	for _, mcpToolsEnabled := range []bool{false, true} {
		err := validateSubstrateStartupConfig(mcpToolsEnabled, empty, removedErr)
		if !errors.Is(err, controller.ErrRemovedSubstrateSetting) {
			t.Fatalf("mcpToolsEnabled=%v: removed setting was not rejected: %v", mcpToolsEnabled, err)
		}
	}
	parseErr := errors.New("invalid disabled-only duration")
	if err := validateSubstrateStartupConfig(false, empty, parseErr); err != nil {
		t.Fatalf("disabled MCP Tools rejected an unrelated configuration error: %v", err)
	}
	if err := validateSubstrateStartupConfig(true, empty, parseErr); err == nil {
		t.Fatal("enabled MCP Tools accepted a configuration parse error")
	}
}

func TestValidateStaticTrustedServiceReferences(t *testing.T) {
	sameNamespace, err := outboundaccess.ParseTrustedServiceReferences("team-a/gateway:8443")
	if err != nil {
		t.Fatal(err)
	}
	crossNamespace, err := outboundaccess.ParseTrustedServiceReferences("shared/gateway:8443")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateStaticTrustedServiceReferences("team-a", outboundaccess.TrustConfig{
		Gateways: sameNamespace,
	}); err != nil {
		t.Fatalf("same-namespace trust rejected: %v", err)
	}
	if err := validateStaticTrustedServiceReferences("team-a", outboundaccess.TrustConfig{
		TokenEndpoints: crossNamespace,
	}); err == nil || !strings.Contains(err.Error(), `must be in controller watch namespace "team-a"`) {
		t.Fatalf("cross-namespace trust error = %v", err)
	}
}

func TestCurrentControllerHolderIDPreservesExplicitOverride(t *testing.T) {
	t.Setenv("ORKA_CONTROLLER_HOLDER_ID", " explicit-controller ")
	if got := currentControllerHolderID(); got != "explicit-controller" {
		t.Fatalf("currentControllerHolderID() = %q, want explicit-controller", got)
	}
}

func TestBrokeredDelegateTaskSubjectTokenResolverRejectsUnownedIncomingSecret(t *testing.T) {
	parent := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Name: "parent", Namespace: "team-a", UID: types.UID("parent-uid"),
		Annotations: map[string]string{labels.AnnotationTransactionTokenSecret: "other-token"},
	}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-token", Namespace: parent.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: corev1alpha1.GroupVersion.String(), Kind: taskResourceKind, Name: "other", UID: types.UID("other-uid"),
			}},
		},
		Data: map[string][]byte{"token": []byte("must-not-be-used")},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	resolver := newBrokeredDelegateTaskSubjectTokenResolver(reader, "")

	_, err := resolver(context.Background(), parent, contexttoken.TTSTokenSourceIncoming)
	if err == nil || !strings.Contains(err.Error(), "not owned by the parent Task") {
		t.Fatalf("resolve incoming subject token error = %v, want owner rejection", err)
	}
}

func TestBrokeredDelegateTaskSubjectTokenResolverReadsControllerServiceAccountPerRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service-account-token")
	if err := os.WriteFile(path, []byte(" controller-service-account-token "), 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := newBrokeredDelegateTaskSubjectTokenResolver(nil, path)

	token, err := resolver(context.Background(), &corev1alpha1.Task{}, contexttoken.TTSTokenSourceServiceAccount)
	if err != nil {
		t.Fatalf("resolve service account subject token: %v", err)
	}
	if token != "controller-service-account-token" {
		t.Fatalf("resolved service account token = %q", token)
	}
}

func TestWorkspacePublisherClientFromEnvUsesBoundedFallbackWithoutPublisher(t *testing.T) {
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_URL", "")
	t.Setenv("ORKA_ACP_ARTIFACT_CAPABILITY_SECRET_FILE", "")

	publisherClient, artifactSecret, gotLimit, err := workspacePublisherClientFromEnv(context.Background(), startupRetry{})
	if err != nil {
		t.Fatal(err)
	}
	if publisherClient != nil {
		t.Fatal("Workspace/Publisher client is non-nil")
	}
	if len(artifactSecret) != 0 {
		t.Fatalf("artifact capability secret length = %d, want 0", len(artifactSecret))
	}
	if gotLimit != artifactcap.DefaultWorkspaceArtifactMaxBytes {
		t.Fatalf("workspace artifact fallback = %d, want %d", gotLimit, artifactcap.DefaultWorkspaceArtifactMaxBytes)
	}
}

func TestWorkspacePublisherClientFromEnvNegotiatesWorkspaceArtifactLimit(t *testing.T) {
	const wantLimit = int64(192 << 20)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != publisherservice.CapabilitiesPath {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(publisherservice.CapabilitiesResponse{
			Protocol: publisherservice.ProtocolVersion,
			Limits: publisherservice.CapabilityLimits{
				MaxWorkspaceArtifactBytes: wantLimit,
			},
		}); err != nil {
			t.Errorf("encode capabilities: %v", err)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	bearerPath := filepath.Join(dir, "controller-token")
	capabilityPath := filepath.Join(dir, "capability-secret")
	if err := os.WriteFile(bearerPath, []byte("controller-token-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capabilityPath, []byte("capability-secret-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_URL", server.URL)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CONTROLLER_TOKEN_FILE", bearerPath)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CAPABILITY_SECRET_FILE", capabilityPath)
	t.Setenv("ORKA_ACP_ARTIFACT_CAPABILITY_SECRET_FILE", "")

	publisherClient, artifactSecret, gotLimit, err := workspacePublisherClientFromEnv(context.Background(), startupRetry{})
	if err != nil {
		t.Fatal(err)
	}
	if publisherClient == nil {
		t.Fatal("Workspace/Publisher client is nil")
	}
	if len(artifactSecret) != 0 {
		t.Fatalf("artifact capability secret length = %d, want 0", len(artifactSecret))
	}
	if gotLimit != wantLimit {
		t.Fatalf("workspace artifact limit = %d, want %d", gotLimit, wantLimit)
	}
}

func TestWorkspacePublisherClientFromEnvRejectsInvalidArtifactCapability(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(publisherservice.CapabilitiesResponse{
			Protocol: publisherservice.ProtocolVersion,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	bearerPath := filepath.Join(dir, "controller-token")
	capabilityPath := filepath.Join(dir, "capability-secret")
	if err := os.WriteFile(bearerPath, []byte("controller-token-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capabilityPath, []byte("capability-secret-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_URL", server.URL)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CONTROLLER_TOKEN_FILE", bearerPath)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CAPABILITY_SECRET_FILE", capabilityPath)
	t.Setenv("ORKA_ACP_ARTIFACT_CAPABILITY_SECRET_FILE", "")

	if _, _, _, err := workspacePublisherClientFromEnv(context.Background(), startupRetry{}); err == nil {
		t.Fatal("workspacePublisherClientFromEnv() error = nil, want invalid Publisher limit")
	}
}

func TestACPArtifactRetentionWiringFailsClosedForUnsafeV2Root(t *testing.T) {
	if _, err := newACPArtifactRetentionWiring("relative/artifacts"); err == nil {
		t.Fatal("newACPArtifactRetentionWiring() error = nil, want unsafe-root error")
	}
}

func TestManagerCacheOptions(t *testing.T) {
	childTypes := []client.Object{
		&appsv1.Deployment{},
		&appsv1.ReplicaSet{},
		&corev1.Pod{},
		&corev1.Service{},
		&corev1.Secret{},
		&networkingv1.NetworkPolicy{},
		&policyv1.PodDisruptionBudget{},
	}
	tests := []struct {
		name                string
		watchNamespace      string
		runtimeNamespace    string
		controllerNamespace string
		wantDefault         []string
		wantRuntimeChild    []string
		wantConfigMaps      []string
		wantChildOverrides  bool
	}{
		{
			name:             "cluster-wide watch is unrestricted",
			runtimeNamespace: "orka-runtimes",
		},
		{
			name:               "tenant defaults and distinct runtime child namespace",
			watchNamespace:     "tenant-a",
			runtimeNamespace:   "orka-runtimes",
			wantDefault:        []string{"tenant-a"},
			wantRuntimeChild:   []string{"orka-runtimes", "tenant-a"},
			wantChildOverrides: true,
		},
		{
			name:               "identical tenant and runtime namespaces are deduplicated",
			watchNamespace:     "tenant-a",
			runtimeNamespace:   "tenant-a",
			wantDefault:        []string{"tenant-a"},
			wantRuntimeChild:   []string{"tenant-a"},
			wantChildOverrides: true,
		},
		{
			name:               "v2 runtime children use the isolated runtime namespace",
			watchNamespace:     "tenant-a",
			runtimeNamespace:   "orka-runtimes",
			wantDefault:        []string{"tenant-a"},
			wantRuntimeChild:   []string{"orka-runtimes", "tenant-a"},
			wantChildOverrides: true,
		},
		{
			name:             "blank runtime namespace keeps tenant defaults",
			watchNamespace:   "tenant-a",
			runtimeNamespace: " ",
			wantDefault:      []string{"tenant-a"},
			wantRuntimeChild: []string{"tenant-a"},
		},
		{
			name:           "checkpoint records remain watched outside tenant and runtime namespaces",
			watchNamespace: "tenant-a", runtimeNamespace: "orka-runtimes", controllerNamespace: "orka-system",
			wantDefault: []string{"tenant-a"}, wantRuntimeChild: []string{"orka-runtimes", "tenant-a"},
			wantConfigMaps: []string{"orka-system", "tenant-a"}, wantChildOverrides: true,
		},
		{
			name:           "checkpoint collection does not depend on a separate runtime namespace",
			watchNamespace: "tenant-a", controllerNamespace: "orka-system",
			wantDefault: []string{"tenant-a"}, wantRuntimeChild: []string{"tenant-a"},
			wantConfigMaps: []string{"orka-system", "tenant-a"},
		},
		{
			name:           "controller namespace equal to tenant needs no override",
			watchNamespace: "tenant-a", controllerNamespace: "tenant-a",
			wantDefault: []string{"tenant-a"}, wantRuntimeChild: []string{"tenant-a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := managerCacheOptions(tt.watchNamespace, tt.runtimeNamespace, tt.controllerNamespace)
			assertCacheNamespaces(t, options.DefaultNamespaces, tt.wantDefault)

			for _, object := range []client.Object{
				&corev1alpha1.Task{},
				&corev1alpha1.Agent{},
			} {
				if _, ok := cacheByObjectForType(options, object); ok {
					t.Fatalf("default-cached object %T unexpectedly has a ByObject override", object)
				}
				assertCacheNamespaces(t, effectiveCacheNamespaces(options, object), tt.wantDefault)
			}

			wantOverrides := 0
			wantConfigMaps := tt.wantDefault
			if tt.wantConfigMaps != nil {
				wantOverrides++
				wantConfigMaps = tt.wantConfigMaps
			}
			assertCacheNamespaces(t, effectiveCacheNamespaces(options, &corev1.ConfigMap{}), wantConfigMaps)
			if tt.wantChildOverrides {
				wantOverrides += len(childTypes)
			}
			if got := len(options.ByObject); got != wantOverrides {
				t.Fatalf("ByObject override count = %d, want %d", got, wantOverrides)
			}
			for _, object := range childTypes {
				_, overridden := cacheByObjectForType(options, object)
				if overridden != tt.wantChildOverrides {
					t.Fatalf("ByObject override for %T = %t, want %t", object, overridden, tt.wantChildOverrides)
				}
				assertCacheNamespaces(t, effectiveCacheNamespaces(options, object), tt.wantRuntimeChild)
			}
		})
	}
}

func effectiveCacheNamespaces(options cache.Options, object client.Object) map[string]cache.Config {
	if byObject, ok := cacheByObjectForType(options, object); ok {
		return byObject.Namespaces
	}
	return options.DefaultNamespaces
}

func cacheByObjectForType(options cache.Options, object client.Object) (cache.ByObject, bool) {
	objectType := reflect.TypeOf(object)
	for candidate, byObject := range options.ByObject {
		if reflect.TypeOf(candidate) == objectType {
			return byObject, true
		}
	}
	return cache.ByObject{}, false
}

func assertCacheNamespaces(t *testing.T, namespaces map[string]cache.Config, want []string) {
	t.Helper()
	got := make([]string, 0, len(namespaces))
	for namespace := range namespaces {
		got = append(got, namespace)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("cache namespaces = %v, want %v", got, want)
	}
}

func TestWorkspaceCleanupAPIsInstalled(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{workspacev1alpha1.GroupVersion})
	mapper.Add(
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceProvider"),
		meta.RESTScopeRoot,
	)

	installed, err := workspaceCleanupAPIsInstalled(mapper)
	if err != nil {
		t.Fatalf("partial discovery returned error: %v", err)
	}
	if installed {
		t.Fatal("partial workspace API discovery reported installed")
	}

	mapper.Add(
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspace"),
		meta.RESTScopeNamespace,
	)
	installed, err = workspaceCleanupAPIsInstalled(mapper)
	if err != nil {
		t.Fatalf("provider/workspace discovery returned error: %v", err)
	}
	if installed {
		t.Fatal("cleanup discovery ignored missing class and pool APIs")
	}

	mapper.Add(
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceClass"),
		meta.RESTScopeNamespace,
	)
	mapper.Add(
		workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspacePool"),
		meta.RESTScopeNamespace,
	)
	installed, err = workspaceCleanupAPIsInstalled(mapper)
	if err != nil {
		t.Fatalf("complete discovery returned error: %v", err)
	}
	if !installed {
		t.Fatal("complete workspace API discovery reported missing")
	}
	checkpointInstalled, err := workspaceCheckpointAPIInstalled(mapper)
	if err != nil || checkpointInstalled {
		t.Fatalf("checkpoint API discovery = %t, %v; cleanup must not require the optional CRD", checkpointInstalled, err)
	}
}

func TestWorkspaceCheckpointAPIInstalled(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{workspacev1alpha1.GroupVersion})
	installed, err := workspaceCheckpointAPIInstalled(mapper)
	if err != nil || installed {
		t.Fatalf("absent checkpoint API discovery = %t, %v", installed, err)
	}
	mapper.Add(workspacev1alpha1.GroupVersion.WithKind("ExecutionWorkspaceCheckpoint"), meta.RESTScopeNamespace)
	installed, err = workspaceCheckpointAPIInstalled(mapper)
	if err != nil || !installed {
		t.Fatalf("installed checkpoint API discovery = %t, %v", installed, err)
	}

	discoveryErr := errors.New("discovery unavailable")
	installed, err = workspaceCheckpointAPIInstalled(checkpointDiscoveryErrorMapper{RESTMapper: mapper, err: discoveryErr})
	if installed || !errors.Is(err, discoveryErr) {
		t.Fatalf("failed checkpoint API discovery = %t, %v; want discovery error", installed, err)
	}
}

type checkpointDiscoveryErrorMapper struct {
	meta.RESTMapper
	err error
}

func (m checkpointDiscoveryErrorMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func TestManagerWebhookAdmissionEnabled(t *testing.T) {
	tests := []struct {
		name              string
		taskProvenance    bool
		workspaceClassUse bool
		want              bool
	}{
		{name: "separate admission runtime", want: false},
		{name: "task provenance", taskProvenance: true, want: true},
		{name: "workspace class use", workspaceClassUse: true, want: true},
		{name: "all manager admission", taskProvenance: true, workspaceClassUse: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := managerWebhookAdmissionEnabled(tt.taskProvenance, tt.workspaceClassUse); got != tt.want {
				t.Fatalf("managerWebhookAdmissionEnabled(%t, %t) = %t, want %t",
					tt.taskProvenance, tt.workspaceClassUse, got, tt.want)
			}
		})
	}
}

func TestValidateWorkspaceProviderSecurityConfig(t *testing.T) {
	if err := validateWorkspaceProviderSecurityConfig(false, false, false); err != nil {
		t.Fatalf("disabled API validation: %v", err)
	}
	if err := validateWorkspaceProviderSecurityConfig(true, true, true); err != nil {
		t.Fatalf("enabled secure API validation: %v", err)
	}
	if err := validateWorkspaceProviderSecurityConfig(true, false, true); err == nil {
		t.Fatal("workspace API enabled without class-use admission")
	}
	if err := validateWorkspaceProviderSecurityConfig(true, true, false); err == nil {
		t.Fatal("workspace API enabled without Task provenance admission must fail closed")
	}
}

func TestValidateOperatorAccessSecurityConfig(t *testing.T) {
	if err := validateOperatorAccessSecurityConfig(false, false); err != nil {
		t.Fatalf("disabled operator access: %v", err)
	}
	if err := validateOperatorAccessSecurityConfig(true, true); err != nil {
		t.Fatalf("operator access with Task provenance admission: %v", err)
	}
	if err := validateOperatorAccessSecurityConfig(true, false); err == nil {
		t.Fatal("operator access without Task provenance admission must fail closed")
	}
}

func TestValidateAgentExecutionSnapshotOptions(t *testing.T) {
	tests := []struct {
		name      string
		keyFile   string
		retention time.Duration
		interval  time.Duration
		wantError bool
	}{
		{
			name:      "harness v2 requires key",
			retention: time.Hour, interval: time.Minute, wantError: true,
		},
		{
			name:    "harness v2 enabled",
			keyFile: "/var/run/orka/snapshot/key", retention: 30 * 24 * time.Hour, interval: time.Hour,
		},
		{
			name:    "zero retention",
			keyFile: "/var/run/orka/snapshot/key", retention: 0, interval: time.Hour, wantError: true,
		},
		{
			name: "negative retention", keyFile: "/var/run/orka/snapshot/key",
			retention: -time.Hour, interval: time.Hour, wantError: true,
		},
		{
			name:    "zero interval",
			keyFile: "/var/run/orka/snapshot/key", retention: time.Hour, interval: 0, wantError: true,
		},
		{
			name: "negative interval", keyFile: "/var/run/orka/snapshot/key",
			retention: time.Hour, interval: -time.Minute, wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAgentExecutionSnapshotOptions(tt.keyFile, tt.retention, tt.interval)
			if (err != nil) != tt.wantError {
				t.Fatalf("validation error = %v, wantError = %t", err, tt.wantError)
			}
		})
	}
}

func TestLoadAgentExecutionSnapshotKeyAcceptsDeploymentKeyFormats(t *testing.T) {
	raw := []byte(strings.Repeat("k", 32))
	rawWithWhitespaceEdges := append([]byte{' '}, []byte(strings.Repeat("r", 30))...)
	rawWithWhitespaceEdges = append(rawWithWhitespaceEdges, '\n')
	encoded := base64.StdEncoding.EncodeToString(raw)

	tests := []struct {
		name      string
		contents  []byte
		wantError bool
	}{
		{name: "exact raw bytes", contents: raw},
		{name: "exact raw bytes with whitespace edges", contents: rawWithWhitespaceEdges},
		{name: "base64", contents: []byte(encoded)},
		{name: "base64 with normal trailing newline", contents: []byte(encoded + "\n")},
		{name: "base64 with surrounding whitespace", contents: []byte(" \t" + encoded + "\r\n")},
		{
			name:     "trimmed raw bytes are not silently accepted",
			contents: []byte(" " + strings.Repeat("x", 31) + " "), wantError: true,
		},
		{name: "malformed", contents: []byte("not-a-snapshot-key"), wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "snapshot-key")
			if err := os.WriteFile(path, tt.contents, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadAgentExecutionSnapshotKey(path)
			if (err != nil) != tt.wantError {
				t.Fatalf("loadAgentExecutionSnapshotKey() error = %v, wantError = %t", err, tt.wantError)
			}
		})
	}
}

func TestValidateTaskWebhookSigningNamespace(t *testing.T) {
	reserved := []string{"orka-system", "orka-controller", "orka-runtimes", "orka-agent-hosts"}
	if err := validateTaskWebhookSigningNamespace("", "", reserved...); err != nil {
		t.Fatalf("disabled signing rejected: %v", err)
	}
	if err := validateTaskWebhookSigningNamespace(
		"orka-task-webhook-signing", defaultTaskWebhookSigningNamespace, reserved...); err != nil {
		t.Fatalf("dedicated namespace rejected: %v", err)
	}
	for _, secret := range []string{"a..b", "a-.b", "Bad_Name", strings.Repeat("a.", 127)} {
		if err := validateTaskWebhookSigningNamespace(secret, defaultTaskWebhookSigningNamespace, reserved...); err == nil {
			t.Errorf("Secret name %q accepted", secret)
		}
	}
	for name, namespace := range map[string]string{
		"no namespace":         "",
		"invalid namespace":    "signing_ns",
		"watch namespace":      "orka-system",
		"controller namespace": "orka-controller",
		"runtime namespace":    "orka-runtimes",
		"agent-host namespace": " orka-agent-hosts ",
	} {
		if err := validateTaskWebhookSigningNamespace("orka-task-webhook-signing", namespace, reserved...); err == nil {
			t.Errorf("%s: namespace %q accepted", name, namespace)
		}
	}
}

func TestValidateAgentHostConfig(t *testing.T) {
	image := "registry.example/orka@sha256:" + strings.Repeat("a", 64)
	reserved := []string{"orka-system", "orka-runtimes", "orka-controller"}
	if err := validateAgentHostConfig(false, "", ""); err != nil {
		t.Fatalf("disabled config rejected: %v", err)
	}
	if err := validateAgentHostConfig(true, "orka-agent-hosts", image, reserved...); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for name, args := range map[string][2]string{
		"no namespace":         {"", image},
		"invalid namespace":    {"host_ns", image},
		"namespace path":       {"hosts/one", image},
		"watch namespace":      {"orka-system", image},
		"runtime namespace":    {"orka-runtimes", image},
		"controller namespace": {"orka-controller", image},
		"no agent image":       {"orka-agent-hosts", ""},
		"tagged image":         {"orka-agent-hosts", "registry.example/orka:latest"},
	} {
		if err := validateAgentHostConfig(true, args[0], args[1], reserved...); err == nil {
			t.Errorf("%s: config accepted", name)
		}
	}
}

func TestParseExactLabels(t *testing.T) {
	parsed, err := parseExactLabels(" orka.ai/network-role=controller , app=orka ")
	if err != nil || len(parsed) != 2 || parsed["orka.ai/network-role"] != "controller" || parsed["app"] != "orka" {
		t.Fatalf("labels = %v, %v", parsed, err)
	}
	for _, raw := range []string{
		"", "role", "=controller", "role=", "role=a,role=b",
		"role=not/a-label", "role=-leading", "bad key=value", "a/b/c=value", strings.Repeat("k", 64) + "=v",
	} {
		if parsed, err := parseExactLabels(raw); err == nil {
			t.Errorf("parseExactLabels(%q) = %v, want an error", raw, parsed)
		}
	}
}

func TestAgentHostCacheOptionsAddsTheHostNamespace(t *testing.T) {
	base := managerCacheOptions("orka-system", "orka-runtimes", "orka-system")
	options := agentHostCacheOptions(base, "orka-agent-hosts")
	objects := []client.Object{
		&corev1.Pod{}, &corev1.Secret{}, &corev1.PersistentVolumeClaim{}, &networkingv1.NetworkPolicy{},
	}
	for _, object := range objects {
		found := false
		for candidate, byObject := range options.ByObject {
			if reflect.TypeOf(candidate) != reflect.TypeOf(object) {
				continue
			}
			found = true
			if _, ok := byObject.Namespaces["orka-agent-hosts"]; !ok {
				t.Errorf("%T cache omits the host namespace", object)
			}
			if _, ok := byObject.Namespaces["orka-system"]; !ok {
				t.Errorf("%T cache lost the watch namespace", object)
			}
		}
		if !found {
			t.Errorf("%T has no cache entry", object)
		}
	}
}

func TestACPControlNamespace(t *testing.T) {
	for _, namespace := range []string{"", "  "} {
		if _, err := acpControlNamespace(namespace); err == nil {
			t.Fatalf("acpControlNamespace(%q) accepted a missing namespace", namespace)
		}
	}
	if got, err := acpControlNamespace(" orka-system "); err != nil || got != "orka-system" {
		t.Fatalf("acpControlNamespace() = %q, %v", got, err)
	}
}

func TestACPArtifactRetentionWiring(t *testing.T) {
	wiring, err := newACPArtifactRetentionWiring(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	if wiring.collector == nil || wiring.taskCleanup != wiring.collector ||
		wiring.runtimeReservations != wiring.collector {
		t.Fatal("Task cleanup and runtime reservations must share the artifact collector")
	}
	if !wiring.collector.NeedLeaderElection() {
		t.Fatal("collector must remain a leader-elected cleanup runnable")
	}
}

func TestValidateAgentIdentityProvenance(t *testing.T) {
	entra := agentidentity.Config{
		Entra: &agentidentity.EntraConfig{
			TenantID:          "11111111-1111-1111-1111-111111111111",
			BlueprintClientID: "22222222-2222-2222-2222-222222222222",
		},
		AgentUseAuthorization: true,
	}
	err := validateAgentIdentityProvenance(entra, false)
	if err == nil || !strings.Contains(err.Error(), "Task provenance admission") {
		t.Fatalf("an issuer without provenance admission: err = %v", err)
	}
	if err := validateAgentIdentityProvenance(entra, true); err != nil {
		t.Fatalf("an issuer with provenance admission: %v", err)
	}
	if err := validateAgentIdentityProvenance(agentidentity.Config{AgentUseAuthorization: true}, false); err != nil {
		t.Fatalf("no issuer needs no provenance admission: %v", err)
	}
}

func TestRuntimeEndpointServiceCacheCoversEndpointNamespaces(t *testing.T) {
	namespaces := runtimeEndpointServiceNamespaces(
		"http://orka-api.orka-control.svc.cluster.local:8080",
		"http://provider-auth-proxy.orka-proxy.svc:8080",
		"orka-system")
	if !reflect.DeepEqual(namespaces, []string{"orka-control", "orka-proxy"}) {
		t.Fatalf("endpoint namespaces = %v", namespaces)
	}
	got := runtimeEndpointServiceNamespaces("", "http://10.0.0.1:8080", "orka-system")
	if !reflect.DeepEqual(got, []string{"orka-system"}) {
		t.Fatalf("defaulted controller URL namespaces = %v, want the controller namespace", got)
	}
	base := managerCacheOptions("tenant-a", "orka-runtimes", "orka-system")
	options := runtimeEndpointServiceCacheOptions(base, namespaces)
	assertCacheNamespaces(t, effectiveCacheNamespaces(options, &corev1.Service{}),
		[]string{"orka-control", "orka-proxy", "orka-runtimes", "tenant-a"})
	assertCacheNamespaces(t, effectiveCacheNamespaces(options, &corev1.Pod{}), []string{"orka-runtimes", "tenant-a"})
	unrestricted := runtimeEndpointServiceCacheOptions(managerCacheOptions("", "orka-runtimes", ""), namespaces)
	if len(unrestricted.ByObject) != 0 {
		t.Fatalf("cluster-wide cache gained overrides: %v", unrestricted.ByObject)
	}
}

type fakeServiceAccessReviewer struct {
	denied map[string]string
	failed map[string]bool
}

func (f fakeServiceAccessReviewer) Create(
	_ context.Context, review *authorizationv1.SelfSubjectAccessReview, _ metav1.CreateOptions,
) (*authorizationv1.SelfSubjectAccessReview, error) {
	attributes := review.Spec.ResourceAttributes
	if attributes == nil || attributes.Resource != "services" {
		return nil, errors.New("unexpected access review")
	}
	if f.failed[attributes.Namespace] {
		return nil, errors.New("review unavailable")
	}
	result := review.DeepCopy()
	result.Status.Allowed = f.denied[attributes.Namespace] != attributes.Verb
	return result, nil
}

func TestRuntimeEndpointServiceCacheSkipsNamespacesWithoutServiceWatch(t *testing.T) {
	reviewer := fakeServiceAccessReviewer{
		denied: map[string]string{"no-watch": "watch", "no-list": "list"},
		failed: map[string]bool{"unreviewable": true},
	}
	namespaces := []string{"orka-system", "no-watch", "no-list", "unreviewable"}
	got := watchableServiceNamespaces(context.Background(), reviewer, namespaces)
	if !reflect.DeepEqual(got, []string{"orka-system"}) {
		t.Fatalf("watchable namespaces = %v, want only orka-system", got)
	}
}

func TestEnvLookupDefaultKeepsAnExplicitEmptyValue(t *testing.T) {
	const name = "ORKA_TEST_ENV_LOOKUP_DEFAULT"
	if got := envLookupDefault(name, "fallback"); got != "fallback" {
		t.Fatalf("unset = %q, want the fallback", got)
	}
	t.Setenv(name, "")
	if got := envLookupDefault(name, "fallback"); got != "" {
		t.Fatalf("explicitly empty = %q, want empty", got)
	}
}

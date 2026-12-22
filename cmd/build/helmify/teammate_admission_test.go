package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

const (
	teammateIdentityWebhookPrefix = "teammate-identity."
	teammateOptInEnv              = "ORKA_TEAMMATES_ENABLED"
)

type teammateWebhookNames struct {
	shared, chart, path string
}

func teammateWebhooks() []teammateWebhookNames {
	return []teammateWebhookNames{
		{
			shared: "teammate.core.orka.ai", chart: "teammate.harness-v2.orka.ai",
			path: "/validate-core-orka-ai-v1alpha1-teammate",
		},
		{
			shared: "teammatededication.core.orka.ai", chart: "teammate-dedication.harness-v2.orka.ai",
			path: "/validate-core-orka-ai-v1alpha1-teammate-dedication",
		},
		{
			shared: "teammatereference.core.orka.ai", chart: "teammate-reference.harness-v2.orka.ai",
			path: "/validate-core-orka-ai-v1alpha1-teammate-reference",
		},
		{
			shared: "teammateidentity.core.orka.ai", chart: teammateIdentityWebhookPrefix + "harness-v2.orka.ai",
			path: "/validate-core-orka-ai-v1alpha1-teammate-identity",
		},
	}
}

func decodeWebhooksByName(t *testing.T, manifest []byte) map[string]admissionregistrationv1.ValidatingWebhook {
	t.Helper()
	var configuration admissionregistrationv1.ValidatingWebhookConfiguration
	if err := yaml.Unmarshal(manifest, &configuration); err != nil {
		t.Fatalf("decode validating webhook configuration: %v", err)
	}
	webhooks := make(map[string]admissionregistrationv1.ValidatingWebhook, len(configuration.Webhooks))
	for _, webhook := range configuration.Webhooks {
		if _, duplicate := webhooks[webhook.Name]; duplicate {
			t.Fatalf("webhook %s is declared twice", webhook.Name)
		}
		webhooks[webhook.Name] = webhook
	}
	return webhooks
}

func requireReleaseCallerCondition(
	t *testing.T,
	webhook admissionregistrationv1.ValidatingWebhook,
	namespace string,
) string {
	t.Helper()
	if webhook.NamespaceSelector != nil || webhook.ObjectSelector != nil {
		t.Fatalf("%s must cover its callers' writes in every namespace: %#v", webhook.Name, webhook)
	}
	if len(webhook.MatchConditions) != 1 {
		t.Fatalf("%s matchConditions = %#v, want one caller condition", webhook.Name, webhook.MatchConditions)
	}
	condition := webhook.MatchConditions[0]
	want := "request.userInfo.username.startsWith('system:serviceaccount:" + namespace + ":') && " +
		"request.userInfo.username != 'system:serviceaccount:" + namespace + ":test-orka'"
	if condition.Name != "caller-is-an-untrusted-release-serviceaccount" || condition.Expression != want {
		t.Fatalf("%s caller condition = %#v, want %q", webhook.Name, condition, want)
	}
	return condition.Expression
}

func TestTeammateWebhooksMatchSharedAdmission(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile(
		filepath.Join("..", "..", "..", "config", "orka-admission-webhooks", "validating_webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	shared := decodeWebhooksByName(t, manifest)
	if len(shared) != 13 {
		t.Errorf("shared admission has %d webhooks, want the 13 the production rollout verifies", len(shared))
	}
	chart := decodeWebhooksByName(t, []byte(requireHelmRender(t,
		"--show-only", "templates/controller-validating-webhook.yaml")))

	for _, names := range teammateWebhooks() {
		t.Run(names.shared, func(t *testing.T) {
			sharedWebhook, hasShared := shared[names.shared]
			chartWebhook, hasChart := chart[names.chart]
			if !hasShared || !hasChart {
				t.Fatalf("webhook present in shared=%t chart=%t, want both", hasShared, hasChart)
			}
			for variant, webhook := range map[string]admissionregistrationv1.ValidatingWebhook{
				sharedAdmissionVariant: sharedWebhook, releaseLocalAdmissionVariant: chartWebhook,
			} {
				if webhook.FailurePolicy == nil || *webhook.FailurePolicy != admissionregistrationv1.Fail {
					t.Errorf("%s failurePolicy = %v, want Fail", variant, webhook.FailurePolicy)
				}
				if webhook.SideEffects == nil || *webhook.SideEffects != admissionregistrationv1.SideEffectClassNone {
					t.Errorf("%s sideEffects = %v, want None", variant, webhook.SideEffects)
				}
				service := webhook.ClientConfig.Service
				if service == nil || service.Path == nil || *service.Path != names.path {
					t.Errorf("%s service = %#v, want path %s", variant, service, names.path)
				}
			}
			if len(sharedWebhook.Rules) == 0 || !reflect.DeepEqual(sharedWebhook.Rules, chartWebhook.Rules) {
				t.Errorf("chart rules = %#v, want the shared rules %#v", chartWebhook.Rules, sharedWebhook.Rules)
			}
			if strings.HasPrefix(names.chart, teammateIdentityWebhookPrefix) {
				requireReleaseCallerCondition(t, chartWebhook, staticChartTestNamespace)
				return
			}
			if !reflect.DeepEqual(sharedWebhook.MatchConditions, chartWebhook.MatchConditions) {
				t.Errorf("chart matchConditions = %#v, want %#v",
					chartWebhook.MatchConditions, sharedWebhook.MatchConditions)
			}
		})
	}
}

func TestSharedTeammateIdentityWebhookTrustsCanonicalController(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile(
		filepath.Join("..", "..", "..", "config", "orka-admission-webhooks", "validating_webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	webhook := decodeWebhooksByName(t, manifest)["teammateidentity.core.orka.ai"]
	if len(webhook.MatchConditions) != 1 ||
		!strings.Contains(webhook.MatchConditions[0].Expression, "'"+canonicalProductionControllerUsername+"'") {
		t.Fatalf("identity matchConditions = %#v, want the canonical controller exempted", webhook.MatchConditions)
	}
}

func teammateAdmissionReads() []workerPermission {
	return []workerPermission{
		{group: "", resource: "serviceaccounts", verb: "get"},
		{group: "", resource: "configmaps", verb: "get"},
		{group: "core.orka.ai", resource: "agents", verb: "get"},
		{group: "core.orka.ai", resource: "teammates", verb: "get"},
		{group: "core.orka.ai", resource: "repositorymonitors", verb: "get"},
		{group: "core.orka.ai", resource: "tools", verb: "get"},
	}
}

func TestSharedAdmissionRoleReadsTeammateReferences(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "orka-admission", "rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	permissions := map[workerPermission]bool{}
	for _, document := range decodeWorkerRBACDocuments(t, string(manifest)) {
		if document.Kind == "ClusterRole" && document.Metadata.Name == "orka-admission" {
			permissions = workerPermissions(document.Rules)
		}
	}
	review := workerPermission{group: "authorization.k8s.io", resource: "subjectaccessreviews", verb: "create"}
	for _, want := range append(teammateAdmissionReads(), review) {
		if !permissions[want] {
			t.Errorf("shared admission lacks %+v", want)
		}
	}
	for permission := range permissions {
		if permission != review && permission.verb != "get" {
			t.Errorf("shared admission may do more than get: %+v", permission)
		}
		if permission.resource == "secrets" || permission.resource == "*" {
			t.Errorf("shared admission has an unexpected grant: %+v", permission)
		}
	}
}

func TestStaticChartControllerReadsTeammateReferences(t *testing.T) {
	t.Parallel()
	var role, clusterRole map[workerPermission]bool
	for _, document := range decodeWorkerRBACDocuments(t, requireHelmRender(t, "--show-only", "templates/rbac.yaml")) {
		switch {
		case document.Kind == "Role" && document.Metadata.Name == "test-orka-controller" &&
			document.Metadata.Namespace == staticChartTestNamespace:
			role = workerPermissions(document.Rules)
		case document.Kind == "ClusterRole" && document.Metadata.Name == "test-orka-controller-cluster":
			clusterRole = workerPermissions(document.Rules)
		}
	}
	if role == nil || clusterRole == nil {
		t.Fatalf("controller Role rendered=%t ClusterRole rendered=%t, want both", role != nil, clusterRole != nil)
	}
	for _, want := range teammateAdmissionReads() {
		if !role[want] {
			t.Errorf("controller Role lacks %+v", want)
		}
		if clusterRole[want] {
			t.Errorf("Teammate admission must not widen the controller to cluster scope: %+v", want)
		}
	}
}

func TestStaticChartTeammatesAreOptInWithGuardsAlwaysInstalled(t *testing.T) {
	t.Parallel()
	optIn := []string{
		"--set-string", "controller.extraEnv[0].name=" + teammateOptInEnv,
		"--set-string", "controller.extraEnv[0].value=true",
	}
	deploymentArgs := make([]string, 0, 2+len(optIn))
	deploymentArgs = append(deploymentArgs, "--show-only", "templates/deployment.yaml")
	defaults := requireHelmRender(t, deploymentArgs...)
	for _, unwanted := range []string{"--teammates-enabled", teammateOptInEnv} {
		if strings.Contains(defaults, unwanted) {
			t.Errorf("default controller Deployment contains %s", unwanted)
		}
	}
	enabled := requireHelmRender(t, append(deploymentArgs, optIn...)...)
	if !strings.Contains(enabled, "name: "+teammateOptInEnv) {
		t.Errorf("controller.extraEnv cannot set %s", teammateOptInEnv)
	}

	webhookArgs := make([]string, 0, 2+len(optIn))
	webhookArgs = append(webhookArgs, "--show-only", "templates/controller-validating-webhook.yaml")
	guards := requireHelmRender(t, webhookArgs...)
	for _, names := range teammateWebhooks() {
		if !strings.Contains(guards, "name: "+names.chart) {
			t.Errorf("guard %s is missing while the feature is off", names.chart)
		}
	}
	if requireHelmRender(t, append(webhookArgs, optIn...)...) != guards {
		t.Error("opting in must not change the admission guards")
	}
}

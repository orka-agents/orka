package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

func TestStaticChartTellsTheControllerOnlyThatTheProviderProxyUsesEntra(t *testing.T) {
	rendered, err := helmTemplateStaticChartForRelease(t, "orka", "orka-system",
		"--set", "providerProxy.enabled=true",
		"--set", "controller.acpRuntime.enabled=true",
		"--set-string", "providerProxy.entra.identity=models",
		"--show-only", "templates/deployment.yaml")
	require.NoError(t, err, "%s", rendered)
	require.Contains(t, rendered, `"--acp-provider-proxy-entra-identity=models"`)
	require.NotContains(t, rendered, "--acp-provider-proxy-entra-endpoint")
}

func TestStaticChartRendersEntraProxyWithExternalUpstreamAndExplicitEgress(t *testing.T) {
	const upstream = "https://example.openai.azure.com/openai"
	const rules = `[{"to":[{"ipBlock":{"cidr":"192.0.2.0/24"}},{"ipBlock":{"cidr":"198.51.100.0/24"}}],` +
		`"ports":[{"protocol":"TCP","port":443}]}]`
	const identities = `[{"name":"models","tenantID":"00000000-0000-4000-8000-000000000001",` +
		`"clientID":"00000000-0000-4000-8000-000000000002","allowedEndpoints":["https://example.openai.azure.com"]}]`
	rendered, err := helmTemplateStaticChartForRelease(t, "orka", "orka-system",
		"--set-string", "providerProxy.upstreamBaseURL="+upstream,
		"--set-json", "providerProxy.egress="+rules,
		"--set-string", "providerProxy.entra.identity=models",
		"--set-json", "providerProxy.entra.identities="+identities,
		"--show-only", "templates/provider-proxy-deployment.yaml",
		"--show-only", "templates/provider-proxy-networkpolicy.yaml")
	require.NoError(t, err, "%s", rendered)
	require.Contains(t, rendered, "--upstream-base-url="+upstream)
	policy := requireRenderedDocument(t, rendered, "kind: NetworkPolicy\n")
	require.Contains(t, policy, "cidr: 192.0.2.0/24")
	require.Contains(t, policy, "cidr: 198.51.100.0/24")
	require.Contains(t, policy, "port: 443")
}

func TestStaticChartProtectsTheProviderProxyServiceAccountInEntraMode(t *testing.T) {
	const template = "templates/provider-proxy-serviceaccount-admission-policy.yaml"
	rendered, err := helmTemplateStaticChartForRelease(t, "orka", "orka-system",
		"--set", "providerProxy.enabled=true", "--show-only", template)
	require.Error(t, err, "without Entra mode the chart must not render the policy: %s", rendered)

	canonical, err := os.ReadFile(
		filepath.Join("..", "..", "..", "config", "admission", "controller_serviceaccount_protection.yaml"))
	require.NoError(t, err)
	canonicalPolicy, _, found := strings.Cut(string(canonical), "\n---\n")
	require.True(t, found)
	for _, tc := range []struct{ name, release, namespace, fullname string }{
		{name: "default names", release: "orka", namespace: "orka-system", fullname: "orka"},
		{name: "separate release", release: "secondary", namespace: "controllers", fullname: "secondary-orka"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helmTemplateStaticChartForRelease(t, tc.release, tc.namespace,
				"--set", "providerProxy.enabled=true",
				"--set-string", "providerProxy.entra.identity=models",
				"--show-only", template)
			require.NoError(t, err, "%s", rendered)
			var actual admissionregistrationv1.ValidatingAdmissionPolicy
			require.NoError(t, yaml.UnmarshalStrict([]byte(requireRenderedDocument(t, rendered,
				"kind: ValidatingAdmissionPolicy\n")), &actual))
			require.Equal(t, tc.fullname+"-provider-proxy-serviceaccount-protection", actual.Name)

			proxy := tc.fullname + "-provider-auth-proxy"
			var expected admissionregistrationv1.ValidatingAdmissionPolicy
			require.NoError(t, yaml.UnmarshalStrict([]byte(strings.NewReplacer(
				"ORKA_NAMESPACE", tc.namespace, "CONTROLLER_SA", proxy, "CONTROLLER_DEPLOYMENT", proxy,
				"the controller ServiceAccount", "the provider auth proxy ServiceAccount",
				"the controller Deployment", "the provider auth proxy Deployment",
			).Replace(canonicalPolicy)), &expected))
			require.Equal(t, expected.Spec, actual.Spec, "the proxy ServiceAccount must get the canonical protection rules")

			var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
			require.NoError(t, yaml.UnmarshalStrict([]byte(requireRenderedDocument(t, rendered,
				"kind: ValidatingAdmissionPolicyBinding\n")), &binding))
			require.Equal(t, actual.Name, binding.Spec.PolicyName)
			require.Equal(t,
				[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
		})
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package admission

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"sigs.k8s.io/yaml"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

type claimUseGrants map[string]bool

func (g claimUseGrants) Authorize(_ context.Context, attributes authorizer.Attributes) (authorizer.Decision, string, error) {
	if attributes.GetVerb() == "use" && attributes.GetAPIGroup() == "" && attributes.GetResource() == "persistentvolumeclaims" &&
		g[attributes.GetNamespace()+"/"+attributes.GetName()] {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "", nil
}

func TestRepositoryScanDependencyBundleUsePolicy(t *testing.T) {
	documents, err := splitYAMLDocuments(filepath.Join("..", "..", "config", "policy", "workspace_class_use_policy.yaml"))
	require.NoError(t, err)
	var policy *admissionregistrationv1.ValidatingAdmissionPolicy
	for _, document := range documents {
		candidate := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		require.NoError(t, yaml.Unmarshal(document, candidate))
		if candidate.Kind == "ValidatingAdmissionPolicy" && candidate.Name == "repositoryscan-dependency-bundle-use.orka.ai" {
			policy = candidate
		}
	}
	require.NotNil(t, policy)
	require.Equal(t, admissionregistrationv1.Fail, *policy.Spec.FailurePolicy)

	gvk := schema.GroupVersionKind{Group: "core.orka.ai", Version: "v1alpha1", Kind: "RepositoryScan"}
	scan := func(claim, image string) map[string]any {
		spec := map[string]any{"repoURL": "https://github.com/example/repo"}
		if claim != "" {
			spec["patchVerification"] = map[string]any{
				"dependencyResolution": map[string]any{"bundleClaimName": claim, "resolverImage": image},
			}
		}
		return agentUseObject("RepositoryScan", "core.orka.ai/v1alpha1", spec)
	}
	edited := func(section, value string) map[string]any {
		changed := scan("bundles", "a")
		spec := changed["spec"].(map[string]any)
		fields, ok := spec[section].(map[string]any)
		if !ok {
			fields = map[string]any{}
			spec[section] = fields
		}
		fields["image"] = value
		return changed
	}
	unrelated := scan("bundles", "a")
	unrelated["spec"].(map[string]any)["branch"] = "main"
	granted := claimUseGrants{admissionTestNamespace + "/bundles": true}
	for name, tc := range map[string]struct {
		grants      claimUseGrants
		object, old map[string]any
		want        bool
	}{
		"no resolution needs no grant":          {object: scan("", ""), want: true},
		"create with use":                       {grants: granted, object: scan("bundles", "a"), want: true},
		"create without use":                    {object: scan("bundles", "a")},
		"use on one claim does not cover store": {grants: granted, object: scan("orka-store", "a")},
		"unchanged resolution needs no grant":   {object: scan("bundles", "a"), old: scan("bundles", "a"), want: true},
		"new image on the same claim":           {object: scan("bundles", "b"), old: scan("bundles", "a")},
		"new verification image":                {object: edited("patchVerification", "x"), old: scan("bundles", "a")},
		"new proof of concept image":            {object: edited("pocExecution", "y"), old: edited("pocExecution", "x")},
		"adding proof of concept checks":        {object: edited("pocExecution", "y"), old: scan("bundles", "a")},
		"same proof of concept image":           {object: edited("pocExecution", "x"), old: edited("pocExecution", "x"), want: true},
		"unrelated edit needs no grant":         {object: unrelated, old: scan("bundles", "a"), want: true},
		"adding resolution on update":           {object: scan("bundles", "a"), old: scan("", "")},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, admitsAgentUse(t, policy, gvk, "repositoryscans", nil, tc.object, tc.old, tc.grants))
		})
	}
}

func TestBundleBoundTaskSpecCannotChange(t *testing.T) {
	task := func(claim, command string) *corev1alpha1.Task {
		return &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{labels.AnnotationDependencyBundleClaim: claim}},
			Spec:       corev1alpha1.TaskSpec{Command: []string{command}},
		}
	}
	require.Contains(t, changedTaskProvenanceFields(task("bundles", "a"), task("bundles", "b"), true), "spec")
	require.NotContains(t, changedTaskProvenanceFields(task("bundles", "a"), task("bundles", "a"), true), "spec")
	require.NotContains(t, changedTaskProvenanceFields(task("", "a"), task("", "b"), true), "spec")
}

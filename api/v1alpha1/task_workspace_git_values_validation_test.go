/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

const workspaceGitValueRule = "!self.startsWith('-')"

func TestTaskWorkspaceGitValuesRefuseOptionLikeValues(t *testing.T) {
	source := string(readTaskTypesSource(t))
	for _, field := range []string{"gitRepo", "branch", "ref", "publicationGitRepo"} {
		message := field + " must not start with '-'"
		marker := "// +kubebuilder:validation:XValidation:rule=\"" + workspaceGitValueRule + "\",message=\"" + message + "\""
		if !strings.Contains(source, marker) {
			t.Fatalf("WorkspaceConfig.%s is missing its option-like value marker: want %q", field, marker)
		}
		schema := apiextensions.JSONSchemaProps{
			Type:         "string",
			XValidations: apiextensions.ValidationRules{{Rule: workspaceGitValueRule, Message: message}},
		}
		structural, err := structuralschema.NewStructural(&schema)
		if err != nil {
			t.Fatalf("build structural %s schema: %v", field, err)
		}
		validator := cel.NewValidator(structural, false, celconfig.PerCallLimit)
		if validator == nil {
			t.Fatalf("compile the %s rule: validator is nil", field)
		}
		for value, wantErr := range map[string]bool{
			"https://github.com/example/repo.git": false,
			"main":                                false,
			"feature/a-b":                         false,
			"0123456789abcdef":                    false,
			"--upload-pack=touch /tmp/marker":     true,
			"-c":                                  true,
		} {
			errs, _ := validator.Validate(context.Background(), nil, structural, value, nil, celconfig.RuntimeCELCostBudget)
			if got := len(errs) > 0; got != wantErr {
				t.Errorf("%s %q: rejected=%v, want %v (%v)", field, value, got, wantErr, errs)
			}
		}
	}
}

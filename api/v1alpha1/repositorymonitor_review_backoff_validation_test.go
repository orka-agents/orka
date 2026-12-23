package v1alpha1

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func TestRepositoryMonitorReviewBackoffSchemaRejectsUnusableDurations(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "core.orka.ai_repositorymonitors.yaml"))
	require.NoError(t, err)
	var definition apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &definition))
	review := definition.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["review"]
	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&review, &schema, nil))
	structural, err := structuralschema.NewStructural(&schema)
	require.NoError(t, err)
	validator := cel.NewValidator(structural, false, celconfig.PerCallLimit)
	require.NotNil(t, validator)
	openAPI, _, err := schemavalidation.NewSchemaValidator(&schema)
	require.NoError(t, err)

	for _, test := range []struct {
		name   string
		review map[string]any
		reject string
	}{
		{name: "defaults", review: map[string]any{}},
		{name: "custom base and cap", review: map[string]any{"failedAttemptBackoff": "30s", "maxFailedAttemptBackoff": "2h", "maxFailedAttempts": int64(5)}},
		{name: "not a duration", review: map[string]any{"failedAttemptBackoff": "not-a-duration"}, reject: "failedAttemptBackoff"},
		{name: "zero base", review: map[string]any{"failedAttemptBackoff": "0s"}, reject: "failedAttemptBackoff must be positive"},
		{name: "cap above limit", review: map[string]any{"maxFailedAttemptBackoff": "169h"}, reject: "maxFailedAttemptBackoff must be positive and at most 168h"},
		{name: "cap below explicit base", review: map[string]any{"failedAttemptBackoff": "10m", "maxFailedAttemptBackoff": "1m"}, reject: "must not be less than failedAttemptBackoff"},
		{name: "cap below default base", review: map[string]any{"maxFailedAttemptBackoff": "30s"}, reject: "must not be less than failedAttemptBackoff"},
		{name: "base above default cap", review: map[string]any{"failedAttemptBackoff": "2h"}, reject: "must not be less than failedAttemptBackoff"},
		{name: "too many attempts", review: map[string]any{"maxFailedAttempts": int64(21)}, reject: "maxFailedAttempts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			errs := schemavalidation.ValidateCustomResource(nil, test.review, openAPI)
			celErrs, _ := validator.Validate(t.Context(), nil, structural, test.review, nil, celconfig.RuntimeCELCostBudget)
			errs = append(errs, celErrs...)
			if test.reject == "" {
				require.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			require.Contains(t, errs.ToAggregate().Error(), test.reject)
		})
	}
}

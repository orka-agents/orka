package v1alpha1

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"sigs.k8s.io/yaml"
)

func TestRepositoryMonitorValidationOutputTailBytesBounds(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "core.orka.ai_repositorymonitors.yaml"))
	require.NoError(t, err)
	var definition apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &definition))
	validation := definition.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["validation"]
	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&validation, &schema, nil))
	openAPI, _, err := schemavalidation.NewSchemaValidator(&schema)
	require.NoError(t, err)

	for _, test := range []struct {
		value  int64
		reject bool
	}{
		{value: 0},
		{value: 1},
		{value: 4096},
		{value: 4097, reject: true},
		{value: -1, reject: true},
	} {
		errs := schemavalidation.ValidateCustomResource(nil, map[string]any{"outputTailBytes": test.value}, openAPI)
		if test.reject {
			require.NotEmpty(t, errs, "outputTailBytes=%d", test.value)
		} else {
			require.Empty(t, errs, "outputTailBytes=%d", test.value)
		}
	}
}

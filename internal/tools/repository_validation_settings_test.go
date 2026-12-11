/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func validationQuantity(value string) *resource.Quantity {
	quantity := resource.MustParse(value)
	return &quantity
}

func validationSettingsSpec(requests, limits *corev1alpha1.RepositoryMonitorValidationResourceList, timeout string) corev1alpha1.RepositoryMonitorValidationSpec {
	spec := corev1alpha1.RepositoryMonitorValidationSpec{}
	if requests != nil || limits != nil {
		spec.Resources = &corev1alpha1.RepositoryMonitorValidationResources{Requests: requests, Limits: limits}
	}
	if timeout != "" {
		duration, err := time.ParseDuration(timeout)
		if err != nil {
			panic(err)
		}
		spec.Timeout = &metav1.Duration{Duration: duration}
	}
	return spec
}

func TestValidateRepositoryValidationSettings(t *testing.T) {
	tests := []struct {
		name      string
		spec      corev1alpha1.RepositoryMonitorValidationSpec
		wantField string
	}{
		{name: "empty spec passes", spec: corev1alpha1.RepositoryMonitorValidationSpec{}},
		{
			name: "memory limit alone passes",
			spec: validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("8Gi")}, ""),
		},
		{
			name:      "cpu limit above the maximum",
			spec:      validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("33")}, ""),
			wantField: "spec.validation.resources.limits.cpu",
		},
		{
			name:      "cpu limit below the minimum",
			spec:      validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("50m")}, ""),
			wantField: "spec.validation.resources.limits.cpu",
		},
		{
			name:      "memory limit below the minimum",
			spec:      validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("200Mi")}, ""),
			wantField: "spec.validation.resources.limits.memory",
		},
		{
			name:      "memory limit above the maximum",
			spec:      validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("129Gi")}, ""),
			wantField: "spec.validation.resources.limits.memory",
		},
		{
			name: "memory request above its limit",
			spec: validationSettingsSpec(
				&corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("4Gi")},
				&corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("2Gi")}, ""),
			wantField: "spec.validation.resources.requests.memory",
		},
		{
			name:      "default memory request above a lowered limit",
			spec:      validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("256Mi")}, ""),
			wantField: "spec.validation.resources.requests.memory",
		},
		{
			name: "cpu request above its limit",
			spec: validationSettingsSpec(
				&corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("2")},
				&corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("1")}, ""),
			wantField: "spec.validation.resources.requests.cpu",
		},
		{
			name:      "negative cpu request",
			spec:      validationSettingsSpec(&corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("-1")}, nil, ""),
			wantField: "spec.validation.resources.requests.cpu",
		},
		{name: "timeout at the minimum", spec: validationSettingsSpec(nil, nil, "1m")},
		{name: "timeout at the maximum", spec: validationSettingsSpec(nil, nil, "90m")},
		{name: "timeout below the minimum", spec: validationSettingsSpec(nil, nil, "30s"), wantField: "spec.validation.timeout"},
		{name: "timeout above the maximum", spec: validationSettingsSpec(nil, nil, "91m"), wantField: "spec.validation.timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRepositoryValidationSettings(tt.spec)
			if tt.wantField == "" {
				if err != nil {
					t.Fatalf("ValidateRepositoryValidationSettings() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantField) {
				t.Fatalf("ValidateRepositoryValidationSettings() error = %v, want it to name %s", err, tt.wantField)
			}
		})
	}
}

func TestEffectiveRepositoryValidationSettingsKeepsOmittedDefaults(t *testing.T) {
	settings := EffectiveRepositoryValidationSettings(validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{Memory: validationQuantity("8Gi")}, ""))
	memoryRequest := settings.Resources.Requests[corev1.ResourceMemory]
	memoryLimit := settings.Resources.Limits[corev1.ResourceMemory]
	cpuRequest := settings.Resources.Requests[corev1.ResourceCPU]
	cpuLimit := settings.Resources.Limits[corev1.ResourceCPU]
	if memoryRequest.String() != "512Mi" || memoryLimit.String() != "8Gi" || cpuRequest.String() != "100m" || cpuLimit.String() != "1" || settings.Timeout != RepositoryValidationTimeout {
		t.Fatalf("EffectiveRepositoryValidationSettings() = %#v", settings)
	}
}

func TestEffectiveRepositoryValidationSettingsDoesNotAliasDefaults(t *testing.T) {
	first := DefaultRepositoryValidationSettings()
	limit := first.Resources.Limits[corev1.ResourceMemory]
	limit.Add(resource.MustParse("1Gi"))
	first.Resources.Limits[corev1.ResourceMemory] = limit
	second := DefaultRepositoryValidationSettings()
	if got := second.Resources.Limits[corev1.ResourceMemory]; got.String() != "2Gi" {
		t.Fatalf("default memory limit = %s after mutating another copy, want 2Gi", got.String())
	}
}

func TestRepositoryValidationSettingsRoundTrip(t *testing.T) {
	spec := validationSettingsSpec(nil, &corev1alpha1.RepositoryMonitorValidationResourceList{CPU: validationQuantity("4"), Memory: validationQuantity("8Gi")}, "60m")
	encoded, err := EncodeRepositoryValidationSettings(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"4","memory":"8Gi"}},"timeout":"1h0m0s"}`
	if encoded != want {
		t.Fatalf("EncodeRepositoryValidationSettings() = %s, want %s", encoded, want)
	}
	decoded, err := DecodeRepositoryValidationSettings(encoded)
	if err != nil {
		t.Fatal(err)
	}
	cpuLimit := decoded.Resources.Limits[corev1.ResourceCPU]
	memoryLimit := decoded.Resources.Limits[corev1.ResourceMemory]
	if cpuLimit.String() != "4" || memoryLimit.String() != "8Gi" || decoded.Timeout != time.Hour {
		t.Fatalf("DecodeRepositoryValidationSettings() = %#v", decoded)
	}
}

func TestEncodeRepositoryValidationSettingsRejectsInvalidSpec(t *testing.T) {
	if _, err := EncodeRepositoryValidationSettings(validationSettingsSpec(nil, nil, "2h")); err == nil {
		t.Fatal("EncodeRepositoryValidationSettings() accepted a 2h timeout")
	}
}

func TestDecodeRepositoryValidationSettingsRejectsInvalidDocuments(t *testing.T) {
	valid := `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"45m0s"}`
	if _, err := DecodeRepositoryValidationSettings(valid); err != nil {
		t.Fatalf("DecodeRepositoryValidationSettings(valid) error = %v", err)
	}
	tests := map[string]string{
		"unknown top-level key":   `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"45m0s","extra":1}`,
		"unknown resource key":    `{"resources":{"requests":{"cpu":"100m","memory":"512Mi","ephemeral-storage":"1Gi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"45m0s"}`,
		"timeout out of range":    `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"3h0m0s"}`,
		"timeout not a duration":  `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"soon"}`,
		"missing timeout":         `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"2Gi"}}}`,
		"missing limits":          `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"}},"timeout":"45m0s"}`,
		"missing memory":          `{"resources":{"requests":{"cpu":"100m"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"45m0s"}`,
		"request above limit":     `{"resources":{"requests":{"cpu":"100m","memory":"4Gi"},"limits":{"cpu":"1","memory":"2Gi"}},"timeout":"45m0s"}`,
		"memory limit too large":  `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"1","memory":"1Ti"}},"timeout":"45m0s"}`,
		"trailing data":           valid + `{}`,
		"not json":                `not-json`,
		"empty":                   ``,
		"null":                    `null`,
		"invalid quantity string": `{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"cpu":"lots","memory":"2Gi"}},"timeout":"45m0s"}`,
	}
	for name, encoded := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeRepositoryValidationSettings(encoded); err == nil {
				t.Fatalf("DecodeRepositoryValidationSettings(%s) accepted the document", encoded)
			}
		})
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	RepositoryValidationMinTimeout = time.Minute
	RepositoryValidationMaxTimeout = 90 * time.Minute

	repositoryValidationSettingsFieldPath = "spec.validation"
)

var (
	repositoryValidationDefaultCPURequest    = resource.MustParse("100m")
	repositoryValidationDefaultMemoryRequest = resource.MustParse("512Mi")
	repositoryValidationDefaultCPULimit      = resource.MustParse("1")
	repositoryValidationDefaultMemoryLimit   = resource.MustParse("2Gi")
	repositoryValidationMinCPULimit          = resource.MustParse("100m")
	repositoryValidationMaxCPULimit          = resource.MustParse("32")
	repositoryValidationMinMemoryLimit       = resource.MustParse("256Mi")
	repositoryValidationMaxMemoryLimit       = resource.MustParse("128Gi")
)

type RepositoryValidationSettings struct {
	Resources corev1.ResourceRequirements
	Timeout   time.Duration
}

type repositoryValidationSettingsDocument struct {
	Resources *repositoryValidationResourcesDocument `json:"resources"`
	Timeout   *string                                `json:"timeout"`
}

type repositoryValidationResourcesDocument struct {
	Requests *repositoryValidationResourceListDocument `json:"requests"`
	Limits   *repositoryValidationResourceListDocument `json:"limits"`
}

type repositoryValidationResourceListDocument struct {
	CPU    *resource.Quantity `json:"cpu"`
	Memory *resource.Quantity `json:"memory"`
}

func DefaultRepositoryValidationSettings() RepositoryValidationSettings {
	return RepositoryValidationSettings{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    repositoryValidationDefaultCPURequest.DeepCopy(),
				corev1.ResourceMemory: repositoryValidationDefaultMemoryRequest.DeepCopy(),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    repositoryValidationDefaultCPULimit.DeepCopy(),
				corev1.ResourceMemory: repositoryValidationDefaultMemoryLimit.DeepCopy(),
			},
		},
		Timeout: RepositoryValidationTimeout,
	}
}

func EffectiveRepositoryValidationSettings(spec corev1alpha1.RepositoryMonitorValidationSpec) RepositoryValidationSettings {
	settings := DefaultRepositoryValidationSettings()
	if spec.Resources != nil {
		mergeRepositoryValidationResourceList(settings.Resources.Requests, spec.Resources.Requests)
		mergeRepositoryValidationResourceList(settings.Resources.Limits, spec.Resources.Limits)
	}
	if spec.Timeout != nil {
		settings.Timeout = spec.Timeout.Duration
	}
	return settings
}

func mergeRepositoryValidationResourceList(target corev1.ResourceList, override *corev1alpha1.RepositoryMonitorValidationResourceList) {
	if override == nil {
		return
	}
	if override.CPU != nil {
		target[corev1.ResourceCPU] = override.CPU.DeepCopy()
	}
	if override.Memory != nil {
		target[corev1.ResourceMemory] = override.Memory.DeepCopy()
	}
}

func ValidateRepositoryValidationSettings(spec corev1alpha1.RepositoryMonitorValidationSpec) error {
	return validateRepositoryValidationSettings(EffectiveRepositoryValidationSettings(spec))
}

func validateRepositoryValidationSettings(settings RepositoryValidationSettings) error {
	cpuLimit := settings.Resources.Limits[corev1.ResourceCPU]
	if cpuLimit.Cmp(repositoryValidationMinCPULimit) < 0 || cpuLimit.Cmp(repositoryValidationMaxCPULimit) > 0 {
		return fmt.Errorf("%s.resources.limits.cpu must be between %s and %s", repositoryValidationSettingsFieldPath, repositoryValidationMinCPULimit.String(), repositoryValidationMaxCPULimit.String())
	}
	memoryLimit := settings.Resources.Limits[corev1.ResourceMemory]
	if memoryLimit.Cmp(repositoryValidationMinMemoryLimit) < 0 || memoryLimit.Cmp(repositoryValidationMaxMemoryLimit) > 0 {
		return fmt.Errorf("%s.resources.limits.memory must be between %s and %s", repositoryValidationSettingsFieldPath, repositoryValidationMinMemoryLimit.String(), repositoryValidationMaxMemoryLimit.String())
	}
	cpuRequest := settings.Resources.Requests[corev1.ResourceCPU]
	if cpuRequest.Sign() < 0 || cpuRequest.Cmp(cpuLimit) > 0 {
		return fmt.Errorf("%s.resources.requests.cpu must not be negative or exceed the CPU limit %s", repositoryValidationSettingsFieldPath, cpuLimit.String())
	}
	memoryRequest := settings.Resources.Requests[corev1.ResourceMemory]
	if memoryRequest.Sign() < 0 || memoryRequest.Cmp(memoryLimit) > 0 {
		return fmt.Errorf("%s.resources.requests.memory must not be negative or exceed the memory limit %s", repositoryValidationSettingsFieldPath, memoryLimit.String())
	}
	if settings.Timeout < RepositoryValidationMinTimeout || settings.Timeout > RepositoryValidationMaxTimeout {
		return fmt.Errorf("%s.timeout must be between %s and %s", repositoryValidationSettingsFieldPath, RepositoryValidationMinTimeout, RepositoryValidationMaxTimeout)
	}
	return nil
}

func EncodeRepositoryValidationSettings(spec corev1alpha1.RepositoryMonitorValidationSpec) (string, error) {
	if err := ValidateRepositoryValidationSettings(spec); err != nil {
		return "", err
	}
	settings := EffectiveRepositoryValidationSettings(spec)
	timeout := settings.Timeout.String()
	document := repositoryValidationSettingsDocument{
		Resources: &repositoryValidationResourcesDocument{
			Requests: repositoryValidationResourceListDocumentFrom(settings.Resources.Requests),
			Limits:   repositoryValidationResourceListDocumentFrom(settings.Resources.Limits),
		},
		Timeout: &timeout,
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("encode repository validation settings: %w", err)
	}
	return string(encoded), nil
}

func repositoryValidationResourceListDocumentFrom(list corev1.ResourceList) *repositoryValidationResourceListDocument {
	cpu := list[corev1.ResourceCPU]
	memory := list[corev1.ResourceMemory]
	return &repositoryValidationResourceListDocument{CPU: &cpu, Memory: &memory}
}

func DecodeRepositoryValidationSettings(encoded string) (RepositoryValidationSettings, error) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(encoded)))
	decoder.DisallowUnknownFields()
	var document repositoryValidationSettingsDocument
	if err := decoder.Decode(&document); err != nil {
		return RepositoryValidationSettings{}, fmt.Errorf("decode repository validation settings: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return RepositoryValidationSettings{}, fmt.Errorf("decode repository validation settings: unexpected data after the settings object")
	}
	if document.Resources == nil || document.Timeout == nil ||
		!repositoryValidationResourceListComplete(document.Resources.Requests) ||
		!repositoryValidationResourceListComplete(document.Resources.Limits) {
		return RepositoryValidationSettings{}, fmt.Errorf("decode repository validation settings: every resource and the timeout must be set")
	}
	timeout, err := time.ParseDuration(*document.Timeout)
	if err != nil {
		return RepositoryValidationSettings{}, fmt.Errorf("decode repository validation settings: timeout: %w", err)
	}
	settings := RepositoryValidationSettings{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    document.Resources.Requests.CPU.DeepCopy(),
				corev1.ResourceMemory: document.Resources.Requests.Memory.DeepCopy(),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    document.Resources.Limits.CPU.DeepCopy(),
				corev1.ResourceMemory: document.Resources.Limits.Memory.DeepCopy(),
			},
		},
		Timeout: timeout,
	}
	if err := validateRepositoryValidationSettings(settings); err != nil {
		return RepositoryValidationSettings{}, err
	}
	return settings, nil
}

func repositoryValidationResourceListComplete(list *repositoryValidationResourceListDocument) bool {
	return list != nil && list.CPU != nil && list.Memory != nil
}

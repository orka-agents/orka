// Copyright (c) 2026. MIT License - see LICENSE file for details.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const runtimePoolNodeOSLinux = "linux"

type RuntimePoolScheduling struct {
	NodeSelector     map[string]string
	Tolerations      []corev1.Toleration
	RuntimeClassName string
}

func ParseRuntimePoolTolerations(raw string) ([]corev1.Toleration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var tolerations []corev1.Toleration
	if err := decoder.Decode(&tolerations); err != nil {
		return nil, fmt.Errorf("must be a JSON array of Kubernetes tolerations: %w", err)
	}
	if tolerations == nil {
		return nil, fmt.Errorf("must be a JSON array of Kubernetes tolerations, not null")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("must be a single JSON array of Kubernetes tolerations")
	}
	return tolerations, nil
}

func (s RuntimePoolScheduling) Validate() error {
	for key, value := range s.NodeSelector {
		if problems := validation.IsQualifiedName(key); len(problems) != 0 {
			return fmt.Errorf("runtime node selector key %q is invalid: %s", key, strings.Join(problems, "; "))
		}
		if problems := validation.IsValidLabelValue(value); len(problems) != 0 {
			return fmt.Errorf("runtime node selector value %s=%q is invalid: %s", key, value, strings.Join(problems, "; "))
		}
		if key == runtimePoolNodeOSLabel && value != runtimePoolNodeOSLinux {
			return fmt.Errorf("runtime node selector %s=%q conflicts with the Linux-only runtime Pods", key, value)
		}
	}
	for i := range s.Tolerations {
		if err := validateRuntimePoolToleration(s.Tolerations[i]); err != nil {
			return fmt.Errorf("runtime tolerations[%d]: %w", i, err)
		}
	}
	if s.RuntimeClassName != "" {
		if problems := validation.IsDNS1123Subdomain(s.RuntimeClassName); len(problems) != 0 {
			return fmt.Errorf("runtime class name %q is invalid: %s", s.RuntimeClassName, strings.Join(problems, "; "))
		}
	}
	return nil
}

func validateRuntimePoolToleration(toleration corev1.Toleration) error {
	if toleration.Key != "" {
		if problems := validation.IsQualifiedName(toleration.Key); len(problems) != 0 {
			return fmt.Errorf("key %q is invalid: %s", toleration.Key, strings.Join(problems, "; "))
		}
	}
	switch toleration.Operator {
	case corev1.TolerationOpExists:
		if toleration.Value != "" {
			return fmt.Errorf("value must be empty when operator is %s", corev1.TolerationOpExists)
		}
	case "", corev1.TolerationOpEqual:
		if toleration.Key == "" {
			return fmt.Errorf("operator must be %s when key is empty", corev1.TolerationOpExists)
		}
		if problems := validation.IsValidLabelValue(toleration.Value); len(problems) != 0 {
			return fmt.Errorf("value %q is invalid: %s", toleration.Value, strings.Join(problems, "; "))
		}
	case corev1.TolerationOpLt, corev1.TolerationOpGt:
		return fmt.Errorf("operator %q must be %s or %s", toleration.Operator, corev1.TolerationOpEqual, corev1.TolerationOpExists)
	default:
		return fmt.Errorf("operator %q must be %s or %s", toleration.Operator, corev1.TolerationOpEqual, corev1.TolerationOpExists)
	}
	switch toleration.Effect {
	case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
	default:
		return fmt.Errorf("effect %q must be %s, %s or %s", toleration.Effect,
			corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute)
	}
	if toleration.TolerationSeconds != nil && toleration.Effect != corev1.TaintEffectNoExecute {
		return fmt.Errorf("tolerationSeconds requires effect %s", corev1.TaintEffectNoExecute)
	}
	return nil
}

func applyRuntimePoolScheduling(spec *corev1.PodSpec, scheduling RuntimePoolScheduling) {
	if len(scheduling.NodeSelector) > 0 {
		selector := maps.Clone(scheduling.NodeSelector)
		maps.Copy(selector, spec.NodeSelector)
		spec.NodeSelector = selector
	}
	for i := range scheduling.Tolerations {
		spec.Tolerations = append(spec.Tolerations, *scheduling.Tolerations[i].DeepCopy())
	}
	if scheduling.RuntimeClassName != "" {
		spec.RuntimeClassName = new(scheduling.RuntimeClassName)
	}
}

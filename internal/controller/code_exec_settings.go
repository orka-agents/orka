/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	ConditionCodeExecSettingsIgnored = "CodeExecSettingsIgnored"

	reasonCodeExecSettingsIgnored  = "LooserSettingsIgnored"
	reasonCodeExecSettingsAccepted = "NoSettingsIgnored"

	maxReportedCodeExecKeys      = 20
	maxReportedCodeExecKeyLength = 128
)

var ErrAgentCodeExecSettingsUnavailable = errors.New("agent code_exec settings could not be read")

var codeExecEnvKeyPattern = regexp.MustCompile(`^ORKA_CODE_EXEC_[A-Za-z0-9_]*$`)

type CodeExecSettingsReporter func(ctx context.Context, agent *corev1alpha1.Agent, ignored []string)

type agentCodeExecSettings struct {
	accepted map[string]string
	keys     []string
	ignored  []string
}

type codeExecAllowlists struct {
	runtimeClasses   []string
	appArmorProfiles []string
}

func (b *JobBuilder) reportCodeExecSettings(ctx context.Context, agent *corev1alpha1.Agent, ignored []string) {
	if b.ReportCodeExecSettings != nil && agent != nil {
		b.ReportCodeExecSettings(ctx, agent, ignored)
	}
}

func (b *JobBuilder) agentCodeExecSettings(ctx context.Context, namespace string, agent *corev1alpha1.Agent) (agentCodeExecSettings, error) {
	if b.Client == nil || agent == nil || agent.Spec.SecretRef == nil {
		b.reportCodeExecSettings(ctx, agent, nil)
		return agentCodeExecSettings{}, nil
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: namespace, Name: agent.Spec.SecretRef.Name}
	if err := b.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("Agent Secret not found; using operator code_exec settings only",
				"agent", agent.Name, "secret", agent.Spec.SecretRef.Name)
			b.reportCodeExecSettings(ctx, agent, nil)
			return agentCodeExecSettings{}, nil
		}
		return agentCodeExecSettings{}, fmt.Errorf("%w: read Agent Secret %q: %w", ErrAgentCodeExecSettingsUnavailable, agent.Spec.SecretRef.Name, err)
	}
	settings := resolveAgentCodeExecSettings(b.AIWorkerCodeExecEnv, codeExecAllowlists{
		runtimeClasses:   b.AIWorkerCodeExecAllowedRuntimeClasses,
		appArmorProfiles: b.AIWorkerCodeExecAllowedAppArmorProfiles,
	}, secret.Data)
	b.reportCodeExecSettings(ctx, agent, settings.ignored)
	return settings, nil
}

func resolveAgentCodeExecSettings(operator map[string]string, allowlists codeExecAllowlists, data map[string][]byte) agentCodeExecSettings {
	settings := agentCodeExecSettings{accepted: map[string]string{}}
	names := make([]string, 0, len(data))
	for name := range data {
		if strings.HasPrefix(name, workerenv.CodeExecEnvPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if codeExecEnvKeyPattern.MatchString(name) {
			settings.keys = append(settings.keys, name)
		}
		value := strings.TrimSpace(string(data[name]))
		if value == "" {
			continue
		}
		if tightened, ok := tightenCodeExecSetting(name, value, operator, allowlists); ok {
			settings.accepted[name] = tightened
			continue
		}
		settings.ignored = append(settings.ignored, name)
	}
	return settings
}

func tightenCodeExecSetting(name, value string, operator map[string]string, allowlists codeExecAllowlists) (string, bool) {
	switch name {
	case workerenv.CodeExecKubernetesRuntimeClass:
		operatorClass := strings.TrimSpace(operator[workerenv.CodeExecKubernetesRuntimeClass])
		if slices.Contains(allowlists.runtimeClasses, value) && (operatorClass == "" || operatorClass == value) {
			return value, true
		}
	case workerenv.CodeExecKubernetesAppArmor:
		return tightenCodeExecAppArmor(value, strings.TrimSpace(operator[workerenv.CodeExecKubernetesAppArmor]), allowlists.appArmorProfiles)
	case workerenv.CodeExecKubernetesNetworkPolicy:
		switch strings.ToLower(value) {
		case "1", booleanTrueValue, "yes", "on", "enabled":
			return booleanTrueValue, true
		}
	case workerenv.CodeExecKubernetesCPULimit:
		return tightenCodeExecLimit(value,
			operatorCodeExecValue(operator, workerenv.CodeExecKubernetesCPULimit, workerenv.CodeExecKubernetesDefaultCPULimit),
			operatorCodeExecValue(operator, workerenv.CodeExecKubernetesCPURequest, workerenv.CodeExecKubernetesDefaultCPURequest))
	case workerenv.CodeExecKubernetesMemoryLimit:
		return tightenCodeExecLimit(value,
			operatorCodeExecValue(operator, workerenv.CodeExecKubernetesMemoryLimit, workerenv.CodeExecKubernetesDefaultMemoryLimit),
			operatorCodeExecValue(operator, workerenv.CodeExecKubernetesMemoryRequest, workerenv.CodeExecKubernetesDefaultMemoryRequest))
	}
	return "", false
}

type codeExecAppArmorKind int

const (
	codeExecAppArmorFalseValue = "false"
	codeExecAppArmorNoneValue  = "none"
)

var (
	codeExecAppArmorUnsetValues = []string{
		"", "0", codeExecAppArmorFalseValue, "no", "off", "disabled", "disable", codeExecAppArmorNoneValue, "unconfined",
	}
	codeExecAppArmorRuntimeDefaultValues = []string{"runtime/default", "runtime-default", "runtimedefault", "default"}
)

const (
	codeExecAppArmorInvalid codeExecAppArmorKind = iota
	codeExecAppArmorUnset
	codeExecAppArmorRuntimeDefault
	codeExecAppArmorLocalhost
)

func codeExecAppArmorClass(value string) (codeExecAppArmorKind, string) {
	trimmed := strings.TrimSpace(value)
	normalized := strings.ToLower(trimmed)
	if slices.Contains(codeExecAppArmorUnsetValues, normalized) {
		return codeExecAppArmorUnset, ""
	}
	if slices.Contains(codeExecAppArmorRuntimeDefaultValues, normalized) {
		return codeExecAppArmorRuntimeDefault, ""
	}
	if strings.HasPrefix(normalized, "localhost/") {
		return codeExecAppArmorLocalhost, strings.TrimSpace(trimmed[len("localhost/"):])
	}
	return codeExecAppArmorInvalid, ""
}

func tightenCodeExecAppArmor(value, operatorValue string, allowedProfiles []string) (string, bool) {
	operatorKind, operatorProfile := codeExecAppArmorClass(operatorValue)
	kind, profile := codeExecAppArmorClass(value)
	switch kind {
	case codeExecAppArmorRuntimeDefault:
		if operatorKind == codeExecAppArmorUnset || operatorKind == codeExecAppArmorRuntimeDefault {
			return "runtime/default", true
		}
	case codeExecAppArmorLocalhost:
		if profile == "" || !slices.Contains(allowedProfiles, profile) || operatorKind == codeExecAppArmorInvalid {
			return "", false
		}
		if operatorKind == codeExecAppArmorLocalhost && operatorProfile != profile {
			return "", false
		}
		return "localhost/" + profile, true
	case codeExecAppArmorInvalid, codeExecAppArmorUnset:
	}
	return "", false
}

func tightenCodeExecLimit(value, operatorLimit, operatorRequest string) (string, bool) {
	requested, err := resource.ParseQuantity(value)
	if err != nil || requested.Sign() <= 0 {
		return "", false
	}
	limit, err := resource.ParseQuantity(operatorLimit)
	if err != nil {
		return "", false
	}
	request, err := resource.ParseQuantity(operatorRequest)
	if err != nil {
		return "", false
	}
	if requested.Cmp(limit) > 0 || requested.Cmp(request) < 0 {
		return "", false
	}
	return requested.String(), true
}

func operatorCodeExecValue(operator map[string]string, name, fallback string) string {
	if value := strings.TrimSpace(operator[name]); value != "" {
		return value
	}
	return fallback
}

func codeExecSettingsCondition(agent *corev1alpha1.Agent, ignored []string) metav1.Condition {
	condition := metav1.Condition{
		Type:               ConditionCodeExecSettingsIgnored,
		Status:             metav1.ConditionFalse,
		Reason:             reasonCodeExecSettingsAccepted,
		Message:            "No code_exec settings in the Agent Secret were ignored",
		ObservedGeneration: agent.Generation,
	}
	if len(ignored) > 0 {
		condition.Status = metav1.ConditionTrue
		condition.Reason = reasonCodeExecSettingsIgnored
		listed := slices.Clone(ignored[:min(len(ignored), maxReportedCodeExecKeys)])
		suffix := ""
		if len(ignored) > maxReportedCodeExecKeys {
			suffix = fmt.Sprintf(" and %d more", len(ignored)-maxReportedCodeExecKeys)
		}
		for i, name := range listed {
			if len(name) > maxReportedCodeExecKeyLength {
				listed[i] = name[:maxReportedCodeExecKeyLength] + "..."
			}
		}
		condition.Message = fmt.Sprintf("Ignored code_exec settings in the Agent Secret that would loosen the sandbox: %s%s", strings.Join(listed, ", "), suffix)
	}
	return condition
}

func (r *TaskReconciler) reportAgentCodeExecSettings(ctx context.Context, agent *corev1alpha1.Agent, ignored []string) {
	if agent == nil {
		return
	}
	condition := codeExecSettingsCondition(agent, ignored)
	existing := meta.FindStatusCondition(agent.Status.Conditions, ConditionCodeExecSettingsIgnored)
	if existing == nil && len(ignored) == 0 {
		return
	}
	if existing != nil && existing.Status == condition.Status && existing.Message == condition.Message &&
		existing.ObservedGeneration == agent.Generation {
		return
	}
	key := client.ObjectKeyFromObject(agent)
	changed := false
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &corev1alpha1.Agent{}
		if err := r.Get(ctx, key, current); err != nil {
			return err
		}
		latest := meta.FindStatusCondition(current.Status.Conditions, ConditionCodeExecSettingsIgnored)
		if latest == nil && len(ignored) == 0 {
			changed = false
			return nil
		}
		sameDecision := latest != nil && latest.Status == condition.Status && latest.Message == condition.Message
		if sameDecision && latest.ObservedGeneration == current.Generation {
			changed = false
			return nil
		}
		condition.ObservedGeneration = current.Generation
		meta.SetStatusCondition(&current.Status.Conditions, condition)
		if err := r.Status().Update(ctx, current); err != nil {
			return err
		}
		changed = !sameDecision
		return nil
	})
	if err == nil && changed && len(ignored) > 0 && r.Recorder != nil {
		r.Recorder.Eventf(agent, corev1.EventTypeWarning, ConditionCodeExecSettingsIgnored, "%s", condition.Message)
	}
	if err != nil {
		log.FromContext(ctx).Info("Could not record ignored code_exec settings on the Agent", "agent", agent.Name, "error", err.Error())
	}
}

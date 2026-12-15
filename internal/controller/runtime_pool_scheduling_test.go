// Copyright (c) 2026. MIT License - see LICENSE file for details.

package controller

import (
	"reflect"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func runtimePoolSchedulingTestTemplate(t *testing.T, scheduling RuntimePoolScheduling, pool *corev1alpha1.RuntimePool) corev1.PodTemplateSpec {
	t.Helper()
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), nil, pool)
	r.Scheduling = scheduling
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	return r.runtimePoolPodTemplate(pool, cfg, nil, "test-auth", "test-provider")
}

func runtimePoolSchedulingTestValues() RuntimePoolScheduling {
	return RuntimePoolScheduling{
		NodeSelector: map[string]string{"orka.example.com/pool": "agent-runtimes"},
		Tolerations: []corev1.Toleration{{
			Key: "orka.example.com/pool", Operator: corev1.TolerationOpEqual, Value: "agent-runtimes", Effect: corev1.TaintEffectNoSchedule,
		}},
		RuntimeClassName: "kata",
	}
}

func TestRuntimePoolSchedulingReachesManagedPodTemplate(t *testing.T) {
	scheduling := runtimePoolSchedulingTestValues()
	template := runtimePoolSchedulingTestTemplate(t, scheduling, runtimePoolTestObject(1))

	wantSelector := map[string]string{"kubernetes.io/os": "linux", "orka.example.com/pool": "agent-runtimes"}
	if !reflect.DeepEqual(template.Spec.NodeSelector, wantSelector) {
		t.Fatalf("node selector = %v, want %v", template.Spec.NodeSelector, wantSelector)
	}
	if !reflect.DeepEqual(template.Spec.Tolerations, scheduling.Tolerations) {
		t.Fatalf("tolerations = %v, want %v", template.Spec.Tolerations, scheduling.Tolerations)
	}
	if template.Spec.RuntimeClassName == nil || *template.Spec.RuntimeClassName != "kata" {
		t.Fatalf("runtime class name = %v, want kata", template.Spec.RuntimeClassName)
	}
	scheduling.NodeSelector["orka.example.com/pool"] = "mutated"
	scheduling.Tolerations[0].Value = "mutated"
	if template.Spec.NodeSelector["orka.example.com/pool"] != "agent-runtimes" || template.Spec.Tolerations[0].Value != "agent-runtimes" {
		t.Fatal("the Pod template aliases the controller scheduling configuration")
	}
}

func TestRuntimePoolSchedulingKeepsLinuxNodeSelector(t *testing.T) {
	template := runtimePoolSchedulingTestTemplate(t, RuntimePoolScheduling{
		NodeSelector: map[string]string{"kubernetes.io/os": "windows", "orka.example.com/pool": "agent-runtimes"},
	}, runtimePoolTestObject(1))
	if got := template.Spec.NodeSelector["kubernetes.io/os"]; got != "linux" {
		t.Fatalf("kubernetes.io/os = %q, want linux", got)
	}

	if err := (RuntimePoolScheduling{NodeSelector: map[string]string{"kubernetes.io/os": "windows"}}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "Linux-only") {
		t.Fatalf("Validate() = %v, want a Linux-only conflict", err)
	}
	if err := (RuntimePoolScheduling{NodeSelector: map[string]string{"kubernetes.io/os": "linux"}}).Validate(); err != nil {
		t.Fatalf("Validate() rejected kubernetes.io/os=linux: %v", err)
	}
}

func TestRuntimePoolSchedulingEmptyValuesChangeNothing(t *testing.T) {
	pool := runtimePoolTestObject(1)
	unset := runtimePoolSchedulingTestTemplate(t, RuntimePoolScheduling{}, pool)
	if !reflect.DeepEqual(unset.Spec.NodeSelector, map[string]string{"kubernetes.io/os": "linux"}) ||
		unset.Spec.Tolerations != nil || unset.Spec.RuntimeClassName != nil {
		t.Fatalf("unset scheduling changed the Pod spec: nodeSelector=%v tolerations=%v runtimeClassName=%v",
			unset.Spec.NodeSelector, unset.Spec.Tolerations, unset.Spec.RuntimeClassName)
	}
	empty := runtimePoolSchedulingTestTemplate(t, RuntimePoolScheduling{
		NodeSelector: map[string]string{}, Tolerations: []corev1.Toleration{},
	}, pool)
	if !reflect.DeepEqual(empty, unset) {
		t.Fatal("empty scheduling values produced a different Pod template than unset values")
	}
}

func TestRuntimePoolSchedulingChangeRollsPool(t *testing.T) {
	pool := runtimePoolTestObject(1)
	before := runtimePoolSchedulingTestTemplate(t, RuntimePoolScheduling{}, pool)
	values := runtimePoolSchedulingTestValues()
	for name, scheduling := range map[string]RuntimePoolScheduling{
		"node selector":      {NodeSelector: values.NodeSelector},
		"tolerations":        {Tolerations: values.Tolerations},
		"runtime class name": {RuntimeClassName: values.RuntimeClassName},
	} {
		t.Run(name, func(t *testing.T) {
			after := runtimePoolSchedulingTestTemplate(t, scheduling, pool)
			if !runtimePoolDeploymentNeedsRollout(&appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: before}}, after) {
				t.Fatal("changed scheduling did not trigger a pool rollout")
			}
			if runtimePoolDeploymentNeedsRollout(&appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: after}}, after) {
				t.Fatal("unchanged scheduling triggered a pool rollout")
			}
		})
	}
}

func TestRuntimePoolSchedulingLeavesWorkspacePoolsToTheirProvider(t *testing.T) {
	pool := runtimePoolTestObject(1)
	r := runtimePoolTestReconciler(t, runtimePoolTestScheme(t), nil, pool)
	r.Scheduling = runtimePoolSchedulingTestValues()
	cfg, err := r.runtimePoolConfig(pool)
	if err != nil {
		t.Fatal(err)
	}
	pool.Spec.ExecutionWorkspace = &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{}
	template := r.runtimePoolPodTemplate(pool, cfg, cfg.labels, "test-auth", "test-provider")
	if !reflect.DeepEqual(template.Spec.NodeSelector, map[string]string{"kubernetes.io/os": "linux"}) ||
		template.Spec.Tolerations != nil || template.Spec.RuntimeClassName != nil {
		t.Fatalf("workspace-backed pool template received controller scheduling: nodeSelector=%v tolerations=%v runtimeClassName=%v",
			template.Spec.NodeSelector, template.Spec.Tolerations, template.Spec.RuntimeClassName)
	}
}

func TestRuntimePoolSchedulingValidate(t *testing.T) {
	if err := runtimePoolSchedulingTestValues().Validate(); err != nil {
		t.Fatalf("valid scheduling rejected: %v", err)
	}
	if err := (RuntimePoolScheduling{Tolerations: []corev1.Toleration{
		{Operator: corev1.TolerationOpExists},
		{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: new(int64(30))},
		{Key: "dedicated", Value: "agents"},
	}}).Validate(); err != nil {
		t.Fatalf("valid tolerations rejected: %v", err)
	}
	seconds := int64(30)
	for name, scheduling := range map[string]RuntimePoolScheduling{
		"selector key":              {NodeSelector: map[string]string{"bad key": "x"}},
		"selector value":            {NodeSelector: map[string]string{"pool": "bad value"}},
		"toleration key":            {Tolerations: []corev1.Toleration{{Key: "bad key", Operator: corev1.TolerationOpExists}}},
		"toleration operator":       {Tolerations: []corev1.Toleration{{Key: "pool", Operator: "In"}}},
		"toleration operator lt":    {Tolerations: []corev1.Toleration{{Key: "pool", Operator: corev1.TolerationOpLt, Value: "1"}}},
		"toleration operator gt":    {Tolerations: []corev1.Toleration{{Key: "pool", Operator: corev1.TolerationOpGt, Value: "1"}}},
		"exists with value":         {Tolerations: []corev1.Toleration{{Key: "pool", Operator: corev1.TolerationOpExists, Value: "x"}}},
		"equal without key":         {Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpEqual, Value: "x"}}},
		"toleration value":          {Tolerations: []corev1.Toleration{{Key: "pool", Value: "bad value"}}},
		"toleration effect":         {Tolerations: []corev1.Toleration{{Key: "pool", Value: "x", Effect: "Evict"}}},
		"seconds without NoExecute": {Tolerations: []corev1.Toleration{{Key: "pool", Value: "x", Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: &seconds}}},
		"runtime class name":        {RuntimeClassName: "Not_A_Name"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := scheduling.Validate(); err == nil {
				t.Fatal("invalid scheduling accepted")
			}
		})
	}
}

func TestParseRuntimePoolTolerations(t *testing.T) {
	got, err := ParseRuntimePoolTolerations(` [{"key":"pool","operator":"Equal","value":"agents","effect":"NoSchedule"}] `)
	if err != nil {
		t.Fatal(err)
	}
	want := []corev1.Toleration{{Key: "pool", Operator: corev1.TolerationOpEqual, Value: "agents", Effect: corev1.TaintEffectNoSchedule}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tolerations = %v, want %v", got, want)
	}
	if got, err := ParseRuntimePoolTolerations(" "); err != nil || got != nil {
		t.Fatalf("empty input = %v, %v; want nil, nil", got, err)
	}
	for _, raw := range []string{
		`{"key":"pool"}`,
		`[{"key":"pool","opertor":"Exists"}]`,
		`[{"key":"pool","operator":"Exists"}] []`,
		`[{"key":"pool","operator":"Exists"}]]`,
		`[{"key":"pool","operator":"Exists"}]}`,
		`null`,
		`not json`,
	} {
		if _, err := ParseRuntimePoolTolerations(raw); err == nil {
			t.Fatalf("ParseRuntimePoolTolerations(%q) accepted invalid input", raw)
		}
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/workerenv"
)

func TestTightenCodeExecSetting(t *testing.T) {
	operator := map[string]string{workerenv.CodeExecKubernetesMemoryLimit: "512Mi"}
	allowed := codeExecAllowlists{runtimeClasses: []string{"gvisor"}, appArmorProfiles: []string{"strict"}}
	for _, tc := range []struct {
		name  string
		key   string
		value string
		want  string
		ok    bool
	}{
		{"allowed runtime class", workerenv.CodeExecKubernetesRuntimeClass, "gvisor", "gvisor", true},
		{"unlisted runtime class", workerenv.CodeExecKubernetesRuntimeClass, "runc", "", false},
		{"apparmor runtime default", workerenv.CodeExecKubernetesAppArmor, "RuntimeDefault", "runtime/default", true},
		{"apparmor allowlisted localhost", workerenv.CodeExecKubernetesAppArmor, "localhost/strict", "localhost/strict", true},
		{"apparmor unlisted localhost", workerenv.CodeExecKubernetesAppArmor, "localhost/lenient", "", false},
		{"apparmor localhost without name", workerenv.CodeExecKubernetesAppArmor, "localhost/", "", false},
		{"apparmor localhost with expansion", workerenv.CodeExecKubernetesAppArmor, "localhost/$(X)", "", false},
		{"apparmor unconfined", workerenv.CodeExecKubernetesAppArmor, "unconfined", "", false},
		{"apparmor disabled", workerenv.CodeExecKubernetesAppArmor, "off", "", false},
		{"network policy on", workerenv.CodeExecKubernetesNetworkPolicy, "yes", "true", true},
		{"network policy off", workerenv.CodeExecKubernetesNetworkPolicy, "false", "", false},
		{"cpu limit below default", workerenv.CodeExecKubernetesCPULimit, "250m", "250m", true},
		{"cpu limit at default", workerenv.CodeExecKubernetesCPULimit, "500m", "500m", true},
		{"cpu limit above default", workerenv.CodeExecKubernetesCPULimit, "2", "", false},
		{"cpu limit below request", workerenv.CodeExecKubernetesCPULimit, "10m", "", false},
		{"cpu limit invalid", workerenv.CodeExecKubernetesCPULimit, "lots", "", false},
		{"memory limit below operator", workerenv.CodeExecKubernetesMemoryLimit, "300Mi", "300Mi", true},
		{"memory limit above operator", workerenv.CodeExecKubernetesMemoryLimit, "1Gi", "", false},
		{"backend", workerenv.CodeExecBackend, "kubernetes", "", false},
		{"image", workerenv.CodeExecKubernetesImage, "registry.example.test/x:1", "", false},
		{"cpu request", workerenv.CodeExecKubernetesCPURequest, "10m", "", false},
		{"host users", workerenv.CodeExecKubernetesHostUsers, "false", "", false},
		{"supplemental groups", workerenv.CodeExecKubernetesSuppStrict, "true", "", false},
		{"local limit", workerenv.CodeExecLocalMemoryKB, "1", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tightenCodeExecSetting(tc.key, tc.value, operator, allowed)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("tightenCodeExecSetting(%s, %q) = %q, %t; want %q, %t", tc.key, tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesRuntimeClass, "gvisor", operator, codeExecAllowlists{}); ok {
		t.Fatal("a RuntimeClass was accepted with an empty operator allowlist")
	}
	if _, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesAppArmor, "localhost/strict", operator, codeExecAllowlists{}); ok {
		t.Fatal("a localhost AppArmor profile was accepted with an empty operator allowlist")
	}
	withOperatorClass := map[string]string{workerenv.CodeExecKubernetesRuntimeClass: "kata"}
	if _, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesRuntimeClass, "gvisor", withOperatorClass, allowed); ok {
		t.Fatal("an allowlisted RuntimeClass replaced the operator's RuntimeClass")
	}
	withOperatorProfile := map[string]string{workerenv.CodeExecKubernetesAppArmor: "localhost/operator"}
	if _, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesAppArmor, "runtime/default", withOperatorProfile, allowed); ok {
		t.Fatal("runtime/default replaced the operator's localhost AppArmor profile")
	}
	if _, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesAppArmor, "localhost/strict", withOperatorProfile, allowed); ok {
		t.Fatal("a different localhost profile replaced the operator's localhost AppArmor profile")
	}
	withRuntimeDefault := map[string]string{workerenv.CodeExecKubernetesAppArmor: "runtime/default"}
	if got, ok := tightenCodeExecSetting(workerenv.CodeExecKubernetesAppArmor, "localhost/strict", withRuntimeDefault, allowed); !ok || got != "localhost/strict" {
		t.Fatalf("allowlisted localhost over operator runtime/default = %q, %t; want accepted", got, ok)
	}
}

func agentSecretWithCodeExecSettings(values map[string]string) *corev1.Secret {
	data := map[string][]byte{}
	for key, value := range values {
		data[key] = []byte(value)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentSecretName, Namespace: defaultNS},
		Data:       data,
	}
}

func buildWithAgentCodeExecSecret(t *testing.T, values map[string]string, operator map[string]string, capabilities bool) (map[string]string, []string) {
	t.Helper()
	builder := setupJobBuilder()
	builder.Client = fake.NewClientBuilder().WithScheme(builder.Scheme()).WithObjects(agentSecretWithCodeExecSettings(values)).Build()
	builder.AIWorkerCodeExecEnv = operator
	builder.AIWorkerCodeExecAllowedRuntimeClasses = []string{"gvisor"}
	builder.AIWorkerCodeExecAllowedAppArmorProfiles = []string{"strict"}
	builder.ClusterCapabilities.SupplementalGroupsStrict = capabilities
	builder.ClusterCapabilities.PodUserNamespaces = capabilities
	var reported []string
	builder.ReportCodeExecSettings = func(_ context.Context, _ *corev1alpha1.Agent, ignored []string) {
		reported = append([]string(nil), ignored...)
	}
	task, agent := aiTaskWithAgentSecret(nil)
	job, err := builder.Build(context.Background(), task, agent, nil)
	if err != nil {
		t.Fatalf("Build() error = %v, want the Task to run", err)
	}
	container := job.Spec.Template.Spec.Containers[0]
	for _, envVar := range container.Env {
		if strings.HasPrefix(envVar.Name, workerenv.CodeExecEnvPrefix) && countEnvVars(container.Env, envVar.Name) != 1 {
			t.Errorf("%s appears %d times in worker env, want once", envVar.Name, countEnvVars(container.Env, envVar.Name))
		}
	}
	return effectiveContainerEnv(container, map[string]map[string]string{testAgentSecretName: values}), reported
}

func TestJobBuilderHonoursTighteningAgentCodeExecSettings(t *testing.T) {
	effective, reported := buildWithAgentCodeExecSecret(t, map[string]string{
		workerenv.CodeExecKubernetesRuntimeClass:  "gvisor",
		workerenv.CodeExecKubernetesAppArmor:      "localhost/strict",
		workerenv.CodeExecKubernetesCPULimit:      "250m",
		workerenv.CodeExecKubernetesMemoryLimit:   "128Mi",
		workerenv.CodeExecKubernetesNetworkPolicy: "true",
	}, map[string]string{workerenv.CodeExecKubernetesNetworkPolicy: "false"}, false)
	want := map[string]string{
		workerenv.CodeExecKubernetesRuntimeClass:  "gvisor",
		workerenv.CodeExecKubernetesAppArmor:      "localhost/strict",
		workerenv.CodeExecKubernetesCPULimit:      "250m",
		workerenv.CodeExecKubernetesMemoryLimit:   "128Mi",
		workerenv.CodeExecKubernetesNetworkPolicy: "true",
	}
	for name, value := range want {
		if effective[name] != value {
			t.Errorf("effective %s = %q, want %q", name, effective[name], value)
		}
	}
	if len(reported) != 0 {
		t.Errorf("reported ignored keys = %v, want none", reported)
	}
}

func TestJobBuilderIgnoresLooseningAgentCodeExecSettings(t *testing.T) {
	secret := map[string]string{
		workerenv.CodeExecBackend:                         "in-process",
		workerenv.CodeExecBackend + "_TENANT_DEFAULT":     "in-process",
		workerenv.CodeExecKubernetesImage:                 "registry.example.test/tenant:latest",
		workerenv.CodeExecKubernetesPythonImage:           "registry.example.test/python:latest",
		workerenv.CodeExecKubernetesNetworkPolicy:         "false",
		workerenv.CodeExecKubernetesRuntimeClass:          "runc",
		workerenv.CodeExecKubernetesAppArmor:              "unconfined",
		workerenv.CodeExecKubernetesCPULimit:              "8",
		workerenv.CodeExecKubernetesMemoryLimit:           "64Gi",
		workerenv.CodeExecKubernetesCPURequest:            "4",
		workerenv.CodeExecKubernetesHostUsers:             "true",
		workerenv.CodeExecKubernetesSuppStrict:            "false",
		workerenv.CodeExecLocalCPUSeconds:                 "999999",
		workerenv.CodeExecKubernetesImage + "_PROVIDER_X": "registry.example.test/x:1",
		workerenv.CodeExecKubernetesAppArmor + "_lower":   "unconfined",
		"ORKA_CODE_EXEC_K8S-IMAGE":                        "registry.example.test/dash:1",
	}
	operator := map[string]string{workerenv.CodeExecKubernetesImage: "registry.example.test/operator:1"}
	for _, capabilities := range []bool{false, true} {
		effective, reported := buildWithAgentCodeExecSecret(t, secret, operator, capabilities)
		want := map[string]string{workerenv.CodeExecKubernetesImage: "registry.example.test/operator:1"}
		if capabilities {
			want[workerenv.CodeExecKubernetesSuppStrict] = scheduledRunLabelValue
			want[workerenv.CodeExecKubernetesHostUsers] = "false"
		}
		for name := range secret {
			if !codeExecEnvKeyPattern.MatchString(name) {
				continue
			}
			if effective[name] != want[name] {
				t.Errorf("capabilities=%t: effective %s = %q, want %q", capabilities, name, effective[name], want[name])
			}
		}
		if len(reported) != len(secret) {
			t.Errorf("capabilities=%t: reported ignored keys = %v, want all %d keys", capabilities, reported, len(secret))
		}
	}
}

func TestReportAgentCodeExecSettingsSetsConditionAndWarning(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "envfrom-agent", Namespace: defaultNS, Generation: 3}}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent).WithStatusSubresource(&corev1alpha1.Agent{}).Build()
	recorder := record.NewFakeRecorder(4)
	reconciler := &TaskReconciler{Client: kubeClient, Recorder: recorder}

	current := func() *corev1alpha1.Agent {
		got := &corev1alpha1.Agent{}
		if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(agent), got); err != nil {
			t.Fatalf("get Agent: %v", err)
		}
		return got
	}

	reconciler.reportAgentCodeExecSettings(context.Background(), current(), nil)
	if meta.FindStatusCondition(current().Status.Conditions, ConditionCodeExecSettingsIgnored) != nil {
		t.Fatal("condition set although nothing was ignored")
	}

	ignored := []string{workerenv.CodeExecBackend, workerenv.CodeExecKubernetesImage}
	reconciler.reportAgentCodeExecSettings(context.Background(), current(), ignored)
	condition := meta.FindStatusCondition(current().Status.Conditions, ConditionCodeExecSettingsIgnored)
	if condition == nil || condition.Status != metav1.ConditionTrue ||
		!strings.Contains(condition.Message, workerenv.CodeExecBackend) || !strings.Contains(condition.Message, workerenv.CodeExecKubernetesImage) {
		t.Fatalf("condition = %#v, want True naming the ignored keys", condition)
	}
	select {
	case event := <-recorder.Events:
		if !strings.HasPrefix(event, "Warning "+ConditionCodeExecSettingsIgnored) || !strings.Contains(event, workerenv.CodeExecBackend) {
			t.Fatalf("event = %q, want a Warning naming the ignored keys", event)
		}
	default:
		t.Fatal("no Warning event recorded")
	}

	reconciler.reportAgentCodeExecSettings(context.Background(), current(), ignored)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected repeated event %q", event)
	default:
	}

	bumped := current()
	bumped.Generation = 4
	if err := kubeClient.Update(context.Background(), bumped); err != nil {
		t.Fatalf("update Agent generation: %v", err)
	}
	reconciler.reportAgentCodeExecSettings(context.Background(), current(), ignored)
	condition = meta.FindStatusCondition(current().Status.Conditions, ConditionCodeExecSettingsIgnored)
	if condition == nil || condition.ObservedGeneration != current().Generation {
		t.Fatalf("condition = %#v, want the evaluated generation %d", condition, current().Generation)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event %q for a generation-only update", event)
	default:
	}

	reconciler.reportAgentCodeExecSettings(context.Background(), current(), nil)
	condition = meta.FindStatusCondition(current().Status.Conditions, ConditionCodeExecSettingsIgnored)
	if condition == nil || condition.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %#v, want False once nothing is ignored", condition)
	}
}

func TestJobBuilderAgentCodeExecSecretReadFailures(t *testing.T) {
	builder := setupJobBuilder()
	builder.AIWorkerCodeExecEnv = map[string]string{workerenv.CodeExecKubernetesImage: "registry.example.test/operator:1"}
	task, agent := aiTaskWithAgentSecret(nil)

	job, err := builder.Build(context.Background(), task, agent, nil)
	if err != nil {
		t.Fatalf("Build() with a missing Agent Secret error = %v, want the operator settings", err)
	}
	container := job.Spec.Template.Spec.Containers[0]
	effective := effectiveContainerEnv(container, map[string]map[string]string{
		testAgentSecretName: {workerenv.CodeExecBackend: "in-process", workerenv.CodeExecKubernetesImage: "tenant"},
	})
	if effective[workerenv.CodeExecBackend] != "" || effective[workerenv.CodeExecKubernetesImage] != "registry.example.test/operator:1" {
		t.Fatalf("effective env = %v, want the operator image and no backend", effective)
	}

	builder.Client = interceptor.NewClient(fake.NewClientBuilder().WithScheme(builder.Scheme()).Build(), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errors.New("cache not synced")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := builder.Build(context.Background(), task, agent, nil); !errors.Is(err, ErrAgentCodeExecSettingsUnavailable) || !strings.Contains(err.Error(), "cache not synced") {
		t.Fatalf("Build() with an unreadable Agent Secret error = %v, want a retryable ErrAgentCodeExecSettingsUnavailable", err)
	}
}

func TestCodeExecSettingsConditionMessageIsBounded(t *testing.T) {
	ignored := make([]string, 0, 500)
	for i := range 500 {
		ignored = append(ignored, fmt.Sprintf("ORKA_CODE_EXEC_%s_%d", strings.Repeat("X", 400), i))
	}
	original := slices.Clone(ignored)
	condition := codeExecSettingsCondition(&corev1alpha1.Agent{}, ignored)
	if !slices.Equal(ignored, original) {
		t.Fatal("codeExecSettingsCondition modified the caller's ignored keys")
	}
	if len(condition.Message) > 4096 || !strings.Contains(condition.Message, "and 480 more") {
		t.Fatalf("condition message length = %d, want a bounded message ending with the remaining count", len(condition.Message))
	}
}

func TestJobBuilderReadsAgentCodeExecSecretFromTaskNamespace(t *testing.T) {
	builder := setupJobBuilder()
	taskSecret := agentSecretWithCodeExecSettings(map[string]string{workerenv.CodeExecKubernetesRuntimeClass: "gvisor"})
	taskSecret.Namespace = "tenant-ns"
	agentSecret := agentSecretWithCodeExecSettings(map[string]string{})
	builder.Client = fake.NewClientBuilder().WithScheme(builder.Scheme()).WithObjects(taskSecret, agentSecret).Build()
	builder.AIWorkerCodeExecAllowedRuntimeClasses = []string{"gvisor"}
	task, agent := aiTaskWithAgentSecret(nil)
	task.Namespace = "tenant-ns"
	job, err := builder.Build(context.Background(), task, agent, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if got, ok := findEnvVar(job.Spec.Template.Spec.Containers[0].Env, workerenv.CodeExecKubernetesRuntimeClass); !ok || got.Value != "gvisor" {
		t.Fatalf("worker %s = %#v, want the value from the Secret in the Task namespace", workerenv.CodeExecKubernetesRuntimeClass, got)
	}
}

func TestJobBuilderReportsNothingIgnoredWithoutAgentSecret(t *testing.T) {
	for _, withSecretRef := range []bool{false, true} {
		builder := setupJobBuilder()
		reports := 0
		var last []string
		builder.ReportCodeExecSettings = func(_ context.Context, _ *corev1alpha1.Agent, ignored []string) {
			reports++
			last = ignored
		}
		task, agent := aiTaskWithAgentSecret(nil)
		if !withSecretRef {
			agent.Spec.SecretRef = nil
		}
		if _, err := builder.Build(context.Background(), task, agent, nil); err != nil {
			t.Fatalf("Build() error = %v", err)
		}
		if reports == 0 || len(last) != 0 {
			t.Fatalf("secretRef=%t: reports = %d, last ignored = %v; want an empty report", withSecretRef, reports, last)
		}
	}
}

func TestReserveEnvFromKeysKeepsExplicitValuesAndDeduplicates(t *testing.T) {
	env := []corev1.EnvVar{{Name: "A", Value: "explicit"}}
	env = reserveEnvFromKeys(env, []string{"A", "B", "B", "C"})
	if len(env) != 3 || env[0].Value != "explicit" || env[1].Name != "B" || env[2].Name != "C" {
		t.Fatalf("reserveEnvFromKeys() = %#v", env)
	}
}

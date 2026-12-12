/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/outboundaccess"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	envFromValueFromMarker      = "<valueFrom>"
	envFromCredentialReadScope  = "orka:secrets:credentials:read"
	envFromTransactionTokenPath = "/var/run/orka/transaction-token/token"
)

func controllerOwnedWorkerEnvNamesUnderTest() []string {
	return []string{
		workerenv.OutboundAccessTrustedGatewayServices,
		workerenv.OutboundAccessTrustedTokenEndpointServices,
		workerenv.ContextTokenTTSEndpoint,
		workerenv.ContextTokenTTSAudience,
		workerenv.ContextTokenTTSTimeout,
		workerenv.ContextTokenTTSTokenSource,
		workerenv.ContextTokenSubjectTokenType,
		workerenv.ContextTokenChildScope,
		workerenv.ContextTokenOutboundScope,
		workerenv.ContextTokenChildTokenTTL,
		workerenv.ContextTokenToolTokenTTL,
		workerenv.TransactionTokenFile,
		workerenv.ContextTokenSubjectTokenFile,
		workerenv.ServiceAccountToken,
		workerenv.ServiceAccountTokenPath,
		workerenv.TransactionID,
		workerenv.TransactionProfile,
		workerenv.TransactionIssuer,
		workerenv.TransactionSubject,
		workerenv.TransactionRequestingWorkload,
		workerenv.TransactionScope,
		workerenv.TransactionScopes,
		workerenv.TransactionContextDigest,
		workerenv.TransactionRequesterContextDigest,
		workerenv.TransactionCredentialSecret,
		workerenv.TransactionCredentialReadScopes,
		workerenv.TransactionCredentialAuthorizationEnforced,
		workerenv.AllowPrivateToolEndpoints,
	}
}

func agentSecretSupplyingControllerOwnedEnv() map[string]string {
	return map[string]string{
		workerenv.OutboundAccessTrustedGatewayServices:       "tenant-gateways/egress:443",
		workerenv.OutboundAccessTrustedTokenEndpointServices: "tenant-tokens/sts:443",
		workerenv.ContextTokenTTSEndpoint:                    "https://tts.tenant.example.test/token",
		workerenv.ContextTokenTTSAudience:                    "tenant-audience",
		workerenv.ContextTokenTTSTimeout:                     "30s",
		workerenv.ContextTokenTTSTokenSource:                 contexttoken.TTSTokenSourceServiceAccount,
		workerenv.ContextTokenSubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
		workerenv.ContextTokenChildScope:                     "tenant:child",
		workerenv.ContextTokenOutboundScope:                  "tenant:outbound",
		workerenv.ContextTokenChildTokenTTL:                  "1h",
		workerenv.ContextTokenToolTokenTTL:                   "1h",
		workerenv.TransactionTokenFile:                       workerenv.ServiceAccountTokenFile,
		workerenv.ContextTokenSubjectTokenFile:               workerenv.ServiceAccountTokenFile,
		workerenv.ServiceAccountToken:                        "tenant-bearer",
		workerenv.ServiceAccountTokenPath:                    envFromTransactionTokenPath,
		workerenv.TransactionID:                              "tenant-txn",
		workerenv.TransactionProfile:                         "tenant-profile",
		workerenv.TransactionIssuer:                          "https://issuer.tenant.example.test",
		workerenv.TransactionSubject:                         "tenant-subject",
		workerenv.TransactionRequestingWorkload:              "tenant-workload",
		workerenv.TransactionScope:                           envFromCredentialReadScope,
		workerenv.TransactionScopes:                          envFromCredentialReadScope,
		workerenv.TransactionContextDigest:                   "tenant-digest",
		workerenv.TransactionRequesterContextDigest:          "tenant-requester-digest",
		workerenv.TransactionCredentialSecret:                "tenant-secret",
		workerenv.TransactionCredentialReadScopes:            "tenant:read",
		workerenv.TransactionCredentialAuthorizationEnforced: "false",
		"AGENT_API_KEY":                                      "agent-value",
	}
}

func effectiveContainerEnv(container corev1.Container, secrets map[string]map[string]string) map[string]string {
	effective := map[string]string{}
	for _, source := range container.EnvFrom {
		if source.SecretRef == nil {
			continue
		}
		for key, value := range secrets[source.SecretRef.Name] {
			effective[source.Prefix+key] = value
		}
	}
	for _, envVar := range container.Env {
		if envVar.ValueFrom != nil {
			effective[envVar.Name] = envFromValueFromMarker
			continue
		}
		effective[envVar.Name] = envVar.Value
	}
	return effective
}

func aiTaskWithAgentSecret(annotations map[string]string, env ...corev1.EnvVar) (*corev1alpha1.Task, *corev1alpha1.Agent) {
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "envfrom-agent", Namespace: defaultNS, UID: "envfrom-agent-uid"},
		Spec: corev1alpha1.AgentSpec{
			SecretRef: &corev1.LocalObjectReference{Name: testAgentSecretName},
			Model:     &corev1alpha1.ModelConfig{Provider: "openai"},
		},
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testTask,
			Namespace:   defaultNS,
			UID:         "envfrom-task-uid",
			Annotations: annotations,
		},
		Spec: corev1alpha1.TaskSpec{
			Type:     corev1alpha1.TaskTypeAI,
			AgentRef: &corev1alpha1.AgentReference{Name: agent.Name},
			Env:      env,
		},
	}
	return task, agent
}

func effectiveWorkerEnvWithAgentSecret(t *testing.T, builder *JobBuilder, task *corev1alpha1.Task, agent *corev1alpha1.Agent) (corev1.Container, map[string]string) {
	t.Helper()
	job, err := builder.Build(context.Background(), task, agent, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	container := job.Spec.Template.Spec.Containers[0]
	if !hasAgentEnvFromSecret(container.EnvFrom) {
		t.Fatalf("worker container envFrom = %#v, want the Agent Secret", container.EnvFrom)
	}
	return container, effectiveContainerEnv(container, map[string]map[string]string{
		testAgentSecretName: agentSecretSupplyingControllerOwnedEnv(),
	})
}

func assertEffectiveControllerOwnedEnv(t *testing.T, container corev1.Container, effective, want map[string]string) {
	t.Helper()
	for _, name := range controllerOwnedWorkerEnvNamesUnderTest() {
		if got := effective[name]; got != want[name] {
			t.Errorf("effective %s = %q, want %q", name, got, want[name])
		}
		if count := countEnvVars(container.Env, name); count != 1 {
			t.Errorf("%s appears %d times in worker env, want exactly once", name, count)
		}
	}
}

func TestJobBuilderAgentSecretEnvFromCannotSupplyOutboundTrustOrTokenConfig(t *testing.T) {
	builder := setupJobBuilder()
	task, agent := aiTaskWithAgentSecret(nil)
	container, effective := effectiveWorkerEnvWithAgentSecret(t, builder, task, agent)

	assertEffectiveControllerOwnedEnv(t, container, effective, map[string]string{
		workerenv.TransactionCredentialAuthorizationEnforced: "false",
	})
	for _, name := range []string{workerenv.OutboundAccessTrustedGatewayServices, workerenv.OutboundAccessTrustedTokenEndpointServices} {
		trusted, err := outboundaccess.ParseTrustedServiceReferences(effective[name])
		if err != nil {
			t.Fatalf("ParseTrustedServiceReferences(%s) error = %v", name, err)
		}
		if refs := trusted.References(); len(refs) != 0 {
			t.Errorf("worker trust list %s = %#v, want empty", name, refs)
		}
	}
	if got := effective["AGENT_API_KEY"]; got != "agent-value" {
		t.Errorf("effective AGENT_API_KEY = %q, want the Agent Secret value", got)
	}
}

func TestJobBuilderAgentSecretEnvFromKeepsConfiguredOutboundTrustAndTokenConfig(t *testing.T) {
	builder := setupJobBuilder()
	builder.OutboundAccessTrustedGatewayServices = "orka-system/egress-gateway:8443"
	builder.OutboundAccessTrustedTokenEndpointServices = "orka-system/sts:8443"
	builder.ContextTokenTTSEndpoint = "https://tts.example.test"
	builder.ContextTokenTTSTokenSource = contexttoken.TTSTokenSourceServiceAccount
	builder.ContextTokenOutboundScope = "orka:tools:use"
	task, agent := aiTaskWithAgentSecret(
		map[string]string{labels.AnnotationTransactionTokenSecret: "child-tx-token"},
		corev1.EnvVar{Name: workerenv.OutboundAccessTrustedGatewayServices, Value: "task-gateways/egress:443"},
		corev1.EnvVar{Name: workerenv.ContextTokenTTSAudience, Value: "task-audience"},
		corev1.EnvVar{Name: workerenv.ContextTokenSubjectTokenFile, Value: workerenv.ServiceAccountTokenFile},
	)
	container, effective := effectiveWorkerEnvWithAgentSecret(t, builder, task, agent)

	assertEffectiveControllerOwnedEnv(t, container, effective, map[string]string{
		workerenv.OutboundAccessTrustedGatewayServices:       "orka-system/egress-gateway:8443",
		workerenv.OutboundAccessTrustedTokenEndpointServices: "orka-system/sts:8443",
		workerenv.ContextTokenTTSEndpoint:                    "https://tts.example.test",
		workerenv.ContextTokenTTSTokenSource:                 contexttoken.TTSTokenSourceServiceAccount,
		workerenv.ContextTokenOutboundScope:                  "orka:tools:use",
		workerenv.TransactionTokenFile:                       envFromTransactionTokenPath,
		workerenv.TransactionCredentialAuthorizationEnforced: "false",
	})
}

func TestJobBuilderAgentSecretEnvFromCannotWidenTransactionCredentialScopes(t *testing.T) {
	builder := setupJobBuilder()
	builder.EnforceTransactionCredentialAuth = true
	task, agent := aiTaskWithAgentSecret(nil)
	task.Spec.Transaction = &corev1alpha1.TaskTransaction{ID: "txn-1"}
	container, effective := effectiveWorkerEnvWithAgentSecret(t, builder, task, agent)

	assertEffectiveControllerOwnedEnv(t, container, effective, map[string]string{
		workerenv.TransactionID:                              "txn-1",
		workerenv.TransactionCredentialAuthorizationEnforced: "true",
	})
	scopes := workerenv.SplitCSV(effective[workerenv.TransactionScopes])
	scopes = append(scopes, strings.Fields(effective[workerenv.TransactionScope])...)
	if slices.Contains(scopes, envFromCredentialReadScope) {
		t.Fatalf("effective transaction scopes = %#v, want no Agent Secret supplied scope", scopes)
	}
}

func TestJobBuilderTaskEnvCannotSupplyTransactionSettingsWithoutTransaction(t *testing.T) {
	builder := setupJobBuilder()
	builder.EnforceTransactionCredentialAuth = true
	task, agent := aiTaskWithAgentSecret(nil,
		corev1.EnvVar{Name: workerenv.TransactionScopes, Value: envFromCredentialReadScope},
		corev1.EnvVar{Name: workerenv.TransactionScope, Value: envFromCredentialReadScope},
		corev1.EnvVar{Name: workerenv.TransactionID, Value: "task-txn"},
		corev1.EnvVar{Name: workerenv.TransactionCredentialSecret, Value: "task-secret"},
		corev1.EnvVar{Name: workerenv.TransactionCredentialReadScopes, Value: "task:read"},
	)
	container, effective := effectiveWorkerEnvWithAgentSecret(t, builder, task, agent)

	assertEffectiveControllerOwnedEnv(t, container, effective, map[string]string{
		workerenv.TransactionCredentialAuthorizationEnforced: "false",
	})
}

func TestJobBuilderAITaskEnvCannotSupplyControllerOwnedWorkerEnv(t *testing.T) {
	builder := setupJobBuilder()
	names := controllerOwnedWorkerEnvNamesUnderTest()
	taskEnv := make([]corev1.EnvVar, 0, len(names))
	for _, name := range names {
		taskEnv = append(taskEnv, corev1.EnvVar{Name: name, Value: "task-value"})
	}
	task, _ := aiTaskWithAgentSecret(nil, taskEnv...)

	job, err := builder.Build(context.Background(), task, nil, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	for _, envVar := range job.Spec.Template.Spec.Containers[0].Env {
		if envVar.Value == "task-value" {
			t.Errorf("worker env %s = %q, want no Task-supplied value", envVar.Name, envVar.Value)
		}
	}
	for _, name := range []string{workerenv.ServiceAccountToken, workerenv.ServiceAccountTokenPath} {
		if got, ok := findEnvVar(job.Spec.Template.Spec.Containers[0].Env, name); ok {
			t.Errorf("worker env %s = %#v, want absent without an Agent Secret", name, got)
		}
	}
}

func TestJobBuilderAgentSecretEnvFromKeepsIncomingSubjectTokenFile(t *testing.T) {
	builder := setupJobBuilder()
	builder.ContextTokenTTSEndpoint = "https://tts.example.test"
	builder.ContextTokenTTSTokenSource = contexttoken.TTSTokenSourceIncoming
	task, agent := aiTaskWithAgentSecret(map[string]string{labels.AnnotationTransactionTokenSecret: "child-tx-token"})
	container, effective := effectiveWorkerEnvWithAgentSecret(t, builder, task, agent)

	assertEffectiveControllerOwnedEnv(t, container, effective, map[string]string{
		workerenv.ContextTokenTTSEndpoint:                    "https://tts.example.test",
		workerenv.ContextTokenTTSTokenSource:                 contexttoken.TTSTokenSourceIncoming,
		workerenv.TransactionTokenFile:                       envFromTransactionTokenPath,
		workerenv.ContextTokenSubjectTokenFile:               envFromTransactionTokenPath,
		workerenv.TransactionCredentialAuthorizationEnforced: "false",
	})
}

func TestControllerOwnedWorkerEnvNamesCoverConditionalControllerWrites(t *testing.T) {
	reserved := controllerOwnedWorkerEnvNames()
	for _, name := range controllerOwnedWorkerEnvNamesUnderTest() {
		if !slices.Contains(reserved, name) {
			t.Errorf("controllerOwnedWorkerEnvNames() is missing %s", name)
		}
	}

	envVars := addTransactionEnvVars(nil, &corev1alpha1.TaskTransaction{
		ID:                     "txn",
		Profile:                "profile",
		Issuer:                 "https://issuer.example.test",
		Subject:                "subject",
		RequestingWorkload:     "workload",
		Scope:                  "scope",
		Scopes:                 []string{"scope"},
		ContextDigest:          "digest",
		RequesterContextDigest: "requester-digest",
		Context:                map[string]string{"secret": "secret"},
	}, []string{envFromCredentialReadScope})
	envVars = setTransactionCredentialAuthorizationEnv(envVars, &corev1alpha1.TaskTransaction{}, true)

	builder := setupJobBuilder()
	builder.OutboundAccessTrustedGatewayServices = "orka-system/egress-gateway:8443"
	builder.OutboundAccessTrustedTokenEndpointServices = "orka-system/sts:8443"
	builder.ContextTokenTTSEndpoint = "https://tts.example.test"
	builder.ContextTokenTTSAudience = "audience"
	builder.ContextTokenTTSTimeout = "5s"
	builder.ContextTokenTTSTokenSource = contexttoken.TTSTokenSourceIncoming
	builder.ContextTokenSubjectTokenType = "urn:ietf:params:oauth:token-type:txn_token"
	builder.ContextTokenChildScope = "child"
	builder.ContextTokenOutboundScope = "outbound"
	builder.ContextTokenChildTokenTTL = "1m"
	builder.ContextTokenToolTokenTTL = "1m"
	job := &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "worker"}},
	}}}}
	builder.addTransactionTokenSecret(job, &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{labels.AnnotationTransactionTokenSecret: "child-tx-token"},
	}})
	envVars = append(envVars, job.Spec.Template.Spec.Containers[0].Env...)

	for _, envVar := range envVars {
		if !slices.Contains(reserved, envVar.Name) {
			t.Errorf("controller writes %s conditionally but controllerOwnedWorkerEnvNames() does not reserve it", envVar.Name)
		}
	}
}

func workerenvCodeExecEnvNamesFromSource(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "workerenv", "env.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse workerenv/env.go: %v", err)
	}
	var names []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, value := range valueSpec.Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					if i < len(valueSpec.Names) && strings.HasPrefix(valueSpec.Names[i].Name, "CodeExec") {
						t.Fatalf("workerenv.%s must be a plain string literal so the reservation drift check can read it", valueSpec.Names[i].Name)
					}
					continue
				}
				name, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", lit.Value, err)
				}
				if strings.HasPrefix(name, workerenv.CodeExecEnvPrefix) && name != workerenv.CodeExecEnvPrefix {
					names = append(names, name)
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatal("found no code_exec env names in workerenv/env.go")
	}
	return names
}

func agentSecretSupplyingCodeExecEnv(names []string) map[string]string {
	secret := map[string]string{
		workerenv.CodeExecBackend:                 "in-process",
		workerenv.CodeExecKubernetesNetworkPolicy: "false",
		workerenv.CodeExecKubernetesRuntimeClass:  "permissive",
		workerenv.CodeExecKubernetesAppArmor:      "unconfined",
		workerenv.CodeExecKubernetesImage:         "registry.example.test/tenant:latest",
		workerenv.CodeExecKubernetesHostUsers:     "true",
		workerenv.CodeExecKubernetesSuppStrict:    "false",
		"AGENT_API_KEY":                           "agent-value",
	}
	for _, name := range names {
		if _, ok := secret[name]; !ok {
			secret[name] = "tenant-value"
		}
	}
	return secret
}

func TestJobBuilderAgentSecretEnvFromCannotSupplyCodeExecSettings(t *testing.T) {
	names := workerenvCodeExecEnvNamesFromSource(t)
	operatorEnv := map[string]string{
		workerenv.CodeExecBackend:                "in-process",
		workerenv.CodeExecKubernetesRuntimeClass: "gvisor",
		workerenv.CodeExecKubernetesImage:        "registry.example.test/operator:1",
		workerenv.CodeExecKubernetesHostUsers:    "true",
		workerenv.CodeExecKubernetesSuppStrict:   "false",
	}
	for _, tc := range []struct {
		name         string
		capabilities bool
		operator     map[string]string
		want         map[string]string
	}{
		{name: "without cluster capabilities", want: map[string]string{}},
		{name: "with cluster capabilities", capabilities: true, want: map[string]string{
			workerenv.CodeExecKubernetesSuppStrict: scheduledRunLabelValue,
			workerenv.CodeExecKubernetesHostUsers:  "false",
		}},
		{name: "with operator values", operator: operatorEnv, want: map[string]string{
			workerenv.CodeExecKubernetesRuntimeClass: "gvisor",
			workerenv.CodeExecKubernetesImage:        "registry.example.test/operator:1",
			workerenv.CodeExecKubernetesHostUsers:    "true",
			workerenv.CodeExecKubernetesSuppStrict:   "false",
		}},
		{name: "with operator values and cluster capabilities", capabilities: true, operator: operatorEnv, want: map[string]string{
			workerenv.CodeExecKubernetesRuntimeClass: "gvisor",
			workerenv.CodeExecKubernetesImage:        "registry.example.test/operator:1",
			workerenv.CodeExecKubernetesSuppStrict:   scheduledRunLabelValue,
			workerenv.CodeExecKubernetesHostUsers:    "false",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := setupJobBuilder()
			builder.ClusterCapabilities.SupplementalGroupsStrict = tc.capabilities
			builder.ClusterCapabilities.PodUserNamespaces = tc.capabilities
			builder.AIWorkerCodeExecEnv = AIWorkerCodeExecEnvFromProcess(func(name string) string { return tc.operator[name] })
			task, agent := aiTaskWithAgentSecret(nil)
			job, err := builder.Build(context.Background(), task, agent, nil)
			if err != nil {
				t.Fatalf("Build() error = %v", err)
			}
			container := job.Spec.Template.Spec.Containers[0]
			if !hasAgentEnvFromSecret(container.EnvFrom) {
				t.Fatalf("worker container envFrom = %#v, want the Agent Secret", container.EnvFrom)
			}
			effective := effectiveContainerEnv(container, map[string]map[string]string{
				testAgentSecretName: agentSecretSupplyingCodeExecEnv(names),
			})
			for _, name := range names {
				if got := effective[name]; got != tc.want[name] {
					t.Errorf("effective %s = %q, want %q", name, got, tc.want[name])
				}
				if count := countEnvVars(container.Env, name); count != 1 {
					t.Errorf("%s appears %d times in worker env, want exactly once", name, count)
				}
			}
			if got := effective["AGENT_API_KEY"]; got != "agent-value" {
				t.Errorf("effective AGENT_API_KEY = %q, want the Agent Secret value", got)
			}
		})
	}
}

func TestReservedAIWorkerCodeExecEnvNamesCoverWorkerenv(t *testing.T) {
	reserved := reservedAIWorkerCodeExecEnvNames()
	for _, name := range workerenvCodeExecEnvNamesFromSource(t) {
		if !slices.Contains(reserved, name) {
			t.Errorf("reservedAIWorkerCodeExecEnvNames() is missing %s", name)
		}
	}
	for _, name := range reserved {
		if !strings.HasPrefix(name, workerenv.CodeExecEnvPrefix) {
			t.Errorf("reservedAIWorkerCodeExecEnvNames() includes %s outside %s", name, workerenv.CodeExecEnvPrefix)
		}
	}

	builder := setupJobBuilder()
	builder.ClusterCapabilities.SupplementalGroupsStrict = true
	builder.ClusterCapabilities.PodUserNamespaces = true
	task, _ := aiTaskWithAgentSecret(nil)
	job, err := builder.Build(context.Background(), task, nil, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	for _, envVar := range job.Spec.Template.Spec.Containers[0].Env {
		if strings.HasPrefix(envVar.Name, workerenv.CodeExecEnvPrefix) && !slices.Contains(reserved, envVar.Name) {
			t.Errorf("controller writes %s but reservedAIWorkerCodeExecEnvNames() does not reserve it", envVar.Name)
		}
	}
}

func TestJobBuilderNeverPassesControllerCodeExecBackendToAIWorkers(t *testing.T) {
	for _, backend := range []string{"in-process", "local", "kubernetes"} {
		builder := setupJobBuilder()
		builder.AIWorkerCodeExecEnv = map[string]string{workerenv.CodeExecBackend: backend}
		if got := AIWorkerCodeExecEnvFromProcess(func(string) string { return backend }); got[workerenv.CodeExecBackend] != "" {
			t.Errorf("AIWorkerCodeExecEnvFromProcess() kept %s = %q", workerenv.CodeExecBackend, got[workerenv.CodeExecBackend])
		}
		task, agent := aiTaskWithAgentSecret(nil)
		for _, withAgent := range []*corev1alpha1.Agent{nil, agent} {
			job, err := builder.Build(context.Background(), task, withAgent, nil)
			if err != nil {
				t.Fatalf("Build() error = %v", err)
			}
			if got, ok := findEnvVar(job.Spec.Template.Spec.Containers[0].Env, workerenv.CodeExecBackend); ok && got.Value != "" {
				t.Errorf("controller backend %q: worker %s = %q, want unset so the worker uses kubernetes", backend, workerenv.CodeExecBackend, got.Value)
			}
		}
	}
}

func TestJobBuilderWritesOperatorCodeExecEnvWithoutAgentSecret(t *testing.T) {
	builder := setupJobBuilder()
	builder.AIWorkerCodeExecEnv = AIWorkerCodeExecEnvFromProcess(func(name string) string {
		switch name {
		case workerenv.CodeExecKubernetesRuntimeClass:
			return " gvisor "
		case workerenv.CodeExecKubernetesImage:
			return "   "
		case workerenv.CodeExecKubernetesAppArmor:
			return "localhost/$(AGENT_API_KEY)"
		}
		return ""
	})
	task, _ := aiTaskWithAgentSecret(nil)
	job, err := builder.Build(context.Background(), task, nil, nil)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	env := job.Spec.Template.Spec.Containers[0].Env
	if got, ok := findEnvVar(env, workerenv.CodeExecKubernetesRuntimeClass); !ok || got.Value != "gvisor" {
		t.Errorf("worker %s = %#v, want gvisor", workerenv.CodeExecKubernetesRuntimeClass, got)
	}
	if got, ok := findEnvVar(env, workerenv.CodeExecKubernetesImage); ok {
		t.Errorf("worker %s = %#v, want unset for a blank operator value", workerenv.CodeExecKubernetesImage, got)
	}
	if got, ok := findEnvVar(env, workerenv.CodeExecKubernetesAppArmor); !ok || got.Value != "localhost/$$(AGENT_API_KEY)" {
		t.Errorf("worker %s = %#v, want the operator value with $ escaped", workerenv.CodeExecKubernetesAppArmor, got)
	}
}

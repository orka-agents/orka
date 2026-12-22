package admission

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apiserveradmission "k8s.io/apiserver/pkg/admission"
	admissioncel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	teammateTestOrdinaryAgent = "reviewer"
	teammateTestAccountUser   = "system:serviceaccount:" + admissionTestNamespace + ":" + teammateTestReader
)

func TestTeammateDedicationIsFixedAtCreation(t *testing.T) {
	validator := &TeammateDedicationValidator{decoder: ctrladmission.NewDecoder(teammateTestScheme(t))}
	for resource, dedicated := range map[string]client.Object{
		"agents": dedicatedTestAgent(), "serviceaccounts": dedicatedTestAccount(),
	} {
		t.Run(resource, func(t *testing.T) {
			withMark := func(mark string) client.Object {
				object := dedicated.DeepCopyObject().(client.Object)
				object.SetAnnotations(map[string]string{TeammateOnlyAnnotation: mark})
				return object
			}
			ordinary := dedicated.DeepCopyObject().(client.Object)
			ordinary.SetAnnotations(nil)
			admits := func(object, previous client.Object) bool {
				return validator.Handle(t.Context(), teammateRequest(t, trustedControllerUser, resource, object, previous)).Allowed
			}

			require.True(t, admits(dedicated, nil))
			require.True(t, admits(ordinary, nil))
			require.False(t, admits(withMark("false"), nil))
			require.True(t, admits(dedicated, dedicated))
			require.True(t, admits(ordinary, ordinary))
			require.False(t, admits(dedicated, ordinary), "adding the mark")
			require.False(t, admits(ordinary, dedicated), "removing the mark")
			require.False(t, admits(withMark("false"), dedicated), "changing the mark")

			status := teammateRequest(t, trustedControllerUser, resource, ordinary, dedicated)
			status.SubResource = statusSubresource
			require.False(t, validator.Handle(t.Context(), status).Allowed, "removing the mark through status")
		})
	}
}

func TestDedicatedServiceAccountNeverMountsItsToken(t *testing.T) {
	validator := &TeammateDedicationValidator{decoder: ctrladmission.NewDecoder(teammateTestScheme(t))}
	mounted := dedicatedTestAccount()
	mounted.AutomountServiceAccountToken = nil
	require.False(t, validator.Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "serviceaccounts", mounted, nil)).Allowed)
	require.False(t, validator.Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "serviceaccounts", mounted, dedicatedTestAccount())).Allowed)
	require.True(t, validator.Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "serviceaccounts", dedicatedTestAccount(), mounted)).Allowed)
}

func teammateReferenceReader(t *testing.T) client.Reader {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(teammateTestScheme(t)).WithObjects(
		dedicatedTestAgent(), dedicatedTestAccount(),
		&corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: teammateTestOrdinaryAgent, Namespace: admissionTestNamespace}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: admissionTestNamespace}},
	).Build()
}

func TestProducersCannotIntroduceDedicatedReferences(t *testing.T) {
	validator := &TeammateReferenceValidator{reader: teammateReferenceReader(t)}
	metadata := metav1.ObjectMeta{Name: "producer", Namespace: admissionTestNamespace}
	monitor := func(role func(*corev1alpha1.RepositoryMonitorAgents) **corev1alpha1.AgentReference) func(string) client.Object {
		return func(name string) client.Object {
			object := &corev1alpha1.RepositoryMonitor{ObjectMeta: metadata}
			*role(&object.Spec.Agents) = &corev1alpha1.AgentReference{Name: name}
			return object
		}
	}
	scan := func(assign func(*corev1alpha1.RepositoryScanSpec, corev1alpha1.AgentReference)) func(string) client.Object {
		return func(name string) client.Object {
			object := &corev1alpha1.RepositoryScan{ObjectMeta: metadata}
			object.Spec.AnalysisAgentRef.Name = teammateTestOrdinaryAgent
			assign(&object.Spec, corev1alpha1.AgentReference{Name: name, Namespace: admissionTestNamespace})
			return object
		}
	}
	type agents = corev1alpha1.RepositoryMonitorAgents
	type reference = corev1alpha1.AgentReference
	type scanSpec = corev1alpha1.RepositoryScanSpec
	for name, producer := range map[string]struct {
		resource string
		naming   func(string) client.Object
	}{
		"monitor reviewer":    {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Reviewer })},
		"monitor triager":     {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Triager })},
		"monitor researcher":  {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Researcher })},
		"monitor planner":     {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Planner })},
		"monitor repairer":    {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Repairer })},
		"monitor implementer": {"repositorymonitors", monitor(func(a *agents) **reference { return &a.Implementer })},
		"scan analysis":       {"repositoryscans", scan(func(s *scanSpec, r reference) { s.AnalysisAgentRef = r })},
		"scan scout":          {"repositoryscans", scan(func(s *scanSpec, r reference) { s.ScoutAgentRef = &r })},
		"scan validation":     {"repositoryscans", scan(func(s *scanSpec, r reference) { s.ValidationAgentRef = &r })},
		"scan patch":          {"repositoryscans", scan(func(s *scanSpec, r reference) { s.PatchAgentRef = &r })},
		"gateway binding": {"gatewaybindings", func(name string) client.Object {
			object := &gatewayv1alpha1.GatewayBinding{ObjectMeta: metadata}
			object.Spec.AgentRef.Name = name
			return object
		}},
	} {
		t.Run(name, func(t *testing.T) {
			handle := func(object, previous client.Object) ctrladmission.Response {
				return validator.Handle(t.Context(), teammateRequest(t, trustedControllerUser, producer.resource, object, previous))
			}
			ordinary, dedicated := producer.naming(teammateTestOrdinaryAgent), producer.naming(teammateTestReader)
			require.True(t, handle(ordinary, nil).Allowed)
			require.True(t, handle(producer.naming("absent"), nil).Allowed)
			require.True(t, handle(dedicated, dedicated).Allowed, "an unchanged reference does not block other updates")
			for _, previous := range []client.Object{nil, ordinary} {
				response := handle(dedicated, previous)
				require.False(t, response.Allowed)
				require.Contains(t, response.Result.Message, "InUse")
			}
		})
	}
}

func TestOutboundPoliciesCannotMintDedicatedTokens(t *testing.T) {
	validator := &TeammateReferenceValidator{reader: teammateReferenceReader(t)}
	policy := func(subject, actor string) client.Object {
		source := func(name string) corev1alpha1.OutboundTokenSource {
			return corev1alpha1.OutboundTokenSource{
				Source:            corev1alpha1.OutboundTokenSourceServiceAccount,
				ServiceAccountRef: &corev1alpha1.OutboundServiceAccountReference{Name: name},
			}
		}
		acting := source(actor)
		return &corev1alpha1.OutboundAccessPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: admissionTestNamespace},
			Spec:       corev1alpha1.OutboundAccessPolicySpec{Direct: &corev1alpha1.DirectOutboundAccess{Subject: source(subject), Actor: &acting}},
		}
	}
	admits := func(object client.Object) bool {
		return validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "outboundaccesspolicies", object, nil)).Allowed
	}
	require.True(t, admits(policy("worker", "worker")))
	require.False(t, admits(policy(teammateTestReader, "worker")))
	require.False(t, admits(policy("worker", teammateTestReader)))
	require.True(t, admits(&corev1alpha1.OutboundAccessPolicy{}))
}

func TestProducerReferencesFailClosedWithoutAReader(t *testing.T) {
	binding := &gatewayv1alpha1.GatewayBinding{}
	binding.Spec.AgentRef.Name = teammateTestOrdinaryAgent
	response := (&TeammateReferenceValidator{}).Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "gatewaybindings", binding, nil))
	require.False(t, response.Allowed)
	require.Equal(t, int32(http.StatusInternalServerError), response.Result.Code)
}

func TestDedicatedServiceAccountCannotWriteOrkaResources(t *testing.T) {
	validator := &TeammateIdentityValidator{
		reader:      teammateReferenceReader(t),
		controllers: ExecutionModeConfig{ControllerUsernames: []string{trustedControllerUser}},
	}
	for username, allowed := range map[string]bool{
		teammateTestAccountUser: false,
		"system:serviceaccount:" + admissionTestNamespace + ":absent": false,
		"system:serviceaccount:" + admissionTestNamespace + ":worker": true,
		trustedControllerUser:       true,
		namespaceControllerUsername: true,
		teammateTestAdmin:           true,
	} {
		for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete} {
			request := teammateRequest(t, username, "tasks", newAdmissionTestTask(), nil)
			request.Operation = operation
			require.Equal(t, allowed, validator.Handle(t.Context(), request).Allowed, "%s by %s", operation, username)
		}
	}
	validator.reader = nil
	require.False(t, validator.Handle(t.Context(),
		teammateRequest(t, "system:serviceaccount:"+admissionTestNamespace+":worker", "tasks", newAdmissionTestTask(), nil)).Allowed)
}

type recordedWebhooks struct {
	crwebhook.Server
	paths []string
}

func (r *recordedWebhooks) Register(path string, _ http.Handler) {
	r.paths = append(r.paths, path)
}

func loadTeammateWebhooks(t *testing.T) map[string]admissionregistrationv1.ValidatingWebhook {
	t.Helper()
	documents, err := splitYAMLDocuments(filepath.Join("..", "..", "config", "orka-admission-webhooks", "validating_webhook.yaml"))
	require.NoError(t, err)
	require.Len(t, documents, 1)
	var configuration admissionregistrationv1.ValidatingWebhookConfiguration
	require.NoError(t, yaml.UnmarshalStrict(documents[0], &configuration))
	webhooks := map[string]admissionregistrationv1.ValidatingWebhook{}
	for _, webhook := range configuration.Webhooks {
		webhooks[*webhook.ClientConfig.Service.Path] = webhook
	}
	return webhooks
}

func TestTeammateWebhooksAreInstalledFailClosed(t *testing.T) {
	server := &recordedWebhooks{}
	RegisterTeammateWebhooks(server, teammateTestScheme(t), nil, nil, TeammateAdmissionConfig{})
	require.Len(t, server.paths, 4)
	webhooks := loadTeammateWebhooks(t)
	for _, path := range server.paths {
		require.Contains(t, webhooks, path)
		require.Equal(t, admissionregistrationv1.Fail, *webhooks[path].FailurePolicy)
	}
	require.Equal(t, []string{"teammates", "teammates/status"}, webhooks[TeammateWebhookPath].Rules[0].Resources)
}

func compileWebhookRouting(t *testing.T, webhook admissionregistrationv1.ValidatingWebhook) admissionPolicyEvaluator {
	t.Helper()
	compiler, err := admissioncel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	require.NoError(t, err)
	options := admissioncel.OptionalVariableDeclarations{HasAuthorizer: true}
	conditions := make([]admissioncel.ExpressionAccessor, 0, len(webhook.MatchConditions))
	for _, condition := range webhook.MatchConditions {
		conditions = append(conditions, (*matchconditions.MatchCondition)(&condition))
	}
	evaluator := admissionPolicyEvaluator{
		compiler:   compiler,
		conditions: compiler.CompileCondition(conditions, options, environment.NewExpressions),
		validations: compiler.CompileCondition([]admissioncel.ExpressionAccessor{
			&validating.ValidationCondition{Expression: "false"},
		}, options, environment.NewExpressions),
		authorizer: fixedAuthorizer(false),
	}
	require.Empty(t, evaluator.conditions.CompilationErrors())
	return evaluator
}

func TestTeammateDedicationWebhookRoutesOnlyMarkedObjects(t *testing.T) {
	routing := compileWebhookRouting(t, loadTeammateWebhooks(t)[TeammateDedicationWebhookPath])
	account := func(annotations map[string]any) *unstructured.Unstructured {
		metadata := map[string]any{"name": teammateTestReader, "namespace": admissionTestNamespace}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": serviceAccountKind, "metadata": metadata,
		}}
	}
	routed := func(operation apiserveradmission.Operation, object, previous *unstructured.Unstructured) bool {
		return !routing.admits(t, saKind, saResource, teammateTestReader, operation, untrustedUsername, "", object, previous)
	}
	ordinary, marked := account(nil), account(map[string]any{TeammateOnlyAnnotation: teammateOnlyValue})
	require.False(t, routed(apiserveradmission.Create, ordinary, nil))
	require.False(t, routed(apiserveradmission.Update, ordinary, account(map[string]any{"example.org/note": "x"})))
	require.True(t, routed(apiserveradmission.Create, marked, nil))
	require.True(t, routed(apiserveradmission.Update, marked, ordinary))
	require.True(t, routed(apiserveradmission.Update, ordinary, marked))
}

func TestTeammateIdentityWebhookRoutesUntrustedServiceAccounts(t *testing.T) {
	routing := compileWebhookRouting(t, loadTeammateWebhooks(t)[TeammateIdentityWebhookPath])
	for username, routed := range map[string]bool{
		teammateTestAccountUser:         true,
		trustedWorkerUser:               true,
		teammateTestAdmin:               false,
		trustedControllerUser:           false,
		genericGarbageCollectorUsername: false,
		namespaceControllerUsername:     false,
	} {
		require.Equal(t, routed, !routing.allows(t, apiserveradmission.Delete, username, "", nil, gatewayPolicyTask()), username)
	}
}

package teammate

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	eligibilityTestNamespace = "team"
	eligibilityTestAgent     = "reader"
	eligibilityTestCharter   = "Watch the project and report failures.\n"
)

type eligibilityFixture struct {
	teammate  *corev1alpha1.Teammate
	agent     *corev1alpha1.Agent
	account   *corev1.ServiceAccount
	charter   *corev1.ConfigMap
	monitor   *corev1alpha1.RepositoryMonitor
	tool      *corev1alpha1.Tool
	extra     []client.Object
	functions interceptor.Funcs
	review    EligibilityAccessReview
	request   EligibilityRequest
}

func eligibilityTestMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: eligibilityTestNamespace, Name: name, UID: types.UID(name + "-uid"), Generation: 1}
}

func eligibilityTestReview(
	_ context.Context, spec authorizationv1.SubjectAccessReviewSpec,
) (authorizationv1.SubjectAccessReviewStatus, error) {
	attributes := spec.ResourceAttributes
	read := attributes.Resource == "repositorymonitors" && (attributes.Verb == "get" || attributes.Verb == "list")
	return authorizationv1.SubjectAccessReviewStatus{Allowed: read}, nil
}

func newEligibilityFixture(stage EligibilityStage) *eligibilityFixture {
	automount := false
	f := &eligibilityFixture{
		teammate: &corev1alpha1.Teammate{ObjectMeta: eligibilityTestMeta("installation")},
		agent: &corev1alpha1.Agent{ObjectMeta: eligibilityTestMeta(eligibilityTestAgent), Spec: corev1alpha1.AgentSpec{
			Runtime: &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude},
		}},
		account: &corev1.ServiceAccount{ObjectMeta: eligibilityTestMeta("account"), AutomountServiceAccountToken: &automount},
		charter: &corev1.ConfigMap{ObjectMeta: eligibilityTestMeta("charter"), Data: map[string]string{"charter.md": eligibilityTestCharter}},
		monitor: &corev1alpha1.RepositoryMonitor{ObjectMeta: eligibilityTestMeta("project")},
		tool: &corev1alpha1.Tool{ObjectMeta: eligibilityTestMeta("cluster-status"), Spec: corev1alpha1.ToolSpec{
			BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead,
			HTTP:              &corev1alpha1.HTTPExecution{URL: "https://status.example.org"},
		}},
		review: eligibilityTestReview,
	}
	mark := map[string]string{eligibilityDedicationAnnotation: eligibilityDedicationValue}
	f.agent.Annotations, f.account.Annotations = mark, mark
	spec := &f.teammate.Spec
	spec.Owner.Issuer, spec.Owner.Subject = "https://login.example.org", "4127"
	spec.AgentRef.Name, spec.ServiceAccountName = f.agent.Name, f.account.Name
	spec.Charter.ConfigMapRef.Name, spec.Charter.ConfigMapRef.Key = f.charter.Name, "charter.md"
	spec.Charter.Digest = agentcontext.Digest(eligibilityTestCharter)
	spec.Purview.Monitors, spec.Purview.Tools = []string{f.monitor.Name}, []string{f.tool.Name}
	f.request = EligibilityRequest{Stage: stage, Teammate: f.teammate}
	if stage != EligibilityStageAcquire {
		f.request.Claim = storagev1.TeammateClaim{
			UID: string(f.teammate.UID), AgentUID: string(f.agent.UID), ServiceAccountUID: string(f.account.UID),
			State: eligibilityClaimPending, Generation: 1,
		}
	}
	if stage == EligibilityStageTurn {
		f.request.Claim.State = eligibilityClaimHeld
	}
	return f
}

func (f *eligibilityFixture) check(t *testing.T) (*Eligibility, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, gatewayv1alpha1.AddToScheme(scheme))
	objects := append([]client.Object{f.teammate, f.agent, f.account, f.charter, f.monitor, f.tool}, f.extra...)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(f.functions).Build()
	checker := &EligibilityChecker{
		Reader: reader, ReviewAccess: f.review,
		BuiltInTool: func(name string) bool { return name == "web_search" },
	}
	return checker.Check(t.Context(), f.request)
}

func eligibilityTestTask(name string) *corev1alpha1.Task {
	return &corev1alpha1.Task{ObjectMeta: eligibilityTestMeta(name), Spec: corev1alpha1.TaskSpec{
		Type: corev1alpha1.TaskTypeAgent, AgentRef: &corev1alpha1.AgentReference{Name: eligibilityTestAgent},
	}}
}

func eligibilityTestTurnTask(f *eligibilityFixture) *corev1alpha1.Task {
	controller := true
	task := eligibilityTestTask("turn")
	task.Labels = map[string]string{eligibilityTeammateLabel: f.teammate.Name}
	task.Annotations = map[string]string{eligibilityEntryAnnotation: "entry"}
	task.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: eligibilityTeammateKind,
		Name: f.teammate.Name, UID: f.teammate.UID, Controller: &controller,
	}}
	return task
}

func TestEligibilityAcceptsDedicatedResourcesAtEveryStage(t *testing.T) {
	for _, stage := range []EligibilityStage{EligibilityStageAcquire, EligibilityStageActivate, EligibilityStageTurn} {
		t.Run(string(stage), func(t *testing.T) {
			f := newEligibilityFixture(stage)
			result, err := f.check(t)
			require.NoError(t, err)
			require.Equal(t, string(f.agent.UID), result.Agent.UID)
			require.Equal(t, string(f.account.UID), result.ServiceAccount.UID)
			require.Equal(t, eligibilityTestCharter, result.Charter)
			require.Equal(t, f.teammate.Spec.Charter.Digest, result.CharterDigest)
			require.Len(t, result.Monitors, 1)
			require.Len(t, result.Tools, 1)
		})
	}
}

func TestEligibilityRejectsInvalidEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		stage  EligibilityStage
		change func(*eligibilityFixture)
		want   EligibilityReason
	}{
		{"ordinary Agent", EligibilityStageAcquire, func(f *eligibilityFixture) { f.agent.Annotations = nil }, EligibilityReasonInUse},
		{"ordinary account", EligibilityStageTurn, func(f *eligibilityFixture) { f.account.Annotations = nil }, EligibilityReasonInUse},
		{"missing Agent", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Spec.AgentRef.Name = "absent" }, EligibilityReasonReferenceNotFound},
		{"replaced Teammate", EligibilityStageAcquire, func(f *eligibilityFixture) {
			f.request.Teammate = f.teammate.DeepCopy()
			f.request.Teammate.UID = "previous"
		}, EligibilityReasonIdentityChanged},
		{"replaced Agent in status", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Status.AgentUID = "previous" }, EligibilityReasonIdentityChanged},
		{"replaced account in claim", EligibilityStageTurn, func(f *eligibilityFixture) { f.request.Claim.ServiceAccountUID = "previous" }, EligibilityReasonIdentityChanged},
		{"terminating Agent", EligibilityStageTurn, func(f *eligibilityFixture) {
			now := metav1.Now()
			f.agent.DeletionTimestamp, f.agent.Finalizers = &now, []string{"example.org/hold"}
		}, EligibilityReasonTerminating},
		{"pending turn claim", EligibilityStageTurn, func(f *eligibilityFixture) { f.request.Claim.State = eligibilityClaimPending }, EligibilityReasonClaimMismatch},
		{"another claimant", EligibilityStageActivate, func(f *eligibilityFixture) { f.request.Claim.UID = "other" }, EligibilityReasonClaimMismatch},
		{"missing claim generation", EligibilityStageActivate, func(f *eligibilityFixture) { f.request.Claim.Generation = 0 }, EligibilityReasonClaimMismatch},
		{"retiring claim", EligibilityStageAcquire, func(f *eligibilityFixture) { f.request.Claim.State = eligibilityClaimRetiring }, EligibilityReasonClaimMismatch},
		{"unknown stage", "Other", func(*eligibilityFixture) {}, EligibilityReasonEvidenceUnavailable},
		{"changed charter", EligibilityStageTurn, func(f *eligibilityFixture) { f.charter.Data["charter.md"] = "changed" }, EligibilityReasonCharterMismatch},
		{"missing charter digest", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Spec.Charter.Digest = "" }, EligibilityReasonCharterMismatch},
		{"missing charter key", EligibilityStageAcquire, func(f *eligibilityFixture) { f.charter.Data = nil }, EligibilityReasonReferenceNotFound},
		{"missing monitor", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Spec.Purview.Monitors = []string{"absent"} }, EligibilityReasonReferenceNotFound},
		{"duplicate monitor", EligibilityStageAcquire, func(f *eligibilityFixture) {
			f.teammate.Spec.Purview.Monitors = []string{f.monitor.Name, f.monitor.Name}
		}, EligibilityReasonPurviewInvalid},
		{"write Tool", EligibilityStageTurn, func(f *eligibilityFixture) {
			f.tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassWrite
		}, EligibilityReasonPurviewInvalid},
		{"unclassified Tool", EligibilityStageTurn, func(f *eligibilityFixture) { f.tool.Spec.BrokeredToolClass = "" }, EligibilityReasonPurviewInvalid},
		{"built-in tool name", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Spec.Purview.Tools = []string{"web_search"} }, EligibilityReasonPurviewInvalid},
		{"native tool name", EligibilityStageAcquire, func(f *eligibilityFixture) { f.teammate.Spec.Purview.Tools = []string{"bash"} }, EligibilityReasonPurviewInvalid},
		{"no runtime", EligibilityStageAcquire, func(f *eligibilityFixture) { f.agent.Spec.Runtime = nil }, EligibilityReasonRuntimeIncompatible},
		{"Codex runtime", EligibilityStageAcquire, func(f *eligibilityFixture) { f.agent.Spec.Runtime.Type = corev1alpha1.AgentRuntimeCodex }, EligibilityReasonRuntimeIncompatible},
		{"automounted token", EligibilityStageAcquire, func(f *eligibilityFixture) { f.account.AutomountServiceAccountToken = nil }, EligibilityReasonPermissionsInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newEligibilityFixture(test.stage)
			test.change(f)
			result, err := f.check(t)
			require.Nil(t, result)
			require.Equal(t, test.want, EligibilityReasonOf(err), "%v", err)
		})
	}
}

func TestEligibilityRejectsEveryProducer(t *testing.T) {
	ref := corev1alpha1.AgentReference{Name: eligibilityTestAgent}
	other := corev1alpha1.AgentReference{Name: "other"}
	suspended := true
	monitor := func(agents corev1alpha1.RepositoryMonitorAgents) client.Object {
		return &corev1alpha1.RepositoryMonitor{ObjectMeta: eligibilityTestMeta("producer"),
			Spec: corev1alpha1.RepositoryMonitorSpec{Agents: agents, Suspend: &suspended}}
	}
	scan := func(spec corev1alpha1.RepositoryScanSpec) client.Object {
		spec.Suspend = &suspended
		return &corev1alpha1.RepositoryScan{ObjectMeta: eligibilityTestMeta("producer"), Spec: spec}
	}
	policy := func(direct corev1alpha1.DirectOutboundAccess) client.Object {
		return &corev1alpha1.OutboundAccessPolicy{ObjectMeta: eligibilityTestMeta("producer"),
			Spec: corev1alpha1.OutboundAccessPolicySpec{Direct: &direct}}
	}
	token := corev1alpha1.OutboundTokenSource{
		Source:            corev1alpha1.OutboundTokenSourceServiceAccount,
		ServiceAccountRef: &corev1alpha1.OutboundServiceAccountReference{Name: "account"},
	}
	scheduled := eligibilityTestTask("producer")
	scheduled.Spec.Schedule, scheduled.Spec.Suspend = "0 * * * *", &suspended
	scheduled.Status.Phase = corev1alpha1.TaskPhaseScheduled
	explicit := eligibilityTestTask("producer")
	explicit.Spec.AgentRef.Namespace = eligibilityTestNamespace
	parked := eligibilityTestTask("producer")
	parked.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	parked.Status.Wait = &corev1alpha1.TaskWaitStatus{State: corev1alpha1.TaskWaitStateWaiting}
	delegating := &corev1alpha1.Agent{ObjectMeta: eligibilityTestMeta("producer"), Spec: corev1alpha1.AgentSpec{
		Coordination: &corev1alpha1.CoordinationConfig{AllowedAgents: []corev1alpha1.AllowedAgent{{Name: ref.Name, Namespace: "elsewhere"}}},
	}}
	binding := &gatewayv1alpha1.GatewayBinding{ObjectMeta: eligibilityTestMeta("producer"),
		Spec: gatewayv1alpha1.GatewayBindingSpec{AgentRef: gatewayv1alpha1.GatewayBindingReference{Name: ref.Name}}}

	for name, producer := range map[string]client.Object{
		"nonterminal Task":     eligibilityTestTask("producer"),
		"explicit namespace":   explicit,
		"suspended schedule":   scheduled,
		"parked Task":          parked,
		"monitor reviewer":     monitor(corev1alpha1.RepositoryMonitorAgents{Reviewer: &ref}),
		"monitor triager":      monitor(corev1alpha1.RepositoryMonitorAgents{Triager: &ref}),
		"monitor researcher":   monitor(corev1alpha1.RepositoryMonitorAgents{Researcher: &ref}),
		"monitor planner":      monitor(corev1alpha1.RepositoryMonitorAgents{Planner: &ref}),
		"monitor repairer":     monitor(corev1alpha1.RepositoryMonitorAgents{Repairer: &ref}),
		"monitor implementer":  monitor(corev1alpha1.RepositoryMonitorAgents{Implementer: &ref}),
		"scan analysis":        scan(corev1alpha1.RepositoryScanSpec{AnalysisAgentRef: ref}),
		"scan scout":           scan(corev1alpha1.RepositoryScanSpec{AnalysisAgentRef: other, ScoutAgentRef: &ref}),
		"scan validation":      scan(corev1alpha1.RepositoryScanSpec{AnalysisAgentRef: other, ValidationAgentRef: &ref}),
		"scan patch":           scan(corev1alpha1.RepositoryScanSpec{AnalysisAgentRef: other, PatchAgentRef: &ref}),
		"Gateway binding":      binding,
		"delegating Agent":     delegating,
		"token policy subject": policy(corev1alpha1.DirectOutboundAccess{Subject: token}),
		"token policy actor":   policy(corev1alpha1.DirectOutboundAccess{Actor: &token}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, stage := range []EligibilityStage{EligibilityStageAcquire, EligibilityStageActivate, EligibilityStageTurn} {
				f := newEligibilityFixture(stage)
				f.extra = []client.Object{producer.DeepCopyObject().(client.Object)}
				_, err := f.check(t)
				require.Equal(t, EligibilityReasonInUse, EligibilityReasonOf(err), "%s: %v", stage, err)
			}
		})
	}
}

func TestEligibilityIgnoresReferencesThatCannotDispatch(t *testing.T) {
	terminal := eligibilityTestTask("terminal")
	terminal.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	elsewhere := eligibilityTestTask("elsewhere")
	elsewhere.Spec.AgentRef.Namespace = "elsewhere"
	unrelated := eligibilityTestTask("unrelated")
	unrelated.Spec.AgentRef.Name = "other"
	f := newEligibilityFixture(EligibilityStageAcquire)
	f.extra = []client.Object{terminal, elsewhere, unrelated}
	_, err := f.check(t)
	require.NoError(t, err)
}

func TestEligibilityTurnTaskProvenance(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*eligibilityFixture, *corev1alpha1.Task)
		want   EligibilityReason
	}{
		{"expected Task", func(*eligibilityFixture, *corev1alpha1.Task) {}, ""},
		{"awaiting binding", func(f *eligibilityFixture, _ *corev1alpha1.Task) { f.request.Turn.TaskUID = "" }, ""},
		{"no current turn", func(f *eligibilityFixture, _ *corev1alpha1.Task) { f.request.Turn = nil }, EligibilityReasonTurnOutstanding},
		{"replacement Task", func(f *eligibilityFixture, _ *corev1alpha1.Task) { f.request.Turn.TaskUID = "previous" }, EligibilityReasonTurnOutstanding},
		{"another entry", func(_ *eligibilityFixture, task *corev1alpha1.Task) {
			task.Annotations[eligibilityEntryAnnotation] = "other"
		}, EligibilityReasonTurnOutstanding},
		{"another active entry", func(f *eligibilityFixture, _ *corev1alpha1.Task) { f.request.Claim.ActiveEntryID = "other" }, EligibilityReasonClaimMismatch},
		{"label without owner", func(_ *eligibilityFixture, task *corev1alpha1.Task) { task.OwnerReferences = nil }, EligibilityReasonInUse},
		{"previous Teammate", func(_ *eligibilityFixture, task *corev1alpha1.Task) { task.OwnerReferences[0].UID = "previous" }, EligibilityReasonInUse},
		{"foreign owner group", func(_ *eligibilityFixture, task *corev1alpha1.Task) {
			task.OwnerReferences[0].APIVersion = "example.org/v1"
		}, EligibilityReasonInUse},
		{"ordinary Session", func(_ *eligibilityFixture, task *corev1alpha1.Task) {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "ordinary"}
		}, EligibilityReasonInUse},
		{"bound to replaced Agent", func(_ *eligibilityFixture, task *corev1alpha1.Task) {
			task.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{
				Backend: corev1alpha1.AgentExecutionBackendRuntimePool, SchemaVersion: 1, ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2,
				Agent: &corev1alpha1.AgentExecutionAgentRef{UID: "previous"},
			}
		}, EligibilityReasonIdentityChanged},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newEligibilityFixture(EligibilityStageTurn)
			task := eligibilityTestTurnTask(f)
			f.request.Turn = &storagev1.TeammateTurn{EntryID: "entry", TaskName: task.Name, TaskUID: string(task.UID)}
			test.change(f, task)
			f.extra = []client.Object{task}
			_, err := f.check(t)
			require.Equal(t, test.want, EligibilityReasonOf(err), "%v", err)
		})
	}
}

func TestEligibilityFailsClosedOnIncompleteReads(t *testing.T) {
	unavailable := errors.New("API unavailable")
	for name, list := range map[string]client.ObjectList{
		"Tasks": &corev1alpha1.TaskList{}, "monitors": &corev1alpha1.RepositoryMonitorList{},
		"scans": &corev1alpha1.RepositoryScanList{}, "bindings": &gatewayv1alpha1.GatewayBindingList{},
		"Agents": &corev1alpha1.AgentList{}, "policies": &corev1alpha1.OutboundAccessPolicyList{},
	} {
		for _, partial := range []bool{false, true} {
			f := newEligibilityFixture(EligibilityStageActivate)
			f.functions.List = func(ctx context.Context, reader client.WithWatch, target client.ObjectList, options ...client.ListOption) error {
				if reflect.TypeOf(target) != reflect.TypeOf(list) {
					return reader.List(ctx, target, options...)
				}
				if !partial {
					return unavailable
				}
				target.SetContinue("next")
				return nil
			}
			_, err := f.check(t)
			require.Equal(t, EligibilityReasonEvidenceUnavailable, EligibilityReasonOf(err), "%s partial=%t", name, partial)
			if !partial {
				require.ErrorIs(t, err, unavailable)
			}
		}
	}
}

func TestEligibilityDetectsReplacementDuringCheck(t *testing.T) {
	f := newEligibilityFixture(EligibilityStageActivate)
	reads := 0
	f.functions.Get = func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
		if err := reader.Get(ctx, key, object, options...); err != nil {
			return err
		}
		if agent, ok := object.(*corev1alpha1.Agent); ok {
			if reads++; reads > 1 {
				agent.UID = "replacement"
			}
		}
		return nil
	}
	_, err := f.check(t)
	require.Equal(t, EligibilityReasonIdentityChanged, EligibilityReasonOf(err))
	require.Equal(t, 2, reads)
}

func TestEligibilityPermissionReviews(t *testing.T) {
	for _, test := range []struct {
		name   string
		review EligibilityAccessReview
		want   EligibilityReason
	}{
		{"missing reviewer", nil, EligibilityReasonEvidenceUnavailable},
		{"denied read", func(context.Context, authorizationv1.SubjectAccessReviewSpec) (authorizationv1.SubjectAccessReviewStatus, error) {
			return authorizationv1.SubjectAccessReviewStatus{}, nil
		}, EligibilityReasonPermissionsInvalid},
		{"broad access", func(context.Context, authorizationv1.SubjectAccessReviewSpec) (authorizationv1.SubjectAccessReviewStatus, error) {
			return authorizationv1.SubjectAccessReviewStatus{Allowed: true}, nil
		}, EligibilityReasonPermissionsInvalid},
		{"incomplete evaluation", func(context.Context, authorizationv1.SubjectAccessReviewSpec) (authorizationv1.SubjectAccessReviewStatus, error) {
			return authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "missing role"}, nil
		}, EligibilityReasonEvidenceUnavailable},
		{"failed review", func(context.Context, authorizationv1.SubjectAccessReviewSpec) (authorizationv1.SubjectAccessReviewStatus, error) {
			return authorizationv1.SubjectAccessReviewStatus{}, errors.New("unavailable")
		}, EligibilityReasonEvidenceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newEligibilityFixture(EligibilityStageTurn)
			f.review = test.review
			_, err := f.check(t)
			require.Equal(t, test.want, EligibilityReasonOf(err), "%v", err)
		})
	}

	f := newEligibilityFixture(EligibilityStageTurn)
	f.review = func(ctx context.Context, spec authorizationv1.SubjectAccessReviewSpec) (authorizationv1.SubjectAccessReviewStatus, error) {
		require.Equal(t, "system:serviceaccount:team:account", spec.User)
		require.Equal(t, string(f.account.UID), spec.UID)
		require.Contains(t, spec.Groups, "system:serviceaccounts:team")
		require.Equal(t, eligibilityTestNamespace, spec.ResourceAttributes.Namespace)
		return eligibilityTestReview(ctx, spec)
	}
	_, err := f.check(t)
	require.NoError(t, err)
}

func TestEligibilityAppliesAgentCeiling(t *testing.T) {
	f := newEligibilityFixture(EligibilityStageTurn)
	f.agent.Spec.Runtime.Ceiling = &corev1alpha1.AgentRuntimeCeiling{AllowedTools: []string{"Read"}}
	result, err := f.check(t)
	require.NoError(t, err)
	require.Empty(t, result.Tools)
}

func TestEligibilityRegisteredRuntimePolicy(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*corev1alpha1.AgentRuntimeCapabilitiesSpec)
		want   EligibilityReason
	}{
		{"shell-free read policy", func(*corev1alpha1.AgentRuntimeCapabilitiesSpec) {}, ""},
		{"denied extra tool", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) {
			c.MCPPolicy.AllowedTools = append(c.MCPPolicy.AllowedTools, "web_search")
			c.MCPPolicy.DisallowedTools = []string{"web_search"}
		}, ""},
		{"shell allowed", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) { c.MCPPolicy.AllowBash = true }, EligibilityReasonRuntimeIncompatible},
		{"Codex provider", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) { c.Profile.ProviderKind = "codex" }, EligibilityReasonRuntimeIncompatible},
		{"write intent", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) {
			c.Profile.WorkspaceIntent = corev1alpha1.WorkspaceIntentWrite
		}, EligibilityReasonRuntimeIncompatible},
		{"extra tool", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) {
			c.MCPPolicy.AllowedTools = append(c.MCPPolicy.AllowedTools, "web_search")
		}, EligibilityReasonRuntimeIncompatible},
		{"missing policy", func(c *corev1alpha1.AgentRuntimeCapabilitiesSpec) { c.MCPPolicy = nil }, EligibilityReasonRuntimeIncompatible},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newEligibilityFixture(EligibilityStageTurn)
			contract := corev1alpha1.AgentRuntimeContractHarnessV2
			capabilities := &corev1alpha1.AgentRuntimeCapabilitiesSpec{
				Profile: &corev1alpha1.AgentRuntimeProfileSpec{
					ProviderKind: "agentkit", Model: "model", WorkspaceIntent: corev1alpha1.WorkspaceIntentRead,
				},
				MCPPolicy: &corev1alpha1.AgentRuntimeMCPPolicySpec{
					AllowedTools: []string{"Read", f.tool.Name, eligibilityTeammateReadTool}, DisallowedTools: []string{},
				},
				WorkspaceGovernance: &corev1alpha1.AgentRuntimeWorkspaceGovernanceCapabilities{
					Mode:                     corev1alpha1.AgentRuntimeWorkspaceGovernanceStrict,
					OrkaOwnedWorkspaceDeltas: true, PromptScopedBrokerAuthorization: true, NoDirectSCMPublication: true,
					OrkaOwnedCleanRoomPublication: true, ExactInstanceFencing: true, DuplicateSafeMutations: true,
					CancellationSettlement: true,
				},
			}
			test.change(capabilities)
			f.agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{RuntimeRef: &corev1alpha1.AgentRuntimeReference{Name: "external"}}
			f.extra = []client.Object{&corev1alpha1.AgentRuntime{
				ObjectMeta: eligibilityTestMeta("external"),
				Spec:       corev1alpha1.AgentRuntimeRegistrySpec{ContractVersion: &contract, Capabilities: capabilities},
			}}
			result, err := f.check(t)
			require.Equal(t, test.want, EligibilityReasonOf(err), "%v", err)
			if test.want == "" {
				require.Len(t, result.Tools, 1)
			}
		})
	}
}

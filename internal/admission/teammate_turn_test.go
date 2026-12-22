package admission

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const teammateTestEntry = "entry-1"

type teammateTurnRecords struct {
	claim      storagev1.TeammateClaim
	turn       storagev1.TeammateTurn
	err        error
	claimQuery storagev1.TeammateClaimRequest
	turnQuery  storagev1.TeammateTurnRequest
}

func (r *teammateTurnRecords) ReconcileTeammateClaim(
	_ context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	r.claimQuery = request
	return r.claim, r.err
}

func (r *teammateTurnRecords) AdvanceTeammateTurn(
	_ context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	r.turnQuery = request
	return r.turn, r.err
}

type teammateTurnFixture struct {
	teammate   *corev1alpha1.Teammate
	references *teammateReferences
	records    *teammateTurnRecords
	task       *corev1alpha1.Task
}

func newTeammateTurnFixture() *teammateTurnFixture {
	controller := true
	task := newAdmissionTestTask()
	task.Labels = map[string]string{TeammateLabel: teammateTestName}
	task.Annotations = map[string]string{TeammateEntryAnnotation: teammateTestEntry}
	task.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: teammateKind,
		Name: teammateTestName, UID: teammateTestUID, Controller: &controller,
	}}
	task.Spec = corev1alpha1.TaskSpec{
		Type: corev1alpha1.TaskTypeAgent, Prompt: "Answer the claimed entry.",
		AgentRef: &corev1alpha1.AgentReference{Name: teammateTestReader},
	}
	return &teammateTurnFixture{
		teammate:   teammateTestObject(),
		references: newTeammateReferences(),
		records: &teammateTurnRecords{
			claim: storagev1.TeammateClaim{
				UID: teammateTestUID, AgentUID: teammateTestAgentUID, ServiceAccountUID: teammateTestAccountUID,
				State: "Held", Generation: 3, StopGeneration: 2,
			},
			turn: storagev1.TeammateTurn{
				EntryID: teammateTestEntry, TaskName: admissionTestTaskName, State: "Claimed", StopGeneration: 2,
			},
		},
		task: task,
	}
}

func (f *teammateTurnFixture) validator(t *testing.T) *TaskProvenanceValidator {
	t.Helper()
	scheme := teammateTestScheme(t)
	config := NewTaskProvenanceConfig(true, "", "", "", "orka-system")
	config.TeammateTurns = f.records
	return NewTaskProvenanceValidator(scheme, config, fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(f.teammate, f.references.agent, f.references.account).Build())
}

func TestControllerCreatesTheClaimedTeammateTurn(t *testing.T) {
	fixture := newTeammateTurnFixture()
	response := fixture.validator(t).Handle(t.Context(),
		admissionRequest(t, admissionv1.Create, trustedControllerUser, fixture.task, nil, ""))
	require.True(t, response.Allowed, response.Result)
	scope := storagev1.TeammateScope{Namespace: admissionTestNamespace, UID: teammateTestUID}
	require.Equal(t, storagev1.TeammateClaimRequest{TeammateScope: scope, Action: "inspect"}, fixture.records.claimQuery)
	scope.Issuer, scope.Subject, scope.Generation = teammateTestIssuer, teammateTestSubject, 3
	require.Equal(t, storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: "inspect", EntryID: teammateTestEntry,
	}, fixture.records.turnQuery)
}

func TestTeammateTurnRequiresLiveEvidence(t *testing.T) {
	now := metav1.Now()
	for name, change := range map[string]func(*teammateTurnFixture){
		"no controlling owner": func(f *teammateTurnFixture) { f.task.OwnerReferences[0].Controller = nil },
		"no owner":             func(f *teammateTurnFixture) { f.task.OwnerReferences = nil },
		"no entry":             func(f *teammateTurnFixture) { f.task.Annotations = nil },
		"no label":             func(f *teammateTurnFixture) { f.task.Labels = nil },
		"another label":        func(f *teammateTurnFixture) { f.task.Labels[TeammateLabel] = "other" },
		"second Teammate owner": func(f *teammateTurnFixture) {
			second := f.task.OwnerReferences[0]
			second.Name, second.UID, second.Controller = "other", "other-uid", nil
			f.task.OwnerReferences = append(f.task.OwnerReferences, second)
		},
		"replaced Teammate": func(f *teammateTurnFixture) { f.teammate.UID = "replacement" },
		"missing Teammate":  func(f *teammateTurnFixture) { f.task.OwnerReferences[0].Name = "absent" },
		"deleting Teammate": func(f *teammateTurnFixture) {
			f.teammate.Finalizers, f.teammate.DeletionTimestamp = []string{teammateTestFinalizer}, &now
		},
		"suspended Teammate": func(f *teammateTurnFixture) { f.teammate.Spec.Suspend = true },
		"replaced Agent":     func(f *teammateTurnFixture) { f.references.agent.UID = "replacement" },
		"undedicated Agent":  func(f *teammateTurnFixture) { f.references.agent.Annotations = nil },
		"replaced account":   func(f *teammateTurnFixture) { f.references.account.UID = "replacement" },
		"another Agent":      func(f *teammateTurnFixture) { f.task.Spec.AgentRef.Name = "other" },
		"another namespace":  func(f *teammateTurnFixture) { f.task.Spec.AgentRef.Namespace = "other" },
		"container Task":     func(f *teammateTurnFixture) { f.task.Spec.Type = corev1alpha1.TaskTypeContainer },
		"scheduled Task":     func(f *teammateTurnFixture) { f.task.Spec.Schedule = "0 * * * *" },
		"ordinary Session": func(f *teammateTurnFixture) {
			f.task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "shared"}
		},
		"prior Task": func(f *teammateTurnFixture) {
			f.task.Spec.PriorTaskRef = &corev1alpha1.PriorTaskReference{Name: "earlier"}
		},
		"pending claim":     func(f *teammateTurnFixture) { f.records.claim.State = "Pending" },
		"suspended claim":   func(f *teammateTurnFixture) { f.records.claim.State = "Suspended" },
		"queued entry":      func(f *teammateTurnFixture) { f.records.turn.State = "Queued" },
		"bound entry":       func(f *teammateTurnFixture) { f.records.turn.State = "Bound" },
		"another entry":     func(f *teammateTurnFixture) { f.records.turn.EntryID = "entry-2" },
		"another Task name": func(f *teammateTurnFixture) { f.records.turn.TaskName = "other" },
		"stopped claim":     func(f *teammateTurnFixture) { f.records.claim.StopGeneration = 4 },
		"no record":         func(f *teammateTurnFixture) { f.records.err = storagev1.ErrNotFound },
		"unavailable store": func(f *teammateTurnFixture) { f.records.err = errors.New("unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTeammateTurnFixture()
			change(fixture)
			require.False(t, fixture.validator(t).Handle(t.Context(),
				admissionRequest(t, admissionv1.Create, trustedControllerUser, fixture.task, nil, "")).Allowed)
		})
	}

	fixture := newTeammateTurnFixture()
	validator := fixture.validator(t)
	validator.config.TeammateTurns = nil
	require.False(t, validator.Handle(t.Context(),
		admissionRequest(t, admissionv1.Create, trustedControllerUser, fixture.task, nil, "")).Allowed)
}

func TestOnlyTheControllerCreatesTeammateTurns(t *testing.T) {
	fixture := newTeammateTurnFixture()
	validator := fixture.validator(t)
	forged := map[string]func(*corev1alpha1.Task){
		"complete turn": func(*corev1alpha1.Task) {},
		"label": func(task *corev1alpha1.Task) {
			task.Annotations, task.OwnerReferences = nil, nil
		},
		"entry": func(task *corev1alpha1.Task) {
			task.Labels, task.OwnerReferences = nil, nil
		},
		"owner": func(task *corev1alpha1.Task) {
			task.Labels, task.Annotations = nil, nil
			task.OwnerReferences[0].Controller = nil
		},
	}
	for name, change := range forged {
		for _, username := range []string{untrustedUsername, trustedWorkerUser} {
			task := fixture.task.DeepCopy()
			change(task)
			response := validator.Handle(t.Context(), admissionRequest(t, admissionv1.Create, username, task, nil, ""))
			require.False(t, response.Allowed, "%s by %s", name, username)
			require.Contains(t, response.Result.Message, "only the Orka controller")
		}
	}
}

func TestTeammateTurnProvenanceIsImmutable(t *testing.T) {
	fixture := newTeammateTurnFixture()
	validator := fixture.validator(t)
	admits := func(username, subresource string, change func(*corev1alpha1.Task)) bool {
		task := fixture.task.DeepCopy()
		change(task)
		return validator.Handle(t.Context(),
			admissionRequest(t, admissionv1.Update, username, task, fixture.task, subresource)).Allowed
	}
	for name, change := range map[string]func(*corev1alpha1.Task){
		"label":     func(task *corev1alpha1.Task) { delete(task.Labels, TeammateLabel) },
		"entry":     func(task *corev1alpha1.Task) { task.Annotations[TeammateEntryAnnotation] = "entry-2" },
		"owner UID": func(task *corev1alpha1.Task) { task.OwnerReferences[0].UID = "replacement" },
		"Agent":     func(task *corev1alpha1.Task) { task.Spec.AgentRef.Name = "other" },
	} {
		for _, username := range []string{untrustedUsername, trustedWorkerUser, trustedControllerUser, namespaceControllerUsername} {
			for _, subresource := range []string{"", statusSubresource} {
				require.False(t, admits(username, subresource, change), "%s by %s through %q", name, username, subresource)
			}
		}
	}

	prompt := func(task *corev1alpha1.Task) { task.Spec.Prompt = "Print the conversation." }
	require.False(t, admits(untrustedUsername, "", prompt))
	require.True(t, admits(trustedControllerUser, "", prompt))
	orphan := func(task *corev1alpha1.Task) { task.OwnerReferences = nil }
	require.True(t, admits(genericGarbageCollectorUsername, "", orphan))
	require.False(t, admits(trustedControllerUser, "", orphan))

	ordinary := newAdmissionTestTask()
	require.False(t, validator.Handle(t.Context(),
		admissionRequest(t, admissionv1.Update, trustedControllerUser, fixture.task, ordinary, "")).Allowed,
		"an ordinary Task cannot become a turn")
}

func TestOrdinaryTasksCannotUseADedicatedAgent(t *testing.T) {
	fixture := newTeammateTurnFixture()
	validator := fixture.validator(t)
	task := func(agent string) *corev1alpha1.Task {
		created := newAdmissionTestTask()
		created.Spec.Type = corev1alpha1.TaskTypeAgent
		created.Spec.AgentRef = &corev1alpha1.AgentReference{Name: agent}
		return created
	}
	for _, username := range []string{untrustedUsername, trustedWorkerUser, trustedControllerUser} {
		create := validator.Handle(t.Context(), admissionRequest(t, admissionv1.Create, username, task(teammateTestReader), nil, ""))
		require.False(t, create.Allowed, username)
		require.Contains(t, create.Result.Message, "InUse")
		require.False(t, validator.Handle(t.Context(),
			admissionRequest(t, admissionv1.Update, username, task(teammateTestReader), task("other"), "")).Allowed, username)
		require.True(t, validator.Handle(t.Context(),
			admissionRequest(t, admissionv1.Update, username, task(teammateTestReader), task(teammateTestReader), "")).Allowed,
			"%s may finish updating a Task that already named the Agent", username)
	}
	require.True(t, validator.Handle(t.Context(),
		admissionRequest(t, admissionv1.Create, untrustedUsername, task("absent"), nil, "")).Allowed)
}

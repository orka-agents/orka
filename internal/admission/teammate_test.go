package admission

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	teammateTestName       = "installation"
	teammateTestReader     = "installation-reader"
	teammateTestUID        = "teammate-uid"
	teammateTestAgentUID   = "agent-uid"
	teammateTestAccountUID = "account-uid"
	teammateTestIssuer     = "https://login.example.org"
	teammateTestSubject    = "4127"
	teammateTestAdmin      = "admin@example.org"
	teammateTestCharter    = "Read the monitors and report."
	teammateTestCharterKey = "charter.md"
	teammateTestMonitor    = "project"
	teammateTestTool       = "cluster-status"
	teammateTestFinalizer  = "core.orka.ai/teammate"
)

type enrolledTeammateOwners struct {
	enrolled bool
	err      error
}

func (o enrolledTeammateOwners) TeammateOwnerEnrolled(_ context.Context, issuer, subject string) (bool, error) {
	return o.enrolled && issuer == teammateTestIssuer && subject == teammateTestSubject, o.err
}

type teammateReviews struct {
	client.Writer
	deniedVerb string
	seen       []string
}

func (r *teammateReviews) Create(_ context.Context, object client.Object, _ ...client.CreateOption) error {
	review := object.(*authorizationv1.SubjectAccessReview)
	access := review.Spec.ResourceAttributes
	r.seen = append(r.seen, fmt.Sprintf("%s %s %s/%s %s/%s",
		review.Spec.User, access.Verb, access.Group, access.Resource, access.Namespace, access.Name))
	review.Status.Allowed = access.Verb != r.deniedVerb
	return nil
}

func teammateTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	return scheme
}

func teammateTestObject() *corev1alpha1.Teammate {
	teammate := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{
		Name: teammateTestName, Namespace: admissionTestNamespace, UID: teammateTestUID,
	}}
	teammate.Spec.Owner.Issuer = teammateTestIssuer
	teammate.Spec.Owner.Subject = teammateTestSubject
	teammate.Spec.Owner.Username = "alex"
	teammate.Spec.AgentRef.Name = teammateTestReader
	teammate.Spec.ServiceAccountName = teammateTestReader
	teammate.Spec.Charter.ConfigMapRef.Name = "installation-charter"
	teammate.Spec.Charter.ConfigMapRef.Key = teammateTestCharterKey
	teammate.Spec.Charter.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(teammateTestCharter)))
	teammate.Spec.Purview.Monitors = []string{teammateTestMonitor}
	teammate.Spec.Purview.Tools = []string{teammateTestTool}
	return teammate
}

func dedicatedTestAgent() *corev1alpha1.Agent {
	return &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{
		Name: teammateTestReader, Namespace: admissionTestNamespace, UID: teammateTestAgentUID,
		Annotations: map[string]string{TeammateOnlyAnnotation: teammateOnlyValue},
	}}
}

func dedicatedTestAccount() *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name: teammateTestReader, Namespace: admissionTestNamespace, UID: teammateTestAccountUID,
			Annotations: map[string]string{TeammateOnlyAnnotation: teammateOnlyValue},
		},
		AutomountServiceAccountToken: new(bool),
	}
}

type teammateReferences struct {
	agent   *corev1alpha1.Agent
	account *corev1.ServiceAccount
	charter *corev1.ConfigMap
	monitor *corev1alpha1.RepositoryMonitor
	tool    *corev1alpha1.Tool
}

func newTeammateReferences() *teammateReferences {
	return &teammateReferences{
		agent:   dedicatedTestAgent(),
		account: dedicatedTestAccount(),
		charter: &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "installation-charter", Namespace: admissionTestNamespace},
			Data:       map[string]string{teammateTestCharterKey: teammateTestCharter},
		},
		monitor: &corev1alpha1.RepositoryMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: teammateTestMonitor, Namespace: admissionTestNamespace},
		},
		tool: &corev1alpha1.Tool{
			ObjectMeta: metav1.ObjectMeta{Name: teammateTestTool, Namespace: admissionTestNamespace},
			Spec:       corev1alpha1.ToolSpec{BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead},
		},
	}
}

func (r *teammateReferences) validator(t *testing.T) (*TeammateValidator, *teammateReviews) {
	t.Helper()
	scheme := teammateTestScheme(t)
	reviews := &teammateReviews{}
	return &TeammateValidator{
		decoder: ctrladmission.NewDecoder(scheme),
		reviews: reviews,
		reader: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(r.agent, r.account, r.charter, r.monitor, r.tool).Build(),
		owners:      enrolledTeammateOwners{enrolled: true},
		controllers: ExecutionModeConfig{ControllerUsernames: []string{trustedControllerUser}},
	}, reviews
}

func teammateRawObject(t *testing.T, object client.Object) runtime.RawExtension {
	t.Helper()
	if kinds, _, err := teammateTestScheme(t).ObjectKinds(object); err == nil {
		object.GetObjectKind().SetGroupVersionKind(kinds[0])
	}
	raw, err := json.Marshal(object)
	require.NoError(t, err)
	return runtime.RawExtension{Raw: raw}
}

func teammateRequest(t *testing.T, username, resource string, object, previous client.Object) ctrladmission.Request {
	t.Helper()
	request := ctrladmission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Namespace: admissionTestNamespace,
		Resource:  metav1.GroupVersionResource{Resource: resource},
		UserInfo:  authenticationv1.UserInfo{Username: username},
		Object:    teammateRawObject(t, object),
	}}
	if previous != nil {
		request.Operation = admissionv1.Update
		request.OldObject = teammateRawObject(t, previous)
	}
	return request
}

func TestTeammateCreateChecksCallerAndReferences(t *testing.T) {
	validator, reviews := newTeammateReferences().validator(t)
	response := validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", teammateTestObject(), nil))
	require.True(t, response.Allowed, response.Result)
	require.Equal(t, []string{
		teammateTestAdmin + " use core.orka.ai/agents " + admissionTestNamespace + "/" + teammateTestReader,
		teammateTestAdmin + " impersonate /serviceaccounts " + admissionTestNamespace + "/" + teammateTestReader,
	}, reviews.seen)

	for _, verb := range []string{"use", "impersonate"} {
		reviews.deniedVerb = verb
		response = validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", teammateTestObject(), nil))
		require.False(t, response.Allowed, "creating a Teammate needs %s", verb)
		require.Contains(t, response.Result.Message, verb)
	}
}

func TestTeammateCreateRefusesUnusableReferences(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*corev1alpha1.Teammate, *teammateReferences)
		message string
	}{
		"ordinary Agent": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) { r.agent.Annotations = nil }, "InUse"},
		"ordinary ServiceAccount": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) { r.account.Annotations = nil }, "InUse"},
		"token mounted by default": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) { r.account.AutomountServiceAccountToken = nil },
			"automountServiceAccountToken"},
		"missing Agent": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) { teammate.Spec.AgentRef.Name = "absent" },
			"does not exist"},
		"missing ServiceAccount": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) {
				teammate.Spec.ServiceAccountName = "absent"
			},
			"does not exist"},
		"changed charter": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) { r.charter.Data[teammateTestCharterKey] += "!" },
			"digest"},
		"missing charter key": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) {
				teammate.Spec.Charter.ConfigMapRef.Key = "absent"
			}, "no such key"},
		"missing monitor": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) {
				teammate.Spec.Purview.Monitors = []string{"absent"}
			}, "does not exist"},
		"writing Tool": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) {
				r.tool.Spec.BrokeredToolClass = corev1alpha1.AgentRuntimeBrokeredToolClassWrite
			}, "brokeredToolClass read"},
		"undeclared Tool class": {
			func(_ *corev1alpha1.Teammate, r *teammateReferences) { r.tool.Spec.BrokeredToolClass = "" },
			"brokeredToolClass read"},
		"padded owner subject": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) { teammate.Spec.Owner.Subject += " " },
			"exact issuer and subject"},
		"unenrolled owner": {
			func(teammate *corev1alpha1.Teammate, _ *teammateReferences) { teammate.Spec.Owner.Subject = "9" },
			"not enrolled"},
	} {
		t.Run(name, func(t *testing.T) {
			teammate, references := teammateTestObject(), newTeammateReferences()
			test.change(teammate, references)
			validator, _ := references.validator(t)
			response := validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", teammate, nil))
			require.False(t, response.Allowed)
			require.Contains(t, response.Result.Message, test.message)
		})
	}
}

func TestTeammateOwnerEnrollmentFailsClosed(t *testing.T) {
	validator, reviews := newTeammateReferences().validator(t)
	request := teammateRequest(t, teammateTestAdmin, "teammates", teammateTestObject(), nil)
	for _, owners := range []TeammateOwnerRegistry{nil, enrolledTeammateOwners{}, enrolledTeammateOwners{enrolled: true, err: errors.New("unavailable")}} {
		validator.owners = owners
		require.False(t, validator.Handle(t.Context(), request).Allowed)
	}
	require.Empty(t, reviews.seen)
}

func TestTeammateIdentityIsImmutable(t *testing.T) {
	validator, _ := newTeammateReferences().validator(t)
	for field, change := range map[string]func(*corev1alpha1.Teammate){
		"spec.owner":              func(teammate *corev1alpha1.Teammate) { teammate.Spec.Owner.Username = "sam" },
		"spec.agentRef":           func(teammate *corev1alpha1.Teammate) { teammate.Spec.AgentRef.Name = "other" },
		"spec.serviceAccountName": func(teammate *corev1alpha1.Teammate) { teammate.Spec.ServiceAccountName = "other" },
	} {
		for _, username := range []string{teammateTestAdmin, trustedControllerUser} {
			teammate := teammateTestObject()
			change(teammate)
			response := validator.Handle(t.Context(), teammateRequest(t, username, "teammates", teammate, teammateTestObject()))
			require.False(t, response.Allowed, "%s by %s", field, username)
			require.Contains(t, response.Result.Message, field)
		}
	}
}

func TestTeammateSuspensionOutlivesOwnerEligibility(t *testing.T) {
	validator, reviews := newTeammateReferences().validator(t)
	validator.owners = enrolledTeammateOwners{}
	running, suspended := teammateTestObject(), teammateTestObject()
	suspended.Spec.Suspend = true

	require.True(t, validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", suspended, running)).Allowed)
	require.True(t, validator.Handle(t.Context(), teammateRequest(t, trustedControllerUser, "teammates", suspended, running)).Allowed)
	require.True(t, validator.Handle(t.Context(), teammateRequest(t, trustedControllerUser, "teammates", running, suspended)).Allowed,
		"the controller resumes only after the route authorized the caller")
	require.False(t, validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", running, suspended)).Allowed,
		"a direct resume repeats the owner check")

	widened := suspended.DeepCopy()
	widened.Spec.Purview.Monitors = append(widened.Spec.Purview.Monitors, "platform")
	require.False(t, validator.Handle(t.Context(), teammateRequest(t, trustedControllerUser, "teammates", widened, running)).Allowed,
		"suspension cannot carry another spec change past the checks")
	require.Empty(t, reviews.seen)
}

func TestTeammateSpecUpdateRepeatsAuthorization(t *testing.T) {
	validator, reviews := newTeammateReferences().validator(t)
	narrowed := teammateTestObject()
	narrowed.Spec.Purview.Tools = nil
	request := teammateRequest(t, teammateTestAdmin, "teammates", narrowed, teammateTestObject())
	require.True(t, validator.Handle(t.Context(), request).Allowed)
	require.Len(t, reviews.seen, 2)
	reviews.deniedVerb = "use"
	require.False(t, validator.Handle(t.Context(), request).Allowed)

	reviews.deniedVerb = ""
	now := metav1.Now()
	deleting, narrowedDeleting := teammateTestObject(), narrowed.DeepCopy()
	deleting.DeletionTimestamp, narrowedDeleting.DeletionTimestamp = &now, &now
	require.False(t, validator.Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "teammates", narrowedDeleting, deleting)).Allowed)
}

func TestTeammateStatusAndFinalizerBelongToTheController(t *testing.T) {
	validator, _ := newTeammateReferences().validator(t)
	claimed := teammateTestObject()
	claimed.Status.ClaimGeneration = 7
	for username, allowed := range map[string]bool{teammateTestAdmin: false, trustedControllerUser: true} {
		status := teammateRequest(t, username, "teammates", claimed, teammateTestObject())
		status.SubResource = statusSubresource
		require.Equal(t, allowed, validator.Handle(t.Context(), status).Allowed, username)

		finalized := teammateTestObject()
		finalized.Finalizers = []string{teammateTestFinalizer, "example.org/hold"}
		released := finalized.DeepCopy()
		released.Finalizers = []string{"example.org/hold"}
		require.Equal(t, allowed, validator.Handle(t.Context(),
			teammateRequest(t, username, "teammates", released, finalized)).Allowed, username)

		unheld := finalized.DeepCopy()
		unheld.Finalizers = []string{teammateTestFinalizer}
		require.True(t, validator.Handle(t.Context(), teammateRequest(t, username, "teammates", unheld, finalized)).Allowed,
			"%s may remove a finalizer Orka does not own", username)
	}
	require.False(t, validator.Handle(t.Context(),
		teammateRequest(t, teammateTestAdmin, "teammates", claimed, teammateTestObject())).Allowed)
}

func TestTeammateReadFailuresAreNotDenials(t *testing.T) {
	validator, _ := newTeammateReferences().validator(t)
	validator.reader = nil
	response := validator.Handle(t.Context(), teammateRequest(t, teammateTestAdmin, "teammates", teammateTestObject(), nil))
	require.False(t, response.Allowed)
	require.Equal(t, int32(http.StatusInternalServerError), response.Result.Code)
}

func TestTeammateCharterRequiresText(t *testing.T) {
	t.Parallel()
	charter := &corev1.ConfigMap{BinaryData: map[string][]byte{"charter": []byte("example")}}
	_, found := configMapKeyDigest(charter, "charter")
	require.False(t, found)
}

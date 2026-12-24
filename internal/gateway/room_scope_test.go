package gateway

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	roomScopeReadGateway  = "Gateway"
	roomScopeReadBinding  = "GatewayBinding"
	roomScopeReadAgent    = "Agent"
	roomScopeReadTeammate = "Teammate"
	roomScopeReadOwner    = "owner"
	roomScopeReadClaim    = "claim"

	roomScopeReadPrivateAgent   = "core.orka.ai/v1alpha1, Kind=Agent"
	roomScopeReadPrivateAccount = "/v1, Kind=ServiceAccount"

	roomScopePassReads = 8

	roomScopeOwnerIssuer  = "https://login.example.org"
	roomScopeOwnerSubject = "4127"
	roomScopeOther        = "other"
	roomScopeSecretText   = "synthetic private failure"
)

type roomScopeFixture struct {
	client.Reader
	gateway        *gatewayv1alpha1.Gateway
	binding        *gatewayv1alpha1.GatewayBinding
	agent          *corev1alpha1.Agent
	teammate       *corev1alpha1.Teammate
	privateAgent   *corev1alpha1.Agent
	privateAccount *corev1.ServiceAccount
	objects        map[string]client.Object
	claim          storagev1.TeammateClaim
	enrolled       bool
	failures       map[string]error
	before         func(int)
	reads          []string
}

type roomScopeChange struct {
	name   string
	read   string
	change func(*roomScopeFixture)
}

func newRoomScopeFixture() *roomScopeFixture {
	meta := func(name string, uid types.UID, generation int64) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: "team", Name: name, UID: uid, Generation: generation}
	}
	f := &roomScopeFixture{
		gateway: &gatewayv1alpha1.Gateway{
			ObjectMeta: meta("chat", "gateway-uid", 2),
			Spec:       gatewayv1alpha1.GatewaySpec{ReplyGate: gatewayv1alpha1.GatewayReplyGateTeammateRoom},
		},
		binding: &gatewayv1alpha1.GatewayBinding{
			ObjectMeta: meta("room", "binding-uid", 3),
			Spec: gatewayv1alpha1.GatewayBindingSpec{
				GatewayRef: gatewayv1alpha1.GatewayBindingReference{Name: "chat"},
				AgentRef:   gatewayv1alpha1.GatewayBindingReference{Name: "room-agent"},
				Match:      gatewayv1alpha1.GatewayBindingMatch{AccountID: "account", ContextID: "room"},
				SenderPolicy: gatewayv1alpha1.GatewaySenderPolicy{
					Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"sender"},
				},
				Session: gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionThread},
			},
		},
		agent: &corev1alpha1.Agent{ObjectMeta: meta("room-agent", "room-agent-uid", 4)},
		teammate: &corev1alpha1.Teammate{
			ObjectMeta: meta("installation", "teammate-uid", 5),
			Spec: corev1alpha1.TeammateSpec{
				Owner:              corev1alpha1.TeammateOwner{Issuer: roomScopeOwnerIssuer, Subject: roomScopeOwnerSubject},
				AgentRef:           corev1alpha1.TeammateAgentReference{Name: "private-agent"},
				ServiceAccountName: "private-account",
			},
		},
		privateAgent:   &corev1alpha1.Agent{ObjectMeta: meta("private-agent", "private-agent-uid", 1)},
		privateAccount: &corev1.ServiceAccount{ObjectMeta: meta("private-account", "private-account-uid", 0)},
		claim: storagev1.TeammateClaim{
			UID: "teammate-uid", AgentUID: "private-agent-uid", ServiceAccountUID: "private-account-uid",
			State: "Held", Generation: 6, StopGeneration: 7, Epoch: 1,
		},
		enrolled: true,
		failures: map[string]error{},
	}
	for _, object := range []client.Object{f.privateAgent, f.privateAccount} {
		object.SetAnnotations(map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue})
	}
	f.objects = map[string]client.Object{
		roomScopeReadGateway: f.gateway, roomScopeReadBinding: f.binding,
		roomScopeReadAgent: f.agent, roomScopeReadTeammate: f.teammate,
		roomScopeReadPrivateAgent: f.privateAgent, roomScopeReadPrivateAccount: f.privateAccount,
	}
	return f
}

func newRoomScopeLink() RoomLink {
	return RoomLink{
		Namespace: "team", GatewayName: "chat", GatewayUID: "gateway-uid", BindingName: "room", BindingUID: "binding-uid",
		TeammateName: "installation", TeammateUID: "teammate-uid", AgentName: "room-agent", AgentUID: "room-agent-uid",
		GatewayGeneration: 2, BindingGeneration: 3, AgentGeneration: 4, TeammateGeneration: 5,
		ClaimGeneration: 6, StopGeneration: 7,
	}
}

func (f *roomScopeFixture) observe(read string) error {
	if f.before != nil {
		f.before(len(f.reads))
	}
	f.reads = append(f.reads, read)
	return f.failures[read]
}

func (f *roomScopeFixture) Get(_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	kind := reflect.TypeOf(object).Elem().Name()
	metadata, metadataOnly := object.(*metav1.PartialObjectMetadata)
	if metadataOnly {
		kind = metadata.GroupVersionKind().String()
	}
	if err := f.observe(kind); err != nil {
		return err
	}
	stored, found := f.objects[kind]
	if !found || client.ObjectKeyFromObject(stored) != key {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kind}, key.Name)
	}
	if metadataOnly {
		metadata.ObjectMeta = apimeta.AsPartialObjectMetadata(stored).ObjectMeta
		return nil
	}
	reflect.ValueOf(object).Elem().Set(reflect.ValueOf(stored.DeepCopyObject()).Elem())
	return nil
}

func (f *roomScopeFixture) inspect(_ context.Context, namespace, uid string) (storagev1.TeammateClaim, error) {
	if err := f.observe(roomScopeReadClaim); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if namespace != "team" || uid != "teammate-uid" {
		return storagev1.TeammateClaim{}, storagev1.ErrNotFound
	}
	return f.claim, nil
}

func (f *roomScopeFixture) ownerEnrolled(issuer, subject string) bool {
	return f.observe(roomScopeReadOwner) == nil && f.enrolled &&
		issuer == roomScopeOwnerIssuer && subject == roomScopeOwnerSubject
}

func (f *roomScopeFixture) scope() RoomScope {
	return RoomScope{Reader: f, Inspect: f.inspect, OwnerEnrolled: f.ownerEnrolled}
}

func deleteRoomScopeObject(object client.Object) {
	now := metav1.Now()
	object.SetDeletionTimestamp(&now)
}

func roomScopeIdentityChanges(read string, object func(*roomScopeFixture) client.Object) []roomScopeChange {
	return []roomScopeChange{
		{read + " replaced", read, func(f *roomScopeFixture) { object(f).SetUID(roomScopeOther) }},
		{read + " deleting", read, func(f *roomScopeFixture) { deleteRoomScopeObject(object(f)) }},
		{read + " missing", read, func(f *roomScopeFixture) { delete(f.objects, read) }},
	}
}

func roomScopeObjectChanges(read string, object func(*roomScopeFixture) client.Object) []roomScopeChange {
	return append(roomScopeIdentityChanges(read, object), roomScopeChange{
		read + " generation", read, func(f *roomScopeFixture) { object(f).SetGeneration(object(f).GetGeneration() + 1) },
	})
}

func roomScopePrivateChanges(read string, object func(*roomScopeFixture) client.Object) []roomScopeChange {
	return append(roomScopeIdentityChanges(read, object),
		roomScopeChange{read + " unmarked", read, func(f *roomScopeFixture) { object(f).SetAnnotations(nil) }},
		roomScopeChange{read + " mark malformed", read, func(f *roomScopeFixture) {
			object(f).SetAnnotations(map[string]string{corev1alpha1.TeammateOnlyAnnotation: "false"})
		}},
	)
}

func roomScopeChanges() []roomScopeChange {
	changes := roomScopeObjectChanges(roomScopeReadGateway, func(f *roomScopeFixture) client.Object { return f.gateway })
	changes = append(changes, roomScopeObjectChanges(roomScopeReadBinding, func(f *roomScopeFixture) client.Object { return f.binding })...)
	changes = append(changes, roomScopeObjectChanges(roomScopeReadAgent, func(f *roomScopeFixture) client.Object { return f.agent })...)
	changes = append(changes, roomScopeObjectChanges(roomScopeReadTeammate, func(f *roomScopeFixture) client.Object { return f.teammate })...)
	changes = append(changes, roomScopePrivateChanges(roomScopeReadPrivateAgent, func(f *roomScopeFixture) client.Object { return f.privateAgent })...)
	changes = append(changes, roomScopePrivateChanges(roomScopeReadPrivateAccount, func(f *roomScopeFixture) client.Object { return f.privateAccount })...)
	return append(changes, []roomScopeChange{
		{"gateway gate removed", roomScopeReadGateway, func(f *roomScopeFixture) { f.gateway.Spec.ReplyGate = "" }},
		{"binding gateway", roomScopeReadBinding, func(f *roomScopeFixture) { f.binding.Spec.GatewayRef.Name = roomScopeOther }},
		{"binding agent", roomScopeReadBinding, func(f *roomScopeFixture) { f.binding.Spec.AgentRef.Name = roomScopeOther }},
		{"binding room missing", roomScopeReadBinding, func(f *roomScopeFixture) { f.binding.Spec.Match.ContextID = "" }},
		{"binding allows everyone", roomScopeReadBinding, func(f *roomScopeFixture) {
			f.binding.Spec.SenderPolicy.Mode = gatewayv1alpha1.GatewaySenderPolicyAll
		}},
		{"binding explicit session", roomScopeReadBinding, func(f *roomScopeFixture) {
			f.binding.Spec.Session = gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionExplicit, Name: "shared"}
		}},
		{"agent dedicated", roomScopeReadAgent, func(f *roomScopeFixture) {
			f.agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
		}},
		{"agent mark malformed", roomScopeReadAgent, func(f *roomScopeFixture) {
			f.agent.Annotations = map[string]string{corev1alpha1.TeammateOnlyAnnotation: "false"}
		}},
		{"teammate suspended", roomScopeReadTeammate, func(f *roomScopeFixture) { f.teammate.Spec.Suspend = true }},
		{"teammate issuer missing", roomScopeReadTeammate, func(f *roomScopeFixture) { f.teammate.Spec.Owner.Issuer = "" }},
		{"teammate subject missing", roomScopeReadTeammate, func(f *roomScopeFixture) { f.teammate.Spec.Owner.Subject = "" }},
		{"teammate owner changed", roomScopeReadTeammate, func(f *roomScopeFixture) { f.teammate.Spec.Owner.Subject = roomScopeOther }},
		{"teammate uses room agent", roomScopeReadTeammate, func(f *roomScopeFixture) { f.teammate.Spec.AgentRef.Name = "room-agent" }},
		{"owner revoked", roomScopeReadOwner, func(f *roomScopeFixture) { f.enrolled = false }},
		{"claim missing", roomScopeReadClaim, func(f *roomScopeFixture) { f.failures[roomScopeReadClaim] = storagev1.ErrNotFound }},
		{"claim identity", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.UID = roomScopeOther }},
		{"claim stateless", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.State = "" }},
		{"claim pending", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.State = "Pending" }},
		{"claim suspended", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.State = "Suspended" }},
		{"claim retiring", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.State = "Retiring" }},
		{"claim generation", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.Generation++ }},
		{"claim generation restored", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.Generation-- }},
		{"stop generation", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.StopGeneration++ }},
		{"stop generation restored", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.StopGeneration-- }},
		{"claim without agent", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.AgentUID = "" }},
		{"claim without account", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.ServiceAccountUID = "" }},
		{"claim holds another agent", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.AgentUID = roomScopeOther }},
		{"claim holds another account", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.ServiceAccountUID = roomScopeOther }},
		{"claim resources swapped", roomScopeReadClaim, func(f *roomScopeFixture) {
			f.claim.AgentUID, f.claim.ServiceAccountUID = "private-account-uid", "private-agent-uid"
		}},
		{"claim holds room agent", roomScopeReadClaim, func(f *roomScopeFixture) { f.claim.AgentUID = "room-agent-uid" }},
	}...)
}

func lastRoomScopeRead(reads []string, wanted string) int {
	last := -1
	for index, read := range reads {
		if read == wanted {
			last = index
		}
	}
	return last
}

func requireRoomScopeRefused(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, errRoomScopeRefused)
	requireCheckedRouteCode(t, err, http.StatusConflict)
}

func requireRoomScopeUnavailable(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, errRoomScopeUnavailable)
	requireCheckedRouteCode(t, err, http.StatusServiceUnavailable)
	require.NotContains(t, err.Error(), roomScopeSecretText)
}

func TestRoomScopeReadsEverythingTwice(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	require.NoError(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
	pass := []string{
		roomScopeReadGateway, roomScopeReadBinding, roomScopeReadAgent,
		roomScopeReadTeammate, roomScopeReadOwner, roomScopeReadPrivateAgent, roomScopeReadPrivateAccount, roomScopeReadClaim,
	}
	require.Len(t, pass, roomScopePassReads)
	require.Equal(t, slices.Concat(pass, pass), f.reads)
}

func TestRoomScopeRefusesChangesDuringAndAfterValidation(t *testing.T) {
	t.Parallel()
	link := newRoomScopeLink()
	baseline := newRoomScopeFixture()
	require.NoError(t, baseline.scope().Validate(t.Context(), link))
	for _, tt := range roomScopeChanges() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			last := lastRoomScopeRead(baseline.reads, tt.read)
			require.GreaterOrEqual(t, last, 0)
			for at := range baseline.reads {
				f := newRoomScopeFixture()
				f.before = func(read int) {
					if read == at {
						tt.change(f)
					}
				}
				err := f.scope().Validate(t.Context(), link)
				if at <= last {
					requireRoomScopeRefused(t, err)
				}
				f.before = nil
				requireRoomScopeRefused(t, f.scope().Validate(t.Context(), link))
			}
		})
	}
}

func TestRoomScopeRefusesClaimedResourceDrift(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*roomScopeFixture){
		"agent": func(f *roomScopeFixture) { f.privateAgent.UID, f.claim.AgentUID = roomScopeOther, roomScopeOther },
		"account": func(f *roomScopeFixture) {
			f.privateAccount.UID, f.claim.ServiceAccountUID = roomScopeOther, roomScopeOther
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRoomScopeFixture()
			f.before = func(read int) {
				if read == roomScopePassReads {
					change(f)
				}
			}
			requireRoomScopeRefused(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
			require.Len(t, f.reads, 2*roomScopePassReads)
		})
	}
}

func TestRoomScopeIgnoresPrivateActivityAndStatus(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	f.before = func(read int) {
		f.claim.Epoch++
		f.claim.Queued++
		f.claim.ActiveEntryID = "entry"
		f.teammate.Status = corev1alpha1.TeammateStatus{
			TeammateUID: roomScopeOther, ClaimGeneration: int64(read) + 100, StopGeneration: int64(read) + 100,
		}
		f.gateway.Status.Ready = !f.gateway.Status.Ready
		f.binding.Status.Ready = !f.binding.Status.Ready
	}
	require.NoError(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
}

func TestRoomScopeDoesNotTrustFavorableStatus(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	f.teammate.Status = corev1alpha1.TeammateStatus{
		ObservedGeneration: 5, TeammateUID: "teammate-uid", ClaimGeneration: 6, StopGeneration: 7,
		Conditions: []metav1.Condition{{Type: corev1alpha1.TeammateConditionReady, Status: metav1.ConditionTrue}},
	}
	f.claim.State = "Suspended"
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
}

func TestRoomScopeRequiresExactLink(t *testing.T) {
	t.Parallel()
	names := func(link *RoomLink) []*string {
		return []*string{
			&link.Namespace, &link.GatewayName, &link.GatewayUID, &link.BindingName, &link.BindingUID,
			&link.TeammateName, &link.TeammateUID, &link.AgentName, &link.AgentUID,
		}
	}
	generations := func(link *RoomLink) []*int64 {
		return []*int64{
			&link.GatewayGeneration, &link.BindingGeneration, &link.AgentGeneration,
			&link.TeammateGeneration, &link.ClaimGeneration, &link.StopGeneration,
		}
	}
	check := func(link RoomLink, complete bool) {
		f := newRoomScopeFixture()
		requireRoomScopeRefused(t, f.scope().Validate(t.Context(), link))
		require.Equal(t, complete, len(f.reads) > 0)
	}
	check(RoomLink{}, false)
	for index := range names(&RoomLink{}) {
		for _, value := range []string{"", " ", " padded", roomScopeOther} {
			link := newRoomScopeLink()
			*names(&link)[index] = value
			check(link, value == roomScopeOther)
		}
	}
	for index := range generations(&RoomLink{}) {
		for _, value := range []int64{-1, 0, 1, 100} {
			link := newRoomScopeLink()
			*generations(&link)[index] = value
			check(link, value > 0)
		}
	}
}

func TestRoomScopeChecksEnrollmentBeforeInspectingClaim(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	f.enrolled = false
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
	require.NotContains(t, f.reads, roomScopeReadClaim)
}

func TestRoomScopeSuspendAndResumeNeverRestoresLink(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	old := newRoomScopeLink()
	require.NoError(t, f.scope().Validate(t.Context(), old))

	f.teammate.Spec.Suspend = true
	f.teammate.Generation++
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), old))
	f.claim.State = "Suspended"
	f.claim.StopGeneration++
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), old))
	f.teammate.Spec.Suspend = false
	f.teammate.Generation++
	f.claim.State = "Held"
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), old))

	renewed := old
	renewed.TeammateGeneration, renewed.StopGeneration = f.teammate.Generation, f.claim.StopGeneration
	require.NoError(t, f.scope().Validate(t.Context(), renewed))
	requireRoomScopeRefused(t, f.scope().Validate(t.Context(), old))
}

func TestRoomScopeRetirementAndNameReuseNeverRestoreLink(t *testing.T) {
	t.Parallel()
	f := newRoomScopeFixture()
	link := newRoomScopeLink()
	require.NoError(t, f.scope().Validate(t.Context(), link))
	for _, retire := range []func(){
		func() { deleteRoomScopeObject(f.teammate) },
		func() { f.claim.State, f.claim.StopGeneration = "Retiring", f.claim.StopGeneration+1 },
		func() { f.failures[roomScopeReadClaim] = storagev1.ErrNotFound },
		func() { delete(f.objects, roomScopeReadTeammate) },
		func() {
			replacement := newRoomScopeFixture()
			replacement.teammate.UID = "replacement-uid"
			f.teammate, f.claim = replacement.teammate, replacement.claim
			f.claim.UID = "replacement-uid"
			f.objects[roomScopeReadTeammate] = f.teammate
			delete(f.failures, roomScopeReadClaim)
		},
	} {
		retire()
		requireRoomScopeRefused(t, f.scope().Validate(t.Context(), link))
	}
}

func TestRoomScopeHidesReadFailures(t *testing.T) {
	t.Parallel()
	for _, read := range []string{
		roomScopeReadGateway, roomScopeReadBinding, roomScopeReadAgent, roomScopeReadTeammate,
		roomScopeReadPrivateAgent, roomScopeReadPrivateAccount, roomScopeReadClaim,
	} {
		t.Run(read, func(t *testing.T) {
			t.Parallel()
			f := newRoomScopeFixture()
			f.failures[read] = errors.New(roomScopeSecretText)
			requireRoomScopeUnavailable(t, f.scope().Validate(t.Context(), newRoomScopeLink()))

			f = newRoomScopeFixture()
			f.before = func(index int) {
				if index == roomScopePassReads {
					f.failures[read] = errors.New(roomScopeSecretText)
				}
			}
			requireRoomScopeUnavailable(t, f.scope().Validate(t.Context(), newRoomScopeLink()))
		})
	}
}

func TestRoomScopeRefusesCancelledValidation(t *testing.T) {
	t.Parallel()
	for at := range 2 * roomScopePassReads {
		ctx, cancel := context.WithCancel(t.Context())
		f := newRoomScopeFixture()
		f.before = func(read int) {
			if read == at {
				cancel()
			}
		}
		requireRoomScopeUnavailable(t, f.scope().Validate(ctx, newRoomScopeLink()))
		cancel()
	}
}

func TestRoomScopeRequiresDependencies(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(*RoomScope){
		"everything": func(scope *RoomScope) { *scope = RoomScope{} },
		"reader":     func(scope *RoomScope) { scope.Reader = nil },
		"inspect":    func(scope *RoomScope) { scope.Inspect = nil },
		"enrollment": func(scope *RoomScope) { scope.OwnerEnrolled = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRoomScopeFixture()
			scope := f.scope()
			remove(&scope)
			requireRoomScopeUnavailable(t, scope.Validate(t.Context(), newRoomScopeLink()))
			require.Empty(t, f.reads)
		})
	}
}

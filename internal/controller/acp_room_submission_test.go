package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	roomSubmissionSession = "gateway-room-v1-submission"
	roomSubmissionTaskUID = "77777777-7777-7777-7777-7777777777a1"
)

type roomSubmissionEvents struct {
	store.GatewayEventStore
	err error
}

func (s roomSubmissionEvents) GetGatewayEventForTask(context.Context, string, string, string) (*store.GatewayEvent, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &store.GatewayEvent{}, nil
}

func roomSubmissionService(err error) *gatewayruntime.Service {
	return &gatewayruntime.Service{
		Client: fake.NewClientBuilder().Build(), EventStore: roomSubmissionEvents{err: err},
		Config: gatewayruntime.Config{Enabled: true},
	}
}

func roomSubmissionCapabilities(digest string, hosted harnessv2.ProviderHostedTools) harnessv2.CapabilitiesResponse {
	return harnessv2.CapabilitiesResponse{
		ProviderHostedTools: hosted,
		Protocol:            harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
		RuntimeProfileDigest: harnessv2.ProfileDigest(digest), ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		AdapterDigests: map[string]string{runtimePoolProviderClaude: testControlDigestForDispatcher("room-adapter")},
		Limits:         harnessv2.DefaultProtocolLimits(),
		Provider: harnessv2.ProviderCapabilities{
			ProviderKinds: []string{runtimePoolProviderClaude}, Models: []string{acpTestModel}, SupportsCancel: true,
		},
		WorkspaceGovernance: harnessv2.StrictWorkspaceGovernanceCapabilities(),
	}
}

func roomSubmissionBound(digest string) *verifiedAgentExecution {
	return &verifiedAgentExecution{
		binding: &corev1alpha1.AgentExecutionBinding{Agent: &corev1alpha1.AgentExecutionAgentRef{
			Namespace: "default", Name: "assistant", UID: "assistant-uid", Generation: 1,
		}},
		body: agentExecutionSnapshotBody{ProfileDigest: digest},
	}
}

func roomSubmissionTask(name string) *corev1alpha1.Task {
	task := runtimePoolReservationTestTask(name, name+"-uid", acpDispatcherTestPoolUID)
	task.CreationTimestamp = metav1.Now()
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: roomSubmissionSession}
	task.Status.AgentExecutionBinding = testACPExecuteBindingForDispatcher()
	return task
}

func unreachableRoomRuntime(t *testing.T) *harnessv2.Client {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	runtimeClient, err := harnessv2.NewClient(server.URL)
	require.NoError(t, err)
	server.Close()
	return runtimeClient
}

func TestRoomSubmissionSeparatesOutagesFromDenial(t *testing.T) {
	digest := testControlDigestForDispatcher("room-profile")
	capabilities := func(value harnessv2.CapabilitiesResponse) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { writeDispatcherJSON(w, value) }
	}
	proven := capabilities(roomSubmissionCapabilities(digest, harnessv2.EnumeratedProviderHostedTools()))
	refusing := roomSubmissionService(nil)
	tests := map[string]struct {
		handler http.HandlerFunc
		service *gatewayruntime.Service
		retry   bool
	}{
		"proof unavailable": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}, service: refusing, retry: true,
		},
		"proof rate limited": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeDispatcherJSONStatus(w, http.StatusTooManyRequests, harnessv2.ErrorResponse{
					Protocol: harnessv2.ProtocolVersion, Code: harnessv2.ErrorCodeRateLimited, Message: "busy", Retryable: true,
				})
			}, service: refusing, retry: true,
		},
		"proof malformed": {
			handler: func(w http.ResponseWriter, _ *http.Request) { writeDispatcherJSON(w, "invalid") }, service: refusing,
		},
		"hosted tools not enumerated": {
			handler: capabilities(roomSubmissionCapabilities(digest, harnessv2.ProviderHostedTools{})), service: refusing,
		},
		"hosted tools present": {
			handler: capabilities(roomSubmissionCapabilities(digest, harnessv2.EnumeratedProviderHostedTools("web_search"))), service: refusing,
		},
		"another runtime profile": {
			handler: capabilities(roomSubmissionCapabilities(
				testControlDigestForDispatcher("another-profile"), harnessv2.EnumeratedProviderHostedTools(),
			)), service: refusing,
		},
		"authorization unavailable": {
			handler: proven, service: roomSubmissionService(errors.New("event store unavailable")), retry: true,
		},
		"authorization refused":  {handler: proven, service: refusing},
		"gateway not configured": {handler: proven},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			defer server.Close()
			runtimeClient, err := harnessv2.NewClient(server.URL)
			require.NoError(t, err)
			dispatcher := &ACPDispatcher{GatewayService: test.service}
			unavailable, err := dispatcher.roomUnavailableBeforeSubmission(
				t.Context(), t.Context(), runtimeClient, roomSubmissionTask("room-check"), roomSubmissionBound(digest),
			)
			if test.retry {
				require.Error(t, err)
				require.Empty(t, unavailable)
				return
			}
			require.NoError(t, err)
			require.Equal(t, acpRoomUnavailableMessage, unavailable)
		})
	}
}

func TestRoomSubmissionTransportFailureIsRetryable(t *testing.T) {
	digest := testControlDigestForDispatcher("room-profile")
	dispatcher := &ACPDispatcher{GatewayService: roomSubmissionService(nil)}
	unavailable, err := dispatcher.roomUnavailableBeforeSubmission(
		t.Context(), t.Context(), unreachableRoomRuntime(t), roomSubmissionTask("room-transport"), roomSubmissionBound(digest),
	)
	require.Error(t, err)
	require.Empty(t, unavailable)
}

func TestRoomSubmissionRequiresAFrozenAgent(t *testing.T) {
	bound := roomSubmissionBound(testControlDigestForDispatcher("room-profile"))
	bound.binding.Agent = nil
	unavailable, err := (&ACPDispatcher{}).roomUnavailableBeforeSubmission(
		t.Context(), t.Context(), nil, roomSubmissionTask("room-agent"), bound,
	)
	require.NoError(t, err)
	require.Equal(t, acpRoomUnavailableMessage, unavailable)
}

func TestRoomSubmissionIgnoresOtherTasks(t *testing.T) {
	task := roomSubmissionTask("ordinary")
	task.Spec.SessionRef.Name = "ordinary-session"
	unavailable, err := (&ACPDispatcher{}).roomUnavailableBeforeSubmission(t.Context(), t.Context(), nil, task, nil)
	require.NoError(t, err)
	require.Empty(t, unavailable)
}

type roomSubmissionAttempt struct {
	dispatcher *ACPDispatcher
	control    *controlTestStore
	task       *corev1alpha1.Task
	id         string
	fence      store.ControllerEpochFence
}

func newRoomSubmissionAttempt(
	t *testing.T, target store.PromptExecutionState, change func(*corev1alpha1.Task),
) *roomSubmissionAttempt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	task := roomSubmissionTask("room-attempt")
	if change != nil {
		change(task)
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "room-attempt.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	control := newControlTestStore(t, sqlite.NewStore(db, "room-attempt"))
	kube := fake.NewClientBuilder().WithScheme(newGatewayBindingTestScheme(t)).WithObjectTracker(control.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task.DeepCopy()).Build()
	epochs, stop := startACPRecoveryEpochManager(t, ctx, control, "room-attempt-controller")
	t.Cleanup(stop)
	fence, err := epochs.CurrentFence(ctx)
	require.NoError(t, err)
	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	id, err := key.CanonicalID()
	require.NoError(t, err)
	_, err = control.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: id, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence)
	require.NoError(t, err)
	dispatcher := &ACPDispatcher{Client: kube, APIReader: kube, Store: control, ResultStore: control, Epochs: epochs}
	states := []store.PromptExecutionState{
		store.PromptExecutionQueued, store.PromptExecutionReserved, store.PromptExecutionSessionStarting,
		store.PromptExecutionPlanned, store.PromptExecutionSubmitting,
	}
	for i := 1; i < len(states) && states[i-1] != target; i++ {
		require.NoError(t, dispatcher.transitionAttempt(
			ctx, id, fence, states[i-1], states[i], "test-"+string(states[i]), nil,
		))
	}
	return &roomSubmissionAttempt{dispatcher: dispatcher, control: control, task: task, id: id, fence: fence}
}

func (a *roomSubmissionAttempt) requireState(t *testing.T, want store.PromptExecutionState) *corev1alpha1.Task {
	t.Helper()
	attempt, err := a.control.GetPromptAttempt(context.Background(), a.id)
	require.NoError(t, err)
	require.Equal(t, want, attempt.ExecutionState)
	task := &corev1alpha1.Task{}
	require.NoError(t, a.dispatcher.Client.Get(context.Background(), client.ObjectKeyFromObject(a.task), task))
	require.NotNil(t, task.Status.Execution)
	return task
}

func roomSubmissionTurn(bootstrap bool) *acpTaskSession {
	session := &acpTaskSession{Binding: ACPRuntimeSessionBinding{
		SessionUID: "room-session-uid", Generation: 3,
		RuntimeInstanceID: acpTeammateSQLiteInstance, SupervisorBootID: "boot-id",
	}}
	if bootstrap {
		session.Bootstrap = &ACPBootstrapTranscript{MessageCount: 1, Artifact: []byte(`{"role":"user","content":"earlier"}`)}
	}
	return session
}

func requireRoomSubmissionRequeued(
	t *testing.T, attempt *roomSubmissionAttempt, session *acpTaskSession, bootstrap bool,
) {
	t.Helper()
	task := attempt.requireState(t, store.PromptExecutionReserved)
	require.Equal(t, corev1alpha1.TaskExecutionStateReserved, task.Status.Execution.State)
	require.NotEqual(t, corev1alpha1.TaskPhaseFailed, task.Status.Phase)
	require.Equal(t, session.Binding.SessionUID, task.Status.Execution.RuntimeSessionUID)
	require.EqualValues(t, session.Binding.Generation, task.Status.Execution.RuntimeSessionGeneration)
	require.Equal(t, bootstrap, task.Status.Execution.RuntimeSessionRecreationPending)
	require.Equal(t, bootstrap, session.Binding.RecreationRequired)
	require.True(t, session.requeued)
}

func TestUnconfirmedRoomRequeuesAPlannedPrompt(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		for _, shutdown := range []bool{false, true} {
			t.Run(fmt.Sprintf("bootstrap=%t/shutdown=%t", bootstrap, shutdown), func(t *testing.T) {
				attempt := newRoomSubmissionAttempt(t, store.PromptExecutionPlanned, nil)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if shutdown {
					cancel()
				}
				session := roomSubmissionTurn(bootstrap)
				unavailable, stopped, err := attempt.dispatcher.confirmRoomWhilePlanned(
					ctx, ctx, unreachableRoomRuntime(t), attempt.task,
					roomSubmissionBound(testControlDigestForDispatcher("room-profile")), attempt.id, attempt.fence, session,
				)
				require.NoError(t, err)
				require.True(t, stopped)
				require.Empty(t, unavailable)
				requireRoomSubmissionRequeued(t, attempt, session, bootstrap)
			})
		}
	}
}

func TestUnconfirmedRoomHonorsThePlannedTaskDeadline(t *testing.T) {
	attempt := newRoomSubmissionAttempt(t, store.PromptExecutionPlanned, nil)
	runtimeCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	unavailable, stopped, err := attempt.dispatcher.confirmRoomWhilePlanned(
		context.Background(), runtimeCtx, unreachableRoomRuntime(t), attempt.task,
		roomSubmissionBound(testControlDigestForDispatcher("room-profile")), attempt.id, attempt.fence, nil,
	)
	require.NoError(t, err)
	require.True(t, stopped)
	require.Empty(t, unavailable)
	attempt.requireState(t, store.PromptExecutionCancelled)
}

func roomSubmissionRejection() error {
	return &harnessv2.ClientError{
		Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusTooManyRequests,
		Code: harnessv2.ErrorCodeRateLimited, Retryable: true,
	}
}

func TestUnconfirmedRoomRequeuesARejectedPrompt(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		for _, shutdown := range []bool{false, true} {
			t.Run(fmt.Sprintf("bootstrap=%t/shutdown=%t", bootstrap, shutdown), func(t *testing.T) {
				attempt := newRoomSubmissionAttempt(t, store.PromptExecutionSubmitting, nil)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if shutdown {
					cancel()
				}
				session := roomSubmissionTurn(bootstrap)
				cancelled, err := attempt.dispatcher.settleUnconfirmedRoomResubmission(
					ctx, ctx, attempt.task, attempt.id, attempt.fence, roomSubmissionRejection(), nil, session,
					errors.New("room check unavailable"),
				)
				require.NoError(t, err)
				require.False(t, cancelled)
				requireRoomSubmissionRequeued(t, attempt, session, bootstrap)
			})
		}
	}
}

func TestUnconfirmedRoomNeverRequeuesWithoutARejection(t *testing.T) {
	attempt := newRoomSubmissionAttempt(t, store.PromptExecutionSubmitting, nil)
	session := roomSubmissionTurn(false)
	cancelled, err := attempt.dispatcher.settleUnconfirmedRoomResubmission(
		context.Background(), context.Background(), attempt.task, attempt.id, attempt.fence,
		errors.New("connection lost after write"), nil, session, errors.New("room check unavailable"),
	)
	require.Error(t, err)
	require.False(t, cancelled)
	require.False(t, session.requeued)
	attempt.requireState(t, store.PromptExecutionSubmitting)
}

func TestUnconfirmedRoomSettlesAStoppedRejectedPrompt(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	stopped, cancelStopped := context.WithCancel(context.Background())
	cancelStopped()
	tests := map[string]struct {
		runtimeCtx context.Context
		change     func(*corev1alpha1.Task)
		reason     corev1alpha1.TaskExecutionReason
	}{
		"deadline": {runtimeCtx: expired, reason: acpTaskTimeoutReason},
		"requested": {
			runtimeCtx: stopped, reason: acpCancelledReason,
			change: func(task *corev1alpha1.Task) {
				task.Annotations = map[string]string{labels.AnnotationCancelRequested: "stop"}
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			attempt := newRoomSubmissionAttempt(t, store.PromptExecutionSubmitting, test.change)
			cancelled, err := attempt.dispatcher.settleUnconfirmedRoomResubmission(
				context.Background(), test.runtimeCtx, attempt.task, attempt.id, attempt.fence,
				roomSubmissionRejection(), nil, nil, errors.New("room check unavailable"),
			)
			require.NoError(t, err)
			require.True(t, cancelled)
			task := attempt.requireState(t, store.PromptExecutionCancelled)
			require.Equal(t, corev1alpha1.TaskPhaseCancelled, task.Status.Phase)
			require.Equal(t, test.reason, task.Status.Execution.Reason)
		})
	}
}

type roomSubmissionClient struct {
	client.Client
	created *atomic.Int64
}

func (c roomSubmissionClient) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	switch object.(type) {
	case *corev1alpha1.Task:
		object.SetUID(roomSubmissionTaskUID)
		object.SetGeneration(1)
	case *corev1alpha1.RuntimePool:
		object.SetUID(acpDispatcherTestPoolUID)
		object.SetGeneration(1)
	default:
		if object.GetUID() == "" {
			object.SetUID(types.UID(fmt.Sprintf("room-object-%d", c.created.Add(1))))
		}
	}
	object.SetCreationTimestamp(metav1.Now())
	return c.Client.Create(ctx, object, opts...)
}

type roomSubmissionRun struct {
	ctx        context.Context
	dispatcher *ACPDispatcher
	taskKey    client.ObjectKey

	proofDown  atomic.Bool
	claimDown  atomic.Bool
	revoked    atomic.Bool
	rejectNext atomic.Bool
	onReject   func()

	proofs     atomic.Int32
	claims     atomic.Int32
	creates    atomic.Int32
	deletes    atomic.Int32
	prompts    atomic.Int32
	rejections atomic.Int32
}

func newRoomSubmissionRun(t *testing.T) *roomSubmissionRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	namespace := bindingTestNamespace()
	reconciler, control := newBindingTestReconciler(t, namespace)
	require.NoError(t, gatewayv1alpha1.AddToScheme(reconciler.Scheme))
	kube := roomSubmissionClient{Client: reconciler.Client, created: &atomic.Int64{}}
	run := &roomSubmissionRun{ctx: ctx}
	service, agent := run.configureRoom(t, kube, control, namespace)
	epochs, stop := startACPRecoveryEpochManager(t, ctx, control, "room-submission-controller")
	t.Cleanup(stop)

	reconciler.Client, reconciler.APIReader = kube, kube
	reconciler.ACPRuntimeImages.Claude = reconciler.ACPRuntimeImages.Codex
	reconciler.ACPRuntimeNamespace = acpTeammateSQLiteRuntimeNamespace
	reconciler.GatewayService = service
	reconciler.DurableControlStore = control
	reconciler.ControllerEpochManager = epochs
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: control, Transcripts: control, GatewayEvents: control,
		Publications: control, BranchClaims: control, Lineages: control,
	})
	require.NoError(t, err)
	run.dispatcher = &ACPDispatcher{
		Client: kube, APIReader: kube, Store: control, ResultStore: control.sealedTestStore, EventStore: control.sealedTestStore,
		Epochs: epochs, Snapshots: control, Sessions: continuity, GatewayService: service,
		ACPRuntimeImages: reconciler.ACPRuntimeImages, RateLimitRetryInterval: 10 * time.Millisecond,
	}
	run.queue(t, reconciler, agent)
	return run
}

func (r *roomSubmissionRun) configureRoom(
	t *testing.T, kube client.Client, control *sealedControlTestStore, namespace *corev1.Namespace,
) (*gatewayruntime.Service, *corev1alpha1.Agent) {
	t.Helper()
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name: name, Namespace: namespace.Name, Generation: 1, UID: namespace.UID + "-" + types.UID(name),
		}
	}
	agent := &corev1alpha1.Agent{ObjectMeta: meta("assistant"), Spec: corev1alpha1.AgentSpec{
		Model:   &corev1alpha1.ModelConfig{Name: acpTestModel},
		Runtime: &corev1alpha1.AgentCLIRuntime{ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2)},
	}}
	restrictToRoomRuntime(&corev1alpha1.Task{}, agent)
	teammate := &corev1alpha1.Teammate{ObjectMeta: meta("installation"), Spec: corev1alpha1.TeammateSpec{
		Owner:              corev1alpha1.TeammateOwner{Issuer: "https://login.example.org", Subject: "owner"},
		AgentRef:           corev1alpha1.TeammateAgentReference{Name: "private-assistant"},
		ServiceAccountName: "private-account",
	}}
	class := &gatewayv1alpha1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "room-class", Generation: 1},
		Spec:       gatewayv1alpha1.GatewayClassSpec{ContractVersion: protocol.Version, Category: gatewayv1alpha1.GatewayCategoryChat},
		Status:     gatewayv1alpha1.GatewayClassStatus{Accepted: true, ObservedGeneration: 1},
	}
	gateway := &gatewayv1alpha1.Gateway{
		ObjectMeta: meta("chat"),
		Spec: gatewayv1alpha1.GatewaySpec{
			GatewayClassName: class.Name, ReplyGate: gatewayv1alpha1.GatewayReplyGateTeammateRoom,
			Adapter:         gatewayv1alpha1.GatewayAdapterLocation{Endpoint: "https://gateway.example.org"},
			InboundAuthRef:  gatewayv1alpha1.GatewayBearerAuthReference{Name: "inbound", Key: "token"},
			OutboundAuthRef: gatewayv1alpha1.GatewayBearerAuthReference{Name: "outbound", Key: "token"},
		},
		Status: gatewayv1alpha1.GatewayStatus{
			Ready: true, Connected: true, Accepted: true, ResolvedRefs: true, ObservedGeneration: 1,
			ObservedCapabilities: &gatewayv1alpha1.GatewayObservedCapabilities{
				ContractVersion: protocol.Version,
				Capabilities: gatewayv1alpha1.GatewayCapabilities{
					InboundText: true, OutboundText: true, InterimDelivery: true, Threads: true,
					SenderIdentity: true, IdempotentDelivery: true, VerifiedAudience: true,
				},
			},
		},
	}
	binding := &gatewayv1alpha1.GatewayBinding{
		ObjectMeta: meta("room"),
		Spec: gatewayv1alpha1.GatewayBindingSpec{
			ExplicitRepliesOnly: true, GatewayRef: gatewayv1alpha1.GatewayBindingReference{Name: gateway.Name},
			AgentRef: gatewayv1alpha1.GatewayBindingReference{Name: agent.Name},
			Match:    gatewayv1alpha1.GatewayBindingMatch{AccountID: "account", ContextID: "room"},
			SenderPolicy: gatewayv1alpha1.GatewaySenderPolicy{
				Mode: gatewayv1alpha1.GatewaySenderPolicyAllowlist, AllowedSenderIDs: []string{"sender"},
			},
			Session: gatewayv1alpha1.GatewaySessionSpec{Mode: gatewayv1alpha1.GatewaySessionThread},
		},
		Status: gatewayv1alpha1.GatewayBindingStatus{
			Ready: true, Programmed: true, Accepted: true, ResolvedRefs: true, ObservedGeneration: 1,
		},
	}
	inbound := &corev1.Secret{ObjectMeta: meta("inbound"), Data: map[string][]byte{"token": []byte("synthetic-test")}}
	inbound.Labels = map[string]string{
		gatewayruntime.GatewayInboundAuthLabel: gatewayruntime.GatewayAuthEnabledValue,
		gatewayruntime.GatewayAuthNameLabel:    gateway.Name,
	}
	inbound.Annotations = map[string]string{gatewayruntime.GatewayAuthNameAnnotation: gateway.Name}
	require.NoError(t, kube.Create(r.ctx, inbound))
	gateway.Status.ObservedInboundAuthRefVersion = inbound.ResourceVersion
	createRoomTestIdentities(t, kube, teammate)
	for _, object := range []client.Object{class, gateway, binding, agent, teammate, acpTeammateSQLiteSecret(1)} {
		require.NoError(t, kube.Create(r.ctx, object))
	}

	link := gatewayruntime.RoomLink{
		Namespace: namespace.Name, GatewayName: gateway.Name, GatewayUID: string(gateway.UID), GatewayGeneration: 1,
		AgentName: agent.Name, AgentUID: string(agent.UID), AgentGeneration: 1,
		TeammateName: teammate.Name, TeammateUID: string(teammate.UID), TeammateGeneration: 1,
		BindingName: binding.Name, BindingUID: string(binding.UID), BindingGeneration: 1,
		ClaimGeneration: 1, StopGeneration: 1,
	}
	links, err := json.Marshal([]gatewayruntime.RoomLink{link})
	require.NoError(t, err)
	dir := t.TempDir()
	for name, text := range map[string]string{
		"links": string(links), "agent-configuration": "public", "denied-terms": "private-note", "identifier-patterns": "person-[0-9]+",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	service := gatewayruntime.NewService(kube, control, control, control, gatewayruntime.DefaultConfig())
	require.NoError(t, service.ConfigureRooms(filepath.Join(dir, "links"), dir, gatewayruntime.RoomScope{
		Reader: kube, OwnerEnrolled: func(string, string) bool { return true },
		Inspect: func(context.Context, string, string) (storagev1.TeammateClaim, error) {
			r.claims.Add(1)
			if r.claimDown.Load() {
				return storagev1.TeammateClaim{}, errors.New("claim store unavailable")
			}
			claim := storagev1.TeammateClaim{
				UID: link.TeammateUID, State: "Held", Generation: 1, StopGeneration: 1,
				AgentUID: "private-agent", ServiceAccountUID: "private-account",
			}
			if r.revoked.Load() {
				claim.StopGeneration++
			}
			return claim, nil
		},
	}))
	envelope, err := json.Marshal(protocol.EventEnvelope{
		ProtocolVersion: protocol.Version, ExternalEventID: "test-event", EventType: protocol.EventTypeText,
		AccountID: "account", ContextID: "room", ThreadID: "thread",
		Sender: protocol.Sender{ID: "sender"}, Text: "hello", ReplyTarget: "room",
	})
	require.NoError(t, err)
	accepted, err := service.AdmitEvent(r.ctx, namespace.Name, gateway.Name, "Bearer synthetic-test", envelope)
	require.NoError(t, err)
	require.NoError(t, service.DispatchOnce(r.ctx))
	event, err := control.GetGatewayEvent(r.ctx, namespace.Name, accepted.EventID)
	require.NoError(t, err)
	r.taskKey = client.ObjectKey{Namespace: namespace.Name, Name: event.TaskName}
	return service, agent
}

func (r *roomSubmissionRun) queue(t *testing.T, reconciler *TaskReconciler, agent *corev1alpha1.Agent) {
	t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(t, reconciler.Get(r.ctx, r.taskKey, task))
	require.True(t, gatewayruntime.IsRoomTask(task))
	task.Status.Phase = corev1alpha1.TaskPhasePending
	require.NoError(t, reconciler.Status().Update(r.ctx, task))
	bound := bindACPQueueTaskForTest(t, r.ctx, reconciler, task, agent)
	verified, err := reconciler.loadVerifiedBoundExecution(r.ctx, bound, bound.Status.AgentExecutionBinding)
	require.NoError(t, err)
	_, err = reconciler.queueACPRuntimeTask(r.ctx, bound, agent)
	require.NoError(t, err)
	queued := r.task(t)
	require.NotNil(t, queued.Status.Execution)
	require.Equal(t, corev1alpha1.TaskExecutionStateQueued, queued.Status.Execution.State, queued.Status.Execution.Message)

	pool := &corev1alpha1.RuntimePool{}
	require.NoError(t, reconciler.Get(r.ctx, client.ObjectKey{Namespace: task.Namespace, Name: verified.plan.PoolName}, pool))
	pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleServing
	pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAccepting
	pool.Status.ActiveInstance = &corev1alpha1.RuntimePoolActiveInstanceStatus{
		PodNamespace: acpTeammateSQLiteRuntimeNamespace, PodName: "runtime-pod", PodAddress: r.serve(t, verified.plan),
		PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: acpTeammateSQLiteInstance,
		ControllerEpoch: queued.Status.Execution.ControllerEpoch, ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2,
		ProfileDigest:              string(verified.plan.Digest),
		ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
	}
	require.NoError(t, reconciler.Status().Update(r.ctx, pool))
}

func (r *roomSubmissionRun) serve(t *testing.T, plan ACPRuntimePlan) string {
	t.Helper()
	runtime := newDispatcherRuntimeServerWithOptions(t, plan.Profile, plan.Digest, dispatcherRuntimeServerOptions{
		onPrompt: func(harnessv2.StartPromptRequest) { r.prompts.Add(1) },
		onDelete: func(harnessv2.DeleteRuntimeSessionRequest) { r.deletes.Add(1) },
	}, func(harnessv2.CreateRuntimeSessionRequest) { r.creates.Add(1) })
	t.Cleanup(runtime.Close)
	handler := runtime.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == harnessv2.CapabilitiesPath && request.Header.Get(harnessv2.ProviderHostedToolsHeader) == "1" {
			r.proofs.Add(1)
			if r.proofDown.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		segments := strings.Split(request.URL.Path, "/")
		if request.Method == http.MethodPut && len(segments) > 2 && segments[len(segments)-2] == "prompts" &&
			r.rejectNext.CompareAndSwap(true, false) {
			r.rejections.Add(1)
			if r.onReject != nil {
				r.onReject()
			}
			writeDispatcherJSONStatus(w, http.StatusTooManyRequests, harnessv2.ErrorResponse{
				Protocol: harnessv2.ProtocolVersion, Code: harnessv2.ErrorCodeRateLimited, Message: "prompt capacity reached", Retryable: true,
			})
			return
		}
		handler.ServeHTTP(w, request)
	}))
	t.Cleanup(front.Close)
	parsed, err := url.Parse(front.URL)
	require.NoError(t, err)
	return parsed.Host
}

func (r *roomSubmissionRun) task(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(t, r.dispatcher.Client.Get(r.ctx, r.taskKey, task))
	return task
}

func (r *roomSubmissionRun) dispatch(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	dispatchQueuedTask(r.ctx, t, r.dispatcher, r.task(t))
	return r.task(t)
}

func TestRoomTurnSurvivesSubmissionOutages(t *testing.T) {
	outages := map[string]func(*roomSubmissionRun) *atomic.Bool{
		"hosted tool proof":  func(r *roomSubmissionRun) *atomic.Bool { return &r.proofDown },
		"room authorization": func(r *roomSubmissionRun) *atomic.Bool { return &r.claimDown },
	}
	for name, outage := range outages {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rejected=%t", name, rejected), func(t *testing.T) {
				run := newRoomSubmissionRun(t)
				down := outage(run)
				wantRejections := int32(0)
				if rejected {
					wantRejections = 1
					run.onReject = func() { down.Store(true) }
					run.rejectNext.Store(true)
				} else {
					down.Store(true)
				}

				waiting := run.dispatch(t)
				require.Equal(t, corev1alpha1.TaskExecutionStateReserved, waiting.Status.Execution.State, waiting.Status.Execution.Message)
				require.NotEqual(t, corev1alpha1.TaskPhaseFailed, waiting.Status.Phase)
				require.Zero(t, run.prompts.Load())
				require.Equal(t, wantRejections, run.rejections.Load())

				down.Store(false)
				completed := run.dispatch(t)
				require.Equal(t, corev1alpha1.TaskExecutionStateSucceeded, completed.Status.Execution.State, completed.Status.Execution.Message)
				require.Equal(t, waiting.Status.Execution.Attempt, completed.Status.Execution.Attempt)
				require.Equal(t, waiting.Status.Execution.PromptID, completed.Status.Execution.PromptID)
				require.EqualValues(t, 1, run.prompts.Load())
				require.EqualValues(t, 1, run.creates.Load())
				require.Zero(t, run.deletes.Load())
				require.Equal(t, wantRejections, run.rejections.Load())
			})
		}
	}
}

func TestRevokedRoomTurnIsNeverSubmitted(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", rejected), func(t *testing.T) {
			run := newRoomSubmissionRun(t)
			if rejected {
				run.onReject = func() { run.revoked.Store(true) }
				run.rejectNext.Store(true)
			} else {
				run.revoked.Store(true)
			}
			failed := run.dispatch(t)
			require.Equal(t, corev1alpha1.TaskPhaseFailed, failed.Status.Phase)
			require.Equal(t, corev1alpha1.TaskExecutionStateFailed, failed.Status.Execution.State)
			require.Equal(t, acpRoomUnavailableMessage, failed.Status.Execution.Message)
			require.Zero(t, run.prompts.Load())
		})
	}
}

func TestRoomResubmissionRepeatsEveryCheck(t *testing.T) {
	run := newRoomSubmissionRun(t)
	var proofs, claims int32
	run.onReject = func() { proofs, claims = run.proofs.Load(), run.claims.Load() }
	run.rejectNext.Store(true)
	completed := run.dispatch(t)
	require.Equal(t, corev1alpha1.TaskExecutionStateSucceeded, completed.Status.Execution.State, completed.Status.Execution.Message)
	require.EqualValues(t, 1, proofs)
	require.EqualValues(t, 2, run.proofs.Load())
	require.Greater(t, run.claims.Load(), claims)
	require.EqualValues(t, 1, run.rejections.Load())
	require.EqualValues(t, 1, run.prompts.Load())
	require.EqualValues(t, 1, run.creates.Load())
}

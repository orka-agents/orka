package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateTestNamespace = "default"
	teammateTestName      = "installation"
	teammateTestAgent     = "installation-reader"
	teammateTestCharter   = "Report failures."
	teammateTestPrivate   = "private question text"
)

type fakeTeammateEpochs struct{ err error }

func (e fakeTeammateEpochs) CurrentFence(context.Context) (store.ControllerEpochFence, error) {
	return store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "controller"}, e.err
}

func (fakeTeammateEpochs) AdmitWork(ctx context.Context, create func(context.Context) error) error {
	return create(ctx)
}

type fakeTeammateInbox struct {
	now       func() time.Time
	claim     *storagev1.TeammateClaim
	turn      *storagev1.TeammateTurn
	queued    []string
	outcomes  map[string]string
	inputs    []storagev1.TeammateInput
	actions   []string
	fail      map[string]error
	purged    bool
	onReserve func()
	limits    storagev1.TeammateClaimRequest
}

func (f *fakeTeammateInbox) authorized(scope storagev1.TeammateScope) error {
	if f.claim == nil {
		return storagev1.ErrNotFound
	}
	if scope.UID != f.claim.UID || scope.Generation != f.claim.Generation || scope.Fence.Epoch != 1 ||
		scope.Issuer != "https://login.example.org" || scope.Subject != "4127" {
		return storagev1.ErrConflict
	}
	return nil
}

func (f *fakeTeammateInbox) ReconcileTeammateClaim(_ context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	if request.Action != teammateActionInspect {
		f.actions = append(f.actions, request.Action)
	}
	if err := f.fail[request.Action]; err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if request.Action == teammateActionReserve {
		if f.claim != nil || request.Generation != 0 || request.AgentUID == "" || request.ServiceAccountUID == "" {
			return storagev1.TeammateClaim{}, storagev1.ErrConflict
		}
		f.claim = &storagev1.TeammateClaim{
			UID: request.UID, AgentUID: request.AgentUID, ServiceAccountUID: request.ServiceAccountUID,
			State: teammateClaimPending, Generation: 1,
		}
		if f.onReserve != nil {
			f.onReserve()
		}
		return *f.claim, nil
	}
	if f.claim == nil {
		return storagev1.TeammateClaim{}, storagev1.ErrNotFound
	}
	if request.Action != teammateActionInspect {
		if err := f.authorized(request.TeammateScope); err != nil {
			return storagev1.TeammateClaim{}, err
		}
	}
	switch request.Action {
	case teammateActionInspect:
	case teammateActionActivate:
		f.claim.State, f.claim.Epoch, f.limits = teammateClaimHeld, 1, request
	case teammateActionSuspend:
		f.claim.State = teammateClaimSuspended
		f.claim.StopGeneration++
		f.queued = nil
	case teammateActionResume:
		if f.turn != nil {
			return storagev1.TeammateClaim{}, storagev1.ErrConflict
		}
		f.claim.State = teammateClaimHeld
	case teammateActionRetire:
		f.claim.State = teammateClaimRetiring
		f.queued = nil
	case teammateActionPurge:
		if f.turn != nil || f.claim.State != teammateClaimRetiring {
			return storagev1.TeammateClaim{}, storagev1.ErrConflict
		}
		f.purged = true
	case teammateActionRelease:
		if !f.purged {
			return storagev1.TeammateClaim{}, storagev1.ErrConflict
		}
		f.claim = nil
		return storagev1.TeammateClaim{}, nil
	case teammateActionReleasePending:
		if f.claim.State != teammateClaimPending {
			return storagev1.TeammateClaim{}, storagev1.ErrConflict
		}
		f.claim = nil
		return storagev1.TeammateClaim{}, nil
	default:
		return storagev1.TeammateClaim{}, storagev1.ErrValidation
	}
	claim := *f.claim
	claim.Queued = int64(len(f.queued))
	if f.turn != nil {
		claim.ActiveEntryID = f.turn.EntryID
	}
	return claim, nil
}

func (f *fakeTeammateInbox) AdmitTeammateInput(_ context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	f.actions = append(f.actions, "admit")
	if err := f.fail["admit"]; err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	if err := f.authorized(input.TeammateScope); err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	f.inputs = append(f.inputs, input)
	entry := fmt.Sprintf("wake-%d", input.ScheduledAt.Unix())
	f.queued = append(f.queued, entry)
	return storagev1.TeammateReceipt{EntryID: entry, State: "Queued"}, nil
}

func (*fakeTeammateInbox) ListTeammateMessages(context.Context, storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	return storagev1.TeammatePage{}, errors.New("the controller must not list private messages")
}

func (f *fakeTeammateInbox) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	if request.Action != teammateTurnActionInspect {
		f.actions = append(f.actions, "turn:"+request.Action)
	}
	if err := f.authorized(request.TeammateScope); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if err := f.fail["turn:"+request.Action]; err != nil {
		return storagev1.TeammateTurn{}, err
	}
	switch request.Action {
	case teammateTurnActionInspect:
		if outcome, ok := f.outcomes[request.EntryID]; ok {
			return storagev1.TeammateTurn{EntryID: request.EntryID, State: teammateTurnCompleted, Outcome: outcome}, nil
		}
		if f.turn == nil {
			return storagev1.TeammateTurn{}, storagev1.ErrNotFound
		}
		return *f.turn, nil
	case teammateTurnActionClaim:
		if f.turn == nil {
			if len(f.queued) == 0 || f.claim.State != teammateClaimHeld {
				return storagev1.TeammateTurn{}, storagev1.ErrNotFound
			}
			f.turn = &storagev1.TeammateTurn{
				EntryID: f.queued[0], TaskName: "teammate-turn-" + f.queued[0], State: teammateTurnClaimed,
				ClaimGeneration: 1, Epoch: 1, StopGeneration: f.claim.StopGeneration,
				CharterDigest: request.CharterDigest, LeaseUntil: f.now().Add(request.LeaseDuration),
			}
			f.queued = f.queued[1:]
		}
		turn := *f.turn
		turn.Messages = []storagev1.TeammateMessage{{Text: teammateTestPrivate}}
		return turn, nil
	}
	if f.turn == nil || request.EntryID != f.turn.EntryID || request.ClaimGeneration != f.turn.ClaimGeneration ||
		request.StopGeneration != f.turn.StopGeneration || request.Epoch != f.turn.Epoch {
		return storagev1.TeammateTurn{}, storagev1.ErrConflict
	}
	switch request.Action {
	case teammateTurnActionBind:
		if f.turn.TaskUID != "" && f.turn.TaskUID != request.TaskUID {
			return storagev1.TeammateTurn{}, storagev1.ErrConflict
		}
		f.turn.TaskUID, f.turn.State = request.TaskUID, "Bound"
	case teammateTurnActionAdopt:
		if f.now().Before(f.turn.LeaseUntil) {
			return storagev1.TeammateTurn{}, storagev1.ErrConflict
		}
		f.turn.ClaimGeneration++
		f.turn.LeaseUntil = f.now().Add(request.LeaseDuration)
	case teammateTurnActionFinish:
		completed := *f.turn
		completed.State, completed.Outcome = teammateTurnCompleted, request.Outcome
		f.outcomes[request.EntryID] = request.Outcome
		f.turn = nil
		return completed, nil
	default:
		return storagev1.TeammateTurn{}, storagev1.ErrValidation
	}
	return *f.turn, nil
}

type teammateHarness struct {
	client         client.Client
	reconciler     *TeammateReconciler
	inbox          *fakeTeammateInbox
	now            time.Time
	settled        bool
	recordsRemoved bool
	eligible       error
}

func teammateTestMeta(name, uid string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: teammateTestNamespace, UID: types.UID(uid), Generation: 1}
}

func newTeammateHarness(t *testing.T, extra ...client.Object) *teammateHarness {
	t.Helper()
	h := &teammateHarness{now: time.Date(2026, 12, 14, 8, 59, 50, 0, time.UTC), recordsRemoved: true}
	dedicated := map[string]string{TeammateOnlyAnnotation: booleanTrueValue}
	agent := &corev1alpha1.Agent{ObjectMeta: teammateTestMeta(teammateTestAgent, "agent-uid")}
	agent.Annotations = dedicated
	agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude}
	mountToken := false
	account := &corev1.ServiceAccount{ObjectMeta: teammateTestMeta(teammateTestAgent, "account-uid"), AutomountServiceAccountToken: &mountToken}
	account.Annotations = dedicated
	charter := &corev1.ConfigMap{ObjectMeta: teammateTestMeta("installation-charter", "charter-uid"), Data: map[string]string{"charter.md": teammateTestCharter}}
	teammate := &corev1alpha1.Teammate{ObjectMeta: teammateTestMeta(teammateTestName, "teammate-uid")}
	teammate.CreationTimestamp = metav1.NewTime(h.now.Add(-time.Hour))
	teammate.Spec.Owner.Issuer = "https://login.example.org"
	teammate.Spec.Owner.Subject = "4127"
	teammate.Spec.AgentRef.Name = teammateTestAgent
	teammate.Spec.ServiceAccountName = teammateTestAgent
	teammate.Spec.Charter.ConfigMapRef.Name = charter.Name
	teammate.Spec.Charter.ConfigMapRef.Key = "charter.md"
	teammate.Spec.Charter.Digest = store.CanonicalBytesDigest([]byte(teammateTestCharter))

	created := 0
	h.client = fake.NewClientBuilder().WithScheme(newGatewayBindingTestScheme(t)).
		WithStatusSubresource(&corev1alpha1.Teammate{}, &corev1alpha1.Task{}).
		WithObjects(append([]client.Object{agent, account, charter, teammate}, extra...)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if object.GetUID() == "" {
					created++
					object.SetUID(types.UID(fmt.Sprintf("created-uid-%d", created)))
				}
				return c.Create(ctx, object, opts...)
			},
		}).Build()
	clock := func() time.Time { return h.now }
	h.inbox = &fakeTeammateInbox{now: clock, outcomes: map[string]string{}, fail: map[string]error{}}
	h.reconciler = &TeammateReconciler{
		Client: h.client, Inbox: h.inbox, Epochs: fakeTeammateEpochs{}, Enabled: true, Now: clock,
		Hooks: TeammateHooks{
			Eligible:     func(context.Context, *corev1alpha1.Teammate) error { return h.eligible },
			RuntimeReady: func(context.Context, *corev1alpha1.Teammate, *corev1alpha1.Agent) error { return nil },
			TurnSettled: func(context.Context, *corev1alpha1.Teammate, storagev1.TeammateTurn, *corev1alpha1.Task) (bool, error) {
				return h.settled, nil
			},
			RecordsRemoved: func(context.Context, *corev1alpha1.Teammate) (bool, error) { return h.recordsRemoved, nil },
		},
	}
	return h
}

func (h *teammateHarness) teammate(t *testing.T) *corev1alpha1.Teammate {
	t.Helper()
	teammate := &corev1alpha1.Teammate{}
	require.NoError(t, h.client.Get(t.Context(), client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestName}, teammate))
	return teammate
}

func (h *teammateHarness) run(t *testing.T) ctrl.Result {
	t.Helper()
	result, err := h.reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: teammateTestNamespace, Name: teammateTestName},
	})
	require.NoError(t, err)
	return result
}

func (h *teammateHarness) requireCondition(t *testing.T, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	condition := meta.FindStatusCondition(h.teammate(t).Status.Conditions, conditionType)
	require.NotNil(t, condition, conditionType)
	require.Equal(t, status, condition.Status, condition.Message)
	require.Equal(t, reason, condition.Reason, condition.Message)
}

func (h *teammateHarness) tasks(t *testing.T) []corev1alpha1.Task {
	t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(t, h.client.List(t.Context(), tasks))
	return tasks.Items
}

func (h *teammateHarness) setTaskPhase(t *testing.T, phase corev1alpha1.TaskPhase) {
	t.Helper()
	tasks := h.tasks(t)
	require.Len(t, tasks, 1)
	tasks[0].Status.Phase = phase
	require.NoError(t, h.client.Status().Update(t.Context(), &tasks[0]))
}

func (h *teammateHarness) setSuspend(t *testing.T, suspend bool) {
	t.Helper()
	teammate := h.teammate(t)
	teammate.Spec.Suspend = suspend
	require.NoError(t, h.client.Update(t.Context(), teammate))
}

func TestTeammateAcquiresExclusiveClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)

	teammate := h.teammate(t)
	require.Contains(t, teammate.Finalizers, TeammateFinalizer)
	require.Equal(t, []string{teammateActionReserve, teammateActionActivate}, h.inbox.actions)
	require.Equal(t, "agent-uid", teammate.Status.AgentUID)
	require.Equal(t, "account-uid", teammate.Status.ServiceAccountUID)
	require.Equal(t, "teammate-uid", teammate.Status.TeammateUID)
	require.EqualValues(t, 1, teammate.Status.ClaimGeneration)
	require.EqualValues(t, corev1alpha1.DefaultTeammateMaxMessagesPerSenderPerHour, h.inbox.limits.HourlyLimit)
	require.Equal(t, corev1alpha1.DefaultTeammateMaxAge, h.inbox.limits.MaxAge)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended)

	h.run(t)
	require.Len(t, h.inbox.actions, 2)
	require.Empty(t, h.tasks(t))
}

func TestTeammateReportsOrdinaryReferencesInUse(t *testing.T) {
	t.Parallel()
	reference := &corev1alpha1.AgentReference{Name: teammateTestAgent, Namespace: teammateTestNamespace}
	other := corev1alpha1.AgentReference{Name: "other"}
	suspended := true
	scan := func(edit func(*corev1alpha1.RepositoryScanSpec)) client.Object {
		object := &corev1alpha1.RepositoryScan{ObjectMeta: teammateTestMeta("scan", "scan-uid")}
		object.Namespace = "elsewhere"
		object.Spec.AnalysisAgentRef = other
		edit(&object.Spec)
		return object
	}
	producers := map[string]client.Object{
		"pending task": &corev1alpha1.Task{
			ObjectMeta: teammateTestMeta("ordinary", "ordinary-uid"), Spec: corev1alpha1.TaskSpec{AgentRef: reference},
		},
		"suspended schedule": &corev1alpha1.Task{
			ObjectMeta: teammateTestMeta("ordinary", "ordinary-uid"),
			Spec:       corev1alpha1.TaskSpec{AgentRef: reference, Schedule: "0 * * * *", Suspend: &suspended},
			Status:     corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseScheduled},
		},
		"forged turn label": &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ordinary", Namespace: teammateTestNamespace, Labels: map[string]string{TeammateTaskLabel: teammateTestName},
			},
			Spec: corev1alpha1.TaskSpec{AgentRef: reference},
		},
		"monitor": &corev1alpha1.RepositoryMonitor{
			ObjectMeta: teammateTestMeta("monitor", "monitor-uid"),
			Spec:       corev1alpha1.RepositoryMonitorSpec{Agents: corev1alpha1.RepositoryMonitorAgents{Planner: reference}},
		},
		"gateway binding": &gatewayv1alpha1.GatewayBinding{
			ObjectMeta: teammateTestMeta("binding", "binding-uid"),
			Spec:       gatewayv1alpha1.GatewayBindingSpec{AgentRef: gatewayv1alpha1.GatewayBindingReference{Name: teammateTestAgent}},
		},
		"scan analysis":   scan(func(spec *corev1alpha1.RepositoryScanSpec) { spec.AnalysisAgentRef = *reference }),
		"scan scout":      scan(func(spec *corev1alpha1.RepositoryScanSpec) { spec.ScoutAgentRef = reference }),
		"scan validation": scan(func(spec *corev1alpha1.RepositoryScanSpec) { spec.ValidationAgentRef = reference }),
		"scan patch":      scan(func(spec *corev1alpha1.RepositoryScanSpec) { spec.PatchAgentRef = reference }),
	}
	for name, producer := range producers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateHarness(t, producer)
			h.run(t)
			require.Empty(t, h.inbox.actions)
			h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonInUse)
		})
	}
}

func TestTeammateRequiresDedicatedResources(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	agent := &corev1alpha1.Agent{}
	key := client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestAgent}
	require.NoError(t, h.client.Get(t.Context(), key, agent))
	agent.Annotations = nil
	require.NoError(t, h.client.Update(t.Context(), agent))
	h.run(t)
	require.Empty(t, h.inbox.actions)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonInUse)
}

func TestTeammateReleasesPendingClaimForDelayedProducer(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.onReserve = func() {
		require.NoError(t, h.client.Create(t.Context(), &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Name: "delayed", Namespace: teammateTestNamespace},
			Spec:       corev1alpha1.TaskSpec{AgentRef: &corev1alpha1.AgentReference{Name: teammateTestAgent}},
		}))
	}
	h.run(t)
	require.Equal(t, []string{teammateActionReserve, teammateActionReleasePending}, h.inbox.actions)
	require.Nil(t, h.inbox.claim)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonInUse)
}

func TestTeammateResumesPendingClaimAfterRestart(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.fail[teammateActionActivate] = storagev1.ErrUnavailable
	h.run(t)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
	require.Equal(t, teammateClaimPending, h.inbox.claim.State)

	delete(h.inbox.fail, teammateActionActivate)
	h.run(t)
	require.Equal(t, []string{teammateActionReserve, teammateActionActivate, teammateActionActivate}, h.inbox.actions)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
}

func TestTeammateNeverPassesClaimToReplacedAgent(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)
	h.inbox.claim.AgentUID = "previous-agent-uid"
	h.inbox.queued = []string{"entry-1"}
	h.run(t)
	require.Equal(t, teammateClaimHeld, h.inbox.claim.State)
	require.Empty(t, h.tasks(t))
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonResourceReplaced)
}

func TestTeammateDispatchesOnePrivateTurn(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.queued = []string{"entry-1", "entry-2"}
	h.run(t)

	tasks := h.tasks(t)
	require.Len(t, tasks, 1)
	task := tasks[0]
	require.Equal(t, "teammate-turn-entry-1", task.Name)
	require.Equal(t, string(task.UID), h.inbox.turn.TaskUID)
	require.Equal(t, "entry-1", task.Annotations[TeammateEntryAnnotation])
	require.Equal(t, teammateTestName, task.Labels[TeammateTaskLabel])
	owner := metav1.GetControllerOf(&task)
	require.NotNil(t, owner)
	require.Equal(t, corev1alpha1.GroupVersion.String(), owner.APIVersion)
	require.Equal(t, teammateKind, owner.Kind)
	require.Equal(t, types.UID("teammate-uid"), owner.UID)
	require.Equal(t, TeammateTurnPrompt, task.Spec.Prompt)
	require.Nil(t, task.Spec.SessionRef)
	require.NotNil(t, task.Spec.AgentRuntime.AllowedTools)
	require.Equal(t, []string{teammateBrokerToolName}, task.Spec.AgentRuntime.AllowedTools)
	require.False(t, *task.Spec.AgentRuntime.AllowBash)
	require.Equal(t, corev1alpha1.DefaultTeammateTurnTimeout, task.Spec.Timeout.Duration)
	encoded, err := json.Marshal(task)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), teammateTestPrivate)
	require.Equal(t, "entry-1", h.teammate(t).Status.ActiveEntryID)

	h.run(t)
	require.Len(t, h.tasks(t), 1)

	h.setTaskPhase(t, corev1alpha1.TaskPhaseSucceeded)
	h.inbox.turn.State = teammateTurnStaged
	h.run(t)
	require.Empty(t, h.inbox.outcomes)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonTurnSettling)

	h.settled = true
	h.run(t)
	require.Equal(t, map[string]string{"entry-1": teammateOutcomeSucceeded}, h.inbox.outcomes)
	require.Equal(t, "entry-2", h.inbox.turn.EntryID)
	require.Len(t, h.tasks(t), 2)
}

func TestTeammateRecoversTaskCreatedBeforeBinding(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.queued = []string{"entry-1"}
	h.inbox.fail["turn:"+teammateTurnActionBind] = storagev1.ErrOutcomeUnknown
	h.run(t)
	tasks := h.tasks(t)
	require.Len(t, tasks, 1)
	require.Empty(t, h.inbox.turn.TaskUID)

	delete(h.inbox.fail, "turn:"+teammateTurnActionBind)
	h.run(t)
	require.Len(t, h.tasks(t), 1)
	require.Equal(t, string(tasks[0].UID), h.inbox.turn.TaskUID)
}

func TestTeammateNeverBindsForeignTask(t *testing.T) {
	t.Parallel()
	foreign := &corev1alpha1.Task{ObjectMeta: teammateTestMeta("teammate-turn-entry-1", "foreign-uid")}
	foreign.Labels = map[string]string{TeammateTaskLabel: teammateTestName}
	foreign.Annotations = map[string]string{TeammateEntryAnnotation: "entry-1"}
	h := newTeammateHarness(t, foreign)
	h.inbox.queued = []string{"entry-1"}
	h.run(t)
	require.Empty(t, h.inbox.turn.TaskUID)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonTaskConflict)
}

func TestTeammateInterruptsLostTurnOnlyAfterSettlement(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.queued = []string{"entry-1"}
	h.run(t)
	tasks := h.tasks(t)
	require.NoError(t, h.client.Delete(t.Context(), &tasks[0]))
	h.now = h.now.Add(2 * time.Hour)
	h.run(t)
	require.Empty(t, h.inbox.outcomes)
	require.Empty(t, h.tasks(t))
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonTurnSettling)

	h.settled = true
	h.run(t)
	require.Equal(t, teammateOutcomeInterrupted, h.inbox.outcomes["entry-1"])
	require.Contains(t, h.inbox.actions, "turn:"+teammateTurnActionAdopt)
	require.Empty(t, h.tasks(t))
	h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
}

func TestTeammateBlocksTurnsWithoutEligibleOwner(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)
	h.inbox.queued = []string{"entry-1"}
	h.eligible = errors.New("enrollment revoked")
	h.run(t)
	require.Nil(t, h.inbox.turn)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonOwnerNotEligible)

	h.reconciler.Hooks.Eligible = nil
	h.run(t)
	require.Nil(t, h.inbox.turn)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonEligibilityUnavailable)

	h.setSuspend(t, true)
	h.run(t)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionTrue, teammateReasonSuspended)
}

func TestTeammateSuspendDrainsBeforeReporting(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.queued = []string{"entry-1", "entry-2"}
	h.run(t)
	h.setSuspend(t, true)
	h.run(t)
	require.EqualValues(t, 1, h.inbox.claim.StopGeneration)
	require.Contains(t, h.tasks(t)[0].Annotations, labels.AnnotationCancelRequested)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)

	h.setTaskPhase(t, corev1alpha1.TaskPhaseCancelled)
	h.run(t)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)

	h.settled = true
	h.run(t)
	require.Equal(t, map[string]string{"entry-1": teammateOutcomeCancelled}, h.inbox.outcomes)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionTrue, teammateReasonSuspended)

	h.setSuspend(t, false)
	h.run(t)
	require.Equal(t, teammateClaimHeld, h.inbox.claim.State)
	require.Len(t, h.tasks(t), 1)
	h.requireCondition(t, teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended)
}

func TestDisabledTeammatesDrainWithoutAcquiring(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.reconciler.Enabled = false
	h.run(t)
	require.Empty(t, h.inbox.actions)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonDisabled)

	h.reconciler.Enabled = true
	h.run(t)
	h.reconciler.Enabled = false
	h.run(t)
	require.Equal(t, teammateClaimSuspended, h.inbox.claim.State)
}

func TestTeammateRetirementPurgesBeforeRelease(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.inbox.queued = []string{"entry-1"}
	h.run(t)
	h.recordsRemoved = false
	require.NoError(t, h.client.Delete(t.Context(), h.teammate(t)))
	h.run(t)
	require.Equal(t, teammateClaimRetiring, h.inbox.claim.State)
	require.Contains(t, h.tasks(t)[0].Annotations, labels.AnnotationCancelRequested)

	h.setTaskPhase(t, corev1alpha1.TaskPhaseCancelled)
	h.settled = true
	h.run(t)
	require.Equal(t, teammateOutcomeCancelled, h.inbox.outcomes["entry-1"])
	require.Empty(t, h.tasks(t))
	h.run(t)
	require.NotContains(t, h.inbox.actions, teammateActionPurge)

	h.recordsRemoved = true
	h.inbox.fail[teammateActionPurge] = storagev1.ErrUnavailable
	h.run(t)
	require.Contains(t, h.teammate(t).Finalizers, TeammateFinalizer)
	require.NotContains(t, h.inbox.actions, teammateActionRelease)

	delete(h.inbox.fail, teammateActionPurge)
	h.run(t)
	require.Nil(t, h.inbox.claim)
	require.Equal(t, []string{teammateActionPurge, teammateActionRelease}, h.inbox.actions[len(h.inbox.actions)-2:])
	key := client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestName}
	require.True(t, apierrors.IsNotFound(h.client.Get(t.Context(), key, &corev1alpha1.Teammate{})))
	key.Name = teammateTestAgent
	require.NoError(t, h.client.Get(t.Context(), key, &corev1alpha1.Agent{}))
	require.NoError(t, h.client.Get(t.Context(), key, &corev1.ServiceAccount{}))
}

func TestTeammateRetirementFinishesAfterReleasedClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)
	require.NoError(t, h.client.Delete(t.Context(), h.teammate(t)))
	h.inbox.fail[teammateActionRelease] = storagev1.ErrUnavailable
	h.run(t)
	h.requireCondition(t, teammateConditionRecordsPurged, metav1.ConditionTrue, teammateReasonRecordsPurged)
	h.inbox.claim = nil
	h.inbox.actions = nil
	h.run(t)
	require.Empty(t, h.inbox.actions)
	key := client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestName}
	require.True(t, apierrors.IsNotFound(h.client.Get(t.Context(), key, &corev1alpha1.Teammate{})))
}

func TestTeammateKeepsFinalizerWithoutStore(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)
	h.reconciler.Inbox = nil
	require.NoError(t, h.client.Delete(t.Context(), h.teammate(t)))
	h.run(t)
	require.Contains(t, h.teammate(t).Finalizers, TeammateFinalizer)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
}

func TestTeammateQueuesEachScheduledWakeOnce(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	teammate := h.teammate(t)
	teammate.Spec.Wake.Schedule = "0 * * * *"
	teammate.Spec.Wake.TimeZone = "UTC"
	require.NoError(t, h.client.Update(t.Context(), teammate))
	h.run(t)
	require.Empty(t, h.inbox.inputs)

	h.now = time.Date(2026, 12, 14, 9, 0, 5, 0, time.UTC)
	h.run(t)
	h.run(t)
	require.Len(t, h.inbox.inputs, 1)
	wake := h.inbox.inputs[0]
	nominal := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	require.Equal(t, teammateInputWake, wake.Kind)
	require.Empty(t, wake.Key)
	require.True(t, nominal.Equal(wake.ScheduledAt))
	require.True(t, nominal.Equal(h.teammate(t).Status.LastWakeTime.Time))
	h.requireCondition(t, teammateConditionWake, metav1.ConditionTrue, teammateReasonWakeQueued)
}

func TestTeammateRecordsSkippedWakeWithoutRetrying(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	teammate := h.teammate(t)
	teammate.Spec.Wake.Schedule = "0 * * * *"
	require.NoError(t, h.client.Update(t.Context(), teammate))
	h.run(t)
	h.inbox.actions = nil
	h.inbox.fail["admit"] = storagev1.ErrCapacity
	h.now = time.Date(2026, 12, 14, 9, 0, 5, 0, time.UTC)
	h.run(t)
	h.run(t)
	require.Equal(t, []string{"admit"}, h.inbox.actions)
	h.requireCondition(t, teammateConditionWake, metav1.ConditionFalse, teammateReasonWakeLimited)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
}

func TestTeammateWakeDueSkipsMissedInstants(t *testing.T) {
	t.Parallel()
	schedule, location, err := ParseTeammateSchedule("0 * * * *", "UTC")
	require.NoError(t, err)
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, location)
	}
	cases := []struct {
		name        string
		anchor, now time.Time
		due         time.Time
		missed      bool
	}{
		{name: "not due", anchor: at(8, 10, 0), now: at(8, 50, 0)},
		{name: "due", anchor: at(8, 10, 0), now: at(9, 0, 30), due: at(9, 0, 0)},
		{name: "already queued", anchor: at(9, 0, 0), now: at(9, 0, 30)},
		{name: "missed", anchor: at(8, 10, 0), now: at(9, 30, 0), missed: true},
		{name: "missed earlier and due", anchor: at(6, 10, 0), now: at(9, 0, 30), due: at(9, 0, 0), missed: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			due, next, missed := teammateWakeDue(schedule, test.anchor, test.now)
			require.True(t, test.due.Equal(due), "due = %s", due)
			require.Equal(t, test.missed, missed)
			require.True(t, next.After(test.now))
		})
	}
}

func TestParseTeammateScheduleChecksCalendarDates(t *testing.T) {
	t.Parallel()
	_, _, err := ParseTeammateSchedule("0 0 31 2 *", "UTC")
	require.ErrorContains(t, err, "never matches a date")
	_, _, err = ParseTeammateSchedule("0 0 29 2 *", "UTC")
	require.NoError(t, err)
}

func TestParseTeammateScheduleRejectsAmbiguousTimes(t *testing.T) {
	t.Parallel()
	for _, expression := range []string{"@every 5m", "CRON_TZ=UTC 0 * * * *", "not a schedule"} {
		_, _, err := ParseTeammateSchedule(expression, "UTC")
		require.Error(t, err, expression)
	}
	_, _, err := ParseTeammateSchedule("0 * * * *", "Not/AZone")
	require.Error(t, err)
}

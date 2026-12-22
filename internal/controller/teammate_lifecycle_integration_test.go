package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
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

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateLifecycleNamespace = "default"
	teammateLifecycleName      = "installation"
	teammateLifecycleUID       = "teammate-1"
	teammateLifecycleAgent     = "installation-reader"
	teammateLifecycleCharter   = "Report failures."
	teammateLifecycleQuestion  = "Which failures started after the deployment?"
	teammateLifecycleReply     = "Only the image build."

	teammateLifecycleMessage   = "message"
	teammateLifecycleNotice    = "notice"
	teammateLifecycleSuspended = "Suspended"
	teammateLifecycleBound     = "Bound"
	teammateLifecycleBegin     = "begin"
	teammateLifecycleReplay    = "replay"
	teammateLifecycleStage     = "stage"
)

type teammateLifecycleEpochs struct {
	fence store.ControllerEpochFence
	hold  func() error
}

func (e teammateLifecycleEpochs) CurrentFence(context.Context) (store.ControllerEpochFence, error) {
	return e.fence, nil
}

func (e teammateLifecycleEpochs) AdmitWork(ctx context.Context, create func(context.Context) error) error {
	if err := e.hold(); err != nil {
		return err
	}
	return create(ctx)
}

type teammateLifecycleFault struct {
	operation string
	committed bool
	err       error
}

type teammateLifecycleInbox struct {
	storagev1.TeammateInboxStore
	mu    sync.Mutex
	fault *teammateLifecycleFault
}

func (i *teammateLifecycleInbox) inject(operation string, committed bool, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.fault = &teammateLifecycleFault{operation: operation, committed: committed, err: err}
}

func (i *teammateLifecycleInbox) pending() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fault != nil
}

func (i *teammateLifecycleInbox) take(operation string) *teammateLifecycleFault {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fault == nil || i.fault.operation != operation {
		return nil
	}
	fault := i.fault
	i.fault = nil
	return fault
}

func callTeammateLifecycleInbox[T any](i *teammateLifecycleInbox, operation string, call func() (T, error)) (T, error) {
	var zero T
	fault := i.take(operation)
	if fault != nil && !fault.committed {
		return zero, fault.err
	}
	value, err := call()
	if fault != nil && err == nil {
		return zero, fault.err
	}
	return value, err
}

func (i *teammateLifecycleInbox) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	return callTeammateLifecycleInbox(i, request.Action, func() (storagev1.TeammateClaim, error) {
		return i.TeammateInboxStore.ReconcileTeammateClaim(ctx, request)
	})
}

func (i *teammateLifecycleInbox) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	return callTeammateLifecycleInbox(i, "turn:"+request.Action, func() (storagev1.TeammateTurn, error) {
		return i.TeammateInboxStore.AdvanceTeammateTurn(ctx, request)
	})
}

func (*teammateLifecycleInbox) ListTeammateMessages(context.Context, storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	return storagev1.TeammatePage{}, errors.New("the controller must not list private messages")
}

type teammateLifecycleHarness struct {
	t              *testing.T
	path           string
	db             *sql.DB
	store          *sqlite.Store
	fence          store.ControllerEpochFence
	client         client.Client
	inbox          *teammateLifecycleInbox
	reconciler     *TeammateReconciler
	uid            string
	nominal        time.Time
	now            time.Time
	settled        bool
	recordsRemoved bool
	hold           error
	soul           string
}

func newTeammateLifecycleObject(name, uid string, created time.Time) *corev1alpha1.Teammate {
	teammate := &corev1alpha1.Teammate{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: teammateLifecycleNamespace, UID: types.UID(uid), Generation: 1,
		CreationTimestamp: metav1.NewTime(created),
	}}
	teammate.Spec.Owner = corev1alpha1.TeammateOwner{Issuer: "https://login.example.org", Subject: "4127"}
	teammate.Spec.AgentRef.Name = teammateLifecycleAgent
	teammate.Spec.ServiceAccountName = teammateLifecycleAgent
	teammate.Spec.Charter = corev1alpha1.TeammateCharter{
		ConfigMapRef: corev1alpha1.TeammateConfigMapReference{Name: "installation-charter", Key: "charter.md"},
		Digest:       store.CanonicalBytesDigest([]byte(teammateLifecycleCharter)),
	}
	corev1alpha1.DefaultTeammateSpec(&teammate.Spec)
	return teammate
}

func newTeammateLifecycleHarness(t *testing.T, extra ...client.Object) *teammateLifecycleHarness {
	t.Helper()
	nominal := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	h := &teammateLifecycleHarness{
		t: t, path: filepath.Join(t.TempDir(), "teammates.db"), uid: teammateLifecycleUID,
		nominal: nominal, now: nominal.Add(-10 * time.Second), recordsRemoved: true,
		inbox: &teammateLifecycleInbox{},
	}
	dedicated := map[string]string{TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
	agent := &corev1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{
		Name: teammateLifecycleAgent, Namespace: teammateLifecycleNamespace, UID: "agent-1", Annotations: dedicated,
	}}
	agent.Spec.Runtime = &corev1alpha1.AgentCLIRuntime{Type: corev1alpha1.AgentRuntimeClaude}
	mountToken := false
	account := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name: teammateLifecycleAgent, Namespace: teammateLifecycleNamespace, UID: "account-1", Annotations: dedicated,
		},
		AutomountServiceAccountToken: &mountToken,
	}
	charter := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "installation-charter", Namespace: teammateLifecycleNamespace, UID: "charter-1"},
		Data:       map[string]string{"charter.md": teammateLifecycleCharter},
	}
	teammate := newTeammateLifecycleObject(teammateLifecycleName, teammateLifecycleUID, nominal.Add(-time.Hour))

	var created atomic.Int64
	h.client = fake.NewClientBuilder().WithScheme(newGatewayBindingTestScheme(t)).
		WithStatusSubresource(&corev1alpha1.Teammate{}, &corev1alpha1.Task{}).
		WithObjects(append([]client.Object{agent, account, charter, teammate}, extra...)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if object.GetUID() == "" {
					object.SetUID(types.UID(fmt.Sprintf("task-uid-%d", created.Add(1))))
				}
				return c.Create(ctx, object, opts...)
			},
		}).Build()
	h.open()
	return h
}

func (h *teammateLifecycleHarness) open() {
	h.t.Helper()
	db, err := sqlite.NewDB(h.path)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = db.Close() })
	h.db, h.store = db, sqlite.NewStore(db, h.path)
	h.inbox.TeammateInboxStore = h.store
	h.takeOver()
}

func (h *teammateLifecycleHarness) restart() {
	h.t.Helper()
	require.NoError(h.t, h.db.Close())
	h.open()
}

func (h *teammateLifecycleHarness) takeOver() {
	h.t.Helper()
	epoch := h.fence.Epoch + 1
	info, err := h.store.Describe(h.t.Context())
	require.NoError(h.t, err)
	fence := store.ControllerEpochFence{
		Name: store.DefaultControllerEpochName, Epoch: epoch, HolderID: fmt.Sprintf("controller-%d", epoch),
	}
	_, err = h.store.AdvanceControllerEpoch(h.t.Context(), storagev1.AdvanceControllerEpochRequest{
		DatasetID: info.DatasetID, InstallationID: "installation",
		Epoch: store.ControllerEpoch{
			Name: fence.Name, Epoch: fence.Epoch, HolderID: fence.HolderID, Version: fence.Epoch,
			RequestDigest: store.CanonicalBytesDigest([]byte(fence.HolderID)), AcquiredAt: h.nominal, UpdatedAt: h.nominal,
		},
	})
	require.NoError(h.t, err)
	h.fence = fence
	h.reconciler = &TeammateReconciler{
		Client: h.client, Inbox: h.inbox, Enabled: true,
		Epochs: teammateLifecycleEpochs{fence: fence, hold: func() error { return h.hold }},
		Now:    func() time.Time { return h.now },
		Hooks: TeammateHooks{
			Eligible:     func(context.Context, *corev1alpha1.Teammate) error { return nil },
			RuntimeReady: func(context.Context, *corev1alpha1.Teammate, *corev1alpha1.Agent) error { return nil },
			TurnSettled: func(context.Context, *corev1alpha1.Teammate, storagev1.TeammateTurn, *corev1alpha1.Task) (bool, error) {
				return h.settled, nil
			},
			RecordsRemoved: func(context.Context, *corev1alpha1.Teammate) (bool, error) { return h.recordsRemoved, nil },
		},
	}
}

func teammateLifecycleRequest(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: teammateLifecycleNamespace, Name: name}}
}

func (h *teammateLifecycleHarness) run() {
	h.t.Helper()
	_, err := h.reconciler.Reconcile(h.t.Context(), teammateLifecycleRequest(teammateLifecycleName))
	require.NoError(h.t, err)
}

func (h *teammateLifecycleHarness) inspect(uid string) (storagev1.TeammateClaim, error) {
	return h.store.ReconcileTeammateClaim(h.t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: teammateLifecycleNamespace, UID: uid}, Action: teammateActionInspect,
	})
}

func (h *teammateLifecycleHarness) claim() storagev1.TeammateClaim {
	h.t.Helper()
	claim, err := h.inspect(h.uid)
	require.NoError(h.t, err)
	return claim
}

func (h *teammateLifecycleHarness) scope() storagev1.TeammateScope {
	h.t.Helper()
	return storagev1.TeammateScope{
		Namespace: teammateLifecycleNamespace, UID: h.uid, Issuer: "https://login.example.org", Subject: "4127",
		Generation: h.claim().Generation, Fence: h.fence,
	}
}

func (h *teammateLifecycleHarness) send(key, text string) (storagev1.TeammateReceipt, error) {
	h.t.Helper()
	return h.store.AdmitTeammateInput(h.t.Context(), storagev1.TeammateInput{
		TeammateScope: h.scope(), Kind: teammateLifecycleMessage, Key: key, Text: text,
	})
}

func (h *teammateLifecycleHarness) mustSend(key, text string) storagev1.TeammateReceipt {
	h.t.Helper()
	receipt, err := h.send(key, text)
	require.NoError(h.t, err)
	return receipt
}

func (h *teammateLifecycleHarness) list() ([]storagev1.TeammateMessage, error) {
	h.t.Helper()
	page, err := h.store.ListTeammateMessages(h.t.Context(), storagev1.TeammatePageRequest{TeammateScope: h.scope(), Limit: 200})
	return page.Messages, err
}

func (h *teammateLifecycleHarness) messages() []storagev1.TeammateMessage {
	h.t.Helper()
	messages, err := h.list()
	require.NoError(h.t, err)
	return messages
}

func teammateLifecycleTexts(messages []storagev1.TeammateMessage) []string {
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		texts = append(texts, message.Text)
	}
	return texts
}

func (h *teammateLifecycleHarness) advanceTurn(
	turn storagev1.TeammateTurn, action string, change func(*storagev1.TeammateTurnRequest),
) (storagev1.TeammateTurn, error) {
	h.t.Helper()
	request := storagev1.TeammateTurnRequest{
		TeammateScope: h.scope(), Action: action,
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
	if change != nil {
		change(&request)
	}
	return h.store.AdvanceTeammateTurn(h.t.Context(), request)
}

func (h *teammateLifecycleHarness) mustAdvance(
	turn storagev1.TeammateTurn, action string, change func(*storagev1.TeammateTurnRequest),
) storagev1.TeammateTurn {
	h.t.Helper()
	next, err := h.advanceTurn(turn, action, change)
	require.NoError(h.t, err, action)
	return next
}

func (h *teammateLifecycleHarness) turn() storagev1.TeammateTurn {
	h.t.Helper()
	return h.mustAdvance(storagev1.TeammateTurn{}, teammateTurnActionInspect, nil)
}

func (h *teammateLifecycleHarness) beginTurn() (storagev1.TeammateTurn, []string) {
	h.t.Helper()
	bound := h.turn()
	require.Equal(h.t, teammateLifecycleBound, bound.State)
	h.setTaskPhase(bound.TaskName, corev1alpha1.TaskPhaseRunning)
	running := h.mustAdvance(bound, teammateLifecycleBegin, func(request *storagev1.TeammateTurnRequest) {
		request.AttemptID = "attempt-" + bound.EntryID
		request.CharterDigest = store.CanonicalBytesDigest([]byte(teammateLifecycleCharter))
		request.SoulDigest = agentcontext.Digest(h.soul)
	})
	replay := h.mustAdvance(running, teammateLifecycleReplay, nil)
	return running, teammateLifecycleTexts(replay.Messages)
}

func (h *teammateLifecycleHarness) stageReply(turn storagev1.TeammateTurn, reply string) storagev1.TeammateTurn {
	h.t.Helper()
	return h.mustAdvance(turn, teammateLifecycleStage, func(request *storagev1.TeammateTurnRequest) { request.Reply = reply })
}

func (h *teammateLifecycleHarness) tasks() []corev1alpha1.Task {
	h.t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(h.t, h.client.List(h.t.Context(), tasks))
	return tasks.Items
}

func (h *teammateLifecycleHarness) task(name string) *corev1alpha1.Task {
	h.t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(h.t, h.client.Get(h.t.Context(), client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: name}, task))
	return task
}

func (h *teammateLifecycleHarness) setTaskPhase(name string, phase corev1alpha1.TaskPhase) {
	h.t.Helper()
	task := h.task(name)
	task.Status.Phase = phase
	require.NoError(h.t, h.client.Status().Update(h.t.Context(), task))
}

func (h *teammateLifecycleHarness) get(name string) (*corev1alpha1.Teammate, error) {
	teammate := &corev1alpha1.Teammate{}
	err := h.client.Get(h.t.Context(), client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: name}, teammate)
	return teammate, err
}

func (h *teammateLifecycleHarness) teammate() *corev1alpha1.Teammate {
	h.t.Helper()
	teammate, err := h.get(teammateLifecycleName)
	require.NoError(h.t, err)
	return teammate
}

func (h *teammateLifecycleHarness) updateSpec(change func(*corev1alpha1.TeammateSpec)) {
	h.t.Helper()
	teammate := h.teammate()
	change(&teammate.Spec)
	teammate.Generation++
	require.NoError(h.t, h.client.Update(h.t.Context(), teammate))
}

func (h *teammateLifecycleHarness) requireCondition(conditionType string, status metav1.ConditionStatus, reason string) {
	h.t.Helper()
	teammate := h.teammate()
	condition := meta.FindStatusCondition(teammate.Status.Conditions, conditionType)
	require.NotNil(h.t, condition, conditionType)
	require.Equal(h.t, status, condition.Status, condition.Message)
	require.Equal(h.t, reason, condition.Reason, condition.Message)
	require.Equal(h.t, teammate.Generation, condition.ObservedGeneration)
}

func (h *teammateLifecycleHarness) exec(query string, args ...any) {
	h.t.Helper()
	_, err := h.db.ExecContext(h.t.Context(), query, args...)
	require.NoError(h.t, err)
}

func (h *teammateLifecycleHarness) count(query string, args ...any) int {
	h.t.Helper()
	var count int
	require.NoError(h.t, h.db.QueryRowContext(h.t.Context(), query, args...).Scan(&count))
	return count
}

func (h *teammateLifecycleHarness) privateTables() []string {
	h.t.Helper()
	rows, err := h.db.QueryContext(h.t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table'
		AND name GLOB 'teammate_*' AND name NOT IN ('teammate_claims', 'teammate_generations')`)
	require.NoError(h.t, err)
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(h.t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(h.t, rows.Err())
	require.NotEmpty(h.t, tables)
	return tables
}

func (h *teammateLifecycleHarness) privateRows(uid string) int {
	h.t.Helper()
	total := 0
	for _, table := range h.privateTables() {
		total += h.count(`SELECT COUNT(*) FROM `+table+` WHERE teammate_uid = ?`, uid)
	}
	return total
}

func (h *teammateLifecycleHarness) requireNoPublicCopy(private ...string) {
	h.t.Helper()
	for _, table := range []string{
		"sessions", "session_messages", "session_turns", "results", "prompt_result_receipts",
		"operation_receipts", "execution_events", "gateway_events", "gateway_deliveries",
	} {
		require.Zero(h.t, h.count(`SELECT COUNT(*) FROM `+table), table)
	}
	visible, err := json.Marshal(map[string]any{"teammate": h.teammate(), "tasks": h.tasks()})
	require.NoError(h.t, err)
	for _, text := range private {
		require.NotContains(h.t, string(visible), text)
	}
}

func (h *teammateLifecycleHarness) requireClosed() {
	h.t.Helper()
	_, err := h.list()
	require.ErrorIs(h.t, err, storagev1.ErrNotFound)
	_, err = h.send("closed", "sent during deletion")
	require.ErrorIs(h.t, err, storagev1.ErrNotFound)
	require.Contains(h.t, h.teammate().Finalizers, TeammateFinalizer)
}

func TestTeammateLifecycleDeliversOnePrivateReply(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	claim := h.claim()
	require.Equal(t, storagev1.TeammateClaim{
		UID: h.uid, AgentUID: "agent-1", ServiceAccountUID: "account-1", State: teammateClaimHeld,
		Generation: 1, StopGeneration: 1,
	}, claim)
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	h.run()
	require.Equal(t, claim, h.claim())
	require.Empty(t, h.tasks())

	receipt := h.mustSend("question", teammateLifecycleQuestion)
	require.Equal(t, receipt, h.mustSend("question", teammateLifecycleQuestion))
	h.run()
	turn := h.turn()
	require.Equal(t, receipt.EntryID, turn.EntryID)
	require.Equal(t, receipt.EntryID, h.teammate().Status.ActiveEntryID)
	task := h.task(turn.TaskName)
	require.Equal(t, string(task.UID), turn.TaskUID)
	require.Equal(t, receipt.EntryID, task.Annotations[TeammateEntryAnnotation])
	require.Equal(t, teammateLifecycleName, task.Labels[TeammateTaskLabel])
	require.Equal(t, TeammateTurnPrompt, task.Spec.Prompt)
	require.Nil(t, task.Spec.SessionRef)
	owner := metav1.GetControllerOf(task)
	require.NotNil(t, owner)
	require.Equal(t, corev1alpha1.GroupVersion.String(), owner.APIVersion)
	require.Equal(t, teammateKind, owner.Kind)
	require.Equal(t, types.UID(h.uid), owner.UID)

	running, replay := h.beginTurn()
	require.Equal(t, []string{teammateLifecycleQuestion}, replay)
	h.stageReply(running, teammateLifecycleReply)
	h.run()
	require.Len(t, h.tasks(), 1)
	require.Equal(t, []string{teammateLifecycleQuestion}, teammateLifecycleTexts(h.messages()))

	h.setTaskPhase(turn.TaskName, corev1alpha1.TaskPhaseSucceeded)
	h.run()
	require.Equal(t, []string{teammateLifecycleQuestion}, teammateLifecycleTexts(h.messages()))
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonTurnSettling)

	h.settled = true
	h.run()
	h.run()
	messages := h.messages()
	require.Equal(t, []string{teammateLifecycleQuestion, teammateLifecycleReply}, teammateLifecycleTexts(messages))
	require.Equal(t, receipt.EntryID, messages[1].EntryID)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: receipt.EntryID, State: teammateOutcomeSucceeded},
		h.mustSend("question", teammateLifecycleQuestion))
	require.Len(t, h.tasks(), 1)
	status := h.teammate().Status
	require.Empty(t, status.ActiveEntryID)
	require.Zero(t, status.Queued)
	require.EqualValues(t, 1, status.Epoch)
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	h.requireNoPublicCopy(teammateLifecycleQuestion, teammateLifecycleReply)
}

func TestTeammateLifecycleSerializesConcurrentSendsAndWake(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.settled = true
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Schedule = "0 * * * *" })
	h.run()
	h.now = h.nominal.Add(5 * time.Second)

	scope := h.scope()
	receipts := make([]storagev1.TeammateReceipt, 6)
	sendErrs := make([]error, len(receipts))
	reconcileErrs := make([]error, 2)
	var group sync.WaitGroup
	for i := range receipts {
		group.Go(func() {
			receipts[i], sendErrs[i] = h.store.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{
				TeammateScope: scope, Kind: teammateLifecycleMessage,
				Key: fmt.Sprintf("key-%d", i/2), Text: fmt.Sprintf("question %d", i/2),
			})
		})
	}
	for i := range reconcileErrs {
		group.Go(func() {
			_, reconcileErrs[i] = h.reconciler.Reconcile(t.Context(), teammateLifecycleRequest(teammateLifecycleName))
		})
	}
	group.Wait()
	for _, err := range append(sendErrs, reconcileErrs...) {
		require.NoError(t, err)
	}
	for i := 0; i < len(receipts); i += 2 {
		require.Equal(t, receipts[i].EntryID, receipts[i+1].EntryID)
	}

	h.run()
	claim := h.claim()
	require.EqualValues(t, 1, claim.Epoch)
	require.EqualValues(t, 3, claim.Queued)
	require.NotEmpty(t, claim.ActiveEntryID)
	require.Len(t, h.tasks(), 1)
	inputs := h.messages()
	require.Len(t, inputs, 4)

	wakes := 0
	history := make([]string, 0, 2*len(inputs))
	for i, input := range inputs {
		require.EqualValues(t, i+1, input.Order)
		if input.Kind == teammateInputWake {
			wakes++
		}
		require.Len(t, h.tasks(), i+1)
		running, replay := h.beginTurn()
		require.Equal(t, input.EntryID, running.EntryID)
		history = append(history, input.Text)
		require.Equal(t, history, replay)
		reply := fmt.Sprintf("answer %d", i)
		history = append(history, reply)
		h.stageReply(running, reply)
		h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)
		h.run()
	}
	require.Equal(t, 1, wakes)
	h.run()
	claim = h.claim()
	require.Empty(t, claim.ActiveEntryID)
	require.Zero(t, claim.Queued)
	require.EqualValues(t, 1, claim.Epoch)
	require.Len(t, h.tasks(), len(inputs))
	require.Len(t, h.messages(), 2*len(inputs))
	last := h.teammate().Status.LastWakeTime
	require.NotNil(t, last)
	require.True(t, h.nominal.Equal(last.Time))
}

func TestTeammateLifecycleRecoversUnknownOutcomesAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{
		teammateActionReserve, teammateActionActivate,
		"turn:" + teammateTurnActionClaim, "turn:" + teammateTurnActionBind, "turn:" + teammateTurnActionFinish,
	} {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s committed=%t", operation, committed), func(t *testing.T) {
				t.Parallel()
				h := newTeammateLifecycleHarness(t)
				h.settled = true
				h.inbox.inject(operation, committed, storagev1.ErrOutcomeUnknown)
				reconcileAcrossRestart := func() {
					before := h.inbox.pending()
					h.run()
					if before && !h.inbox.pending() {
						h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
					}
					h.restart()
					h.run()
				}

				reconcileAcrossRestart()
				require.Equal(t, teammateClaimHeld, h.claim().State)
				receipt := h.mustSend("question", teammateLifecycleQuestion)
				reconcileAcrossRestart()
				require.Len(t, h.tasks(), 1)
				running, replay := h.beginTurn()
				require.Equal(t, receipt.EntryID, running.EntryID)
				require.Equal(t, string(h.tasks()[0].UID), running.TaskUID)
				require.Equal(t, []string{teammateLifecycleQuestion}, replay)
				h.stageReply(running, teammateLifecycleReply)
				h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)
				reconcileAcrossRestart()

				require.False(t, h.inbox.pending())
				require.Equal(t, []string{teammateLifecycleQuestion, teammateLifecycleReply}, teammateLifecycleTexts(h.messages()))
				require.Len(t, h.tasks(), 1)
				claim := h.claim()
				require.EqualValues(t, 1, claim.Generation)
				require.Empty(t, claim.ActiveEntryID)
				require.Zero(t, claim.Queued)
				h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
			})
		}
	}
}

func TestTeammateLifecycleSuccessorAdoptsExpiredStagedTurn(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.settled = true
	h.run()
	h.mustSend("question", teammateLifecycleQuestion)
	h.run()
	running, _ := h.beginTurn()
	staged := h.stageReply(running, teammateLifecycleReply)
	h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)

	replaced := h.reconciler
	h.takeOver()
	successor := h.reconciler
	h.reconciler = replaced
	h.run()
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonControllerNotReady)
	require.Equal(t, []string{teammateLifecycleQuestion}, teammateLifecycleTexts(h.messages()))

	h.exec(`UPDATE teammate_entries SET lease_until_ns = ? WHERE teammate_uid = ? AND entry_id = ?`,
		h.now.Add(-time.Minute).UnixNano(), h.uid, staged.EntryID)
	h.reconciler = successor
	h.run()
	require.Equal(t, []string{teammateLifecycleQuestion, teammateLifecycleReply}, teammateLifecycleTexts(h.messages()))
	require.Len(t, h.tasks(), 1)
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	_, err := h.advanceTurn(staged, teammateTurnActionFinish, func(request *storagev1.TeammateTurnRequest) {
		request.Outcome = teammateOutcomeSucceeded
	})
	require.ErrorIs(t, err, storagev1.ErrConflict)
}

func TestTeammateLifecycleStorageHoldStopsTaskCreation(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	receipt := h.mustSend("question", teammateLifecycleQuestion)
	h.hold = storagev1.ErrNotReady
	h.run()
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonStorageHeld)
	require.Empty(t, h.tasks())
	claimed := h.turn()
	require.Equal(t, teammateTurnClaimed, claimed.State)

	h.hold = nil
	h.run()
	require.Len(t, h.tasks(), 1)
	bound := h.turn()
	require.Equal(t, receipt.EntryID, bound.EntryID)
	require.Equal(t, claimed.TaskName, bound.TaskName)
	require.Equal(t, claimed.ClaimGeneration, bound.ClaimGeneration)
	require.Equal(t, teammateLifecycleBound, bound.State)
}

func TestTeammateLifecycleSuspendSettlesActiveAndPendingWork(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Schedule = "0 * * * *" })
	h.run()
	active := h.mustSend("active", teammateLifecycleQuestion)
	h.run()
	running, _ := h.beginTurn()
	h.now = h.nominal.Add(5 * time.Second)
	h.run()
	require.EqualValues(t, 1, h.claim().Queued)
	waiting := h.mustSend("waiting", "waiting question")
	staged := h.stageReply(running, "late answer")

	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = true })
	h.run()
	claim := h.claim()
	require.Equal(t, teammateClaimSuspended, claim.State)
	require.Equal(t, active.EntryID, claim.ActiveEntryID)
	require.Zero(t, claim.Queued)
	require.Greater(t, claim.StopGeneration, running.StopGeneration)
	require.Contains(t, h.task(running.TaskName).Annotations, labels.AnnotationCancelRequested)
	h.requireCondition(teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonTurnSettling)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: waiting.EntryID, State: teammateLifecycleSuspended},
		h.mustSend("waiting", "waiting question"))
	require.Equal(t, teammateLifecycleSuspended, h.mustSend("during", "sent while suspended").State)
	_, err := h.advanceTurn(running, teammateLifecycleStage, func(request *storagev1.TeammateTurnRequest) {
		request.Reply = "late answer"
	})
	require.ErrorIs(t, err, storagev1.ErrConflict)

	h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)
	h.restart()
	h.run()
	h.requireCondition(teammateConditionSuspended, metav1.ConditionUnknown, teammateReasonDraining)
	h.settled = true
	h.run()
	h.requireCondition(teammateConditionSuspended, metav1.ConditionTrue, teammateReasonSuspended)
	require.Empty(t, h.claim().ActiveEntryID)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: active.EntryID, State: teammateOutcomeCancelled},
		h.mustSend("active", teammateLifecycleQuestion))
	_, err = h.advanceTurn(staged, teammateTurnActionFinish, func(request *storagev1.TeammateTurnRequest) {
		request.Outcome = teammateOutcomeSucceeded
	})
	require.ErrorIs(t, err, storagev1.ErrConflict)

	h.now = h.nominal.Add(time.Hour + 5*time.Second)
	h.run()
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = false })
	h.run()
	h.run()
	claim = h.claim()
	require.Equal(t, teammateClaimHeld, claim.State)
	require.Zero(t, claim.Queued)
	require.Empty(t, claim.ActiveEntryID)
	require.Len(t, h.tasks(), 1)
	h.requireCondition(teammateConditionSuspended, metav1.ConditionFalse, teammateReasonNotSuspended)

	h.mustSend("fresh", "fresh question")
	h.run()
	_, replay := h.beginTurn()
	require.Equal(t, []string{"fresh question"}, replay)
	wakes, notices := 0, 0
	for _, message := range h.messages() {
		require.NotEqual(t, "late answer", message.Text)
		if message.Kind == teammateInputWake {
			wakes++
		}
		if message.EntryID == waiting.EntryID && message.Kind == teammateLifecycleNotice {
			notices++
		}
	}
	require.Equal(t, 1, wakes)
	require.Equal(t, 1, notices)
}

func TestTeammateLifecycleDeletionResumesAcrossRestarts(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.recordsRemoved = false
	h.run()
	h.mustSend("active", teammateLifecycleQuestion)
	h.run()
	running, _ := h.beginTurn()
	staged := h.stageReply(running, teammateLifecycleReply)
	h.mustSend("waiting", "waiting question")
	old := h.scope()

	require.NoError(t, h.client.Delete(t.Context(), h.teammate()))
	h.run()
	claim := h.claim()
	require.Equal(t, teammateClaimRetiring, claim.State)
	require.Equal(t, running.EntryID, claim.ActiveEntryID)
	require.Zero(t, claim.Queued)
	require.Contains(t, h.task(running.TaskName).Annotations, labels.AnnotationCancelRequested)
	h.requireClosed()

	h.restart()
	_, err := h.store.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{
		TeammateScope: old, Kind: teammateLifecycleMessage, Key: "stale", Text: "stale controller",
	})
	require.ErrorIs(t, err, storagev1.ErrFenced)
	h.requireClosed()
	h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseCancelled)
	h.run()
	require.Equal(t, running.EntryID, h.claim().ActiveEntryID)
	h.settled = true
	h.run()
	require.Empty(t, h.claim().ActiveEntryID)
	require.Empty(t, h.tasks())
	h.run()
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonRetiring)
	require.Positive(t, h.privateRows(h.uid))
	h.requireClosed()

	h.exec(`DELETE FROM teammate_entries WHERE teammate_uid = ?`, h.uid)
	h.exec(`INSERT INTO teammate_stages
		(namespace, teammate_uid, entry_id, attempt_id, claim_generation, body, created_at_ns) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		teammateLifecycleNamespace, h.uid, staged.EntryID, staged.AttemptID, staged.ClaimGeneration,
		teammateLifecycleReply, h.now.UnixNano())
	h.restart()
	h.requireClosed()
	h.recordsRemoved = true
	h.inbox.inject(teammateActionRelease, false, storagev1.ErrUnavailable)
	h.run()
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
	require.Zero(t, h.privateRows(h.uid))
	require.Equal(t, teammateClaimRetiring, h.claim().State)
	h.requireClosed()

	h.restart()
	h.inbox.inject(teammateActionRelease, true, storagev1.ErrOutcomeUnknown)
	h.run()
	require.Contains(t, h.teammate().Finalizers, TeammateFinalizer)
	_, err = h.inspect(h.uid)
	require.ErrorIs(t, err, storagev1.ErrNotFound)
	h.restart()
	h.run()
	_, err = h.get(teammateLifecycleName)
	require.True(t, apierrors.IsNotFound(err))
	agentKey := client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: teammateLifecycleAgent}
	require.NoError(t, h.client.Get(t.Context(), agentKey, &corev1alpha1.Agent{}))
	require.NoError(t, h.client.Get(t.Context(), agentKey, &corev1.ServiceAccount{}))

	h.uid = "teammate-2"
	require.NoError(t, h.client.Create(t.Context(), newTeammateLifecycleObject(teammateLifecycleName, h.uid, h.now)))
	h.run()
	replacement := h.claim()
	require.Equal(t, teammateClaimHeld, replacement.State)
	require.Greater(t, replacement.Generation, old.Generation)
	require.Empty(t, h.messages())

	old.Fence = h.fence
	complete := func(scope storagev1.TeammateScope) error {
		_, err := h.advanceTurn(staged, teammateTurnActionFinish, func(request *storagev1.TeammateTurnRequest) {
			request.TeammateScope, request.Outcome = scope, teammateOutcomeSucceeded
		})
		return err
	}
	require.ErrorIs(t, complete(old), storagev1.ErrNotFound)
	forged := old
	forged.UID = h.uid
	require.ErrorIs(t, complete(forged), storagev1.ErrConflict)
	_, err = h.store.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: old, Action: teammateActionRelease,
	})
	require.NoError(t, err)
	require.Equal(t, replacement, h.claim())
}

func TestTeammateLifecycleContendersNeverShareResources(t *testing.T) {
	t.Parallel()
	const otherName, otherUID = "platform", "teammate-2"
	h := newTeammateLifecycleHarness(t, newTeammateLifecycleObject(otherName, otherUID, time.Now().Add(-time.Hour)))
	names := []string{teammateLifecycleName, otherName}
	uids := []string{teammateLifecycleUID, otherUID}
	errs := make([]error, len(names))
	var group sync.WaitGroup
	for i, name := range names {
		group.Go(func() { _, errs[i] = h.reconciler.Reconcile(t.Context(), teammateLifecycleRequest(name)) })
	}
	group.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	winner, loser := 0, 1
	if _, err := h.inspect(uids[winner]); errors.Is(err, storagev1.ErrNotFound) {
		winner, loser = loser, winner
	}
	held, err := h.inspect(uids[winner])
	require.NoError(t, err)
	require.Equal(t, teammateClaimHeld, held.State)
	_, err = h.inspect(uids[loser])
	require.ErrorIs(t, err, storagev1.ErrNotFound)
	blocked, err := h.get(names[loser])
	require.NoError(t, err)
	ready := meta.FindStatusCondition(blocked.Status.Conditions, teammateConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, teammateReasonInUse, ready.Reason)

	retired, err := h.get(names[winner])
	require.NoError(t, err)
	require.NoError(t, h.client.Delete(t.Context(), retired))
	for _, name := range []string{names[winner], names[loser]} {
		_, err := h.reconciler.Reconcile(t.Context(), teammateLifecycleRequest(name))
		require.NoError(t, err)
	}
	_, err = h.get(names[winner])
	require.True(t, apierrors.IsNotFound(err))
	acquired, err := h.inspect(uids[loser])
	require.NoError(t, err)
	require.Equal(t, teammateClaimHeld, acquired.State)
	require.Greater(t, acquired.Generation, held.Generation)
	require.Zero(t, acquired.Epoch)
}

func TestTeammateLifecycleReportsWakeSkippedByStore(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Schedule = "0 * * * *" })
	h.run()
	h.mustSend("active", teammateLifecycleQuestion)
	h.run()
	h.now = h.nominal.Add(5 * time.Second)
	h.run()
	h.requireCondition(teammateConditionWake, metav1.ConditionTrue, teammateReasonWakeQueued)

	h.now = h.now.Add(time.Hour)
	h.run()
	require.EqualValues(t, 1, h.claim().Queued)
	require.Len(t, h.messages(), 2)
	wake := meta.FindStatusCondition(h.teammate().Status.Conditions, teammateConditionWake)
	require.NotNil(t, wake)
	require.Equal(t, metav1.ConditionFalse, wake.Status, wake.Message)
}

func TestTeammateLifecycleFencedReservationIsNotInUse(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	replaced := h.reconciler
	h.takeOver()
	successor := h.reconciler
	h.reconciler = replaced
	h.run()
	_, err := h.inspect(h.uid)
	require.ErrorIs(t, err, storagev1.ErrNotFound)
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonControllerNotReady)

	h.reconciler = successor
	h.run()
	require.Equal(t, teammateClaimHeld, h.claim().State)
}

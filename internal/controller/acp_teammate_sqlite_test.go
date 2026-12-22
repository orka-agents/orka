package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	acpTeammateSQLiteRuntimeNamespace = "orka-runtimes"
	acpTeammateSQLiteInstance         = "pod-uid.boot-id"
	acpTeammateSQLiteStreamed         = "hello "
	acpTeammateSQLiteRole             = "assistant"
)

type acpTeammateSQLiteHold struct {
	reached chan struct{}
	resume  chan struct{}
	release func()
}

type acpTeammateSQLiteRun struct {
	t      *testing.T
	ctx    context.Context
	path   string
	db     *sql.DB
	inbox  *sqlite.Store
	kube   client.Client
	agent  *corev1alpha1.Agent
	images ACPRuntimeImages
	owners []teammatepolicy.Enrollment

	control    *sealedControlTestStore
	fence      store.ControllerEpochFence
	stopEpochs func()
	reconciler *TeammateReconciler
	queuer     *TaskReconciler
	dispatcher *ACPDispatcher

	hostedTools  harnessv2.ProviderHostedTools
	negotiations atomic.Int64
	sessions     atomic.Int64
	runtimeEpoch atomic.Uint64
	hold         atomic.Pointer[acpTeammateSQLiteHold]
	promptMu     sync.Mutex
	prompts      []string
}

func newACPTeammateSQLiteRun(t *testing.T, options ...func(*acpTeammateSQLiteRun)) *acpTeammateSQLiteRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	image := "docker.io/example/acp@sha256:" + strings.Repeat("a", 64)
	r := &acpTeammateSQLiteRun{
		t: t, ctx: ctx, path: filepath.Join(t.TempDir(), "teammate-dispatch.db"),
		images: ACPRuntimeImages{Codex: image, Claude: image}, hostedTools: harnessv2.EnumeratedProviderHostedTools(),
	}
	r.runtimeEpoch.Store(1)

	dedicated := map[string]string{TeammateOnlyAnnotation: corev1alpha1.TeammateOnlyAnnotationValue}
	r.agent = &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: teammateLifecycleNamespace, Name: teammateLifecycleAgent, UID: "agent-1", Generation: 1, Annotations: dedicated,
		},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
	teammate := newTeammateLifecycleObject(teammateLifecycleName, teammateLifecycleUID, time.Now().Add(-time.Hour))
	owner := teammate.Spec.Owner
	r.owners = []teammatepolicy.Enrollment{{Issuer: owner.Issuer, Subject: owner.Subject}}
	for _, option := range options {
		option(r)
	}

	account := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: teammateLifecycleNamespace, Name: teammateLifecycleAgent, UID: "account-1", Annotations: dedicated,
		},
		AutomountServiceAccountToken: new(false),
	}
	charter := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: teammateLifecycleNamespace, Name: "installation-charter", UID: "charter-1"},
		Data:       map[string]string{"charter.md": teammateLifecycleCharter},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teammateLifecycleNamespace, UID: "default-namespace-uid"}}

	r.openStore()
	var created atomic.Int64
	r.kube = fake.NewClientBuilder().WithScheme(newGatewayBindingTestScheme(t)).WithObjectTracker(r.control.objects).
		WithIndex(&corev1alpha1.Task{}, acpTaskSessionNameField, acpTaskSessionNameTestIndex).
		WithStatusSubresource(&corev1alpha1.Teammate{}, &corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(r.agent, account, charter, teammate, namespace, acpTeammateSQLiteSecret(1)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if pool, ok := object.(*corev1alpha1.RuntimePool); ok && pool.UID == "" {
					pool.UID, pool.Generation = acpDispatcherTestPoolUID, 1
				}
				if object.GetUID() == "" {
					object.SetUID(types.UID(fmt.Sprintf("b1b1b1b1-0000-4000-8000-%012d", created.Add(1))))
				}
				if created := object.GetCreationTimestamp(); created.IsZero() {
					object.SetCreationTimestamp(metav1.Now())
				}
				return c.Create(ctx, object, opts...)
			},
		}).Build()
	r.startController()
	return r
}

func acpTeammateSQLiteSecret(epoch int64) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: acpTeammateSQLiteRuntimeNamespace, Name: fmt.Sprintf("pool-auth-e%d", epoch),
			Labels: map[string]string{runtimePoolAuthLabel: booleanTrueValue, runtimePoolUIDLabel: acpDispatcherTestPoolUID},
		},
		Data: map[string][]byte{
			runtimePoolControllerTokenKey:  []byte(strings.Repeat("t", 32)),
			runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32)),
		},
	}
}

func rewriteACPTeammateSQLiteResponse[T any](
	t *testing.T, handler http.Handler, w http.ResponseWriter, request *http.Request, change func(*T),
) {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(recorder.Body.Bytes())
		return
	}
	var response T
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Errorf("decode runtime response from %s: %v", request.URL.Path, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	change(&response)
	writeDispatcherJSON(w, response)
}

func (r *acpTeammateSQLiteRun) startRuntime(plan ACPRuntimePlan) string {
	r.t.Helper()
	runtime := newDispatcherRuntimeServerWithOptions(r.t, plan.Profile, plan.Digest, dispatcherRuntimeServerOptions{
		onPrompt: func(request harnessv2.StartPromptRequest) {
			var text strings.Builder
			for _, block := range request.Input.Content {
				text.WriteString(block.Text)
			}
			r.promptMu.Lock()
			defer r.promptMu.Unlock()
			r.prompts = append(r.prompts, text.String())
		},
		beforeTerminal: func(harnessv2.StartPromptRequest, harnessv2.Event) {
			if hold := r.hold.Swap(nil); hold != nil {
				close(hold.reached)
				<-hold.resume
			}
		},
	}, func(harnessv2.CreateRuntimeSessionRequest) { r.sessions.Add(1) })
	r.t.Cleanup(runtime.Close)
	handler := runtime.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == harnessv2.StatusPath:
			rewriteACPTeammateSQLiteResponse(r.t, handler, w, request, func(status *harnessv2.StatusResponse) {
				status.Fence.ControllerEpoch = r.runtimeEpoch.Load()
			})
		case request.Method == http.MethodGet && request.URL.Path == harnessv2.CapabilitiesPath:
			rewriteACPTeammateSQLiteResponse(r.t, handler, w, request, func(capabilities *harnessv2.CapabilitiesResponse) {
				if request.Header.Get(harnessv2.ProviderHostedToolsHeader) == "1" {
					r.negotiations.Add(1)
					capabilities.ProviderHostedTools = r.hostedTools
				}
			})
		default:
			handler.ServeHTTP(w, request)
		}
	}))
	r.t.Cleanup(front.Close)
	parsed, err := url.Parse(front.URL)
	require.NoError(r.t, err)
	return parsed.Host
}

func (r *acpTeammateSQLiteRun) runtimePool() *corev1alpha1.RuntimePool {
	r.t.Helper()
	pools := &corev1alpha1.RuntimePoolList{}
	require.NoError(r.t, r.kube.List(r.ctx, pools))
	require.Len(r.t, pools.Items, 1)
	return &pools.Items[0]
}

func (r *acpTeammateSQLiteRun) requireDedicatedPool(plan ACPRuntimePlan) *corev1alpha1.RuntimePool {
	r.t.Helper()
	pool := r.runtimePool()
	require.Equal(r.t, plan.PoolName, pool.Name)
	require.True(r.t, strings.HasPrefix(pool.Name, teammateRuntimePoolNamePrefix), pool.Name)
	require.EqualValues(r.t, acpDispatcherTestPoolUID, pool.UID)
	require.Equal(r.t, teammateLifecycleNamespace, pool.Spec.TrustDomain.Namespace)
	require.Equal(r.t, teammateRuntimePoolIdentityPrefix+teammateLifecycleUID, pool.Spec.TrustDomain.Identity)
	require.Len(r.t, pool.OwnerReferences, 1)
	require.EqualValues(r.t, teammateLifecycleUID, pool.OwnerReferences[0].UID)
	require.Nil(r.t, pool.OwnerReferences[0].Controller)
	return pool
}

func (r *acpTeammateSQLiteRun) serveRuntime(plan ACPRuntimePlan) {
	r.t.Helper()
	address := r.startRuntime(plan)
	pool := r.runtimePool()
	pool.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleServing
	pool.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionAccepting
	pool.Status.ActiveInstance = &corev1alpha1.RuntimePoolActiveInstanceStatus{
		PodNamespace: acpTeammateSQLiteRuntimeNamespace, PodName: "runtime-pod", PodAddress: address,
		PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: acpTeammateSQLiteInstance, ControllerEpoch: r.fence.Epoch,
		ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(plan.Digest),
		ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
	}
	require.NoError(r.t, r.kube.Status().Update(r.ctx, pool))
}

func (r *acpTeammateSQLiteRun) openStore() {
	r.t.Helper()
	db, err := sqlite.NewDB(r.path)
	require.NoError(r.t, err)
	r.t.Cleanup(func() { _ = db.Close() })
	r.db, r.inbox = db, sqlite.NewStore(db, r.path)
	if r.control == nil {
		r.control = sealedControlStore(r.t, r.inbox)
		return
	}
	r.control = r.control.sealedControlStore(r.t, r.inbox)
}

func (r *acpTeammateSQLiteRun) startController() {
	r.t.Helper()
	epochs := NewControllerEpochManager(r.control, fmt.Sprintf("teammate-controller-%d", r.fence.Epoch+1))
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- epochs.Start(epochCtx) }()
	r.stopEpochs = sync.OnceFunc(func() {
		cancelEpoch()
		if err := <-done; err != nil {
			r.t.Errorf("controller epoch manager: %v", err)
		}
	})
	r.t.Cleanup(r.stopEpochs)
	fence, err := epochs.CurrentFence(r.ctx)
	require.NoError(r.t, err)
	require.Equal(r.t, r.fence.Epoch+1, fence.Epoch)
	r.fence = fence
	r.reconciler = &TeammateReconciler{
		Client: r.kube, APIReader: r.kube, Inbox: r.inbox, Epochs: epochs, Enabled: true,
		Hooks: TeammateHooks{
			Eligible:     func(context.Context, *corev1alpha1.Teammate) error { return nil },
			RuntimeReady: func(context.Context, *corev1alpha1.Teammate, *corev1alpha1.Agent) error { return nil },
			TurnSettled: func(context.Context, *corev1alpha1.Teammate, storagev1.TeammateTurn, *corev1alpha1.Task) (bool, error) {
				return false, nil
			},
			RecordsRemoved: func(context.Context, *corev1alpha1.Teammate) (bool, error) { return false, nil },
		},
	}
	owners, err := teammatepolicy.NewRegistry(r.owners...)
	require.NoError(r.t, err)
	turns, err := NewACPTeammateTurns(ACPTeammateTurnDependencies{
		Enabled: true, Store: r.inbox, Epochs: epochs, Reader: r.kube, Owners: owners,
		ReviewAccess: func(
			context.Context, authorizationv1.SubjectAccessReviewSpec,
		) (authorizationv1.SubjectAccessReviewStatus, error) {
			return authorizationv1.SubjectAccessReviewStatus{}, nil
		},
	})
	require.NoError(r.t, err)
	r.queuer = &TaskReconciler{
		Client: r.kube, APIReader: r.kube, Scheme: newGatewayBindingTestScheme(r.t),
		DurableControlStore: r.control, AgentExecutionSnapshots: r.control, ControllerEpochManager: epochs,
		ACPRuntimeNamespace: acpTeammateSQLiteRuntimeNamespace, ACPRuntimeImages: r.images, TeammateTurns: turns,
	}
	r.dispatcher = &ACPDispatcher{
		Client: r.kube, APIReader: r.kube, Store: r.control, ResultStore: r.control.sealedTestStore,
		EventStore: r.control.sealedTestStore, Epochs: epochs, Snapshots: r.control,
		ACPRuntimeImages: r.images, TeammateTurns: turns,
	}
}

func (r *acpTeammateSQLiteRun) restart() {
	r.t.Helper()
	r.stopEpochs()
	require.NoError(r.t, r.db.Close())
	r.openStore()
	r.startController()
}

func (r *acpTeammateSQLiteRun) reconcile() {
	r.t.Helper()
	_, err := r.reconciler.Reconcile(r.ctx, teammateLifecycleRequest(teammateLifecycleName))
	require.NoError(r.t, err)
}

func (r *acpTeammateSQLiteRun) claim() storagev1.TeammateClaim {
	r.t.Helper()
	claim, err := r.inbox.ReconcileTeammateClaim(r.ctx, storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: teammateLifecycleNamespace, UID: teammateLifecycleUID},
		Action:        teammateActionInspect,
	})
	require.NoError(r.t, err)
	return claim
}

func (r *acpTeammateSQLiteRun) scope() storagev1.TeammateScope {
	r.t.Helper()
	return storagev1.TeammateScope{
		Namespace: teammateLifecycleNamespace, UID: teammateLifecycleUID, Issuer: "https://login.example.org", Subject: "4127",
		Generation: r.claim().Generation, Fence: r.fence,
	}
}

func (r *acpTeammateSQLiteRun) send(key, text string) storagev1.TeammateReceipt {
	r.t.Helper()
	receipt, err := r.inbox.AdmitTeammateInput(r.ctx, storagev1.TeammateInput{
		TeammateScope: r.scope(), Kind: teammateLifecycleMessage, Key: key, Text: text,
	})
	require.NoError(r.t, err)
	return receipt
}

func (r *acpTeammateSQLiteRun) turn(entryID string) storagev1.TeammateTurn {
	r.t.Helper()
	turn, err := r.inbox.AdvanceTeammateTurn(r.ctx, storagev1.TeammateTurnRequest{
		TeammateScope: r.scope(), Action: teammateTurnActionInspect, EntryID: entryID,
	})
	require.NoError(r.t, err)
	return turn
}

func (r *acpTeammateSQLiteRun) advance(
	scope storagev1.TeammateScope, turn storagev1.TeammateTurn, action string, change func(*storagev1.TeammateTurnRequest),
) error {
	request := storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: action,
		EntryID: turn.EntryID, TaskName: turn.TaskName, TaskUID: turn.TaskUID, AttemptID: turn.AttemptID,
		ClaimGeneration: turn.ClaimGeneration, Epoch: turn.Epoch, StopGeneration: turn.StopGeneration,
	}
	change(&request)
	_, err := r.inbox.AdvanceTeammateTurn(r.ctx, request)
	return err
}

func acpTeammateSQLiteReply(reply string) func(*storagev1.TeammateTurnRequest) {
	return func(request *storagev1.TeammateTurnRequest) { request.Reply = reply }
}

func (r *acpTeammateSQLiteRun) answers(entryID string) []storagev1.TeammateMessage {
	r.t.Helper()
	page, err := r.inbox.ListTeammateMessages(r.ctx, storagev1.TeammatePageRequest{TeammateScope: r.scope(), Limit: 200})
	require.NoError(r.t, err)
	require.Empty(r.t, page.Next)
	var answers []storagev1.TeammateMessage
	for _, message := range page.Messages {
		if message.EntryID == entryID && message.Role == acpTeammateSQLiteRole {
			answers = append(answers, message)
		}
	}
	return answers
}

func (r *acpTeammateSQLiteRun) requireReply(entryID string) {
	r.t.Helper()
	answers := r.answers(entryID)
	require.Equal(r.t, []string{acpTeammateTestReply}, teammateLifecycleTexts(answers))
	require.Equal(r.t, "reply", answers[0].Kind)
}

func (r *acpTeammateSQLiteRun) sentPrompts() []string {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	return append([]string(nil), r.prompts...)
}

func (r *acpTeammateSQLiteRun) tasks() []corev1alpha1.Task {
	r.t.Helper()
	tasks := &corev1alpha1.TaskList{}
	require.NoError(r.t, r.kube.List(r.ctx, tasks))
	return tasks.Items
}

func (r *acpTeammateSQLiteRun) task(name string) *corev1alpha1.Task {
	r.t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(r.t, r.kube.Get(r.ctx, client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: name}, task))
	return task
}

func (r *acpTeammateSQLiteRun) bindNext(receipt storagev1.TeammateReceipt) (storagev1.TeammateTurn, *corev1alpha1.Task) {
	r.t.Helper()
	r.reconcile()
	turn := r.turn("")
	require.Equal(r.t, receipt.EntryID, turn.EntryID)
	require.Equal(r.t, teammateLifecycleBound, turn.State)
	task := r.task(turn.TaskName)
	require.Equal(r.t, string(task.UID), turn.TaskUID)
	return turn, task
}

func (r *acpTeammateSQLiteRun) queue(task *corev1alpha1.Task) (*corev1alpha1.Task, string) {
	r.t.Helper()
	task.Status.Phase = corev1alpha1.TaskPhasePending
	require.NoError(r.t, r.kube.Status().Update(r.ctx, task))
	bound := bindACPQueueTaskForTest(r.t, r.ctx, r.queuer, task, r.agent)
	verified, err := r.queuer.loadVerifiedBoundExecution(r.ctx, bound, bound.Status.AgentExecutionBinding)
	require.NoError(r.t, err)
	_, err = r.queuer.queueACPRuntimeTask(r.ctx, bound, r.agent)
	require.NoError(r.t, err)

	queued := r.task(task.Name)
	execution := queued.Status.Execution
	require.NotNil(r.t, execution)
	require.Equal(r.t, corev1alpha1.TaskExecutionStateQueued, execution.State, execution.Message)
	pool := r.requireDedicatedPool(verified.plan)
	require.Equal(r.t, pool.Name, execution.RuntimePoolName)
	require.Equal(r.t, string(pool.UID), execution.RuntimePoolUID)
	require.EqualValues(r.t, 1, execution.Attempt)
	require.Equal(r.t, r.fence.Epoch, execution.ControllerEpoch)
	turn := r.turn(task.Annotations[TeammateEntryAnnotation])
	require.Equal(r.t, teammateLifecycleBound, turn.State)
	require.Empty(r.t, turn.AttemptID)
	if pool.Status.ActiveInstance == nil {
		r.serveRuntime(verified.plan)
	}
	attemptID, err := promptAttemptIDFromTask(queued)
	require.NoError(r.t, err)
	return queued, attemptID
}

func (r *acpTeammateSQLiteRun) dispatch(bound storagev1.TeammateTurn, task *corev1alpha1.Task) storagev1.TeammateTurn {
	r.t.Helper()
	queued, attemptID := r.queue(task)
	negotiations, sessions := r.negotiations.Load(), r.sessions.Load()
	dispatchQueuedTask(r.ctx, r.t, r.dispatcher, queued)
	require.Greater(r.t, r.negotiations.Load(), negotiations)
	require.Equal(r.t, sessions+1, r.sessions.Load())
	require.Equal(r.t, storagev1.TeammateTurn{
		EntryID: bound.EntryID, TaskName: bound.TaskName, TaskUID: bound.TaskUID, AttemptID: attemptID,
		State: acpTeammateTurnCompleted, Outcome: acpTeammateOutcomeSucceeded,
		SoulDigest: agentcontext.Digest(""), CharterDigest: store.CanonicalBytesDigest([]byte(teammateLifecycleCharter)),
		ClaimGeneration: bound.ClaimGeneration, Epoch: bound.Epoch, StopGeneration: bound.StopGeneration,
	}, r.turn(bound.EntryID))
	completed := r.task(bound.TaskName)
	require.Equal(r.t, corev1alpha1.TaskPhaseSucceeded, completed.Status.Phase)
	require.Equal(r.t, corev1alpha1.TaskExecutionStateSucceeded, completed.Status.Execution.State)
	result, err := r.dispatcher.ResultStore.GetResult(r.ctx, completed.Namespace, completed.Name)
	require.NoError(r.t, err)
	require.True(r.t, strings.HasPrefix(string(result), acpTeammateStageReferencePrefix))
	r.requireReply(bound.EntryID)
	return r.turn(bound.EntryID)
}

func (r *acpTeammateSQLiteRun) holdNextPrompt() *acpTeammateSQLiteHold {
	r.t.Helper()
	hold := &acpTeammateSQLiteHold{reached: make(chan struct{}), resume: make(chan struct{})}
	hold.release = sync.OnceFunc(func() { close(hold.resume) })
	r.t.Cleanup(hold.release)
	r.hold.Store(hold)
	return hold
}

func (r *acpTeammateSQLiteRun) moveRuntimeToCurrentEpoch() {
	r.t.Helper()
	require.NoError(r.t, r.kube.Create(r.ctx, acpTeammateSQLiteSecret(r.fence.Epoch)))
	pool := r.runtimePool()
	pool.Status.ActiveInstance.ControllerEpoch = r.fence.Epoch
	require.NoError(r.t, r.kube.Status().Update(r.ctx, pool))
	r.runtimeEpoch.Store(uint64(r.fence.Epoch))
}

func (r *acpTeammateSQLiteRun) ordinaryTables() []string {
	r.t.Helper()
	rows, err := r.db.QueryContext(r.ctx, `SELECT name FROM sqlite_master
		WHERE type = 'table' AND name NOT GLOB 'teammate_*' AND name NOT GLOB 'sqlite_*'`)
	require.NoError(r.t, err)
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(r.t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(r.t, rows.Err())
	return tables
}

func (r *acpTeammateSQLiteRun) tableText(table string) string {
	r.t.Helper()
	rows, err := r.db.QueryContext(r.ctx, `SELECT * FROM "`+table+`"`)
	require.NoError(r.t, err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	require.NoError(r.t, err)
	values := make([]sql.RawBytes, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	var text strings.Builder
	for rows.Next() {
		require.NoError(r.t, rows.Scan(targets...))
		for _, value := range values {
			text.Write(value)
			text.WriteByte('\n')
		}
	}
	require.NoError(r.t, rows.Err())
	return text.String()
}

func (r *acpTeammateSQLiteRun) requirePrivateTextOnlyInInbox(questions ...string) {
	r.t.Helper()
	inbox := r.tableText("teammate_messages")
	for _, question := range questions {
		require.Contains(r.t, inbox, question)
	}
	private := append([]string{acpTeammateTestReply, acpTeammateSQLiteStreamed, teammateLifecycleCharter}, questions...)

	tables := r.ordinaryTables()
	for _, table := range []string{"sessions", "session_messages", "session_turns"} {
		require.Contains(r.t, tables, table)
		require.Empty(r.t, r.tableText(table), table)
	}
	require.Contains(r.t, r.tableText("results"), acpTeammateStageReferencePrefix)
	records := make(map[string]string, len(tables)+1)
	for _, table := range tables {
		records[table] = r.tableText(table)
	}

	tasks := r.tasks()
	attempts := &corev1alpha1.PromptAttemptList{}
	require.NoError(r.t, r.control.kube.List(r.ctx, attempts))
	require.Len(r.t, attempts.Items, len(tasks))
	teammate := &corev1alpha1.Teammate{}
	require.NoError(r.t, r.kube.Get(
		r.ctx, client.ObjectKey{Namespace: teammateLifecycleNamespace, Name: teammateLifecycleName}, teammate,
	))
	objects, err := json.Marshal(map[string]any{"teammate": teammate, "tasks": tasks, "attempts": attempts.Items})
	require.NoError(r.t, err)
	records["kubernetes objects"] = string(objects)
	for _, task := range tasks {
		projection, err := r.dispatcher.Store.GetOutboxProjection(
			r.ctx, standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, 1),
		)
		require.NoError(r.t, err)
		records["projection "+task.Name] = string(projection.Payload)
	}
	for name, record := range records {
		for _, text := range private {
			require.False(r.t, strings.Contains(record, text), "%s contains private text %q", name, text)
		}
	}
}

func countACPTeammateSQLiteReplies(prompt string) int {
	return strings.Count(prompt, "\n"+acpTeammateTestReply+"\n")
}

func TestACPDispatcherRunsSequentialTeammateTurnsWithSQLite(t *testing.T) {
	t.Parallel()
	r := newACPTeammateSQLiteRun(t)
	r.reconcile()
	held := r.claim()
	require.Equal(t, teammateClaimHeld, held.State)

	questions := []string{
		"Which harbor crane stopped overnight?",
		"Did the lighthouse relay recover afterwards?",
		"Should the ferry timetable change tomorrow?",
	}
	receipts := make([]storagev1.TeammateReceipt, 0, len(questions))
	for i, question := range questions {
		receipts = append(receipts, r.send(fmt.Sprintf("question-%d", i), question))
	}
	require.Equal(t, receipts[1], r.send("question-1", questions[1]))
	require.EqualValues(t, len(questions), r.claim().Queued)

	taskUIDs := make(map[string]struct{})
	var previous storagev1.TeammateTurn
	for i, question := range questions {
		bound, task := r.bindNext(receipts[i])
		require.EqualValues(t, i+1, bound.ClaimGeneration)
		require.NotContains(t, taskUIDs, bound.TaskUID)
		taskUIDs[bound.TaskUID] = struct{}{}
		require.Len(t, r.tasks(), i+1)
		if i > 0 {
			crossed := previous
			crossed.EntryID, crossed.TaskName = bound.EntryID, bound.TaskName
			err := r.advance(r.scope(), crossed, teammateLifecycleStage, acpTeammateSQLiteReply("crossed reply"))
			require.ErrorIs(t, err, storagev1.ErrConflict)
			err = r.advance(r.scope(), previous, teammateLifecycleStage, acpTeammateSQLiteReply("late reply"))
			require.ErrorIs(t, err, storagev1.ErrConflict)
			require.Equal(t, bound, r.turn(bound.EntryID))
		}

		previous = r.dispatch(bound, task)
		prompts := r.sentPrompts()
		require.Len(t, prompts, i+1)
		prompt := prompts[i]
		require.Contains(t, prompt, teammateLifecycleCharter)
		require.NotContains(t, prompt, TeammateTurnPrompt)
		require.Equal(t, i, countACPTeammateSQLiteReplies(prompt))
		require.Equal(t, 1, strings.Count(prompt, question))
		for _, earlier := range questions[:i] {
			require.Equal(t, 1, strings.Count(prompt, earlier))
			require.Less(t, strings.Index(prompt, earlier), strings.Index(prompt, question))
		}
		for _, later := range questions[i+1:] {
			require.NotContains(t, prompt, later)
		}
	}

	r.reconcile()
	require.Len(t, r.tasks(), len(questions))
	finished := r.claim()
	require.Equal(t, held.Generation, finished.Generation)
	require.Equal(t, held.StopGeneration, finished.StopGeneration)
	require.EqualValues(t, 1, finished.Epoch)
	require.Empty(t, finished.ActiveEntryID)
	require.Zero(t, finished.Queued)
	for i, receipt := range receipts {
		r.requireReply(receipt.EntryID)
		require.Equal(t, storagev1.TeammateReceipt{EntryID: receipt.EntryID, State: acpTeammateOutcomeSucceeded},
			r.send(fmt.Sprintf("question-%d", i), questions[i]))
	}
	r.requirePrivateTextOnlyInInbox(questions...)
}

func TestACPDispatcherRefusesUnprovenTeammateTurnsWithSQLite(t *testing.T) {
	t.Parallel()
	const question = "Which harbor crane stopped overnight?"
	for _, test := range []struct {
		name         string
		change       func(*acpTeammateSQLiteRun)
		reason       corev1alpha1.TaskExecutionReason
		negotiations int64
	}{
		{
			name:   "hosted tools not enumerated",
			change: func(r *acpTeammateSQLiteRun) { r.hostedTools = harnessv2.ProviderHostedTools{} },
			reason: errACPTeammateUnsupported.reason, negotiations: 1,
		},
		{
			name:   "hosted tool present",
			change: func(r *acpTeammateSQLiteRun) { r.hostedTools = harnessv2.EnumeratedProviderHostedTools("web_search") },
			reason: errACPTeammateUnsupported.reason, negotiations: 1,
		},
		{
			name:   "owner not enrolled",
			change: func(r *acpTeammateSQLiteRun) { r.owners = nil },
			reason: errACPTeammateOwnerNotEnrolled.reason,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r := newACPTeammateSQLiteRun(t, test.change)
			r.reconcile()
			receipt := r.send("question", question)
			bound, task := r.bindNext(receipt)
			queued, attemptID := r.queue(task)
			dispatchQueuedTask(r.ctx, t, r.dispatcher, queued)

			require.Equal(t, test.negotiations, r.negotiations.Load())
			require.Zero(t, r.sessions.Load())
			require.Empty(t, r.sentPrompts())
			failed := r.task(bound.TaskName)
			require.Equal(t, corev1alpha1.TaskPhaseFailed, failed.Status.Phase)
			require.Equal(t, corev1alpha1.TaskExecutionStateFailed, failed.Status.Execution.State)
			require.Equal(t, test.reason, failed.Status.Execution.Reason)
			require.NotContains(t, failed.Status.Execution.Message, question)
			attempt, err := r.control.GetPromptAttempt(r.ctx, attemptID)
			require.NoError(t, err)
			require.Equal(t, store.PromptExecutionFailed, attempt.ExecutionState)
			require.Equal(t, string(test.reason), attempt.TerminalReason)

			refused := r.turn(bound.EntryID)
			require.Equal(t, acpTeammateTurnCompleted, refused.State)
			require.Equal(t, acpTeammateOutcomeFailed, refused.Outcome)
			notices := r.answers(bound.EntryID)
			require.Len(t, notices, 1)
			require.Equal(t, teammateLifecycleNotice, notices[0].Kind)
			require.NotContains(t, notices[0].Text, acpTeammateTestReply)
			require.Empty(t, r.claim().ActiveEntryID)
		})
	}
}

func TestACPDispatcherInterruptsExpiredTeammateTurnAfterSQLiteRestart(t *testing.T) {
	t.Parallel()
	const (
		answeredQuestion = "Which harbor crane stopped overnight?"
		lostQuestion     = "Did the lighthouse relay recover afterwards?"
		waitingQuestion  = "Should the ferry timetable change tomorrow?"
	)
	r := newACPTeammateSQLiteRun(t)
	r.reconcile()
	held := r.claim()
	answered := r.send("answered", answeredQuestion)
	bound, task := r.bindNext(answered)
	r.dispatch(bound, task)

	lost := r.send("lost", lostQuestion)
	waiting := r.send("waiting", waitingQuestion)
	_, task = r.bindNext(lost)
	queued, attemptID := r.queue(task)
	reserved, target, err := r.dispatcher.reserveTask(r.ctx, queued)
	require.NoError(t, err)
	require.NotNil(t, reserved)

	hold := r.holdNextPrompt()
	replaced, replacedScope := r.dispatcher, r.scope()
	done := make(chan error, 1)
	go func() { done <- replaced.executeReservedTask(r.ctx, reserved, target) }()
	select {
	case <-hold.reached:
	case err := <-done:
		t.Fatalf("dispatch ended before its prompt was held: %v", err)
	case <-r.ctx.Done():
		t.Fatal(r.ctx.Err())
	}
	require.Eventually(t, func() bool {
		current := &corev1alpha1.Task{}
		return r.kube.Get(r.ctx, client.ObjectKeyFromObject(task), current) == nil && current.Status.Execution != nil &&
			current.Status.Execution.State == corev1alpha1.TaskExecutionStateRunning
	}, 10*time.Second, 10*time.Millisecond)
	running := r.turn(lost.EntryID)
	require.Equal(t, acpTeammateTurnRunning, running.State)
	require.Equal(t, attemptID, running.AttemptID)
	r.reconcile()
	require.Len(t, r.tasks(), 2)

	r.restart()
	hold.release()
	select {
	case err = <-done:
	case <-r.ctx.Done():
		t.Fatal(r.ctx.Err())
	}
	require.Error(t, err)
	for _, text := range []string{answeredQuestion, lostQuestion, waitingQuestion, acpTeammateTestReply, teammateLifecycleCharter} {
		require.NotContains(t, err.Error(), text)
	}
	require.Equal(t, running, r.turn(lost.EntryID))
	require.Equal(t, corev1alpha1.TaskExecutionStateRunning, r.task(running.TaskName).Status.Execution.State)

	require.ErrorIs(t, r.advance(replacedScope, running, teammateLifecycleStage, acpTeammateSQLiteReply("stale reply")),
		storagev1.ErrFenced)
	require.ErrorIs(t, r.advance(r.scope(), running, teammateTurnActionAdopt, func(request *storagev1.TeammateTurnRequest) {
		request.LeaseDuration = time.Minute
	}), storagev1.ErrConflict)

	updated, err := r.db.ExecContext(r.ctx,
		`UPDATE teammate_entries SET lease_until_ns = ? WHERE teammate_uid = ? AND entry_id = ?`,
		time.Now().Add(-time.Minute).UnixNano(), teammateLifecycleUID, lost.EntryID)
	require.NoError(t, err)
	count, err := updated.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.NoError(t, r.dispatcher.recoverStaleAttempts(r.ctx))

	interrupted := r.turn(lost.EntryID)
	require.Equal(t, acpTeammateTurnCompleted, interrupted.State)
	require.Equal(t, acpTeammateOutcomeInterrupted, interrupted.Outcome)
	require.Equal(t, running.ClaimGeneration+1, interrupted.ClaimGeneration)
	require.Equal(t, running.TaskUID, interrupted.TaskUID)
	require.Equal(t, running.AttemptID, interrupted.AttemptID)
	failed := r.task(running.TaskName)
	require.Equal(t, corev1alpha1.TaskPhaseFailed, failed.Status.Phase)
	require.Equal(t, corev1alpha1.TaskExecutionStateOutcomeUnknown, failed.Status.Execution.State)
	require.Len(t, r.sentPrompts(), 2)
	for _, stale := range []storagev1.TeammateTurn{running, interrupted} {
		err := r.advance(r.scope(), stale, teammateLifecycleStage, acpTeammateSQLiteReply("late reply"))
		require.ErrorIs(t, err, storagev1.ErrConflict)
	}
	notices := r.answers(lost.EntryID)
	require.Len(t, notices, 1)
	require.Equal(t, teammateLifecycleNotice, notices[0].Kind)
	require.NotContains(t, notices[0].Text, acpTeammateTestReply)
	r.requireReply(answered.EntryID)

	r.moveRuntimeToCurrentEpoch()
	bound, task = r.bindNext(waiting)
	require.Equal(t, interrupted.ClaimGeneration+1, bound.ClaimGeneration)
	require.Equal(t, running.Epoch, bound.Epoch)
	r.dispatch(bound, task)
	prompts := r.sentPrompts()
	require.Len(t, prompts, 3)
	require.Contains(t, prompts[2], answeredQuestion)
	require.Contains(t, prompts[2], lostQuestion)
	require.Contains(t, prompts[2], waitingQuestion)
	require.Equal(t, 1, countACPTeammateSQLiteReplies(prompts[2]))

	require.Len(t, r.tasks(), 3)
	require.Equal(t, held.Generation, r.claim().Generation)
	require.Empty(t, r.claim().ActiveEntryID)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: lost.EntryID, State: acpTeammateOutcomeInterrupted},
		r.send("lost", lostQuestion))
	r.requirePrivateTextOnlyInInbox(answeredQuestion, lostQuestion, waitingQuestion)
}

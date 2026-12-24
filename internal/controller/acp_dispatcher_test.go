package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/acp"
	"github.com/orka-agents/orka/internal/artifactcap"
	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	v2eventjournal "github.com/orka-agents/orka/internal/harness/v2/eventjournal"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/liveevents"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	kubestore "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/store/storetest"
	"github.com/orka-agents/orka/internal/tasktrace"
	orkatracing "github.com/orka-agents/orka/internal/tracing"
	tracingtest "github.com/orka-agents/orka/internal/tracing/testutil"
	"github.com/orka-agents/orka/internal/workspacecredential"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	acpDispatcherTestNamespace       = "default"
	acpDispatcherTestTaskName        = "task"
	acpDispatcherTestPoolUID         = "pool-uid"
	acpDispatcherMissingTerminalTask = "missing-terminal"
	acpDispatcherRuntimeSession      = "runtime-session"
	acpDispatcherTaskUID             = "task-uid"
	acpDispatcherRuntimeSessionUID   = "runtime-session-uid"
	acpDispatcherToolCallID          = "call-1"
	acpDispatcherToolTitle           = "Inspect repository"
	acpDispatcherToolKind            = "file_read"
	acpDispatcherToolResultPath      = "README.md"
)

func dispatchQueuedTask(ctx context.Context, t *testing.T, dispatcher *ACPDispatcher, queued *corev1alpha1.Task) {
	t.Helper()
	if dispatcher.EventStore == nil {
		if eventStore, ok := dispatcher.ResultStore.(store.ExecutionEventStore); ok {
			dispatcher.EventStore = eventStore
		} else if eventStore, ok := dispatcher.Store.(store.ExecutionEventStore); ok {
			dispatcher.EventStore = eventStore
		}
	}
	if dispatcher.EventStore == nil {
		t.Fatal("ACP dispatcher test requires an execution event store")
	}
	task, target, err := dispatcher.reserveTask(ctx, queued)
	if err != nil {
		t.Fatal(err)
	}
	if task == nil {
		t.Fatal("task was not reserved for ACP dispatch")
	}
	if err := dispatcher.executeReservedTask(ctx, task, target); err != nil {
		t.Fatal(err)
	}
}

func cancelRuntimeContextAfterPromptRunning(
	ctx context.Context,
	attempts store.PromptAttemptStore,
	attemptID string,
	accepted <-chan struct{},
	deadlineCancels <-chan context.CancelCauseFunc,
) <-chan error {
	result := make(chan error, 1)
	go func() {
		select {
		case <-accepted:
		case <-ctx.Done():
			result <- ctx.Err()
			return
		}
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			observed, err := attempts.GetPromptAttempt(ctx, attemptID)
			if err != nil {
				result <- err
				return
			}
			if observed.ExecutionState == store.PromptExecutionRunning {
				select {
				case cancelCause := <-deadlineCancels:
					cancelCause(context.DeadlineExceeded)
					result <- nil
				case <-ctx.Done():
					result <- ctx.Err()
				}
				return
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				result <- ctx.Err()
				return
			}
		}
	}()
	return result
}

type baseOnlyExecutionEventStore struct {
	store.ExecutionEventStore
}

type dedupeOnlyExecutionEventStore struct {
	store.DeduplicatingExecutionEventStore
}

func TestACPDispatcherStartRequiresAtomicEventDeduplication(t *testing.T) {
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "start-event-store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	persistence := sealedControlStore(t, sqlite.NewStore(db, "start-event-store-test"))
	dispatcher := &ACPDispatcher{
		Client:      fake.NewClientBuilder().Build(),
		Store:       persistence,
		ResultStore: persistence,
		EventStore:  baseOnlyExecutionEventStore{ExecutionEventStore: persistence},
		Snapshots:   persistence,
		Epochs:      NewControllerEpochManager(persistence, "start-event-store-controller"),
	}

	err = dispatcher.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "execution event store with atomic deduplication") {
		t.Fatalf("Start() error = %v, want atomic deduplication requirement", err)
	}
}

func TestACPDispatcherStartRequiresAtomicPlanProjection(t *testing.T) {
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "start-plan-store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	persistence := sealedControlStore(t, sqlite.NewStore(db, "start-plan-store-test"))
	dispatcher := &ACPDispatcher{
		Client:      fake.NewClientBuilder().Build(),
		Store:       persistence,
		ResultStore: persistence,
		EventStore: dedupeOnlyExecutionEventStore{
			DeduplicatingExecutionEventStore: persistence,
		},
		Snapshots: persistence,
		Epochs:    NewControllerEpochManager(persistence, "start-plan-store-controller"),
	}

	err = dispatcher.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "execution event store with atomic plan projection") {
		t.Fatalf("Start() error = %v, want atomic plan projection requirement", err)
	}
}

func stampACPTaskTrace(t *testing.T, task *corev1alpha1.Task) (*tracingtest.SpanHarness, string) {
	t.Helper()
	if _, err := orkatracing.Init("acp-controller-test", false); err != nil {
		t.Fatalf("initialize tracing: %v", err)
	}
	harness := tracingtest.NewSpanHarness(t)
	ctx, parent := orkatracing.Tracer("test").Start(context.Background(), "task.creator")
	parentID := parent.SpanContext().SpanID().String()
	orkatracing.StampTaskTraceContext(ctx, task)
	parent.End()
	return harness, parentID
}

func acpSpanForTask(
	t *testing.T,
	spans []sdktrace.ReadOnlySpan,
	spanName string,
	taskName string,
) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, span := range tracingtest.SpansNamed(spans, spanName) {
		if tracingtest.AttributeMap(span)[orkatracing.AttrTaskID].AsString() == taskName {
			return span
		}
	}
	t.Fatalf("missing %s span for Task %s", spanName, taskName)
	return nil
}

func TestCompletedPromptResultTextPrefersTerminalContent(t *testing.T) {
	terminal := &harnessv2.Event{Completed: &harnessv2.CompletedEvent{Result: harnessv2.PromptResult{
		Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: `{"schemaVersion":1,"ok":true}`}},
	}}}
	got, err := completedPromptResultText(terminal, "commentary that must not become the result", true)
	if err != nil {
		t.Fatalf("terminal result selection: %v", err)
	}
	if got != `{"schemaVersion":1,"ok":true}` {
		t.Fatalf("terminal result = %q", got)
	}

	got, err = completedPromptResultText(&harnessv2.Event{}, " legacy result ", false)
	if err != nil || got != "legacy result" {
		t.Fatalf("legacy fallback = %q, err=%v", got, err)
	}
	if _, err = completedPromptResultText(&harnessv2.Event{}, "truncated", true); err == nil {
		t.Fatal("overflowed fallback without terminal result was accepted")
	}
}

func TestAssistantTranscriptForPersistenceOmitsOverflowedPrefix(t *testing.T) {
	if got, omitted := assistantTranscriptForPersistence("credential prefix", true); got != "" || !omitted {
		t.Fatalf("overflowed assistant transcript = %q omitted=%t, want empty/true", got, omitted)
	}
	if got, omitted := assistantTranscriptForPersistence("complete transcript", false); got != "complete transcript" || omitted {
		t.Fatalf("complete assistant transcript = %q omitted=%t", got, omitted)
	}
	if got, omitted := completedAssistantTranscriptForPersistence("commentary and final", false, "final"); got != "commentary and final" || omitted {
		t.Fatalf("completed streamed transcript = %q omitted=%t", got, omitted)
	}
	if got, omitted := completedAssistantTranscriptForPersistence("", false, "terminal fallback"); got != "terminal fallback" || omitted {
		t.Fatalf("completed terminal fallback = %q omitted=%t", got, omitted)
	}
}

func TestACPUpdatePersistenceError(t *testing.T) {
	if err := acpUpdatePersistenceError(nil); err != nil {
		t.Fatalf("nil persistence error = %v", err)
	}
	journalErr := errors.New("journal unavailable")
	err := acpUpdatePersistenceError(journalErr)
	if !errors.Is(err, journalErr) {
		t.Fatalf("persistence error = %v", err)
	}
	if _, ok := errors.AsType[*acpExecutionUpdatePersistenceError](err); !ok {
		t.Fatalf("persistence error type = %T, want *acpExecutionUpdatePersistenceError", err)
	}
	if !strings.Contains(err.Error(), "persist ACP execution update") {
		t.Fatalf("persistence error context = %v", err)
	}
}

type acpDispatcherBindingTestStores interface {
	store.DurableControlStore
	store.AgentExecutionSnapshotStore
}

func prepareBoundACPDispatcherTaskForTest(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	scheme *runtime.Scheme,
	controlStore acpDispatcherBindingTestStores,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	images ACPRuntimeImages,
) *corev1alpha1.Task {
	return prepareBoundACPDispatcherTaskWithStoresForTest(
		t, ctx, kubeClient, scheme, controlStore, controlStore, task, agent, images,
	)
}

func prepareBoundACPDispatcherTaskWithStoresForTest(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	scheme *runtime.Scheme,
	controlStore store.DurableControlStore,
	persistence store.AgentExecutionSnapshotStore,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	images ACPRuntimeImages,
	epochs ...*ControllerEpochManager,
) *corev1alpha1.Task {
	t.Helper()
	binder := &TaskReconciler{
		Client:                  kubeClient,
		APIReader:               kubeClient,
		Scheme:                  scheme,
		DurableControlStore:     controlStore,
		AgentExecutionSnapshots: persistence,
		ACPRuntimeImages:        images,
	}
	if len(epochs) > 0 {
		binder.ControllerEpochManager = epochs[0]
	}
	if acpTeammateEvidence(task) {
		binder.TeammateTurns = acpTeammateTestTurns(newFakeACPTeammateStore(task.Name, task.UID))
	}
	if taskRequestsExecutionWorkspace(task) {
		installTestACPWorkspaceClass(t, binder)
	}
	bound := bindACPQueueTaskForTest(t, ctx, binder, task, agent)
	verified, err := binder.loadVerifiedBoundExecution(ctx, bound, bound.Status.AgentExecutionBinding)
	if err != nil {
		t.Fatalf("load frozen dispatcher test execution: %v", err)
	}
	requestDigest, err := acpBoundTaskRequestDigest(
		verified, bound.Status.Execution.Attempt, bound.Status.Execution.PromptID,
	)
	if err != nil {
		t.Fatal(err)
	}
	current := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(bound), current); err != nil {
		t.Fatal(err)
	}
	current.Status.Execution.RequestDigest = requestDigest
	if err := kubeClient.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(bound), current); err != nil {
		t.Fatal(err)
	}
	return current
}

func frozenACPDispatcherPlanForTest(
	t *testing.T,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	images ACPRuntimeImages,
) ACPRuntimePlan {
	t.Helper()
	configuration, err := buildACPAgentSessionConfiguration(task, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanACPRuntimeWithConfiguration(task, agent, images, configuration)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestRuntimeSessionCreateTimeoutCoversColdAdapterInitialization(t *testing.T) {
	t.Parallel()
	minimum := time.Duration(corev1alpha1.DefaultRuntimePoolColdStartTimeoutSeconds) * time.Second
	for _, test := range []struct {
		name   string
		target acpDispatchTarget
		want   time.Duration
	}{
		{name: "external runtime", target: acpDispatchTarget{external: &corev1alpha1.AgentRuntime{}}, want: minimum},
		{name: "unset pool timeout", target: acpDispatchTarget{pool: &corev1alpha1.RuntimePool{}}, want: minimum},
		{name: "short pool timeout", target: acpDispatchTarget{pool: &corev1alpha1.RuntimePool{Spec: corev1alpha1.RuntimePoolSpec{ColdStartTimeoutSeconds: 30}}}, want: minimum},
		{name: "long pool timeout", target: acpDispatchTarget{pool: &corev1alpha1.RuntimePool{Spec: corev1alpha1.RuntimePoolSpec{ColdStartTimeoutSeconds: 300}}}, want: 5 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := runtimeSessionCreateTimeout(test.target); got != test.want {
				t.Fatalf("runtimeSessionCreateTimeout() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestRuntimeSessionCreateExpiresAtUsesDurableIssuedAt(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, time.September, 2, 7, 0, 0, 0, time.UTC)
	target := acpDispatchTarget{pool: &corev1alpha1.RuntimePool{Spec: corev1alpha1.RuntimePoolSpec{ColdStartTimeoutSeconds: 600}}}
	if got, want := runtimeSessionCreateExpiresAt(issuedAt, target), issuedAt.Add(10*time.Minute); !got.Equal(want) {
		t.Fatalf("RuntimeSession create expiry = %s, want %s", got, want)
	}
}

func TestRuntimeSessionCreateRenewalExpiresAtUsesShortestAuthorization(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, time.September, 2, 7, 0, 0, 0, time.UTC)
	createExpiresAt := issuedAt.Add(10 * time.Minute)
	if got, want := runtimeSessionCreateRenewalExpiresAt(issuedAt, createExpiresAt, true), issuedAt.Add(artifactcap.MaxCapabilityTTL); !got.Equal(want) {
		t.Fatalf("RuntimeSession renewal expiry with workspace authorization = %s, want %s", got, want)
	}
	if got := runtimeSessionCreateRenewalExpiresAt(issuedAt, createExpiresAt, false); !got.Equal(createExpiresAt) {
		t.Fatalf("RuntimeSession renewal expiry without workspace authorization = %s, want %s", got, createExpiresAt)
	}
}

func TestRuntimeSessionCreateAuthorizationNeedsRenewal(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.September, 2, 7, 0, 0, 0, time.UTC)
	if !runtimeSessionCreateAuthorizationNeedsRenewal(now.Add(runtimeSessionCreateRenewalMargin), now) {
		t.Fatal("authorization at the renewal margin was treated as reusable")
	}
	if runtimeSessionCreateAuthorizationNeedsRenewal(now.Add(runtimeSessionCreateRenewalMargin+time.Nanosecond), now) {
		t.Fatal("authorization beyond the renewal margin was rotated early")
	}
}

func TestReconcilePlannedTaskScopedRuntimeSessionReusesAdmissibleSession(t *testing.T) {
	profileDigest := harnessv2.ProfileDigest(testControlDigestForDispatcher("task-scoped-recovery-profile"))
	runtimeFence := harnessv2.Fence{
		RuntimeInstanceID: "pod-uid.boot-id", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: acpDispatcherTestPoolUID, RuntimePoolGeneration: 1,
		RuntimeProfileDigest: profileDigest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID: "task-scoped-recovery-uid", RuntimeSessionGeneration: 1,
	}
	descriptor := harnessv2.RuntimeSessionDescriptor{
		RuntimeSessionID:  harnessv2.RuntimeSessionID(runtimeSessionID(runtimeFence)),
		RuntimeSessionUID: runtimeFence.RuntimeSessionUID, Generation: runtimeFence.RuntimeSessionGeneration,
		State: harnessv2.RuntimeSessionStateIdle, LastTransitionAt: time.Now().UTC(),
	}
	statusResponse := dispatcherRuntimeStatusResponse(profileDigest, descriptor)
	if err := statusResponse.Validate(); err != nil {
		t.Fatalf("build task-scoped recovery status: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != harnessv2.StatusPath {
			http.NotFound(w, r)
			return
		}
		writeDispatcherJSON(w, statusResponse)
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
		harnessv2.WithStatusCapabilityBinding(harnessv2.StatusCapabilityBinding{RuntimeProfileDigest: profileDigest}),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task-scoped-recovery"}}
	reused, requeued, err := (&ACPDispatcher{}).reconcilePlannedTaskScopedRuntimeSession(
		context.Background(), runtimeClient, task, "attempt", store.ControllerEpochFence{}, runtimeFence,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reused || requeued {
		t.Fatalf("task-scoped RuntimeSession recovery = reused %t, requeued %t; want true, false", reused, requeued)
	}
}

func TestReconcilePlannedTaskScopedRuntimeSessionRequeuesNonAdmissibleSession(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "task-scoped-recovery.db"))
	defer closeStore()
	task := runtimePoolReservationTestTask(
		"task-scoped-terminal-recovery", "99999999-1111-2222-3333-444444444444", acpDispatcherTestPoolUID,
	)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(task.DeepCopy()).Build()
	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionReserved, OperationID: "task-scoped-reserved",
		OperationDigest: testControlDigestForDispatcher("task-scoped-reserved"), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	initialGeneration, err := taskScopedRuntimeSessionGeneration(attempt)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []store.PromptExecutionState{store.PromptExecutionSessionStarting, store.PromptExecutionPlanned} {
		operation := "task-scoped-" + string(next)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: next, OperationID: operation, OperationDigest: testControlDigestForDispatcher(operation),
			RuntimeInstanceID: "pod-uid.boot-id", SessionUID: string(task.UID),
			SessionLeaseGeneration: int64(initialGeneration), UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	profileDigest := harnessv2.ProfileDigest(testControlDigestForDispatcher("task-scoped-terminal-profile"))
	runtimeFence := harnessv2.Fence{
		RuntimeInstanceID: "pod-uid.boot-id", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: acpDispatcherTestPoolUID, RuntimePoolGeneration: 1,
		RuntimeProfileDigest: profileDigest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID: harnessv2.RuntimeSessionUID(task.UID), RuntimeSessionGeneration: initialGeneration,
	}
	descriptor := harnessv2.RuntimeSessionDescriptor{
		RuntimeSessionID:  harnessv2.RuntimeSessionID(runtimeSessionID(runtimeFence)),
		RuntimeSessionUID: runtimeFence.RuntimeSessionUID, Generation: runtimeFence.RuntimeSessionGeneration,
		State: harnessv2.RuntimeSessionStatePoisoned, LastTransitionAt: time.Now().UTC(),
	}
	statusResponse := dispatcherRuntimeStatusResponse(profileDigest, descriptor)
	if err := statusResponse.Validate(); err != nil {
		t.Fatalf("build non-admissible task-scoped status: %v", err)
	}
	var deleteCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+harnessv2.StatusPath, func(w http.ResponseWriter, _ *http.Request) {
		writeDispatcherJSON(w, statusResponse)
	})
	mux.HandleFunc("DELETE /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.DeleteRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode task-scoped RuntimeSession delete: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		deleteCalls.Add(1)
		writeDispatcherJSON(w, harnessv2.DeleteRuntimeSessionResponse{
			Protocol:       harnessv2.ProtocolVersion,
			Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			State:          harnessv2.RuntimeSessionStateDeleted,
			Tombstone:      testDeleteTombstone(request, time.Now().UTC()),
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
		harnessv2.WithStatusCapabilityBinding(harnessv2.StatusCapabilityBinding{RuntimeProfileDigest: profileDigest}),
	)
	if err != nil {
		t.Fatal(err)
	}
	task.Status.Execution.State = corev1alpha1.TaskExecutionStatePlanned
	task.Status.Execution.RuntimeInstanceID = string(runtimeFence.RuntimeInstanceID)
	task.Status.Execution.RuntimeSessionUID = string(runtimeFence.RuntimeSessionUID)
	task.Status.Execution.RuntimeSessionGeneration = int64(runtimeFence.RuntimeSessionGeneration)
	planned := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), planned); err != nil {
		t.Fatal(err)
	}
	planned.Status = *task.Status.DeepCopy()
	if err := kubeClient.Status().Update(ctx, planned); err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore}
	reused, requeued, err := dispatcher.reconcilePlannedTaskScopedRuntimeSession(
		ctx, runtimeClient, task, attempt.ID, fence, runtimeFence,
	)
	if err != nil {
		t.Fatal(err)
	}
	if reused || !requeued || deleteCalls.Load() != 1 {
		t.Fatalf("task-scoped RuntimeSession recovery = reused %t, requeued %t, deletes %d; want false, true, 1", reused, requeued, deleteCalls.Load())
	}
	recoveredAttempt, err := controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recoveredAttempt.ExecutionState != store.PromptExecutionReserved {
		t.Fatalf("recovered PromptAttempt state = %s, want %s", recoveredAttempt.ExecutionState, store.PromptExecutionReserved)
	}
	nextGeneration, err := taskScopedRuntimeSessionGeneration(recoveredAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if nextGeneration <= initialGeneration {
		t.Fatalf("recovered task-scoped RuntimeSession generation = %d, want greater than %d", nextGeneration, initialGeneration)
	}
	currentTask := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), currentTask); err != nil {
		t.Fatal(err)
	}
	if currentTask.Status.Execution == nil || currentTask.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved ||
		currentTask.Status.Execution.RuntimeSessionUID != "" || currentTask.Status.Execution.RuntimeSessionGeneration != 0 {
		t.Fatalf("requeued Task execution = %#v", currentTask.Status.Execution)
	}
}

func TestRotateExpiredSessionBoundRuntimeSessionCreation(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "expired-session-create.db"))
	defer closeStore()
	task := runtimePoolReservationTestTask("expired-session-create", "expired-session-create-uid", acpDispatcherTestPoolUID)
	task.Status.Execution.State = corev1alpha1.TaskExecutionStatePlanned
	task.Status.Execution.RuntimeSessionUID = "durable-session-uid"
	task.Status.Execution.RuntimeSessionGeneration = 1
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(task.DeepCopy()).Build()
	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []store.PromptExecutionState{
		store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned,
	} {
		operation := "expired-session-create-" + string(next)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: next, OperationID: operation, OperationDigest: testControlDigestForDispatcher(operation),
			UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	profileDigest := harnessv2.ProfileDigest(testControlDigestForDispatcher("expired-session-create-profile"))
	session := &acpTaskSession{
		Binding: ACPRuntimeSessionBinding{
			SessionUID: "durable-session-uid", Generation: 1, ProfileDigest: profileDigest,
			RuntimeInstanceID: "pod-uid.boot-id", SupervisorBootID: "boot-id",
			WorkspaceDigest: testControlDigestForDispatcher("old-workspace"),
		},
		LeaseGeneration: 1,
	}
	runtimeFence := harnessv2.Fence{
		RuntimeInstanceID: session.Binding.RuntimeInstanceID, SupervisorBootID: session.Binding.SupervisorBootID,
		RuntimeProfileDigest: profileDigest, RuntimeSessionUID: harnessv2.RuntimeSessionUID(session.Binding.SessionUID),
		RuntimeSessionGeneration: session.Binding.Generation,
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore}
	if err := dispatcher.rotateExpiredSessionBoundRuntimeSessionCreation(
		ctx, task, attempt.ID, fence, session, &runtimeFence,
	); err != nil {
		t.Fatal(err)
	}
	if session.Binding.Generation != 2 || runtimeFence.RuntimeSessionGeneration != 2 ||
		!session.Binding.RecreationRequired || session.Binding.WorkspaceDigest != "" || !session.requeued {
		t.Fatalf("rotated session binding = %#v, fence generation = %d, requeued = %t", session.Binding, runtimeFence.RuntimeSessionGeneration, session.requeued)
	}
	currentAttempt, err := controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if currentAttempt.ExecutionState != store.PromptExecutionReserved {
		t.Fatalf("rotated PromptAttempt state = %s, want %s", currentAttempt.ExecutionState, store.PromptExecutionReserved)
	}
	currentTask := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), currentTask); err != nil {
		t.Fatal(err)
	}
	if currentTask.Status.Execution == nil || currentTask.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved ||
		currentTask.Status.Execution.RuntimeSessionGeneration != 2 || !currentTask.Status.Execution.RuntimeSessionRecreationPending {
		t.Fatalf("rotated Task execution = %#v", currentTask.Status.Execution)
	}
}

func TestACPTaskDeadlineIncludesTimeBeforeRuntimeAdmission(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.July, 30, 12, 0, 0, 0, time.UTC)
	timeout := metav1.Duration{Duration: 5 * time.Minute}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			CreationTimestamp: metav1.NewTime(now.Add(-4 * time.Minute)),
			Annotations:       map[string]string{acpRuntimeQueuedAtAnnotation: now.Add(-time.Minute).Format(time.RFC3339Nano)},
		},
		Spec: corev1alpha1.TaskSpec{Timeout: &timeout},
	}
	deadline, ok := acpTaskDeadline(task, now)
	if !ok || !deadline.Equal(now.Add(time.Minute)) {
		t.Fatalf("deadline = %s, %v; want %s, true", deadline, ok, now.Add(time.Minute))
	}

	task.CreationTimestamp = metav1.Time{}
	deadline, ok = acpTaskDeadline(task, now)
	if !ok || !deadline.Equal(now.Add(4*time.Minute)) {
		t.Fatalf("queue-derived deadline = %s, %v; want %s, true", deadline, ok, now.Add(4*time.Minute))
	}

	task.Spec.Timeout = nil
	if deadline, ok = acpTaskDeadline(task, now); ok || !deadline.IsZero() {
		t.Fatalf("unbound default deadline = %s, %v; want zero, false", deadline, ok)
	}
	task.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{
		ContractVersion: corev1alpha1.AgentRuntimeContractVersion("orka.harness.v1"),
	}
	if deadline, ok = acpTaskDeadline(task, now); ok || !deadline.IsZero() {
		t.Fatalf("harness v1 default deadline = %s, %v; want zero, false", deadline, ok)
	}
	task.Status.AgentExecutionBinding = testACPExecuteBindingForDispatcher()
	deadline, ok = acpTaskDeadline(task, now)
	if !ok || !deadline.Equal(now.Add(defaultACPTaskTimeout-time.Minute)) {
		t.Fatalf("default deadline = %s, %v; want %s, true", deadline, ok, now.Add(defaultACPTaskTimeout-time.Minute))
	}
	for _, duration := range []time.Duration{0, -time.Minute} {
		task.Spec.Timeout = &metav1.Duration{Duration: duration}
		deadline, ok = acpTaskDeadline(task, now)
		if !ok || !deadline.Equal(now.Add(defaultACPTaskTimeout-time.Minute)) {
			t.Fatalf("nonpositive %s deadline = %s, %v; want %s, true", duration, deadline, ok, now.Add(defaultACPTaskTimeout-time.Minute))
		}
	}
}

func TestACPTaskRuntimeContextUsesDefaultDeadline(t *testing.T) {
	t.Parallel()
	createdAt := time.Now().UTC().Add(-time.Minute)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(createdAt)},
		Status: corev1alpha1.TaskStatus{
			AgentExecutionBinding: testACPExecuteBindingForDispatcher(),
		},
	}
	runtimeCtx, cancel := (&ACPDispatcher{}).newTaskRuntimeContext(context.Background(), task)
	defer cancel()

	deadline, ok := runtimeCtx.Deadline()
	want := createdAt.Add(defaultACPTaskTimeout)
	if !ok || !deadline.Equal(want) {
		t.Fatalf("runtime context deadline = %s, %v; want %s, true", deadline, ok, want)
	}
	if err := runtimeCtx.Err(); err != nil {
		t.Fatalf("runtime context expired before the default deadline: %v", err)
	}
}

func TestRuntimeSessionStartFailureMessageAllowsOnlyKnownStages(t *testing.T) {
	t.Parallel()
	const fallback = "runtime session failed to start"
	allowed := &harnessv2.ClientError{
		StatusCode: http.StatusInternalServerError,
		Code:       harnessv2.ErrorCodeSessionPoisoned,
		Message:    "runtime session failed during provider adapter initialization",
	}
	if got := runtimeSessionStartFailureMessage(allowed); got != allowed.Message {
		t.Fatalf("known stage message = %q", got)
	}
	for _, stage := range []acp.SessionCreationStage{
		acp.SessionStageDurableWorkspacePreparation, acp.SessionStageMergeWorkspaceCapture,
		acp.SessionStageNativeSessionInstallation, acp.SessionStageIdentityAllocation,
	} {
		reported := &harnessv2.ClientError{StatusCode: http.StatusInternalServerError, Code: harnessv2.ErrorCodeSessionPoisoned, Message: stage.FailureMessage()}
		if got := runtimeSessionStartFailureMessage(reported); got != "runtime session failed during "+stage.String() {
			t.Fatalf("stage %q message = %q", stage, got)
		}
	}
	status, code, diagnostic := runtimeSessionStartDiagnostic(allowed)
	if status != http.StatusInternalServerError || code != harnessv2.ErrorCodeSessionPoisoned || diagnostic != allowed.Message {
		t.Fatalf("known stage diagnostic = %d/%s/%q", status, code, diagnostic)
	}
	unknown := &harnessv2.ClientError{StatusCode: http.StatusBadRequest, Code: harnessv2.ErrorCodeInvalidRequest, Message: "runtime session failed during provider-secret-must-not-leak"}
	if got := runtimeSessionStartFailureMessage(unknown); got != fallback {
		t.Fatalf("unknown stage message = %q", got)
	}
	status, code, diagnostic = runtimeSessionStartDiagnostic(unknown)
	if status != http.StatusBadRequest || code != harnessv2.ErrorCodeInvalidRequest || diagnostic != "runtime session request rejected before classified creation" {
		t.Fatalf("unknown stage diagnostic = %d/%s/%q", status, code, diagnostic)
	}
	unknown.Message = "  fixed server detail\nwith control  "
	if got := boundedRuntimeSessionServerMessage(unknown); got != "fixed server detailwith control" {
		t.Fatalf("bounded server message = %q", got)
	}
	if got := runtimeSessionStartFailureMessage(errors.New("raw-secret")); got != fallback {
		t.Fatalf("raw error message = %q", got)
	}
	for _, message := range []string{acp.SessionStageWorkspaceValidation.FailureMessage(), acp.WorkspaceValidationFailedMessage, acp.OpenCodeProjectConfigurationRejectedMessage} {
		rejected := &harnessv2.ClientError{StatusCode: http.StatusBadRequest, Code: harnessv2.ErrorCodeInvalidRequest, Message: message}
		if got := runtimeSessionStartFailureMessage(rejected); got != message {
			t.Fatalf("workspace rejection message = %q, want %q", got, message)
		}
	}
	rejectedWithDetail := &harnessv2.ClientError{
		StatusCode: http.StatusBadRequest, Code: harnessv2.ErrorCodeInvalidRequest,
		Message: acp.OpenCodeProjectConfigurationRejectedMessage + ": found secret-path",
	}
	if got := runtimeSessionStartFailureMessage(rejectedWithDetail); got != fallback {
		t.Fatalf("workspace rejection with appended detail = %q", got)
	}
}

func TestMarkTaskRuntimePoolWorkspaceResumeLost(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := runtimePoolReservationTestTask("resume-lost", "resume-lost-uid", acpDispatcherTestPoolUID)
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: task.Status.Execution.RuntimePoolName, UID: acpDispatcherTestPoolUID},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pool).Build()
	dispatcher := &ACPDispatcher{Client: kubeClient, APIReader: kubeClient}
	resumeLost := &harnessv2.ClientError{
		Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusConflict,
		Code: harnessv2.ErrorCodeWorkspaceResumeLost, Retryable: false,
	}
	if !runtimeSessionWorkspaceResumeLost(resumeLost) {
		t.Fatal("workspace resume loss was not recognized")
	}
	resumeLost.Retryable = true
	if runtimeSessionWorkspaceResumeLost(resumeLost) {
		t.Fatal("retryable error was classified as terminal workspace resume loss")
	}
	resumeLost.Retryable = false
	if err := dispatcher.markTaskRuntimePoolWorkspaceResumeLost(context.Background(), task); err != nil {
		t.Fatalf("mark workspace resume loss: %v", err)
	}
	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(current.Annotations[runtimePoolWorkspaceResumeLostAnnotation]) == "" {
		t.Fatal("RuntimePool workspace resume loss was not recorded")
	}
}

func TestRuntimeSessionCreationMayHaveApplied(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "ambiguous write", err: &harnessv2.ClientError{WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteAmbiguous}}, want: true},
		{name: "zero bytes", err: &harnessv2.ClientError{WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteZeroBytes}}, want: false},
		{name: "definitive HTTP rejection", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusUnprocessableEntity, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteComplete}}, want: false},
		{name: "ambiguous server failure", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusInternalServerError, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteComplete}}, want: true},
		{name: "create digest conflict records an earlier send", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusConflict, Code: harnessv2.ErrorCodeDigestConflict, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteComplete}}, want: true},
		{name: "other conflict rejection", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusConflict, Code: harnessv2.ErrorCodeInvalidRequest, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteComplete}}, want: false},
		{name: "protocol failure after write", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorProtocol, StatusCode: http.StatusOK, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteComplete}}, want: true},
		{name: "non client error", err: errors.New("transport setup failed"), want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeSessionCreationMayHaveApplied(tc.err); got != tc.want {
				t.Fatalf("runtimeSessionCreationMayHaveApplied() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRetryableUnsentMutationCanRetry(t *testing.T) {
	zeroWrite := harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteZeroBytes}
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "retryable zero write",
			err:  &harnessv2.ClientError{Kind: harnessv2.ClientErrorValidation, Retryable: true, WriteEvidence: zeroWrite},
			want: true,
		},
		{
			name: "nonretryable zero write",
			err:  &harnessv2.ClientError{Kind: harnessv2.ClientErrorValidation, WriteEvidence: zeroWrite},
		},
		{
			name: "retryable ambiguous write",
			err: &harnessv2.ClientError{
				Kind: harnessv2.ClientErrorTransport, Retryable: true,
				WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteAmbiguous},
			},
		},
		{name: "non client error", err: errors.New("validation unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := retryableUnsentMutationCanRetry(test.err); got != test.want {
				t.Fatalf("retryableUnsentMutationCanRetry() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRetryableUnsentPromptCanRequeue(t *testing.T) {
	zeroWrite := harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteZeroBytes}
	ambiguousWrite := harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteAmbiguous}
	retryableZeroWrite := &harnessv2.ClientError{Retryable: true, WriteEvidence: zeroWrite}
	for _, test := range []struct {
		name              string
		accepted          bool
		summary           harnessv2.PromptStreamSummary
		runtimeContextErr error
		err               error
		want              bool
	}{
		{name: "retryable zero write", summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, err: retryableZeroWrite, want: true},
		{name: "callback accepted", accepted: true, summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, err: retryableZeroWrite},
		{name: "summary accepted", summary: harnessv2.PromptStreamSummary{Accepted: true, WriteEvidence: zeroWrite}, err: retryableZeroWrite},
		{name: "task cancelled", summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, runtimeContextErr: context.Canceled, err: retryableZeroWrite},
		{name: "task deadline", summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, runtimeContextErr: context.DeadlineExceeded, err: retryableZeroWrite},
		{name: "nonretryable zero write", summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, err: &harnessv2.ClientError{WriteEvidence: zeroWrite}},
		{name: "retryable ambiguous client write", summary: harnessv2.PromptStreamSummary{WriteEvidence: ambiguousWrite}, err: &harnessv2.ClientError{Retryable: true, WriteEvidence: ambiguousWrite}},
		{name: "ambiguous summary", summary: harnessv2.PromptStreamSummary{WriteEvidence: ambiguousWrite}, err: retryableZeroWrite},
		{name: "non client error", summary: harnessv2.PromptStreamSummary{WriteEvidence: zeroWrite}, err: errors.New("validation unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := retryableUnsentPromptCanRequeue(test.accepted, test.summary, test.runtimeContextErr, test.err); got != test.want {
				t.Fatalf("retryableUnsentPromptCanRequeue() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestPublicationTerminalStateMapping(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		state store.PublicationState
		want  harnessv2.PublicationTerminalState
	}{
		{store.PublicationVerifiedExact, harnessv2.PublicationTerminalVerifiedExact},
		{store.PublicationDeliveredSuperseded, harnessv2.PublicationTerminalDeliveredSuperseded},
		{store.PublicationCancelledBeforePublish, harnessv2.PublicationTerminalCancelledBeforePublish},
		{store.PublicationDeliveryConflict, harnessv2.PublicationTerminalDeliveryConflict},
		{store.PublicationCredentialBlocked, harnessv2.PublicationTerminalCredentialBlocked},
		{store.PublicationPreparationFailed, harnessv2.PublicationTerminalPreparationFailed},
		{store.PublicationOutcomeUnknown, harnessv2.PublicationTerminalOutcomeUnknown},
	} {
		got, err := publicationTerminalState(test.state)
		if err != nil || got != test.want {
			t.Fatalf("publicationTerminalState(%s) = %q, %v, want %q", test.state, got, err, test.want)
		}
	}
	if _, err := publicationTerminalState(store.PublicationPublishing); err == nil {
		t.Fatal("nonterminal publication state was accepted")
	}
}

func TestFinalizeRuntimeSessionPublicationTreatsNotFoundAsSuccess(t *testing.T) {
	var operationIDs []harnessv2.OperationID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.FinalizeRuntimeSessionPublicationRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode publication finalization: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		operationIDs = append(operationIDs, request.Metadata.OperationID)
		writeDispatcherJSONStatus(w, http.StatusNotFound, harnessv2.ErrorResponse{
			Protocol: harnessv2.ProtocolVersion, Code: harnessv2.ErrorCodeInvalidRequest, Message: "runtime session not found",
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL, harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "finalize", UID: types.UID("88888888-8888-8888-8888-888888888888")},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt-finalize"}},
	}
	fence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1, RuntimeProfileDigest: harnessv2.ProfileDigest(testControlDigestForDispatcher("finalize-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion, RuntimeSessionUID: "session-finalize", RuntimeSessionGeneration: 1,
	}
	finalization := runtimeSessionPublicationFinalization{
		WorkspaceDeltaID: "delta-prompt-finalize", PublicationID: "publication-1", PublicationGeneration: 1, PublicationVersion: 7,
		TerminalState: harnessv2.PublicationTerminalVerifiedExact, TerminalReceiptDigest: testControlDigestForDispatcher("receipt"),
	}
	dispatcher := &ACPDispatcher{}
	for range 2 {
		if err := dispatcher.finalizeRuntimeSessionPublication(
			context.Background(), runtimeClient, "runtime-session-finalize-g1", task, fence, finalization,
		); err != nil {
			t.Fatalf("finalizeRuntimeSessionPublication(not found) = %v, want success", err)
		}
	}
	if len(operationIDs) != 2 || operationIDs[0] == operationIDs[1] {
		t.Fatalf("publication finalization operation IDs = %v, want two unique recovery-safe identities", operationIDs)
	}
	for _, operationID := range operationIDs {
		if !strings.HasPrefix(string(operationID), "fp-") {
			t.Fatalf("publication finalization operation ID = %q, want fp- prefix", operationID)
		}
	}
}

func TestDeleteRuntimeSessionTreatsNotFoundAsSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeDispatcherJSONStatus(w, http.StatusNotFound, harnessv2.ErrorResponse{
			Protocol: harnessv2.ProtocolVersion, Code: harnessv2.ErrorCodeInvalidRequest,
			Message: "runtime session not found", Retryable: false,
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cleanup", UID: types.UID("99999999-9999-9999-9999-999999999999")},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt-cleanup"}},
	}
	fence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1,
		RuntimeProfileDigest: harnessv2.ProfileDigest(testControlDigestForDispatcher("cleanup-profile")), ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID: "session-cleanup", RuntimeSessionGeneration: 1,
	}
	if err := (&ACPDispatcher{}).deleteRuntimeSession(context.Background(), runtimeClient, "runtime-session-cleanup-g1", task, fence, "test"); err != nil {
		t.Fatalf("deleteRuntimeSession(not found) = %v, want success", err)
	}
}

func TestDeleteRuntimeSessionAcceptsExactTombstoneReplay(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.DeleteRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode delete replay: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now().UTC()
		writeDispatcherJSON(w, harnessv2.DeleteRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion,
			Classification: harnessv2.Classification{
				Class: harnessv2.RequestClassificationDuplicate, Phase: harnessv2.OperationPhaseDeleted,
			},
			State: harnessv2.RuntimeSessionStateDeleted,
			Tombstone: harnessv2.RuntimeSessionTombstone{
				RuntimeSessionUID:        request.Metadata.Fence.RuntimeSessionUID,
				RuntimeSessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
				RuntimeProfileDigest:     request.Metadata.Fence.RuntimeProfileDigest,
				DeletedAt:                now,
				Operations: []harnessv2.OperationRecord{{
					OperationID: request.Metadata.OperationID, RequestDigest: request.Metadata.RequestDigest,
					Phase: harnessv2.OperationPhaseDeleted, RecordedAt: now, UpdatedAt: now,
				}},
			},
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cleanup-replay", UID: types.UID("98989898-9898-9898-9898-989898989898")},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt-cleanup-replay"}},
	}
	fence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1,
		RuntimeProfileDigest:       harnessv2.ProfileDigest(testControlDigestForDispatcher("cleanup-replay-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID:          "session-cleanup-replay",
		RuntimeSessionGeneration:   1,
	}
	if err := (&ACPDispatcher{}).deleteRuntimeSession(
		context.Background(), runtimeClient, "runtime-session-cleanup-replay-g1", task, fence, "retry",
	); err != nil {
		t.Fatalf("deleteRuntimeSession(tombstone replay) = %v, want success", err)
	}
}

func TestPromptStreamDiagnosticIsBoundedAndClassified(t *testing.T) {
	if got := promptStreamDiagnostic(fmt.Errorf("wrapped: %w", harnessv2.ErrMissingTerminalEvent)); got != promptStreamMissingTerminalDiagnostic {
		t.Fatalf("missing-terminal diagnostic = %q", got)
	}
	if got := promptStreamDiagnostic(fmt.Errorf("wrapped: %w", harnessv2.ErrEventRateExceeded)); got != "runtime update rate exceeded the negotiated limit" {
		t.Fatalf("rate diagnostic = %q", got)
	}
	if got := promptStreamDiagnostic(fmt.Errorf("wrapped: %w", harnessv2.ErrEventByteRateExceeded)); got != "runtime update byte rate exceeded the protocol limit" {
		t.Fatalf("byte-rate diagnostic = %q", got)
	}
	if got := promptStreamDiagnostic(errors.New("provider-secret-must-not-leak")); got != "non-client prompt stream error" {
		t.Fatalf("generic diagnostic = %q", got)
	}
	if got := promptStreamDiagnostic(acpUpdatePersistenceError(errors.New("store unavailable"))); got != "local execution update persistence failed" {
		t.Fatalf("persistence diagnostic = %q", got)
	}
}

func TestAppendPromptStreamFailureLifecycleIfNewClosesMissingTerminal(t *testing.T) {
	ctx := context.Background()
	eventStore := storetest.NewFakeExecutionEventStore()
	journalState, err := (v2eventjournal.Journal{
		EventStore: eventStore,
		MapContext: v2eventjournal.MapContext{
			Namespace: acpDispatcherTestNamespace, TaskName: acpDispatcherMissingTerminalTask, StreamID: acpDispatcherMissingTerminalTask,
		},
	}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	accepted := harnessv2.Event{
		Protocol: harnessv2.ProtocolVersion,
		Type:     harnessv2.EventAccepted,
		Identity: harnessv2.EventIdentity{
			RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id",
			RuntimeSessionUID: acpDispatcherRuntimeSession, RuntimeSessionGeneration: 1,
			TaskUID: acpDispatcherTaskUID, TaskAttempt: 1, PromptID: "prompt-missing-terminal", Sequence: 1,
			RequestDigest: harnessv2.RequestDigest(testControlDigestForDispatcher(acpDispatcherMissingTerminalTask)), Timestamp: now,
		},
		Accepted: &harnessv2.AcceptedEvent{
			AcceptedAt: now,
			Lease: harnessv2.PromptLease{
				Generation: 1, IssuedAt: now, ExpiresAt: now.Add(time.Minute),
			},
			ACPVersion: harnessv2.ACPProfileV1,
		},
	}
	if appended, isNew, err := journalState.AppendPromptLifecycleIfNew(ctx, accepted); err != nil || !isNew || appended == nil {
		t.Fatalf("append accepted lifecycle = %#v new=%t err=%v", appended, isNew, err)
	}
	if err := appendPromptStreamFailureLifecycleIfNew(
		ctx, journalState, now.Add(time.Second), harnessv2.ErrMissingTerminalEvent,
	); err != nil {
		t.Fatal(err)
	}
	listed, err := eventStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
		Namespace: acpDispatcherTestNamespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: acpDispatcherMissingTerminalTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Type != executionevents.ExecutionEventTypeModelRequestStarted ||
		listed[1].Type != executionevents.ExecutionEventTypeModelRequestFailed {
		t.Fatalf("missing-terminal lifecycle = %#v", listed)
	}
	var content map[string]any
	if err := json.Unmarshal(listed[1].Content, &content); err != nil {
		t.Fatal(err)
	}
	if content["controllerSynthesized"] != true || content["message"] != promptStreamMissingTerminalDiagnostic {
		t.Fatalf("missing-terminal lifecycle content = %#v", content)
	}
}

func TestPromptUpdatePersistenceFailureCancelsAndFailsWithoutRuntimeLost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "event-persistence.db"))
	defer closeStore()

	taskUID := types.UID("96969696-9696-9696-9696-969696969696")
	promptID := "prompt-event-persistence-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: acpDispatcherTestNamespace, Name: "event-persistence", UID: taskUID},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "persist updates"},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateRunning, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("event-persistence"), ControllerEpoch: fence.Epoch,
		}},
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []store.PromptExecutionState{
		store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned,
		store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning,
	} {
		operation := "event-persistence-" + string(next)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: next, OperationID: operation, OperationDigest: testControlDigestForDispatcher(operation), UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	var cancelCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/cancel") {
			http.NotFound(w, r)
			return
		}
		var request harnessv2.CancelPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode cancellation: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Reason != harnessv2.CancelReasonStreamDisconnected {
			t.Errorf("cancel reason = %q", request.Reason)
		}
		cancelCalls.Add(1)
		writeDispatcherJSON(w, harnessv2.CancelPromptResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			BarrierState: harnessv2.CancellationBarrierSettled, SettlementProven: true,
			Settlement: harnessv2.PromptSettlement{
				TerminalEvent: harnessv2.EventCancelled, Outcome: harnessv2.PromptOutcomeCancelled,
				StopReason: harnessv2.ACPStopReasonCancelled, SettledAt: time.Now().UTC(),
			},
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	runtimeFence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: uint64(fence.Epoch),
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1,
		RuntimeProfileDigest:       harnessv2.ProfileDigest(testControlDigestForDispatcher("event-persistence-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID:          acpDispatcherRuntimeSessionUID, RuntimeSessionGeneration: 1,
	}
	currentEpoch, err := controlStore.GetControllerEpoch(ctx, fence.Name)
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, fence.HolderID)
	epochs.current = currentEpoch
	close(epochs.ready)
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	if err := dispatcher.handlePromptStreamError(
		ctx, nil, runtimeClient, "runtime-session-1", task.DeepCopy(), attempt.ID, fence, runtimeFence,
		nil, true, harnessv2.RequestWriteEvidence{}, nil,
		acpUpdatePersistenceError(errors.New("event store unavailable")), nil,
	); err != nil {
		t.Fatal(err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel calls = %d, want 1", cancelCalls.Load())
	}
	completed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), completed); err != nil {
		t.Fatal(err)
	}
	if completed.Status.Execution == nil || completed.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
		completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeFailed ||
		completed.Status.Execution.Reason != corev1alpha1.TaskExecutionReason("ExecutionEventPersistenceFailed") {
		t.Fatalf("persistence failure status = %#v", completed.Status.Execution)
	}
	if completed.Status.Execution.Reason == corev1alpha1.TaskExecutionReason("RuntimeLost") {
		t.Fatalf("persistence failure was misclassified as runtime loss: %#v", completed.Status.Execution)
	}
	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionFailed {
		t.Fatalf("persistence failure attempt state = %s, want %s", attempt.ExecutionState, store.PromptExecutionFailed)
	}
}

type promptStreamLifecycleFixture struct {
	ctx            context.Context
	dispatcher     *ACPDispatcher
	runtimeClient  *harnessv2.Client
	task           *corev1alpha1.Task
	attemptID      string
	fence          store.ControllerEpochFence
	runtimeFence   harnessv2.Fence
	journalState   *v2eventjournal.State
	eventStore     *storetest.FakeExecutionEventStore
	controlStore   *controlTestStore
	cancelRequests chan harnessv2.CancelPromptRequest
}

func newPromptStreamLifecycleFixture(
	t *testing.T,
	settlement harnessv2.PromptSettlement,
) *promptStreamLifecycleFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "stream-lifecycle.db"))
	t.Cleanup(closeStore)

	const promptID = "prompt-stream-lifecycle-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: acpDispatcherTestNamespace, Name: "stream-lifecycle", UID: types.UID("95959595-9595-9595-9595-959595959595"),
		},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "persist prompt lifecycle"},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateRunning, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("stream-lifecycle"), ControllerEpoch: fence.Epoch,
		}},
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []store.PromptExecutionState{
		store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned,
		store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning,
	} {
		operation := "stream-lifecycle-" + string(next)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: next, OperationID: operation, OperationDigest: testControlDigestForDispatcher(operation), UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	cancelRequests := make(chan harnessv2.CancelPromptRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/cancel") {
			http.NotFound(w, r)
			return
		}
		var request harnessv2.CancelPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode cancellation: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cancelRequests <- request
		writeDispatcherJSON(w, harnessv2.CancelPromptResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			BarrierState: harnessv2.CancellationBarrierSettled, SettlementProven: true, Settlement: settlement,
		})
	}))
	t.Cleanup(server.Close)
	runtimeClient, err := harnessv2.NewClient(
		server.URL,
		harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	runtimeFence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: uint64(fence.Epoch),
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1,
		RuntimeProfileDigest:       harnessv2.ProfileDigest(testControlDigestForDispatcher("stream-lifecycle-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		RuntimeSessionUID:          acpDispatcherRuntimeSessionUID, RuntimeSessionGeneration: 1,
	}
	currentEpoch, err := controlStore.GetControllerEpoch(ctx, fence.Name)
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, fence.HolderID)
	epochs.current = currentEpoch
	close(epochs.ready)

	eventStore := storetest.NewFakeExecutionEventStore()
	journalState, err := (v2eventjournal.Journal{
		EventStore: eventStore,
		MapContext: v2eventjournal.MapContext{
			Namespace: task.Namespace, TaskName: task.Name, StreamID: task.Name,
		},
	}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	accepted := harnessv2.Event{
		Protocol: harnessv2.ProtocolVersion,
		Type:     harnessv2.EventAccepted,
		Identity: harnessv2.EventIdentity{
			RuntimeInstanceID: runtimeFence.RuntimeInstanceID, SupervisorBootID: runtimeFence.SupervisorBootID,
			RuntimeSessionUID: runtimeFence.RuntimeSessionUID, RuntimeSessionGeneration: runtimeFence.RuntimeSessionGeneration,
			TaskUID: harnessv2.TaskUID(task.UID), TaskAttempt: 1, PromptID: harnessv2.PromptID(promptID), Sequence: 1,
			RequestDigest: harnessv2.RequestDigest(task.Status.Execution.RequestDigest), Timestamp: now,
		},
		Accepted: &harnessv2.AcceptedEvent{
			AcceptedAt: now,
			Lease: harnessv2.PromptLease{
				Generation: 1, IssuedAt: now, ExpiresAt: now.Add(time.Minute),
			},
			ACPVersion: harnessv2.ACPProfileV1,
		},
	}
	if appended, isNew, err := journalState.AppendPromptLifecycleIfNew(ctx, accepted); err != nil || !isNew || appended == nil {
		t.Fatalf("append accepted lifecycle = %#v new=%t err=%v", appended, isNew, err)
	}
	return &promptStreamLifecycleFixture{
		ctx: ctx, dispatcher: &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs},
		runtimeClient: runtimeClient, task: task, attemptID: attempt.ID, fence: fence, runtimeFence: runtimeFence,
		journalState: journalState, eventStore: eventStore, controlStore: controlStore, cancelRequests: cancelRequests,
	}
}

func (f *promptStreamLifecycleFixture) assertTerminalLifecycle(
	t *testing.T,
	terminal harnessv2.EventType,
	settlementProven bool,
) {
	t.Helper()
	listed, err := f.eventStore.ListExecutionEvents(f.ctx, store.ExecutionEventFilter{
		Namespace: f.task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: f.task.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Type != executionevents.ExecutionEventTypeModelRequestStarted ||
		listed[1].Type != executionevents.ExecutionEventTypeModelRequestFailed {
		t.Fatalf("prompt lifecycle = %#v", listed)
	}
	var content map[string]any
	if err := json.Unmarshal(listed[1].Content, &content); err != nil {
		t.Fatal(err)
	}
	proven, _ := content["settlementProven"].(bool)
	if content["terminalEvent"] != string(terminal) || content["controllerSynthesized"] != true || proven != settlementProven {
		t.Fatalf("terminal lifecycle content = %#v", content)
	}
	trace := tasktrace.BuildTaskTrace(tasktrace.MetadataFromTask(f.task), listed, time.Now().UTC())
	if len(trace.ModelRequests) != 1 || trace.ModelRequests[0].Status == tasktrace.StatusRunning || trace.ModelRequests[0].EndSeq == 0 {
		t.Fatalf("terminal lifecycle trace = %#v", trace.ModelRequests)
	}
}

func TestPromptStreamErrorReusesCancellationResult(t *testing.T) {
	for _, persistenceFailure := range []bool{false, true} {
		name := "cancelled stream"
		if persistenceFailure {
			name = "execution update persistence failure"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newPromptStreamLifecycleFixture(t, harnessv2.PromptSettlement{
				TerminalEvent: harnessv2.EventCancelled, Outcome: harnessv2.PromptOutcomeCancelled,
				StopReason: harnessv2.ACPStopReasonCancelled, SettledAt: time.Now().UTC(),
			})
			cancellation := requestACPPromptCancellation(fixture.ctx, fixture.runtimeClient, "runtime-session-1",
				fixture.task.DeepCopy(), fixture.runtimeFence, harnessv2.CancelReasonControllerShutdown)
			if cancellation.err != nil {
				t.Fatal(cancellation.err)
			}
			var streamErr = context.Canceled
			wantState := corev1alpha1.TaskExecutionStateCancelled
			if persistenceFailure {
				streamErr = acpUpdatePersistenceError(errors.New("execution event store unavailable"))
				wantState = corev1alpha1.TaskExecutionStateFailed
			}
			if err := fixture.dispatcher.handlePromptStreamError(
				fixture.ctx, nil, fixture.runtimeClient, "runtime-session-1", fixture.task.DeepCopy(), fixture.attemptID,
				fixture.fence, fixture.runtimeFence, fixture.journalState, true, harnessv2.RequestWriteEvidence{},
				context.Canceled, streamErr, cancellation,
			); err != nil {
				t.Fatal(err)
			}
			if len(fixture.cancelRequests) != 1 {
				t.Fatalf("cancellation requests = %d, want exactly one sealed operation", len(fixture.cancelRequests))
			}
			completed := &corev1alpha1.Task{}
			if err := fixture.dispatcher.Client.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.task), completed); err != nil {
				t.Fatal(err)
			}
			if completed.Status.Execution == nil || completed.Status.Execution.State != wantState {
				t.Fatalf("cached cancellation execution = %v, want %s", completed.Status.Execution, wantState)
			}
		})
	}
}

func TestPromptStreamFailureClosesLifecycleBeforeOutcomeUnknown(t *testing.T) {
	fixture := newPromptStreamLifecycleFixture(t, harnessv2.PromptSettlement{
		TerminalEvent: harnessv2.EventCancelled, Outcome: harnessv2.PromptOutcomeCancelled,
		StopReason: harnessv2.ACPStopReasonCancelled, SettledAt: time.Now().UTC(),
	})
	if err := fixture.dispatcher.handlePromptStreamError(
		fixture.ctx, nil, fixture.runtimeClient, "runtime-session-1", fixture.task.DeepCopy(), fixture.attemptID,
		fixture.fence, fixture.runtimeFence, fixture.journalState, true, harnessv2.RequestWriteEvidence{}, nil,
		errors.New("stream disconnected"), nil,
	); err != nil {
		t.Fatal(err)
	}
	if len(fixture.cancelRequests) != 0 {
		t.Fatal("non-context stream failure unexpectedly cancelled the prompt")
	}
	completed := &corev1alpha1.Task{}
	if err := fixture.dispatcher.Client.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.task), completed); err != nil {
		t.Fatal(err)
	}
	if completed.Status.Execution == nil || completed.Status.Execution.State != corev1alpha1.TaskExecutionStateOutcomeUnknown ||
		completed.Status.Execution.Reason != "RuntimeLost" {
		t.Fatalf("stream failure status = %#v", completed.Status.Execution)
	}
	fixture.assertTerminalLifecycle(t, harnessv2.EventOutcomeUnknown, false)
}

func TestPromptTimeoutPersistsProvenCancellationSettlement(t *testing.T) {
	for _, test := range []struct {
		name           string
		settlement     harnessv2.PromptSettlement
		wantState      corev1alpha1.TaskExecutionState
		wantReason     corev1alpha1.TaskExecutionReason
		wantAttempt    store.PromptExecutionState
		attemptReason  string
		attemptMessage string
		wantTerminal   harnessv2.EventType
	}{
		{
			name: acpCancelledOperation,
			settlement: harnessv2.PromptSettlement{
				TerminalEvent: harnessv2.EventCancelled, Outcome: harnessv2.PromptOutcomeCancelled,
				StopReason: harnessv2.ACPStopReasonCancelled, SettledAt: time.Now().UTC(),
			},
			wantState: corev1alpha1.TaskExecutionStateCancelled, wantReason: acpTaskTimeoutReason,
			wantAttempt: store.PromptExecutionCancelled, attemptReason: string(acpTaskTimeoutReason),
			attemptMessage: acpTaskTimeoutCancellationSettledMessage, wantTerminal: harnessv2.EventCancelled,
		},
		{
			name: acpPromptOutcomeFailed,
			settlement: harnessv2.PromptSettlement{
				TerminalEvent: harnessv2.EventFailed, Outcome: harnessv2.PromptOutcomeFailed,
				StopReason: harnessv2.ACPStopReasonRefusal, SettledAt: time.Now().UTC(),
			},
			wantState: corev1alpha1.TaskExecutionStateFailed, wantReason: "PromptFailed",
			wantAttempt: store.PromptExecutionFailed, wantTerminal: harnessv2.EventFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPromptStreamLifecycleFixture(t, test.settlement)
			if err := fixture.dispatcher.handlePromptStreamError(
				fixture.ctx, nil, fixture.runtimeClient, "runtime-session-1", fixture.task.DeepCopy(), fixture.attemptID,
				fixture.fence, fixture.runtimeFence, fixture.journalState, true, harnessv2.RequestWriteEvidence{},
				context.DeadlineExceeded, context.DeadlineExceeded, nil,
			); err != nil {
				t.Fatal(err)
			}
			request := <-fixture.cancelRequests
			if request.Reason != harnessv2.CancelReasonTaskTimeout {
				t.Fatalf("cancel reason = %q", request.Reason)
			}
			completed := &corev1alpha1.Task{}
			if err := fixture.dispatcher.Client.Get(fixture.ctx, client.ObjectKeyFromObject(fixture.task), completed); err != nil {
				t.Fatal(err)
			}
			if completed.Status.Execution == nil || completed.Status.Execution.State != test.wantState ||
				completed.Status.Execution.Reason != test.wantReason {
				t.Fatalf("timeout settlement status = %#v", completed.Status.Execution)
			}
			attempt, err := fixture.controlStore.GetPromptAttempt(fixture.ctx, fixture.attemptID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ExecutionState != test.wantAttempt || attempt.TerminalReason != test.attemptReason ||
				attempt.OutcomeMarker != test.attemptMessage {
				t.Fatalf(
					"timeout settlement attempt = state %s reason %q message %q, want %s/%q/%q",
					attempt.ExecutionState, attempt.TerminalReason, attempt.OutcomeMarker,
					test.wantAttempt, test.attemptReason, test.attemptMessage,
				)
			}
			fixture.assertTerminalLifecycle(t, test.wantTerminal, true)
		})
	}
}

func TestACPDispatcherExplicitRuntimeRPCFailureIsPromptFailed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "rpc-failure.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	epochs, stopEpoch := startACPRecoveryEpochManager(t, ctx, controlStore, "rpc-failure")
	defer stopEpoch()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	taskUID := types.UID("97979797-9797-9797-9797-979797979797")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rpc-failure", UID: taskUID},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "fail explicitly"},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateRunning, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("rpc-failure"), ControllerEpoch: fence.Epoch,
		}},
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []store.PromptExecutionState{
		store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned,
		store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning,
	} {
		operation := "rpc-failure-" + string(next)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: next, OperationID: operation, OperationDigest: testControlDigestForDispatcher(operation), UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	terminal := harnessv2.Event{
		Protocol: harnessv2.ProtocolVersion,
		Type:     harnessv2.EventFailed,
		Failed: &harnessv2.FailedEvent{
			StopReason: harnessv2.ACPStopReasonRefusal, Code: "acp_prompt_failed",
			Message: "ACP prompt failed", Retryable: false,
		},
	}
	if err := dispatcher.finishNonSuccess(ctx, task.DeepCopy(), attempt.ID, fence, nil, terminal); err != nil {
		t.Fatal(err)
	}
	completed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, completed); err != nil {
		t.Fatal(err)
	}
	if completed.Status.Phase != corev1alpha1.TaskPhaseFailed || completed.Status.Execution == nil ||
		completed.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
		completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeFailed ||
		completed.Status.Execution.Reason != corev1alpha1.TaskExecutionReason("PromptFailed") {
		t.Fatalf("explicit runtime RPC failure status = %#v", completed.Status)
	}
	if completed.Status.Execution.Reason == corev1alpha1.TaskExecutionReason("RuntimeLost") ||
		completed.Status.Execution.Outcome == corev1alpha1.TaskExecutionOutcomeOutcomeUnknown {
		t.Fatalf("explicit runtime RPC failure was misclassified as runtime loss: %#v", completed.Status.Execution)
	}
	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionFailed {
		t.Fatalf("explicit runtime RPC failure attempt state = %s, want %s", attempt.ExecutionState, store.PromptExecutionFailed)
	}
}

//nolint:goconst,gocyclo // Repeated literals and end-to-end assertions intentionally stay together.
func TestACPDispatcherExecutesNoChangeTask(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	taskUID := types.UID("11111111-1111-1111-1111-111111111111")
	promptID := "prompt-" + string(taskUID) + "-1"
	continuedTaskUID := types.UID("22222222-2222-2222-2222-222222222222")
	failedTaskUID := types.UID("33333333-3333-3333-3333-333333333333")
	cancelledTaskUID := types.UID("44444444-4444-4444-4444-444444444444")
	unknownTaskUID := types.UID("55555555-5555-5555-5555-555555555555")
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task", UID: taskUID, Labels: map[string]string{acpRuntimeTaskPoolLabel: "pool"}},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "respond briefly", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			AgentRef:   &corev1alpha1.AgentReference{Name: "agent"},
			SessionRef: &corev1alpha1.SessionReference{Name: "session", Create: true, Append: true},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
			RequestDigest: testControlDigestForDispatcher("task-request"), ControllerEpoch: 1,
		}},
	}
	spanHarness, parentSpanID := stampACPTaskTrace(t, task)
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("agent-uid"), Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
	images := ACPRuntimeImages{Codex: "docker.io/example/acp@sha256:" + strings.Repeat("a", 64)}
	plan := frozenACPDispatcherPlanForTest(t, task, agent, images)
	profile := plan.Profile
	profileDigest := plan.Digest
	task.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
	task.Status.Execution.RuntimePoolName = plan.PoolName
	server := newDispatcherRuntimeServerWithTerminalEvents(t, profile, profileDigest, map[harnessv2.PromptID]harnessv2.EventType{
		harnessv2.PromptID("prompt-" + string(failedTaskUID) + "-1"):    harnessv2.EventFailed,
		harnessv2.PromptID("prompt-" + string(cancelledTaskUID) + "-1"): harnessv2.EventCancelled,
		harnessv2.PromptID("prompt-" + string(unknownTaskUID) + "-1"):   harnessv2.EventOutcomeUnknown,
	})
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: plan.PoolName, UID: types.UID("pool-uid"), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			RuntimeNamespace: "orka-runtimes", Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Image: plan.Image, Profile: RuntimePoolProfileFromPlan(plan),
			}, DesiredReplicas: 1,
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle: corev1alpha1.RuntimePoolLifecycleServing, AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				PodNamespace: "orka-runtimes", PodName: "runtime-pod", PodAddress: parsed.Host,
				PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1,
				ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(profileDigest), ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "pool-auth-e1", Labels: map[string]string{
			runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(pool.UID),
		}},
		Data: map[string][]byte{runtimePoolControllerTokenKey: []byte(strings.Repeat("t", 32)), runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32))},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: task.Namespace, UID: types.UID("default-namespace-uid"),
	}}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(
		&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}, &corev1alpha1.ControllerEpoch{},
		&corev1alpha1.PromptAttempt{}, &corev1alpha1.RuntimeSessionControl{},
		&corev1alpha1.BranchClaim{}, &corev1alpha1.Publication{}, &corev1alpha1.ExternalEffect{},
	).WithObjects(task, pool, secret, agent, namespace).Build()
	kubeClient = withControllerEpochLeaseUIDs(t, kubeClient)
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	persistence := sealedStore(t, sqlite.NewStore(db, "test"))
	controlStore, err := kubestore.NewComposite(kubeClient, "orka-system", persistence, kubestore.WithAPIReader(kubeClient))
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, "controller-test").WithStorage(storagev1.StateContract, persistence)
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	task = prepareBoundACPDispatcherTaskWithStoresForTest(
		t, ctx, kubeClient, scheme, controlStore, persistence, task, agent, images,
	)
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		BindingDigest: task.Status.AgentExecutionBinding.BindingDigest, SnapshotDigest: task.Status.AgentExecutionBinding.Snapshot.Digest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: controlStore, Transcripts: persistence, Publications: controlStore, BranchClaims: controlStore,
		Lineages: persistence,
	})
	if err != nil {
		t.Fatal(err)
	}
	namespaceReads := &namespaceReadCounter{Reader: kubeClient}
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: namespaceReads, Store: controlStore, ResultStore: persistence,
		Snapshots: persistence, Epochs: epochs, Sessions: continuity,
		LiveEvents: liveevents.NewBroker(0),
	}
	live := dispatcher.LiveEvents.Subscribe(task.Namespace, task.Name)
	defer live.Close()
	prepareAdditionalTask := func(
		name string,
		uid types.UID,
		prompt string,
		sessionRef *corev1alpha1.SessionReference,
	) (*corev1alpha1.Task, string, string) {
		t.Helper()
		additionalPromptID := "prompt-" + string(uid) + "-1"
		additional := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: task.Namespace,
				Name:      name,
				UID:       uid,
				Labels:    map[string]string{acpRuntimeTaskPoolLabel: plan.PoolName},
			},
			Spec: corev1alpha1.TaskSpec{
				Type:         corev1alpha1.TaskTypeAgent,
				Prompt:       prompt,
				AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
				AgentRef:     &corev1alpha1.AgentReference{Name: agent.Name},
				SessionRef:   sessionRef,
			},
			Status: corev1alpha1.TaskStatus{
				Phase:    corev1alpha1.TaskPhasePending,
				Attempts: 1,
				Execution: &corev1alpha1.TaskExecutionStatus{
					State:           corev1alpha1.TaskExecutionStateQueued,
					Attempt:         1,
					PromptID:        additionalPromptID,
					RuntimePoolName: plan.PoolName,
					RuntimePoolUID:  string(pool.UID),
					RequestDigest:   testControlDigestForDispatcher(name + "-request"),
					ControllerEpoch: fence.Epoch,
				},
			},
		}
		traceCtx, parent := orkatracing.Tracer("test").Start(context.Background(), "task.creator."+name)
		parentID := parent.SpanContext().SpanID().String()
		orkatracing.StampTaskTraceContext(traceCtx, additional)
		parent.End()
		if err := kubeClient.Create(ctx, additional); err != nil {
			t.Fatal(err)
		}
		additional = prepareBoundACPDispatcherTaskWithStoresForTest(
			t, ctx, kubeClient, scheme, controlStore, persistence, additional, agent, images,
		)
		key := store.PromptAttemptKey{
			Namespace: additional.Namespace,
			TaskUID:   string(additional.UID),
			Attempt:   1,
			PromptID:  additionalPromptID,
		}
		additionalAttemptID, err := key.CanonicalID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
			ID:             additionalAttemptID,
			Key:            key,
			RequestDigest:  additional.Status.Execution.RequestDigest,
			BindingDigest:  additional.Status.AgentExecutionBinding.BindingDigest,
			SnapshotDigest: additional.Status.AgentExecutionBinding.Snapshot.Digest,
			ExecutionState: store.PromptExecutionQueued,
			DeliveryState:  store.PromptDeliveryNotRequested,
		}), fence); err != nil {
			t.Fatal(err)
		}
		return additional, additionalAttemptID, parentID
	}
	dispatchQueuedTask(ctx, t, dispatcher, task.DeepCopy())
	assertACPDispatcherPublishedLiveEvents(t, live, task)
	if got := namespaceReads.namespaces.Load(); got != 1 {
		t.Fatalf("uncached namespace reads for one turn = %d, want 1", got)
	}
	if lineage, err := persistence.GetSessionLineage(ctx, task.Namespace, task.Spec.SessionRef.Name); err != nil || lineage.NamespaceUID != string(namespace.UID) {
		t.Fatalf("session lineage = %#v, %v; want namespace UID %q", lineage, err, namespace.UID)
	}
	completed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, completed); err != nil {
		t.Fatal(err)
	}
	if completed.Status.Phase != corev1alpha1.TaskPhaseSucceeded || completed.Status.Execution == nil || completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeSucceeded ||
		completed.Status.Delivery == nil || completed.Status.Delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeReadValidated ||
		completed.Status.ResultRef == nil || !completed.Status.ResultRef.Available {
		t.Fatalf("unexpected completed status: %#v", completed.Status)
	}
	result, err := persistence.GetResult(ctx, task.Namespace, task.Name)
	if err != nil {
		t.Fatal(err)
	}
	if string(result) != "from runtime" {
		t.Fatalf("result = %q", result)
	}
	transcript, err := persistence.LoadTranscript(ctx, "default", "session", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 2 || transcript[0].Role != "user" || transcript[1].Role != "assistant" {
		t.Fatalf("session transcript = %#v", transcript)
	}
	timeline, err := persistence.ListExecutionEvents(ctx, store.ExecutionEventFilter{
		Namespace: task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: task.Name,
		Limit: store.MaxExecutionEventLimit,
	})
	if err != nil {
		t.Fatal(err)
	}
	typeCounts := map[string]int{}
	var usageContent map[string]any
	var terminalLifecycleSeq, terminalMessageSeq, terminalUsageSeq int64
	var terminalMessageText string
	for _, event := range timeline {
		typeCounts[event.Type]++
		switch event.Type {
		case executionevents.ExecutionEventTypeModelRequestCompleted:
			terminalLifecycleSeq = event.Seq
		case executionevents.ExecutionEventTypeModelMessage:
			terminalMessageSeq = event.Seq
			terminalMessageText = event.ContentText
		case executionevents.ExecutionEventTypeModelUsageUpdated:
			terminalUsageSeq = event.Seq
			if err := json.Unmarshal(event.Content, &usageContent); err != nil {
				t.Fatal(err)
			}
		}
	}
	for eventType, want := range map[string]int{
		executionevents.ExecutionEventTypeModelRequestStarted:        1,
		executionevents.ExecutionEventTypeModelRequestCompleted:      1,
		executionevents.ExecutionEventTypeModelMessage:               1,
		executionevents.ExecutionEventTypeToolCallStarted:            1,
		executionevents.ExecutionEventTypeToolCallCompleted:          1,
		executionevents.ExecutionEventTypePlanUpdated:                1,
		executionevents.ExecutionEventTypeModelUsageUpdated:          1,
		executionevents.ExecutionEventTypeAgentRuntimeCommandStarted: 1,
	} {
		if typeCounts[eventType] != want {
			t.Fatalf("event count for %s = %d, want %d; timeline=%#v", eventType, typeCounts[eventType], want, timeline)
		}
	}
	if usageContent["inputTokens"] != float64(100) || usageContent["outputTokens"] != float64(25) ||
		usageContent["cachedInputTokens"] != float64(40) || usageContent["model"] != "served-model" {
		t.Fatalf("usage content = %#v", usageContent)
	}
	if terminalLifecycleSeq <= terminalMessageSeq || terminalLifecycleSeq <= terminalUsageSeq ||
		terminalMessageSeq == 0 || terminalUsageSeq == 0 {
		t.Fatalf(
			"terminal event order lifecycle=%d message=%d usage=%d; timeline=%#v",
			terminalLifecycleSeq, terminalMessageSeq, terminalUsageSeq, timeline,
		)
	}
	if terminalMessageText != "hello from runtime" {
		t.Fatalf("terminal assistant transcript = %q", terminalMessageText)
	}
	trace := tasktrace.BuildTaskTrace(tasktrace.MetadataFromTask(completed), timeline, time.Now().UTC())
	if len(trace.ModelRequests) != 1 || trace.ModelRequests[0].Status != tasktrace.StatusCompleted ||
		trace.ModelRequests[0].StartSeq == 0 || trace.ModelRequests[0].EndSeq != terminalLifecycleSeq ||
		trace.ModelRequests[0].EndSeq <= trace.ModelRequests[0].StartSeq {
		t.Fatalf("ACP trace model requests = %#v", trace.ModelRequests)
	}
	if len(trace.ToolCalls) != 1 || trace.ToolCalls[0].Status != tasktrace.StatusCompleted || trace.ToolCalls[0].StartSeq == 0 || trace.ToolCalls[0].EndSeq <= trace.ToolCalls[0].StartSeq {
		t.Fatalf("ACP trace tool calls = %#v", trace.ToolCalls)
	}
	planState, err := persistence.GetPlan(ctx, task.Namespace, task.Name)
	if err != nil {
		t.Fatal(err)
	}
	if planState.ProgressPct != 50 || planState.GoalComplete || !strings.Contains(planState.PlanDocument, "verify result") {
		t.Fatalf("ACP plan state = %#v", planState)
	}
	attempt, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionSucceeded || attempt.DeliveryState != store.PromptDeliveryReadValidated {
		t.Fatalf("attempt = %#v", attempt)
	}
	completedPool := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: pool.Name}, completedPool); err != nil {
		t.Fatal(err)
	}
	if len(completedPool.Status.Capacity.Reservations) != 0 || completedPool.Status.Capacity.ReservedSessions != 0 || completedPool.Status.Capacity.ReservedPrompts != 0 {
		t.Fatalf("capacity reservation leaked after acceptance: %#v", completedPool.Status.Capacity)
	}

	continuedTask, continuedAttemptID, continuedParentID := prepareAdditionalTask(
		"continued-task",
		continuedTaskUID,
		"continue briefly",
		&corev1alpha1.SessionReference{Name: "session", Create: false, Append: true},
	)
	dispatchQueuedTask(ctx, t, dispatcher, continuedTask.DeepCopy())
	continuedCompleted := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(continuedTask), continuedCompleted); err != nil {
		t.Fatal(err)
	}
	if continuedCompleted.Status.Phase != corev1alpha1.TaskPhaseSucceeded || continuedCompleted.Status.Execution == nil ||
		continuedCompleted.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeSucceeded {
		t.Fatalf("unexpected continued Task status: %#v", continuedCompleted.Status)
	}
	if continuedCompleted.Status.Execution.RuntimeSessionUID != completed.Status.Execution.RuntimeSessionUID {
		t.Fatalf(
			"continued RuntimeSession UID = %q, want reused %q",
			continuedCompleted.Status.Execution.RuntimeSessionUID,
			completed.Status.Execution.RuntimeSessionUID,
		)
	}
	continuedAttempt, err := controlStore.GetPromptAttempt(ctx, continuedAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if continuedAttempt.ExecutionState != store.PromptExecutionSucceeded || continuedAttempt.DeliveryState != store.PromptDeliveryReadValidated {
		t.Fatalf("continued attempt = %#v", continuedAttempt)
	}
	transcript, err = persistence.LoadTranscript(ctx, "default", "session", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 4 || transcript[2].Role != "user" || transcript[3].Role != "assistant" {
		t.Fatalf("continued session transcript = %#v", transcript)
	}
	continuedSessionSpan := acpSpanForTask(t, spanHarness.Recorder.Ended(), acpSessionContinueSpanName, continuedTask.Name)
	if got := continuedSessionSpan.Parent().SpanID().String(); got != continuedParentID {
		t.Fatalf("acp.session.continue parent = %s, want Task trace parent %s", got, continuedParentID)
	}
	if got := tracingtest.AttributeMap(continuedSessionSpan)[acpAttrSessionOutcome].AsString(); got != acpSessionOutcomeContinued {
		t.Fatalf("acp.session.continue outcome = %q, want %q", got, acpSessionOutcomeContinued)
	}

	terminalTests := []struct {
		name             string
		uid              types.UID
		wantPhase        corev1alpha1.TaskPhase
		wantState        corev1alpha1.TaskExecutionState
		wantOutcome      corev1alpha1.TaskExecutionOutcome
		wantAttemptState store.PromptExecutionState
		wantSpanOutcome  string
		wantSpanError    bool
		wantErrorType    string
	}{
		{
			name: "failed", uid: failedTaskUID,
			wantPhase: corev1alpha1.TaskPhaseFailed, wantState: corev1alpha1.TaskExecutionStateFailed,
			wantOutcome: corev1alpha1.TaskExecutionOutcomeFailed, wantAttemptState: store.PromptExecutionFailed,
			wantSpanOutcome: acpPromptOutcomeFailed, wantSpanError: true, wantErrorType: "acp.prompt.failed",
		},
		{
			name: "cancelled", uid: cancelledTaskUID,
			wantPhase: corev1alpha1.TaskPhaseCancelled, wantState: corev1alpha1.TaskExecutionStateCancelled,
			wantOutcome: corev1alpha1.TaskExecutionOutcomeCancelled, wantAttemptState: store.PromptExecutionCancelled,
			wantSpanOutcome: acpPromptOutcomeCancelled,
		},
		{
			name: "outcome-unknown", uid: unknownTaskUID,
			wantPhase: corev1alpha1.TaskPhaseFailed, wantState: corev1alpha1.TaskExecutionStateOutcomeUnknown,
			wantOutcome: corev1alpha1.TaskExecutionOutcomeOutcomeUnknown, wantAttemptState: store.PromptExecutionOutcomeUnknown,
			wantSpanOutcome: acpPromptOutcomeUnknown, wantSpanError: true, wantErrorType: "acp.prompt.outcome_unknown",
		},
	}
	for _, test := range terminalTests {
		terminalTask, terminalAttemptID, terminalParentID := prepareAdditionalTask(
			"terminal-"+test.name,
			test.uid,
			"exercise "+test.name+" telemetry",
			nil,
		)
		dispatchQueuedTask(ctx, t, dispatcher, terminalTask.DeepCopy())
		terminalCompleted := &corev1alpha1.Task{}
		if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(terminalTask), terminalCompleted); err != nil {
			t.Fatal(err)
		}
		if terminalCompleted.Status.Phase != test.wantPhase || terminalCompleted.Status.Execution == nil ||
			terminalCompleted.Status.Execution.State != test.wantState || terminalCompleted.Status.Execution.Outcome != test.wantOutcome {
			t.Fatalf("%s terminal status = %#v", test.name, terminalCompleted.Status)
		}
		terminalAttempt, err := controlStore.GetPromptAttempt(ctx, terminalAttemptID)
		if err != nil {
			t.Fatal(err)
		}
		if terminalAttempt.ExecutionState != test.wantAttemptState {
			t.Fatalf("%s attempt state = %s, want %s", test.name, terminalAttempt.ExecutionState, test.wantAttemptState)
		}
		terminalSpan := acpSpanForTask(t, spanHarness.Recorder.Ended(), acpPromptSpanName, terminalTask.Name)
		if got := terminalSpan.Parent().SpanID().String(); got != terminalParentID {
			t.Fatalf("%s acp.prompt parent = %s, want Task trace parent %s", test.name, got, terminalParentID)
		}
		terminalAttrs := tracingtest.AttributeMap(terminalSpan)
		if got := terminalAttrs[acpAttrPromptOutcome].AsString(); got != test.wantSpanOutcome {
			t.Fatalf("%s acp.prompt outcome = %q, want %q", test.name, got, test.wantSpanOutcome)
		}
		if got := terminalSpan.Status().Code == codes.Error; got != test.wantSpanError {
			t.Fatalf("%s acp.prompt error status = %t, want %t", test.name, got, test.wantSpanError)
		}
		errorType, hasErrorType := terminalAttrs["error.type"]
		if test.wantErrorType == "" && hasErrorType {
			t.Fatalf("%s acp.prompt error.type = %q, want absent", test.name, errorType.AsString())
		}
		if test.wantErrorType != "" && (!hasErrorType || errorType.AsString() != test.wantErrorType) {
			t.Fatalf("%s acp.prompt error.type = %q, want %q", test.name, errorType.AsString(), test.wantErrorType)
		}
	}
	spans := spanHarness.Recorder.Ended()
	promptSpan := tracingtest.SpanNamed(spans, acpPromptSpanName)
	if promptSpan == nil {
		t.Fatal("missing acp.prompt span")
	}
	if got := promptSpan.Parent().SpanID().String(); got != parentSpanID {
		t.Fatalf("acp.prompt parent = %s, want Task trace parent %s", got, parentSpanID)
	}
	promptAttrs := tracingtest.AttributeMap(promptSpan)
	if got := promptAttrs[orkatracing.AttrTaskID].AsString(); got != task.Name {
		t.Fatalf("acp.prompt task id = %q, want %q", got, task.Name)
	}
	if got := promptAttrs[acpAttrRuntimePoolName].AsString(); got != plan.PoolName {
		t.Fatalf("acp.prompt runtime pool = %q, want %q", got, plan.PoolName)
	}
	if got := promptAttrs[acpAttrRuntimeSessionUID].AsString(); got != completed.Status.Execution.RuntimeSessionUID {
		t.Fatalf("acp.prompt runtime session UID = %q, want %q", got, completed.Status.Execution.RuntimeSessionUID)
	}
	if got := promptAttrs[acpAttrRuntimeSessionGen].AsInt64(); got != completed.Status.Execution.RuntimeSessionGeneration {
		t.Fatalf("acp.prompt runtime session generation = %d, want %d", got, completed.Status.Execution.RuntimeSessionGeneration)
	}
	if got := promptAttrs[acpAttrPromptOutcome].AsString(); got != acpPromptOutcomeSucceeded {
		t.Fatalf("acp.prompt outcome = %q, want %q", got, acpPromptOutcomeSucceeded)
	}
	sessionSpan := tracingtest.SpanNamed(spans, acpSessionCreateSpanName)
	if sessionSpan == nil {
		t.Fatal("missing acp.session.create span")
	}
	if got := sessionSpan.Parent().SpanID().String(); got != parentSpanID {
		t.Fatalf("acp.session.create parent = %s, want Task trace parent %s", got, parentSpanID)
	}
	if got := tracingtest.AttributeMap(sessionSpan)[acpAttrSessionOutcome].AsString(); got != acpSessionOutcomeCreated {
		t.Fatalf("acp.session.create outcome = %q, want %q", got, acpSessionOutcomeCreated)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestACPDispatcherUsesFrozenAgentAndToolAfterLiveResourcesChange(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(context.Context, client.Client, *corev1alpha1.Agent, *corev1alpha1.Tool) error
	}{
		{
			name: "mutated",
			change: func(ctx context.Context, kubeClient client.Client, agent *corev1alpha1.Agent, tool *corev1alpha1.Tool) error {
				currentAgent := &corev1alpha1.Agent{}
				if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(agent), currentAgent); err != nil {
					return err
				}
				currentAgent.Generation++
				currentAgent.Spec.Model.Name = "mutated-model"
				currentAgent.Spec.Runtime.DefaultAllowedTools = []string{"different-tool"}
				if err := kubeClient.Update(ctx, currentAgent); err != nil {
					return err
				}
				currentTool := &corev1alpha1.Tool{}
				if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(tool), currentTool); err != nil {
					return err
				}
				currentTool.Generation++
				currentTool.Spec.Description = "mutated tool description"
				currentTool.Status.Endpoint = "https://mutated.example.test/tool"
				return kubeClient.Update(ctx, currentTool)
			},
		},
		{
			name: "deleted",
			change: func(ctx context.Context, kubeClient client.Client, agent *corev1alpha1.Agent, tool *corev1alpha1.Tool) error {
				if err := kubeClient.Delete(ctx, agent.DeepCopy()); err != nil {
					return err
				}
				return kubeClient.Delete(ctx, tool.DeepCopy())
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}

			const toolName = "frozen-custom-tool"
			taskUID := types.UID("frozen-" + test.name + "-task-uid")
			promptID := "prompt-" + string(taskUID) + "-1"
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "frozen-" + test.name, UID: taskUID,
					Labels: map[string]string{acpRuntimeTaskPoolLabel: "pending"},
				},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAgent, Prompt: "use the frozen configuration",
					AgentRef: &corev1alpha1.AgentReference{Name: "frozen-agent"},
				},
				Status: corev1alpha1.TaskStatus{
					Phase: corev1alpha1.TaskPhasePending, Attempts: 1,
					Execution: &corev1alpha1.TaskExecutionStatus{
						State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID,
						RuntimePoolName: "pending", RuntimePoolUID: "frozen-pool-uid",
						RequestDigest: testControlDigestForDispatcher("pre-binding-request"), ControllerEpoch: 1,
					},
				},
			}
			agent := &corev1alpha1.Agent{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "frozen-agent", UID: types.UID("frozen-agent-uid"), Generation: 1,
				},
				Spec: corev1alpha1.AgentSpec{
					Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
					Runtime: &corev1alpha1.AgentCLIRuntime{
						Type: corev1alpha1.AgentRuntimeClaude, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
						DefaultAllowedTools: []string{toolName},
					},
				},
			}
			tool := &corev1alpha1.Tool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: toolName, UID: types.UID("frozen-tool-uid"), Generation: 1,
				},
				Spec: corev1alpha1.ToolSpec{
					Description:       "original frozen tool description",
					BrokeredToolClass: corev1alpha1.AgentRuntimeBrokeredToolClassRead,
					HTTP:              &corev1alpha1.HTTPExecution{URL: "https://original.example.test/tool", Method: http.MethodPost},
				},
				Status: corev1alpha1.ToolStatus{Available: true, Endpoint: "https://original.example.test/tool"},
			}
			images := ACPRuntimeImages{Claude: "docker.io/example/claude@sha256:" + strings.Repeat("a", 64)}
			plan := frozenACPDispatcherPlanForTest(t, task, agent, images)
			task.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
			task.Status.Execution.RuntimePoolName = plan.PoolName

			createRequests := make(chan harnessv2.CreateRuntimeSessionRequest, 1)
			server := newDispatcherRuntimeServerForPool(t, plan.Profile, plan.Digest, "frozen-pool-uid", func(request harnessv2.CreateRuntimeSessionRequest) {
				createRequests <- request
			})
			defer server.Close()
			parsed, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			pool := &corev1alpha1.RuntimePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: plan.PoolName, UID: types.UID("frozen-pool-uid"), Generation: 1,
				},
				Spec: corev1alpha1.RuntimePoolSpec{
					RuntimeNamespace: "orka-runtimes",
					Runtime:          corev1alpha1.RuntimePoolRuntimeSpec{Image: plan.Image, Profile: RuntimePoolProfileFromPlan(plan)},
					DesiredReplicas:  1,
				},
				Status: corev1alpha1.RuntimePoolStatus{
					Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
					AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
					ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
						PodNamespace: "orka-runtimes", PodName: "runtime-pod", PodAddress: parsed.Host,
						PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1,
						ProtocolVersion:            corev1alpha1.RuntimePoolProtocolHarnessV2,
						ProfileDigest:              string(plan.Digest),
						ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
					},
				},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "orka-runtimes", Name: "frozen-pool-auth-e1",
					Labels: map[string]string{runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(pool.UID)},
				},
				Data: map[string][]byte{
					runtimePoolControllerTokenKey:  []byte(strings.Repeat("t", 32)),
					runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32)),
				},
			}
			db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "frozen-dispatch.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close() //nolint:errcheck
			controlStore := sealedControlStore(t, sqlite.NewStore(db, "frozen-dispatch-test"))
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
				WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
				WithObjects(task, pool, secret, agent, tool).Build()
			epochs, stopEpoch := startACPRecoveryEpochManager(t, ctx, controlStore, "frozen-"+test.name)
			defer stopEpoch()
			fence, err := epochs.CurrentFence(ctx)
			if err != nil {
				t.Fatal(err)
			}
			task = prepareBoundACPDispatcherTaskForTest(t, ctx, kubeClient, scheme, controlStore, task, agent, images)
			verifier := TaskReconciler{
				Client: kubeClient, APIReader: kubeClient,
				AgentExecutionSnapshots: controlStore,
			}
			frozen, err := verifier.loadVerifiedBoundExecution(ctx, task, task.Status.AgentExecutionBinding)
			if err != nil {
				t.Fatal(err)
			}
			wantAgentConfiguration := frozen.configuration
			wantMCPConfiguration := frozen.mcpConfiguration
			wantDescriptor, ok := wantMCPConfiguration.ToolPolicy.Descriptor(toolName)
			if !ok || wantDescriptor.Description != tool.Spec.Description || wantDescriptor.DefinitionDigest == "" {
				t.Fatalf("frozen custom Tool descriptor = %#v", wantDescriptor)
			}
			attemptKey := store.PromptAttemptKey{
				Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID,
			}
			attemptID, err := attemptKey.CanonicalID()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
				ID: attemptID, Key: attemptKey, RequestDigest: task.Status.Execution.RequestDigest,
				BindingDigest:  task.Status.AgentExecutionBinding.BindingDigest,
				SnapshotDigest: task.Status.AgentExecutionBinding.Snapshot.Digest,
				ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
			}), fence); err != nil {
				t.Fatal(err)
			}
			if err := test.change(ctx, kubeClient, agent, tool); err != nil {
				t.Fatal(err)
			}

			dispatcher := &ACPDispatcher{
				Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: controlStore,
				Snapshots: controlStore, Epochs: epochs,
			}
			dispatchQueuedTask(ctx, t, dispatcher, task.DeepCopy())
			var got harnessv2.CreateRuntimeSessionRequest
			select {
			case got = <-createRequests:
			default:
				t.Fatal("runtime did not receive CreateRuntimeSession")
			}
			if got.AgentConfiguration == nil || *got.AgentConfiguration != wantAgentConfiguration {
				t.Fatalf("runtime Agent configuration = %#v, want frozen %#v", got.AgentConfiguration, wantAgentConfiguration)
			}
			if !got.MCPConfiguration.Matches(wantMCPConfiguration) {
				t.Fatalf("runtime MCP configuration drifted from frozen snapshot: got=%#v want=%#v", got.MCPConfiguration, wantMCPConfiguration)
			}
			gotDescriptor, ok := got.MCPConfiguration.ToolPolicy.Descriptor(toolName)
			if !ok || gotDescriptor.Description != wantDescriptor.Description ||
				gotDescriptor.DefinitionDigest != wantDescriptor.DefinitionDigest {
				t.Fatalf("runtime custom Tool descriptor = %#v, want frozen %#v", gotDescriptor, wantDescriptor)
			}
		})
	}
}

func TestACPDispatcherWriteSessionFinalizesPublicationBeforeDeleteAndPersistsCleanupReceipt(t *testing.T) {
	testACPDispatcherWriteSessionFinalization(t, false, false, false)
}

func TestACPDispatcherWriteSessionSurvivesCreateConflictRequeue(t *testing.T) {
	testACPDispatcherWriteSessionFinalization(t, true, false, false)
}

func TestACPDispatcherWriteTaskSettlesPublicationOwnerConflict(t *testing.T) {
	testACPDispatcherWriteSessionFinalization(t, false, true, false)
}

func TestACPDispatcherNativeWriteSessionCapturesAfterPublicationFinalization(t *testing.T) {
	testACPDispatcherWriteSessionFinalization(t, false, false, true)
}

func TestACPDispatcherNativeWriteSessionCapturesAfterTerminalPublicationFailure(t *testing.T) {
	testACPDispatcherWriteSessionFinalization(t, false, true, true)
}

//nolint:goconst,gocyclo // The end-to-end write-session lifecycle assertions intentionally stay together.
func testACPDispatcherWriteSessionFinalization(t *testing.T, requeueAfterCreateConflict, publicationOwnerConflict, nativeCapture bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	taskUID := types.UID("12121212-1212-1212-1212-121212121212")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "write-session", UID: taskUID, Labels: map[string]string{acpRuntimeTaskPoolLabel: "pool"}},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "update the workspace", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			AgentRef:   &corev1alpha1.AgentReference{Name: "agent"},
			SessionRef: &corev1alpha1.SessionReference{Name: "write-session", Create: true, Append: true},
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/orka-agents/orka.git", Ref: defaultACPSourceBranch,
				ReadCredentialRef:            &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
				PublicationGitRepo:           "https://github.com/orka-agents/orka.git",
				PublicationReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
				PublicationCredentialRef:     &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
				ForgeCredentialRef:           &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
				CreatePR:                     true,
				PRBaseBranch:                 "main",
			},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
			RequestDigest: testControlDigestForDispatcher("write-session-request"), ControllerEpoch: 1,
		}},
	}
	if publicationOwnerConflict {
		if !nativeCapture {
			task.Spec.SessionRef = nil
		}
		task.Spec.Workspace.PushBranch = "orka/claimed-branch"
	}
	spanHarness, parentSpanID := stampACPTaskTrace(t, task)
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("agent-uid"), Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
	images := ACPRuntimeImages{Codex: "docker.io/example/acp@sha256:" + strings.Repeat("a", 64)}
	plan := frozenACPDispatcherPlanForTest(t, task, agent, images)
	profile := plan.Profile
	profileDigest := plan.Digest
	task.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
	task.Status.Execution.RuntimePoolName = plan.PoolName
	var operationMu sync.Mutex
	operations := make([]string, 0, 2)
	var finalizationRequest harnessv2.FinalizeRuntimeSessionPublicationRequest
	var persistence *sealedControlTestStore
	var nativeSnapshot *harnessv2.NativeSessionSnapshot
	if nativeCapture {
		snapshot := storetest.NativeSessionSnapshot(t, "completed write-session native conversation")
		nativeSnapshot = &snapshot
	}
	var creationPending atomic.Bool
	creationPending.Store(requeueAfterCreateConflict)
	runtimeServer := newDispatcherWriteRuntimeServer(
		t, profile, profileDigest, &creationPending,
		func(request harnessv2.FinalizeRuntimeSessionPublicationRequest) {
			operationMu.Lock()
			defer operationMu.Unlock()
			operations = append(operations, "finalize")
			finalizationRequest = request
		},
		func(request harnessv2.DeleteRuntimeSessionRequest) {
			if nativeCapture {
				record, err := persistence.GetNativeSession(context.Background(), task.Namespace, task.Spec.SessionRef.Name, string(request.Metadata.Fence.RuntimeSessionUID))
				if err != nil {
					t.Errorf("read native checkpoint before runtime deletion: %v", err)
				} else if record.MessageCount != 2 || record.Snapshot.DataDigest != nativeSnapshot.DataDigest {
					t.Errorf("runtime deletion preceded the updated atomic native checkpoint: count=%d digest=%s", record.MessageCount, record.Snapshot.DataDigest)
				}
			}
			operationMu.Lock()
			defer operationMu.Unlock()
			operations = append(operations, "delete")
		},
		dispatcherRuntimeServerOptions{nativeSnapshot: nativeSnapshot, onNativeCapture: func(harnessv2.CaptureNativeSessionRequest) error {
			operationMu.Lock()
			defer operationMu.Unlock()
			operations = append(operations, "capture")
			return nil
		}},
	)
	defer runtimeServer.Close()
	parsed, err := url.Parse(runtimeServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: plan.PoolName, UID: types.UID("pool-uid"), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			RuntimeNamespace: "orka-runtimes", Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Image: plan.Image, Profile: RuntimePoolProfileFromPlan(plan),
			}, DesiredReplicas: 1,
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle: corev1alpha1.RuntimePoolLifecycleServing, AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				PodNamespace: "orka-runtimes", PodName: "runtime-pod", PodAddress: parsed.Host,
				PodUID: "pod-uid", BootID: "boot-id", RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1,
				ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(profileDigest), ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "pool-auth-e1", Labels: map[string]string{
			runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(pool.UID),
		}},
		Data: map[string][]byte{runtimePoolControllerTokenKey: []byte(strings.Repeat("t", 32)), runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32))},
	}
	workspaceCredential := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "workspace-credential", UID: types.UID("workspace-credential-uid"), ResourceVersion: "1",
		},
		Data: map[string][]byte{defaultACPWorkspaceCredentialKey: []byte("test-token")},
	}
	task.Status.Execution.ReadCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.PublicationReadCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.PublicationCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.ForgeCredentialResourceVersion = workspaceCredential.ResourceVersion
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "write-session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(task, pool, secret, workspaceCredential, agent).Build()
	persistence = controlStore
	epochs := NewControllerEpochManager(controlStore, "controller-write-session")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if publicationOwnerConflict {
		claimID, err := store.CanonicalBranchClaimID("github.com/orka-agents/orka", "refs/heads/orka/claimed-branch")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := controlStore.CreateBranchClaim(ctx, &store.BranchClaim{
			ID: claimID, RepositoryID: "github.com/orka-agents/orka", Ref: "refs/heads/orka/claimed-branch",
			OwnerKind: store.BranchClaimOwnerTask, OwnerUID: "another-task", Generation: 1,
			LastVerified: store.RemoteRefState{Absent: true}, Availability: store.BranchClaimAvailable,
			RequestDigest: testControlDigestForDispatcher("existing-task-branch"), CreatedAt: time.Now().UTC(),
		}, fence); err != nil {
			t.Fatal(err)
		}
	}
	task = prepareBoundACPDispatcherTaskForTest(t, ctx, kubeClient, scheme, controlStore, task, agent, images)
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	credentialBindings := make([]store.PromptCredentialBinding, 0, 4)
	for _, role := range []store.PromptCredentialRole{
		store.PromptCredentialSourceRead, store.PromptCredentialTargetRead,
		store.PromptCredentialTargetWrite, store.PromptCredentialForge,
	} {
		credentialBindings = append(credentialBindings, store.PromptCredentialBinding{
			Role: role, Namespace: task.Namespace, SecretName: workspaceCredential.Name,
			SecretKey: defaultACPWorkspaceCredentialKey, SecretUID: string(workspaceCredential.UID),
			ResourceVersion: workspaceCredential.ResourceVersion,
		})
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		BindingDigest: task.Status.AgentExecutionBinding.BindingDigest, SnapshotDigest: task.Status.AgentExecutionBinding.Snapshot.Digest,
		CredentialBindings: credentialBindings,
		ExecutionState:     store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}
	recordingControls := &orderedSessionControlStore{
		SessionControlStore: controlStore,
		onFinalized: func() {
			operationMu.Lock()
			defer operationMu.Unlock()
			operations = append(operations, "settle")
		},
	}
	continuityConfig := ACPSessionContinuityConfig{
		SessionControls: recordingControls, Transcripts: controlStore, Publications: controlStore, BranchClaims: controlStore,
		Lineages: controlStore,
	}
	if nativeCapture {
		continuityConfig.NewSessionUID = func() (string, error) { return "native-write-owner", nil }
		prior := storetest.NativeSessionSnapshot(t, "prior write-session native conversation")
		prior.RuntimeSessionUID, prior.RuntimeProfileDigest, prior.WorkingDirectory = "", "", ""
		if _, err := controlStore.StageNativeSessionImport(ctx, store.NativeSessionImport{
			Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, OperationID: "stage-write-native",
			RequestDigest: store.NativeSessionImportDigest(task.Namespace, task.Spec.SessionRef.Name, prior.DataDigest), Snapshot: prior,
		}); err != nil {
			t.Fatal(err)
		}
		if err := controlStore.BindSessionCleanupIdentity(ctx, task.Namespace, task.Spec.SessionRef.Name, "native-write-owner"); err != nil {
			t.Fatal(err)
		}
	}
	continuity, err := NewACPSessionContinuity(continuityConfig)
	if err != nil {
		t.Fatal(err)
	}
	baselineOID := strings.Repeat("1", 40)
	treeOID := strings.Repeat("2", 40)
	commitOID := strings.Repeat("3", 40)
	bundleDigest := "sha256:" + strings.Repeat("4", 64)
	publisherServer := newDispatcherPublisherServer(t, treeOID, commitOID, bundleDigest)
	defer publisherServer.Close()
	publisherClient, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: publisherServer.URL, BearerToken: []byte(strings.Repeat("b", 32)),
		CapabilitySecret: []byte(strings.Repeat("c", 32)), HTTPClient: publisherServer.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: controlStore, Epochs: epochs,
		Snapshots: controlStore,
		Sessions:  continuity, Publisher: publisherClient, ArtifactCapabilitySecret: []byte(strings.Repeat("d", 32)),
		ArtifactReservations: acceptingArtifactReservations{},
	}
	var preservedGeneration int64
	if requeueAfterCreateConflict {
		reserved, target, err := dispatcher.reserveTask(ctx, task.DeepCopy())
		if err != nil || reserved == nil {
			t.Fatalf("reserve write task: task=%v err=%v", reserved, err)
		}
		if err := dispatcher.executeReservedTask(ctx, reserved, target); err != nil {
			t.Fatalf("first dispatch: %v", err)
		}
		if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
			t.Fatal(err)
		}
		if task.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved ||
			!task.Status.Execution.RuntimeSessionRecreationPending || task.Status.Execution.RuntimeSessionUID == "" ||
			task.Status.Execution.RuntimeSessionGeneration == 0 || task.Status.Execution.RuntimeSessionCleanupDigest != "" {
			t.Fatalf("write session binding was not preserved for retry: %#v", task.Status.Execution)
		}
		preservedGeneration = task.Status.Execution.RuntimeSessionGeneration
		operationMu.Lock()
		beforeRetry := append([]string(nil), operations...)
		operationMu.Unlock()
		if len(beforeRetry) != 0 {
			t.Fatalf("write session was finalized or deleted before retry: %v", beforeRetry)
		}
		creationPending.Store(false)
	}
	dispatchQueuedTask(ctx, t, dispatcher, task.DeepCopy())
	completed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, completed); err != nil {
		t.Fatal(err)
	}
	if publicationOwnerConflict {
		if completed.Status.Phase != corev1alpha1.TaskPhaseFailed || completed.Status.Execution == nil ||
			completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeSucceeded || completed.Status.Delivery == nil ||
			completed.Status.Delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeDeliveryConflict ||
			!strings.Contains(completed.Status.Message, "already claimed by a different owner") {
			t.Fatalf("publication conflict did not settle Task: %#v", completed.Status)
		}
		if !taskScopedRuntimeSessionCleanupComplete(completed) {
			t.Fatal("publication conflict left runtime cleanup incomplete")
		}
		attempt, err := controlStore.GetPromptAttempt(ctx, attemptID)
		if err != nil {
			t.Fatal(err)
		}
		if attempt.ExecutionState != store.PromptExecutionSucceeded || attempt.DeliveryState != store.PromptDeliveryConflict {
			t.Fatalf("conflict attempt = %#v", attempt)
		}
		if nativeCapture {
			operationMu.Lock()
			gotOperations := append([]string(nil), operations...)
			operationMu.Unlock()
			if fmt.Sprint(gotOperations) != "[finalize capture settle delete]" {
				t.Fatalf("terminal publication failure native ordering = %v", gotOperations)
			}
			control, err := controlStore.GetSessionControl(ctx, task.Namespace, task.Spec.SessionRef.Name)
			if err != nil || control.Lease != nil {
				t.Fatalf("native publication failure did not settle its Session lease: control=%v err=%v", control, err)
			}
			cancelEpoch()
			if err := <-epochDone; err != nil {
				t.Fatal(err)
			}
			return
		}
		if exists, err := dispatcher.validateExistingStandaloneTaskProjection(ctx, completed, attempt); err != nil || !exists {
			t.Fatalf("conflict terminal projection: exists=%v err=%v", exists, err)
		}
		if _, err := controlStore.GetPublication(ctx, publicationIDForTask(completed)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("owner conflict created a publication: %v", err)
		}
		claimID, err := store.CanonicalBranchClaimID("github.com/orka-agents/orka", "refs/heads/orka/claimed-branch")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := controlStore.GetBranchClaim(ctx, claimID)
		if err != nil || claim.OwnerUID != "another-task" {
			t.Fatalf("original branch claim changed: claim=%#v err=%v", claim, err)
		}
		operationMu.Lock()
		gotOperations := append([]string(nil), operations...)
		gotFinalization := finalizationRequest
		operationMu.Unlock()
		if fmt.Sprint(gotOperations) != "[finalize delete]" ||
			gotFinalization.TerminalState != harnessv2.PublicationTerminalDeliveryConflict || gotFinalization.TerminalReceiptDigest == "" {
			t.Fatalf("conflict runtime finalization: operations=%v request=%#v", gotOperations, gotFinalization)
		}
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Fatal(err)
		}
		return
	}
	if completed.Status.Phase != corev1alpha1.TaskPhaseSucceeded || completed.Status.Execution == nil ||
		completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeSucceeded || completed.Status.Delivery == nil ||
		completed.Status.Delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact || completed.Status.Delivery.StartingSHA != baselineOID {
		t.Fatalf("unexpected completed write status: status=%#v execution=%#v delivery=%#v", completed.Status, completed.Status.Execution, completed.Status.Delivery)
	}
	if requeueAfterCreateConflict && completed.Status.Execution.RuntimeSessionGeneration != preservedGeneration {
		t.Fatalf("completed generation = %d, want preserved generation %d", completed.Status.Execution.RuntimeSessionGeneration, preservedGeneration)
	}
	publication, err := controlStore.GetPublication(ctx, publicationIDForTask(completed))
	if err != nil {
		t.Fatal(err)
	}
	if publication.SourceRef != baselineOID {
		t.Fatalf("publication source ref = %q, want immutable baseline %q", publication.SourceRef, baselineOID)
	}
	wantCleanupDigest, err := taskScopedRuntimeSessionCleanupDigest(
		completed.UID, completed.Status.Execution.Attempt, completed.Status.Execution.RuntimeInstanceID,
		completed.Status.Execution.RuntimeSessionUID, completed.Status.Execution.RuntimeSessionGeneration,
	)
	if err != nil {
		t.Fatal(err)
	}
	if completed.Status.Execution.RuntimeSessionCleanupDigest != wantCleanupDigest {
		t.Fatalf("cleanup receipt = %q, want %q", completed.Status.Execution.RuntimeSessionCleanupDigest, wantCleanupDigest)
	}
	operationMu.Lock()
	gotOperations := append([]string(nil), operations...)
	gotFinalization := finalizationRequest
	operationMu.Unlock()
	wantOperations := "[finalize settle delete]"
	if nativeCapture {
		wantOperations = "[finalize capture settle delete]"
	}
	if fmt.Sprint(gotOperations) != wantOperations {
		t.Fatalf("runtime cleanup operations = %v, want publication finalization, Session settlement, then deletion", gotOperations)
	}
	if gotFinalization.WorkspaceDeltaID != harnessv2.WorkspaceDeltaID("delta-"+promptID) ||
		gotFinalization.PublicationID != publicationIDForTask(completed) ||
		gotFinalization.TerminalState != harnessv2.PublicationTerminalVerifiedExact || gotFinalization.TerminalReceiptDigest == "" {
		t.Fatalf("publication finalization request = %#v", gotFinalization)
	}
	spans := spanHarness.Recorder.Ended()
	promptSpan := tracingtest.SpanNamed(spans, acpPromptSpanName)
	publicationSpan := tracingtest.SpanNamed(spans, acpPublicationSpanName)
	if promptSpan == nil || publicationSpan == nil {
		t.Fatalf("ACP spans missing: prompt=%v publication=%v", promptSpan != nil, publicationSpan != nil)
	}
	if got := promptSpan.Parent().SpanID().String(); got != parentSpanID {
		t.Fatalf("acp.prompt parent = %s, want Task trace parent %s", got, parentSpanID)
	}
	if got := publicationSpan.Parent().SpanID(); got != promptSpan.SpanContext().SpanID() {
		t.Fatalf("acp.publication.reconcile parent = %s, want acp.prompt %s", got, promptSpan.SpanContext().SpanID())
	}
	publicationAttrs := tracingtest.AttributeMap(publicationSpan)
	if got := publicationAttrs[acpAttrPublicationID].AsString(); got != publicationIDForTask(completed) {
		t.Fatalf("publication span id = %q, want %q", got, publicationIDForTask(completed))
	}
	if publicationAttrs[acpAttrPublicationRecovery].AsBool() {
		t.Fatal("live publication span was marked as recovery")
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestACPDispatcherDeletesTaskScopedRuntimeSessionAfterTimeoutCancellation(t *testing.T) {
	testACPDispatcherDeadlineCancellation(t, false)
}

func TestACPDispatcherCancelsActivePromptAtWorkspaceLifetime(t *testing.T) {
	testACPDispatcherDeadlineCancellation(t, true)
}

//nolint:gocyclo // Keep both deadline sources and their shared protocol settlement assertions together.
func testACPDispatcherDeadlineCancellation(t *testing.T, workspaceLifetime bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := workspacev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	taskUID := types.UID("66666666-6666-6666-6666-666666666666")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "timeout-task", UID: taskUID, Labels: map[string]string{acpRuntimeTaskPoolLabel: "pool"}},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "block until timeout", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			AgentRef: &corev1alpha1.AgentReference{Name: "agent"}, Timeout: &metav1.Duration{Duration: 30 * time.Second},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
			RequestDigest: testControlDigestForDispatcher("timeout-task-request"), ControllerEpoch: 1,
		}},
	}
	if workspaceLifetime {
		task.Spec.Execution = &corev1alpha1.ExecutionSpec{Workspace: &corev1alpha1.ExecutionWorkspaceSpec{ClassRef: &corev1alpha1.WorkspaceClassReference{Name: "acp-class"}}}
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("agent-uid"), Generation: 1},
		Spec: corev1alpha1.AgentSpec{
			Model: &corev1alpha1.ModelConfig{Name: acpTestModel},
			Runtime: &corev1alpha1.AgentCLIRuntime{
				Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
			},
		},
	}
	images := ACPRuntimeImages{Codex: "docker.io/example/acp@sha256:" + strings.Repeat("a", 64)}
	plan := frozenACPDispatcherPlanForTest(t, task, agent, images)
	if workspaceLifetime {
		binding, err := resolveTestACPWorkspaceBinding(t, task, "")
		if err != nil {
			t.Fatal(err)
		}
		plan, err = applyACPWorkspaceBindingToPlan(plan, binding)
		if err != nil {
			t.Fatal(err)
		}
	}
	profile := plan.Profile
	profileDigest := plan.Digest
	task.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
	task.Status.Execution.RuntimePoolName = plan.PoolName
	runtimeUID := types.UID("pod-uid")
	if workspaceLifetime {
		runtimeUID = externalNativeRuntimeUID(&workspacev1alpha1.WorkloadRequest{
			Sequence: 1, Key: workspacev1alpha1.AllocationKey{WorkspaceUID: "expiring-workspace-uid"},
			Runtime: &workspacev1alpha1.RuntimeWorkload{PoolBinding: workspacev1alpha1.ImmutableObjectBinding{UID: "pool-uid"}},
		})
	}
	runtimeInstanceID := harnessv2.RuntimeInstanceID(runtimePoolRuntimeInstanceID(runtimeUID, "boot-id"))
	var deleteCalls atomic.Int32
	deadlineCancels := make(chan context.CancelCauseFunc, 1)
	accepted := make(chan struct{})
	server := newDispatcherTimeoutRuntimeServer(t, profile, profileDigest, &deleteCalls, func() {
		close(accepted)
	}, runtimeInstanceID)
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: plan.PoolName, UID: types.UID("pool-uid"), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			RuntimeNamespace: "orka-runtimes", Runtime: corev1alpha1.RuntimePoolRuntimeSpec{
				Image: plan.Image, Profile: RuntimePoolProfileFromPlan(plan),
			}, DesiredReplicas: 1,
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle: corev1alpha1.RuntimePoolLifecycleServing, AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				PodNamespace: "orka-runtimes", PodName: "runtime-pod", PodAddress: parsed.Host,
				PodUID: string(runtimeUID), BootID: "boot-id", RuntimeInstanceID: string(runtimeInstanceID), ControllerEpoch: 1,
				ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(profileDigest), ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
			},
		},
	}
	if workspaceLifetime {
		pool.Spec.ExecutionWorkspace = testExternalPoolWorkspaceSpec(plan.Workspace, "expiring-workspace", "expiring-workspace-uid")
		pool.Labels = map[string]string{acpExecutionWorkspaceLinkLabel: "expiring-workspace"}
		pool.Annotations = map[string]string{acpExecutionWorkspaceUIDAnnotation: "expiring-workspace-uid"}
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "pool-auth-e1", Labels: map[string]string{
			runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(pool.UID),
		}},
		Data: map[string][]byte{runtimePoolControllerTokenKey: []byte(strings.Repeat("t", 32)), runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32))},
	}
	if workspaceLifetime {
		secret.Name = runtimePoolChildName(runtimePoolResourceName(pool.Namespace, pool.Name), "auth-e1-"+strings.Repeat("a", 24))
		secret.UID = types.UID("workspace-auth-uid")
		secret.Immutable = new(true)
		secret.Labels = map[string]string{
			runtimePoolManagedByLabel: runtimePoolManagedByLabelValue, runtimePoolApplicationLabel: runtimePoolApplicationLabelValue,
			runtimePoolKeyLabel: runtimePoolKey(pool.Namespace, pool.Name), runtimePoolNameLabel: pool.Name,
			runtimePoolNamespaceLabel: pool.Namespace, runtimePoolUIDLabel: string(pool.UID),
			runtimePoolNetworkRoleLabel: "provider-client", runtimePoolAuthLabel: booleanTrueValue, runtimePoolCredentialEpochLabel: "1",
		}
		pool.Annotations[runtimePoolPrivateAuthSecretBindingAnnotation(1)] = secret.Name + "/" + string(secret.UID)
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "timeout-store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}, &workspacev1alpha1.ExecutionWorkspace{}).
		WithObjects(task, pool, secret, agent).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-timeout-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	task = prepareBoundACPDispatcherTaskWithStoresForTest(t, ctx, kubeClient, scheme, controlStore, controlStore, task, agent, images, epochs)
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		BindingDigest: task.Status.AgentExecutionBinding.BindingDigest, SnapshotDigest: task.Status.AgentExecutionBinding.Snapshot.Digest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: controlStore, Epochs: epochs,
		Snapshots: controlStore,
		runtimeContextFactory: func(parent context.Context, _ *corev1alpha1.Task) (context.Context, context.CancelFunc) {
			runtimeCtx, cancelCause := context.WithCancelCause(parent)
			deadlineCancels <- cancelCause
			return runtimeCtx, func() { cancelCause(context.Canceled) }
		},
	}
	var cancelAfterAcceptance <-chan error
	if workspaceLifetime {
		dispatcher.runtimeContextFactory = nil
		bootstrapPort, err := strconv.ParseInt(parsed.Port(), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		workspace := testAdmittedNativeDispatchWorkspace(t, plan.Workspace, pool, server.URL, int32(bootstrapPort))
		workspace.CreationTimestamp = metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		workspace.Spec.Lifecycle.MaxLifetime = &metav1.Duration{Duration: 5 * time.Second}
		if err := kubeClient.Create(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		worker := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "deadline-worker", UID: "deadline-worker-uid"}}
		if err := kubeClient.Create(ctx, worker); err != nil {
			t.Fatal(err)
		}
		if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), pool); err != nil {
			t.Fatal(err)
		}
		pool.Status.ActiveInstance.PodAddress = parsed.Hostname()
		if err := kubeClient.Status().Update(ctx, pool); err != nil {
			t.Fatal(err)
		}
		observer := &RuntimePoolReconciler{Client: kubeClient, APIReader: kubeClient}
		if err := observer.bindExternalRuntimeInstanceEvidence(ctx, pool, workspace); err != nil {
			t.Fatal(err)
		}
	} else {
		cancelAfterAcceptance = cancelRuntimeContextAfterPromptRunning(
			ctx, controlStore, attemptID, accepted, deadlineCancels,
		)
	}
	dispatchQueuedTask(ctx, t, dispatcher, task.DeepCopy())
	if cancelAfterAcceptance != nil {
		if err := <-cancelAfterAcceptance; err != nil {
			t.Fatalf("cancel after prompt acceptance: %v", err)
		}
	}
	completed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, completed); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
	default:
		t.Fatalf("prompt was not accepted: %#v", completed.Status.Execution)
	}
	if completed.Status.Phase != corev1alpha1.TaskPhaseCancelled || completed.Status.Execution == nil ||
		completed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeCancelled ||
		completed.Status.Execution.Reason != corev1alpha1.TaskExecutionReason("TaskTimeout") {
		t.Fatalf("unexpected timeout status: %#v", completed.Status)
	}
	timeline, err := controlStore.ListExecutionEvents(ctx, store.ExecutionEventFilter{
		Namespace: task.Namespace, StreamType: store.ExecutionEventStreamTypeTask, StreamID: task.Name,
		Limit: store.MaxExecutionEventLimit,
	})
	if err != nil {
		t.Fatal(err)
	}
	trace := tasktrace.BuildTaskTrace(tasktrace.MetadataFromTask(completed), timeline, time.Now().UTC())
	if len(trace.ModelRequests) != 1 || trace.ModelRequests[0].Status != tasktrace.StatusFailed ||
		trace.ModelRequests[0].StartSeq == 0 || trace.ModelRequests[0].EndSeq <= trace.ModelRequests[0].StartSeq {
		t.Fatalf("timeout ACP trace model requests = %#v; timeline=%#v", trace.ModelRequests, timeline)
	}
	if got := deleteCalls.Load(); got != 1 {
		t.Fatalf("RuntimeSession DELETE calls = %d, want 1", got)
	}
	attempt, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionCancelled {
		t.Fatalf("attempt execution state = %s, want %s", attempt.ExecutionState, store.PromptExecutionCancelled)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestACPDispatcherOpensSessionTurnBeforePrePromptFailureAndReleasesLease(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "pre-prompt.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	taskUID := types.UID("55555555-5555-5555-5555-555555555555")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pre-prompt", UID: taskUID},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "fail before runtime creation",
			SessionRef: &corev1alpha1.SessionReference{Name: "pre-prompt", Create: true, Append: true},
		},
		Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("pre-prompt"), ControllerEpoch: fence.Epoch,
		}},
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	controlStore.ensurePromptAttemptOwner(t, key.Namespace, key.TaskUID)
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionReserved, OperationID: "reserve-pre-prompt",
		OperationDigest: testControlDigestForDispatcher("reserve-pre-prompt"), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity, runtimeSessions: make(map[string]ACPRuntimeSessionBinding)}
	session, err := dispatcher.prepareTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-pre-prompt")),
		testControlDigestForDispatcher("mcp-pre-prompt"),
		harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
		testACPSessionLineageForDispatcher(""),
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil || session.Turn == nil || session.Turn.Turn.State != store.SessionTurnOpen {
		t.Fatalf("SessionTurn was not opened immediately after lease acquisition: %#v", session)
	}
	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionSessionStarting || attempt.SessionUID == "" || attempt.SessionLeaseGeneration < 1 {
		t.Fatalf("PromptAttempt was not bound before opening SessionTurn: %#v", attempt)
	}
	attempt, err = controlStore.RecoverPromptAttemptPreSubmission(ctx, store.PromptAttemptPreSubmissionRecovery{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		OperationID: "retry-pre-prompt", OperationDigest: testControlDigestForDispatcher("retry-pre-prompt"),
		RecoveredAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	retried, err := dispatcher.prepareTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-pre-prompt")),
		testControlDigestForDispatcher("mcp-pre-prompt"),
		harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
		testACPSessionLineageForDispatcher(""),
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if retried == nil || retried.Turn == nil || retried.Turn.Turn.ID != session.Turn.Turn.ID {
		t.Fatalf("pre-submission retry did not reuse the open SessionTurn: first=%#v retry=%#v", session, retried)
	}
	session = retried
	if err := dispatcher.transitionAttemptToTerminal(ctx, attempt.ID, fence, store.PromptExecutionFailed, "pre-prompt-failed"); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.reconcileUnfinalizedTaskSession(ctx, task, fence, session, errors.New("workspace preparation failed")); err != nil {
		t.Fatal(err)
	}
	finalizedTurn, err := controlStore.GetSessionTurn(ctx, session.Turn.Turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalizedTurn.State != store.SessionTurnFinalized || finalizedTurn.TerminalKind != store.SessionTurnOutcomeMarker {
		t.Fatalf("pre-prompt failure did not finalize SessionTurn: %#v", finalizedTurn)
	}
	control, err := controlStore.GetSessionControl(ctx, task.Namespace, task.Spec.SessionRef.Name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Lease != nil {
		t.Fatalf("pre-prompt failure leaked Session mutation lease: %#v", control.Lease)
	}
}

func TestACPDispatcherPublishesPreparedWorkspaceDelta(t *testing.T) {
	testACPDispatcherPublishesPreparedWorkspaceDelta(t, true, "", false, false)
}

func TestACPDispatcherPublishesPreparedWorkspaceDeltaWithLegacyPublisher(t *testing.T) {
	testACPDispatcherPublishesPreparedWorkspaceDelta(t, false, "", false, false)
}

func TestACPDispatcherNamesTheRefusedPublishCredentialInTheDeliveryOutcome(t *testing.T) {
	testACPDispatcherPublishesPreparedWorkspaceDelta(t, true, workspacecredential.CodeAuthorityChanged, false, false)
}

func TestACPDispatcherReportsARefusedPublishRetryThatLandedAsDelivered(t *testing.T) {
	testACPDispatcherPublishesPreparedWorkspaceDelta(t, true, workspacecredential.CodeAuthorityChanged, true, false)
}

func TestACPDispatcherRetriesPreflightWhileTheCredentialBrokerIsUnavailable(t *testing.T) {
	testACPDispatcherPublishesPreparedWorkspaceDelta(t, true, "", false, true)
}

//nolint:gocyclo // The explicit state-machine branches are easier to audit together.
func testACPDispatcherPublishesPreparedWorkspaceDelta(
	t *testing.T, supportsPresentation bool, publishRefusalCode string, refusedPublishLanded, preflightUnavailableOnce bool,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	taskUID := types.UID("22222222-2222-2222-2222-222222222222")
	promptID := "prompt-" + string(taskUID) + "-1"
	baselineOID := strings.Repeat("1", 40)
	sessionUID := "session-publication-test"
	targetRef := "refs/heads/orka/session-" + sessionUID
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "write-task", UID: taskUID, CreationTimestamp: metav1.NewTime(time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC))},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "update the workspace",
			Workspace: &corev1alpha1.WorkspaceConfig{
				Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/orka-agents/orka.git", Branch: "main", Ref: baselineOID,
				SubPath:                      "services/app",
				PublicationGitRepo:           "https://github.com/sozercan/orka-fork.git",
				PublicationReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "github-read"},
				PublicationCredentialRef:     &corev1alpha1.WorkspaceCredentialReference{Name: "github-publish"},
				ForgeCredentialRef:           &corev1alpha1.WorkspaceCredentialReference{Name: "github-forge"},
				CreatePR:                     true, PRBaseBranch: "main",
				PRTitle: "fix: publish the authored title", PRBody: "Publish the reviewed change.",
			},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateSucceeded, Outcome: corev1alpha1.TaskExecutionOutcomeSucceeded,
			Attempt: 1, PromptID: promptID, RequestDigest: testControlDigestForDispatcher("write-task"), ControllerEpoch: 1,
		}},
	}

	if !supportsPresentation {
		task.Spec.Workspace.PRTitle, task.Spec.Workspace.PRBody = "", ""
	}

	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	claimID, err := store.CanonicalBranchClaimID("github.com/sozercan/orka-fork", targetRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.CreateBranchClaim(ctx, &store.BranchClaim{
		ID: claimID, RepositoryID: "github.com/sozercan/orka-fork", Ref: targetRef,
		OwnerKind: store.BranchClaimOwnerSession, OwnerUID: sessionUID, Generation: 1,
		LastVerified: store.RemoteRefState{SHA: baselineOID}, Availability: store.BranchClaimAvailable,
		RequestDigest: testControlDigestForDispatcher("existing-session-branch"), CreatedAt: time.Now().UTC(),
	}, fence); err != nil {
		t.Fatal(err)
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	attempt = completeACPAttemptExecutionForTest(t, controlStore, fence, attempt, false)
	transitionDigest := testControlDigestForDispatcher("delivery-validating")
	_, err = controlStore.TransitionPromptAttemptDelivery(ctx, store.PromptAttemptDeliveryTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: store.PromptDeliveryNotRequested,
		NewState: store.PromptDeliveryValidating, OperationID: "delivery-validating", OperationDigest: transitionDigest, UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}

	treeOID := strings.Repeat("2", 40)
	commitOID := strings.Repeat("3", 40)
	bundleDigest := "sha256:" + strings.Repeat("4", 64)
	deltaDigest := "sha256:" + strings.Repeat("5", 64)
	deltaID, err := artifactcap.ArtifactIDForDigest(deltaDigest)
	if err != nil {
		t.Fatal(err)
	}
	prIntents := make(chan publisher.PullRequestIntent, 1)
	prepareRoots := make(chan string, 1)
	publishRoots := make(chan string, 1)
	var preflightUnavailable *atomic.Int32
	if preflightUnavailableOnce {
		preflightUnavailable = &atomic.Int32{}
		preflightUnavailable.Store(1)
	}
	publisherServer := newDispatcherPublisherServer(t, treeOID, commitOID, bundleDigest, dispatcherPublisherServerOptions{
		disablePRPresentation: !supportsPresentation,
		inspectPullRequest:    func(intent publisher.PullRequestIntent) { prIntents <- intent },
		inspectPrepare:        func(request publisherservice.PublicationPrepareRequest) { prepareRoots <- request.Request.RelativeRoot },
		inspectPublish: func(request publisherservice.PublicationPublishRequest) {
			publishRoots <- request.Prepared.RelativeRoot
		},
		publishRefusalCode:   publishRefusalCode,
		refusedPublishLanded: refusedPublishLanded,
		preflightUnavailable: preflightUnavailable,
	})
	defer publisherServer.Close()
	publisherClient, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: publisherServer.URL, BearerToken: []byte(strings.Repeat("b", 32)),
		CapabilitySecret: []byte(strings.Repeat("c", 32)), HTTPClient: publisherServer.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ambiguousPublicationStore := &persistPublicationThenErrorStore{DurableControlStore: controlStore}
	dispatcher := &ACPDispatcher{Client: kubeClient, APIReader: kubeClient, Store: ambiguousPublicationStore, ResultStore: controlStore, Epochs: epochs, Publisher: publisherClient}
	delta := harnessv2.WorkspaceDeltaDescriptor{
		DeltaID: "delta-1", RuntimeSessionUID: "runtime-session-1", SessionGeneration: 1,
		State: harnessv2.WorkspaceDeltaPrepared, Intent: harnessv2.WorkspaceIntentWrite,
		VerifiedBaseline: harnessv2.WorkspaceBaseline{RepositoryIdentity: "github.com/sozercan/orka-fork", Revision: baselineOID, TreeDigest: "sha256:" + strings.Repeat("6", 64)},
		RelativeRoot:     "services/app",
		ManifestDigest:   "sha256:" + strings.Repeat("7", 64),
		Artifact:         &harnessv2.ArtifactReference{ArtifactID: harnessv2.ArtifactID(deltaID), Digest: deltaDigest, SizeBytes: 128, MediaType: artifactcap.MediaTypeWorkspaceDelta},
		EntryCount:       1, ChangedFileCount: 1, NoFollowVerified: true, PublicationSafe: true, FrozenAt: time.Now().UTC(),
	}
	session := &acpTaskSession{
		Binding: ACPRuntimeSessionBinding{SessionUID: sessionUID},
		VerifiedBaseline: &store.VerifiedBranchBaseline{
			RepositoryID: "github.com/sozercan/orka-fork", Ref: targetRef, SHA: baselineOID,
		},
	}
	result, err := dispatcher.publishWorkspaceDelta(ctx, task, attemptID, fence, delta.VerifiedBaseline, delta, session)
	if publishRefusalCode != "" && refusedPublishLanded {
		landed, getErr := controlStore.GetPublication(ctx, result.PublicationID)
		if err != nil || result.Status.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact || getErr != nil ||
			landed.State != store.PublicationVerifiedExact || landed.TerminalReason != "" {
			t.Fatalf("refused publish that landed = %#v err %v publication %#v %v, want verified exact without a terminal reason", result.Status, err, landed, getErr)
		}
		effectID, idErr := (store.ExternalEffectIdentity{
			Kind: "publisher.publish", Namespace: task.Namespace, AggregateID: result.PublicationID,
			OperationID: publicationOperationID("publish", task),
		}).CanonicalID()
		if idErr != nil {
			t.Fatal(idErr)
		}
		if effect, effectErr := controlStore.GetExternalEffect(ctx, effectID); effectErr != nil || effect.State != store.ExternalEffectSucceeded {
			t.Fatalf("publish effect = %#v err %v, want settled as succeeded", effect, effectErr)
		}
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Fatal(err)
		}
		return
	}
	if publishRefusalCode != "" {
		var deliveryErr *acpDeliveryError
		if !errors.As(err, &deliveryErr) || result.Status.Outcome != corev1alpha1.TaskDeliveryOutcomeDeliveryConflict ||
			!strings.Contains(result.Status.Message, publishRefusalCode) {
			t.Fatalf("refused publish = %#v err %v, want a delivery conflict naming %s", result.Status, err, publishRefusalCode)
		}
		refused, getErr := controlStore.GetPublication(ctx, result.PublicationID)
		if getErr != nil || refused.State != store.PublicationDeliveryConflict || !strings.Contains(refused.TerminalReason, publishRefusalCode) {
			t.Fatalf("refused publication = %#v err %v", refused, getErr)
		}
		cancelEpoch()
		if err := <-epochDone; err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if preflightUnavailable != nil && preflightUnavailable.Load() >= 0 {
		t.Fatal("publication preflight was not retried after the credential broker was unavailable")
	}
	if result.Status.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact || result.Status.ExpectedCommitSHA != commitOID || result.Status.VerifiedRemoteSHA != commitOID ||
		result.Status.PRReceipt == nil || result.Status.PRReceipt.ID != "42" || result.Status.PRReceipt.HeadSHA != commitOID {
		t.Fatalf("publication result = %#v", result)
	}
	select {
	case root := <-prepareRoots:
		if root != "services/app" {
			t.Fatalf("publisher prepare relative root = %q, want services/app", root)
		}
	default:
		t.Fatal("publisher did not receive the workspace relative root")
	}
	select {
	case root := <-publishRoots:
		if root != "services/app" {
			t.Fatalf("publisher publish relative root = %q, want services/app", root)
		}
	default:
		t.Fatal("publisher publish did not receive the prepared workspace relative root")
	}
	select {
	case intent := <-prIntents:
		if supportsPresentation {
			if intent.Title != task.Spec.Workspace.PRTitle || intent.Body != task.Spec.Workspace.PRBody ||
				intent.TaskName != task.Name || intent.TaskNamespace != task.Namespace {
				t.Fatal("publisher did not receive the Task-authored PR presentation")
			}
		} else if intent != withoutTaskPullRequestMetadata(intent) {
			t.Fatal("legacy publisher received Task presentation")
		}
		if intent.BaseRepository.ID != "github.com/orka-agents/orka" || intent.HeadRepository.ID != "github.com/sozercan/orka-fork" {
			t.Fatalf("continuation PR repositories = base %#v head %#v", intent.BaseRepository, intent.HeadRepository)
		}
		if intent.SessionUID != sessionUID {
			t.Fatalf("continuation PR Session UID = %q, want durable owner %q", intent.SessionUID, sessionUID)
		}
	default:
		t.Fatal("publisher did not receive a pull request intent")
	}
	publicationRecord, err := controlStore.GetPublication(ctx, result.PublicationID)
	if err != nil {
		t.Fatal(err)
	}
	if publicationRecord.State != store.PublicationVerifiedExact || publicationRecord.PreparedReceipt == nil || publicationRecord.PublishReceipt == nil || publicationRecord.VerificationReceipt == nil ||
		publicationRecord.PullRequestReceipt == nil || publicationRecord.PullRequestReceipt.ForgeID != "42" ||
		publicationRecord.SourceRef != baselineOID || publicationRecord.TargetRef != targetRef ||
		publicationRecord.Baseline.Absent || publicationRecord.Baseline.SHA != baselineOID {
		t.Fatalf("publication = %#v", publicationRecord)
	}
	attempt, err = controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.DeliveryState != store.PromptDeliveryVerifiedExact {
		t.Fatalf("delivery state = %s", attempt.DeliveryState)
	}
	claim, err := controlStore.GetBranchClaim(ctx, publicationRecord.BranchClaimID)
	if err != nil {
		t.Fatal(err)
	}
	if claim.LastVerified.SHA != baselineOID || claim.LastVerified.Absent {
		t.Fatalf("branch claim = %#v", claim)
	}
	publishEffectID, err := (store.ExternalEffectIdentity{
		Kind: "publisher.publish", Namespace: task.Namespace, AggregateID: result.PublicationID,
		OperationID: publicationOperationID("publish", task),
	}).CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	publishEffect, err := controlStore.GetExternalEffect(ctx, publishEffectID)
	if err != nil {
		t.Fatal(err)
	}
	if publishEffect.State != store.ExternalEffectSucceeded || len(publishEffect.Response) == 0 {
		t.Fatalf("publish effect = %#v", publishEffect)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

type acceptingArtifactReservations struct{}

func (acceptingArtifactReservations) Reserve(context.Context, artifactcap.OperationRequest, time.Time) error {
	return nil
}

type dispatcherPublisherServerOptions struct {
	workspaceMerge        *harnessv2.WorkspaceMerge
	disablePRPresentation bool
	resolvedBaselineOID   func() string
	inspectPrepare        func(publisherservice.PublicationPrepareRequest)
	inspectPublish        func(publisherservice.PublicationPublishRequest)
	inspectPullRequest    func(publisher.PullRequestIntent)
	publishRefusalCode    string
	refusedPublishLanded  bool
	inspectPreflight      func()
	preflightUnavailable  *atomic.Int32
}

//nolint:gocyclo // Publisher test fixture exposes protocol operations and their fault-injection controls.
func newDispatcherPublisherServer(t *testing.T, treeOID, commitOID, bundleDigest string, options ...dispatcherPublisherServerOptions) *httptest.Server {
	t.Helper()
	bundleArtifactID, err := artifactcap.ArtifactIDForDigest(bundleDigest)
	if err != nil {
		t.Fatal(err)
	}
	workspaceDigest := "sha256:" + strings.Repeat("9", 64)
	workspaceArtifactID, err := artifactcap.ArtifactIDForDigest(workspaceDigest)
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case publisherservice.CapabilitiesPath:
			supportsPresentation := len(options) == 0 || !options[0].disablePRPresentation
			writeDispatcherJSON(w, publisherservice.CapabilitiesResponse{
				Protocol: publisherservice.ProtocolVersion, PullRequestReconciliation: true,
				PullRequestPresentation: supportsPresentation && r.URL.Query().Get("features") == publisherservice.PullRequestPresentationFeature,
			})
		case publisherservice.WorkspaceResolvePath:
			var request publisherservice.WorkspaceResolveRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode workspace resolve: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			resolvedRef := request.SourceRef
			if resolvedRef == defaultACPSourceBranch {
				resolvedRef = "refs/heads/" + defaultACPSourceBranch
			}
			baselineOID := strings.Repeat("1", 40)
			if len(options) > 0 && options[0].resolvedBaselineOID != nil {
				baselineOID = options[0].resolvedBaselineOID()
			}
			writeDispatcherJSON(w, publisherservice.WorkspaceResolveResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("workspace-resolve"),
				RepositoryID: request.Source.ID, SourceRef: resolvedRef, BaselineOID: baselineOID,
			})
		case publisherservice.WorkspacePreparePath:
			var request publisherservice.WorkspacePrepareRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode workspace prepare: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if request.SourceRef == defaultACPSourceBranch {
				t.Error("workspace prepare reused unresolved bare source ref")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var merge *harnessv2.WorkspaceMerge
			if len(options) != 0 {
				merge = options[0].workspaceMerge
			}
			writeDispatcherJSON(w, publisherservice.WorkspacePrepareResponse{
				Merge:       merge,
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("workspace-prepare"),
				RepositoryID: request.Source.ID, SourceRef: request.SourceRef, BaselineOID: request.BaselineOID,
				TreeOID: strings.Repeat("a", 40), ManifestDigest: "sha256:" + strings.Repeat("8", 64),
				EntryCount: 1, ExpandedBytes: 128,
				Artifact: harnessv2.ArtifactReference{
					ArtifactID: harnessv2.ArtifactID(workspaceArtifactID), Digest: workspaceDigest,
					SizeBytes: 128, MediaType: artifactcap.MediaTypeWorkspaceTar,
				},
			})
		case publisherservice.PublicationPreflightPath:
			var request publisherservice.PublicationPreflightRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode preflight: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].inspectPreflight != nil {
				options[0].inspectPreflight()
			}
			if len(options) > 0 && options[0].preflightUnavailable != nil && options[0].preflightUnavailable.Add(-1) >= 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(publisherservice.ErrorResponse{
					Code: workspacecredential.CodeBrokerUnavailable, Message: "operation credential broker could not read the credential", Retryable: true,
				})
				return
			}
			writeDispatcherJSON(w, publisherservice.PublicationPreflightResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("preflight"),
				Result: publisher.PreflightResult{Expected: request.Request.Claim.LastVerified, Observed: request.Request.Claim.LastVerified, Matches: true},
			})
		case publisherservice.PublicationPreparePath:
			var request publisherservice.PublicationPrepareRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode prepare: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].inspectPrepare != nil {
				options[0].inspectPrepare(request)
			}
			writeDispatcherJSON(w, publisherservice.PublicationPrepareResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("prepare"),
				Prepared: publisherservice.PreparedPublication{
					PublicationID: request.Request.PublicationID, PublicationGeneration: request.Request.PublicationGeneration,
					OperationID: request.Request.OperationID, RequestDigest: testControlDigestForDispatcher("prepared"),
					Source: request.Request.Source, SourceRef: request.Request.SourceRef, Target: request.Request.Target, TargetRef: request.Request.TargetRef,
					BranchClaimGeneration: request.Request.BranchClaimGeneration, BaselineOID: request.Request.BaselineOID,
					RemoteBefore: request.Request.RemoteBefore, DeltaArtifactDigest: request.Request.DeltaArtifactDigest,
					RelativeRoot:   request.Request.RelativeRoot,
					ManifestDigest: "sha256:" + strings.Repeat("8", 64), TreeOID: treeOID, CommitOID: commitOID,
					BundleDigest: bundleDigest, BundleSize: 256, BundleRef: "refs/orka/publications/" + strings.Repeat("f", 64),
					BundleArtifact: harnessv2.ArtifactReference{ArtifactID: harnessv2.ArtifactID(bundleArtifactID), Digest: bundleDigest, SizeBytes: 256, MediaType: artifactcap.MediaTypeGitBundle},
					CommitMessage:  request.Request.CommitMessage, CommitTimestamp: request.Request.CommitTimestamp,
				},
			})
		case publisherservice.PublicationPublishPath:
			var request publisherservice.PublicationPublishRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode publish: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].publishRefusalCode != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(publisherservice.ErrorResponse{
					Code: options[0].publishRefusalCode, Message: "operation credential no longer matches the authority frozen at queue",
				})
				return
			}
			if len(options) > 0 && options[0].inspectPublish != nil {
				options[0].inspectPublish(request)
			}
			writeDispatcherJSON(w, publisherservice.PublicationPublishResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("publish-http"),
				Receipt: publisher.PublishReceipt{
					PublicationID: request.Request.PublicationID, PublicationGeneration: request.Request.PublicationGeneration,
					OperationID: request.Request.OperationID, RequestDigest: testControlDigestForDispatcher("publish"),
					Outcome: publisher.PublishAcknowledged, TargetRepositoryID: request.Request.Target.ID, TargetRef: request.Request.TargetRef,
					RemoteBefore: request.Request.RemoteBefore, ExpectedCommitOID: request.Request.ExpectedCommitOID,
					ObservedRemote: publisher.RemoteRef{OID: request.Request.ExpectedCommitOID},
				},
			})
		case publisherservice.PublicationVerifyPath:
			var request publisherservice.PublicationVerifyRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode verify: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].publishRefusalCode != "" {
				outcome, observed := publisher.DeliveryConflict, request.Request.Claim.LastVerified
				if options[0].refusedPublishLanded {
					outcome, observed = publisher.VerifiedExact, publisher.RemoteRef{OID: request.Request.ExpectedCommitOID}
				}
				writeDispatcherJSON(w, publisherservice.PublicationVerifyResponse{
					OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("verify-http"),
					Receipt: publisher.VerificationReceipt{
						PublicationID: request.Request.PublicationID, PublicationGeneration: request.Request.PublicationGeneration,
						OperationID: request.Request.OperationID, RequestDigest: testControlDigestForDispatcher("verify"),
						Outcome: outcome, TargetRepositoryID: request.Request.Target.ID, TargetRef: request.Request.TargetRef,
						ExpectedCommitOID: request.Request.ExpectedCommitOID, ObservedRemote: observed,
					},
				})
				return
			}
			writeDispatcherJSON(w, publisherservice.PublicationVerifyResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("verify-http"),
				Receipt: publisher.VerificationReceipt{
					PublicationID: request.Request.PublicationID, PublicationGeneration: request.Request.PublicationGeneration,
					OperationID: request.Request.OperationID, RequestDigest: testControlDigestForDispatcher("verify"),
					Outcome: publisher.VerifiedExact, TargetRepositoryID: request.Request.Target.ID, TargetRef: request.Request.TargetRef,
					ExpectedCommitOID: request.Request.ExpectedCommitOID, ObservedRemote: publisher.RemoteRef{OID: request.Request.ExpectedCommitOID},
				},
			})
		case publisherservice.PullRequestReconcilePath:
			var request publisherservice.PullRequestReconcileRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode pull request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].disablePRPresentation && request.Intent != withoutTaskPullRequestMetadata(request.Intent) {
				t.Error("legacy publisher received unsupported presentation fields")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			intentKey, err := request.Intent.Key()
			if err != nil {
				t.Errorf("PR intent key: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(options) > 0 && options[0].inspectPullRequest != nil {
				options[0].inspectPullRequest(request.Intent)
			}
			writeDispatcherJSON(w, publisherservice.PullRequestReconcileResponse{
				OperationID: request.Metadata.OperationID, RequestDigest: testControlDigestForDispatcher("pr-http"),
				Receipt: publisher.PullRequestReceipt{IntentKey: intentKey, ForgeID: "42", URL: "https://github.com/orka-agents/orka/pull/42", State: publisher.PullRequestOpen, HeadOID: request.Intent.ExpectedHeadOID},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func newDispatcherTimeoutRuntimeServer(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	deleteCalls *atomic.Int32,
	onAccepted func(),
	runtimeInstanceID harnessv2.RuntimeInstanceID,
) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	limits := harnessv2.DefaultProtocolLimits()
	var acceptedOnce sync.Once
	var descriptorMu sync.Mutex
	var descriptor harnessv2.RuntimeSessionDescriptor
	mux.HandleFunc("GET "+harnessv2.StatusPath, func(w http.ResponseWriter, _ *http.Request) {
		descriptorMu.Lock()
		current := descriptor
		descriptorMu.Unlock()
		response := dispatcherRuntimeStatusResponse(digest, current)
		response.Fence.RuntimeInstanceID = runtimeInstanceID
		writeDispatcherJSON(w, response)
	})
	mux.HandleFunc("GET "+harnessv2.CapabilitiesPath, func(w http.ResponseWriter, _ *http.Request) {
		writeDispatcherJSON(w, harnessv2.CapabilitiesResponse{
			Protocol: harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
			RuntimeProfileDigest: digest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
			AdapterDigests: profile.AdapterDigests, Limits: limits,
			Provider:                          harnessv2.ProviderCapabilities{ProviderKinds: []string{profile.ProviderKind}, Models: []string{profile.Model}, SupportsCancel: true, SupportsPermissions: true, SupportsTools: true},
			WorkspaceGovernance:               harnessv2.StrictWorkspaceGovernanceCapabilities(),
			SupportsDrain:                     true,
			SupportsAgentSessionConfiguration: true,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CreateRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode create: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now().UTC()
		descriptorMu.Lock()
		descriptor = harnessv2.RuntimeSessionDescriptor{
			RuntimeSessionID: request.RuntimeSessionID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
			Generation: request.Metadata.Fence.RuntimeSessionGeneration, RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID,
			SupervisorBootID: request.Metadata.Fence.SupervisorBootID, RuntimeProfileDigest: request.Metadata.Fence.RuntimeProfileDigest,
			State: harnessv2.RuntimeSessionStateIdle, ProviderSessionID: "provider-session", WorkspaceBaseline: request.Workspace.Baseline,
			CreatedAt: now, LastTransitionAt: now,
		}
		created := descriptor
		descriptorMu.Unlock()
		writeDispatcherJSONStatus(w, http.StatusCreated, harnessv2.CreateRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Session: created,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.StartPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode prompt: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", harnessv2.NDJSONMediaType)
		encoder, err := harnessv2.NewEventEncoder(w, harnessv2.EventStreamLimits{
			MaxLineBytes: limits.MaxEventLineBytes, MaxTerminalResultBytes: limits.MaxTerminalResultBytes,
			MaxBufferedEvents: limits.MaxBufferedEvents, MaxUpdateEventsPerSecond: limits.MaxUpdateEventsPerSecond,
		}, harnessv2.EventExpectationFromMetadata(request.Metadata))
		if err != nil {
			t.Errorf("event encoder: %v", err)
			return
		}
		now := time.Now().UTC()
		identity := harnessv2.EventIdentity{
			RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID, SupervisorBootID: request.Metadata.Fence.SupervisorBootID,
			RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID, RuntimeSessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
			TaskUID: request.Metadata.TaskUID, TaskAttempt: request.Metadata.TaskAttempt, PromptID: request.Metadata.PromptID,
			Sequence: 1, RequestDigest: request.Metadata.RequestDigest, Timestamp: now,
		}
		if err := encoder.Encode(harnessv2.Event{
			Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventAccepted, Identity: identity,
			Accepted: &harnessv2.AcceptedEvent{AcceptedAt: now, Lease: request.Lease, ACPVersion: harnessv2.ACPProfileV1},
		}); err != nil {
			t.Errorf("encode accepted event: %v", err)
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if onAccepted != nil {
			acceptedOnce.Do(onAccepted)
		}
		<-r.Context().Done()
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}/cancel", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CancelPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode cancellation: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now().UTC()
		writeDispatcherJSON(w, harnessv2.CancelPromptResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			BarrierState: harnessv2.CancellationBarrierSettled, SettlementProven: true,
			Settlement: harnessv2.PromptSettlement{
				TerminalEvent: harnessv2.EventCancelled, Outcome: harnessv2.PromptOutcomeCancelled,
				StopReason: harnessv2.ACPStopReasonCancelled, SettledAt: now,
			},
		})
	})
	mux.HandleFunc("DELETE /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.DeleteRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode delete: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		deleteCalls.Add(1)
		descriptorMu.Lock()
		descriptor = harnessv2.RuntimeSessionDescriptor{}
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.DeleteRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh}, State: harnessv2.RuntimeSessionStateDeleted,
			Tombstone: testDeleteTombstone(request, time.Now().UTC()),
		})
	})
	return httptest.NewServer(mux)
}

func newDispatcherWriteRuntimeServer(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	creationPending *atomic.Bool,
	onFinalize func(harnessv2.FinalizeRuntimeSessionPublicationRequest),
	onDelete func(harnessv2.DeleteRuntimeSessionRequest),
	options ...dispatcherRuntimeServerOptions,
) *httptest.Server {
	t.Helper()
	var nativeOptions dispatcherRuntimeServerOptions
	if len(options) > 0 {
		nativeOptions = options[0]
	}
	mux := http.NewServeMux()
	limits := harnessv2.DefaultProtocolLimits()
	deltaDigest := "sha256:" + strings.Repeat("5", 64)
	deltaArtifactID, err := artifactcap.ArtifactIDForDigest(deltaDigest)
	if err != nil {
		t.Fatal(err)
	}
	var descriptorMu sync.Mutex
	var descriptor harnessv2.RuntimeSessionDescriptor
	mux.HandleFunc("GET "+harnessv2.StatusPath, func(w http.ResponseWriter, _ *http.Request) {
		descriptorMu.Lock()
		current := descriptor
		descriptorMu.Unlock()
		if current.RuntimeSessionID != "" && creationPending.Load() {
			current.State = harnessv2.RuntimeSessionStateCreating
			current.LastTransitionAt = time.Now().UTC().Add(-3 * time.Minute)
		}
		writeDispatcherJSON(w, dispatcherRuntimeStatusResponse(digest, current))
	})
	mux.HandleFunc("GET "+harnessv2.CapabilitiesPath, func(w http.ResponseWriter, _ *http.Request) {
		writeDispatcherJSON(w, harnessv2.CapabilitiesResponse{
			Protocol: harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
			RuntimeProfileDigest: digest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
			AdapterDigests: profile.AdapterDigests, Limits: limits,
			Provider: harnessv2.ProviderCapabilities{
				ProviderKinds: []string{profile.ProviderKind}, Models: []string{profile.Model},
				SupportsCancel: true, SupportsPermissions: true, SupportsTools: true,
			},
			WorkspaceGovernance:               harnessv2.StrictWorkspaceGovernanceCapabilities(),
			SupportsDrain:                     true,
			SupportsPublicationFinalization:   true,
			SupportsAgentSessionConfiguration: true,
			SupportsNativeSessions:            nativeOptions.nativeSnapshot != nil,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CreateRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode create: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now().UTC()
		descriptorMu.Lock()
		descriptor = harnessv2.RuntimeSessionDescriptor{
			RuntimeSessionID: request.RuntimeSessionID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
			Generation: request.Metadata.Fence.RuntimeSessionGeneration, RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID,
			SupervisorBootID: request.Metadata.Fence.SupervisorBootID, RuntimeProfileDigest: request.Metadata.Fence.RuntimeProfileDigest,
			State: harnessv2.RuntimeSessionStateIdle, ProviderSessionID: "provider-session", WorkspaceBaseline: request.Workspace.Baseline,
			CreatedAt: now, LastTransitionAt: now,
		}
		if request.NativeRestore != nil {
			descriptor.ProviderSessionID = request.NativeRestore.Snapshot.ProviderSessionID
			descriptor.NativeRestoration = &harnessv2.NativeSessionRestoration{DataDigest: request.NativeRestore.Snapshot.DataDigest, ProviderSessionID: descriptor.ProviderSessionID, Loaded: true}
		}
		responseDescriptor := descriptor
		descriptorMu.Unlock()
		if creationPending.Load() {
			writeDispatcherJSONStatus(w, http.StatusConflict, digestConflictErrorResponse())
			return
		}
		writeDispatcherJSONStatus(w, http.StatusCreated, harnessv2.CreateRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Session: responseDescriptor,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.StartPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode prompt: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", harnessv2.NDJSONMediaType)
		encoder, err := harnessv2.NewEventEncoder(w, harnessv2.EventStreamLimits{
			MaxLineBytes: limits.MaxEventLineBytes, MaxTerminalResultBytes: limits.MaxTerminalResultBytes,
			MaxBufferedEvents: limits.MaxBufferedEvents, MaxUpdateEventsPerSecond: limits.MaxUpdateEventsPerSecond,
		}, harnessv2.EventExpectationFromMetadata(request.Metadata))
		if err != nil {
			t.Errorf("event encoder: %v", err)
			return
		}
		now := time.Now().UTC()
		identity := func(sequence uint64, at time.Time) harnessv2.EventIdentity {
			return harnessv2.EventIdentity{
				RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID, SupervisorBootID: request.Metadata.Fence.SupervisorBootID,
				RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID, RuntimeSessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
				TaskUID: request.Metadata.TaskUID, TaskAttempt: request.Metadata.TaskAttempt, PromptID: request.Metadata.PromptID,
				Sequence: sequence, RequestDigest: request.Metadata.RequestDigest, Timestamp: at,
			}
		}
		_ = encoder.Encode(harnessv2.Event{
			Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventAccepted, Identity: identity(1, now),
			Accepted: &harnessv2.AcceptedEvent{AcceptedAt: now, Lease: request.Lease, ACPVersion: harnessv2.ACPProfileV1},
		})
		_ = encoder.Encode(harnessv2.Event{
			Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(2, now.Add(time.Millisecond)),
			Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "workspace updated"}},
		})
		_ = encoder.Encode(harnessv2.Event{
			Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventCompleted, Identity: identity(3, now.Add(2*time.Millisecond)),
			Completed: &harnessv2.CompletedEvent{
				StopReason: harnessv2.ACPStopReasonEndTurn,
				Result:     harnessv2.PromptResult{Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: "workspace updated"}}, Model: profile.Model},
			},
		})
		if err := encoder.Close(); err != nil {
			t.Errorf("close encoder: %v", err)
		}
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/workspace-deltas/{deltaID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CreateWorkspaceDeltaRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode workspace delta: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeDispatcherJSON(w, harnessv2.CreateWorkspaceDeltaResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Delta: harnessv2.WorkspaceDeltaDescriptor{
				DeltaID: request.DeltaID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
				SessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration, State: harnessv2.WorkspaceDeltaPrepared,
				Intent: request.Intent, VerifiedBaseline: request.VerifiedBaseline, ManifestDigest: "sha256:" + strings.Repeat("6", 64),
				Artifact: &harnessv2.ArtifactReference{
					ArtifactID: harnessv2.ArtifactID(deltaArtifactID), Digest: deltaDigest,
					SizeBytes: 128, MediaType: artifactcap.MediaTypeWorkspaceDelta,
				},
				EntryCount: 1, ChangedFileCount: 1, NoFollowVerified: true, PublicationSafe: true, FrozenAt: time.Now().UTC(),
			},
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/publication-finalization", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.FinalizeRuntimeSessionPublicationRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode publication finalization: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if onFinalize != nil {
			onFinalize(request)
		}
		now := time.Now().UTC()
		descriptorMu.Lock()
		responseDescriptor := descriptor
		responseDescriptor.State = harnessv2.RuntimeSessionStateFinalizing
		responseDescriptor.LastTransitionAt = now
		descriptor = responseDescriptor
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.FinalizeRuntimeSessionPublicationResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Session: responseDescriptor,
			Finalization: harnessv2.PublicationFinalizationReceipt{
				WorkspaceDeltaID: request.WorkspaceDeltaID, PublicationID: request.PublicationID,
				PublicationGeneration: request.PublicationGeneration, PublicationVersion: request.PublicationVersion,
				TerminalState: request.TerminalState, TerminalReceiptDigest: request.TerminalReceiptDigest, AppliedAt: now,
			},
		})
	})
	mux.HandleFunc("POST /v2/runtime-sessions/{sessionID}/native-session", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CaptureNativeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || nativeOptions.nativeSnapshot == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if nativeOptions.onNativeCapture != nil {
			if err := nativeOptions.onNativeCapture(request); err != nil {
				t.Errorf("native write capture: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		snapshot := *nativeOptions.nativeSnapshot
		snapshot.RuntimeSessionUID = request.Metadata.Fence.RuntimeSessionUID
		snapshot.RuntimeProfileDigest = request.Metadata.Fence.RuntimeProfileDigest
		descriptorMu.Lock()
		descriptor.ProviderSessionID = snapshot.ProviderSessionID
		descriptor.State = harnessv2.RuntimeSessionStatePoisoned
		captured := descriptor
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.CaptureNativeSessionResponse{Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh}, Session: captured, Snapshot: snapshot})
	})
	mux.HandleFunc("DELETE /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.DeleteRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode delete: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if onDelete != nil {
			onDelete(request)
		}
		descriptorMu.Lock()
		descriptor = harnessv2.RuntimeSessionDescriptor{}
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.DeleteRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			State:     harnessv2.RuntimeSessionStateDeleted,
			Tombstone: testDeleteTombstone(request, time.Now().UTC()),
		})
	})
	return httptest.NewServer(mux)
}

func newDispatcherRuntimeServerForPool(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	poolUID string,
	onCreate ...func(harnessv2.CreateRuntimeSessionRequest),
) *httptest.Server {
	t.Helper()
	return newDispatcherRuntimeServerForPoolWithOptions(
		t, profile, digest, poolUID, dispatcherRuntimeServerOptions{}, onCreate...,
	)
}

func newDispatcherRuntimeServerWithTerminalEvents(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	terminalEvents map[harnessv2.PromptID]harnessv2.EventType,
	onCreate ...func(harnessv2.CreateRuntimeSessionRequest),
) *httptest.Server {
	t.Helper()
	return newDispatcherRuntimeServerForPoolWithOptions(
		t, profile, digest, acpDispatcherTestPoolUID,
		dispatcherRuntimeServerOptions{terminalEvents: terminalEvents}, onCreate...,
	)
}

type dispatcherRuntimeServerOptions struct {
	beforeTerminal                   func(harnessv2.StartPromptRequest, harnessv2.Event)
	onCancel                         func(harnessv2.CancelPromptRequest) harnessv2.CancelPromptResponse
	terminalEvents                   map[harnessv2.PromptID]harnessv2.EventType
	disableAgentSessionConfiguration bool
	disablePermissions               bool
	nativePermissionAsk              bool
	toolOutputTokenLimit             bool
	autoCompactTokenLimit            bool
	rejectCreate                     func(request harnessv2.CreateRuntimeSessionRequest) (status int, response *harnessv2.ErrorResponse, resident bool)
	onDelete                         func(harnessv2.DeleteRuntimeSessionRequest)
	deleteFailure                    func() *harnessv2.ErrorResponse
	nativeSnapshot                   *harnessv2.NativeSessionSnapshot
	nativeInstallUnresolved          bool
	onNativeCapture                  func(harnessv2.CaptureNativeSessionRequest) error
	onPrompt                         func(harnessv2.StartPromptRequest)
	workspaceDeltaState              harnessv2.WorkspaceDeltaState
	workspaceDeltaFailure            *harnessv2.ErrorResponse
	onCapabilities                   func()
	supportsPublicationFinalization  bool
}

func newDispatcherRuntimeServerWithOptions(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	options dispatcherRuntimeServerOptions,
	onCreate ...func(harnessv2.CreateRuntimeSessionRequest),
) *httptest.Server {
	t.Helper()
	return newDispatcherRuntimeServerForPoolWithOptions(
		t, profile, digest, acpDispatcherTestPoolUID, options, onCreate...,
	)
}

//nolint:gocyclo // Fake runtime server routes every v2 endpoint the dispatcher tests exercise.
func newDispatcherRuntimeServerForPoolWithOptions(
	t *testing.T,
	profile harnessv2.RuntimeProfile,
	digest harnessv2.ProfileDigest,
	poolUID string,
	options dispatcherRuntimeServerOptions,
	onCreate ...func(harnessv2.CreateRuntimeSessionRequest),
) *httptest.Server {
	t.Helper()
	terminalEvents := options.terminalEvents
	mux := http.NewServeMux()
	limits := harnessv2.DefaultProtocolLimits()
	var descriptorMu sync.Mutex
	var descriptor harnessv2.RuntimeSessionDescriptor
	mux.HandleFunc("GET "+harnessv2.StatusPath, func(w http.ResponseWriter, _ *http.Request) {
		descriptorMu.Lock()
		current := descriptor
		descriptorMu.Unlock()
		response := dispatcherRuntimeStatusResponseForPool(digest, poolUID, current)
		if options.nativeInstallUnresolved && len(response.Sessions) > 0 {
			response.Sessions[0].NativeInstallUnresolved = true
		}
		writeDispatcherJSON(w, response)
	})
	mux.HandleFunc("GET "+harnessv2.CapabilitiesPath, func(w http.ResponseWriter, req *http.Request) {
		var hosted harnessv2.ProviderHostedTools
		if req.Header.Get(harnessv2.ProviderHostedToolsHeader) == "1" {
			hosted = harnessv2.EnumeratedProviderHostedTools()
		}
		if options.onCapabilities != nil {
			options.onCapabilities()
		}
		writeDispatcherJSON(w, harnessv2.CapabilitiesResponse{
			ProviderHostedTools: hosted,
			Protocol:            harnessv2.ProtocolVersion, Transport: "http+ndjson", ACPVersion: harnessv2.ACPProfileV1,
			RuntimeProfileDigest: digest, ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
			AdapterDigests: profile.AdapterDigests, Limits: limits,
			Provider: harnessv2.ProviderCapabilities{
				ProviderKinds: []string{profile.ProviderKind}, Models: []string{profile.Model}, SupportsCancel: true,
				SupportsPermissions: !options.disablePermissions, SupportsTools: true, SupportsNativePermissionAsk: options.nativePermissionAsk, SupportsToolOutputTokenLimit: options.toolOutputTokenLimit, SupportsAutoCompactTokenLimit: options.autoCompactTokenLimit,
			},
			WorkspaceGovernance:               harnessv2.StrictWorkspaceGovernanceCapabilities(),
			SupportsDrain:                     true,
			SupportsNativeSessions:            options.nativeSnapshot != nil,
			SupportsPublicationFinalization:   options.supportsPublicationFinalization,
			SupportsAgentSessionConfiguration: !options.disableAgentSessionConfiguration,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CreateRuntimeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode create: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, inspect := range onCreate {
			if inspect != nil {
				inspect(request)
			}
		}
		now := time.Now().UTC()
		created := harnessv2.RuntimeSessionDescriptor{
			RuntimeSessionID: request.RuntimeSessionID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
			Generation: request.Metadata.Fence.RuntimeSessionGeneration, RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID,
			SupervisorBootID: request.Metadata.Fence.SupervisorBootID, RuntimeProfileDigest: request.Metadata.Fence.RuntimeProfileDigest,
			State: harnessv2.RuntimeSessionStateIdle, ProviderSessionID: "provider-session", WorkspaceBaseline: request.Workspace.Baseline,
			CreatedAt: now, LastTransitionAt: now,
		}
		if request.NativeRestore != nil {
			created.ProviderSessionID = request.NativeRestore.Snapshot.ProviderSessionID
			created.NativeRestoration = &harnessv2.NativeSessionRestoration{DataDigest: request.NativeRestore.Snapshot.DataDigest, ProviderSessionID: created.ProviderSessionID, Loaded: true}
		}
		if options.nativeInstallUnresolved {
			created.State = harnessv2.RuntimeSessionStatePoisoned
			created.NativeRestoration = nil
		}
		if options.rejectCreate != nil {
			if status, response, resident := options.rejectCreate(request); response != nil {
				if resident {
					descriptorMu.Lock()
					descriptor = created
					descriptorMu.Unlock()
				}
				writeDispatcherJSONStatus(w, status, *response)
				return
			}
		}
		descriptorMu.Lock()
		descriptor = created
		descriptorMu.Unlock()
		writeDispatcherJSONStatus(w, http.StatusCreated, harnessv2.CreateRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Session: created,
		})
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.StartPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode prompt: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if options.onPrompt != nil {
			options.onPrompt(request)
		}
		w.Header().Set("Content-Type", harnessv2.NDJSONMediaType)
		encoder, err := harnessv2.NewEventEncoder(w, harnessv2.EventStreamLimits{
			MaxLineBytes: limits.MaxEventLineBytes, MaxTerminalResultBytes: limits.MaxTerminalResultBytes,
			MaxBufferedEvents: limits.MaxBufferedEvents, MaxUpdateEventsPerSecond: limits.MaxUpdateEventsPerSecond,
		}, harnessv2.EventExpectationFromMetadata(request.Metadata))
		if err != nil {
			t.Errorf("event encoder: %v", err)
			return
		}
		now := time.Now().UTC()
		identity := func(seq uint64, at time.Time) harnessv2.EventIdentity {
			return harnessv2.EventIdentity{
				RuntimeInstanceID: request.Metadata.Fence.RuntimeInstanceID, SupervisorBootID: request.Metadata.Fence.SupervisorBootID,
				RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID, RuntimeSessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
				TaskUID: request.Metadata.TaskUID, TaskAttempt: request.Metadata.TaskAttempt, PromptID: request.Metadata.PromptID,
				Sequence: seq, RequestDigest: request.Metadata.RequestDigest, Timestamp: at,
			}
		}
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventAccepted, Identity: identity(1, now), Accepted: &harnessv2.AcceptedEvent{
			AcceptedAt: now, Lease: request.Lease, ACPVersion: harnessv2.ACPProfileV1, LiveUpdates: r.Header.Get(harnessv2.LiveUpdatesHeader) == "1",
		}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(2, now.Add(time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "hello "}}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(3, now.Add(2*time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCall, ToolCall: &harnessv2.ToolCallUpdate{ToolCallID: acpDispatcherToolCallID, Title: acpDispatcherToolTitle, Kind: acpDispatcherToolKind, Status: harnessv2.ToolCallStatusPending}}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(4, now.Add(3*time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCallUpdate, ToolCall: &harnessv2.ToolCallUpdate{ToolCallID: acpDispatcherToolCallID, Title: acpDispatcherToolTitle, Status: harnessv2.ToolCallStatusCompleted, Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: acpDispatcherToolResultPath}}}}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(5, now.Add(4*time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdatePlan, Plan: &harnessv2.PlanUpdate{Entries: []harnessv2.PlanEntry{{Content: "inspect repository", Status: harnessv2.PlanEntryCompleted}, {Content: "verify result", Status: harnessv2.PlanEntryInProgress}}}}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(6, now.Add(5*time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateDiagnostic, Diagnostic: &harnessv2.DiagnosticUpdate{Code: "provider_retry", Message: "provider retry recovered", Retryable: true}}})
		_ = encoder.Encode(harnessv2.Event{Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventUpdate, Identity: identity(7, now.Add(6*time.Millisecond)), Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "from runtime"}}})
		terminalType := harnessv2.EventCompleted
		if selected := terminalEvents[request.Metadata.PromptID]; selected != "" {
			terminalType = selected
		}
		terminal := harnessv2.Event{
			Protocol: harnessv2.ProtocolVersion,
			Type:     terminalType,
			Identity: identity(8, now.Add(7*time.Millisecond)),
		}
		switch terminalType {
		case harnessv2.EventCompleted:
			terminal.Completed = &harnessv2.CompletedEvent{
				StopReason: harnessv2.ACPStopReasonEndTurn,
				Result: harnessv2.PromptResult{
					Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: "from runtime"}},
					Model:   "served-model",
					Usage:   harnessv2.UsageUpdate{InputTokens: 100, OutputTokens: 25, CachedInputTokens: new(uint64(40))},
				},
			}
		case harnessv2.EventCancelled:
			terminal.Cancelled = &harnessv2.CancelledEvent{
				StopReason: harnessv2.ACPStopReasonCancelled,
				Reason:     "cancelled by deterministic test runtime",
			}
		case harnessv2.EventFailed:
			terminal.Failed = &harnessv2.FailedEvent{
				StopReason: harnessv2.ACPStopReasonRefusal,
				Code:       "deterministic_failure",
				Message:    "deterministic test runtime failure",
			}
		case harnessv2.EventOutcomeUnknown:
			terminal.OutcomeUnknown = &harnessv2.OutcomeUnknownEvent{
				Code:              "deterministic_outcome_unknown",
				Message:           "deterministic test runtime could not prove settlement",
				ForcedTermination: true,
			}
		case harnessv2.EventAccepted, harnessv2.EventUpdate, harnessv2.EventPermissionRequested:
			fallthrough
		default:
			t.Errorf("unsupported deterministic terminal event %q", terminalType)
			return
		}
		if options.beforeTerminal != nil {
			w.(http.Flusher).Flush()
			options.beforeTerminal(request, terminal)
		}
		if err := encoder.Encode(terminal); err != nil {
			t.Errorf("encode terminal event: %v", err)
			return
		}
		if err := encoder.Close(); err != nil {
			t.Errorf("close encoder: %v", err)
		}
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/prompts/{promptID}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if options.onCancel == nil {
			http.NotFound(w, r)
			return
		}
		var request harnessv2.CancelPromptRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode cancellation: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeDispatcherJSON(w, options.onCancel(request))
	})
	mux.HandleFunc("PUT /v2/runtime-sessions/{sessionID}/workspace-deltas/{deltaID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CreateWorkspaceDeltaRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode delta: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if options.workspaceDeltaFailure != nil {
			writeDispatcherJSONStatus(w, http.StatusConflict, *options.workspaceDeltaFailure)
			return
		}
		deltaState := harnessv2.WorkspaceDeltaNoChange
		var entryCount uint32
		if options.workspaceDeltaState != "" {
			deltaState = options.workspaceDeltaState
		}
		if deltaState == harnessv2.WorkspaceDeltaReadOnlyModified {
			entryCount = 1
		}
		writeDispatcherJSON(w, harnessv2.CreateWorkspaceDeltaResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Delta: harnessv2.WorkspaceDeltaDescriptor{
				DeltaID: request.DeltaID, RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID,
				SessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration, State: deltaState,
				EntryCount: entryCount, ChangedFileCount: entryCount,
				Intent: request.Intent, VerifiedBaseline: request.VerifiedBaseline, NoFollowVerified: true, PublicationSafe: deltaState != harnessv2.WorkspaceDeltaReadOnlyModified, FrozenAt: time.Now().UTC(),
			},
		})
	})
	mux.HandleFunc("POST /v2/runtime-sessions/{sessionID}/native-session", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.CaptureNativeSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode native capture: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if options.onNativeCapture != nil {
			if err := options.onNativeCapture(request); err != nil {
				status, code, retryable := http.StatusConflict, harnessv2.ErrorCodeAlreadyAccepted, true
				if clientErr, ok := errors.AsType[*harnessv2.ClientError](err); ok {
					status, code, retryable = clientErr.StatusCode, clientErr.Code, clientErr.Retryable
				}
				writeDispatcherJSONStatus(w, status, harnessv2.ErrorResponse{Protocol: harnessv2.ProtocolVersion, Code: code, Message: "native capture rejected by test runtime", Retryable: retryable})
				return
			}
		}
		if options.nativeSnapshot == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		snapshot := *options.nativeSnapshot
		snapshot.RuntimeSessionUID = request.Metadata.Fence.RuntimeSessionUID
		snapshot.RuntimeProfileDigest = request.Metadata.Fence.RuntimeProfileDigest
		descriptorMu.Lock()
		descriptor.ProviderSessionID = snapshot.ProviderSessionID
		descriptor.State = harnessv2.RuntimeSessionStatePoisoned
		captured := descriptor
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.CaptureNativeSessionResponse{Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh}, Session: captured, Snapshot: snapshot})
	})
	mux.HandleFunc("DELETE /v2/runtime-sessions/{sessionID}", func(w http.ResponseWriter, r *http.Request) {
		var request harnessv2.DeleteRuntimeSessionRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		if options.onDelete != nil {
			options.onDelete(request)
		}
		if options.deleteFailure != nil {
			if failure := options.deleteFailure(); failure != nil {
				writeDispatcherJSONStatus(w, http.StatusConflict, *failure)
				return
			}
		}
		descriptorMu.Lock()
		descriptor = harnessv2.RuntimeSessionDescriptor{}
		descriptorMu.Unlock()
		writeDispatcherJSON(w, harnessv2.DeleteRuntimeSessionResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh}, State: harnessv2.RuntimeSessionStateDeleted,
			Tombstone: testDeleteTombstone(request, time.Now().UTC()),
		})
	})
	return httptest.NewServer(mux)
}

func dispatcherRuntimeStatusResponse(
	digest harnessv2.ProfileDigest,
	descriptor harnessv2.RuntimeSessionDescriptor,
) harnessv2.StatusResponse {
	return dispatcherRuntimeStatusResponseForPool(digest, acpDispatcherTestPoolUID, descriptor)
}

func dispatcherRuntimeStatusResponseForPool(
	digest harnessv2.ProfileDigest,
	poolUID string,
	descriptor harnessv2.RuntimeSessionDescriptor,
) harnessv2.StatusResponse {
	response := harnessv2.StatusResponse{
		Protocol: harnessv2.ProtocolVersion,
		Fence: harnessv2.Fence{
			RuntimeInstanceID: "pod-uid.boot-id", SupervisorBootID: "boot-id", ControllerEpoch: 1,
			RuntimePoolUID: harnessv2.RuntimePoolUID(poolUID), RuntimePoolGeneration: 1, RuntimeProfileDigest: digest,
			ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion,
		},
		Lifecycle: harnessv2.SupervisorLifecycleReady,
		Drain:     harnessv2.DrainStatus{AcceptingNewSessions: true},
		Timestamp: time.Now().UTC(),
	}
	if descriptor.RuntimeSessionUID != "" {
		response.Sessions = append(response.Sessions, harnessv2.RuntimeSessionStatus{
			RuntimeSessionID: descriptor.RuntimeSessionID, RuntimeSessionUID: descriptor.RuntimeSessionUID,
			Generation: descriptor.Generation, State: descriptor.State, LastTransitionAt: descriptor.LastTransitionAt, NativeRestoration: descriptor.NativeRestoration,
		})
		response.Pressure.ResidentSessions = 1
	}
	return response
}

func testDeleteTombstone(request harnessv2.DeleteRuntimeSessionRequest, now time.Time) harnessv2.RuntimeSessionTombstone {
	return harnessv2.RuntimeSessionTombstone{
		RuntimeSessionUID: request.Metadata.Fence.RuntimeSessionUID, RuntimeSessionGeneration: request.Metadata.Fence.RuntimeSessionGeneration,
		RuntimeProfileDigest: request.Metadata.Fence.RuntimeProfileDigest, DeletedAt: now,
		Operations: []harnessv2.OperationRecord{{
			OperationID: request.Metadata.OperationID, RequestDigest: request.Metadata.RequestDigest,
			Phase: harnessv2.OperationPhaseDeleted, RecordedAt: now, UpdatedAt: now,
		}},
	}
}

func writeDispatcherJSON(w http.ResponseWriter, value any) {
	writeDispatcherJSONStatus(w, http.StatusOK, value)
}
func writeDispatcherJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func testControlDigestForDispatcher(value string) string {
	digest, _ := acpDomainDigest("dispatcher-test", value)
	return digest
}

func boundPromptAttemptForTest(attempt *store.PromptAttempt) *store.PromptAttempt {
	if attempt == nil {
		return nil
	}
	if attempt.BindingDigest == "" {
		attempt.BindingDigest = testControlDigestForDispatcher("test-v2-binding")
	}
	if attempt.SnapshotDigest == "" {
		attempt.SnapshotDigest = testControlDigestForDispatcher("test-v2-snapshot")
	}
	return attempt
}

func testACPSessionLineageForDispatcher(configDigest string) acpSessionLineageIdentity {
	request := acpSessionTestLeaseRequest(ACPAcquireSessionLeaseRequest{})
	return acpSessionLineageIdentity{
		NamespaceUID: request.NamespaceUID, RuntimeIdentity: request.RuntimeIdentity, ConfigDigest: configDigest,
	}
}

func establishACPSessionLineageForDispatcherTest(
	t *testing.T,
	continuity *ACPSessionContinuity,
	fence store.ControllerEpochFence,
	control *store.SessionControl,
	lineage acpSessionLineageIdentity,
) {
	t.Helper()
	ctx := context.Background()
	lease, err := continuity.AcquireMutationLease(ctx, ACPAcquireSessionLeaseRequest{
		Session: *control, Fence: fence, TaskUID: "lineage-task", Attempt: 1, PromptID: "lineage-prompt",
		PromptRequestDigest: testControlDigestForDispatcher("lineage-prompt"),
		NamespaceUID:        lineage.NamespaceUID, RuntimeIdentity: lineage.RuntimeIdentity, ConfigDigest: lineage.ConfigDigest,
	})
	if err != nil {
		t.Fatalf("establish Session lineage: %v", err)
	}
	if _, err := continuity.ReleaseMutationLease(ctx, ACPReleaseSessionLeaseRequest{Lease: *lease, Fence: fence}); err != nil {
		t.Fatalf("release Session lineage lease: %v", err)
	}
}

func testACPExecuteBindingForDispatcher() *corev1alpha1.AgentExecutionBinding {
	return &corev1alpha1.AgentExecutionBinding{
		SchemaVersion:   1,
		ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2,
		Backend:         corev1alpha1.AgentExecutionBackendRuntimePool,
		BindingDigest:   testControlDigestForDispatcher("test-v2-binding"),
		Snapshot: corev1alpha1.AgentExecutionSnapshotRef{
			Digest: testControlDigestForDispatcher("test-v2-snapshot"),
		},
	}
}

func TestACPDispatcherCapacityBackpressureRunsIdlePoolMaintenance(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	objects := make([]runtime.Object, 0, 4)
	for i := range 3 {
		objects = append(objects, &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("task-%d", i), UID: types.UID(fmt.Sprintf("task-uid-%d", i)), CreationTimestamp: metav1.NewTime(now.Add(time.Duration(i) * time.Second))},
			Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
			Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateQueued, RuntimePoolName: "busy-pool",
			}},
		})
	}
	idlePool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "unrelated-idle-pool",
			Annotations: map[string]string{acpRuntimeLastDemandAnnotation: now.Add(-time.Hour).Format(time.RFC3339Nano)},
		},
		Spec: corev1alpha1.RuntimePoolSpec{DesiredReplicas: 1},
	}
	objects = append(objects, idlePool)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.RuntimePool{}).
		WithRuntimeObjects(objects...).Build()
	epochs := NewControllerEpochManager(nil, "dispatcher-backpressure-test")
	epochs.current = &store.ControllerEpoch{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "dispatcher-backpressure-test"}
	close(epochs.ready)
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Epochs: epochs, IdlePoolTTL: time.Minute,
		active: make(map[types.UID]struct{}), sem: make(chan struct{}, 1),
	}
	dispatcher.sem <- struct{}{}
	if err := dispatcher.dispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	dispatcher.mu.Lock()
	activeCount := len(dispatcher.active)
	dispatcher.mu.Unlock()
	if activeCount != 0 {
		t.Fatalf("backpressured active task count = %d, want 0", activeCount)
	}
	maintained := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(idlePool), maintained); err != nil {
		t.Fatal(err)
	}
	if maintained.Spec.DesiredReplicas != 0 {
		t.Fatalf("unrelated expired idle pool replicas = %d, want 0 under dispatch saturation", maintained.Spec.DesiredReplicas)
	}
}

func TestRuntimePoolHasActiveDemandAllowsIdleWorkspaceSessionScaleDown(t *testing.T) {
	pool := &corev1alpha1.RuntimePool{
		Spec: corev1alpha1.RuntimePoolSpec{
			DesiredReplicas: 1,
			ExecutionWorkspace: &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{
				Provider: corev1alpha1.WorkspaceProviderAgentSandbox,
			},
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Capacity: corev1alpha1.RuntimePoolCapacityStatus{ResidentSessions: 1},
		},
	}

	if runtimePoolHasActiveDemand(pool, 0) {
		t.Fatal("idle workspace-backed resident session blocked authenticated scale-down")
	}

	pool.Spec.ExecutionWorkspace = nil
	if !runtimePoolHasActiveDemand(pool, 0) {
		t.Fatal("plain shared pool ignored its resident session")
	}
}

func TestACPDispatcherRuntimePoolReservationCASAndIdempotentRelease(t *testing.T) {
	ctx := context.Background()
	dispatcher, kubeClient, pool, first, second := newRuntimePoolReservationTestFixture(t)
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1}

	claimed, firstIdentity, err := dispatcher.claimRuntimePoolReservation(ctx, first, pool.Name, fence, 1)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Status.ActiveInstance == nil || firstIdentity.RuntimeInstanceID != claimed.Status.ActiveInstance.RuntimeInstanceID {
		t.Fatalf("reservation was not bound to the exact active instance: %#v", firstIdentity)
	}
	if _, duplicateIdentity, err := dispatcher.claimRuntimePoolReservation(ctx, first, pool.Name, fence, 1); err != nil {
		t.Fatal(err)
	} else if *duplicateIdentity != *firstIdentity {
		t.Fatalf("idempotent claim changed identity: got %#v want %#v", duplicateIdentity, firstIdentity)
	}
	if _, _, err := dispatcher.claimRuntimePoolReservation(ctx, second, pool.Name, fence, 1); !errors.Is(err, errACPRuntimePoolAtCapacity) {
		t.Fatalf("second claim error = %v, want capacity", err)
	}

	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 1 || current.Status.Capacity.ReservedSessions != 1 || current.Status.Capacity.ReservedPrompts != 1 {
		t.Fatalf("unexpected reservation status: %#v", current.Status.Capacity)
	}
	if err := dispatcher.releaseRuntimePoolReservation(ctx, *firstIdentity); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.releaseRuntimePoolReservation(ctx, *firstIdentity); err != nil {
		t.Fatalf("idempotent release failed: %v", err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 0 || current.Status.Capacity.ReservedSessions != 0 || current.Status.Capacity.ReservedPrompts != 0 {
		t.Fatalf("reservation was not released: %#v", current.Status.Capacity)
	}
}

func TestACPDispatcherRuntimePoolConcurrentClaimsAreAtomic(t *testing.T) {
	ctx := context.Background()
	dispatcher, kubeClient, pool, first, second := newRuntimePoolReservationTestFixture(t)
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, task := range []*corev1alpha1.Task{first, second} {
		wg.Add(1)
		go func(task *corev1alpha1.Task) {
			defer wg.Done()
			<-start
			_, _, err := dispatcher.claimRuntimePoolReservation(ctx, task, pool.Name, fence, 1)
			results <- err
		}(task)
	}
	close(start)
	wg.Wait()
	close(results)

	var claimed, atCapacity int
	for err := range results {
		switch {
		case err == nil:
			claimed++
		case errors.Is(err, errACPRuntimePoolAtCapacity):
			atCapacity++
		default:
			t.Fatalf("unexpected claim error: %v", err)
		}
	}
	if claimed != 1 || atCapacity != 1 {
		t.Fatalf("claim results: claimed=%d atCapacity=%d", claimed, atCapacity)
	}
	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 1 {
		t.Fatalf("atomic claim stored %d reservations", len(current.Status.Capacity.Reservations))
	}
}

func TestACPDispatcherSettlesDeletingTaskBeforeRuntimePoolAdmission(t *testing.T) {
	deletingAt := metav1.Now()
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.DeletionTimestamp = &deletingAt
		task.Finalizers = []string{labels.TaskFinalizer}
	}, corev1alpha1.TaskExecutionReason("Cancelled"), "task cancelled before runtime admission", false)
}

func TestACPDispatcherSettlesDeletingTaskBeforeClosedAdmissionAndWorkerCapacity(t *testing.T) {
	deletingAt := metav1.Now()
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.DeletionTimestamp = &deletingAt
		task.Finalizers = []string{labels.TaskFinalizer}
	}, corev1alpha1.TaskExecutionReason("Cancelled"), "task cancelled before runtime admission", true)
}

func TestACPDispatcherSettlesCancelledTaskBeforeRuntimePoolAdmissionWithItsRequest(t *testing.T) {
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.Annotations = map[string]string{labels.AnnotationCancelRequested: "cancelled by alice: wrong repository"}
		task.Status.Phase = corev1alpha1.TaskPhaseCancelled
	}, corev1alpha1.TaskExecutionReason("Cancelled"), "cancelled by alice: wrong repository", false)
}

func TestACPDispatcherSettlesCancelRequestedTaskBeforeRuntimePoolAdmission(t *testing.T) {
	for _, throughDispatch := range []bool{false, true} {
		runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
			task.Annotations = map[string]string{labels.AnnotationCancelRequested: "cancelled by alice: wrong repository"}
		}, corev1alpha1.TaskExecutionReason("Cancelled"), "cancelled by alice: wrong repository", throughDispatch)
	}
}

func TestACPDispatcherSettlesExpiredTaskBeforeRuntimePoolAdmission(t *testing.T) {
	timeout := metav1.Duration{Duration: time.Minute}
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.CreationTimestamp = metav1.NewTime(time.Now().UTC().Add(-2 * time.Minute))
		task.Spec.Timeout = &timeout
	}, corev1alpha1.TaskExecutionReason("TaskTimeout"), "task deadline exceeded before runtime admission", false)
}

func TestACPDispatcherSettlesDefaultExpiredTaskBeforeRuntimePoolAdmission(t *testing.T) {
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.CreationTimestamp = metav1.NewTime(time.Now().UTC().Add(-defaultACPTaskTimeout - time.Minute))
	}, corev1alpha1.TaskExecutionReason("TaskTimeout"), "task deadline exceeded before runtime admission", false)
}

func TestACPDispatcherSettlesExpiredSessionTaskBeforeRuntimePoolAdmission(t *testing.T) {
	timeout := metav1.Duration{Duration: time.Minute}
	runACPDispatcherPreAdmissionSettlementTest(t, func(task *corev1alpha1.Task) {
		task.CreationTimestamp = metav1.NewTime(time.Now().UTC().Add(-2 * time.Minute))
		task.Spec.Timeout = &timeout
		task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "pre-admission-session", Create: true, Append: true}
	}, corev1alpha1.TaskExecutionReason("TaskTimeout"), "task deadline exceeded before runtime admission", false)
}

func runACPDispatcherPreAdmissionSettlementTest(
	t *testing.T,
	mutateTask func(*corev1alpha1.Task),
	wantReason corev1alpha1.TaskExecutionReason,
	wantMessage string,
	throughDispatch bool,
) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := runtimePoolReservationTestTask("pre-admission", "pre-admission-uid", "pool-uid")
	task.Status.AgentExecutionBinding = testACPExecuteBindingForDispatcher()
	mutateTask(task)
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: "pool", UID: types.UID("pool-uid"), Generation: 1},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionDraining,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1},
			Capacity:       corev1alpha1.RuntimePoolCapacityStatus{MaxResidentSessions: 1, MaxRunningPrompts: 1},
		},
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "pre-admission.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := newControlTestStore(t, sqlite.NewStore(db, "pre-admission-test"))
	liveTask := task.DeepCopy()
	liveTask.DeletionTimestamp = nil
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(liveTask, pool.DeepCopy()).Build()
	epochs := NewControllerEpochManager(controlStore, "pre-admission-controller")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	attemptID, err := key.CanonicalID()
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if task.DeletionTimestamp != nil {
		if err := kubeClient.Delete(ctx, liveTask); err != nil {
			cancelEpoch()
			t.Fatal(err)
		}
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, APIReader: kubeClient, Store: controlStore, ResultStore: controlStore, Epochs: epochs}
	if throughDispatch {
		dispatcher.AdmissionGate = NewACPAdmissionGate()
		dispatcher.AdmissionGate.Close("planned drain", time.Now().UTC())
		dispatcher.sem = make(chan struct{}, 1)
		dispatcher.sem <- struct{}{}
		dispatcher.active = make(map[types.UID]struct{})
		if err := dispatcher.dispatchOnce(ctx); err != nil {
			cancelEpoch()
			t.Fatal(err)
		}
	} else {
		reserved, _, err := dispatcher.reserveTask(ctx, task.DeepCopy())
		if err != nil {
			cancelEpoch()
			t.Fatal(err)
		}
		if reserved != nil {
			cancelEpoch()
			t.Fatalf("reserveTask() returned task %#v, want pre-admission settlement", reserved)
		}
	}
	attempt, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionCancelled {
		cancelEpoch()
		t.Fatalf("attempt state = %s, want %s", attempt.ExecutionState, store.PromptExecutionCancelled)
	}
	updated := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), updated); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if updated.Status.Phase != corev1alpha1.TaskPhaseCancelled || updated.Status.Execution == nil ||
		updated.Status.Execution.State != corev1alpha1.TaskExecutionStateCancelled ||
		updated.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeCancelled ||
		updated.Status.Execution.Reason != wantReason || updated.Status.Execution.Message != wantMessage {
		cancelEpoch()
		t.Fatalf("settled task status = %#v, want reason=%s message=%q", updated.Status, wantReason, wantMessage)
	}
	projectionID := standaloneTaskTerminalProjectionID(task, task.Status.Execution.Attempt)
	if _, err := controlStore.GetOutboxProjection(ctx, projectionID); err != nil {
		cancelEpoch()
		t.Fatalf("terminal projection %q: %v", projectionID, err)
	}
	updatedPool := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), updatedPool); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if len(updatedPool.Status.Capacity.Reservations) != 0 {
		cancelEpoch()
		t.Fatalf("pre-admission settlement claimed RuntimePool capacity: %#v", updatedPool.Status.Capacity.Reservations)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestACPDispatcherRuntimePoolReservationReclaimsExpiredAndReplacedInstance(t *testing.T) {
	ctx := context.Background()
	dispatcher, kubeClient, pool, first, _ := newRuntimePoolReservationTestFixture(t)
	now := time.Now().UTC()
	pool.Status.Capacity.Reservations = []corev1alpha1.RuntimePoolCapacityReservationStatus{
		{
			PoolUID: string(pool.UID), TaskUID: "expired", Attempt: 1, ControllerEpoch: 1,
			RuntimeInstanceID: pool.Status.ActiveInstance.RuntimeInstanceID, ResidentSlots: 1, PromptSlots: 1,
			ReservedAt: metav1.NewTime(now.Add(-time.Minute)), ExpiresAt: metav1.NewTime(now.Add(-time.Second)),
		},
		{
			PoolUID: string(pool.UID), TaskUID: "old-instance", Attempt: 1, ControllerEpoch: 1,
			RuntimeInstanceID: "old-pod.old-boot", ResidentSlots: 1, PromptSlots: 1,
			ReservedAt: metav1.NewTime(now.Add(-time.Minute)), ExpiresAt: metav1.NewTime(now.Add(time.Minute)),
		},
	}
	pool.Status.Capacity.ReservedSessions = 2
	pool.Status.Capacity.ReservedPrompts = 2
	if err := kubeClient.Status().Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1}
	if _, _, err := dispatcher.claimRuntimePoolReservation(ctx, first, pool.Name, fence, 1); err != nil {
		t.Fatal(err)
	}
	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 1 || current.Status.Capacity.Reservations[0].TaskUID != string(first.UID) {
		t.Fatalf("stale reservations were not reclaimed: %#v", current.Status.Capacity.Reservations)
	}
}

func TestACPDispatcherPreAcceptanceRateLimitRequeuesWithoutTerminalFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := runtimePoolReservationTestTask("rate-limited", "rate-limited-uid", "pool-uid")
	task.Status.Execution.State = corev1alpha1.TaskExecutionStatePlanned
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: task.Status.Execution.RequestDigest,
		ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	for _, transition := range []struct {
		from, to store.PromptExecutionState
	}{
		{store.PromptExecutionQueued, store.PromptExecutionReserved},
		{store.PromptExecutionReserved, store.PromptExecutionSessionStarting},
		{store.PromptExecutionSessionStarting, store.PromptExecutionPlanned},
	} {
		if err := dispatcher.transitionAttempt(ctx, attemptID, fence, transition.from, transition.to, "test-"+string(transition.to), nil); err != nil {
			t.Fatal(err)
		}
	}
	rateLimited := &harnessv2.ClientError{StatusCode: http.StatusTooManyRequests, Code: harnessv2.ErrorCodeRateLimited, Retryable: true}
	retrying, err := dispatcher.handlePrePromptClientError(ctx, task.DeepCopy(), attemptID, fence, rateLimited)
	if err != nil {
		t.Fatal(err)
	}
	if !retrying {
		t.Fatal("rate-limited RuntimeSession start was not classified as a retry")
	}
	attempt, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionReserved {
		t.Fatalf("rate-limited attempt state = %s, want Reserved", attempt.ExecutionState)
	}
	updated := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Execution == nil || updated.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved || updated.Status.Execution.Reason != corev1alpha1.TaskExecutionReasonWaitingForCapacity || taskExecutionStateTerminal(updated.Status.Execution.State) {
		t.Fatalf("rate-limited task was not nonterminal: %#v", updated.Status.Execution)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestACPDispatcherRejectedExternalPromptAdmissionReleasesTaskForRequeue(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := runtimePoolReservationTestTask("external-rate-limited", "external-rate-limited-uid", "")
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateSubmitting
	task.Status.Execution.RuntimePoolName = ""
	task.Status.Execution.RuntimePoolUID = ""
	task.Status.Execution.AgentRuntimeName = "external-v2"
	task.Status.Execution.AgentRuntimeUID = "external-v2-uid"
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedControlStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	for _, next := range []store.PromptExecutionState{
		store.PromptExecutionReserved,
		store.PromptExecutionSessionStarting,
		store.PromptExecutionPlanned,
		store.PromptExecutionSubmitting,
	} {
		if err := dispatcher.transitionAttempt(ctx, attempt.ID, fence, attempt.ExecutionState, next, "test-"+string(next), nil); err != nil {
			t.Fatal(err)
		}
		attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := controlStore.RecoverPromptAttemptPreSubmission(ctx, store.PromptAttemptPreSubmissionRecovery{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		OperationID: "unsafe-submitting-reset", OperationDigest: testControlDigestForDispatcher("unsafe-submitting-reset"),
		RecoveredAt: time.Now().UTC(),
	}); !errors.Is(err, store.ErrValidation) {
		t.Fatalf("unproven Submitting recovery error = %v, want ErrValidation", err)
	}

	rateLimited := &harnessv2.ClientError{
		Kind: harnessv2.ClientErrorHTTP, StatusCode: http.StatusTooManyRequests,
		Code: harnessv2.ErrorCodeRateLimited, Retryable: true,
	}
	if err := dispatcher.requeueProvenNotAcceptedPromptAdmission(
		ctx, task.DeepCopy(), attempt.ID, fence, rateLimited, nil, false,
	); err != nil {
		t.Fatal(err)
	}
	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionReserved || promptAttemptHasRuntimeOrSessionBinding(attempt) {
		t.Fatalf("requeued external attempt = %#v, want unbound Reserved", attempt)
	}
	updated := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Execution == nil || updated.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved ||
		updated.Status.Execution.Reason != corev1alpha1.TaskExecutionReasonWaitingForCapacity ||
		updated.Status.Execution.AgentRuntimeName != "external-v2" || taskExecutionStateTerminal(updated.Status.Execution.State) {
		t.Fatalf("rate-limited external task was not released for retry: %#v", updated.Status.Execution)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func promptAdmissionWorkspacePool(
	t *testing.T, kubeClient client.Client, pool *corev1alpha1.RuntimePool, workspace bool,
	lifecycle corev1alpha1.RuntimePoolLifecycle, admission corev1alpha1.RuntimePoolAdmissionState, annotations map[string]string,
) *corev1alpha1.RuntimePool {
	t.Helper()
	ctx := context.Background()
	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if workspace {
		current.Spec.ExecutionWorkspace = &corev1alpha1.RuntimePoolExecutionWorkspaceSpec{
			WorkspaceRef: &workspacev1alpha1.ObjectIdentityReference{Name: "workspace", UID: "workspace-uid"},
			Workload:     &corev1alpha1.RuntimePoolWorkspaceWorkloadSpec{},
		}
	}
	current.Annotations = annotations
	if err := kubeClient.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	current.Status.Lifecycle, current.Status.AdmissionState = lifecycle, admission
	if err := kubeClient.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	return current.DeepCopy()
}

func TestPromptAdmissionRejectionRequeuesReplaceableInstances(t *testing.T) {
	evicted := map[string]string{externalRuntimeEvictionAnnotation: "{}"}
	for _, test := range []struct {
		name        string
		external    bool
		workspace   bool
		lifecycle   corev1alpha1.RuntimePoolLifecycle
		admission   corev1alpha1.RuntimePoolAdmissionState
		annotations map[string]string
		want        bool
	}{
		{name: "shared pool serving", lifecycle: corev1alpha1.RuntimePoolLifecycleServing, admission: corev1alpha1.RuntimePoolAdmissionAccepting},
		{name: "shared pool draining", lifecycle: corev1alpha1.RuntimePoolLifecycleDraining, admission: corev1alpha1.RuntimePoolAdmissionClosed},
		{name: "external runtime", external: true, want: true},
		{name: "workspace pool serving and accepting", workspace: true, lifecycle: corev1alpha1.RuntimePoolLifecycleServing, admission: corev1alpha1.RuntimePoolAdmissionAccepting},
		{name: "workspace pool accepting with stale eviction marker", workspace: true, lifecycle: corev1alpha1.RuntimePoolLifecycleServing, admission: corev1alpha1.RuntimePoolAdmissionAccepting, annotations: evicted},
		{name: "workspace pool draining", workspace: true, lifecycle: corev1alpha1.RuntimePoolLifecycleDraining, admission: corev1alpha1.RuntimePoolAdmissionClosed, want: true},
		{name: "workspace pool evicted before lifecycle update", workspace: true, lifecycle: corev1alpha1.RuntimePoolLifecycleServing, admission: corev1alpha1.RuntimePoolAdmissionClosed, annotations: evicted, want: true},
		{name: "workspace pool closed for another reason", workspace: true, lifecycle: corev1alpha1.RuntimePoolLifecycleStarting, admission: corev1alpha1.RuntimePoolAdmissionClosed},
	} {
		t.Run(test.name, func(t *testing.T) {
			dispatcher, kubeClient, pool, _, _ := newRuntimePoolReservationTestFixture(t)
			target := acpDispatchTarget{external: &corev1alpha1.AgentRuntime{}}
			if !test.external {
				target = acpDispatchTarget{pool: promptAdmissionWorkspacePool(t, kubeClient, pool, test.workspace, test.lifecycle, test.admission, test.annotations)}
			}
			if got := dispatcher.promptAdmissionRejectionRequeues(context.Background(), target); got != test.want {
				t.Fatalf("promptAdmissionRejectionRequeues = %t, want %t", got, test.want)
			}
		})
	}
}

func TestWaitForPromptCapacityReleasesRetiringWorkspaceInstance(t *testing.T) {
	for _, test := range []struct {
		name      string
		workspace bool
		admission corev1alpha1.RuntimePoolAdmissionState
		instance  harnessv2.RuntimeInstanceID
		want      error
	}{
		{name: "workspace pool draining", workspace: true, admission: corev1alpha1.RuntimePoolAdmissionClosed, instance: "pod-uid.boot-id", want: errACPPromptAdmissionInstanceRetiring},
		{name: "workspace pool replaced", workspace: true, admission: corev1alpha1.RuntimePoolAdmissionAccepting, instance: "evicted-pod.boot-id", want: errACPPromptAdmissionInstanceRetiring},
		{name: "shared pool draining", admission: corev1alpha1.RuntimePoolAdmissionClosed, instance: "pod-uid.boot-id", want: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			dispatcher, kubeClient, pool, task, _ := newRuntimePoolReservationTestFixture(t)
			dispatcher.RateLimitRetryInterval = 10 * time.Millisecond
			lifecycle := corev1alpha1.RuntimePoolLifecycleDraining
			if test.admission == corev1alpha1.RuntimePoolAdmissionAccepting {
				lifecycle = corev1alpha1.RuntimePoolLifecycleServing
			}
			current := promptAdmissionWorkspacePool(t, kubeClient, pool, test.workspace, lifecycle, test.admission, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			lease, err := dispatcher.waitForPromptCapacityReservation(ctx, task, acpDispatchTarget{pool: current}, store.ControllerEpochFence{Epoch: 1}, test.instance)
			if lease != nil || !errors.Is(err, test.want) {
				t.Fatalf("waitForPromptCapacityReservation = %v, %v; want %v", lease, err, test.want)
			}
		})
	}
}

func TestWaitForPromptCapacityReleasesRetiringWorkspaceInstanceAtCapacity(t *testing.T) {
	evicted := map[string]string{externalRuntimeEvictionAnnotation: "{}"}
	for _, test := range []struct {
		name        string
		admission   corev1alpha1.RuntimePoolAdmissionState
		annotations map[string]string
		want        error
	}{
		{name: "evicted instance at capacity", admission: corev1alpha1.RuntimePoolAdmissionClosed, annotations: evicted, want: errACPPromptAdmissionInstanceRetiring},
		{name: "serving instance at capacity", admission: corev1alpha1.RuntimePoolAdmissionAccepting, want: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			dispatcher, kubeClient, pool, task, _ := newRuntimePoolReservationTestFixture(t)
			dispatcher.RateLimitRetryInterval = 10 * time.Millisecond
			current := promptAdmissionWorkspacePool(t, kubeClient, pool, true, corev1alpha1.RuntimePoolLifecycleServing, test.admission, test.annotations)
			current.Status.Capacity.RunningPrompts = current.Status.Capacity.MaxRunningPrompts
			if err := kubeClient.Status().Update(context.Background(), current); err != nil {
				t.Fatal(err)
			}
			if _, _, err := dispatcher.claimRuntimePoolReservation(context.Background(), task, current.Name, store.ControllerEpochFence{Epoch: 1}, 0); !errors.Is(err, errACPRuntimePoolAtCapacity) {
				t.Fatalf("claim error = %v, want a capacity refusal", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			lease, err := dispatcher.waitForPromptCapacityReservation(ctx, task, acpDispatchTarget{pool: current}, store.ControllerEpochFence{Epoch: 1}, "pod-uid.boot-id")
			if lease != nil || !errors.Is(err, test.want) {
				t.Fatalf("waitForPromptCapacityReservation = %v, %v; want %v", lease, err, test.want)
			}
		})
	}
}

func TestWaitForPromptCapacityDoesNotReuseCapacityOnARetiringInstance(t *testing.T) {
	dispatcher, kubeClient, pool, task, _ := newRuntimePoolReservationTestFixture(t)
	dispatcher.RateLimitRetryInterval = 10 * time.Millisecond
	current := promptAdmissionWorkspacePool(t, kubeClient, pool, true, corev1alpha1.RuntimePoolLifecycleServing,
		corev1alpha1.RuntimePoolAdmissionClosed, map[string]string{externalRuntimeEvictionAnnotation: "{}"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lease, err := dispatcher.waitForPromptCapacityReservation(ctx, task, acpDispatchTarget{pool: current}, store.ControllerEpochFence{Epoch: 1}, "pod-uid.boot-id")
	if lease != nil || !errors.Is(err, errACPPromptAdmissionInstanceRetiring) {
		t.Fatalf("waitForPromptCapacityReservation = %v, %v; want the retiring instance refused", lease, err)
	}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 0 {
		t.Fatalf("reservations = %#v, want the reservation on the retiring instance released", current.Status.Capacity.Reservations)
	}
}

func TestACPDispatcherReservedRetryReportsOnlyBoundedStage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	task := runtimePoolReservationTestTask("session-retry", "session-retry-uid", "pool-uid")
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Task{}).
		WithObjects(task).
		Build()
	dispatcher := &ACPDispatcher{Client: kubeClient}

	if err := dispatcher.requeueReservedTask(
		context.Background(), task.DeepCopy(), acpReservedRetrySessionPreparation,
		errors.New("sensitive provider diagnostic"),
	); err != nil {
		t.Fatal(err)
	}

	updated := &corev1alpha1.Task{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(task), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Execution == nil {
		t.Fatal("reserved retry removed execution status")
	}
	if got, want := updated.Status.Execution.Message, "runtime admission will be retried (stage: session-preparation)"; got != want {
		t.Fatalf("retry message = %q, want %q", got, want)
	}
	if strings.Contains(updated.Status.Execution.Message, "sensitive provider diagnostic") {
		t.Fatalf("retry message exposed the underlying cause: %q", updated.Status.Execution.Message)
	}
}

//nolint:gocyclo // The recovery proof keeps the cross-store state transitions visible in one test.
func (d *ACPDispatcher) reserveTask(ctx context.Context, queued *corev1alpha1.Task) (*corev1alpha1.Task, acpDispatchTarget, error) {
	return d.reserveTaskInScan(ctx, queued, d.monitorDequeueScan(nil, time.Now()))
}

func TestACPDispatchMonitorLookupBudget(t *testing.T) {
	d := &ACPDispatcher{}
	queued := make([]*corev1alpha1.Task, 11)
	for i := range queued {
		name := fmt.Sprintf("monrev-%d", i)
		queued[i] = &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID(name), Labels: map[string]string{labels.LabelCreatedBy: repositoryMonitorTaskCreatedBy},
		}}
	}
	queued[10].Name = "unrelated"
	now := time.Now()
	b := d.monitorDequeueScan(queued, now)
	if b.remaining != 3*time.Second || b.reads != 8 {
		t.Fatalf("unexpected initial budget: %+v", b)
	}
	for i, task := range queued {
		deferred := b.deferTask(d, i, task)
		if deferred != (i == 8 || i == 9) {
			t.Fatalf("unexpected deferral at %d: %v", i, deferred)
		}
		if !deferred && i < 8 {
			d.lookupMonitorHead(t.Context(), task, b)
		}
	}
	next := d.monitorDequeueScan(queued, now.Add(time.Minute))
	if !next.deferTask(d, 0, queued[0]) || next.deferTask(d, 8, queued[8]) {
		t.Fatal("scan did not resume at the first deferred monitor task")
	}
	next.remaining = 0
	if !next.deferTask(d, 9, queued[9]) || next.deferTask(d, 10, queued[10]) {
		t.Fatal("exhausted time budget must only defer monitor tasks")
	}
	recovered := d.monitorDequeueScan(queued[:8], now.Add(time.Minute))
	if recovered.deferTask(d, 0, queued[0]) {
		t.Fatal("deleted cursor task blocked a fresh scan")
	}
}

func TestACPDispatchMonitorPullRequestHeadAtDequeue(t *testing.T) {
	for _, test := range []struct {
		name, mode                             string
		wantRead, wantAdmission, wantCancelled bool
	}{
		{name: "unchanged", wantRead: true, wantAdmission: true},
		{name: "superseded before reservation", mode: "superseded", wantCancelled: true},
		{name: "moved repair head", mode: "repair", wantRead: true, wantCancelled: true},
		{name: "moved review head", mode: "moved", wantRead: true, wantCancelled: true},
		{name: "restart before Task projection", mode: "restart", wantRead: true, wantCancelled: true},
		{name: "wrong owner UID", mode: "owner"},
		{name: "wrong repository", mode: "repo"},
		{name: "lookup failure", mode: "error", wantRead: true},
		{name: "untrustworthy head", mode: "invalid", wantRead: true},
		{name: "unrelated", mode: "unrelated", wantAdmission: true},
		{name: "attempt advanced during read", mode: "advance", wantRead: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testACPMonitorDequeue(t, test.mode, test.wantRead, test.wantAdmission, test.wantCancelled)
		})
	}
}

var errMonitorDequeueProjectionInterrupted = errors.New("interrupted before Task projection")

type monitorDequeueInterruptedStore struct {
	store.DurableControlStore
}

func (monitorDequeueInterruptedStore) EnqueueOutboxProjection(context.Context, *store.OutboxProjection, store.ControllerEpochFence) (*store.OutboxProjection, error) {
	return nil, errMonitorDequeueProjectionInterrupted
}

func testACPMonitorDequeue(t *testing.T, mode string, wantRead, wantAdmission, wantCancelled bool) {
	t.Helper()
	ctx := t.Context()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "monitor-dequeue.db"))
	defer closeStore()
	currentEpoch, err := controlStore.GetControllerEpoch(ctx, fence.Name)
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, fence.HolderID)
	epochs.current = currentEpoch
	close(epochs.ready)
	monitor := repositoryMonitorReviewIngestTestMonitor("dequeue")
	pr := repositoryMonitorPullRequest{Number: 3, HeadSHA: strings.Repeat("a", 40)}
	run := &store.MonitorRun{ID: "dequeue-run"}
	name := repositoryMonitorReviewTaskName(monitor, run, pr)
	switch mode {
	case "repair":
		name = repositoryMonitorRepairTaskName(monitor, pr, &store.CommandEvent{ID: "repair-command"})
	case "unrelated":
		name = "unrelated-task"
	}
	task := repositoryMonitorReviewIngestTestTask(name, monitor.Name, pr.Number, pr.HeadSHA)
	task.UID = "dequeue-task-uid"
	task.Status = runtimePoolReservationTestTask(name, string(task.UID), "").Status
	task.Status.Execution.RuntimePoolName = ""
	task.Annotations[labels.AnnotationMonitorRunID] = run.ID
	task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentRead, Ref: pr.HeadSHA}
	if mode == "repair" {
		task.Annotations[repositoryMonitorIssueAnnotationCommandID] = "repair-command"
		task.Spec.Workspace.Intent = corev1alpha1.WorkspaceIntentWrite
		task.Spec.Workspace.ExpectedRemoteSHA = pr.HeadSHA
		task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "repair", Create: true}
	}
	switch mode {
	case "owner":
		task.OwnerReferences[0].UID = "replaced-monitor"
	case "repo":
		task.Annotations[labels.AnnotationGitHubRepository] = "another/repo"
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(task).WithObjects(task, monitor).Build()
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key:           store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID},
		RequestDigest: task.Status.Execution.RequestDigest,
	}), fence)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	if mode == "restart" {
		dispatcher.Store = monitorDequeueInterruptedStore{controlStore}
	}
	reads := 0
	dispatcher.MonitorPullRequestHead = func(ctx context.Context, owner *corev1alpha1.RepositoryMonitor, number int64) (string, error) {
		reads++
		if owner.UID != monitor.UID || number != pr.Number {
			t.Fatalf("wrong PR lookup: monitor %s, number %d", owner.UID, number)
		}
		switch mode {
		case "error":
			return "", errors.New("GitHub unavailable")
		case "invalid":
			return "unknown", nil
		case "advance":
			if err := dispatcher.transitionAttempt(ctx, attempt.ID, fence, store.PromptExecutionQueued, store.PromptExecutionReserved, "concurrent-reservation", nil); err != nil {
				t.Fatal(err)
			}
			return strings.Repeat("b", 40), nil
		case "moved", "repair", "restart":
			return strings.Repeat("b", 40), nil
		default:
			return pr.HeadSHA, nil
		}
	}
	if keep, err := dispatcher.settleQueuedTaskBeforeAdmission(ctx, task); err != nil || !keep || reads != 0 {
		t.Fatalf("scan eligibility = %t, %v, reads = %d", keep, err, reads)
	}
	if mode == "superseded" {
		task.Annotations[labels.AnnotationCancelRequested] = repositoryMonitorReviewSupersededMessage
		if err := kubeClient.Update(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	reserved, _, err := dispatcher.reserveTask(ctx, task)
	if mode == "restart" {
		if !errors.Is(err, errMonitorDequeueProjectionInterrupted) {
			t.Fatalf("expected interrupted Task projection, got %v", err)
		}
		err = recoverACPMonitorDequeueTestTask(t, controlStore, kubeClient, task)
	}
	assertACPMonitorDequeue(t, dispatcher.Store, kubeClient, task, attempt.ID, reserved, err, reads, wantRead, wantAdmission, wantCancelled)
	if mode == "error" {
		now := time.Now()
		if !dispatcher.monitorDequeueScan(nil, now).deferTask(dispatcher, 0, task) ||
			dispatcher.monitorDequeueScan(nil, now.Add(time.Minute)).deferTask(dispatcher, 0, task) {
			t.Fatal("expected a temporary backoff after failed lookup")
		}
	}
}

func recoverACPMonitorDequeueTestTask(t *testing.T, controlStore store.DurableControlStore, kubeClient client.Client, task *corev1alpha1.Task) error {
	t.Helper()
	ctx := t.Context()
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
		t.Fatal(err)
	}
	if task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		t.Fatal("Task was projected before restart")
	}
	fence := advanceACPSessionTestEpoch(t, controlStore, "restarted-dequeue-controller")
	epoch, err := controlStore.GetControllerEpoch(ctx, fence.Name)
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, fence.HolderID)
	epochs.current = epoch
	close(epochs.ready)
	restarted := &ACPDispatcher{Client: kubeClient, Store: controlStore, Epochs: epochs}
	return restarted.recoverStaleTask(ctx, task, fence)
}

func assertACPMonitorDequeue(t *testing.T, controlStore store.DurableControlStore, kubeClient client.Client, task *corev1alpha1.Task, attemptID string, reserved *corev1alpha1.Task, err error, reads int, wantRead, wantAdmission, wantCancelled bool) {
	t.Helper()
	ctx := t.Context()
	if wantAdmission {
		if err == nil || err.Error() != "queued ACP Task must select exactly one runtime target" {
			t.Fatalf("expected to reach runtime admission, got %v", err)
		}
	} else if err != nil || reserved != nil {
		t.Fatalf("reserveTask = %v, %v", reserved, err)
	}
	if (reads == 1) != wantRead || reads > 1 {
		t.Fatalf("unexpected PR read count: %d", reads)
	}
	got, err := controlStore.GetPromptAttempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(task), task); err != nil {
		t.Fatal(err)
	}
	if wantCancelled {
		reason := acpPullRequestHeadChangedReason
		if task.Annotations[labels.AnnotationCancelRequested] == repositoryMonitorReviewSupersededMessage {
			reason = acpCancelledReason
		}
		if got.ExecutionState != store.PromptExecutionCancelled || got.TerminalReason != reason || !monitorDequeueAttemptUnbound(got) ||
			task.Status.Phase != corev1alpha1.TaskPhaseCancelled || string(task.Status.Execution.Reason) != reason {
			t.Fatalf("task not cancelled before admission: attempt=%+v execution=%+v", got, task.Status.Execution)
		}
	} else if got.ExecutionState == store.PromptExecutionCancelled || task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		t.Fatalf("unexpected cancellation: attempt=%+v execution=%+v", got, task.Status.Execution)
	}
}

func TestACPDispatcherReserveTaskRecoversIncompletePreSubmissionRollback(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1alpha1.AddToScheme, corev1.AddToScheme, coordinationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	task := runtimePoolReservationTestTask("session-rollback", "session-rollback-uid", "pool-uid")
	task.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "session-rollback", Create: true, Append: true}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: task.Namespace, Name: "pool", UID: types.UID("pool-uid"), Generation: 1},
		Spec: corev1alpha1.RuntimePoolSpec{
			DesiredReplicas: 1,
			Capacity: &corev1alpha1.RuntimePoolCapacitySpec{
				MaxResidentSessions: 1,
				MaxRunningPrompts:   1,
			},
		},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle:      corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{
				RuntimeInstanceID: "pod-uid.boot-id",
				ControllerEpoch:   1,
			},
			Capacity: corev1alpha1.RuntimePoolCapacityStatus{
				MaxResidentSessions: 1,
				MaxRunningPrompts:   1,
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(
			&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{},
			&corev1alpha1.ControllerEpoch{}, &corev1alpha1.PromptAttempt{},
		).
		WithObjects(task.DeepCopy(), pool.DeepCopy()).
		Build()
	kubeClient = withControllerEpochLeaseUIDs(t, kubeClient)
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "session-rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	sqliteStore := sealedStore(t, sqlite.NewStore(db, "session-rollback-test"))
	controlStore, err := kubestore.NewComposite(kubeClient, "orka-system", sqliteStore)
	if err != nil {
		t.Fatal(err)
	}
	epochs := NewControllerEpochManager(controlStore, "session-rollback-controller")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if fence.Epoch != pool.Status.ActiveInstance.ControllerEpoch {
		cancelEpoch()
		t.Fatalf("controller epoch = %d, want %d", fence.Epoch, pool.Status.ActiveInstance.ControllerEpoch)
	}

	key := store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: task.Status.Execution.PromptID,
	}
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		Key: key, RequestDigest: task.Status.Execution.RequestDigest,
	}), fence)
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Store: controlStore, Epochs: epochs,
		ReservationTTL: time.Minute,
	}
	if err := dispatcher.transitionAttempt(
		ctx, attempt.ID, fence, store.PromptExecutionQueued, store.PromptExecutionReserved, "reserve-session-rollback", nil,
	); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if err := dispatcher.transitionAttempt(
		ctx, attempt.ID, fence, store.PromptExecutionReserved, store.PromptExecutionSessionStarting,
		"session-starting-session-rollback", &attemptRuntimeBinding{
			RuntimeInstanceID: "pod-uid.boot-id", SessionUID: "session-uid", SessionGeneration: 1,
		},
	); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}

	reserved, target, err := dispatcher.reserveTask(ctx, task.DeepCopy())
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if reserved == nil || target.pool == nil || target.reservation == nil {
		cancelEpoch()
		t.Fatalf("reserveTask() = task %#v, target %#v; want recovered reservation", reserved, target)
	}
	reservedPool := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), reservedPool); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if len(reservedPool.Status.Capacity.Reservations) != 1 ||
		reservedPool.Status.Capacity.Reservations[0].ResidentSlots != 0 ||
		reservedPool.Status.Capacity.Reservations[0].PromptSlots != 1 ||
		reservedPool.Status.Capacity.ReservedSessions != 0 ||
		reservedPool.Status.Capacity.ReservedPrompts != 1 {
		cancelEpoch()
		t.Fatalf("Session-backed reservation = %#v, want prompt-only capacity", reservedPool.Status.Capacity)
	}
	recovered, err := controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	if recovered.ExecutionState != store.PromptExecutionReserved || recovered.SessionUID != "" || recovered.SessionLeaseGeneration != 0 {
		cancelEpoch()
		t.Fatalf("recovered PromptAttempt = %#v, want unbound Reserved", recovered)
	}
	if reserved.Status.Execution == nil || reserved.Status.Execution.State != corev1alpha1.TaskExecutionStateReserved ||
		reserved.Status.Execution.Reason != "" || reserved.Status.Execution.Message != "" {
		cancelEpoch()
		t.Fatalf("recovered Task execution = %#v, want clean Reserved", reserved.Status.Execution)
	}
	if err := dispatcher.releaseRuntimePoolReservation(ctx, *target.reservation); err != nil {
		cancelEpoch()
		t.Fatal(err)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func newRuntimePoolReservationTestFixture(t *testing.T) (*ACPDispatcher, client.Client, *corev1alpha1.RuntimePool, *corev1alpha1.Task, *corev1alpha1.Task) {
	t.Helper()
	const maxResident, maxPrompts int32 = 1, 1
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pool := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: types.UID("pool-uid"), Generation: 1},
		Spec:       corev1alpha1.RuntimePoolSpec{Capacity: &corev1alpha1.RuntimePoolCapacitySpec{MaxResidentSessions: maxResident, MaxRunningPrompts: maxPrompts}},
		Status: corev1alpha1.RuntimePoolStatus{
			Lifecycle: corev1alpha1.RuntimePoolLifecycleServing, AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "pod-uid.boot-id", ControllerEpoch: 1},
			Capacity:       corev1alpha1.RuntimePoolCapacityStatus{MaxResidentSessions: maxResident, MaxRunningPrompts: maxPrompts},
		},
	}
	first := runtimePoolReservationTestTask("first", "first-uid", string(pool.UID))
	second := runtimePoolReservationTestTask("second", "second-uid", string(pool.UID))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.RuntimePool{}).WithObjects(pool).Build()
	return &ACPDispatcher{Client: kubeClient, ReservationTTL: time.Minute}, kubeClient, pool.DeepCopy(), first, second
}

func TestACPDispatcherRuntimePoolReservationResidentUpgradeChecksCapacity(t *testing.T) {
	dispatcher, kubeClient, pool, task, _ := newRuntimePoolReservationTestFixture(t)
	ctx := context.Background()
	current := &corev1alpha1.RuntimePool{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	current.Status.Capacity.ResidentSessions = 1
	if err := kubeClient.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}

	_, identity, err := dispatcher.claimRuntimePoolReservation(
		ctx, task, pool.Name, store.ControllerEpochFence{Epoch: 1}, 0,
	)
	if err != nil {
		t.Fatalf("claim prompt-only reservation: %v", err)
	}
	lease := newACPRuntimePoolReservationLease(dispatcher, identity)
	if err := lease.setSlots(ctx, 1); !errors.Is(err, errACPRuntimePoolAtCapacity) {
		t.Fatalf("resident upgrade error = %v, want RuntimePool capacity", err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 1 ||
		current.Status.Capacity.Reservations[0].ResidentSlots != 0 ||
		current.Status.Capacity.Reservations[0].PromptSlots != 1 ||
		current.Status.Capacity.ReservedSessions != 0 || current.Status.Capacity.ReservedPrompts != 1 {
		t.Fatalf("capacity-denied upgrade mutated reservation: %#v", current.Status.Capacity)
	}

	current.Status.Capacity.ResidentSessions = 0
	if err := kubeClient.Status().Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := lease.setSlots(ctx, 1); err != nil {
		t.Fatalf("upgrade reservation after capacity release: %v", err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.Capacity.Reservations) != 1 ||
		current.Status.Capacity.Reservations[0].ResidentSlots != 1 ||
		current.Status.Capacity.Reservations[0].PromptSlots != 1 ||
		current.Status.Capacity.ReservedSessions != 1 || current.Status.Capacity.ReservedPrompts != 1 {
		t.Fatalf("resident upgrade was not committed atomically: %#v", current.Status.Capacity)
	}
}

func runtimePoolReservationTestTask(name, uid, poolUID string) *corev1alpha1.Task {
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(uid)},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
		Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: "prompt-" + uid + "-1",
			RuntimePoolName: "pool", RuntimePoolUID: poolUID, RequestDigest: testControlDigestForDispatcher(name), ControllerEpoch: 1,
		}},
	}
}

func TestACPDispatcherQuiescesInterruptedSessionPreparation(t *testing.T) {
	for _, openTurn := range []bool{false, true} {
		name := "lease-only"
		if openTurn {
			name = "open-turn"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), name+".db"))
			defer closeStore()
			continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
			taskUID := types.UID("77777777-7777-7777-7777-777777777777")
			promptID := "prompt-" + string(taskUID) + "-1"
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "interrupted-" + name, UID: taskUID},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAgent, Prompt: "deadline during session preparation",
					SessionRef: &corev1alpha1.SessionReference{Name: "interrupted-" + name, Create: true, Append: true},
				},
				Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
					State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
					RequestDigest: testControlDigestForDispatcher("interrupted-" + name), ControllerEpoch: fence.Epoch,
				}},
			}
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
				WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task.DeepCopy()).Build()
			key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
			attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
				ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
				NewState: store.PromptExecutionReserved, OperationID: "reserve-" + name,
				OperationDigest: testControlDigestForDispatcher("reserve-" + name), UpdatedAt: time.Now().UTC(),
			})
			if err != nil {
				t.Fatal(err)
			}
			dispatcher := &ACPDispatcher{
				Client: kubeClient, APIReader: kubeClient, Store: controlStore, Sessions: continuity,
				runtimeSessions: make(map[string]ACPRuntimeSessionBinding),
			}

			var opened *acpTaskSession
			if openTurn {
				opened, err = dispatcher.prepareTaskSession(
					ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-"+name)),
					testControlDigestForDispatcher("mcp-"+name),
					harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
					testACPSessionLineageForDispatcher(""),
					false,
				)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				control, err := continuity.EnsureSession(ctx, ACPEnsureSessionRequest{
					Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionType: "task", Fence: fence, CreatedAt: time.Now().UTC(),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := dispatcher.transitionAttempt(ctx, attempt.ID, fence, store.PromptExecutionReserved, store.PromptExecutionSessionStarting, "session-starting-"+name, &attemptRuntimeBinding{
					RuntimeInstanceID: "runtime-instance", SessionUID: control.SessionUID, SessionGeneration: control.LeaseGeneration + 1,
				}); err != nil {
					t.Fatal(err)
				}
				lineage := testACPSessionLineageForDispatcher(testControlDigestForDispatcher("profile-" + name))
				if _, err := dispatcher.acquireTaskSessionLease(ctx, task, fence, control, lineage); err != nil {
					t.Fatal(err)
				}
			}

			recovered, err := dispatcher.quiesceInterruptedTaskSessionPreparation(ctx, task, attempt.ID, fence)
			if err != nil {
				t.Fatal(err)
			}
			if openTurn {
				if recovered == nil || recovered.Turn == nil || opened == nil || recovered.Turn.Turn.ID != opened.Turn.Turn.ID {
					t.Fatalf("recovered session = %#v, opened = %#v", recovered, opened)
				}
				if err := dispatcher.transitionAttemptToTerminal(ctx, attempt.ID, fence, store.PromptExecutionCancelled, "deadline-"+name); err != nil {
					t.Fatal(err)
				}
				if err := dispatcher.reconcileUnfinalizedTaskSession(ctx, task, fence, recovered, context.DeadlineExceeded); err != nil {
					t.Fatal(err)
				}
				turn, err := controlStore.GetSessionTurn(ctx, recovered.Turn.Turn.ID)
				if err != nil {
					t.Fatal(err)
				}
				if turn.State != store.SessionTurnFinalized {
					t.Fatalf("SessionTurn state = %s, want %s", turn.State, store.SessionTurnFinalized)
				}
			} else {
				if recovered != nil {
					t.Fatalf("lease-only cleanup recovered SessionTurn %#v", recovered)
				}
				attempt, err := controlStore.GetPromptAttempt(ctx, attempt.ID)
				if err != nil {
					t.Fatal(err)
				}
				if attempt.ExecutionState != store.PromptExecutionReserved || attempt.SessionUID != "" || attempt.SessionLeaseGeneration != 0 {
					t.Fatalf("quiesced PromptAttempt = %#v", attempt)
				}
			}
			control, err := controlStore.GetSessionControl(ctx, task.Namespace, task.Spec.SessionRef.Name)
			if err != nil {
				t.Fatal(err)
			}
			if control.Lease != nil {
				t.Fatalf("interrupted preparation leaked mutation lease: %#v", control.Lease)
			}
		})
	}
}

func TestACPDispatcherAbortsLeaseWhenSessionTurnOpenFails(t *testing.T) {
	ctx := context.Background()
	baseStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "open-failure.db"))
	defer closeStore()
	failingStore := &failSessionTurnOpenStore{DurableControlStore: baseStore}
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: failingStore, Transcripts: baseStore, Publications: failingStore, BranchClaims: failingStore,
		Lineages:      baseStore,
		NewSessionUID: func() (string, error) { return "open-failure-session-uid", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	taskUID := types.UID("66666666-6666-6666-6666-666666666666")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "open-failure", UID: taskUID},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "fail open", SessionRef: &corev1alpha1.SessionReference{Name: "open-failure", Create: true, Append: true}},
		Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("open-failure"), ControllerEpoch: fence.Epoch,
		}},
	}
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(baseStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}).WithObjects(task.DeepCopy()).Build()
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	attempt, err := baseStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
	if err != nil {
		t.Fatal(err)
	}
	_, err = baseStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionReserved, OperationID: "reserve-open-failure", OperationDigest: testControlDigestForDispatcher("reserve-open-failure"), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Client: kubeClient, Store: failingStore, Sessions: continuity, runtimeSessions: make(map[string]ACPRuntimeSessionBinding)}
	if _, err := dispatcher.prepareTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-open-failure")),
		testControlDigestForDispatcher("mcp-open-failure"), "runtime", "boot",
		testACPSessionLineageForDispatcher(""),
		false,
	); err == nil {
		t.Fatal("prepareTaskSession unexpectedly succeeded")
	}
	control, err := baseStore.GetSessionControl(ctx, task.Namespace, task.Spec.SessionRef.Name)
	if err != nil {
		t.Fatal(err)
	}
	if control.Lease != nil {
		t.Fatalf("failed SessionTurn open leaked lease: %#v", control.Lease)
	}
	attempt, err = baseStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.ExecutionState != store.PromptExecutionReserved {
		t.Fatalf("attempt state = %s", attempt.ExecutionState)
	}
}

type failSessionTurnOpenStore struct{ store.DurableControlStore }

func (s *failSessionTurnOpenStore) CreateSessionTurn(context.Context, store.CreateSessionTurnRequest) (*store.SessionTurn, error) {
	return nil, store.ValidationErrorf("simulated SessionTurn persistence failure")
}
func (s *failSessionTurnOpenStore) GetSessionTurn(context.Context, string) (*store.SessionTurn, error) {
	return nil, store.ErrNotFound
}

type orderedSessionControlStore struct {
	store.SessionControlStore
	onFinalized func()
}

func (s *orderedSessionControlStore) FinalizeSessionTurn(
	ctx context.Context,
	request store.FinalizeSessionTurnRequest,
) (*store.SessionTurn, error) {
	turn, err := s.SessionControlStore.FinalizeSessionTurn(ctx, request)
	if err == nil && s.onFinalized != nil {
		s.onFinalized()
	}
	return turn, err
}

func TestACPWorkspaceDeltaLimitsFromTaskPolicy(t *testing.T) {
	maxFiles := int32(7)
	task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Workspace: &corev1alpha1.WorkspaceConfig{
		MaxChangedFiles:            &maxFiles,
		AllowedPaths:               []string{"internal/**", "README.md"},
		DenyRepositoryControlPaths: true,
		RejectBinaryFiles:          true,
		RejectSecretLikeContent:    true,
	}}}
	limits := acpWorkspaceDeltaLimits(task)
	if limits.MaxChangedFiles != 7 || !slices.Equal(limits.AllowedPaths, []string{"internal/**", "README.md"}) || !limits.DenyRepositoryControlPaths || !limits.RejectBinaryFiles || !limits.RejectSecretLikeContent {
		t.Fatalf("limits = %#v", limits)
	}
	limits.AllowedPaths[0] = "changed"
	if task.Spec.Workspace.AllowedPaths[0] != "internal/**" {
		t.Fatal("limits alias Task workspace policy")
	}
}

func admitACPGatewayEventForDispatcherTest(
	t *testing.T, controlStore *controlTestStore, namespaceUID, sessionName, eventID, taskName, taskUID, text string,
) *store.GatewayEvent {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	event, created, err := controlStore.AdmitGatewayEvent(ctx, store.GatewayEventAdmission{
		Event: store.GatewayEvent{
			ID: eventID, Namespace: "ns", NamespaceUID: namespaceUID,
			GatewayUID: "gateway-uid", GatewayGeneration: 1, GatewayName: "gateway",
			ExternalEventID: "external-" + eventID, ProtocolVersion: "orka.gateway.v1", EventType: "text",
			AccountID: "account", ContextID: "context", SenderID: "sender", Text: text,
			SessionName: sessionName, TaskName: taskName,
			ReceivedAt: now, NextAttemptAt: now, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
		},
		AppendUserMessage: true,
		PendingLimit:      100,
	})
	if err != nil || !created {
		t.Fatalf("admit gateway event %s: created=%t err=%v", eventID, created, err)
	}
	if _, err := controlStore.ClaimNextGatewayEvent(ctx, "ns", "gateway-transcript-owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := controlStore.MarkGatewayEventTaskCreated(ctx, "ns", eventID, taskName, taskUID, "gateway-transcript-owner", now); err != nil {
		t.Fatal(err)
	}
	return event
}

func projectACPGatewayReplyForDispatcherTest(
	t *testing.T, controlStore *controlTestStore, prior *store.GatewayEvent, sessionName, taskName, reply string,
) {
	t.Helper()
	completedAt := time.Now().UTC()
	deliveryID := prior.ID + "-gateway-delivery"
	if _, created, err := controlStore.ProjectGatewayTerminal(context.Background(), store.GatewayTerminalProjection{
		EventID: prior.ID, CompletedAt: completedAt,
		Message: store.SessionMessage{ID: store.GatewayAssistantMessageID(prior.ID), Role: "assistant", Content: reply},
		Delivery: store.GatewayDelivery{
			ID: deliveryID, IdempotencyID: deliveryID,
			Namespace: prior.Namespace, NamespaceUID: prior.NamespaceUID,
			GatewayUID: prior.GatewayUID, GatewayGeneration: prior.GatewayGeneration, GatewayName: prior.GatewayName,
			EventID: prior.ID, TaskName: taskName, SessionName: sessionName,
			Kind: "final", AccountID: prior.AccountID, ContextID: prior.ContextID, ReplyTarget: prior.ContextID,
			Text: reply, MaxAttempts: 3, NextAttemptAt: completedAt,
			ExpiresAt: completedAt.Add(time.Hour), CreatedAt: completedAt, UpdatedAt: completedAt,
		},
	}); err != nil || !created {
		t.Fatalf("project prior gateway reply: created=%t err=%v", created, err)
	}
}

func TestACPDispatcherGatewaySessionUsesTranscriptBackedPrompt(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "gateway-transcript.db"))
	defer closeStore()
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: controlStore, Transcripts: controlStore, GatewayEvents: controlStore,
		Publications: controlStore, BranchClaims: controlStore, Lineages: controlStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	const (
		sessionName   = "gateway-session"
		gatewayEvent  = "gateway-event"
		gatewayPrompt = "answer the gateway request from the canonical transcript"
	)
	lineage := testACPSessionLineageForDispatcher("")
	throughMessageID := store.GatewayUserMessageID(gatewayEvent)
	prior := admitACPGatewayEventForDispatcherTest(t, controlStore, lineage.NamespaceUID, sessionName,
		"prior", "prior-gateway-task", "prior-gateway-task-uid", "earlier request")
	projectACPGatewayReplyForDispatcherTest(t, controlStore, prior, sessionName, "prior-gateway-task", "earlier response")

	taskUID := types.UID("88888888-8888-8888-8888-888888888888")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "gateway-task", UID: taskUID},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent,
			SessionRef: &corev1alpha1.SessionReference{
				Name: sessionName, Create: false, Append: false,
				MaxMessages:      int32(store.GatewayTranscriptMessageLimit),
				ThroughMessageID: throughMessageID, PromptIncluded: true,
			},
		},
		Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("gateway-transcript"), ControllerEpoch: fence.Epoch,
		}},
	}
	currentEvent := admitACPGatewayEventForDispatcherTest(t, controlStore, lineage.NamespaceUID, sessionName,
		gatewayEvent, task.Name, string(task.UID), gatewayPrompt)
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	controlStore.ensurePromptAttemptOwner(t, key.Namespace, key.TaskUID)
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionReserved, OperationID: "reserve-gateway-transcript",
		OperationDigest: testControlDigestForDispatcher("reserve-gateway-transcript"), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity, runtimeSessions: make(map[string]ACPRuntimeSessionBinding)}
	session, err := dispatcher.prepareTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-gateway-transcript")),
		testControlDigestForDispatcher("mcp-gateway-transcript"),
		harnessv2.RuntimeInstanceID("runtime-instance"), harnessv2.SupervisorBootID("boot-id"),
		lineage,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil || session.Turn == nil || session.Bootstrap == nil {
		t.Fatalf("gateway session preparation = %#v", session)
	}
	if !session.Turn.SkipTranscriptAppend {
		t.Fatalf("gateway transcript append policy = %#v", session.Turn)
	}
	if session.UserPrompt != gatewayPrompt || session.Turn.Turn.UserPrompt != gatewayPrompt {
		t.Fatalf("gateway prompt binding = %#v, turn=%#v", session, session.Turn.Turn)
	}
	if len(session.Bootstrap.Messages) != 2 || strings.Contains(string(session.Bootstrap.Artifact), gatewayPrompt) {
		t.Fatalf("gateway bootstrap duplicated the current prompt: %#v", session.Bootstrap.Messages)
	}
	recovered, err := dispatcher.recoveredTaskSession(ctx, task, mustPromptAttemptForDispatcherTest(t, controlStore, attempt.ID))
	if err != nil {
		t.Fatal(err)
	}
	if recovered == nil || recovered.UserPrompt != gatewayPrompt || recovered.Bootstrap == nil ||
		strings.Contains(string(recovered.Bootstrap.Artifact), gatewayPrompt) {
		t.Fatalf("recovered gateway session = %#v", recovered)
	}
	content := acpPromptInputContent(bootstrapPromptText(session.Bootstrap), session.UserPrompt)
	if len(content) != 2 || !strings.Contains(content[0].Text, "earlier response") || content[1].Text != gatewayPrompt {
		t.Fatalf("gateway provider input = %#v, want history then exact current prompt", content)
	}

	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []store.PromptExecutionState{
		store.PromptExecutionPlanned, store.PromptExecutionSubmitting, store.PromptExecutionAccepted,
		store.PromptExecutionRunning, store.PromptExecutionSettling, store.PromptExecutionSucceeded,
	} {
		operationID := "gateway-execution-" + string(state)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: state, OperationID: operationID, OperationDigest: testControlDigestForDispatcher(operationID),
			UpdatedAt: attempt.UpdatedAt.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("transition gateway attempt to %s: %v", state, err)
		}
	}
	if _, err := continuity.FinalizeAssistantResult(ctx, ACPFinalizeAssistantRequest{
		SessionTurn: *session.Turn, Fence: fence, AssistantResult: "gateway response",
		Projection: acpSessionProjectionForTest("gateway-final", "Succeeded"), FinalizedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	transcript, err := controlStore.LoadTranscript(ctx, task.Namespace, sessionName, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 3 || transcript[2].ID != throughMessageID {
		t.Fatalf("gateway ACP finalization duplicated transcript entries: %#v", transcript)
	}

	t.Run("verify ownership on every follow-up", func(t *testing.T) {
		projectACPGatewayReplyForDispatcherTest(t, controlStore, currentEvent, sessionName, task.Name, "gateway response")
		next := task.DeepCopy()
		next.Name = "follow-up"
		next.UID = "77777777-7777-7777-7777-777777777777"
		next.Status = corev1alpha1.TaskStatus{}
		next.Spec.SessionRef.ThroughMessageID = store.GatewayUserMessageID("follow-up-event")
		admitACPGatewayEventForDispatcherTest(t, controlStore, lineage.NamespaceUID, sessionName,
			"follow-up-event", next.Name, string(next.UID), "follow-up question")
		plan := func(candidate *corev1alpha1.Task) (*acpTaskSessionPreparation, error) {
			return dispatcher.planTaskSession(ctx, candidate, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-gateway-transcript")),
				testControlDigestForDispatcher("mcp-gateway-transcript"), "runtime-instance", "boot-id", "")
		}
		other := next.DeepCopy()
		other.UID = "66666666-6666-6666-6666-666666666666"
		_, err := plan(other)
		require.ErrorIs(t, err, errSessionOwnedByGateway)
		modified := next.DeepCopy()
		modified.Spec.SessionRef.Append = true
		_, err = plan(modified)
		require.ErrorIs(t, err, errSessionOwnedByGateway)
		planned, err := plan(next)
		require.NoError(t, err)
		require.Equal(t, "follow-up question", planned.userPrompt)
	})
}

func TestACPDispatcherGatewayCreateFalseDoesNotCreateMissingTranscript(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "gateway-missing.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "gateway-missing", UID: types.UID("99999999-9999-9999-9999-999999999999")},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent,
			SessionRef: &corev1alpha1.SessionReference{
				Name: "missing-gateway-session", Create: false, Append: false,
				MaxMessages:      int32(store.GatewayTranscriptMessageLimit),
				ThroughMessageID: store.GatewayUserMessageID("missing-event"), PromptIncluded: true,
			},
		},
	}
	events, _, closeEvents := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "gateway-events.db"))
	defer closeEvents()
	continuity.gatewayEvents = events
	admitACPGatewayEventForDispatcherTest(t, events, "namespace-uid", task.Spec.SessionRef.Name,
		"missing-event", task.Name, string(task.UID), "question")
	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity}
	_, err := dispatcher.planTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-gateway-missing")),
		testControlDigestForDispatcher("mcp-gateway-missing"), "runtime", "boot", "",
	)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing gateway transcript error = %v, want ErrNotFound", err)
	}
	if _, err := controlStore.GetSession(ctx, task.Namespace, task.Spec.SessionRef.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing gateway transcript was created: %v", err)
	}
	if _, err := controlStore.GetSessionControl(ctx, task.Namespace, task.Spec.SessionRef.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing gateway SessionControl was created: %v", err)
	}
}

func TestACPDispatcherRejectsFrozenWorkspaceSessionUIDMismatch(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "workspace-session-uid.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	control := ensureACPSessionForTest(t, continuity, fence, "review-loop")
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: control.Namespace, Name: "workspace-session-uid", UID: types.UID("88888888-8888-8888-8888-888888888888")},
		Spec: corev1alpha1.TaskSpec{
			Type:       corev1alpha1.TaskTypeAgent,
			Prompt:     "continue",
			SessionRef: &corev1alpha1.SessionReference{Name: control.SessionName, Append: true},
		},
	}
	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity}
	_, err := dispatcher.planTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-workspace-session-uid")),
		testControlDigestForDispatcher("mcp-workspace-session-uid"), "runtime", "boot", "different-session-incarnation",
	)
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "immutable UID") {
		t.Fatalf("Session UID mismatch error = %v, want immutable-identity conflict", err)
	}
}

func mustPromptAttemptForDispatcherTest(t *testing.T, storeValue store.PromptAttemptStore, id string) *store.PromptAttempt {
	t.Helper()
	attempt, err := storeValue.GetPromptAttempt(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return attempt
}

func TestACPDispatcherHonorsMaxMessagesWithoutThroughMessageID(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "max-messages.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	control := ensureACPSessionForTest(t, continuity, fence, "max-messages")
	if err := controlStore.AppendMessages(ctx, control.Namespace, control.SessionName, []store.SessionMessage{
		{Role: "user", Content: "oldest", Timestamp: time.Now().UTC()},
		{Role: "assistant", Content: "middle", Timestamp: time.Now().UTC()},
		{Role: "user", Content: "newest", Timestamp: time.Now().UTC()},
	}); err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: control.Namespace},
		Spec: corev1alpha1.TaskSpec{
			Prompt: "continue",
			SessionRef: &corev1alpha1.SessionReference{
				Name: control.SessionName, Append: true, MaxMessages: 1,
			},
		},
	}
	bootstrap, userPrompt, err := (&ACPDispatcher{Sessions: continuity}).resolveTaskSessionBootstrap(ctx, task, control)
	if err != nil {
		t.Fatal(err)
	}
	if userPrompt != task.Spec.Prompt {
		t.Fatalf("user prompt = %q, want %q", userPrompt, task.Spec.Prompt)
	}
	if bootstrap == nil || len(bootstrap.Messages) != 1 || bootstrap.Messages[0].Content != "newest" {
		t.Fatalf("bounded bootstrap = %#v, want only newest message", bootstrap)
	}
}

func TestACPDispatcherPromptIncludedSessionAppendsAssistantOnly(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "prompt-included-append.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	control := ensureACPSessionForTest(t, continuity, fence, "prompt-included-append")
	establishACPSessionLineageForDispatcherTest(t, continuity, fence, control, testACPSessionLineageForDispatcher(
		testControlDigestForDispatcher("profile-prompt-included-append"),
	))
	const (
		throughMessageID = "canonical-user"
		currentPrompt    = "canonical transcript prompt"
		assistantResult  = "assistant result"
	)
	if err := controlStore.AppendMessages(ctx, control.Namespace, control.SessionName, []store.SessionMessage{
		{ID: "earlier-assistant", Role: "assistant", Content: "earlier response", Timestamp: time.Now().UTC()},
		{ID: throughMessageID, Role: "user", Content: currentPrompt, Timestamp: time.Now().UTC()},
	}); err != nil {
		t.Fatal(err)
	}

	taskUID := types.UID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	promptID := "prompt-" + string(taskUID) + "-1"
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: control.Namespace, Name: "prompt-included-append", UID: taskUID},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent,
			SessionRef: &corev1alpha1.SessionReference{
				Name: control.SessionName, Create: false, Append: true, MaxMessages: 50,
				ThroughMessageID: throughMessageID, PromptIncluded: true,
			},
		},
		Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
			RequestDigest: testControlDigestForDispatcher("prompt-included-append"), ControllerEpoch: fence.Epoch,
		}},
	}
	key := store.PromptAttemptKey{Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: promptID}
	controlStore.ensurePromptAttemptOwner(t, key.Namespace, key.TaskUID)
	attempt, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{Key: key, RequestDigest: task.Status.Execution.RequestDigest}), fence)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
		ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
		NewState: store.PromptExecutionReserved, OperationID: "reserve-prompt-included-append",
		OperationDigest: testControlDigestForDispatcher("reserve-prompt-included-append"), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}

	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity, runtimeSessions: make(map[string]ACPRuntimeSessionBinding)}
	session, err := dispatcher.prepareTaskSession(
		ctx, task, fence, harnessv2.ProfileDigest(testControlDigestForDispatcher("profile-prompt-included-append")),
		testControlDigestForDispatcher("mcp-prompt-included-append"), "runtime", "boot",
		testACPSessionLineageForDispatcher(""),
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil || session.Turn == nil || session.Bootstrap == nil {
		t.Fatalf("prompt-included session preparation = %#v", session)
	}
	if session.Turn.SkipTranscriptAppend || !session.Turn.SkipUserPromptAppend {
		t.Fatalf("prompt-included append policy = %#v", session.Turn)
	}
	if session.UserPrompt != currentPrompt || session.Turn.Turn.UserPrompt != currentPrompt {
		t.Fatalf("prompt binding = %#v, turn=%#v", session, session.Turn.Turn)
	}
	if len(session.Bootstrap.Messages) != 1 || session.Bootstrap.Messages[0].Content != "earlier response" {
		t.Fatalf("prompt-included bootstrap = %#v", session.Bootstrap.Messages)
	}
	recovered, err := dispatcher.recoveredTaskSession(ctx, task, mustPromptAttemptForDispatcherTest(t, controlStore, attempt.ID))
	if err != nil {
		t.Fatal(err)
	}
	if recovered == nil || recovered.Turn == nil || recovered.Turn.SkipTranscriptAppend || !recovered.Turn.SkipUserPromptAppend {
		t.Fatalf("recovered prompt-included append policy = %#v", recovered)
	}

	attempt, err = controlStore.GetPromptAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []store.PromptExecutionState{
		store.PromptExecutionPlanned, store.PromptExecutionSubmitting, store.PromptExecutionAccepted,
		store.PromptExecutionRunning, store.PromptExecutionSettling, store.PromptExecutionSucceeded,
	} {
		operationID := "prompt-included-append-" + string(state)
		attempt, err = controlStore.TransitionPromptAttemptExecution(ctx, store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: state, OperationID: operationID, OperationDigest: testControlDigestForDispatcher(operationID),
			UpdatedAt: attempt.UpdatedAt.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("transition prompt-included attempt to %s: %v", state, err)
		}
	}
	if _, err := continuity.FinalizeAssistantResult(ctx, ACPFinalizeAssistantRequest{
		SessionTurn: *session.Turn, Fence: fence, AssistantResult: assistantResult,
		Projection: acpSessionProjectionForTest("prompt-included-final", "Succeeded"), FinalizedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	transcript, err := controlStore.LoadTranscript(ctx, task.Namespace, control.SessionName, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 3 || transcript[0].Content != "earlier response" || transcript[1].ID != throughMessageID ||
		transcript[2].Role != "assistant" || transcript[2].Content != assistantResult {
		t.Fatalf("prompt-included final transcript = %#v, want existing messages plus assistant only", transcript)
	}
}

func TestRecoveredTaskSessionPreservesLegacyNonAppendTurnPolicy(t *testing.T) {
	ctx := context.Background()
	controlStore, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "legacy-non-append.db"))
	defer closeStore()
	continuity := newACPSessionTestContinuity(t, controlStore, ACPBootstrapLimits{})
	control := ensureACPSessionForTest(t, continuity, fence, "legacy-non-append")
	const (
		taskUID    = "legacy-non-append-task"
		promptID   = "legacy-non-append-prompt"
		userPrompt = "legacy prompt"
	)
	turn, attempt := openACPSessionTurnForTest(
		t, continuity, controlStore, fence, control, taskUID, promptID, userPrompt,
	)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: control.Namespace, Name: "legacy-non-append", UID: types.UID(taskUID)},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: userPrompt,
			SessionRef: &corev1alpha1.SessionReference{Name: control.SessionName, Create: false, Append: false},
		},
		Status: corev1alpha1.TaskStatus{Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateReserved, Attempt: 1, PromptID: promptID,
			RequestDigest: attempt.RequestDigest, ControllerEpoch: fence.Epoch,
		}},
	}
	dispatcher := &ACPDispatcher{Store: controlStore, Sessions: continuity}
	recovered, err := dispatcher.recoveredTaskSession(ctx, task, attempt)
	if err != nil {
		t.Fatal(err)
	}
	if recovered == nil || recovered.Turn == nil || recovered.Turn.Turn.ID != turn.Turn.ID {
		t.Fatalf("recovered legacy session = %#v", recovered)
	}
	if recovered.Turn.SkipTranscriptAppend {
		t.Fatal("legacy non-append turn was migrated to transcript suppression instead of preserving its durable digest")
	}
}

func TestPromptLeaseRenewalRetryable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "cancelled", err: context.Canceled, want: false},
		{name: "transport", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorTransport}, want: true},
		{name: "protocol", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorProtocol, StatusCode: 502}, want: true},
		{name: "http 503 retryable", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: 503, Retryable: true}, want: true},
		{name: "http 500", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: 500}, want: true},
		{name: "http 410 settled", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: 410, Code: harnessv2.ErrorCodeSettled}, want: false},
		{name: "http 409 digest conflict", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorHTTP, StatusCode: 409, Code: harnessv2.ErrorCodeDigestConflict}, want: false},
		{name: "validation", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorValidation}, want: false},
		{name: "retryable validation with zero write", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorValidation, Retryable: true, WriteEvidence: harnessv2.RequestWriteEvidence{State: harnessv2.RequestWriteZeroBytes}}, want: true},
		{name: "retryable validation with unknown write", err: &harnessv2.ClientError{Kind: harnessv2.ClientErrorValidation, Retryable: true}, want: false},
		{name: "plain error", err: errors.New("boom"), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := promptLeaseRenewalRetryable(tc.err); got != tc.want {
				t.Fatalf("promptLeaseRenewalRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestFrozenMCPPermissionDecisionAllowsGrantedToolsOnce(t *testing.T) {
	t.Parallel()
	providerNativePolicy := harnessv2.MCPToolPolicy{
		AllowedToolNames: []string{providerNativeToolRead},
		Tools: []harnessv2.MCPToolDescriptor{{
			Name: providerNativeToolRead, Source: harnessv2.MCPToolSourceProviderNative,
			Effect: harnessv2.MCPToolEffectReadOnly,
		}},
	}
	brokeredPolicy := harnessv2.MCPToolPolicy{
		AllowedToolNames: []string{"lookup"},
		Tools: []harnessv2.MCPToolDescriptor{{
			Name: "lookup", Source: harnessv2.MCPToolSourceBrokeredBuiltin,
			Effect: harnessv2.MCPToolEffectReadOnly,
		}},
	}
	options := []harnessv2.PermissionOption{
		{OptionID: "allow-always", Kind: harnessv2.PermissionOptionAllowAlways},
		{OptionID: "allow-once", Kind: harnessv2.PermissionOptionAllowOnce},
		{OptionID: "reject-once", Kind: harnessv2.PermissionOptionRejectOnce},
	}
	tests := []struct {
		name       string
		policy     harnessv2.MCPToolPolicy
		approval   harnessv2.MCPApprovalPolicy
		permission *harnessv2.PermissionRequestedEvent
		want       harnessv2.PermissionDecision
	}{
		{
			name:   "allowed provider-native tool",
			policy: providerNativePolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolRead, Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "allow-once"},
		},
		{
			name:   "provider-native tool without one-shot allow",
			policy: providerNativePolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolRead,
				Options: []harnessv2.PermissionOption{
					{OptionID: "allow-always", Kind: harnessv2.PermissionOptionAllowAlways},
					{OptionID: "reject-once", Kind: harnessv2.PermissionOptionRejectOnce},
				},
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "brokered tool",
			policy: brokeredPolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: "lookup", Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "allow-once"},
		},
		{
			name:     "brokered tool requiring Orka approval",
			policy:   brokeredPolicy,
			approval: harnessv2.MCPApprovalPolicy{RequiredTools: []string{"lookup"}},
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: "lookup", Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "allow-once"},
		},
		{
			name:     "provider-native tool cannot borrow brokered approval",
			policy:   providerNativePolicy,
			approval: harnessv2.MCPApprovalPolicy{RequiredTools: []string{providerNativeToolRead}},
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolRead, Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "implicit native write grant",
			policy: harnessv2.MCPToolPolicy{AllowBash: true},
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolWrite, Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "allow-once"},
		},
		{
			name:   "explicit native deny all",
			policy: harnessv2.MCPToolPolicy{AllowedToolNames: []string{}, AllowBash: true},
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolWrite, Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "implicit native grant does not grant brokered tools",
			policy: harnessv2.MCPToolPolicy{AllowBash: true},
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: "lookup", Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "tool outside frozen policy",
			policy: providerNativePolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolWrite, Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "missing tool identity",
			policy: providerNativePolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				Options: options,
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionSelected, OptionID: "reject-once"},
		},
		{
			name:   "unsafe options only",
			policy: providerNativePolicy,
			permission: &harnessv2.PermissionRequestedEvent{
				ToolName: providerNativeToolRead,
				Options:  []harnessv2.PermissionOption{{OptionID: "allow-always", Kind: harnessv2.PermissionOptionAllowAlways}},
			},
			want: harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionCancelled},
		},
		{
			name:   "missing permission",
			policy: providerNativePolicy,
			want:   harnessv2.PermissionDecision{Outcome: harnessv2.PermissionDecisionCancelled},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			configuration := harnessv2.MCPPolicyConfiguration{ToolPolicy: test.policy, ApprovalPolicy: test.approval}
			if got := frozenMCPPermissionDecision(configuration, "claude", test.permission); got != test.want {
				t.Fatalf("frozenMCPPermissionDecision() = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestPromptLeaseRenewalDelayUsesEarlierAuthorityWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name                 string
		leaseExpiresAfter    time.Duration
		authorizationExpires time.Duration
		want                 time.Duration
	}{
		{name: "lease midpoint", leaseExpiresAfter: 40 * time.Second, authorizationExpires: 60 * time.Second, want: 20 * time.Second},
		{name: "authorization midpoint", leaseExpiresAfter: 180 * time.Second, authorizationExpires: 60 * time.Second, want: 30 * time.Second},
		{name: "expired authorization renews immediately", leaseExpiresAfter: 180 * time.Second, authorizationExpires: 0, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := promptLeaseRenewalDelay(
				now,
				now.Add(test.leaseExpiresAfter),
				now.Add(test.authorizationExpires),
			)
			if got != test.want {
				t.Fatalf("promptLeaseRenewalDelay() = %s, want %s", got, test.want)
			}
		})
	}
}

func TestRenewPromptLeaseLoopRetriesTransientFailures(t *testing.T) {
	var calls atomic.Int32
	var digestsMu sync.Mutex
	var digests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var request harnessv2.RenewPromptLeaseRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode renew: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		digestsMu.Lock()
		digests = append(digests, string(request.Metadata.OperationID)+"|"+string(request.Metadata.RequestDigest))
		digestsMu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html>bad gateway</html>")
			return
		}
		writeDispatcherJSONStatus(w, http.StatusOK, harnessv2.PromptLeaseResponse{
			Protocol: harnessv2.ProtocolVersion, Classification: harnessv2.Classification{Class: harnessv2.RequestClassificationFresh},
			Lease: request.Lease,
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL, harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "renew", UID: types.UID("99999999-9999-9999-9999-999999999999")},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt-renew"}},
	}
	fence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1, RuntimeProfileDigest: harnessv2.ProfileDigest(testControlDigestForDispatcher("renew-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion, RuntimeSessionUID: "session-renew", RuntimeSessionGeneration: 1,
	}
	now := time.Now().UTC()
	lease := harnessv2.PromptLease{Generation: 1, IssuedAt: now, ExpiresAt: now.Add(12 * time.Second)}
	descriptor := harnessv2.MCPToolDescriptor{
		Name: acpMCPTestToolName, Description: "renew test tool", InputSchema: json.RawMessage(`{"type":"object"}`),
		Source: harnessv2.MCPToolSourceBrokeredBuiltin, Effect: harnessv2.MCPToolEffectReadOnly,
	}
	descriptorDigest, err := harnessv2.CanonicalMCPToolDescriptorDigest([]harnessv2.MCPToolDescriptor{descriptor})
	if err != nil {
		t.Fatal(err)
	}
	toolPolicy := harnessv2.MCPToolPolicy{
		AllowedToolNames: []string{acpMCPTestToolName}, Tools: []harnessv2.MCPToolDescriptor{descriptor}, DescriptorDigest: descriptorDigest,
	}
	approvalPolicy := harnessv2.MCPApprovalPolicy{}
	toolDigest, _ := harnessv2.CanonicalRuntimeToolPolicyDigest(toolPolicy.AllowedToolNames, toolPolicy.DisallowedToolNames, toolPolicy.AllowBash)
	approvalDigest, _ := harnessv2.CanonicalMCPApprovalPolicyDigest(approvalPolicy)
	mcpDigest, _ := harnessv2.CanonicalMCPConfigurationDigest(toolPolicy.AllowedToolNames)
	authorization := harnessv2.PromptMCPAuthorization{
		RuntimeSessionUID: fence.RuntimeSessionUID, SessionGeneration: fence.RuntimeSessionGeneration,
		TaskUID: harnessv2.TaskUID(task.UID), TaskAttempt: 1, PromptID: "prompt-renew",
		LeaseGeneration: lease.Generation, ToolPolicyDigest: toolDigest, ApprovalPolicyDigest: approvalDigest,
		MCPConfigurationDigest: mcpDigest, ToolPolicy: toolPolicy, ApprovalPolicy: approvalPolicy, ExpiresAt: lease.ExpiresAt,
	}
	authorization.ExpiresAt = now
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admitted := make(chan struct{})
	cancelled := make(chan struct{}, 1)
	cancelRuntime := func() {
		select {
		case cancelled <- struct{}{}:
		default:
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&ACPDispatcher{}).renewPromptLeaseLoop(
			ctx, admitted, cancelRuntime, runtimeClient, "runtime-session-renew-g1", task, fence, lease, authorization,
			harnessv2.DefaultProtocolLimits(), nil,
		)
	}()
	select {
	case <-done:
		t.Fatal("renewal loop exited before prompt admission")
	case <-cancelled:
		t.Fatal("renewal loop cancelled the prompt before admission")
	case <-time.After(250 * time.Millisecond):
	}
	if calls.Load() != 0 {
		t.Fatalf("renewal calls before prompt admission = %d, want 0", calls.Load())
	}
	close(admitted)
	deadline := time.After(20 * time.Second)
	for calls.Load() < 2 {
		select {
		case <-cancelled:
			t.Fatal("runtime context was cancelled after a transient renewal failure while the lease was still valid")
		case <-deadline:
			t.Fatalf("renewal was not retried in time (calls=%d)", calls.Load())
		case <-time.After(100 * time.Millisecond):
		}
	}
	select {
	case <-cancelled:
		t.Fatal("runtime context was cancelled although the retried renewal succeeded")
	case <-time.After(500 * time.Millisecond):
	}
	cancel()
	<-done
	digestsMu.Lock()
	defer digestsMu.Unlock()
	if len(digests) < 2 || digests[0] != digests[1] {
		t.Fatalf("retried renewal was not an identical replay of the sealed mutation: %v", digests)
	}
}

func TestRenewPromptLeaseLoopStopsWithoutCancelWhenPromptSettled(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeDispatcherJSONStatus(w, http.StatusGone, harnessv2.ErrorResponse{
			Protocol: harnessv2.ProtocolVersion, Code: harnessv2.ErrorCodeSettled, Message: "prompt is no longer active",
		})
	}))
	defer server.Close()
	runtimeClient, err := harnessv2.NewClient(
		server.URL, harnessv2.WithControllerBearerToken(strings.Repeat("t", 32)),
		harnessv2.WithOperationCapabilitySecret([]byte(strings.Repeat("s", 32))),
	)
	if err != nil {
		t.Fatal(err)
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "renew-settled", UID: types.UID("99999999-9999-9999-9999-999999999998")},
		Status:     corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt-renew-settled"}},
	}
	fence := harnessv2.Fence{
		RuntimeInstanceID: "runtime-instance", SupervisorBootID: "boot-id", ControllerEpoch: 1,
		RuntimePoolUID: "pool-uid", RuntimePoolGeneration: 1, RuntimeProfileDigest: harnessv2.ProfileDigest(testControlDigestForDispatcher("renew-profile")),
		ProfileDigestSchemaVersion: harnessv2.ProfileDigestSchemaVersion, RuntimeSessionUID: "session-renew-settled", RuntimeSessionGeneration: 1,
	}
	now := time.Now().UTC()
	lease := harnessv2.PromptLease{Generation: 1, IssuedAt: now, ExpiresAt: now.Add(12 * time.Second)}
	descriptor := harnessv2.MCPToolDescriptor{
		Name: acpMCPTestToolName, Description: "renew test tool", InputSchema: json.RawMessage(`{"type":"object"}`),
		Source: harnessv2.MCPToolSourceBrokeredBuiltin, Effect: harnessv2.MCPToolEffectReadOnly,
	}
	descriptorDigest, err := harnessv2.CanonicalMCPToolDescriptorDigest([]harnessv2.MCPToolDescriptor{descriptor})
	if err != nil {
		t.Fatal(err)
	}
	toolPolicy := harnessv2.MCPToolPolicy{
		AllowedToolNames: []string{acpMCPTestToolName}, Tools: []harnessv2.MCPToolDescriptor{descriptor}, DescriptorDigest: descriptorDigest,
	}
	approvalPolicy := harnessv2.MCPApprovalPolicy{}
	toolDigest, _ := harnessv2.CanonicalRuntimeToolPolicyDigest(toolPolicy.AllowedToolNames, toolPolicy.DisallowedToolNames, toolPolicy.AllowBash)
	approvalDigest, _ := harnessv2.CanonicalMCPApprovalPolicyDigest(approvalPolicy)
	mcpDigest, _ := harnessv2.CanonicalMCPConfigurationDigest(toolPolicy.AllowedToolNames)
	authorization := harnessv2.PromptMCPAuthorization{
		RuntimeSessionUID: fence.RuntimeSessionUID, SessionGeneration: fence.RuntimeSessionGeneration,
		TaskUID: harnessv2.TaskUID(task.UID), TaskAttempt: 1, PromptID: "prompt-renew-settled",
		LeaseGeneration: lease.Generation, ToolPolicyDigest: toolDigest, ApprovalPolicyDigest: approvalDigest,
		MCPConfigurationDigest: mcpDigest, ToolPolicy: toolPolicy, ApprovalPolicy: approvalPolicy, ExpiresAt: lease.ExpiresAt,
	}
	ctx := t.Context()
	admitted := make(chan struct{})
	close(admitted)
	cancelled := make(chan struct{}, 1)
	cancelRuntime := func() {
		select {
		case cancelled <- struct{}{}:
		default:
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&ACPDispatcher{}).renewPromptLeaseLoop(
			ctx, admitted, cancelRuntime, runtimeClient, "runtime-session-renew-settled-g1", task, fence, lease, authorization,
			harnessv2.DefaultProtocolLimits(), nil,
		)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("renewal loop did not stop after the supervisor reported the prompt settled")
	}
	select {
	case <-cancelled:
		t.Fatal("runtime context was cancelled although the prompt had already settled; the stream must deliver the terminal event")
	default:
	}
	if calls.Load() != 1 {
		t.Fatalf("renewal calls = %d, want exactly one before stopping", calls.Load())
	}
}

func TestRenewPromptLeaseLoopStopsWhileWaitingForAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	admitted := make(chan struct{})
	cancelled := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&ACPDispatcher{}).renewPromptLeaseLoop(
			ctx, admitted, func() { cancelled <- struct{}{} }, nil, "", &corev1alpha1.Task{}, harnessv2.Fence{},
			harnessv2.PromptLease{}, harnessv2.PromptMCPAuthorization{}, harnessv2.ProtocolLimits{}, nil,
		)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("renewal loop did not stop while waiting for prompt admission")
	}
	select {
	case <-cancelled:
		t.Fatal("renewal loop cancelled the runtime before prompt admission")
	default:
	}
}

func assertACPDispatcherPublishedLiveEvents(t *testing.T, live *liveevents.Subscription, task *corev1alpha1.Task) {
	t.Helper()
	var published []harnessv2.EventType
	var last uint64
	for drained := false; !drained; {
		select {
		case event := <-live.C():
			if event.Runtime == nil || event.TaskUID != string(task.UID) {
				t.Fatalf("live event = %#v", event)
			}
			if event.Runtime.Identity.Sequence <= last {
				t.Fatalf("live events out of order: %d after %d", event.Runtime.Identity.Sequence, last)
			}
			last = event.Runtime.Identity.Sequence
			published = append(published, event.Runtime.Type)
		default:
			drained = true
		}
	}
	if len(published) < 3 || published[0] != harnessv2.EventAccepted || !published[len(published)-1].IsTerminal() ||
		!slices.Contains(published, harnessv2.EventUpdate) {
		t.Fatalf("published live events = %v", published)
	}
}

func TestACPLivePublisherPatternRedactsTheFinalAnswer(t *testing.T) {
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task", UID: "task-uid"}}
	secret := "github" + "_pat_" + "1234567890abcdefghijklmnopqrstuvwxyz"
	completed := harnessv2.Event{Type: harnessv2.EventCompleted, Completed: &harnessv2.CompletedEvent{
		Result: harnessv2.PromptResult{Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: "found " + secret}}},
	}}
	broker := liveevents.NewBroker(0)
	live := broker.Subscribe("default", "task")
	livePublisher := acpLivePublisher{broker: broker, task: task}
	livePublisher.observe(harnessv2.Event{Type: harnessv2.EventAccepted, Accepted: &harnessv2.AcceptedEvent{LiveUpdates: true}})
	livePublisher.observe(completed)
	live.Close()
	var final *harnessv2.Event
	for event := range live.C() {
		if event.Runtime != nil && event.Runtime.Type == harnessv2.EventCompleted {
			final = event.Runtime
		}
	}
	if final == nil {
		t.Fatal("the completed event was not published")
	}
	if text := final.Completed.Result.Content[0].Text; strings.Contains(text, secret) {
		t.Fatalf("published final answer kept a credential-shaped value: %q", text)
	}
	if completed.Completed.Result.Content[0].Text != "found "+secret {
		t.Fatal("redacting the published copy changed the event the journal receives")
	}
}

func TestACPLivePublisherPublishesOnlyConfirmedPrompts(t *testing.T) {
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task", UID: "task-uid"}}
	update := harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{
		Kind: harnessv2.UpdateAssistantMessageChunk, AssistantMessage: &harnessv2.AssistantMessageChunk{Text: "text"},
	}}
	for _, confirmed := range []bool{false, true} {
		broker := liveevents.NewBroker(0)
		live := broker.Subscribe("default", "task")
		livePublisher := acpLivePublisher{broker: broker, task: task}
		livePublisher.observe(harnessv2.Event{Type: harnessv2.EventAccepted, Accepted: &harnessv2.AcceptedEvent{LiveUpdates: confirmed}})
		livePublisher.observe(update)
		live.Close()
		published := 0
		for range live.C() {
			published++
		}
		if want := map[bool]int{false: 0, true: 2}[confirmed]; published != want {
			t.Fatalf("confirmed=%v published %d events, want %d", confirmed, published, want)
		}
	}
}

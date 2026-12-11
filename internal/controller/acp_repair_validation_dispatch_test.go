/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	"github.com/orka-agents/orka/internal/tools"
)

func TestACPDispatcherPublishesARepairOnlyAfterItsValidationPasses(t *testing.T) {
	for _, tc := range []struct {
		name          string
		phase         corev1alpha1.TaskPhase
		commandRan    bool
		wantPublishes int32
		wantReason    string
	}{
		{name: "pass", phase: corev1alpha1.TaskPhaseSucceeded, wantPublishes: 1},
		{name: "fail", phase: corev1alpha1.TaskPhaseFailed, commandRan: true, wantReason: repositoryMonitorRepairValidationFailedDeliveryReason},
		{name: "unavailable", phase: corev1alpha1.TaskPhaseFailed, wantReason: repositoryMonitorRepairValidationUnavailableDeliveryReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			publishes, delivery, validated := dispatchRepairThroughValidationGate(t, tc.phase, tc.commandRan)
			if publishes != tc.wantPublishes {
				t.Fatalf("publisher prepare calls = %d, want %d", publishes, tc.wantPublishes)
			}
			if !validated {
				t.Fatal("the dispatcher did not run the repair validation Task")
			}
			if tc.wantReason == "" {
				if delivery == nil || delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact {
					t.Fatalf("delivery = %#v, want a verified publication", delivery)
				}
				return
			}
			if delivery == nil || string(delivery.Reason) != tc.wantReason || delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeDeliveryConflict {
				t.Fatalf("delivery = %#v, want reason %s and nothing published", delivery, tc.wantReason)
			}
		})
	}
}

//nolint:gocyclo // One end-to-end dispatch of a gated repository monitor repair.
func dispatchRepairThroughValidationGate(t *testing.T, phase corev1alpha1.TaskPhase, commandRan bool) (int32, *corev1alpha1.TaskDeliveryStatus, bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	baselineOID := strings.Repeat("1", 40)
	treeOID := strings.Repeat("2", 40)
	commitOID := strings.Repeat("3", 40)
	bundleDigest := "sha256:" + strings.Repeat("4", 64)
	deltaDigest := "sha256:" + strings.Repeat("5", 64)

	monitor := repairValidationTestMonitor()
	monitor.Namespace = "default"
	taskUID := types.UID("15151515-1515-1515-1515-151515151515")
	promptID := "prompt-" + string(taskUID) + "-1"
	workspace := &corev1alpha1.WorkspaceConfig{
		Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/orka-agents/orka.git", Ref: defaultACPSourceBranch,
		ExpectedRemoteSHA:            baselineOID,
		ReadCredentialRef:            &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
		PublicationGitRepo:           "https://github.com/orka-agents/orka.git",
		PublicationReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
		PublicationCredentialRef:     &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
		ForgeCredentialRef:           &corev1alpha1.WorkspaceCredentialReference{Name: "workspace-credential"},
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "repair-gate-pr-7-fix", UID: taskUID,
			Labels: map[string]string{acpRuntimeTaskPoolLabel: "pool", labels.LabelRepositoryMonitor: monitor.Name},
			Annotations: map[string]string{
				labels.AnnotationRepositoryMonitorName: monitor.Name,
				labels.AnnotationMonitorRunID:          "run-1",
				labels.AnnotationMonitorItemKind:       repositoryMonitorPullRequestKind,
				labels.AnnotationMonitorItemNumber:     "7",
				labels.AnnotationMonitorHeadSHA:        baselineOID,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(monitor, corev1alpha1.GroupVersion.WithKind(repositoryMonitorResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, Prompt: "repair the failing check", AgentRuntime: &corev1alpha1.AgentRuntimeSpec{},
			AgentRef:   &corev1alpha1.AgentReference{Name: "agent"},
			Timeout:    &metav1.Duration{Duration: time.Hour},
			SessionRef: &corev1alpha1.SessionReference{Name: "repair-gate-publication", Create: true},
			Workspace:  workspace,
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhasePending, Attempts: 1, Execution: &corev1alpha1.TaskExecutionStatus{
			State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, PromptID: promptID, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
			RequestDigest: testControlDigestForDispatcher("repair-gate-request"), ControllerEpoch: 1,
		}},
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
	task.Labels[acpRuntimeTaskPoolLabel] = plan.PoolName
	task.Status.Execution.RuntimePoolName = plan.PoolName

	var creationPending atomic.Bool
	runtimeServer := newDispatcherWriteRuntimeServer(t, plan.Profile, plan.Digest, &creationPending,
		func(harnessv2.FinalizeRuntimeSessionPublicationRequest) {}, func(harnessv2.DeleteRuntimeSessionRequest) {})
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
				ProtocolVersion: corev1alpha1.RuntimePoolProtocolHarnessV2, ProfileDigest: string(plan.Digest),
				ProfileDigestSchemaVersion: strconv.FormatUint(uint64(harnessv2.ProfileDigestSchemaVersion), 10),
			},
		},
	}
	poolSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "orka-runtimes", Name: "pool-auth-e1", Labels: map[string]string{
			runtimePoolAuthLabel: "true", runtimePoolUIDLabel: string(pool.UID),
		}},
		Data: map[string][]byte{runtimePoolControllerTokenKey: []byte(strings.Repeat("t", 32)), runtimePoolCapabilitySecretKey: []byte(strings.Repeat("s", 32))},
	}
	workspaceCredential := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "workspace-credential", UID: types.UID("workspace-credential-uid"), ResourceVersion: "1"},
		Data:       map[string][]byte{defaultACPWorkspaceCredentialKey: []byte("test-token")},
	}
	task.Status.Execution.ReadCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.PublicationReadCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.PublicationCredentialResourceVersion = workspaceCredential.ResourceVersion
	task.Status.Execution.ForgeCredentialResourceVersion = workspaceCredential.ResourceVersion
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(monitor, task, pool, poolSecret, workspaceCredential, agent).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(types.UID("uid-" + obj.GetName()))
			}
			return c.Create(ctx, obj, opts...)
		}}).Build()
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "repair-gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := sealedStore(t, sqlite.NewStore(db, "test"))
	epochs := NewControllerEpochManager(controlStore, "controller-repair-gate")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	defer func() {
		cancelEpoch()
		<-epochDone
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fence, err := epochs.CurrentFence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	continuity, err := NewACPSessionContinuity(ACPSessionContinuityConfig{
		SessionControls: controlStore, Transcripts: controlStore, Publications: controlStore, BranchClaims: controlStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	var prepares atomic.Int32
	publisherServer := newDispatcherPublisherServer(t, treeOID, commitOID, bundleDigest, dispatcherPublisherServerOptions{
		resolvedBaselineOID: func() string { return baselineOID },
		inspectPrepare:      func(publisherservice.PublicationPrepareRequest) { prepares.Add(1) },
	})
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
		Snapshots: controlStore, Sessions: continuity, Publisher: publisherClient,
		ArtifactCapabilitySecret: []byte(strings.Repeat("d", 32)), ArtifactReservations: acceptingArtifactReservations{},
		RepositoryValidationBindings: setupControllerSQLiteStore(t),
		RepairValidationPollInterval: 10 * time.Millisecond,
		RepairValidationWaitTimeout:  20 * time.Second,
	}

	bound := prepareBoundACPDispatcherTaskForTest(t, ctx, kubeClient, scheme, controlStore, task, agent, images)
	key := store.PromptAttemptKey{Namespace: bound.Namespace, TaskUID: string(bound.UID), Attempt: 1, PromptID: promptID}
	attemptID, err := key.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	bindings := make([]store.PromptCredentialBinding, 0, 4)
	for _, role := range []store.PromptCredentialRole{
		store.PromptCredentialSourceRead, store.PromptCredentialTargetRead, store.PromptCredentialTargetWrite, store.PromptCredentialForge,
	} {
		bindings = append(bindings, store.PromptCredentialBinding{
			Role: role, Namespace: bound.Namespace, SecretName: workspaceCredential.Name, SecretKey: defaultACPWorkspaceCredentialKey,
			SecretUID: string(workspaceCredential.UID), ResourceVersion: workspaceCredential.ResourceVersion,
		})
	}
	if _, err := controlStore.CreatePromptAttempt(ctx, boundPromptAttemptForTest(&store.PromptAttempt{
		ID: attemptID, Key: key, RequestDigest: bound.Status.Execution.RequestDigest,
		BindingDigest: bound.Status.AgentExecutionBinding.BindingDigest, SnapshotDigest: bound.Status.AgentExecutionBinding.Snapshot.Digest,
		CredentialBindings: bindings, ExecutionState: store.PromptExecutionQueued, DeliveryState: store.PromptDeliveryNotRequested,
	}), fence); err != nil {
		t.Fatal(err)
	}

	validationKey := types.NamespacedName{Namespace: bound.Namespace, Name: tools.RepositoryRepairValidationTaskName(bound, deltaDigest)}
	validationSettled := make(chan struct{})
	go func() {
		defer close(validationSettled)
		for ctx.Err() == nil {
			validation := &corev1alpha1.Task{}
			if err := kubeClient.Get(ctx, validationKey, validation); err == nil && validation.Annotations[labels.AnnotationValidationDeltaRequestDigest] != "" {
				validation.Status.Phase = phase
				validation.Status.Message = "validation finished"
				if commandRan {
					validation.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{Phase: corev1alpha1.TaskPhaseFailed}
				}
				if kubeClient.Status().Update(ctx, validation) == nil {
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	dispatchQueuedTask(ctx, t, dispatcher, bound.DeepCopy())
	cancel()
	<-validationSettled

	settled := &corev1alpha1.Task{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(task), settled); err != nil {
		t.Fatal(err)
	}
	validated := kubeClient.Get(context.Background(), validationKey, &corev1alpha1.Task{}) == nil
	return prepares.Load(), settled.Status.Delivery, validated
}

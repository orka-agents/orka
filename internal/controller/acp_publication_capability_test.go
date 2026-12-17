package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/repairbudget"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

func publicationCapabilityTestWorkspace() *corev1alpha1.WorkspaceConfig {
	return &corev1alpha1.WorkspaceConfig{
		Intent:                   corev1alpha1.WorkspaceIntentWrite,
		GitRepo:                  "https://github.com/orka-agents/orka.git",
		Branch:                   "feature",
		PublicationCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "publish"},
		ForgeCredentialRef:       &corev1alpha1.WorkspaceCredentialReference{Name: "forge"},
		PushBranch:               "feature",
		ExpectedRemoteSHA:        strings.Repeat("1", 40),
		PRBaseBranch:             "main",
	}
}

func TestUnavailableACPPublicationCapability(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*corev1alpha1.WorkspaceConfig)
		want   string
	}{
		{name: "write workspace without new fields", mutate: func(*corev1alpha1.WorkspaceConfig) {}},
		{name: "pull request workspace", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.CreatePR = true
			workspace.ExpectedRemoteSHA = ""
		}},
		{name: "empty publication", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.Publication = &corev1alpha1.TaskPublicationSpec{}
		}},
		{name: "base merge", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.MergeSHA = strings.Repeat("2", 40)
		}, want: "workspace.mergeSHA"},
		{name: "publication comment", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.Publication = &corev1alpha1.TaskPublicationSpec{Comment: &corev1alpha1.TaskPublicationCommentSpec{
				Source: corev1alpha1.TaskPublicationCommentSourceTaskResult, PullRequestNumber: 42,
			}}
		}, want: "workspace.publication.comment"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			workspace := publicationCapabilityTestWorkspace()
			test.mutate(workspace)
			task := &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "work", Workspace: workspace}}
			if err := validateACPWorkspacePreflight(task); err != nil {
				t.Fatalf("validateACPWorkspacePreflight() = %v", err)
			}
			got := unavailableACPPublicationCapability(task)
			if test.want == "" {
				if got != "" {
					t.Fatalf("unavailableACPPublicationCapability() = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, test.want) {
				t.Fatalf("unavailableACPPublicationCapability() = %q, want %q", got, test.want)
			}
		})
	}
	if got := unavailableACPPublicationCapability(nil); got != "" {
		t.Fatalf("nil Task = %q", got)
	}
	if got := unavailableACPPublicationCapability(&corev1alpha1.Task{}); got != "" {
		t.Fatalf("Task without workspace = %q", got)
	}
}

func TestQueueACPRuntimeTaskRefusesUnavailablePublicationCapabilityBeforePrompt(t *testing.T) {
	t.Parallel()
	for index, test := range []struct {
		name   string
		mutate func(*corev1alpha1.WorkspaceConfig)
		want   string
	}{
		{name: "base merge", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.MergeSHA = strings.Repeat("2", 40)
		}, want: "workspace.mergeSHA"},
		{name: "publication comment", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.Publication = &corev1alpha1.TaskPublicationSpec{Comment: &corev1alpha1.TaskPublicationCommentSpec{
				Source: corev1alpha1.TaskPublicationCommentSourceTaskResult, PullRequestNumber: 42,
			}}
		}, want: "workspace.publication.comment"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			workspace := publicationCapabilityTestWorkspace()
			test.mutate(workspace)
			testQueueACPRuntimeTaskRefusesPublicationCapability(t, index, workspace, nil, test.want)
		})
	}
}

func TestQueueACPRuntimeTaskRefusesPublicationCapabilityMissingFromFrozenSnapshot(t *testing.T) {
	t.Parallel()
	for index, test := range []struct {
		name   string
		mutate func(*corev1alpha1.WorkspaceConfig)
		want   string
	}{
		{name: "base merge", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.MergeSHA = strings.Repeat("2", 40)
		}, want: "workspace.mergeSHA"},
		{name: "publication comment", mutate: func(workspace *corev1alpha1.WorkspaceConfig) {
			workspace.Publication = &corev1alpha1.TaskPublicationSpec{Comment: &corev1alpha1.TaskPublicationCommentSpec{
				Source: corev1alpha1.TaskPublicationCommentSourceTaskResult, PullRequestNumber: 42,
			}}
		}, want: "workspace.publication.comment"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			live := publicationCapabilityTestWorkspace()
			test.mutate(live)
			testQueueACPRuntimeTaskRefusesPublicationCapability(t, index+2, publicationCapabilityTestWorkspace(), live, test.want)
		})
	}
}

func testQueueACPRuntimeTaskRefusesPublicationCapability(
	t *testing.T,
	index int,
	workspace, liveWorkspace *corev1alpha1.WorkspaceConfig,
	wantMessage string,
) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	suffix := strings.Repeat(string(rune('a'+index)), 12)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "publication-capability", UID: types.UID("cccccccc-cccc-cccc-cccc-" + suffix), Generation: 1},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "repair", Workspace: workspace},
	}
	agent := &corev1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "agent", UID: types.UID("dddddddd-dddd-dddd-dddd-" + suffix), Generation: 1},
		Spec: corev1alpha1.AgentSpec{Model: &corev1alpha1.ModelConfig{Name: acpTestModel}, Runtime: &corev1alpha1.AgentCLIRuntime{
			Type: corev1alpha1.AgentRuntimeCodex, ContractVersion: new(corev1alpha1.AgentRuntimeContractHarnessV2),
		}},
	}
	secrets := []*corev1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "publish", UID: types.UID("publish-uid")}, Data: map[string][]byte{"token": []byte("publish-value")}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "forge", UID: types.UID("forge-uid")}, Data: map[string][]byte{"token": []byte("forge-value")}},
	}
	db, err := sqlite.NewDB(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	controlStore := newControlTestStore(t, sqlite.NewStore(db, "test"))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(controlStore.objects).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(task, secrets[0], secrets[1]).Build()
	epochs := NewControllerEpochManager(controlStore, "controller-test")
	epochCtx, cancelEpoch := context.WithCancel(context.Background())
	epochDone := make(chan error, 1)
	go func() { epochDone <- epochs.Start(epochCtx) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := epochs.CurrentFence(ctx); err != nil {
		t.Fatal(err)
	}
	reconciler := &TaskReconciler{
		Client: kubeClient, Scheme: scheme, Recorder: record.NewFakeRecorder(10), DurableControlStore: controlStore,
		ControllerEpochManager: epochs, ACPRuntimeNamespace: acpTestRuntimeNamespace,
		ACPRuntimeImages: ACPRuntimeImages{Codex: "docker.io/example/codex@sha256:" + strings.Repeat("a", 64)},
	}
	bound := bindACPQueueTaskForTest(t, ctx, reconciler, task, agent)
	if liveWorkspace != nil {
		verified, err := reconciler.loadVerifiedBoundExecution(ctx, bound, bound.Status.AgentExecutionBinding)
		if err != nil {
			t.Fatal(err)
		}
		if unavailableACPPublicationCapability(verified.frozenTask) != "" {
			t.Fatal("frozen snapshot unexpectedly carries publication fields")
		}
		bound.Spec.Workspace = liveWorkspace
		if err := kubeClient.Update(ctx, bound); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reconciler.queueACPRuntimeTask(ctx, bound, agent); err != nil {
		t.Fatalf("queueACPRuntimeTask() error = %v, want terminal PublicationCapabilityUnavailable status", err)
	}
	var pools corev1alpha1.RuntimePoolList
	if err := kubeClient.List(ctx, &pools); err != nil {
		t.Fatal(err)
	}
	if len(pools.Items) != 0 {
		t.Fatalf("refused Task created RuntimePools: %#v", pools.Items)
	}
	failed := &corev1alpha1.Task{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Name}, failed); err != nil {
		t.Fatal(err)
	}
	if failed.Status.Phase != corev1alpha1.TaskPhaseFailed || failed.Status.Execution == nil ||
		failed.Status.Execution.State != corev1alpha1.TaskExecutionStateFailed ||
		failed.Status.Execution.Outcome != corev1alpha1.TaskExecutionOutcomeFailed ||
		failed.Status.Execution.Reason != corev1alpha1.TaskExecutionReasonPublicationCapabilityUnavailable ||
		failed.Status.Execution.Attempt != 0 || failed.Status.Execution.PromptID != "" || failed.Status.Execution.RuntimePoolName != "" ||
		failed.Status.Delivery == nil || failed.Status.Delivery.State != corev1alpha1.TaskDeliveryStateNotRequested ||
		failed.Status.Delivery.Outcome != corev1alpha1.TaskDeliveryOutcomeNotRequested {
		t.Fatalf("refused Task status: execution=%#v delivery=%#v", failed.Status.Execution, failed.Status.Delivery)
	}
	if !strings.Contains(failed.Status.Message, wantMessage) {
		t.Fatalf("refused Task message = %q, want %q", failed.Status.Message, wantMessage)
	}
	if reason, _ := repairbudget.ClassifyPreStartFailure(failed.Status); reason != repairbudget.PreStartFailureReason {
		t.Fatalf("refused Task pre-start failure reason = %q, want uncharged %q", reason, repairbudget.PreStartFailureReason)
	}
	attemptID, err := (store.PromptAttemptKey{
		Namespace: task.Namespace, TaskUID: string(task.UID), Attempt: 1, PromptID: "prompt-" + string(task.UID) + "-1",
	}).CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlStore.GetPromptAttempt(ctx, attemptID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused Task durable attempt error = %v, want not found", err)
	}
	cancelEpoch()
	if err := <-epochDone; err != nil {
		t.Fatal(err)
	}
}

func TestPublishWorkspaceDeltaRefusesUnavailablePublicationCapability(t *testing.T) {
	t.Parallel()
	mergeSHA := func(workspace *corev1alpha1.WorkspaceConfig) { workspace.MergeSHA = strings.Repeat("2", 40) }
	comment := func(workspace *corev1alpha1.WorkspaceConfig) {
		workspace.Publication = &corev1alpha1.TaskPublicationSpec{Comment: &corev1alpha1.TaskPublicationCommentSpec{
			Source: corev1alpha1.TaskPublicationCommentSourceTaskResult, PullRequestNumber: 42,
		}}
	}
	for _, test := range []struct {
		name         string
		frozen, live func(*corev1alpha1.WorkspaceConfig)
		want         string
	}{
		{name: "frozen base merge", frozen: mergeSHA, live: mergeSHA, want: "workspace.mergeSHA"},
		{name: "frozen comment", frozen: comment, live: comment, want: "workspace.publication.comment"},
		{name: "live base merge missing from snapshot", live: mergeSHA, want: "workspace.mergeSHA"},
		{name: "live comment missing from snapshot", live: comment, want: "workspace.publication.comment"},
		{name: "without publication fields"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			frozen := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "publish-capability", UID: types.UID("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")},
				Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Prompt: "repair", Workspace: publicationCapabilityTestWorkspace()},
			}
			frozen.Status.Execution = &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "publish-capability"}
			live := frozen.DeepCopy()
			if test.frozen != nil {
				test.frozen(frozen.Spec.Workspace)
			}
			if test.live != nil {
				test.live(live.Spec.Workspace)
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
			var calls atomic.Int32
			dispatcher := &ACPDispatcher{Client: kubeClient, Publisher: presentationTestPublisher(t, true, &calls)}
			result, err := dispatcher.publishWorkspaceDelta(
				t.Context(), frozen, "", store.ControllerEpochFence{}, harnessv2.WorkspaceBaseline{}, harnessv2.WorkspaceDeltaDescriptor{}, nil,
			)
			var deliveryErr *acpDeliveryError
			refused := errors.As(err, &deliveryErr) && deliveryErr.reason == corev1alpha1.TaskDeliveryReasonPublicationCapabilityUnavailable
			if test.want == "" {
				if refused || err == nil || !strings.Contains(err.Error(), "workspace delta is not publication-safe") {
					t.Fatalf("Task without publication fields did not reach delta validation: err=%v", err)
				}
				return
			}
			if !refused || deliveryErr.state != corev1alpha1.TaskDeliveryStateDeliveryConflict ||
				deliveryErr.outcome != corev1alpha1.TaskDeliveryOutcomeDeliveryConflict || !strings.Contains(deliveryErr.message, test.want) {
				t.Fatalf("publishWorkspaceDelta() error = %v, want PublicationCapabilityUnavailable for %s", err, test.want)
			}
			if calls.Load() != 0 || result.PublicationID != "" || result.Status.State != "" {
				t.Fatalf("refused publication contacted the publisher or recorded a publication: calls=%d result=%#v", calls.Load(), result)
			}
		})
	}
}

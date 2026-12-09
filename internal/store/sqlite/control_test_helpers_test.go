package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	kubestore "github.com/orka-agents/orka/internal/store/kube"
)

func controlTestDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func createControlTranscriptSession(t *testing.T, s *Store, namespace, name string, now time.Time) {
	t.Helper()
	if err := s.CreateSession(context.Background(), &store.SessionRecord{
		Namespace: namespace, Name: name, SessionType: "chat", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
}

type testControlStore struct {
	*kubestore.Store
	kube client.Client
}

func newTestControlStore(t *testing.T, persistence kubestore.SQLitePersistence) *testControlStore {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, coordinationv1.AddToScheme, corev1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("add control test scheme: %v", err)
		}
	}
	var leaseUIDs atomic.Int64
	kube := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(
			&corev1alpha1.Task{}, &corev1alpha1.ControllerEpoch{}, &corev1alpha1.PromptAttempt{},
			&corev1alpha1.RuntimeSessionControl{}, &corev1alpha1.BranchClaim{}, &corev1alpha1.Publication{},
			&corev1alpha1.ExternalEffect{},
		).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.CreateOption) error {
				if lease, ok := object.(*coordinationv1.Lease); ok && lease.UID == "" {
					lease.UID = types.UID(fmt.Sprintf("test-lease-uid-%d", leaseUIDs.Add(1)))
				}
				return delegate.Create(ctx, object, options...)
			},
		}).
		Build()
	control, err := kubestore.NewComposite(kube, "orka-system", persistence)
	if err != nil {
		t.Fatalf("create Kubernetes control store: %v", err)
	}
	return &testControlStore{Store: control, kube: kube}
}

func (c *testControlStore) seedControllerEpoch(t *testing.T, mirror store.ControllerEpochMirror) store.ControllerEpochFence {
	t.Helper()
	ctx := context.Background()
	epoch, err := c.CompareAndSwapControllerEpoch(ctx, store.ControllerEpochCAS{
		NewEpoch: 1, HolderID: "controller-a", RequestDigest: controlTestDigest("epoch-1"),
		UpdatedAt: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("seed controller epoch: %v", err)
	}
	if err := mirror.SyncControllerEpochMirror(ctx, *epoch); err != nil {
		t.Fatalf("mirror controller epoch: %v", err)
	}
	return store.ControllerEpochFence{Name: epoch.Name, Epoch: epoch.Epoch, HolderID: epoch.HolderID}
}

func (c *testControlStore) createPromptAttemptOwner(t *testing.T, namespace, taskUID string) {
	t.Helper()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "task-" + taskUID, UID: types.UID(taskUID)},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
	}
	if err := c.kube.Create(context.Background(), task); err != nil {
		t.Fatalf("create PromptAttempt owner Task: %v", err)
	}
}

func (c *testControlStore) succeedPromptAttempt(
	t *testing.T, fence store.ControllerEpochFence, attempt *store.PromptAttempt,
) *store.PromptAttempt {
	t.Helper()
	for _, state := range []store.PromptExecutionState{
		store.PromptExecutionReserved, store.PromptExecutionSessionStarting, store.PromptExecutionPlanned,
		store.PromptExecutionSubmitting, store.PromptExecutionAccepted, store.PromptExecutionRunning,
		store.PromptExecutionSettling, store.PromptExecutionSucceeded,
	} {
		operationID := "complete-execution-" + string(state)
		updated, err := c.TransitionPromptAttemptExecution(context.Background(), store.PromptAttemptExecutionTransition{
			ID: attempt.ID, Fence: fence, ExpectedVersion: attempt.Version, ExpectedState: attempt.ExecutionState,
			NewState: state, OperationID: operationID, OperationDigest: controlTestDigest(operationID),
			UpdatedAt: attempt.UpdatedAt.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("complete prompt execution to %s: %v", state, err)
		}
		attempt = updated
	}
	return attempt
}

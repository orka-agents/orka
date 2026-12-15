package controller

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	kubestore "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

const controlTestNamespace = "orka-system"

type controlTestCluster struct {
	objects k8stesting.ObjectTracker
	kube    client.Client
}

type kubeControlStore = kubestore.Store

type sqliteSideTables struct{ *sqlite.Store }

type controlTestStore struct {
	*kubeControlStore
	sqliteSideTables
	sealed *sealedTestStore
	controlTestCluster
}

type sealedControlTestStore struct {
	*kubeControlStore
	*sealedTestStore
	controlTestCluster
}

func (s *controlTestStore) CompareAndSwapControllerEpoch(ctx context.Context, change store.ControllerEpochCAS) (*store.ControllerEpoch, error) {
	return compareAndSwapMirroredControllerEpoch(ctx, s.kubeControlStore, s.Store, change)
}

func (s *sealedControlTestStore) CompareAndSwapControllerEpoch(ctx context.Context, change store.ControllerEpochCAS) (*store.ControllerEpoch, error) {
	return compareAndSwapMirroredControllerEpoch(ctx, s.kubeControlStore, s.Store, change)
}

func compareAndSwapMirroredControllerEpoch(
	ctx context.Context, authority *kubestore.Store, mirror store.ControllerEpochMirror, change store.ControllerEpochCAS,
) (*store.ControllerEpoch, error) {
	epoch, err := authority.CompareAndSwapControllerEpoch(ctx, change)
	if err != nil {
		return nil, err
	}
	if err := mirror.SyncControllerEpochMirror(ctx, *epoch); err != nil {
		return nil, err
	}
	return epoch, nil
}

func newControlTestCluster(t testing.TB) controlTestCluster {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, corev1alpha1.AddToScheme, gatewayv1alpha1.AddToScheme,
		workspacev1alpha1.AddToScheme, addACPFixtureAPIToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("add control test scheme: %v", err)
		}
	}
	objects := k8stesting.NewObjectTracker(scheme, serializer.NewCodecFactory(scheme).UniversalDecoder())
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjectTracker(objects).
		WithStatusSubresource(
			&corev1alpha1.Task{}, &corev1alpha1.ControllerEpoch{}, &corev1alpha1.PromptAttempt{},
			&corev1alpha1.RuntimeSessionControl{}, &corev1alpha1.BranchClaim{}, &corev1alpha1.Publication{},
			&corev1alpha1.ExternalEffect{},
		).
		Build()
	return controlTestCluster{objects: objects, kube: withControllerEpochLeaseUIDs(t, kube)}
}

func newControlTestStore(t testing.TB, s *sqlite.Store) *controlTestStore {
	t.Helper()
	return newControlTestCluster(t).controlStore(t, s)
}

func sealedControlStore(t testing.TB, s *sqlite.Store) *sealedControlTestStore {
	t.Helper()
	return newControlTestCluster(t).sealedControlStore(t, s)
}

func (c controlTestCluster) controlStore(t testing.TB, s *sqlite.Store) *controlTestStore {
	t.Helper()
	sealed := sealedStore(t, s)
	return &controlTestStore{
		kubeControlStore: c.composite(t, sealed), sqliteSideTables: sqliteSideTables{Store: s}, sealed: sealed, controlTestCluster: c,
	}
}

func (c controlTestCluster) sealedControlStore(t testing.TB, s *sqlite.Store) *sealedControlTestStore {
	t.Helper()
	sealed := sealedStore(t, s)
	return &sealedControlTestStore{kubeControlStore: c.composite(t, sealed), sealedTestStore: sealed, controlTestCluster: c}
}

func (s *controlTestStore) sealedControlStore() *sealedControlTestStore {
	return &sealedControlTestStore{kubeControlStore: s.kubeControlStore, sealedTestStore: s.sealed, controlTestCluster: s.controlTestCluster}
}

func (c controlTestCluster) composite(t testing.TB, persistence kubestore.SQLitePersistence) *kubestore.Store {
	t.Helper()
	control, err := kubestore.NewComposite(c.kube, controlTestNamespace, persistence)
	if err != nil {
		t.Fatalf("create Kubernetes control store: %v", err)
	}
	return control
}

func (c controlTestCluster) ensurePromptAttemptOwner(t testing.TB, namespace, taskUID string) {
	t.Helper()
	ctx := context.Background()
	tasks := &corev1alpha1.TaskList{}
	if err := c.kube.List(ctx, tasks, client.InNamespace(namespace)); err != nil {
		t.Fatalf("list PromptAttempt owner Tasks: %v", err)
	}
	for i := range tasks.Items {
		if string(tasks.Items[i].UID) == taskUID {
			return
		}
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "task-" + taskUID, UID: types.UID(taskUID)},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
	}
	if err := c.kube.Create(ctx, task); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create PromptAttempt owner Task: %v", err)
	}
}

package api

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type testControlStore struct {
	*storekube.Store
	mirror store.ControllerEpochMirror
}

func (s *testControlStore) CompareAndSwapControllerEpoch(
	ctx context.Context, change store.ControllerEpochCAS,
) (*store.ControllerEpoch, error) {
	epoch, err := s.Store.CompareAndSwapControllerEpoch(ctx, change)
	if err != nil {
		return nil, err
	}
	if err := s.mirror.SyncControllerEpochMirror(ctx, *epoch); err != nil {
		return nil, err
	}
	return epoch, nil
}

func newTestControlStore(t *testing.T, data *sqlite.Store) *testControlStore {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{coordinationv1.AddToScheme, corev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("add control test scheme: %v", err)
		}
	}
	var leaseUIDs atomic.Int64
	kube := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.ControllerEpoch{}, &corev1alpha1.ExternalEffect{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.CreateOption) error {
				if lease, ok := object.(*coordinationv1.Lease); ok && lease.UID == "" {
					lease.UID = types.UID(fmt.Sprintf("test-lease-uid-%d", leaseUIDs.Add(1)))
				}
				return delegate.Create(ctx, object, options...)
			},
		}).
		Build()
	control, err := storekube.NewComposite(kube, "orka-system", testStorageClient(data), storekube.WithAPIReader(kube))
	if err != nil {
		t.Fatalf("create Kubernetes control store: %v", err)
	}
	return &testControlStore{Store: control, mirror: data}
}

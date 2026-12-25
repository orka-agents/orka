package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type sharedEffectListClient struct {
	client.Client
	lists  int
	copied int
}

func (c *sharedEffectListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1alpha1.ExternalEffectList); ok {
		options := (&client.ListOptions{}).ApplyOptions(opts)
		c.lists++
		if options.UnsafeDisableDeepCopy == nil || !*options.UnsafeDisableDeepCopy {
			c.copied++
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func TestDispatchScanReadsExternalEffectsWithoutCopyingTheCache(t *testing.T) {
	t.Parallel()
	f := newMCPApprovalRecoveryFixture(t)
	recorder := &sharedEffectListClient{Client: f.dispatcher.Client}
	f.dispatcher.Client = recorder
	_, err := f.control.ReserveExternalEffect(f.ctx, store.ReserveExternalEffectRequest{
		Identity:      store.ExternalEffectIdentity{Kind: "workspace.resolve", Namespace: f.task.Namespace, AggregateID: string(f.task.UID), OperationID: "scan"},
		RequestDigest: testControllerMCPDigest("scan"), Fence: f.fence,
	})
	require.NoError(t, err)

	for range 3 {
		require.NoError(t, f.reconcile(t))
	}
	require.Equal(t, 3, recorder.lists)
	require.Zero(t, recorder.copied)
}

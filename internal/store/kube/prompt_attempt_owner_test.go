package kube

import (
	"context"
	"errors"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCreatePromptAttemptUsesLiveOwnerTwice(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"active", "missing", "replaced", "deleting-after-create", "wrong-name"} {
		t.Run(scenario, func(t *testing.T) {
			s, c, fence := newTestStoreWithEpoch(t)
			ctx := t.Context()
			const ns, name, uid = "tenant-a", "agent-one", "agent-uid"
			if scenario != "missing" {
				ensureActiveAgentTask(t, ctx, c, ns, name, uid)
			}
			request := boundPromptAttemptForKubeTest(&store.PromptAttempt{
				OwnerTaskName: name,
				Key:           store.PromptAttemptKey{Namespace: ns, TaskUID: uid, Attempt: 1, PromptID: "prompt"}, RequestDigest: testDigest("request"),
			})
			if scenario == "wrong-name" {
				request.OwnerTaskName = "unknown"
			}
			if scenario == "replaced" {
				request.Key.TaskUID = "old-uid"
			}
			gets := 0
			s.reader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1alpha1.Task); ok {
						gets++
						require.Equal(t, client.ObjectKey{Namespace: ns, Name: request.OwnerTaskName}, key)
						if gets == 2 && scenario == "deleting-after-create" {
							createDeletingAgentTask(t, ctx, c, ns, name, uid)
						}
					}
					return delegate.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, delegate client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1alpha1.TaskList); ok {
						return errors.New("unexpected namespace-wide Task list")
					}
					return delegate.List(ctx, list, opts...)
				},
			})
			got, err := s.CreatePromptAttempt(ctx, request, fence)
			if scenario == "active" {
				require.NoError(t, err)
				require.Empty(t, got.OwnerTaskName)
				require.Equal(t, 2, gets)
				repeated, err := s.CreatePromptAttempt(ctx, request, fence)
				require.NoError(t, err)
				require.Equal(t, got, repeated)
				require.Equal(t, 4, gets)
				return
			}
			require.ErrorIs(t, err, store.ErrConflict)
			id, err := request.Key.CanonicalID()
			require.NoError(t, err)
			_, err = s.GetPromptAttempt(ctx, id)
			require.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}

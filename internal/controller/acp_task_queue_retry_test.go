package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type unacknowledgedAttemptStore struct {
	store.DurableControlStore
	lost bool
}

func (s *unacknowledgedAttemptStore) CreatePromptAttempt(ctx context.Context, attempt *store.PromptAttempt, fence store.ControllerEpochFence) (*store.PromptAttempt, error) {
	created, err := s.DurableControlStore.CreatePromptAttempt(ctx, attempt, fence)
	if err == nil && !s.lost {
		s.lost = true
		return nil, errors.New("connection lost")
	}
	return created, err
}

func newQueueRetryFixture(t *testing.T) (*acpQueuePlanningFailureFixture, *corev1alpha1.Task) {
	t.Helper()
	fixture := newACPQueuePlanningFailureFixture(t)
	require.NoError(t, corev1.AddToScheme(fixture.reconciler.Scheme))
	require.NoError(t, fixture.kubeClient.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "source", UID: "source-uid"}, Data: map[string][]byte{"token": []byte("first")},
	}))
	fixture.task.Spec.Workspace.ReadCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "source"}
	require.NoError(t, fixture.kubeClient.Update(t.Context(), fixture.task))
	return fixture, bindACPQueueTaskForTest(t, t.Context(), fixture.reconciler, fixture.task, fixture.agent)
}

func TestQueueRetryKeepsTheFirstAttemptAndItsFrozenCredential(t *testing.T) {
	for name, interrupt := range map[string]func(*testing.T, *TaskReconciler){
		"attempt creation unacknowledged": func(_ *testing.T, r *TaskReconciler) {
			r.DurableControlStore = &unacknowledgedAttemptStore{DurableControlStore: r.DurableControlStore}
		},
		"status patch failed": func(t *testing.T, r *TaskReconciler) {
			watching, ok := r.Client.(client.WithWatch)
			require.True(t, ok)
			failed := false
			r.Client = interceptor.NewClient(watching, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, resource string, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
					if _, isTask := object.(*corev1alpha1.Task); isTask && !failed {
						failed = true
						return errors.New("connection lost")
					}
					return c.SubResource(resource).Patch(ctx, object, patch, options...)
				},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, bound := newQueueRetryFixture(t)
			interrupt(t, fixture.reconciler)
			_, err := fixture.reconciler.queueACPRuntimeTask(t.Context(), bound, fixture.agent)
			require.ErrorContains(t, err, "connection lost")
			key := store.PromptAttemptKey{Namespace: "default", TaskUID: string(bound.UID), Attempt: 1, PromptID: "prompt-" + string(bound.UID) + "-1"}
			attemptID, err := key.CanonicalID()
			require.NoError(t, err)
			first, err := fixture.controlStore.GetPromptAttempt(t.Context(), attemptID)
			require.NoError(t, err)

			secret := &corev1.Secret{}
			require.NoError(t, fixture.kubeClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "source"}, secret))
			frozen := secret.ResourceVersion
			secret.Data["token"] = []byte("second")
			require.NoError(t, fixture.kubeClient.Update(t.Context(), secret))
			require.NotEqual(t, frozen, secret.ResourceVersion)

			current := &corev1alpha1.Task{}
			require.NoError(t, fixture.kubeClient.Get(t.Context(), client.ObjectKeyFromObject(bound), current))
			_, err = fixture.reconciler.queueACPRuntimeTask(t.Context(), current, fixture.agent)
			require.NoError(t, err)
			require.NoError(t, fixture.kubeClient.Get(t.Context(), client.ObjectKeyFromObject(bound), current))
			require.EqualValues(t, 1, current.Status.Attempts)
			require.NotNil(t, current.Status.Execution)
			require.Equal(t, corev1alpha1.TaskExecutionStateQueued, current.Status.Execution.State)
			require.Equal(t, frozen, current.Status.Execution.ReadCredentialResourceVersion)
			require.Equal(t, first.RequestDigest, current.Status.Execution.RequestDigest)
			after, err := fixture.controlStore.GetPromptAttempt(t.Context(), attemptID)
			require.NoError(t, err)
			require.NotEmpty(t, first.CredentialBindings)
			require.Equal(t, first.CredentialBindings, after.CredentialBindings)
		})
	}
}

func TestQueueRefusesATaskThatDoesNotMatchItsDurableAttempt(t *testing.T) {
	fixture, bound := newQueueRetryFixture(t)
	_, err := fixture.reconciler.queueACPRuntimeTask(t.Context(), bound, fixture.agent)
	require.NoError(t, err)
	current := &corev1alpha1.Task{}
	require.NoError(t, fixture.kubeClient.Get(t.Context(), client.ObjectKeyFromObject(bound), current))
	current.Status.Execution.RequestDigest = testControlDigestForDispatcher("another request")
	_, err = fixture.reconciler.queueACPRuntimeTask(t.Context(), current, fixture.agent)
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestQueueWaitsWhileAdmissionIsClosed(t *testing.T) {
	fixture, bound := newQueueRetryFixture(t)
	fixture.reconciler.ACPAdmissionGate = NewACPAdmissionGate()
	fixture.reconciler.ACPAdmissionGate.Close("upgrade", time.Now())
	result, err := fixture.reconciler.queueACPRuntimeTask(t.Context(), bound, fixture.agent)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	current := &corev1alpha1.Task{}
	require.NoError(t, fixture.kubeClient.Get(t.Context(), client.ObjectKeyFromObject(bound), current))
	require.Nil(t, current.Status.Execution)
	require.Zero(t, current.Status.Attempts)
}

func TestRuntimePoolDemandRefusesAPoolItWasNotBoundTo(t *testing.T) {
	const boundUID = types.UID("73ab20fa-2e2b-4f46-a410-ae4ed9c57751")
	for _, scenario := range []struct {
		name          string
		change        func(*corev1alpha1.RuntimePool)
		requiredUID   types.UID
		workspaceName string
		remove        bool
	}{
		{name: "replaced by another object", requiredUID: "original-uid"},
		{name: "being deleted", requiredUID: boundUID, remove: true},
		{name: "running another image", requiredUID: boundUID, change: func(pool *corev1alpha1.RuntimePool) {
			pool.Spec.Runtime.Image = "docker.io/example/other@sha256:" + strings.Repeat("d", 64)
		}},
		{name: "pinned to an earlier workspace", requiredUID: boundUID, workspaceName: "workspace", change: func(pool *corev1alpha1.RuntimePool) {
			pool.Labels = map[string]string{acpExecutionWorkspaceLinkLabel: "workspace"}
			pool.Annotations = map[string]string{acpExecutionWorkspaceUIDAnnotation: "earlier-uid"}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newACPQueuePlanningFailureFixture(t)
			plan, err := PlanACPRuntime(fixture.task, fixture.agent, fixture.reconciler.ACPRuntimeImages)
			require.NoError(t, err)
			key := client.ObjectKey{Namespace: "default", Name: plan.PoolName}
			pool := &corev1alpha1.RuntimePool{}
			require.NoError(t, fixture.kubeClient.Get(t.Context(), key, pool))
			pool.Spec.DesiredReplicas = 0
			pool.Finalizers = []string{"orka.ai/test"}
			if scenario.change != nil {
				scenario.change(pool)
			}
			require.NoError(t, fixture.kubeClient.Update(t.Context(), pool))
			if scenario.remove {
				require.NoError(t, fixture.kubeClient.Delete(t.Context(), pool))
			}
			_, _, err = fixture.reconciler.ensureACPRuntimePoolWithPolicy(t.Context(), "default", plan, scenario.workspaceName, "workspace-uid", "", false, scenario.requiredUID)
			require.Error(t, err)
			require.NoError(t, fixture.kubeClient.Get(t.Context(), key, pool))
			require.Zero(t, pool.Spec.DesiredReplicas)
		})
	}
}

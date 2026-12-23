package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

type beforePublishingStore struct {
	store.DurableControlStore
	act func()
}

func (s *beforePublishingStore) TransitionPublication(ctx context.Context, transition store.PublicationTransition) (*store.Publication, error) {
	if transition.NewState == store.PublicationPublishing && s.act != nil {
		act := s.act
		s.act = nil
		act()
	}
	return s.DurableControlStore.TransitionPublication(ctx, transition)
}

func TestPublicationCancelledWhilePublishingStarts(t *testing.T) {
	f := newACPRecoveryFixture(t, store.PromptExecutionSucceeded)
	defer f.close(t)
	d := f.dispatcher
	ctx := f.ctx
	require.NoError(t, d.transitionDelivery(ctx, f.attemptID, f.fence, store.PromptDeliveryNotRequested, store.PromptDeliveryValidating, "validating", ""))
	task := &corev1alpha1.Task{}
	require.NoError(t, f.kubeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "task"}, task))
	template, delta := publicationCheckFixture()
	task.Spec.Workspace = template.Spec.Workspace
	task.Spec.Workspace.ReadCredentialRef = nil
	task.Spec.Workspace.Publication = nil
	task.Spec.Workspace.PublicationCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "push"}
	id, err := artifactcap.ArtifactIDForDigest(delta.Artifact.Digest)
	require.NoError(t, err)
	delta.Artifact.ArtifactID = harnessv2.ArtifactID(id)
	cl := fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(task).Build()
	d.Client, d.APIReader = cl, cl
	d.ArtifactCapabilitySecret = []byte(strings.Repeat("k", artifactcap.MinSecretBytes))
	d.ArtifactReservations = &stubArtifactReservationRecorder{}
	var published atomic.Bool
	server := newDispatcherPublisherServer(t, strings.Repeat("2", 40), strings.Repeat("3", 40), artifactcap.DigestBytes([]byte("bundle")), dispatcherPublisherServerOptions{
		inspectPublish: func(publisherservice.PublicationPublishRequest) { published.Store(true) },
	})
	defer server.Close()
	d.Publisher, err = publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: server.URL, HTTPClient: server.Client(), BearerToken: []byte(strings.Repeat("b", 32)), CapabilitySecret: d.ArtifactCapabilitySecret,
	})
	require.NoError(t, err)
	var won bool
	d.Store = &beforePublishingStore{DurableControlStore: d.Store, act: func() {
		won, err = d.cancelPreparedPublication(ctx, task, "")
		require.NoError(t, err)
	}}

	result, err := d.publishWorkspaceDelta(ctx, task, f.attemptID, f.fence, delta.VerifiedBaseline, delta, nil)

	require.ErrorIs(t, err, errACPPublicationCancelled)
	require.True(t, won)
	require.False(t, published.Load())
	require.Equal(t, corev1alpha1.TaskDeliveryStateCancelledBeforePublish, result.Status.State)
	publication, err := d.Store.GetPublication(ctx, result.PublicationID)
	require.NoError(t, err)
	require.Equal(t, store.PublicationCancelledBeforePublish, publication.State)
	attempt, err := d.Store.GetPromptAttempt(ctx, f.attemptID)
	require.NoError(t, err)
	require.Equal(t, store.PromptDeliveryCancelledBeforePublish, attempt.DeliveryState)
}

package controller

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

func TestPublicationCheckAtPublish(t *testing.T) {
	for _, scenario := range []string{"intact", "gate removed during prepare", "child replaced during prepare"} {
		t.Run(scenario, func(t *testing.T) {
			f := newACPRecoveryFixture(t, store.PromptExecutionSucceeded)
			defer f.close(t)
			d := f.dispatcher
			ctx := f.ctx
			require.NoError(t, d.transitionDelivery(ctx, f.attemptID, f.fence, store.PromptDeliveryNotRequested, store.PromptDeliveryValidating, "validating", ""))
			parent := &corev1alpha1.Task{}
			require.NoError(t, f.kubeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "task"}, parent))
			template, delta := publicationCheckFixture()
			parent.Spec.Workspace = template.Spec.Workspace
			parent.Spec.Workspace.ReadCredentialRef = nil
			parent.CreationTimestamp = template.CreationTimestamp
			id, err := artifactcap.ArtifactIDForDigest(delta.Artifact.Digest)
			require.NoError(t, err)
			delta.Artifact.ArtifactID = harnessv2.ArtifactID(id)
			check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes)
			require.NoError(t, err)
			cl := &publicationCheckClient{
				Client: fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent).Build(),
				change: func(*corev1alpha1.Task, *corev1.ConfigMap, *networkingv1.NetworkPolicy) {},
			}
			d.Client, d.APIReader = cl, cl
			d.ArtifactCapabilitySecret = []byte(strings.Repeat("k", artifactcap.MinSecretBytes))
			d.ArtifactReservations = &stubArtifactReservationRecorder{}
			var published atomic.Bool
			server := newDispatcherPublisherServer(t, strings.Repeat("2", 40), strings.Repeat("3", 40), artifactcap.DigestBytes([]byte("bundle")), dispatcherPublisherServerOptions{
				inspectPrepare: func(publisherservice.PublicationPrepareRequest) {
					if scenario == "child replaced during prepare" {
						key := client.ObjectKeyFromObject(check.child)
						child := &corev1alpha1.Task{}
						if err := cl.Get(ctx, key, child); err != nil {
							t.Errorf("get child: %v", err)
							return
						}
						if err := cl.Delete(ctx, child); err != nil {
							t.Errorf("remove child: %v", err)
							return
						}
						child.UID = "replacement"
						child.ResourceVersion = ""
						if err := cl.Client.Create(ctx, child); err != nil {
							t.Errorf("replace child: %v", err)
						}
					}
					if scenario == "gate removed during prepare" {
						if err := cl.Delete(ctx, repositoryMonitorValidationGateConfigMap(check.child)); err != nil {
							t.Errorf("remove gate during prepare: %v", err)
						}
					}
				},
				inspectPublish: func(publisherservice.PublicationPublishRequest) { published.Store(true) },
			})
			defer server.Close()
			d.Publisher, err = publisherservice.NewClient(publisherservice.ClientConfig{
				BaseURL: server.URL, HTTPClient: server.Client(), BearerToken: []byte(strings.Repeat("b", 32)), CapabilitySecret: d.ArtifactCapabilitySecret,
			})
			require.NoError(t, err)
			result, err := d.publishWorkspaceDelta(ctx, parent, f.attemptID, f.fence, delta.VerifiedBaseline, delta, nil)
			if scenario == "intact" {
				require.NoError(t, err)
				require.True(t, published.Load())
				require.Equal(t, corev1alpha1.TaskDeliveryStateVerifiedExact, result.Status.State)
				return
			}
			require.ErrorIs(t, err, errACPPublicationCancelled)
			require.False(t, published.Load())
			require.Equal(t, corev1alpha1.TaskDeliveryStateCancelledBeforePublish, result.Status.State)
			require.Contains(t, result.Status.Message, "validation evidence changed")
			publication, err := d.Store.GetPublication(ctx, result.PublicationID)
			require.NoError(t, err)
			require.Equal(t, store.PublicationCancelledBeforePublish, publication.State)
			attempt, err := d.Store.GetPromptAttempt(ctx, f.attemptID)
			require.NoError(t, err)
			require.Equal(t, store.PromptDeliveryCancelledBeforePublish, attempt.DeliveryState)
		})
	}
}

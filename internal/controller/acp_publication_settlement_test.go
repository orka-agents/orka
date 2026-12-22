package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

type publicationRun struct {
	*recoveryFixture
	task   *corev1alpha1.Task
	delta  harnessv2.WorkspaceDeltaDescriptor
	bodies map[string][][]byte
	base   http.RoundTripper
	fail   map[string]publicationFailure
	before map[string]func()
}

type publicationFailure struct {
	status    int
	code      string
	retryable bool
}

func (p *publicationRun) RoundTrip(request *http.Request) (*http.Response, error) {
	path := request.URL.Path
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		p.bodies[path] = append(p.bodies[path], body)
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	if act := p.before[path]; act != nil {
		act()
	}
	failure, failing := p.fail[path]
	if !failing {
		return p.base.RoundTrip(request)
	}
	encoded, err := json.Marshal(publisherservice.ErrorResponse{Code: failure.code, Message: "refused for the test", Retryable: failure.retryable})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: failure.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(encoded)), Request: request,
	}, nil
}

func newPublicationRun(t *testing.T) *publicationRun {
	t.Helper()
	f := newACPRecoveryFixture(t, store.PromptExecutionSucceeded)
	t.Cleanup(func() { f.close(t) })
	require.NoError(t, f.dispatcher.transitionDelivery(f.ctx, f.attemptID, f.fence, store.PromptDeliveryNotRequested, store.PromptDeliveryValidating, "validating", ""))
	task := &corev1alpha1.Task{}
	require.NoError(t, f.kubeClient.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "task"}, task))
	task.CreationTimestamp = metav1.Now()
	head := strings.Repeat("1", 40)
	task.Spec.Workspace = &corev1alpha1.WorkspaceConfig{
		Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/orka-agents/orka.git", Branch: "main", Ref: head,
		ExpectedRemoteSHA: head, PushBranch: "fix",
		ReadCredentialRef:            &corev1alpha1.WorkspaceCredentialReference{Name: "source-read"},
		PublicationReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "target-read"},
		PublicationCredentialRef:     &corev1alpha1.WorkspaceCredentialReference{Name: "target-write"},
		ForgeCredentialRef:           &corev1alpha1.WorkspaceCredentialReference{Name: "forge"},
		CreatePR:                     true, PRBaseBranch: "main",
	}
	digest := artifactcap.DigestBytes([]byte("delta"))
	artifactID, err := artifactcap.ArtifactIDForDigest(digest)
	require.NoError(t, err)
	server := newDispatcherPublisherServer(t, strings.Repeat("2", 40), strings.Repeat("3", 40), artifactcap.DigestBytes([]byte("bundle")))
	t.Cleanup(server.Close)
	run := &publicationRun{
		recoveryFixture: f, task: task, base: server.Client().Transport,
		bodies: map[string][][]byte{}, fail: map[string]publicationFailure{}, before: map[string]func(){},
		delta: harnessv2.WorkspaceDeltaDescriptor{
			VerifiedBaseline: harnessv2.WorkspaceBaseline{RepositoryIdentity: "github.com/orka-agents/orka", Revision: head},
			PublicationSafe:  true, NoFollowVerified: true, ChangedFileCount: 1,
			Artifact: &harnessv2.ArtifactReference{ArtifactID: harnessv2.ArtifactID(artifactID), Digest: digest, SizeBytes: 128, MediaType: artifactcap.MediaTypeWorkspaceDelta},
		},
	}
	f.dispatcher.Publisher, err = publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: server.URL, HTTPClient: &http.Client{Transport: run},
		BearerToken: []byte(strings.Repeat("b", 32)), CapabilitySecret: []byte(strings.Repeat("c", 32)),
	})
	require.NoError(t, err)
	return run
}

func (p *publicationRun) publish(session *acpTaskSession) (acpPublicationResult, error) {
	return p.dispatcher.publishWorkspaceDelta(p.ctx, p.task, p.attemptID, p.fence, p.delta.VerifiedBaseline, p.delta, session)
}

func (p *publicationRun) claim(t *testing.T) (*store.BranchClaim, error) {
	t.Helper()
	id, err := store.CanonicalBranchClaimID("github.com/orka-agents/orka", "refs/heads/fix")
	require.NoError(t, err)
	return p.controlStore.GetBranchClaim(p.ctx, id)
}

func publicationRequest[T any](t *testing.T, p *publicationRun, path string) T {
	t.Helper()
	require.Len(t, p.bodies[path], 1, path)
	var request T
	require.NoError(t, json.Unmarshal(p.bodies[path][0], &request))
	return request
}

func TestPublicationSendsEachStepOnlyItsOwnCredential(t *testing.T) {
	for _, continuation := range []bool{false, true} {
		t.Run(map[bool]string{false: "new branch", true: "session continuation"}[continuation], func(t *testing.T) {
			p := newPublicationRun(t)
			var session *acpTaskSession
			source := publisherservice.CredentialReference{Name: "source-read", Role: publisherservice.CredentialRoleSourceRead}
			if continuation {
				session = &acpTaskSession{
					Binding: ACPRuntimeSessionBinding{SessionUID: "session-uid"},
					VerifiedBaseline: &store.VerifiedBranchBaseline{
						RepositoryID: "github.com/orka-agents/orka", Ref: "refs/heads/fix", SHA: p.task.Spec.Workspace.ExpectedRemoteSHA,
					},
				}
				source = publisherservice.CredentialReference{Name: "target-read", Role: publisherservice.CredentialRoleTargetRead}
			}
			_, err := p.publish(session)
			require.NoError(t, err)
			targetRead := publisherservice.CredentialReference{Name: "target-read", Role: publisherservice.CredentialRoleTargetRead}
			for step, credentials := range map[string]struct {
				want publisherservice.CredentialReference
				got  *publisherservice.CredentialReference
			}{
				"preflight":    {targetRead, publicationRequest[publisherservice.PublicationPreflightRequest](t, p, publisherservice.PublicationPreflightPath).CredentialRef},
				"prepare":      {source, publicationRequest[publisherservice.PublicationPrepareRequest](t, p, publisherservice.PublicationPreparePath).SourceCredentialRef},
				"push":         {publisherservice.CredentialReference{Name: "target-write", Role: publisherservice.CredentialRoleTargetWrite}, publicationRequest[publisherservice.PublicationPublishRequest](t, p, publisherservice.PublicationPublishPath).CredentialRef},
				"verify":       {targetRead, publicationRequest[publisherservice.PublicationVerifyRequest](t, p, publisherservice.PublicationVerifyPath).CredentialRef},
				"pull request": {publisherservice.CredentialReference{Name: "forge", Role: publisherservice.CredentialRoleForge}, publicationRequest[publisherservice.PullRequestReconcileRequest](t, p, publisherservice.PullRequestReconcilePath).CredentialRef},
			} {
				require.NotNil(t, credentials.got, step)
				require.Equal(t, credentials.want.Name, credentials.got.Name, step)
				require.Equal(t, credentials.want.Role, credentials.got.Role, step)
			}
		})
	}
}

func TestPublicationSettlesAnUnacknowledgedPushWithoutPushingAgain(t *testing.T) {
	unavailable := publicationFailure{status: http.StatusBadGateway, code: "unavailable", retryable: true}
	for _, landed := range []bool{true, false} {
		t.Run(map[bool]string{true: "push landed", false: "push could not be observed"}[landed], func(t *testing.T) {
			p := newPublicationRun(t)
			p.fail[publisherservice.PublicationPublishPath] = unavailable
			wantDelivery, wantEffect := corev1alpha1.TaskDeliveryStateVerifiedExact, store.ExternalEffectSucceeded
			if !landed {
				p.fail[publisherservice.PublicationVerifyPath] = unavailable
				wantDelivery, wantEffect = corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, store.ExternalEffectOutcomeUnknown
			}
			result, err := p.publish(nil)
			require.Equal(t, landed, err == nil)
			require.Equal(t, wantDelivery, result.Status.State)
			effectID, err := (store.ExternalEffectIdentity{
				Kind: publisherPublishOperation, Namespace: p.task.Namespace, AggregateID: result.PublicationID, OperationID: publicationOperationID("publish", p.task),
			}).CanonicalID()
			require.NoError(t, err)
			effect, err := p.controlStore.GetExternalEffect(p.ctx, effectID)
			require.NoError(t, err)
			require.Equal(t, wantEffect, effect.State)
			_, claimErr := p.claim(t)
			if landed {
				var settled publisherservice.PublicationPublishResponse
				require.NoError(t, json.Unmarshal(effect.Response, &settled))
				require.Equal(t, strings.Repeat("3", 40), settled.Receipt.ExpectedCommitOID)
				require.Equal(t, strings.Repeat("3", 40), settled.Receipt.ObservedRemote.OID)
				require.Equal(t, strings.Repeat("1", 40), settled.Receipt.RemoteBefore.OID)
				require.ErrorIs(t, claimErr, store.ErrNotFound)
			} else {
				require.NoError(t, claimErr)
				require.Empty(t, p.bodies[publisherservice.PullRequestReconcilePath])
			}
			_, err = p.publish(nil)
			require.Error(t, err)
			require.Len(t, p.bodies[publisherservice.PublicationPublishPath], 1)
		})
	}
}

func TestPublicationRefusedBeforePushReleasesItsBranch(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		setup func(*publicationRun)
		want  corev1alpha1.TaskDeliveryState
	}{
		{"unsafe delta", func(p *publicationRun) { p.delta.PublicationSafe = false }, ""},
		{"delta outside the workspace subpath", func(p *publicationRun) { p.delta.RelativeRoot = "elsewhere" }, ""},
		{"missing write credential", func(p *publicationRun) {
			p.task.Spec.Workspace.PublicationCredentialRef = nil
		}, corev1alpha1.TaskDeliveryStateCredentialBlocked},
		{"preflight refused", func(p *publicationRun) {
			p.fail[publisherservice.PublicationPreflightPath] = publicationFailure{status: http.StatusBadRequest, code: "refused"}
		}, corev1alpha1.TaskDeliveryStateDeliveryConflict},
		{"prepare refused", func(p *publicationRun) {
			p.fail[publisherservice.PublicationPreparePath] = publicationFailure{status: http.StatusBadRequest, code: "refused"}
		}, corev1alpha1.TaskDeliveryStateDeliveryConflict},
		{"prepare credential refused", func(p *publicationRun) {
			p.fail[publisherservice.PublicationPreparePath] = publicationFailure{status: http.StatusForbidden, code: "refused"}
		}, corev1alpha1.TaskDeliveryStateCredentialBlocked},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			p := newPublicationRun(t)
			scenario.setup(p)
			_, err := p.publish(nil)
			require.Error(t, err)
			if scenario.want != "" {
				refusal, ok := errors.AsType[*acpDeliveryError](err)
				require.True(t, ok)
				require.Equal(t, scenario.want, refusal.state)
			}
			require.Empty(t, p.bodies[publisherservice.PublicationPublishPath])
			_, err = p.claim(t)
			require.ErrorIs(t, err, store.ErrNotFound)
		})
	}
}

type prepareEffectUnavailableStore struct {
	store.DurableControlStore
}

func (s prepareEffectUnavailableStore) ReserveExternalEffect(ctx context.Context, request store.ReserveExternalEffectRequest) (*store.ExternalEffect, error) {
	if request.Identity.Kind == publisherPrepareOperation {
		return nil, errors.New("effect store unavailable")
	}
	return s.DurableControlStore.ReserveExternalEffect(ctx, request)
}

func TestPublicationWithUnknownPrepareOutcomeKeepsItsBranch(t *testing.T) {
	p := newPublicationRun(t)
	p.dispatcher.Store = prepareEffectUnavailableStore{p.dispatcher.Store}
	_, err := p.publish(nil)
	refusal, ok := errors.AsType[*acpDeliveryError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, refusal.state)
	require.Empty(t, p.bodies[publisherservice.PublicationPublishPath])
	_, err = p.claim(t)
	require.NoError(t, err)
}

func TestPublicationAfterPushReportsWhatHappenedNext(t *testing.T) {
	t.Run("pull request failure is not reported as delivered", func(t *testing.T) {
		p := newPublicationRun(t)
		p.fail[publisherservice.PullRequestReconcilePath] = publicationFailure{status: http.StatusBadRequest, code: "refused"}
		result, err := p.publish(nil)
		require.Error(t, err)
		require.Equal(t, corev1alpha1.TaskDeliveryStatePublicationOutcomeUnknown, result.Status.State)
		require.Nil(t, result.Status.PRReceipt)
	})
	t.Run("late cancellation still reports the delivered commit", func(t *testing.T) {
		p := newPublicationRun(t)
		p.before[publisherservice.PublicationVerifyPath] = func() {
			current := &corev1alpha1.Task{}
			if err := p.kubeClient.Get(p.ctx, client.ObjectKeyFromObject(p.task), current); err != nil {
				t.Error(err)
				return
			}
			current.Annotations = map[string]string{labels.AnnotationCancelRequested: "true"}
			if err := p.kubeClient.Update(p.ctx, current); err != nil {
				t.Error(err)
			}
		}
		result, err := p.publish(nil)
		require.NoError(t, err)
		require.Equal(t, corev1alpha1.TaskDeliveryStateVerifiedExact, result.Status.State)
		require.Equal(t, corev1alpha1.TaskDeliveryReasonCancellationRequestedAfterPublish, result.Status.Reason)
	})
}

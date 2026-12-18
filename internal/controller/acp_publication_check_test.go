package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

func publicationCheckFixture() (*corev1alpha1.Task, harnessv2.WorkspaceDeltaDescriptor) {
	head := strings.Repeat("a", 40)
	parent := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "fix", UID: "parent-uid", CreationTimestamp: metav1.Now()},
		Spec: corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: &corev1alpha1.WorkspaceConfig{
			Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: "https://github.com/example/project", Ref: head,
			ExpectedRemoteSHA: head, PushBranch: "fix", ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "checkout"},
			Publication: &corev1alpha1.TaskPublicationSpec{Validation: &corev1alpha1.TaskPublicationValidationSpec{
				Image:                    "ghcr.io/example/check@sha256:" + strings.Repeat("f", 64),
				PublicationCredentialRef: corev1alpha1.WorkspaceCredentialReference{Name: "push"},
			}},
		}},
		Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt"}},
	}
	return parent, harnessv2.WorkspaceDeltaDescriptor{
		VerifiedBaseline: harnessv2.WorkspaceBaseline{Revision: head, Artifact: &harnessv2.ArtifactReference{
			ArtifactID: "head", Digest: artifactcap.DigestBytes([]byte("baseline")), SizeBytes: 1024, MediaType: artifactcap.MediaTypeWorkspaceTar,
		}},
		Artifact:        &harnessv2.ArtifactReference{ArtifactID: "delta", Digest: artifactcap.DigestBytes([]byte("delta")), SizeBytes: 256, MediaType: artifactcap.MediaTypeWorkspaceDelta},
		PublicationSafe: true, NoFollowVerified: true,
	}
}

func TestPublicationCheckRefusesChangedValidation(t *testing.T) {
	parent, _ := publicationCheckFixture()
	live := parent.DeepCopy()
	r := &TaskReconciler{}
	reason := func(frozen, current *corev1alpha1.Task) string {
		t.Helper()
		msg, err := r.unavailableACPPublicationCapability(t.Context(), frozen, current)
		require.NoError(t, err)
		return msg
	}
	require.Empty(t, reason(parent, live))
	live.Spec.Workspace.Publication.Validation.Image = "ghcr.io/example/other@sha256:" + strings.Repeat("b", 64)
	require.NotEmpty(t, reason(parent, live))
	live.Spec.Workspace.Publication = nil
	require.NotEmpty(t, reason(parent, live))
	require.NotEmpty(t, reason(live, parent))
}

func TestPublicationCheckPreflight(t *testing.T) {
	parent, _ := publicationCheckFixture()
	require.NoError(t, validateACPWorkspacePreflight(parent))
	w := parent.Spec.Workspace
	require.Nil(t, w.PublicationCredentialRef)
	require.Equal(t, "push", w.PublicationWriteCredential().Name)
	for name, change := range map[string]func(w *corev1alpha1.WorkspaceConfig){
		"tag": func(w *corev1alpha1.WorkspaceConfig) { w.Publication.Validation.Image = "example:latest" },
		"tag and digest": func(w *corev1alpha1.WorkspaceConfig) {
			w.Publication.Validation.Image = strings.Replace(w.Publication.Validation.Image, "@", ":latest@", 1)
		},
		"unstable ref":       func(w *corev1alpha1.WorkspaceConfig) { w.Ref = "main" },
		"different head":     func(w *corev1alpha1.WorkspaceConfig) { w.ExpectedRemoteSHA = strings.Repeat("b", 40) },
		"read":               func(w *corev1alpha1.WorkspaceConfig) { w.Intent = corev1alpha1.WorkspaceIntentRead },
		"subpath":            func(w *corev1alpha1.WorkspaceConfig) { w.SubPath = "pkg" },
		"ungated credential": func(w *corev1alpha1.WorkspaceConfig) { w.PublicationCredentialRef = w.PublicationWriteCredential() },
		"missing credential": func(w *corev1alpha1.WorkspaceConfig) { w.Publication.Validation.PublicationCredentialRef.Name = "" },
		"old server":         func(w *corev1alpha1.WorkspaceConfig) { w.Publication = nil },
		"comment": func(w *corev1alpha1.WorkspaceConfig) {
			w.Publication.Comment = &corev1alpha1.TaskPublicationCommentSpec{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := parent.DeepCopy()
			change(bad.Spec.Workspace)
			require.Error(t, validateACPWorkspacePreflight(bad))
		})
	}
	parent.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "prior"}
	require.Error(t, validateACPWorkspacePreflight(parent))
}

func publicationCheckScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	return scheme
}

func TestPublicationCheckConfinement(t *testing.T) {
	parent, delta := publicationCheckFixture()
	check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, delta.VerifiedBaseline.Artifact)
	require.NoError(t, err)
	child := check.child.DeepCopy()
	child.UID = "child"
	cl := fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent).Build()
	signingKey := []byte(strings.Repeat("k", artifactcap.MinSecretBytes))
	require.Empty(t, child.Spec.Image)
	require.True(t, metav1.IsControlledBy(child, parent))
	require.Equal(t, parent.Name, labels.ParentTaskName(child.Labels, child.Annotations))
	require.Error(t, verifyPublicationCheckOwner(t.Context(), cl, child, signingKey))
	d := &ACPDispatcher{ArtifactCapabilitySecret: signingKey, ArtifactReservations: &stubArtifactReservationRecorder{}}
	auth, err := check.grants(t.Context(), d, time.Now().UTC())
	require.NoError(t, err)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: parent.Namespace, Name: child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], UID: "authorization", OwnerReferences: child.OwnerReferences},
		Type:       corev1.SecretTypeOpaque, Data: auth,
	}
	require.NoError(t, cl.Create(t.Context(), secret))
	require.Error(t, verifyPublicationCheckOwner(t.Context(), cl, child, []byte(strings.Repeat("x", artifactcap.MinSecretBytes))))
	require.NoError(t, verifyPublicationCheckOwner(t.Context(), cl, child, signingKey))
	require.True(t, isConfinedVerificationTask(child, false))
	require.Equal(t, corev1alpha1.WorkspaceIntentRead, child.Spec.Workspace.Intent)
	require.Nil(t, child.Spec.Workspace.PublicationWriteCredential())
	require.Nil(t, child.Spec.Workspace.ReadCredentialRef)
	require.Len(t, secret.Data, 2)
	require.Contains(t, secret.Data, publicationCheckBaselineKey)
	require.Contains(t, secret.Data, repositoryMonitorValidationDeltaCapabilityKey)
	job, err := setupJobBuilder().Build(t.Context(), child, nil, nil)
	require.NoError(t, err)
	pod := job.Spec.Template.Spec
	assertRepositoryMonitorValidationProcessIsolation(t, job, child)
	assertAutomountServiceAccountToken(t, pod.AutomountServiceAccountToken, false)
	require.Len(t, pod.InitContainers, 4)
	require.Equal(t, workspacePreparationInitContainerName, pod.InitContainers[0].Name)
	require.Equal(t, []string{repositoryMonitorValidationDeltaApplyWorkerMode, workspaceRootPath}, pod.InitContainers[0].Args)
	for i, ref := range []*harnessv2.ArtifactReference{delta.VerifiedBaseline.Artifact, delta.Artifact} {
		init := pod.InitContainers[i]
		require.True(t, slices.ContainsFunc(init.Env, func(v corev1.EnvVar) bool { return v.Name == "ORKA_DELTA_MEDIA_TYPE" && v.Value == ref.MediaType }))
		require.True(t, slices.ContainsFunc(init.Env, func(v corev1.EnvVar) bool { return v.Value == ref.Digest }))
		for _, v := range init.Env {
			require.Nil(t, v.ValueFrom)
		}
		for _, v := range init.VolumeMounts {
			require.Empty(t, v.SubPath)
		}
	}
	require.Equal(t, repositoryMonitorValidationDeltaApplyContainer, pod.InitContainers[1].Name)
	require.Equal(t, repositoryMonitorValidationNetworkProbeContainer, pod.InitContainers[2].Name)
	require.Equal(t, repositoryMonitorValidationNetworkGateContainer, pod.InitContainers[3].Name)
	require.Len(t, pod.Containers, 1)
	worker := pod.Containers[0]
	require.Equal(t, publicationValidation(parent).Image, worker.Image)
	require.Equal(t, []string{"/var/run/orka/validation-sandbox/worker"}, worker.Command)
	require.Equal(t, []string{"--run-validation-network-sandbox", "/bin/sh", "-c", "exec /usr/local/bin/orka-check >/dev/null 2>&1"}, worker.Args)
	for _, v := range pod.Volumes {
		if v.Secret != nil {
			_, ok := findVolumeMount(worker.VolumeMounts, v.Name)
			require.False(t, ok)
			require.Equal(t, child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], v.Secret.SecretName)
			require.Len(t, v.Secret.Items, 1)
			for i := range pod.InitContainers {
				_, mounted := findVolumeMount(pod.InitContainers[i].VolumeMounts, v.Name)
				want := i == 0 && v.Secret.Items[0].Key == publicationCheckBaselineKey || i == 1 && v.Secret.Items[0].Key == repositoryMonitorValidationDeltaCapabilityKey
				require.Equal(t, want, mounted)
			}
		}
	}
	for _, env := range worker.Env {
		require.Nil(t, env.ValueFrom)
	}
	mount, ok := findVolumeMount(worker.VolumeMounts, taskWorkspaceVolume)
	require.True(t, ok && mount.ReadOnly)
	tampered := child.DeepCopy()
	tampered.Annotations[labels.AnnotationValidationBaselineDigest] = artifactcap.DigestBytes([]byte("other"))
	require.Error(t, verifyPublicationCheckOwner(t.Context(), cl, tampered, signingKey))
	child.Spec.Args[3] = "true"
	require.Error(t, verifyPublicationCheckOwner(t.Context(), cl, child, signingKey))
	delete(child.Annotations, labels.AnnotationValidationDeltaDigest)
	_, err = setupJobBuilder().Build(t.Context(), child, nil, nil)
	require.Error(t, err)
}

type publicationCheckClient struct {
	client.Client
	change func(*corev1alpha1.Task, *corev1.ConfigMap, *networkingv1.NetworkPolicy)
}

func (cl *publicationCheckClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	obj.SetUID("created")
	child, ok := obj.(*corev1alpha1.Task)
	if !ok {
		return cl.Client.Create(ctx, obj, opts...)
	}
	result := child.DeepCopy()
	result.Status = corev1alpha1.TaskStatus{
		Phase: corev1alpha1.TaskPhaseSucceeded, Attempts: 1, JobUID: "job",
		ExecutionOutcome: &corev1alpha1.TaskWorkloadExecutionOutcome{Phase: corev1alpha1.TaskPhaseSucceeded, Attempt: 1},
	}
	gate := repositoryMonitorValidationGateConfigMap(result)
	gate.Data[repositoryMonitorValidationNetworkGateKey] = repositoryMonitorValidationNetworkGateReady
	policy := repositoryMonitorValidationNetworkPolicy(result)
	cl.change(result, gate, policy)
	if err := cl.Client.Create(ctx, gate); err != nil {
		return err
	}
	if err := cl.Client.Create(ctx, policy); err != nil {
		return err
	}
	return cl.Client.Create(ctx, result, opts...)
}

func TestPublicationCheckDoesNotReissueForExistingChild(t *testing.T) {
	parent, delta := publicationCheckFixture()
	parent.Spec.Workspace.ReadCredentialRef = nil
	check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, delta.VerifiedBaseline.Artifact)
	require.NoError(t, err)
	prior := check.child.DeepCopy()
	prior.UID = "previous"
	prior.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	cl := fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent, prior).Build()
	recorder := &stubArtifactReservationRecorder{}
	d := &ACPDispatcher{Client: cl, APIReader: cl, ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)), ArtifactReservations: recorder}
	proof, err := d.validatePublicationDelta(t.Context(), parent, delta.VerifiedBaseline, delta)
	require.Error(t, err)
	require.Empty(t, proof)
	require.Zero(t, len(recorder.reserved))
	secrets := &corev1.SecretList{}
	require.NoError(t, cl.List(t.Context(), secrets))
	require.Zero(t, len(secrets.Items))
	current := &corev1alpha1.Task{}
	require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(prior), current))
	require.Equal(t, prior.UID, current.UID)
}

func TestPublicationCheckGate(t *testing.T) {
	parent, delta := publicationCheckFixture()
	parent.Spec.Workspace.ReadCredentialRef = nil
	for _, test := range []string{"success", "failed", "exit", "stale", "replaced", "owner", "command", "image", "annotation image", "head", "delta", "baseline", "baseline size", "baseline authorization", "checkout", "size", "redirect", "policy", "gate", "cancel", "missing receipt", "job", "approval"} {
		t.Run(test, func(t *testing.T) {
			cl := &publicationCheckClient{Client: fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent).Build()}
			cl.change = func(child *corev1alpha1.Task, gate *corev1.ConfigMap, policy *networkingv1.NetworkPolicy) {
				switch test {
				case "failed":
					child.Status.Phase = corev1alpha1.TaskPhaseFailed
					child.Status.Message = "untrusted output"
				case "exit":
					child.Status.ExecutionOutcome.ExitCode = new(int32(1))
				case "stale":
					child.Status.Attempts++
				case "replaced":
					child.UID = "replacement"
				case "owner":
					child.OwnerReferences[0].UID = "different"
				case "command":
					child.Spec.Args[3] = "true"
				case "annotation image":
					child.Annotations[labels.AnnotationRepositoryValidationImage] = "untrusted"
				case "image":
					child.Spec.Image = "different"
				case "head":
					child.Spec.Workspace.Ref = strings.Repeat("b", 40)
				case "baseline":
					child.Annotations[labels.AnnotationValidationBaselineDigest] = artifactcap.DigestBytes([]byte("different"))
				case "baseline size":
					child.Annotations[labels.AnnotationValidationBaselineSize] = "200"
				case "baseline authorization":
					child.Annotations[labels.AnnotationValidationBaselineRequestDigest] = artifactcap.DigestBytes([]byte("replacement"))
				case "checkout":
					child.Spec.Workspace.ReadCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "source"}
				case "delta":
					child.Annotations[labels.AnnotationValidationDeltaDigest] = artifactcap.DigestBytes(nil)
				case "size":
					child.Annotations[labels.AnnotationValidationDeltaSize] = "1"
				case "redirect":
					child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret] = "another"
				case "policy":
					policy.Spec.PolicyTypes = nil
				case "gate":
					gate.Data[repositoryMonitorValidationNetworkGateKey] = repositoryMonitorValidationNetworkGatePending
				case "cancel":
					child.Annotations[labels.AnnotationCancelRequested] = "true"
				case "missing receipt":
					child.Status.ExecutionOutcome = nil
				case "job":
					child.Status.JobUID = ""
				case "approval":
					child.Spec.Workspace.PublicationCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "push"}
				}
			}
			recorder := &stubArtifactReservationRecorder{}
			d := &ACPDispatcher{Client: cl, APIReader: cl, ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)), ArtifactReservations: recorder}
			proof, err := d.validatePublicationDelta(t.Context(), parent, delta.VerifiedBaseline, delta)
			if test == "success" {
				require.NoError(t, err)
				require.NotEmpty(t, proof)
				verifyPublicationCheckRecovery(t, d, parent, delta, proof)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "untrusted output")
				require.Empty(t, proof)
			}
			require.Len(t, recorder.reserved, 2)
			require.Equal(t, delta.VerifiedBaseline.Artifact.Digest, recorder.reserved[1].ObjectDigest)
			require.Equal(t, artifactcap.MediaTypeWorkspaceTar, recorder.reserved[1].MediaType)
			require.Equal(t, artifactcap.OperationDownload, recorder.reserved[0].Operation)
			require.Equal(t, delta.Artifact.Digest, recorder.reserved[0].ObjectDigest)
			secrets := &corev1.SecretList{}
			require.NoError(t, cl.List(t.Context(), secrets))
			require.Zero(t, len(secrets.Items))
		})
	}
}

type publicationCheckStore struct {
	store.DurableControlStore
}

type unavailableCheckReader struct {
	client.Reader
	secret bool
}

func (r unavailableCheckReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	_, secret := obj.(*corev1.Secret)
	if secret == r.secret {
		return store.ErrNotReady
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestPublicationCheckRenewal(t *testing.T) {
	parent, delta := publicationCheckFixture()
	check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, delta.VerifiedBaseline.Artifact)
	require.NoError(t, err)
	child := check.child.DeepCopy()
	child.UID = "child"
	signingKey := []byte(strings.Repeat("k", artifactcap.MinSecretBytes))
	recorder := &stubArtifactReservationRecorder{}
	d := &ACPDispatcher{ArtifactCapabilitySecret: signingKey, ArtifactReservations: recorder}
	now := time.Now().UTC()
	data, err := check.grants(t.Context(), d, now.Add(-6*time.Minute))
	require.NoError(t, err)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: parent.Namespace, Name: child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], UID: "auth", OwnerReferences: child.OwnerReferences}, Type: corev1.SecretTypeOpaque, Data: data}
	cl := fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent, child, secret).Build()
	d.Client, d.APIReader = cl, cl
	require.Error(t, verifyPublicationCheckOwner(t.Context(), cl, child, signingKey))
	for _, failSecret := range []bool{false, true} {
		err := verifyPublicationCheckOwner(t.Context(), unavailableCheckReader{cl, failSecret}, child, signingKey)
		require.ErrorIs(t, err, store.ErrNotReady)
		require.NotErrorIs(t, err, errRepositoryMonitorValidationConfinement)
	}
	renewal := &publicationGrantRenewal{secret: secret}
	_, err = check.renew(t.Context(), d, cl, "replacement", renewal, now)
	require.Error(t, err)
	replaced := secret.DeepCopy()
	replaced.UID = "replacement"
	_, err = check.renew(t.Context(), d, cl, child.UID, &publicationGrantRenewal{secret: replaced}, now)
	require.Error(t, err)
	require.Len(t, recorder.reserved, 2)
	done, err := check.renew(t.Context(), d, cl, child.UID, renewal, now)
	require.NoError(t, err)
	require.False(t, done)
	require.Len(t, recorder.reserved, 4)
	require.Equal(t, recorder.reserved[:2], recorder.reserved[2:])
	require.NoError(t, verifyPublicationCheckOwner(t.Context(), cl, child, signingKey))
	require.NotEqual(t, data[publicationCheckBaselineKey], secret.Data[publicationCheckBaselineKey])
	gate := repositoryMonitorValidationGateConfigMap(child)
	gate.Data[repositoryMonitorValidationNetworkGateKey] = repositoryMonitorValidationNetworkGateReady
	require.NoError(t, cl.Create(t.Context(), gate))
	done, err = check.renew(t.Context(), d, cl, child.UID, renewal, now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, done)
	require.Len(t, recorder.reserved, 4)
}

func TestPublicationCheckRequiresExactBaseline(t *testing.T) {
	parent, delta := publicationCheckFixture()
	d := &ACPDispatcher{}
	baseline := delta.VerifiedBaseline
	baseline.Artifact = nil
	_, err := d.validatePublicationDelta(t.Context(), parent, baseline, delta)
	require.Error(t, err)
	delta.VerifiedBaseline = baseline
	_, err = d.validatePublicationDelta(t.Context(), parent, baseline, delta)
	require.Error(t, err)
}

func (*publicationCheckStore) CreatePublication(_ context.Context, p *store.Publication, _ store.ControllerEpochFence) (*store.Publication, error) {
	return p, nil
}

func verifyPublicationCheckRecovery(t *testing.T, d *ACPDispatcher, parent *corev1alpha1.Task, delta harnessv2.WorkspaceDeltaDescriptor, proof string) {
	t.Helper()
	d.Store = &publicationCheckStore{}
	source, err := workspaceRepository(parent.Spec.Workspace)
	require.NoError(t, err)
	claim := store.BranchClaim{ID: "claim", Generation: 1, LastVerified: store.RemoteRefState{SHA: delta.VerifiedBaseline.Revision}}
	pub, err := d.ensurePublication(t.Context(), parent, "attempt", store.ControllerEpochFence{}, "", source, delta.VerifiedBaseline.Revision, source, "refs/heads/fix", claim, delta, proof)
	require.NoError(t, err)
	recovery := persistedPublicationRecoveryContext{task: parent, attemptID: "attempt", source: source, target: source, claim: &claim, artifact: *delta.Artifact}
	require.True(t, d.publicationCheckStillValid(t.Context(), pub, recovery))
	pub.ArtifactDigest = artifactcap.DigestBytes([]byte("changed"))
	require.False(t, d.publicationCheckStillValid(t.Context(), pub, recovery))
	pub.ArtifactDigest = delta.Artifact.Digest
	pub.RequestDigest = artifactcap.DigestBytes([]byte("wrong proof"))
	require.False(t, d.publicationCheckStillValid(t.Context(), pub, recovery))
}

type interruptedPublicationUpdate struct {
	client.Client
	mode   string
	writes int
	first  *corev1.Secret
}

func (c *interruptedPublicationUpdate) Update(ctx context.Context, obj client.Object, options ...client.UpdateOption) error {
	c.writes++
	if c.writes == 1 {
		c.first = obj.(*corev1.Secret).DeepCopy()
		if c.mode == "late" || c.mode == "dropped" || c.mode == "expired" {
			return context.DeadlineExceeded
		}
		if c.mode == "foreign" {
			c.first.Data[publicationCheckBaselineKey][0] ^= 1
		}
		if err := c.Client.Update(ctx, c.first, options...); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	if c.mode == "late" && c.writes == 2 {
		if err := c.Client.Update(ctx, c.first, options...); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, obj, options...)
}

func TestPublicationCheckRenewalLostResponse(t *testing.T) {
	for _, mode := range []string{"committed", "late", "dropped", "foreign", "overdue", "expired"} {
		t.Run(mode, func(t *testing.T) {
			parent, delta := publicationCheckFixture()
			check, err := newPublicationCheck(parent, delta.VerifiedBaseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, delta.VerifiedBaseline.Artifact)
			require.NoError(t, err)
			child := check.child.DeepCopy()
			child.UID = "child"
			recorder := &stubArtifactReservationRecorder{}
			d := &ACPDispatcher{ArtifactCapabilitySecret: []byte(strings.Repeat("k", artifactcap.MinSecretBytes)), ArtifactReservations: recorder}
			now := time.Now().UTC()
			data, err := check.grants(t.Context(), d, now.Add(-publicationCheckRenewInterval))
			require.NoError(t, err)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: parent.Namespace, Name: child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], UID: "initial", OwnerReferences: child.OwnerReferences}, Type: corev1.SecretTypeOpaque, Data: data}
			reader := fake.NewClientBuilder().WithScheme(publicationCheckScheme(t)).WithObjects(parent, child, secret).Build()
			writer := &interruptedPublicationUpdate{Client: reader, mode: mode}
			d.Client, d.APIReader = writer, reader
			renewal := &publicationGrantRenewal{secret: secret}
			_, err = check.renew(t.Context(), d, reader, child.UID, renewal, now)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.True(t, renewal.due(now.Add(prePushDeltaPollInterval)))
			retry := now.Add(prePushDeltaPollInterval)
			if mode == "late" {
				_, err = check.renew(t.Context(), d, reader, child.UID, renewal, retry)
				require.True(t, apierrors.IsConflict(err))
				retry = retry.Add(prePushDeltaPollInterval)
			}
			if mode == "overdue" {
				retry = now.Add(2 * publicationCheckRenewInterval)
			}
			if mode == "expired" {
				retry = now.Add(prePushDeltaCapabilityTTL)
			}
			ready, err := check.renew(t.Context(), d, reader, child.UID, renewal, retry)
			if mode == "foreign" {
				var conflict *acpDeliveryError
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, prePushValidationConflictReason, string(conflict.reason))
				require.Equal(t, 1, writer.writes)
				require.True(t, reflect.DeepEqual(secret.Data, data))
				return
			}
			require.NoError(t, err)
			require.False(t, ready)
			require.False(t, renewal.due(retry))
			live := &corev1.Secret{}
			require.NoError(t, reader.Get(t.Context(), client.ObjectKeyFromObject(secret), live))
			require.True(t, reflect.DeepEqual(live.Data, secret.Data))
			require.Equal(t, live.ResourceVersion, secret.ResourceVersion)
			require.False(t, reflect.DeepEqual(live.Data, data))
			if mode == "overdue" || mode == "expired" {
				require.False(t, reflect.DeepEqual(live.Data, writer.first.Data))
				require.Equal(t, 2, writer.writes)
				require.Len(t, recorder.reserved, 6)
				require.True(t, renewal.due(retry.Add(publicationCheckRenewInterval)))
				return
			}
			require.True(t, renewal.due(now.Add(publicationCheckRenewInterval)))
			require.Len(t, recorder.reserved, 4)
			require.NoError(t, verifyPublicationCheckOwner(t.Context(), reader, child, d.ArtifactCapabilitySecret))
			require.True(t, reflect.DeepEqual(live.Data, writer.first.Data))
			if mode == "committed" {
				require.Equal(t, 1, writer.writes)
			} else {
				require.Equal(t, 2, writer.writes)
			}
		})
	}
}

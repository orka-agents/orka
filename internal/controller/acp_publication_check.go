package controller

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	publicationCheckReadKey     = "checkout"
	publicationCheckCreator     = "publication-validator"
	publicationCheckStage       = "publication-check"
	publicationCheckCommand     = "exec /usr/local/bin/orka-check >/dev/null 2>&1"
	publicationCheckUnavailable = "PublicationValidationUnavailable"
)

func publicationValidation(task *corev1alpha1.Task) *corev1alpha1.TaskPublicationValidationSpec {
	if task == nil || task.Spec.Workspace == nil || task.Spec.Workspace.Publication == nil {
		return nil
	}
	return task.Spec.Workspace.Publication.Validation
}

func validatePublicationCheck(task *corev1alpha1.Task) error {
	spec := publicationValidation(task)
	if spec == nil {
		return nil
	}
	w := task.Spec.Workspace
	if task.Spec.Type != corev1alpha1.TaskTypeAgent || w.Intent != corev1alpha1.WorkspaceIntentWrite ||
		w.PublicationCredentialRef != nil || spec.PublicationCredentialRef.Name == "" || w.Publication.Comment != nil {
		return fmt.Errorf("publication validation requires an agent write Task with a single gated push credential and no comment")
	}
	if w.Ref != w.ExpectedRemoteSHA || store.ValidateGitObjectID("head", w.Ref) != nil ||
		w.Branch != "" || w.SubPath != "" || task.Spec.SessionRef != nil {
		return fmt.Errorf("publication validation requires a standalone Task at the repository root with ref equal to expectedRemoteSHA")
	}
	name, _, _ := strings.Cut(spec.Image, "@")
	if !tools.ValidRepositoryValidationImage(spec.Image) || strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		return fmt.Errorf("publication validation requires a digest-pinned image without a tag")
	}
	_, err := repositoryMonitorValidationProbeAddress(task)
	return err
}

func isPublicationCheck(task *corev1alpha1.Task) bool {
	return task != nil && task.Labels[labels.LabelSecurityStage] == publicationCheckStage
}

type publicationCheck struct {
	child    *corev1alpha1.Task
	download artifactcap.OperationRequest
}

func newPublicationCheck(parent *corev1alpha1.Task, revision, digest string, size int64) (*publicationCheck, error) {
	spec := publicationValidation(parent)
	if spec == nil || parent.UID == "" || validatePublicationCheck(parent) != nil ||
		revision != parent.Spec.Workspace.Ref || size <= 0 || artifactcap.ValidateObjectDigest(digest) != nil {
		return nil, publicationCheckFailure(prePushValidationConflictReason)
	}
	workspace := prePushDeltaValidationWorkspace(parent, nil, revision)
	name := prePushDeltaValidationTaskName("check", string(parent.UID), "patched", revision, workspace.GitRepo, "", digest, spec.Image, publicationCheckCommand)
	if workspace.ReadCredentialRef != nil {
		workspace.ReadCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: name + "-delta-cap", Key: publicationCheckReadKey}
	}
	download := artifactcap.OperationRequest{
		Operation: artifactcap.OperationDownload, ObjectDigest: digest,
		Identity:      artifactcap.Identity{Namespace: parent.Namespace, TaskID: string(parent.UID)},
		ContentLength: size, MediaType: artifactcap.MediaTypeWorkspaceDelta, OperationID: "prepush-validate-" + name,
	}
	requestDigest, err := artifactcap.RequestDigest(download)
	if err != nil {
		return nil, publicationCheckFailure(prePushValidationConflictReason)
	}
	child := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: parent.Namespace, Name: name,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, corev1alpha1.GroupVersion.WithKind(taskResourceKind))},
			Labels: map[string]string{
				labels.LabelCreatedBy: publicationCheckCreator, labels.LabelManaged: scheduledRunLabelValue,
				labels.LabelParentTask:   labels.SelectorValue(parent.Name),
				labels.LabelSecurityMode: prePushMode, labels.LabelSecurityStage: publicationCheckStage,
			},
			Annotations: map[string]string{
				labels.AnnotationParentTaskName:                  parent.Name,
				labels.AnnotationParentTaskUID:                   string(parent.UID),
				labels.AnnotationParentTaskNamespace:             parent.Namespace,
				labels.AnnotationRepositoryValidationImage:       spec.Image,
				labels.AnnotationWorkspaceInitContainer:          scheduledRunLabelValue,
				labels.AnnotationValidationDeltaDigest:           digest,
				labels.AnnotationValidationDeltaSize:             strconv.FormatInt(size, 10),
				labels.AnnotationValidationDeltaRequestDigest:    requestDigest,
				labels.AnnotationValidationDeltaCapabilitySecret: name + "-delta-cap",
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeContainer, Workspace: workspace,
			Command: []string{repositoryMonitorValidationNetworkSandboxMount + "/" + repositoryMonitorValidationNetworkSandboxBinary},
			Args:    []string{repositoryMonitorValidationSandboxWorkerMode, patchVerifyShell, "-c", publicationCheckCommand},
			Timeout: &metav1.Duration{Duration: patchVerifyTimeout}, Priority: new(int32(745)),
		},
	}
	return &publicationCheck{child: child, download: download}, nil
}

func publicationCheckFailure(reason string) *acpDeliveryError {
	return &acpDeliveryError{
		state: corev1alpha1.TaskDeliveryStateDeliveryConflict, outcome: corev1alpha1.TaskDeliveryOutcomeDeliveryConflict,
		reason: corev1alpha1.TaskDeliveryReason(reason), message: "the isolated repository check did not verify this change",
	}
}

func (check *publicationCheck) matches(current *corev1alpha1.Task) bool {
	want := check.child
	if current == nil || current.UID == "" || current.DeletionTimestamp != nil ||
		current.Name != want.Name || current.Namespace != want.Namespace ||
		!reflect.DeepEqual(metav1.GetControllerOf(current), metav1.GetControllerOf(want)) ||
		!reflect.DeepEqual(taskSpecWithServerDefaults(current.Spec), taskSpecWithServerDefaults(want.Spec)) {
		return false
	}
	if _, cancelled := current.Annotations[labels.AnnotationCancelRequested]; cancelled {
		return false
	}
	for k, v := range want.Labels {
		if current.Labels[k] != v {
			return false
		}
	}
	for k, v := range want.Annotations {
		if current.Annotations[k] != v {
			return false
		}
	}
	return current.Annotations[labels.AnnotationValidationDeltaRelativeRoot] == "" &&
		current.Annotations[labels.AnnotationTransactionTokenSecret] == ""
}

func verifyPublicationCheckOwner(ctx context.Context, reader client.Reader, child *corev1alpha1.Task, signingKey []byte) error {
	owner := metav1.GetControllerOf(child)
	if owner == nil || owner.Kind != taskResourceKind || owner.APIVersion != corev1alpha1.GroupVersion.String() {
		return repositoryMonitorValidationConfinementErrorf("publication check lacks its owning Task")
	}
	parent := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: child.Namespace, Name: owner.Name}, parent); err != nil {
		return err
	}
	size, err := strconv.ParseInt(child.Annotations[labels.AnnotationValidationDeltaSize], 10, 64)
	_, cancelled := parent.Annotations[labels.AnnotationCancelRequested]
	if err != nil || cancelled || parent.UID != owner.UID || parent.DeletionTimestamp != nil || parent.Status.Phase.IsTerminal() || parent.Spec.Workspace == nil {
		return repositoryMonitorValidationConfinementErrorf("invalid publication check parent or artifact")
	}
	check, err := newPublicationCheck(parent, parent.Spec.Workspace.Ref, child.Annotations[labels.AnnotationValidationDeltaDigest], size)
	if err != nil || !check.matches(child) {
		return repositoryMonitorValidationConfinementErrorf("publication check does not match its parent")
	}
	return check.verifyCapability(ctx, reader, signingKey)
}

func (check *publicationCheck) verifyCapability(ctx context.Context, reader client.Reader, signingKey []byte) error {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: check.child.Namespace, Name: check.child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret]}
	if err := reader.Get(ctx, key, secret); err != nil || secret.UID == "" || secret.DeletionTimestamp != nil ||
		secret.Immutable == nil || !*secret.Immutable || !reflect.DeepEqual(secret.OwnerReferences, check.child.OwnerReferences) {
		return repositoryMonitorValidationConfinementErrorf("missing or untrusted publication check authorization")
	}
	op := check.download
	_, err := artifactcap.Verify(signingKey, string(secret.Data[repositoryMonitorValidationDeltaCapabilityKey]), artifactcap.PresentedRequest{
		Method: op.Method(), Path: op.Path(), ObjectDigest: op.ObjectDigest, ContentLength: op.ContentLength,
		MediaType: op.MediaType, RequestDigest: check.child.Annotations[labels.AnnotationValidationDeltaRequestDigest],
	}, time.Now().UTC())
	if err != nil {
		return repositoryMonitorValidationConfinementErrorf("invalid publication check authorization")
	}
	return nil
}

func (d *ACPDispatcher) publicationCheckCheckout(ctx context.Context, parent *corev1alpha1.Task) ([]byte, error) {
	if parent.Spec.Workspace.ReadCredentialRef == nil {
		return nil, nil
	}
	attemptID, err := promptAttemptIDFromTask(parent)
	if err != nil || d.Store == nil {
		return nil, publicationCheckFailure(publicationCheckUnavailable)
	}
	attempt, err := d.Store.GetPromptAttempt(ctx, attemptID)
	binding := promptAttemptCredentialBinding(attempt, store.PromptCredentialSourceRead)
	if err != nil || binding == nil || binding.Scheme != store.PromptCredentialBindingSchemeV1 {
		return nil, publicationCheckFailure(publicationCheckUnavailable)
	}
	return d.verifiedWorkspaceCredential(ctx, parent, parent.Spec.Workspace.ReadCredentialRef, *binding, "validation checkout")
}

func (d *ACPDispatcher) validatePublicationDelta(ctx context.Context, parent *corev1alpha1.Task, baseline harnessv2.WorkspaceBaseline, delta harnessv2.WorkspaceDeltaDescriptor) (string, error) {
	if publicationValidation(parent) == nil {
		return "", nil
	}
	if delta.Artifact == nil || delta.Artifact.MediaType != artifactcap.MediaTypeWorkspaceDelta ||
		delta.VerifiedBaseline.Revision != baseline.Revision || delta.RelativeRoot != "" {
		return "", publicationCheckFailure(prePushValidationConflictReason)
	}
	check, err := newPublicationCheck(parent, baseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes)
	if err != nil {
		return "", err
	}
	if d.Client == nil || d.ArtifactReservations == nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	reader := uncachedReader(d.APIReader, d.Client)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(check.child), &corev1alpha1.Task{}); err == nil {
		return "", publicationCheckFailure(prePushValidationConflictReason)
	} else if !apierrors.IsNotFound(err) {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	checkout, err := d.publicationCheckCheckout(ctx, parent)
	if err != nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	now := time.Now().UTC()
	auth, err := artifactcap.Issue(d.ArtifactCapabilitySecret, check.download, now, prePushDeltaCapabilityTTL)
	if err != nil || d.ArtifactReservations.Reserve(ctx, check.download, now.Add(prePushDeltaCapabilityTTL+artifactcap.MaxClockSkew)) != nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: parent.Namespace, Name: check.child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], OwnerReferences: check.child.OwnerReferences},
		Type:       corev1.SecretTypeOpaque, Immutable: new(true),
		Data: map[string][]byte{repositoryMonitorValidationDeltaCapabilityKey: []byte(auth.Capability)},
	}
	if checkout != nil {
		secret.Data[publicationCheckReadKey] = checkout
	}
	if err := d.Client.Create(ctx, secret); err != nil || secret.UID == "" {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = d.Client.Delete(cleanup, secret, client.Preconditions{UID: &secret.UID})
	}()
	child := check.child.DeepCopy()
	if err := d.Client.Create(ctx, child); err != nil || !check.matches(child) {
		return "", publicationCheckFailure(prePushValidationConflictReason)
	}
	wait, cancel := context.WithTimeout(ctx, prePushDeltaWaitTimeout)
	defer cancel()
	tick := time.NewTicker(prePushDeltaPollInterval)
	defer tick.Stop()
	for {
		proof, err := check.read(wait, reader, child.UID)
		if err != nil || proof != "" {
			return proof, err
		}
		select {
		case <-wait.Done():
			return "", publicationCheckFailure("PublicationValidationTimeout")
		case <-tick.C:
		}
	}
}

func (check *publicationCheck) read(ctx context.Context, reader client.Reader, expectedUID types.UID) (string, error) {
	current := &corev1alpha1.Task{}
	key := client.ObjectKeyFromObject(check.child)
	if err := reader.Get(ctx, key, current); err != nil || !check.matches(current) || (expectedUID != "" && current.UID != expectedUID) {
		return "", publicationCheckFailure(prePushValidationConflictReason)
	}
	if !current.Status.Phase.IsTerminal() {
		return "", nil
	}
	outcome := current.Status.ExecutionOutcome
	if current.Status.Phase != corev1alpha1.TaskPhaseSucceeded || current.Status.JobUID == "" || outcome == nil ||
		outcome.Phase != corev1alpha1.TaskPhaseSucceeded || outcome.Attempt < 1 || outcome.Attempt != current.Status.Attempts ||
		(outcome.ExitCode != nil && *outcome.ExitCode != 0) {
		return "", publicationCheckFailure(prePushValidationFailedReason)
	}
	gate := &corev1.ConfigMap{}
	policy := &networkingv1.NetworkPolicy{}
	if reader.Get(ctx, key, gate) != nil || gate.DeletionTimestamp != nil || validateRepositoryMonitorValidationGateConfigMap(current, gate) != nil ||
		gate.Data[repositoryMonitorValidationNetworkGateKey] != repositoryMonitorValidationNetworkGateReady ||
		reader.Get(ctx, key, policy) != nil || policy.DeletionTimestamp != nil || validateRepositoryMonitorValidationNetworkPolicy(current, policy) != nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	return mustACPDomainDigest("publication-check", []string{
		string(current.UID), current.Status.JobUID, current.Annotations[labels.AnnotationRepositoryValidationImage], publicationCheckCommand,
		current.Spec.Workspace.Ref, current.Annotations[labels.AnnotationValidationDeltaRequestDigest],
	}), nil
}

func (d *ACPDispatcher) publicationCheckStillValid(ctx context.Context, publication *store.Publication, recovery persistedPublicationRecoveryContext) bool {
	if publicationValidation(recovery.task) == nil {
		return true
	}
	check, err := newPublicationCheck(recovery.task, publication.SourceBaselineSHA, publication.ArtifactDigest, publication.ArtifactSizeBytes)
	if err != nil || publication.ArtifactMediaType != artifactcap.MediaTypeWorkspaceDelta {
		return false
	}
	proof, err := check.read(ctx, uncachedReader(d.APIReader, d.Client), "")
	if err != nil || proof == "" {
		return false
	}
	delta := harnessv2.WorkspaceDeltaDescriptor{VerifiedBaseline: harnessv2.WorkspaceBaseline{Revision: publication.SourceBaselineSHA}, Artifact: &recovery.artifact}
	return publicationMatchesCreation(publication, recovery.task, recovery.attemptID, "", recovery.source, publication.SourceBaselineSHA, recovery.target, publication.TargetRef, recovery.claim, delta, proof)
}

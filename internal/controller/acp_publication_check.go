package controller

import (
	"context"
	"errors"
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
	publicationCheckBaselineKey   = "baseline"
	publicationCheckRenewInterval = 90 * time.Second
	publicationCheckCreator       = "publication-validator"
	publicationCheckStage         = "publication-check"
	publicationCheckCommand       = "exec /usr/local/bin/orka-check >/dev/null 2>&1"
	publicationCheckUnavailable   = "PublicationValidationUnavailable"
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
	baseline artifactcap.OperationRequest
}

func publicationCheckName(parent *corev1alpha1.Task, revision, digest string) string {
	return prePushDeltaValidationTaskName("check", string(parent.UID), "patched", revision, strings.TrimSpace(parent.Spec.Workspace.GitRepo), "", digest, publicationValidation(parent).Image, publicationCheckCommand)
}

func validationBaseline(child *corev1alpha1.Task) *harnessv2.ArtifactReference {
	size, err := strconv.ParseInt(child.Annotations[labels.AnnotationValidationBaselineSize], 10, 64)
	if err != nil {
		return nil
	}
	return &harnessv2.ArtifactReference{Digest: child.Annotations[labels.AnnotationValidationBaselineDigest], SizeBytes: size, MediaType: artifactcap.MediaTypeWorkspaceTar}
}

func newPublicationCheck(parent *corev1alpha1.Task, revision, digest string, size int64, baseline *harnessv2.ArtifactReference) (*publicationCheck, error) {
	spec := publicationValidation(parent)
	if spec == nil || parent.UID == "" || validatePublicationCheck(parent) != nil ||
		revision != parent.Spec.Workspace.Ref || size <= 0 || artifactcap.ValidateObjectDigest(digest) != nil ||
		baseline == nil || baseline.MediaType != artifactcap.MediaTypeWorkspaceTar || baseline.SizeBytes <= 0 || artifactcap.ValidateObjectDigest(baseline.Digest) != nil {
		return nil, publicationCheckFailure(prePushValidationConflictReason)
	}
	workspace := prePushDeltaValidationWorkspace(parent, nil, revision)
	if workspace == nil {
		return nil, publicationCheckFailure(prePushValidationConflictReason)
	}
	workspace.ReadCredentialRef = nil
	name := publicationCheckName(parent, revision, digest)
	download := artifactcap.OperationRequest{
		Operation: artifactcap.OperationDownload, ObjectDigest: digest,
		Identity:      artifactcap.Identity{Namespace: parent.Namespace, TaskID: string(parent.UID)},
		ContentLength: size, MediaType: artifactcap.MediaTypeWorkspaceDelta, OperationID: "prepush-validate-" + name,
	}
	requestDigest, err := artifactcap.RequestDigest(download)
	if err != nil {
		return nil, publicationCheckFailure(prePushValidationConflictReason)
	}
	head := artifactcap.OperationRequest{
		Operation: artifactcap.OperationDownload, ObjectDigest: baseline.Digest, Identity: download.Identity,
		ContentLength: baseline.SizeBytes, MediaType: artifactcap.MediaTypeWorkspaceTar, OperationID: "prepush-baseline-" + name,
	}
	headDigest, err := artifactcap.RequestDigest(head)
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
				labels.AnnotationValidationBaselineDigest:        baseline.Digest,
				labels.AnnotationValidationBaselineSize:          strconv.FormatInt(baseline.SizeBytes, 10),
				labels.AnnotationValidationBaselineRequestDigest: headDigest,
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
	return &publicationCheck{child: child, download: download, baseline: head}, nil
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
	check, err := newPublicationCheck(parent, parent.Spec.Workspace.Ref, child.Annotations[labels.AnnotationValidationDeltaDigest], size, validationBaseline(child))
	if err != nil || !check.matches(child) {
		return repositoryMonitorValidationConfinementErrorf("publication check does not match its parent")
	}
	return check.verifyCapability(ctx, reader, signingKey)
}

func (check *publicationCheck) verifyCapability(ctx context.Context, reader client.Reader, signingKey []byte) error {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: check.child.Namespace, Name: check.child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret]}
	if err := reader.Get(ctx, key, secret); err != nil {
		return err
	}
	if !check.ownsSecret(secret) {
		return repositoryMonitorValidationConfinementErrorf("untrusted publication check authorization")
	}
	for _, grant := range check.downloads() {
		op := grant.request
		_, err := artifactcap.Verify(signingKey, string(secret.Data[grant.key]), artifactcap.PresentedRequest{
			Method: op.Method(), Path: op.Path(), ObjectDigest: op.ObjectDigest, ContentLength: op.ContentLength,
			MediaType: op.MediaType, RequestDigest: grant.digest,
		}, time.Now().UTC())
		if err != nil {
			return repositoryMonitorValidationConfinementErrorf("invalid publication check authorization")
		}
	}
	return nil
}

type checkDownload struct {
	key     string
	request artifactcap.OperationRequest
	digest  string
}

func (check *publicationCheck) downloads() [2]checkDownload {
	return [2]checkDownload{
		{repositoryMonitorValidationDeltaCapabilityKey, check.download, check.child.Annotations[labels.AnnotationValidationDeltaRequestDigest]},
		{publicationCheckBaselineKey, check.baseline, check.child.Annotations[labels.AnnotationValidationBaselineRequestDigest]},
	}
}

func (check *publicationCheck) ownsSecret(secret *corev1.Secret) bool {
	return secret.UID != "" && secret.DeletionTimestamp == nil && secret.Type == corev1.SecretTypeOpaque &&
		(secret.Immutable == nil || !*secret.Immutable) && len(secret.Data) == len(check.downloads()) &&
		reflect.DeepEqual(secret.OwnerReferences, check.child.OwnerReferences)
}

func (check *publicationCheck) grants(ctx context.Context, d *ACPDispatcher, now time.Time) (map[string][]byte, error) {
	data := make(map[string][]byte, 2)
	for _, grant := range check.downloads() {
		auth, err := artifactcap.Issue(d.ArtifactCapabilitySecret, grant.request, now, prePushDeltaCapabilityTTL)
		if err != nil || auth.RequestDigest != grant.digest {
			return nil, publicationCheckFailure(publicationCheckUnavailable)
		}
		if err := d.ArtifactReservations.Reserve(ctx, grant.request, now.Add(prePushDeltaCapabilityTTL+artifactcap.MaxClockSkew)); err != nil {
			return nil, err
		}
		data[grant.key] = []byte(auth.Capability)
	}
	return data, nil
}

type publicationGrantRenewal struct {
	secret   *corev1.Secret
	pending  map[string][]byte
	issuedAt time.Time
}

func (r *publicationGrantRenewal) due(now time.Time) bool {
	return r.pending != nil || !now.Before(r.issuedAt.Add(publicationCheckRenewInterval))
}

func (check *publicationCheck) renew(ctx context.Context, d *ACPDispatcher, reader client.Reader, childUID types.UID, renewal *publicationGrantRenewal, now time.Time) (bool, error) {
	key := client.ObjectKeyFromObject(check.child)
	current := &corev1alpha1.Task{}
	if err := reader.Get(ctx, key, current); err != nil {
		return false, err
	}
	if !check.matches(current) || current.UID != childUID {
		return false, publicationCheckFailure(prePushValidationConflictReason)
	}
	if current.Status.Phase.IsTerminal() {
		return true, nil
	}
	gate := &corev1.ConfigMap{}
	if err := reader.Get(ctx, key, gate); err == nil {
		if gate.DeletionTimestamp != nil || validateRepositoryMonitorValidationGateConfigMap(current, gate) != nil {
			return false, publicationCheckFailure(prePushValidationConflictReason)
		}
		if gate.Data[repositoryMonitorValidationNetworkGateKey] == repositoryMonitorValidationNetworkGateReady {
			return true, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	owner := metav1.GetControllerOf(current)
	parent := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: owner.Name}, parent); err != nil {
		return false, err
	}
	if parent.UID != owner.UID || !parent.DeletionTimestamp.IsZero() || parent.Status.Phase.IsTerminal() || acpTaskCancelRequested(parent) {
		return false, publicationCheckFailure(prePushValidationConflictReason)
	}
	expected, err := newPublicationCheck(parent, check.child.Spec.Workspace.Ref, check.download.ObjectDigest, check.download.ContentLength, validationBaseline(current))
	if err != nil || !expected.matches(current) {
		return false, publicationCheckFailure(prePushValidationConflictReason)
	}
	return false, check.refreshGrants(ctx, d, reader, renewal, now)
}

func (check *publicationCheck) refreshGrants(ctx context.Context, d *ACPDispatcher, reader client.Reader, renewal *publicationGrantRenewal, now time.Time) error {
	secret := renewal.secret
	live := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(secret), live); err != nil {
		return err
	}
	if live.UID != secret.UID || !check.ownsSecret(live) {
		return publicationCheckFailure(prePushValidationConflictReason)
	}
	if !reflect.DeepEqual(live.Data, secret.Data) {
		if !reflect.DeepEqual(live.Data, renewal.pending) {
			return publicationCheckFailure(prePushValidationConflictReason)
		}
		*secret = *live
		renewal.pending = nil
		if !renewal.due(now) {
			return nil
		}
	}
	if renewal.pending == nil || !now.Before(renewal.issuedAt.Add(prePushDeltaCapabilityTTL)) {
		data, err := check.grants(ctx, d, now)
		if err != nil {
			return err
		}
		renewal.pending = data
		renewal.issuedAt = now
	}
	live.Data = renewal.pending
	update := live.DeepCopy()
	if err := d.Client.Update(ctx, update); err != nil {
		return err
	}
	if update.UID != secret.UID || !check.ownsSecret(update) || !reflect.DeepEqual(update.Data, renewal.pending) {
		return publicationCheckFailure(prePushValidationConflictReason)
	}
	*secret = *update
	renewal.pending = nil
	return nil
}

func (d *ACPDispatcher) validatePublicationDelta(ctx context.Context, parent *corev1alpha1.Task, baseline harnessv2.WorkspaceBaseline, delta harnessv2.WorkspaceDeltaDescriptor) (string, error) {
	if publicationValidation(parent) == nil {
		return "", nil
	}
	if delta.Artifact == nil || delta.Artifact.MediaType != artifactcap.MediaTypeWorkspaceDelta ||
		!reflect.DeepEqual(delta.VerifiedBaseline, baseline) || delta.RelativeRoot != "" {
		return "", publicationCheckFailure(prePushValidationConflictReason)
	}
	check, err := newPublicationCheck(parent, baseline.Revision, delta.Artifact.Digest, delta.Artifact.SizeBytes, baseline.Artifact)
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
	now := time.Now().UTC()
	data, err := check.grants(ctx, d, now)
	if err != nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: parent.Namespace, Name: check.child.Annotations[labels.AnnotationValidationDeltaCapabilitySecret], OwnerReferences: check.child.OwnerReferences},
		Type:       corev1.SecretTypeOpaque, Data: data,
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
	renewal := &publicationGrantRenewal{secret: secret, issuedAt: now}
	ready := false
	for {
		proof, err := check.read(wait, reader, child.UID)
		if err == nil && proof != "" {
			return proof, nil
		}
		now = time.Now().UTC()
		if err == nil && !ready && renewal.due(now) {
			ready, err = check.renew(wait, d, reader, child.UID, renewal, now)
		}
		if _, permanent := errors.AsType[*acpDeliveryError](err); permanent {
			return "", err
		}
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return "", publicationCheckFailure(publicationCheckUnavailable)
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
	if err := reader.Get(ctx, key, current); err != nil {
		return "", err
	}
	return check.proof(ctx, reader, current, expectedUID)
}

func (check *publicationCheck) proof(ctx context.Context, reader client.Reader, current *corev1alpha1.Task, expectedUID types.UID) (string, error) {
	key := client.ObjectKeyFromObject(check.child)
	if !check.matches(current) || (expectedUID != "" && current.UID != expectedUID) {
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
	if err := reader.Get(ctx, key, gate); err != nil {
		return "", err
	}
	if err := reader.Get(ctx, key, policy); err != nil {
		return "", err
	}
	if gate.DeletionTimestamp != nil || validateRepositoryMonitorValidationGateConfigMap(current, gate) != nil ||
		gate.Data[repositoryMonitorValidationNetworkGateKey] != repositoryMonitorValidationNetworkGateReady ||
		policy.DeletionTimestamp != nil || validateRepositoryMonitorValidationNetworkPolicy(current, policy) != nil {
		return "", publicationCheckFailure(publicationCheckUnavailable)
	}
	return mustACPDomainDigest("publication-check", []string{
		string(current.UID), current.Status.JobUID, current.Annotations[labels.AnnotationRepositoryValidationImage], publicationCheckCommand,
		current.Spec.Workspace.Ref, current.Annotations[labels.AnnotationValidationDeltaRequestDigest], current.Annotations[labels.AnnotationValidationBaselineRequestDigest],
	}), nil
}

func (d *ACPDispatcher) publicationCheckStillValid(ctx context.Context, publication *store.Publication, recovery persistedPublicationRecoveryContext) bool {
	if publicationValidation(recovery.task) == nil {
		return true
	}
	reader := uncachedReader(d.APIReader, d.Client)
	key := client.ObjectKey{Namespace: recovery.task.Namespace, Name: publicationCheckName(recovery.task, publication.SourceBaselineSHA, publication.ArtifactDigest)}
	child := &corev1alpha1.Task{}
	if err := reader.Get(ctx, key, child); err != nil {
		return false
	}
	check, err := newPublicationCheck(recovery.task, publication.SourceBaselineSHA, publication.ArtifactDigest, publication.ArtifactSizeBytes, validationBaseline(child))
	if err != nil || publication.ArtifactMediaType != artifactcap.MediaTypeWorkspaceDelta {
		return false
	}
	proof, err := check.proof(ctx, reader, child, "")
	if err != nil || proof == "" {
		return false
	}
	delta := harnessv2.WorkspaceDeltaDescriptor{VerifiedBaseline: harnessv2.WorkspaceBaseline{Revision: publication.SourceBaselineSHA}, Artifact: &recovery.artifact}
	return publicationMatchesCreation(publication, recovery.task, recovery.attemptID, "", recovery.source, publication.SourceBaselineSHA, recovery.target, publication.TargetRef, recovery.claim, delta, proof)
}

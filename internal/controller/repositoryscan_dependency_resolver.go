/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
)

const (
	dependencyResolverDefaultTimeout = 10 * time.Minute
	dependencyResolverMaxTimeout     = 30 * time.Minute
	dependencyBundleVolumeName       = "orka-dependency-bundle"
	dependencyResolverCargoCheckName = "check-cargo-workspace"
	dependencyResolverCargoCheckMode = "--check-cargo-workspace"
	dependencyResolverMaxAttempts    = 2
	dependencyResolverMaxTasks       = 64
	dependencyBundleFreshness        = 24 * time.Hour
)

func isRepositoryScanDependencyResolverTask(task *corev1alpha1.Task) bool {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeContainer {
		return false
	}
	if task.Labels[labels.LabelCreatedBy] != repositorySecurityTaskCreator ||
		task.Labels[labels.LabelSecurityStage] != security.StageDependencyResolve {
		return false
	}
	owner := metav1.GetControllerOf(task)
	return owner != nil &&
		owner.APIVersion == corev1alpha1.GroupVersion.String() &&
		owner.Kind == repositoryScanResourceKind
}

func validateRepositoryScanDependencyResolutionSpec(spec *corev1alpha1.RepositoryScanDependencyResolutionSpec) string {
	if spec == nil {
		return ""
	}
	policy := security.DependencyResolutionPolicy{
		Ecosystem:       spec.Ecosystem,
		MirrorURL:       spec.MirrorURL,
		ResolverImage:   spec.ResolverImage,
		BundleClaimName: spec.BundleClaimName,
	}
	if err := security.ValidateDependencyResolutionPolicy(policy); err != nil {
		return fmt.Sprintf("controller patch verification dependencyResolution is invalid: %v", err)
	}
	if spec.Timeout != nil {
		if spec.Timeout.Duration < time.Second || spec.Timeout.Duration > dependencyResolverMaxTimeout {
			return fmt.Sprintf("controller patch verification dependencyResolution timeout must be between 1s and %s", dependencyResolverMaxTimeout)
		}
	}
	return ""
}

func effectiveDependencyResolverTimeout(spec *corev1alpha1.RepositoryScanDependencyResolutionSpec) time.Duration {
	if spec != nil && spec.Timeout != nil && spec.Timeout.Duration >= time.Second && spec.Timeout.Duration <= dependencyResolverMaxTimeout {
		return spec.Timeout.Duration
	}
	return dependencyResolverDefaultTimeout
}

func dependencyResolverTaskName(scanName, phase, commitSHA, ecosystem, bundleDigest, resolverImage, bundleClaim, script string, timeout time.Duration) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		scanName,
		phase,
		strings.TrimSpace(commitSHA),
		security.NormalizeDependencyEcosystem(ecosystem),
		strings.TrimSpace(bundleDigest),
		strings.TrimSpace(resolverImage),
		strings.TrimSpace(bundleClaim),
		script,
		timeout.String(),
	}, "\n")))
	suffix := hex.EncodeToString(sum[:8])
	prefix := strings.ToLower(strings.TrimSpace(scanName)) + "-deps-" + phase + "-"
	maxPrefix := patchVerifyMaxTaskNameBytes - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if !strings.HasSuffix(prefix, "-") && len(prefix) < maxPrefix {
			prefix += "-"
		}
	}
	return prefix + suffix
}

func buildDesiredDependencyResolverTask(
	scan *corev1alpha1.RepositoryScan,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	phase string,
	commitSHA string,
	useTargetRepo bool,
) (*corev1alpha1.Task, string, error) {
	subPath := ""
	if scan != nil {
		subPath = scan.Spec.SubPath
	}
	return buildDesiredDependencyResolverTaskWithSubPath(scan, spec, phase, commitSHA, subPath, useTargetRepo)
}

func buildDesiredDependencyResolverTaskWithSubPath(
	scan *corev1alpha1.RepositoryScan,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	phase string,
	commitSHA string,
	subPath string,
	useTargetRepo bool,
) (*corev1alpha1.Task, string, error) {
	if scan == nil || spec == nil {
		return nil, "", fmt.Errorf("repository scan and dependency resolution spec are required")
	}
	bundleDigest := security.ComputeDependencyBundleKey(
		scan.Namespace,
		scan.Name,
		commitSHA,
		subPath,
		spec.Ecosystem,
		spec.MirrorURL,
		spec.ResolverImage,
	)
	subDir := security.DependencyBundleSubDir(bundleDigest)
	script, err := security.BuildHookFreeDependencyResolverScript(spec.Ecosystem, spec.MirrorURL, subDir)
	if err != nil {
		return nil, "", err
	}
	workspace := repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, commitSHA)
	if workspace != nil {
		workspace.SubPath = strings.Trim(strings.TrimSpace(subPath), "/")
	}
	if useTargetRepo {
		if strings.TrimSpace(scan.Spec.ForkRepo) != "" {
			workspace.GitRepo = security.CanonicalRepositoryCloneURL(scan.Spec.ForkRepo)
			workspace.Branch = ""
		}
		if scan.Spec.PublicationReadCredentialRef != nil {
			workspace.ReadCredentialRef = workspaceCredentialReference(scan.Spec.PublicationReadCredentialRef)
		}
	}
	timeout := metav1.Duration{Duration: effectiveDependencyResolverTimeout(spec)}
	priority := int32(742)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dependencyResolverTaskName(scan.Name, phase, commitSHA, spec.Ecosystem, bundleDigest, spec.ResolverImage, spec.BundleClaimName, script, timeout.Duration),
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:        scheduledRunLabelValue,
				labels.LabelCreatedBy:      repositorySecurityTaskCreator,
				labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
				labels.LabelSecurityMode:   phase,
				labels.LabelSecurityStage:  security.StageDependencyResolve,
			},
			Annotations: map[string]string{
				labels.AnnotationWorkspaceInitContainer:      scheduledRunLabelValue,
				labels.AnnotationDependencyBundleClaim:       strings.TrimSpace(spec.BundleClaimName),
				labels.AnnotationDependencyBundleDigest:      bundleDigest,
				labels.AnnotationDependencyBundleEcosystem:   security.NormalizeDependencyEcosystem(spec.Ecosystem),
				labels.AnnotationDependencyResolverMirrorURL: strings.TrimSpace(spec.MirrorURL),
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeContainer,
			Image:     strings.TrimSpace(spec.ResolverImage),
			Command:   []string{patchVerifyShell, "-c"},
			Args:      []string{script},
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: workspace,
		},
	}
	return task, bundleDigest, nil
}

func dependencyResolverTaskMatchesDesired(scan *corev1alpha1.RepositoryScan, existing, desired *corev1alpha1.Task) bool {
	if existing == nil || desired == nil || !metav1.IsControlledBy(existing, scan) {
		return false
	}
	for k, v := range desired.Labels {
		if existing.Labels[k] != v {
			return false
		}
	}
	for _, key := range []string{
		labels.AnnotationWorkspaceInitContainer,
		labels.AnnotationDependencyBundleClaim,
		labels.AnnotationDependencyBundleDigest,
		labels.AnnotationDependencyBundleEcosystem,
		labels.AnnotationDependencyResolverMirrorURL,
	} {
		if existing.Annotations[key] != desired.Annotations[key] {
			return false
		}
	}
	have := taskSpecWithServerDefaults(existing.Spec)
	want := taskSpecWithServerDefaults(desired.Spec)
	return reflect.DeepEqual(have, want)
}

func dependencyResolverAttemptName(name string, attempt int) string {
	if attempt == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(name + "\n" + strconv.Itoa(attempt)))
	suffix := "-" + hex.EncodeToString(sum[:8])
	return strings.TrimRight(name[:min(len(name), patchVerifyMaxTaskNameBytes-len(suffix))], "-") + suffix
}

func (r *RepositoryScanReconciler) ensureDependencyBundleResolved(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	phase string,
	commitSHA string,
	useTargetRepo bool,
	requestedAt time.Time,
) (bool, string, string, error) {
	subPath := ""
	if scan != nil {
		subPath = scan.Spec.SubPath
	}
	return r.ensureDependencyBundleResolvedWithSubPath(ctx, scan, spec, phase, commitSHA, subPath, useTargetRepo, requestedAt)
}

func (r *RepositoryScanReconciler) ensureDependencyBundleResolvedWithSubPath(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	spec *corev1alpha1.RepositoryScanDependencyResolutionSpec,
	phase string,
	commitSHA string,
	subPath string,
	useTargetRepo bool,
	requestedAt time.Time,
) (bool, string, string, error) {
	if spec == nil {
		return false, "", "", nil
	}
	desired, digest, err := buildDesiredDependencyResolverTaskWithSubPath(scan, spec, phase, commitSHA, subPath, useTargetRepo)
	if err != nil {
		return false, "", fmt.Sprintf("build dependency resolver task: %v", err), nil
	}
	baseName := desired.Name
	failures := 0
	for attempt := range dependencyResolverMaxTasks {
		desired.Name = dependencyResolverAttemptName(baseName, attempt)
		existing := &corev1alpha1.Task{}
		err = r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: desired.Name}, existing)
		if apierrors.IsNotFound(err) {
			if createErr := r.Create(ctx, desired); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
				return false, "", "", createErr
			}
			return true, digest, "", nil
		}
		if err != nil {
			return false, "", "", err
		}
		if !dependencyResolverTaskMatchesDesired(scan, existing, desired) {
			return false, digest, fmt.Sprintf("controller dependency resolver task %s does not match expected owner or spec", desired.Name), nil
		}
		if !existing.Status.Phase.IsTerminal() {
			return true, digest, "", nil
		}
		finishedAt := existing.CreationTimestamp.Time
		if existing.Status.CompletionTime != nil {
			finishedAt = existing.Status.CompletionTime.Time
		}
		if existing.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
			if finishedAt.Before(requestedAt.Add(-dependencyBundleFreshness)) {
				continue
			}
			return false, digest, "", nil
		}
		if finishedAt.Before(requestedAt) {
			continue
		}
		failures++
		if failures < dependencyResolverMaxAttempts && existing.Status.Phase == corev1alpha1.TaskPhaseFailed {
			continue
		}
		msg := strings.TrimSpace(existing.Status.Message)
		if msg == "" {
			msg = string(existing.Status.Phase)
		}
		return false, digest, fmt.Sprintf("dependency resolution failed (%s): %s", security.VerificationFailureClassMissingDeps, msg), nil
	}
	return false, digest, fmt.Sprintf("dependency resolution stopped after %d tasks for the same commit; delete old %s tasks to try again", dependencyResolverMaxTasks, security.StageDependencyResolve), nil
}

var errDependencyBundleClaimNotApproved = errors.New("dependency bundle PersistentVolumeClaim is not approved")

func (r *TaskReconciler) requireApprovedDependencyBundleClaim(ctx context.Context, task *corev1alpha1.Task) error {
	if !isRepositoryScanDependencyResolverTask(task) && !isRepositoryScanPatchVerifyTask(task) && !isRepositoryScanPoCVerifyTask(task) {
		return nil
	}
	name := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim])
	if name == "" {
		return nil
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: name}, claim); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: PersistentVolumeClaim %q does not exist", errDependencyBundleClaimNotApproved, name)
		}
		return fmt.Errorf("read dependency bundle PersistentVolumeClaim %q: %w", name, err)
	}
	if claim.Labels[labels.LabelDependencyBundles] != scheduledRunLabelValue {
		return fmt.Errorf("%w: label PersistentVolumeClaim %q with %s=%s to dedicate it to dependency bundles",
			errDependencyBundleClaimNotApproved, name, labels.LabelDependencyBundles, scheduledRunLabelValue)
	}
	return nil
}

func (b *JobBuilder) applyDependencyResolutionVolumes(job *batchv1.Job, task *corev1alpha1.Task) error {
	if isRepositoryScanDependencyResolverTask(task) {
		job.Spec.Template.Labels[labels.LabelSecurityStage] = security.StageDependencyResolve
		if err := b.addValidationWorkspaceDeltaInit(job, task); err != nil {
			return err
		}
		if security.NormalizeDependencyEcosystem(task.Annotations[labels.AnnotationDependencyBundleEcosystem]) == security.DependencyEcosystemCargoHome {
			job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, corev1.Container{
				Name:                     dependencyResolverCargoCheckName,
				Image:                    b.GeneralWorkerImage,
				ImagePullPolicy:          platformImagePullPolicy(b.GeneralWorkerImage),
				SecurityContext:          b.buildContainerSecurityContext(),
				Command:                  []string{workerBinaryPath},
				Args:                     []string{dependencyResolverCargoCheckMode, workspaceRootPath, workspaceWorkingDir(task)},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				VolumeMounts:             []corev1.VolumeMount{{Name: taskWorkspaceVolume, MountPath: workspaceRootPath, ReadOnly: true}},
			})
		}
	}
	return b.addDependencyBundleVolume(job, task)
}

func (b *JobBuilder) addDependencyBundleVolume(job *batchv1.Job, task *corev1alpha1.Task) error {
	if job == nil || task == nil || task.Annotations == nil {
		return nil
	}
	claim := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim])
	digest := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleDigest])
	ecosystem := security.NormalizeDependencyEcosystem(task.Annotations[labels.AnnotationDependencyBundleEcosystem])
	if claim == "" && digest == "" && ecosystem == "" {
		return nil
	}
	if claim == "" || digest == "" || ecosystem == "" {
		return fmt.Errorf("dependency bundle annotations are incomplete")
	}
	resolverTask := isRepositoryScanDependencyResolverTask(task)
	verifyTask := isRepositoryScanPatchVerifyTask(task) || isRepositoryScanPoCVerifyTask(task)
	if !resolverTask && !verifyTask {
		return nil
	}
	volume := corev1.Volume{
		Name: dependencyBundleVolumeName,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: claim,
				ReadOnly:  !resolverTask,
			},
		},
	}
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, volume)
	subDir := security.DependencyBundleSubDir(digest)
	for i := range job.Spec.Template.Spec.Containers {
		c := &job.Spec.Template.Spec.Containers[i]
		if c.Name != workerContainerName {
			continue
		}
		mount := corev1.VolumeMount{
			Name:      dependencyBundleVolumeName,
			MountPath: security.DependencyBundleMountPath,
			ReadOnly:  !resolverTask,
		}
		if !resolverTask {
			mount.SubPath = subDir
			for _, envVar := range security.OfflineDependencyBundleEnv(ecosystem) {
				if !envVarExists(c.Env, envVar.Name) {
					c.Env = append(c.Env, corev1.EnvVar{Name: envVar.Name, Value: envVar.Value})
				}
			}
		}
		c.VolumeMounts = append(c.VolumeMounts, mount)
	}
	return nil
}

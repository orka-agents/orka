package kube

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	pv "github.com/orka-agents/orka/internal/patchverification"
)

const (
	validationContainerName    = "validation"
	checkoutContainerName      = "prepare-checkout"
	installRunnerContainerName = "install-runner"
	inputVolumeName            = "input"
	sourceVolumeName           = "src"
	runnerVolumeName           = "runner"
	checksVolumeName           = "checks"
	workVolumeName             = "work"
	tmpVolumeName              = "tmp"
	checkoutWorkVolumeName     = "checkout-work"
	gateVolumeName             = "gate"
	validationRequestLabel     = "patchverification.orka.ai/request"
	validationJobLabel         = "patchverification.orka.ai/job"
	shellBinaryPath            = "/bin/sh"
	bundleMountPath            = "/bundle"
	bundleVolumeName           = "bundle"
	checkoutWorkspacePath      = "/workspace"
	goMemLimitEnv              = "GOMEMLIMIT"
	capAll                     = "ALL"
	capChown                   = "CHOWN"
	capFOwner                  = "FOWNER"
)

func (s *Service) BuildValidationJob(ctx context.Context, task *corev1alpha1.Task) (*batchv1.Job, error) {
	submission, err := s.store.GetKubernetesValidationSubmissionByTask(ctx, task.Namespace, task.Name)
	if err != nil || submission.Binding == nil {
		return nil, fmt.Errorf("validation Task is not durably bound")
	}
	if err := s.validateTask(submission, task); err != nil {
		return nil, err
	}
	side := task.Annotations[pv.ValidationSideKey]
	if pv.IsFullCheckoutManifest(submission.Manifest) {
		_, lookupErr := s.store.GetKubernetesValidationDispatch(ctx, submission.RunID, side, pv.SideDispatchCheckID)
		if lookupErr == nil {
			return nil, fmt.Errorf("validation Task has no undispatched check")
		}
		if !errors.Is(lookupErr, pv.ErrRunNotFound) {
			return nil, lookupErr
		}
		return s.buildSideJob(submission, task)
	}
	var check pv.Check
	found := false
	for _, candidate := range submission.Manifest.Checks {
		_, lookupErr := s.store.GetKubernetesValidationDispatch(ctx, submission.RunID, side, candidate.ID)
		if lookupErr == nil {
			continue
		}
		if !errors.Is(lookupErr, pv.ErrRunNotFound) {
			return nil, lookupErr
		}
		check, found = candidate, true
		break
	}
	if !found {
		return nil, fmt.Errorf("validation Task has no undispatched check")
	}
	return s.buildCheckJob(submission, task, check)
}

func (s *Service) buildCheckJob(submission *pv.KubernetesSubmission, task *corev1alpha1.Task, check pv.Check) (*batchv1.Job, error) {
	side := task.Annotations[pv.ValidationSideKey]
	jobName := validationJobName(submission.RunID, side, check.ID)
	deadline := int64(check.TimeoutSeconds + 120)
	nodeSelector := map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": strings.TrimPrefix(submission.Manifest.Environment.Platform, "linux/")}
	nodeSelector[s.config.NodeSelectorKey] = s.config.NodeSelectorValue
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: task.Namespace,
		Labels: map[string]string{validationRequestLabel: submission.RequestID, "patchverification.orka.ai/side": side}},
		Spec: batchv1.JobSpec{BackoffLimit: ptr.To[int32](0), ActiveDeadlineSeconds: &deadline, Completions: ptr.To[int32](1), Parallelism: ptr.To[int32](1),
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				validationRequestLabel: submission.RequestID, validationJobLabel: jobName}}, Spec: corev1.PodSpec{
				AutomountServiceAccountToken: new(false), RestartPolicy: corev1.RestartPolicyNever,
				EnableServiceLinks: new(false), TerminationGracePeriodSeconds: ptr.To[int64](10),
				NodeSelector:    nodeSelector,
				SecurityContext: &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
				Volumes:         validationVolumes(jobName),
				InitContainers: []corev1.Container{{Name: installRunnerContainerName, Image: submission.Manifest.Environment.Dependencies[helperImageKey], ImagePullPolicy: corev1.PullIfNotPresent,
					Command: []string{shellBinaryPath, "-ceu"}, Args: []string{`cp /artifacts/orka-validation-worker /runner/orka-validation-worker
cp /artifacts/orka-validation-guard /runner/orka-validation-guard
cp /bundle/bundle.gz /input/bundle.gz
chmod 0555 /runner/orka-validation-worker /runner/orka-validation-guard
chmod 0500 /runner
chmod 0700 /input
chmod 0400 /input/bundle.gz`},
					SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0), AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
						Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{capAll}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					VolumeMounts: []corev1.VolumeMount{{Name: runnerVolumeName, MountPath: "/runner"}, {Name: inputVolumeName, MountPath: "/input"}, {Name: bundleVolumeName, MountPath: bundleMountPath, ReadOnly: true}}}},
				Containers: []corev1.Container{{Name: validationContainerName, Image: submission.Manifest.Environment.Image, ImagePullPolicy: corev1.PullIfNotPresent,
					Command: []string{"/runner/orka-validation-worker", "--input", "/input/bundle.gz"},
					Env:     validationIdentityEnv(string(task.UID)), Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}, Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}},
					SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0),
						AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
						Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{capAll}, Add: []corev1.Capability{"SETUID", "SETGID", capChown, "KILL", capFOwner}}},
					VolumeMounts: validationMounts()}},
			}}}}
	if preparedSubmission(submission) {
		*job.Spec.ActiveDeadlineSeconds = min(*job.Spec.ActiveDeadlineSeconds, max(int64(1), int64(s.config.RunTimeout/time.Second)))
		job.Spec.PodReplacementPolicy = new(batchv1.Failed)
		pod := &job.Spec.Template.Spec
		for index := range pod.Volumes {
			if pod.Volumes[index].EmptyDir != nil {
				pod.Volumes[index].EmptyDir.Medium = corev1.StorageMediumMemory
			}
		}
		pod.InitContainers[0].Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")},
		}
		for _, container := range []*corev1.Container{&pod.InitContainers[0], &pod.Containers[0]} {
			container.Resources.Requests[corev1.ResourceEphemeralStorage] = resource.MustParse("256Mi")
			container.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse("256Mi")
		}
		pod.Containers[0].Env = append(pod.Containers[0].Env, corev1.EnvVar{Name: goMemLimitEnv, Value: "160MiB"})
	}
	if err := s.OwnJob(task, job); err != nil {
		return nil, err
	}
	return job, nil
}

func sideJobDeadlineSeconds(manifest pv.Manifest, runTimeout time.Duration) int64 {
	total := int64(240)
	if len(manifest.Environment.BuildCommand) > 0 {
		buildSec := int64(manifest.Environment.BuildTimeoutSeconds)
		if buildSec <= 0 {
			buildSec = 180
		}
		total += buildSec
	}
	for _, check := range manifest.Checks {
		total += int64(check.TimeoutSeconds)
	}
	if runTimeout > 0 {
		total = min(total, max(int64(1), int64(runTimeout/time.Second)))
	}
	return total
}

func (s *Service) buildSideJob(submission *pv.KubernetesSubmission, task *corev1alpha1.Task) (*batchv1.Job, error) {
	side := task.Annotations[pv.ValidationSideKey]
	jobName := validationJobName(submission.RunID, side, pv.SideDispatchCheckID)
	deadline := sideJobDeadlineSeconds(submission.Manifest, s.config.RunTimeout)
	nodeSelector := map[string]string{
		"kubernetes.io/os":       "linux",
		"kubernetes.io/arch":     strings.TrimPrefix(submission.Manifest.Environment.Platform, "linux/"),
		s.config.NodeSelectorKey: s.config.NodeSelectorValue,
	}
	checkoutEnv := append(validationIdentityEnv(string(task.UID)),
		corev1.EnvVar{Name: "HOME", Value: checkoutWorkspacePath},
		corev1.EnvVar{Name: "TMPDIR", Value: checkoutWorkspacePath},
		corev1.EnvVar{Name: "GOMAXPROCS", Value: "2"},
		corev1.EnvVar{Name: goMemLimitEnv, Value: "1280MiB"},
	)
	validationEnv := append(validationIdentityEnv(string(task.UID)),
		corev1.EnvVar{Name: goMemLimitEnv, Value: "512MiB"},
	)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: jobName, Namespace: task.Namespace,
			Labels: map[string]string{
				validationRequestLabel:           submission.RequestID,
				"patchverification.orka.ai/side": side,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To[int32](0), ActiveDeadlineSeconds: &deadline,
			PodReplacementPolicy: new(batchv1.Failed),
			Completions:          ptr.To[int32](1), Parallelism: ptr.To[int32](1),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					validationRequestLabel: submission.RequestID,
					validationJobLabel:     jobName,
				}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false), RestartPolicy: corev1.RestartPolicyNever,
					EnableServiceLinks: new(false), TerminationGracePeriodSeconds: ptr.To[int64](10),
					NodeSelector:    nodeSelector,
					SecurityContext: &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Volumes:         validationSideVolumes(jobName),
					InitContainers: []corev1.Container{
						{
							Name: checkoutContainerName, Image: submission.Manifest.Environment.Dependencies["orka.remediation.general-image"],
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         []string{"/worker", "--prepare-validation-checkout", "/bundle/checkout.json"},
							Env:             checkoutEnv,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
								Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("4Gi")},
							},
							SecurityContext: &corev1.SecurityContext{
								RunAsUser: ptr.To[int64](1000), RunAsGroup: ptr.To[int64](1000), RunAsNonRoot: new(true),
								AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
								Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{capAll}},
								SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: bundleVolumeName, MountPath: bundleMountPath, ReadOnly: true},
								{Name: checkoutWorkVolumeName, MountPath: checkoutWorkspacePath},
								{Name: sourceVolumeName, MountPath: "/src"},
							},
						},
						{
							Name: installRunnerContainerName, Image: submission.Manifest.Environment.Dependencies[helperImageKey],
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         []string{shellBinaryPath, "-ceu"},
							Args: []string{`chown -Rh 0:0 /src
find /src -type d -exec chmod 0555 {} +
chmod 0555 /src
cp /artifacts/orka-validation-worker /runner/orka-validation-worker
cp /artifacts/orka-validation-guard /runner/orka-validation-guard
cp /bundle/bundle.gz /input/bundle.gz
chmod 0555 /runner/orka-validation-worker /runner/orka-validation-guard
chmod 0500 /runner
chmod 0700 /input
chmod 0400 /input/bundle.gz
while [ "$(cat /gate/ready 2>/dev/null || true)" != "true" ]; do
  sleep 1
done`},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("64Mi")},
								Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("256Mi")},
							},
							SecurityContext: &corev1.SecurityContext{
								RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0),
								AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
								Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{capAll}, Add: []corev1.Capability{capChown, capFOwner}},
								SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: runnerVolumeName, MountPath: "/runner"},
								{Name: inputVolumeName, MountPath: "/input"},
								{Name: bundleVolumeName, MountPath: bundleMountPath, ReadOnly: true},
								{Name: sourceVolumeName, MountPath: "/src"},
								{Name: gateVolumeName, MountPath: "/gate", ReadOnly: true},
							},
						},
					},
					Containers: []corev1.Container{{
						Name: validationContainerName, Image: submission.Manifest.Environment.Image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/runner/orka-validation-worker", "--input", "/input/bundle.gz"},
						Env:             validationEnv,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("512Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("6Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("8Gi")},
						},
						SecurityContext: &corev1.SecurityContext{
							RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0),
							AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{capAll}, Add: []corev1.Capability{"SETUID", "SETGID", capChown, "KILL", capFOwner}},
						},
						VolumeMounts: validationSideMounts(),
					}},
				},
			},
		},
	}
	if err := s.OwnJob(task, job); err != nil {
		return nil, err
	}
	return job, nil
}

func (s *Service) validationSideInputData(submission *pv.KubernetesSubmission, side, taskUID string) ([]byte, []byte, []byte, error) {
	if submission.Manifest.ApplicationSourceMetadata == nil {
		return nil, nil, nil, fmt.Errorf("full-checkout submission lacks source metadata")
	}
	input := pv.PodInput{
		Version: pv.PodProtocolVersion, Manifest: submission.Manifest, Binding: *submission.Binding,
		Side: side, CheckID: pv.SideDispatchCheckID, FullCheckout: true,
	}
	if s.config.CanaryHost != "" && s.config.CanaryPort > 0 {
		input.CanaryHost, input.CanaryPort = s.config.CanaryHost, s.config.CanaryPort
	}
	bundle, err := gzipJSON(input)
	if err != nil || len(bundle) > pv.MaxPodInputBytes {
		return nil, nil, nil, fmt.Errorf("validation pod input exceeds its compressed limit")
	}
	checkout := pv.SideCheckoutInput{
		Version:          pv.PodProtocolVersion,
		TaskUID:          taskUID,
		Side:             side,
		Repository:       submission.Manifest.Sources.Repository,
		OriginalCommit:   submission.Manifest.Sources.Original.Commit,
		OriginalTree:     submission.Manifest.Sources.Original.Tree,
		ExpectedTree:     submission.Manifest.Sources.Original.Tree,
		ExpectedMetadata: submission.Manifest.ApplicationSourceMetadata.Original,
	}
	var compressedDelta []byte
	if side == pv.Patched {
		if submission.Manifest.ApplicationSourceMetadata.Patched == nil {
			return nil, nil, nil, fmt.Errorf("patched full-checkout submission lacks patched metadata")
		}
		checkout.ExpectedTree = submission.Manifest.Sources.Patched.Tree
		checkout.ExpectedMetadata = *submission.Manifest.ApplicationSourceMetadata.Patched
		checkout.ExpectedDeltaDigest = submission.Manifest.Sources.DeltaDigest
		delta := submission.Provenance[submission.Manifest.Sources.DeltaDigest]
		if len(delta) == 0 || len(delta) > pv.MaxPreparationDeltaBytes || pv.Digest(delta) != checkout.ExpectedDeltaDigest {
			return nil, nil, nil, fmt.Errorf("patched full-checkout workspace delta is missing")
		}
		var gzErr error
		compressedDelta, gzErr = gzipBytes(delta)
		if gzErr != nil || len(compressedDelta) > 768<<10 {
			return nil, nil, nil, fmt.Errorf("compressed workspace delta exceeds ConfigMap limit")
		}
	}
	if err := pv.ValidateSideCheckoutInput(checkout); err != nil {
		return nil, nil, nil, err
	}
	checkoutJSON, err := json.Marshal(checkout)
	if err != nil || len(checkoutJSON) > pv.MaxPodInputBytes {
		return nil, nil, nil, fmt.Errorf("validation checkout input exceeds limit")
	}
	return bundle, checkoutJSON, compressedDelta, nil
}

func (s *Service) validationInputBundle(submission *pv.KubernetesSubmission, side, checkID string) ([]byte, error) {
	archiveID := submission.Manifest.Sources.Original.ArchiveDigest
	if side == pv.Patched {
		archiveID = submission.Manifest.Sources.Patched.ArchiveDigest
	}
	input := pv.PodInput{Version: pv.PodProtocolVersion, Manifest: submission.Manifest, Binding: *submission.Binding,
		Side: side, CheckID: checkID, Archive: submission.Provenance[archiveID]}
	if s.config.Profile == pv.LocalServices {
		input.CanaryHost, input.CanaryPort = s.config.CanaryHost, s.config.CanaryPort
	}
	bundle, err := gzipJSON(input)
	if err != nil || len(bundle) > pv.MaxPodInputBytes {
		return nil, fmt.Errorf("validation pod input exceeds its compressed limit")
	}
	return bundle, nil
}

func gzipBytes(raw []byte) ([]byte, error) {
	var output bytes.Buffer
	writer := gzip.NewWriter(&output)
	if _, err := writer.Write(raw); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func gzipJSON(input pv.PodInput) ([]byte, error) {
	var output bytes.Buffer
	writer := gzip.NewWriter(&output)
	encoder := json.NewEncoder(writer)
	if err := encoder.Encode(input); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func validationJobName(runID, side, checkID string) string {
	digest := pv.Digest([]byte(runID + "\x00" + side + "\x00" + checkID))
	raw, _ := hex.DecodeString(strings.TrimPrefix(digest, "sha256:"))
	return fmt.Sprintf("pv-%s-%s-%x", side[:1], strings.TrimPrefix(runID, "pv-")[:12], raw[:6])
}

func validationVolumes(jobName string) []corev1.Volume {
	mode := int32(0440)
	volumes := make([]corev1.Volume, 0, 7)
	volumes = append(volumes, corev1.Volume{Name: bundleVolumeName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: jobName + "-input"}, DefaultMode: &mode}}})
	for _, name := range []string{runnerVolumeName, inputVolumeName, sourceVolumeName, checksVolumeName, workVolumeName, tmpVolumeName} {
		limit := resource.MustParse("64Mi")
		if name == sourceVolumeName || name == workVolumeName || name == tmpVolumeName {
			limit = resource.MustParse("256Mi")
		}
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}})
	}
	return volumes
}

func validationMounts() []corev1.VolumeMount {
	mounts := make([]corev1.VolumeMount, 0, 6)
	for _, name := range []string{runnerVolumeName, inputVolumeName, sourceVolumeName, checksVolumeName, workVolumeName, tmpVolumeName} {
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: "/" + name, ReadOnly: name == runnerVolumeName || name == inputVolumeName})
	}
	return mounts
}

func validationSideVolumes(jobName string) []corev1.Volume {
	bundleMode := int32(0444)
	gateMode := int32(0444)
	volumes := make([]corev1.Volume, 0, 9)
	volumes = append(volumes,
		corev1.Volume{Name: bundleVolumeName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: jobName + "-input"}, DefaultMode: &bundleMode}}},
		corev1.Volume{Name: gateVolumeName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: jobName + "-gate"}, DefaultMode: &gateMode}}},
	)
	for _, name := range []string{runnerVolumeName, inputVolumeName, checksVolumeName, checkoutWorkVolumeName, sourceVolumeName, workVolumeName, tmpVolumeName} {
		limit := resource.MustParse("64Mi")
		if name == checkoutWorkVolumeName || name == sourceVolumeName || name == workVolumeName || name == tmpVolumeName {
			limit = resource.MustParse("6Gi")
		}
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}})
	}
	return volumes
}

func validationSideMounts() []corev1.VolumeMount {
	mounts := make([]corev1.VolumeMount, 0, 6)
	for _, name := range []string{runnerVolumeName, inputVolumeName, sourceVolumeName, checksVolumeName, workVolumeName, tmpVolumeName} {
		readOnly := name == runnerVolumeName || name == inputVolumeName || name == sourceVolumeName
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: "/" + name, ReadOnly: readOnly})
	}
	return mounts
}

func validationIdentityEnv(taskUID string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "ORKA_VALIDATION_TASK_UID", Value: taskUID},
		{Name: "ORKA_VALIDATION_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
	}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	distributionref "github.com/distribution/reference"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/contexttoken"
	"github.com/orka-agents/orka/internal/executionmode"
	"github.com/orka-agents/orka/internal/k8scaps"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/taskmeta"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/internal/workspacecredential"
)

const (
	workerHomeEnvName             = "HOME"
	workerBinaryPath              = "/worker"
	workerHomePath                = "/home/worker"
	workerTempPath                = "/tmp"
	runtimePoolTracesEndpointEnv  = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	runtimePoolMetricsEndpointEnv = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	sessionDataVolumeName         = "session-data"
	workspaceRootPath             = "/workspace"
	workerArtifactsDirEnv         = "ORKA_ARTIFACTS_DIR"
	skillsVolumeName              = "skills"
)

const (
	DefaultAIWorkerImage = "ghcr.io/orka-agents/orka/ai-worker:latest"

	DefaultGeneralWorkerImage = "ghcr.io/orka-agents/orka/general-worker:latest"

	DefaultInitImage = "docker.io/library/busybox@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"

	AIWorkerServiceAccount = "orka-ai-worker"

	VendorWorkerServiceAccount = "orka-vendor-worker"

	ContainerWorkerServiceAccount = "orka-container-worker"

	directProviderSecretsEnvVar = "ORKA_AGENT_DIRECT_PROVIDER_SECRETS"

	directSecretMountsEnvVar = "ORKA_AGENT_DIRECT_SECRET_MOUNTS"

	directGitCredentialsEnvVar = "ORKA_AGENT_DIRECT_GIT_CREDENTIALS"

	ResultEndpointEnvVar = workerenv.ResultEndpoint

	ControllerURLEnvVar = workerenv.ControllerURL

	TaskNameEnvVar = workerenv.TaskName

	TaskNamespaceEnvVar = workerenv.TaskNamespace

	sessionTranscriptURLEnv         = "ORKA_SESSION_TRANSCRIPT_URL"
	sessionTranscriptRequiredEnv    = "ORKA_SESSION_TRANSCRIPT_REQUIRED"
	sessionTranscriptMaxAttemptsEnv = "ORKA_SESSION_TRANSCRIPT_MAX_ATTEMPTS"

	defaultSecretKey    = "api-key"
	taskWorkspaceVolume = "workspace"

	gitReadCredentialVolume = "git-read-credentials"

	maxJobNameLength = 63

	workspacePreparationInitContainerName = "prepare-workspace"

	repositoryMonitorValidationUIDBase = int64(1_000_000_000)
	repositoryMonitorValidationUIDSpan = uint32(1_000_000_000)
)

type JobBuilder struct {
	client.Client
	AIWorkerImage                              string
	GeneralWorkerImage                         string
	InitImage                                  string
	AIWorkerServiceAccountName                 string
	ContainerWorkerServiceAccountName          string
	ControllerURL                              string
	ControllerMode                             executionmode.Mode
	ContextTokenTTSEndpoint                    string
	ContextTokenTTSAudience                    string
	ContextTokenTTSTimeout                     string
	ContextTokenTTSTokenSource                 string
	ContextTokenSubjectTokenType               string
	ContextTokenChildScope                     string
	ContextTokenOutboundScope                  string
	ContextTokenChildTokenTTL                  string
	ContextTokenToolTokenTTL                   string
	EnforceTransactionCredentialAuth           bool
	TransactionCredentialReadScopes            []string
	OutboundAccessTrustedGatewayServices       string
	OutboundAccessTrustedTokenEndpointServices string
	AllowPrivateToolEndpoints                  bool
	EnableTelemetry                            bool
	ClusterCapabilities                        k8scaps.Capabilities
	AIWorkerCodeExecEnv                        map[string]string
	AIWorkerCodeExecAllowedRuntimeClasses      []string
	AIWorkerCodeExecAllowedAppArmorProfiles    []string
	ReportCodeExecSettings                     CodeExecSettingsReporter
	ContainerTaskSecretUse                     ContainerTaskSecretUsePolicy
	directSecrets                              directRuntimeSecretPolicy
}

type directRuntimeSecretPolicy struct {
	providerSecrets bool
	secretMounts    bool
	gitCredentials  bool
}

func NewJobBuilder(c client.Client) *JobBuilder {
	return &JobBuilder{
		Client:                            c,
		AIWorkerImage:                     DefaultAIWorkerImage,
		GeneralWorkerImage:                DefaultGeneralWorkerImage,
		InitImage:                         DefaultInitImage,
		AIWorkerServiceAccountName:        AIWorkerServiceAccount,
		ContainerWorkerServiceAccountName: ContainerWorkerServiceAccount,
		directSecrets: directRuntimeSecretPolicy{
			providerSecrets: envFlagEnabled(directProviderSecretsEnvVar),
			secretMounts:    envFlagEnabled(directSecretMountsEnvVar),
			gitCredentials:  envFlagEnabled(directGitCredentialsEnvVar),
		},
	}
}

func workerServiceAccountName(configured, fallback string) string {
	if configured != "" {
		return configured
	}
	return fallback
}

func (b *JobBuilder) workerServiceAccountForTask(task *corev1alpha1.Task) string {
	if task == nil {
		return workerServiceAccountName(b.ContainerWorkerServiceAccountName, ContainerWorkerServiceAccount)
	}
	if taskRequestsRuntimeAuthOnly(task) {
		return workerServiceAccountName(b.ContainerWorkerServiceAccountName, ContainerWorkerServiceAccount)
	}

	switch task.Spec.Type {
	case corev1alpha1.TaskTypeAI:
		return workerServiceAccountName(b.AIWorkerServiceAccountName, AIWorkerServiceAccount)
	case corev1alpha1.TaskTypeContainer:
		return workerServiceAccountName(b.ContainerWorkerServiceAccountName, ContainerWorkerServiceAccount)
	case corev1alpha1.TaskTypeAgent:
	}
	return workerServiceAccountName(b.ContainerWorkerServiceAccountName, ContainerWorkerServiceAccount)
}

func workerAutomountServiceAccountToken(task *corev1alpha1.Task) *bool {
	return new(podShouldAutomountServiceAccountToken(task))
}

func podShouldAutomountServiceAccountToken(task *corev1alpha1.Task) bool {
	if taskRequestsReadOnlyAgent(task) {
		return false
	}
	if task == nil || !isUntrustedComputeTask(task) {
		return true
	}

	return taskUsesManagedOrkaWorker(task)
}

func taskUsesManagedOrkaWorker(task *corev1alpha1.Task) bool {
	if task == nil {
		return false
	}

	switch task.Spec.Type {
	case corev1alpha1.TaskTypeAI:
		return true
	case corev1alpha1.TaskTypeContainer:
		return task.Spec.Image == ""
	case corev1alpha1.TaskTypeAgent:
	}
	return false
}

func isUntrustedComputeTask(task *corev1alpha1.Task) bool {
	return task != nil && task.Spec.Type == corev1alpha1.TaskTypeContainer
}

func (b *JobBuilder) directProviderSecretsAllowed(task *corev1alpha1.Task) bool {
	return taskAllowsDirectRuntimeSecrets(task) || (b != nil && b.directSecrets.providerSecrets)
}

func (b *JobBuilder) directSecretMountsAllowed(task *corev1alpha1.Task) bool {
	if taskRequestsReadOnlyAgent(task) {
		return false
	}
	return taskAllowsDirectRuntimeSecrets(task) || (b != nil && b.directSecrets.secretMounts)
}

func (b *JobBuilder) DirectSecretMountsEnabled() bool {
	return b != nil && b.directSecrets.secretMounts
}

func (b *JobBuilder) taskSecretMountsAllowed(task *corev1alpha1.Task, secretUseGranted bool) bool {
	return secretUseGranted || b.directSecretMountsAllowed(task)
}

func taskAllowsDirectRuntimeSecrets(task *corev1alpha1.Task) bool {
	return !isUntrustedComputeTask(task)
}

func mainContainerNeedsGitCredentials(task *corev1alpha1.Task) bool {
	return taskUsesManagedOrkaWorker(task) && !taskRequestsReadOnlyAgent(task)
}

func (b *JobBuilder) directGitCredentialsAllowed(task *corev1alpha1.Task) bool {
	return !isUntrustedComputeTask(task) || mainContainerNeedsGitCredentials(task) || (b != nil && b.directSecrets.gitCredentials)
}

func envFlagEnabled(name string) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if enabled, err := strconv.ParseBool(value); err == nil {
		return enabled
	}

	switch strings.ToLower(value) {
	case "y", "yes", "on":
		return true
	case "n", "no", "off":
		return false
	default:
		return false
	}
}

func agentHasFallbackProviders(agent *corev1alpha1.Agent) bool {
	return agent != nil && agent.Spec.Model != nil && len(agent.Spec.Model.Fallbacks) > 0
}

var (
	defaultTaskResourceCPURequest                = *resource.NewMilliQuantity(100, resource.DecimalSI)
	defaultTaskResourceMemoryRequest             = *resource.NewQuantity(512*1024*1024, resource.BinarySI)
	defaultTaskResourceCPULimit                  = *resource.NewQuantity(1, resource.DecimalSI)
	defaultTaskResourceMemoryLimit               = *resource.NewQuantity(2*1024*1024*1024, resource.BinarySI)
	defaultVerificationTaskResourceCPURequest    = *resource.NewMilliQuantity(250, resource.DecimalSI)
	defaultVerificationTaskResourceMemoryRequest = *resource.NewQuantity(512*1024*1024, resource.BinarySI)
	defaultVerificationTaskResourceCPULimit      = *resource.NewQuantity(2, resource.DecimalSI)
	defaultVerificationTaskResourceMemoryLimit   = *resource.NewQuantity(4*1024*1024*1024, resource.BinarySI)
	repositoryValidationStorageRequest           = resource.MustParse("256Mi")
	repositoryValidationStorageLimit             = resource.MustParse("6Gi")
	repositoryValidationTmpSizeLimit             = resource.MustParse("4Gi")
	repositoryValidationHomeSizeLimit            = resource.MustParse("2Gi")
	repositoryValidationWorkspaceLimit           = resource.MustParse("4Gi")
	repositoryValidationCommandLimit             = resource.MustParse("16Ki")
)

var repositoryMonitorValidationShellWrapper = fmt.Sprintf(
	`exec >/dev/null 2>&1; /bin/sh "$0"; status=$?; if [ "$status" -eq %d ]; then exit 1; fi; exit "$status"`,
	workerenv.RepositoryValidationUnavailableExitCode,
)

var repositoryMonitorValidationOutputTailShellWrapper = fmt.Sprintf(
	`/bin/sh "$0" 2>&1; status=$?; if [ "$status" -eq %d ]; then exit 1; fi; exit "$status"`,
	workerenv.RepositoryValidationUnavailableExitCode,
)

const repositoryMonitorValidationShell = "/bin/sh"

func repositoryMonitorValidationContainerArgs(outputTailBytes int32) []string {
	commandPath := path.Join(repositoryMonitorValidationCommandMount, repositoryMonitorValidationCommandFile)
	if outputTailBytes <= 0 {
		return []string{repositoryMonitorValidationSandboxWorkerMode, repositoryMonitorValidationShell, "-c", repositoryMonitorValidationShellWrapper, commandPath}
	}
	return []string{
		repositoryMonitorValidationSandboxWorkerMode,
		fmt.Sprintf("%s=%d", workerenv.RepositoryValidationOutputTailFlag, outputTailBytes),
		repositoryMonitorValidationShell, "-c", repositoryMonitorValidationOutputTailShellWrapper, commandPath,
	}
}

func repositoryMonitorValidationRunAsUser(task *corev1alpha1.Task) (int64, error) {
	if task == nil || strings.TrimSpace(string(task.UID)) == "" {
		return 0, fmt.Errorf("repository validation task UID is required for process isolation")
	}
	digest := sha256.Sum256([]byte(task.UID))
	return repositoryMonitorValidationUIDBase + int64(binary.BigEndian.Uint32(digest[:4])%repositoryMonitorValidationUIDSpan), nil
}

func applyRepositoryMonitorValidationProcessLimit(job *batchv1.Job, task *corev1alpha1.Task) error {
	if job == nil {
		return fmt.Errorf("repository validation Job is required for process isolation")
	}
	runtimeUID, err := repositoryMonitorValidationRunAsUser(task)
	if err != nil {
		return err
	}
	if job.Spec.Template.Annotations == nil {
		job.Spec.Template.Annotations = map[string]string{}
	}
	job.Spec.Template.Annotations[runtimePoolPIDsAnnotation] = strconv.Itoa(workerenv.RepositoryValidationMaxProcesses)
	if job.Spec.Template.Spec.SecurityContext == nil {
		job.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	job.Spec.Template.Spec.SecurityContext.RunAsUser = &runtimeUID
	job.Spec.Template.Spec.SecurityContext.RunAsGroup = &runtimeUID
	job.Spec.Template.Spec.SecurityContext.FSGroup = &runtimeUID
	applyUID := func(container *corev1.Container) {
		if container.SecurityContext == nil {
			container.SecurityContext = &corev1.SecurityContext{}
		}
		container.SecurityContext.RunAsUser = &runtimeUID
		container.SecurityContext.RunAsGroup = &runtimeUID
	}
	for i := range job.Spec.Template.Spec.InitContainers {
		applyUID(&job.Spec.Template.Spec.InitContainers[i])
	}
	for i := range job.Spec.Template.Spec.Containers {
		applyUID(&job.Spec.Template.Spec.Containers[i])
	}
	return nil
}

func applyRepositoryMonitorValidationDefaultTolerations(spec *corev1.PodSpec) {
	if spec == nil {
		return
	}
	seconds := int64(300)
	for _, key := range []string{corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable} {
		if repositoryMonitorValidationToleratesNoExecute(spec.Tolerations, key) {
			continue
		}
		spec.Tolerations = append(spec.Tolerations, corev1.Toleration{
			Key:               key,
			Operator:          corev1.TolerationOpExists,
			Effect:            corev1.TaintEffectNoExecute,
			TolerationSeconds: new(seconds),
		})
	}
	memoryPressure := corev1.Toleration{
		Key: corev1.TaintNodeMemoryPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
	}
	if !slices.Contains(spec.Tolerations, memoryPressure) {
		spec.Tolerations = append(spec.Tolerations, memoryPressure)
	}
}

func repositoryMonitorValidationToleratesNoExecute(tolerations []corev1.Toleration, key string) bool {
	for i := range tolerations {
		toleration := &tolerations[i]
		if (toleration.Key == key || toleration.Key == "") &&
			(toleration.Effect == corev1.TaintEffectNoExecute || toleration.Effect == "") {
			return true
		}
	}
	return false
}

func defaultTaskResourceRequirements() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    defaultTaskResourceCPURequest,
			corev1.ResourceMemory: defaultTaskResourceMemoryRequest,
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    defaultTaskResourceCPULimit,
			corev1.ResourceMemory: defaultTaskResourceMemoryLimit,
		},
	}
}

func defaultVerificationTaskResourceRequirements() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    defaultVerificationTaskResourceCPURequest,
			corev1.ResourceMemory: defaultVerificationTaskResourceMemoryRequest,
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    defaultVerificationTaskResourceCPULimit,
			corev1.ResourceMemory: defaultVerificationTaskResourceMemoryLimit,
		},
	}
}

func repositoryMonitorValidationEmptyDir(validationTask bool, limit resource.Quantity) *corev1.EmptyDirVolumeSource {
	emptyDir := &corev1.EmptyDirVolumeSource{}
	if validationTask {
		copy := limit.DeepCopy()
		emptyDir.SizeLimit = &copy
	}
	return emptyDir
}

func applyRepositoryMonitorValidationStorageBounds(job *batchv1.Job) {
	if job == nil {
		return
	}
	for i := range job.Spec.Template.Spec.InitContainers {
		applyRepositoryMonitorValidationContainerStorageBounds(&job.Spec.Template.Spec.InitContainers[i])
	}
	for i := range job.Spec.Template.Spec.Containers {
		applyRepositoryMonitorValidationContainerStorageBounds(&job.Spec.Template.Spec.Containers[i])
	}
}

func applyRepositoryMonitorValidationContainerStorageBounds(container *corev1.Container) {
	if container == nil {
		return
	}
	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	if container.Resources.Limits == nil {
		container.Resources.Limits = corev1.ResourceList{}
	}
	container.Resources.Requests[corev1.ResourceEphemeralStorage] = repositoryValidationStorageRequest.DeepCopy()
	container.Resources.Limits[corev1.ResourceEphemeralStorage] = repositoryValidationStorageLimit.DeepCopy()
}

func (b *JobBuilder) needsSecretVolumes(task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, secretUseGranted bool) bool {
	if b.taskSecretMountsAllowed(task, secretUseGranted) && task != nil && task.Spec.SecretRef != nil {
		return true
	}
	if b.directSecretMountsAllowed(task) {
		if agent != nil && agent.Spec.SecretRef != nil {
			return true
		}
	}

	return b.directProviderSecretsAllowed(task) && (provider != nil || agentHasFallbackProviders(agent))
}

func buildTaskJobName(task *corev1alpha1.Task) string {
	uidPrefix := string(task.UID)
	if len(uidPrefix) > 8 {
		uidPrefix = uidPrefix[:8]
	}
	suffix := fmt.Sprintf("-job-%s-%d", uidPrefix, task.Status.Attempts)
	maxPrefixLength := max(1, maxJobNameLength-len(suffix))

	prefix := task.Name
	if len(prefix) > maxPrefixLength {
		prefix = strings.Trim(prefix[:maxPrefixLength], "-")
		if prefix == "" {
			prefix = acpCancelLogKeyTask
		}
	}

	return prefix + suffix
}

type JobBuildOptions struct {
	AISoul *resolvedAISoul

	GatewayReplyEligible        bool
	ResolvedApprovalsJSON       string
	RepositoryMonitorValidation bool
	ValidationOutputTailBytes   int32
	ConnectionBindings          []corev1alpha1.ConnectionBinding
	Reader                      client.Reader
	ConnectionBindingsFrozen    bool
	ConnectorToolDigests        map[string]string
	DispatchedJob               *batchv1.Job
}

func (b *JobBuilder) connectorReader(opts JobBuildOptions) client.Reader {
	if opts.Reader != nil {
		return opts.Reader
	}
	return b.Client
}

func (b *JobBuilder) Build(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider) (*batchv1.Job, error) {
	return b.BuildWithOptions(ctx, task, agent, provider, JobBuildOptions{})
}

func jobTaskWithValidationImage(task *corev1alpha1.Task) (*corev1alpha1.Task, error) {
	if !isPublicationCheck(task) {
		return task, nil
	}
	image := task.Annotations[labels.AnnotationRepositoryValidationImage]
	if task.Spec.Image != "" || !tools.ValidRepositoryValidationImage(image) {
		return nil, fmt.Errorf("publication check requires the pinned validation image")
	}
	rendered := task.DeepCopy()
	rendered.Spec.Image = image
	return rendered, nil
}

func (b *JobBuilder) BuildWithOptions(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, opts JobBuildOptions) (*batchv1.Job, error) {
	task, err := jobTaskWithValidationImage(task)
	if err != nil {
		return nil, err
	}
	if err := validateContainerPublicationWorkspace(task); err != nil {
		return nil, err
	}
	secretUseGranted, err := b.containerTaskSecretUseGranted(ctx, task)
	if err != nil {
		return nil, err
	}
	if err := b.validateContainerTaskEnvSources(task, secretUseGranted); err != nil {
		return nil, err
	}
	if task.Spec.Type == corev1alpha1.TaskTypeAI {
		if err := validatePreparedAISoul(task, agent, opts.AISoul); err != nil {
			return nil, err
		}
	}
	var promptOverride []string
	if opts.AISoul != nil {
		promptOverride = []string{literalKubernetesPrompt(opts.AISoul.Prompt)}
	}
	if err := b.validateContainerDeliveredPromptSize(ctx, task, agent, promptOverride...); err != nil {
		return nil, err
	}

	validationTask := opts.RepositoryMonitorValidation || isRepositoryMonitorValidationTask(task)
	patchVerifyTask := isConfinedVerificationTask(task, false)
	confinedTask := validationTask || patchVerifyTask
	readOnlyWorkspace := confinedTask || isRepositoryScanDependencyResolverTask(task)
	jobName := buildTaskJobName(task)
	execution := resolveExecution(task, agent)

	container, err := b.buildContainerWithOptions(ctx, task, agent, provider, opts)
	if err != nil {
		return nil, err
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: task.Namespace,
			Labels: map[string]string{
				labels.LabelTask:     labels.SelectorValue(task.Name),
				labels.LabelTaskType: string(task.Spec.Type),
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:     new(int32(0)),
			PodFailurePolicy: taskPodFailurePolicy(confinedTask),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						labels.LabelTask:     labels.SelectorValue(task.Name),
						labels.LabelTaskType: string(task.Spec.Type),
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           b.workerServiceAccountForTask(task),
					AutomountServiceAccountToken: workerAutomountServiceAccountToken(task),
					HostUsers:                    b.podHostUsers(validationTask || patchVerifyTask),
					SecurityContext:              b.buildPodSecurityContext(),
					Containers: []corev1.Container{
						container,
					},
				},
			},
		},
	}

	if task.Spec.Type == corev1alpha1.TaskTypeAI && !validationTask && agent != nil {
		applyJobAgentLabels(job, agent)
	}

	taskmeta.ApplyTransactionMetadata(&job.ObjectMeta, task.Spec.Transaction)
	taskmeta.ApplyTransactionMetadata(&job.Spec.Template.ObjectMeta, task.Spec.Transaction)

	applyExecution(job, execution)

	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         runtimePoolTempVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: repositoryMonitorValidationEmptyDir(confinedTask || isRepositoryScanDependencyResolverTask(task), repositoryValidationTmpSizeLimit)},
	})

	transactionTokenTask := task
	if confinedTask && task != nil && strings.TrimSpace(task.Annotations[labels.AnnotationTransactionTokenSecret]) != "" {
		transactionTokenTask = task.DeepCopy()
		delete(transactionTokenTask.Annotations, labels.AnnotationTransactionTokenSecret)
	}
	b.addTransactionTokenSecret(job, transactionTokenTask)
	stripConfinedTaskOutboundEnv(job, confinedTask)

	if taskNeedsWorkspace(task) {
		if err := b.addWorkspaceVolumes(ctx, job, task, readOnlyWorkspace, opts); err != nil {
			return nil, err
		}
	} else if task.Spec.Type == corev1alpha1.TaskTypeAI {
		addAIOutputWorkspace(job)
	}

	if taskNeedsWorkspaceInitContainer(task) {
		b.addWorkspaceInitContainer(job, task, confinedTask)
	}
	if err := b.applyRepositoryValidationJobHardening(job, task, validationTask, patchVerifyTask); err != nil {
		return nil, err
	}
	if err := b.applyDependencyResolutionVolumes(job, task); err != nil {
		return nil, err
	}
	if err := b.applyTaskAuxVolumesAndDeadline(ctx, job, task, agent, provider, secretUseGranted); err != nil {
		return nil, err
	}
	return job, nil
}

func (b *JobBuilder) applyTaskAuxVolumesAndDeadline(
	ctx context.Context,
	job *batchv1.Job,
	task *corev1alpha1.Task,
	agent *corev1alpha1.Agent,
	provider *corev1alpha1.Provider,
	secretUseGranted bool,
) error {
	if err := b.addSkillVolumes(ctx, job, task, agent); err != nil {
		return fmt.Errorf("failed to add skill volumes: %w", err)
	}
	if err := b.addSecretVolumesIfNeeded(ctx, job, task, agent, provider, secretUseGranted); err != nil {
		return err
	}
	if task.Spec.SessionRef != nil {
		b.addSessionVolume(job, task)
	}
	if task.Spec.Timeout != nil {
		seconds := int64(task.Spec.Timeout.Seconds())
		job.Spec.ActiveDeadlineSeconds = &seconds
	}
	return nil
}

func applyJobAgentLabels(job *batchv1.Job, agent *corev1alpha1.Agent) {
	if agent.Name != "" && agent.Namespace == job.Namespace {
		job.Labels[labels.LabelAgentName] = labels.SelectorValue(agent.Name)
		job.Spec.Template.Labels[labels.LabelAgentName] = labels.SelectorValue(agent.Name)
	}
	if agent.UID != "" {
		job.Labels[labels.LabelAgentUID] = string(agent.UID)
		job.Spec.Template.Labels[labels.LabelAgentUID] = string(agent.UID)
	}
}

func stripConfinedTaskOutboundEnv(job *batchv1.Job, confinedTask bool) {
	if !confinedTask || job == nil {
		return
	}
	for i := range job.Spec.Template.Spec.Containers {
		container := &job.Spec.Template.Spec.Containers[i]
		container.Env = removeControllerEnv(container.Env, workerenv.OutboundAccessTrustedGatewayServices)
		container.Env = removeControllerEnv(container.Env, workerenv.OutboundAccessTrustedTokenEndpointServices)
		container.Env = removeControllerEnv(container.Env, workerenv.AllowPrivateToolEndpoints)
	}
}

func (b *JobBuilder) applyRepositoryValidationJobHardening(job *batchv1.Job, task *corev1alpha1.Task, validationTask, patchVerifyTask bool) error {
	if !validationTask && !patchVerifyTask {
		return nil
	}
	applyRepositoryMonitorValidationDefaultTolerations(&job.Spec.Template.Spec)
	if validationTask {
		if err := b.addRepositoryMonitorValidationCommand(job, task); err != nil {
			return err
		}
	}
	if isPublicationCheck(task) {
		if task.Annotations[labels.AnnotationValidationDeltaDigest] == "" || !taskUsesWorkspaceInitContainer(task) {
			return fmt.Errorf("publication check requires an isolated checkout and delta")
		}
		pod := &job.Spec.Template.Spec
		pod.AutomountServiceAccountToken = new(false)
		pod.EnableServiceLinks = new(false)
		pod.Containers[0].Env = []corev1.EnvVar{{Name: workerHomeEnvName, Value: workerHomePath}}
		pod.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
	if err := b.addValidationWorkspaceDeltaInit(job, task); err != nil {
		return err
	}
	if err := b.addRepositoryMonitorValidationNetworkGate(job, task); err != nil {
		return err
	}
	if err := applyRepositoryMonitorValidationProcessLimit(job, task); err != nil {
		return err
	}
	applyRepositoryMonitorValidationStorageBounds(job)
	return nil
}

func taskPodFailurePolicy(validationTask bool) *batchv1.PodFailurePolicy {
	if validationTask {
		return nil
	}
	return defaultDisruptionIgnoringPodFailurePolicy()
}

func defaultDisruptionIgnoringPodFailurePolicy() *batchv1.PodFailurePolicy {
	return &batchv1.PodFailurePolicy{
		Rules: []batchv1.PodFailurePolicyRule{
			{
				Action: batchv1.PodFailurePolicyActionIgnore,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
					{
						Type:   corev1.DisruptionTarget,
						Status: corev1.ConditionTrue,
					},
				},
			},
			{
				Action: batchv1.PodFailurePolicyActionFailJob,
				OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
					Operator: batchv1.PodFailurePolicyOnExitCodesOpNotIn,
					Values:   []int32{0},
				},
			},
		},
	}
}

func (b *JobBuilder) podHostUsers(validationTask bool) *bool {
	if validationTask || !b.ClusterCapabilities.PodUserNamespaces {
		return nil
	}
	return new(false)
}

func (b *JobBuilder) buildPodSecurityContext() *corev1.PodSecurityContext {
	sc := &corev1.PodSecurityContext{
		RunAsNonRoot: new(true),
		RunAsUser:    new(int64(1000)),
		RunAsGroup:   new(int64(1000)),
		FSGroup:      new(int64(1000)),
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
	if b.ClusterCapabilities.SupplementalGroupsStrict {
		sc.SupplementalGroupsPolicy = new(corev1.SupplementalGroupsPolicyStrict)
	}
	return sc
}

func (b *JobBuilder) buildContainerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		RunAsNonRoot:             new(true),
		RunAsUser:                new(int64(1000)),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
}

func (b *JobBuilder) buildContainerWithOptions(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, opts JobBuildOptions) (corev1.Container, error) {
	workerEnv, err := b.buildEnvVarsWithOptions(ctx, task, agent, provider, opts)
	if err != nil {
		return corev1.Container{}, err
	}
	container := corev1.Container{
		Name:            workerContainerName,
		ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: b.buildContainerSecurityContext(),
		Resources:       b.buildResources(task, agent),
		Env:             workerEnv,
		VolumeMounts:    []corev1.VolumeMount{},
	}

	switch task.Spec.Type {
	case corev1alpha1.TaskTypeAI:
		container.Image = b.AIWorkerImage
		container.ImagePullPolicy = platformImagePullPolicy(container.Image)
		container.Command = []string{workerBinaryPath}
		container.Args = []string{"--mode=ai"}
	case corev1alpha1.TaskTypeContainer:
		if task.Spec.Image != "" {
			container.Image = task.Spec.Image
			if effectiveWorkspace(task) != nil {
				container.WorkingDir = workspaceWorkingDir(task)
				if !envVarExists(container.Env, workerHomeEnvName) {
					container.Env = append(container.Env, corev1.EnvVar{Name: workerHomeEnvName, Value: workerHomePath})
				}
			}
			if len(task.Spec.Command) > 0 {
				container.Command = task.Spec.Command
			}
			if len(task.Spec.Args) > 0 {
				container.Args = task.Spec.Args
			}
			if opts.RepositoryMonitorValidation || isRepositoryMonitorValidationTask(task) {
				container.Command = []string{path.Join(repositoryMonitorValidationNetworkSandboxMount, repositoryMonitorValidationNetworkSandboxBinary)}
				if opts.ValidationOutputTailBytes < 0 || opts.ValidationOutputTailBytes > workerenv.RepositoryValidationMaxOutputTailBytes {
					return corev1.Container{}, fmt.Errorf("repository validation output tail must be between 0 and %d bytes", workerenv.RepositoryValidationMaxOutputTailBytes)
				}
				container.Args = repositoryMonitorValidationContainerArgs(opts.ValidationOutputTailBytes)
				container.TerminationMessagePath = corev1.TerminationMessagePathDefault
				container.TerminationMessagePolicy = corev1.TerminationMessageReadFile
			} else if isRepositoryScanPatchVerifyTask(task) || isRepositoryScanPoCVerifyTask(task) {
				container.Command = []string{path.Join(repositoryMonitorValidationNetworkSandboxMount, repositoryMonitorValidationNetworkSandboxBinary)}
				container.Args = verificationSandboxArgs(task)
				container.TerminationMessagePath = corev1.TerminationMessagePathDefault
				container.TerminationMessagePolicy = corev1.TerminationMessageReadFile
			}
		} else {
			container.Image = b.GeneralWorkerImage
			container.ImagePullPolicy = platformImagePullPolicy(container.Image)
			container.Command = []string{workerBinaryPath}
			workerArgs := make([]string, 0, len(task.Spec.Command)+len(task.Spec.Args))
			workerArgs = append(workerArgs, task.Spec.Command...)
			workerArgs = append(workerArgs, task.Spec.Args...)
			container.Args = workerArgs
		}
	case corev1alpha1.TaskTypeAgent:
	}

	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name:      runtimePoolTempVolume,
		MountPath: workerTempPath,
	})

	return container, nil
}

func platformImagePullPolicy(image string) corev1.PullPolicy {
	named, err := distributionref.ParseNormalizedNamed(image)
	if err == nil {
		if _, pinned := named.(distributionref.Digested); pinned {
			return corev1.PullIfNotPresent
		}
	}
	return corev1.PullAlways
}

func resolveExecution(task *corev1alpha1.Task, agent *corev1alpha1.Agent) *corev1alpha1.ExecutionSpec {
	var effective corev1alpha1.ExecutionSpec

	if agent != nil && agent.Spec.Execution != nil {
		effective.RuntimeClassName = agent.Spec.Execution.RuntimeClassName
		effective.NodeSelector = copyNodeSelector(agent.Spec.Execution.NodeSelector)
		effective.Tolerations = copyTolerations(agent.Spec.Execution.Tolerations)
		if agent.Spec.Execution.Affinity != nil {
			effective.Affinity = agent.Spec.Execution.Affinity.DeepCopy()
		}
	}

	if task != nil && task.Spec.Execution != nil {
		if task.Spec.Execution.RuntimeClassName != "" {
			effective.RuntimeClassName = task.Spec.Execution.RuntimeClassName
		}
		if task.Spec.Execution.NodeSelector != nil {
			effective.NodeSelector = copyNodeSelector(task.Spec.Execution.NodeSelector)
		}
		if task.Spec.Execution.Tolerations != nil {
			effective.Tolerations = copyTolerations(task.Spec.Execution.Tolerations)
		}
		if task.Spec.Execution.Affinity != nil {
			effective.Affinity = task.Spec.Execution.Affinity.DeepCopy()
		}
	}

	if effective.RuntimeClassName == "" && len(effective.NodeSelector) == 0 && len(effective.Tolerations) == 0 && effective.Affinity == nil {
		return nil
	}

	return &effective
}

func applyExecution(job *batchv1.Job, execution *corev1alpha1.ExecutionSpec) {
	if job == nil || execution == nil {
		return
	}

	if execution.RuntimeClassName != "" {
		job.Spec.Template.Spec.RuntimeClassName = new(execution.RuntimeClassName)
	}
	if len(execution.NodeSelector) > 0 {
		job.Spec.Template.Spec.NodeSelector = copyNodeSelector(execution.NodeSelector)
	}
	if len(execution.Tolerations) > 0 {
		job.Spec.Template.Spec.Tolerations = copyTolerations(execution.Tolerations)
	}
	if execution.Affinity != nil {
		job.Spec.Template.Spec.Affinity = execution.Affinity.DeepCopy()
	}
}

func copyNodeSelector(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}

	return maps.Clone(in)
}

func copyTolerations(in []corev1.Toleration) []corev1.Toleration {
	if in == nil {
		return nil
	}

	out := make([]corev1.Toleration, len(in))
	copy(out, in)

	return out
}

func (b *JobBuilder) buildResources(task *corev1alpha1.Task, agent *corev1alpha1.Agent) corev1.ResourceRequirements {
	if task.Spec.Resources.Limits != nil || task.Spec.Resources.Requests != nil {
		return *task.Spec.Resources.DeepCopy()
	}

	if agent != nil && (agent.Spec.Resources.Limits != nil || agent.Spec.Resources.Requests != nil) {
		return agent.Spec.Resources
	}

	if isRepositoryScanPoCVerifyTask(task) || isRepositoryScanPatchVerifyTask(task) {
		return defaultVerificationTaskResourceRequirements()
	}

	return defaultTaskResourceRequirements()
}

func (b *JobBuilder) buildEnvVarsWithOptions(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, opts JobBuildOptions) ([]corev1.EnvVar, error) {
	baseEnv := workerenv.BaseEnv{
		TaskName:       task.Name,
		TaskNamespace:  task.Namespace,
		TaskUID:        string(task.UID),
		ResultEndpoint: fmt.Sprintf("%s/internal/v1/results/%s/%s", b.ControllerURL, task.Namespace, task.Name),
		ControllerURL:  b.ControllerURL,
	}
	if agent != nil {
		baseEnv.AgentName = agent.Name
	}
	envVars := baseEnv.EnvVars()
	if taskRequestsReadOnlyAgent(task) {
		envVars = setControllerEnv(envVars, workerenv.ResultStdout, scheduledRunLabelValue)
	}
	envVars = b.addTelemetryEnvVars(envVars, task)

	envVars = appendTaskEnvVars(envVars, task)
	envVars = setControllerEnv(envVars, workerenv.TaskName, task.Name)
	envVars = setControllerEnv(envVars, workerenv.TaskNamespace, task.Namespace)
	envVars = setControllerEnv(envVars, workerenv.TaskUID, string(task.UID))
	if agent != nil {
		envVars = setControllerEnv(envVars, workerenv.AgentName, agent.Name)
	}
	envVars = setControllerEnv(envVars, workerenv.ResultEndpoint, fmt.Sprintf("%s/internal/v1/results/%s/%s", b.ControllerURL, task.Namespace, task.Name))
	envVars = setControllerEnv(envVars, workerenv.ControllerURL, b.ControllerURL)
	envVars = setControllerEnvValue(envVars, workerenv.AITools, "")
	envVars = setControllerEnvValue(envVars, workerenv.GatewayReplyEnabled, "")
	envVars = setControllerEnvValue(envVars, workerenv.CoordinationEnabled, "")
	envVars = setControllerEnvValue(envVars, workerenv.AutonomousMode, "")
	envVars = setControllerEnvValue(envVars, workerenv.ResolvedApprovals, "")
	envVars = setControllerEnvValue(envVars, workerenv.ApprovalRequiredTools, "")
	envVars = setTransactionCredentialAuthorizationEnv(
		envVars,
		task.Spec.Transaction,
		b.EnforceTransactionCredentialAuth,
	)
	envVars = addTransactionEnvVars(
		envVars,
		task.Spec.Transaction,
		b.TransactionCredentialReadScopes,
	)

	if task.Spec.PriorTaskRef != nil {
		envVars = append(envVars,
			corev1.EnvVar{Name: workerenv.PriorTask, Value: task.Spec.PriorTaskRef.Name},
		)
		priorNS := task.Spec.PriorTaskRef.Namespace
		if priorNS == "" {
			priorNS = task.Namespace
		}
		envVars = append(envVars,
			corev1.EnvVar{Name: workerenv.PriorTaskNamespace, Value: priorNS},
		)
	}

	if parentTask := labels.ParentTaskName(task.Labels, task.Annotations); parentTask != "" {
		envVars = append(envVars,
			corev1.EnvVar{Name: workerenv.ParentTask, Value: parentTask},
		)
	}

	if task.Spec.Type == corev1alpha1.TaskTypeAI {
		aiEnvVars, err := b.addAIEnvVars(ctx, envVars, task, agent, provider, opts)
		if err != nil {
			return nil, err
		}
		envVars = aiEnvVars
		if opts.AISoul != nil {
			envVars = setControllerEnvValue(envVars, workerenv.AISystemPrompt, literalKubernetesPrompt(opts.AISoul.Prompt))
			envVars = setControllerEnvValue(envVars, workerenv.AIPrompt, literalKubernetesPrompt(opts.AISoul.UserPrompt))
		}
		if agent != nil && (agent.Spec.SecretRef == nil || !b.directSecretMountsAllowed(task) || taskRequestsRuntimeAuthOnly(task)) {
			b.reportCodeExecSettings(ctx, agent, nil)
		}
		for _, name := range reservedAIWorkerCodeExecEnvNames() {
			if name == workerenv.CodeExecBackend {
				continue
			}
			if value := strings.TrimSpace(b.AIWorkerCodeExecEnv[name]); value != "" {
				envVars = setControllerEnv(envVars, name, literalKubernetesPrompt(value))
			}
		}
		if b.ClusterCapabilities.SupplementalGroupsStrict {
			envVars = setControllerEnv(envVars, workerenv.CodeExecKubernetesSuppStrict, scheduledRunLabelValue)
		}
		if b.ClusterCapabilities.PodUserNamespaces {
			envVars = setControllerEnv(envVars, workerenv.CodeExecKubernetesHostUsers, "false")
		}
	}

	if task.Spec.Type == corev1alpha1.TaskTypeContainer {
		envVars = b.addWorkspaceEnvVars(envVars, task)
	}
	envVars = setControllerEnvValue(envVars, workerenv.ResolvedApprovals, opts.ResolvedApprovalsJSON)
	frozenBindings := ""
	if len(opts.ConnectionBindings) > 0 {
		encoded, err := json.Marshal(opts.ConnectionBindings)
		if err != nil {
			return nil, fmt.Errorf("encode frozen connection bindings: %w", err)
		}
		frozenBindings = string(encoded)
	}
	envVars = setControllerEnvValue(envVars, workerenv.ConnectionBindings, frozenBindings)
	if taskRequestsReadOnlyAgent(task) {
		envVars = setControllerEnv(envVars, workerenv.ResultStdout, scheduledRunLabelValue)
	}

	return envVars, nil
}

func (b *JobBuilder) addTelemetryEnvVars(envVars []corev1.EnvVar, task *corev1alpha1.Task) []corev1.EnvVar {
	if task != nil && task.Annotations != nil {
		envVars = setControllerEnv(envVars, workerenv.TraceParent, task.Annotations[labels.AnnotationTraceParent])
		envVars = setControllerEnv(envVars, workerenv.TraceState, task.Annotations[labels.AnnotationTraceState])
	}
	if !b.EnableTelemetry || task == nil || task.Spec.Type != corev1alpha1.TaskTypeAI {
		return envVars
	}
	if !workerReachableOTLPEndpointConfigured(os.Getenv) {
		return envVars
	}
	envVars = setControllerEnv(envVars, workerenv.EnableTelemetry, scheduledRunLabelValue)
	unreachableSignalOverrides := unreachableWorkerOTLPSignalEndpoints(os.Getenv)
	for _, name := range []string{
		runtimePoolTelemetryEndpointEnv,
		runtimePoolTracesEndpointEnv,
		runtimePoolMetricsEndpointEnv,
		"OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_EXPORTER_OTLP_METRICS_INSECURE",
		"OTEL_EXPORTER_OTLP_TIMEOUT",
		"OTEL_EXPORTER_OTLP_TRACES_TIMEOUT",
		"OTEL_EXPORTER_OTLP_METRICS_TIMEOUT",
		"OTEL_EXPORTER_OTLP_COMPRESSION",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION",
		"OTEL_EXPORTER_OTLP_METRICS_COMPRESSION",
	} {
		if signal := otlpSignalFromEnvName(name); signal != "" && unreachableSignalOverrides[signal] {
			continue
		}
		value := os.Getenv(name)
		if strings.HasSuffix(name, "_ENDPOINT") && !isWorkerReachableOTLPEndpoint(value) {
			value = ""
		}
		envVars = setControllerEnv(envVars, name, safeWorkerOTLPEnvValue(name, value))
	}
	return envVars
}

func unreachableWorkerOTLPSignalEndpoints(getenv func(string) string) map[string]bool {
	out := map[string]bool{}
	for _, signal := range []string{"TRACES", "METRICS"} {
		name := "OTEL_EXPORTER_OTLP_" + signal + "_ENDPOINT"
		if strings.TrimSpace(getenv(name)) != "" && !isWorkerReachableOTLPEndpoint(getenv(name)) {
			out[signal] = true
		}
	}
	return out
}

func otlpSignalFromEnvName(name string) string {
	for _, signal := range []string{"TRACES", "METRICS"} {
		if strings.HasPrefix(name, "OTEL_EXPORTER_OTLP_"+signal+"_") {
			return signal
		}
	}
	return ""
}

func (b *JobBuilder) validateContainerTaskEnvSources(task *corev1alpha1.Task, secretUseGranted bool) error {
	if !isUntrustedComputeTask(task) || b.directSecretMountsAllowed(task) {
		return nil
	}
	for i, envVar := range task.Spec.Env {
		source := envVar.ValueFrom
		if source == nil {
			continue
		}
		var field string
		switch {
		case source.SecretKeyRef != nil:
			if secretUseGranted {
				continue
			}
			field = "valueFrom.secretKeyRef"
		case source.ConfigMapKeyRef != nil:
			field = "valueFrom.configMapKeyRef"
		case source.FileKeyRef != nil:
			field = "valueFrom.fileKeyRef"
		case source.FieldRef != nil || source.ResourceFieldRef != nil:
			continue
		default:
			field = "an unrecognized valueFrom source"
		}
		return fmt.Errorf(
			"container Task spec.env[%d] (%s) uses %s, which container Tasks receive only when the operator enables direct Secret mounts (%s=true); valueFrom.fieldRef and valueFrom.resourceFieldRef are always allowed",
			i, envVar.Name, field, directSecretMountsEnvVar,
		)
	}
	return nil
}

func appendTaskEnvVars(envVars []corev1.EnvVar, task *corev1alpha1.Task) []corev1.EnvVar {
	if task == nil {
		return envVars
	}
	for _, envVar := range task.Spec.Env {
		if isReservedTaskEnv(task, envVar.Name) {
			continue
		}
		envVars = append(envVars, envVar)
	}
	return envVars
}

func isReservedTaskEnv(task *corev1alpha1.Task, name string) bool {
	if task == nil {
		return false
	}
	switch task.Spec.Type {
	case corev1alpha1.TaskTypeAI:
		return isReservedAIWorkerTelemetryEnv(name) ||
			isReservedAIWorkerCodeExecEnv(name) ||
			isReservedAIWorkerProviderConnectionEnv(name) ||
			slices.Contains(controllerOwnedWorkerEnvNames(), name)
	case corev1alpha1.TaskTypeContainer, corev1alpha1.TaskTypeAgent:
	}
	return false
}

func isReservedAIWorkerCodeExecEnv(name string) bool {
	return strings.HasPrefix(name, workerenv.CodeExecEnvPrefix)
}

func isReservedAIWorkerProviderConnectionEnv(name string) bool {
	switch name {
	case workerenv.AIBaseURL,
		workerenv.AIAzureAPIVersion,
		workerenv.AnthropicBaseURL,
		workerenv.OpenAIBaseURL:
		return true
	}
	return strings.HasPrefix(name, workerenv.AIFallbackEnvPrefix)
}

func isReservedAIWorkerTelemetryEnv(name string) bool {
	if isReservedTraceContextEnv(name) {
		return true
	}
	switch name {
	case workerenv.EnableTelemetry, "OTEL_RESOURCE_ATTRIBUTES":
		return true
	default:
		return strings.HasPrefix(name, "OTEL_EXPORTER_OTLP")
	}
}

func isReservedTraceContextEnv(name string) bool {
	switch name {
	case workerenv.TraceParent, workerenv.TraceState, workerenv.TraceBaggage:
		return true
	default:
		return false
	}
}

func addTransactionEnvVars(
	envVars []corev1.EnvVar,
	tx *corev1alpha1.TaskTransaction,
	credentialReadScopes []string,
) []corev1.EnvVar {
	if tx == nil {
		for _, name := range transactionEnvNames() {
			envVars = removeControllerEnv(envVars, name)
		}
		return envVars
	}
	envVars = setControllerEnv(envVars, workerenv.TransactionID, tx.ID)
	envVars = setControllerEnv(envVars, workerenv.TransactionProfile, tx.Profile)
	envVars = setControllerEnv(envVars, workerenv.TransactionIssuer, tx.Issuer)
	envVars = setControllerEnv(envVars, workerenv.TransactionSubject, tx.Subject)
	envVars = setControllerEnv(envVars, workerenv.TransactionRequestingWorkload, tx.RequestingWorkload)
	envVars = setControllerEnv(envVars, workerenv.TransactionScope, tx.Scope)
	envVars = setControllerEnv(envVars, workerenv.TransactionScopes, workerenv.JoinCSV(tx.Scopes))
	envVars = setControllerEnv(envVars, workerenv.TransactionContextDigest, tx.ContextDigest)
	envVars = setControllerEnv(envVars, workerenv.TransactionRequesterContextDigest, tx.RequesterContextDigest)
	envVars = setControllerEnv(envVars, workerenv.TransactionCredentialSecret, tx.Context["secret"])
	envVars = setControllerEnv(
		envVars,
		workerenv.TransactionCredentialReadScopes,
		workerenv.JoinCSV(credentialReadScopes),
	)
	return envVars
}

func setTransactionCredentialAuthorizationEnv(
	envVars []corev1.EnvVar,
	tx *corev1alpha1.TaskTransaction,
	enforced bool,
) []corev1.EnvVar {
	return setControllerEnvValue(
		envVars,
		workerenv.TransactionCredentialAuthorizationEnforced,
		strconv.FormatBool(tx != nil && enforced),
	)
}

type aiConfig struct {
	providerType        string
	model               string
	temperature         string
	maxTokens           string
	prompt              string
	systemPrompt        string
	baseURL             string
	azureAPIVersion     string
	azureDeploymentName string
	tools               []string
}

func resolveAIConfig(task *corev1alpha1.Task, agent *corev1alpha1.Agent, providerCRD *corev1alpha1.Provider) aiConfig {
	var cfg aiConfig

	if providerCRD != nil {
		cfg.providerType = string(providerCRD.Spec.Type)
		cfg.model = providerCRD.Spec.DefaultModel
		cfg.baseURL = providerCRD.Spec.BaseURL
		if providerCRD.Spec.Azure != nil {
			cfg.azureAPIVersion = providerCRD.Spec.Azure.APIVersion
			cfg.azureDeploymentName = providerCRD.Spec.Azure.DeploymentName
		}
	}

	if agent != nil {
		if agent.Spec.Model != nil {
			if agent.Spec.Model.Provider != "" {
				cfg.providerType = agent.Spec.Model.Provider
			}
			if agent.Spec.Model.Name != "" {
				cfg.model = agent.Spec.Model.Name
			}
			if agent.Spec.Model.Temperature != nil {
				cfg.temperature = strconv.FormatFloat(*agent.Spec.Model.Temperature, 'f', -1, 64)
			}
			if agent.Spec.Model.MaxTokens != nil {
				cfg.maxTokens = strconv.FormatInt(int64(*agent.Spec.Model.MaxTokens), 10)
			}
		}
		if agent.Spec.SystemPrompt != nil {
			cfg.systemPrompt = agent.Spec.SystemPrompt.Inline
		}
		for _, t := range agent.Spec.Tools {
			if t.Enabled == nil || *t.Enabled {
				cfg.tools = append(cfg.tools, t.Name)
			}
		}
	}

	if task.Spec.AI != nil {
		if task.Spec.AI.Provider != "" {
			cfg.providerType = task.Spec.AI.Provider
		}
		if task.Spec.AI.Model != "" {
			cfg.model = task.Spec.AI.Model
		}
		if task.Spec.AI.Prompt != "" {
			cfg.prompt = task.Spec.AI.Prompt
		}
		if task.Spec.AI.SystemPrompt != "" {
			cfg.systemPrompt = task.Spec.AI.SystemPrompt
		}
		if len(task.Spec.AI.Tools) > 0 {
			cfg.tools = append(cfg.tools, task.Spec.AI.Tools...)
		}
	}

	if cfg.prompt == "" && task.Spec.Prompt != "" {
		cfg.prompt = task.Spec.Prompt
	}

	if providerCRD != nil {
		cfg.providerType = string(providerCRD.Spec.Type)
	}

	return cfg
}

func (b *JobBuilder) addCoordinationEnvVars(envVars []corev1.EnvVar, task *corev1alpha1.Task, agent *corev1alpha1.Agent, connectorWrite []string) []corev1.EnvVar {
	agentNames := make([]string, 0, len(agent.Spec.Coordination.AllowedAgents))
	for _, a := range agent.Spec.Coordination.AllowedAgents {
		agentNames = append(agentNames, a.Name)
	}

	depth := "0"
	if d, ok := task.Annotations[labels.AnnotationCoordinationDepth]; ok {
		depth = d
	}

	for _, envVar := range (workerenv.CoordinationEnv{
		Enabled:                 true,
		MaxDepth:                int(agent.Spec.Coordination.MaxDepth),
		MaxChildren:             int(agent.Spec.Coordination.MaxConcurrentChildren),
		AllowedAgents:           agentNames,
		Depth:                   depth,
		AutonomousMode:          agent.Spec.Coordination.Autonomous,
		AutonomousIteration:     int(task.Status.Iteration),
		AutonomousMaxIterations: int(agent.Spec.Coordination.MaxIterations),
	}).EnvVars() {
		envVars = setControllerEnvValue(envVars, envVar.Name, envVar.Value)
	}
	required := append([]string(nil), agent.Spec.Coordination.ApprovalRequiredTools...)
	required = append(required, connectorWrite...)
	return setControllerEnvValue(envVars, workerenv.ApprovalRequiredTools, workerenv.JoinCSV(sortedUnique(required)))
}

const workerContainerName = "worker"

var ErrConnectorToolResolution = errors.New("connector tool resolution failed")

func (b *JobBuilder) addAIEnvVars(ctx context.Context, //nolint:gocyclo
	envVars []corev1.EnvVar, task *corev1alpha1.Task, agent *corev1alpha1.Agent, providerCRD *corev1alpha1.Provider, opts JobBuildOptions) ([]corev1.EnvVar, error) {
	cfg := resolveAIConfig(task, agent, providerCRD)
	if opts.AISoul != nil {
		cfg.systemPrompt = opts.AISoul.Prompt
	}

	if cfg.systemPrompt == "" && agent != nil && agent.Spec.SystemPrompt != nil && agent.Spec.SystemPrompt.ConfigMapRef != nil {
		cfg.systemPrompt = b.resolveConfigMapValue(ctx, agent.Namespace, agent.Spec.SystemPrompt.ConfigMapRef)
	}

	for _, envVar := range (workerenv.AIWorkerEnv{
		Provider:            cfg.providerType,
		Model:               cfg.model,
		Temperature:         cfg.temperature,
		MaxTokens:           cfg.maxTokens,
		Prompt:              cfg.prompt,
		SystemPrompt:        cfg.systemPrompt,
		BaseURL:             cfg.baseURL,
		AzureAPIVersion:     cfg.azureAPIVersion,
		AzureDeploymentName: cfg.azureDeploymentName,
		ControllerMode:      string(b.ControllerMode),
	}).EnvVars() {
		switch envVar.Name {
		case workerenv.AITemperature, workerenv.AIMaxTokens:
			envVars = setControllerEnvValue(envVars, envVar.Name, envVar.Value)
		default:
			envVars = append(envVars, envVar)
		}
	}
	envVars = setControllerEnvValue(envVars, workerenv.AIAzureDeploymentName, cfg.azureDeploymentName)

	cfg.tools = aitools.ResolveWithGatewayReply(task, agent, opts.GatewayReplyEligible)
	coordinationConfigured := agent != nil && agent.Spec.Coordination != nil && agent.Spec.Coordination.Enabled

	visible, connectorWrite, digests, err := nativeConnectorDispatch(ctx, b.connectorReader(opts), NativeWorkerToolRegistry(task, agent),
		task, cfg.tools, opts.ConnectionBindings, opts.ConnectorToolDigests, opts.ConnectionBindingsFrozen)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnectorToolResolution, err)
	}
	cfg.tools = visible
	if (!coordinationConfigured || !agent.Spec.Coordination.Autonomous) && len(connectorWrite) > 0 {
		cfg.tools = withoutTools(cfg.tools, connectorWrite)
		connectorWrite = nil
	}

	consolidationMode := ""
	if task.Spec.AI != nil && task.Spec.AI.MemoryConsolidation != nil {
		consolidationMode = string(task.Spec.AI.MemoryConsolidation.Mode)
		if consolidationMode == "" {
			consolidationMode = string(corev1alpha1.MemoryConsolidationDryRun)
		}
		cfg.tools = nil
		connectorWrite = nil
		digests = nil
		envVars = setControllerEnvValue(envVars, workerenv.MemoryContextEnabled, "false")
	}
	envVars = setControllerEnvValue(envVars, workerenv.MemoryConsolidationMode, consolidationMode)

	envVars = setControllerEnvValue(envVars, workerenv.AITools, strings.Join(cfg.tools, ","))
	envVars = setControllerEnvValue(envVars, workerenv.AIDeprecatedMemoryTools,
		workerenv.JoinCSV(aitools.DeprecatedMemoryToolNames(task, agent)))
	if slices.Contains(cfg.tools, aitools.GatewayReplyToolName) {
		envVars = setControllerEnvValue(envVars, workerenv.GatewayReplyEnabled, "true")
	}
	for name := range digests {
		if !slices.Contains(cfg.tools, name) {
			delete(digests, name)
		}
	}
	frozenDigests := ""
	if len(digests) > 0 {
		encoded, err := json.Marshal(digests)
		if err != nil {
			return nil, fmt.Errorf("encode connector tool digests: %w", err)
		}
		frozenDigests = string(encoded)
	}
	envVars = setControllerEnvValue(envVars, workerenv.ConnectorToolDigests, frozenDigests)

	if coordinationConfigured {
		envVars = b.addCoordinationEnvVars(envVars, task, agent, connectorWrite)
	} else if len(connectorWrite) > 0 {
		envVars = setControllerEnvValue(envVars, workerenv.ApprovalRequiredTools, workerenv.JoinCSV(connectorWrite))
	}

	if aitools.RegistersCoordinationTools(task, agent) && !coordinationConfigured {
		envVars = append(envVars, corev1.EnvVar{Name: workerenv.CoordinationEnabled, Value: scheduledRunLabelValue})
	}

	relay := map[string]workerenv.ProviderRelayTarget{}
	if providerCRD != nil && providerCRD.UsesKeylessAuth() {
		relay[workerenv.ProviderRelayPrimary] = providerRelayTarget(providerCRD)
	}
	if agent != nil && agent.Spec.Model != nil && len(agent.Spec.Model.Fallbacks) > 0 {
		envVars = append(envVars, corev1.EnvVar{
			Name:  workerenv.AIFallbackCount,
			Value: fmt.Sprintf("%d", len(agent.Spec.Model.Fallbacks)),
		})
		for i, fb := range agent.Spec.Model.Fallbacks {
			deploymentKey := workerenv.FallbackAzureDeploymentNameKey(i)
			envVars = setControllerEnvValue(envVars, deploymentKey, "")
			fbProvider := &corev1alpha1.Provider{}
			if err := b.Get(ctx, client.ObjectKey{
				Namespace: task.Namespace,
				Name:      fb.ProviderRef,
			}, fbProvider); err != nil {
				continue
			}
			fallbackModel := strings.TrimSpace(fb.Model)
			if fallbackModel == "" {
				fallbackModel = fbProvider.Spec.DefaultModel
			}
			fallbackEnv := workerenv.FallbackProviderEnv{
				Provider: string(fbProvider.Spec.Type),
				Model:    fallbackModel,
				BaseURL:  fbProvider.Spec.BaseURL,
			}
			if fbProvider.Spec.Azure != nil {
				fallbackEnv.AzureAPIVersion = fbProvider.Spec.Azure.APIVersion
				fallbackEnv.AzureDeploymentName = fbProvider.Spec.Azure.DeploymentName
			}
			envVars = append(envVars, fallbackEnv.EnvVars(i)...)
			envVars = setControllerEnvValue(envVars, deploymentKey, fallbackEnv.AzureDeploymentName)
			if fbProvider.UsesKeylessAuth() {
				relay[workerenv.ProviderRelayFallback(i)] = providerRelayTarget(fbProvider)
			}
		}
	}
	relayValue, err := workerenv.EncodeProviderRelay(relay)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the provider relay: %w", err)
	}
	envVars = setControllerEnvValue(envVars, workerenv.AIProviderRelay, relayValue)

	return envVars, nil
}

func providerRelayTarget(provider *corev1alpha1.Provider) workerenv.ProviderRelayTarget {
	return workerenv.ProviderRelayTarget{Namespace: provider.Namespace, Name: provider.Name, UID: string(provider.UID)}
}

func jobProviderRelaySlots(job *batchv1.Job) map[string]workerenv.ProviderRelayTarget {
	if job == nil || len(job.Spec.Template.Spec.Containers) == 0 {
		return nil
	}
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == workerenv.AIProviderRelay {
			slots, _ := workerenv.ParseProviderRelay(env.Value)
			return slots
		}
	}
	return nil
}

func (b *JobBuilder) addTransactionTokenSecret(job *batchv1.Job, task *corev1alpha1.Task) {
	if job == nil || len(job.Spec.Template.Spec.Containers) == 0 {
		return
	}
	secretName := ""
	if task != nil && task.Annotations != nil {
		secretName = strings.TrimSpace(task.Annotations[labels.AnnotationTransactionTokenSecret])
	}
	injectTTS := b.shouldInjectContextTokenTTS(task, secretName)
	for i := range job.Spec.Template.Spec.Containers {
		container := &job.Spec.Template.Spec.Containers[i]
		container.Env = setControllerEnv(container.Env, workerenv.OutboundAccessTrustedGatewayServices, b.OutboundAccessTrustedGatewayServices)
		container.Env = setControllerEnv(container.Env, workerenv.OutboundAccessTrustedTokenEndpointServices, b.OutboundAccessTrustedTokenEndpointServices)
		allowPrivateToolEndpoints := ""
		if b.AllowPrivateToolEndpoints {
			allowPrivateToolEndpoints = strconv.FormatBool(true)
		}
		container.Env = setControllerEnv(container.Env, workerenv.AllowPrivateToolEndpoints, allowPrivateToolEndpoints)
		if injectTTS {
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenTTSEndpoint, b.ContextTokenTTSEndpoint)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenTTSAudience, b.ContextTokenTTSAudience)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenTTSTimeout, b.ContextTokenTTSTimeout)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenTTSTokenSource, b.ContextTokenTTSTokenSource)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenSubjectTokenType, b.ContextTokenSubjectTokenType)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenChildScope, b.ContextTokenChildScope)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenOutboundScope, b.ContextTokenOutboundScope)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenChildTokenTTL, b.ContextTokenChildTokenTTL)
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenToolTokenTTL, b.ContextTokenToolTokenTTL)
		} else {
			for _, name := range contextTokenTTSEnvNames() {
				container.Env = removeControllerEnv(container.Env, name)
			}
		}
		container.Env = removeControllerEnv(container.Env, workerenv.TransactionTokenFile)
		container.Env = removeControllerEnv(container.Env, workerenv.ContextTokenSubjectTokenFile)
	}

	if secretName == "" {
		return
	}
	const (
		volumeName = "transaction-token"
		mountPath  = "/var/run/orka/transaction-token"
		tokenPath  = mountPath + "/token"
	)
	defaultMode := int32(0400)
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  secretName,
				DefaultMode: &defaultMode,
				Items: []corev1.KeyToPath{{
					Key:  defaultACPWorkspaceCredentialKey,
					Path: defaultACPWorkspaceCredentialKey,
				}},
			},
		},
	})
	for i := range job.Spec.Template.Spec.Containers {
		container := &job.Spec.Template.Spec.Containers[i]
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: mountPath,
			ReadOnly:  true,
		})
		container.Env = setControllerEnv(container.Env, workerenv.TransactionTokenFile, tokenPath)
		if b.ContextTokenTTSTokenSource == contexttoken.TTSTokenSourceIncoming {
			container.Env = setControllerEnv(container.Env, workerenv.ContextTokenSubjectTokenFile, tokenPath)
		} else {
			container.Env = removeControllerEnv(container.Env, workerenv.ContextTokenSubjectTokenFile)
		}
	}
}

func (b *JobBuilder) shouldInjectContextTokenTTS(task *corev1alpha1.Task, secretName string) bool {
	if b.ContextTokenTTSEndpoint == "" {
		return false
	}
	if secretName != "" {
		return true
	}
	if task == nil || task.Spec.Transaction == nil {
		return false
	}
	return b.ContextTokenTTSTokenSource != contexttoken.TTSTokenSourceIncoming
}

func contextTokenTTSEnvNames() []string {
	return []string{
		workerenv.ContextTokenTTSEndpoint,
		workerenv.ContextTokenTTSAudience,
		workerenv.ContextTokenTTSTimeout,
		workerenv.ContextTokenTTSTokenSource,
		workerenv.ContextTokenSubjectTokenType,
		workerenv.ContextTokenChildScope,
		workerenv.ContextTokenOutboundScope,
		workerenv.ContextTokenChildTokenTTL,
		workerenv.ContextTokenToolTokenTTL,
	}
}

func (b *JobBuilder) addSecretVolumesIfNeeded(ctx context.Context, job *batchv1.Job, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, secretUseGranted bool) error {
	if !b.needsSecretVolumes(task, agent, provider, secretUseGranted) {
		return nil
	}
	return b.addSecretVolumes(ctx, job, task, agent, provider, secretUseGranted)
}

func (b *JobBuilder) addSecretVolumes(ctx context.Context, job *batchv1.Job, task *corev1alpha1.Task, agent *corev1alpha1.Agent, provider *corev1alpha1.Provider, secretUseGranted bool) error {
	allowDirectProviderSecrets := b.directProviderSecretsAllowed(task)
	allowDirectSecretMounts := b.directSecretMountsAllowed(task)
	allowTaskSecretMount := b.taskSecretMountsAllowed(task, secretUseGranted)

	if allowDirectProviderSecrets && provider != nil && provider.Spec.SecretRef != nil {
		secretName := provider.Spec.SecretRef.Name
		secretKey := provider.Spec.SecretRef.Key
		if secretKey == "" {
			secretKey = defaultSecretKey
		}

		envVarName := workerenv.AnthropicAPIKey
		if provider.Spec.Type == corev1alpha1.ProviderTypeOpenAI || provider.Spec.Type == corev1alpha1.ProviderTypeAzureOpenAI {
			envVarName = workerenv.OpenAIAPIKey
		}

		job.Spec.Template.Spec.Containers[0].Env = append(
			job.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{
				Name: envVarName,
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
						Key: secretKey,
					},
				},
			},
		)

		if provider.Spec.BaseURL != "" {
			baseURLEnvVar := workerenv.AnthropicBaseURL
			if provider.Spec.Type == corev1alpha1.ProviderTypeOpenAI || provider.Spec.Type == corev1alpha1.ProviderTypeAzureOpenAI {
				baseURLEnvVar = workerenv.OpenAIBaseURL
			}
			job.Spec.Template.Spec.Containers[0].Env = append(
				job.Spec.Template.Spec.Containers[0].Env,
				corev1.EnvVar{Name: baseURLEnvVar, Value: provider.Spec.BaseURL},
			)
		}
	}

	if allowDirectProviderSecrets && agentHasFallbackProviders(agent) {
		relayed := jobProviderRelaySlots(job)
		for i, fb := range agent.Spec.Model.Fallbacks {
			if _, ok := relayed[workerenv.ProviderRelayFallback(i)]; ok {
				continue
			}
			fbProvider := &corev1alpha1.Provider{}
			if err := b.Get(ctx, client.ObjectKey{
				Namespace: task.Namespace,
				Name:      fb.ProviderRef,
			}, fbProvider); err != nil || fbProvider.Spec.SecretRef == nil {
				continue
			}
			secretName := fbProvider.Spec.SecretRef.Name
			secretKey := fbProvider.Spec.SecretRef.Key
			if secretKey == "" {
				secretKey = defaultSecretKey
			}
			envVarName := workerenv.FallbackAPIKeyKey(i)
			job.Spec.Template.Spec.Containers[0].Env = append(
				job.Spec.Template.Spec.Containers[0].Env,
				corev1.EnvVar{
					Name: envVarName,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: secretName,
							},
							Key: secretKey,
						},
					},
				},
			)
		}
	}

	if allowTaskSecretMount && !taskRequestsRuntimeAuthOnly(task) && task.Spec.SecretRef != nil {
		secretName := task.Spec.SecretRef.Name
		job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "task-secrets",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: secretName,
				},
			},
		})
		job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			job.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "task-secrets",
				MountPath: "/secrets/task",
				ReadOnly:  true,
			},
		)
	}

	if allowDirectSecretMounts && !taskRequestsRuntimeAuthOnly(task) && agent != nil && agent.Spec.SecretRef != nil {
		secretName := agent.Spec.SecretRef.Name
		job.Spec.Template.Spec.Containers[0].EnvFrom = append(
			job.Spec.Template.Spec.Containers[0].EnvFrom,
			corev1.EnvFromSource{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				},
			},
		)
		job.Spec.Template.Spec.Containers[0].Env = reserveEnvFromKeys(job.Spec.Template.Spec.Containers[0].Env, controllerOwnedWorkerEnvNames())
		if task.Spec.Type == corev1alpha1.TaskTypeAI {
			job.Spec.Template.Spec.Containers[0].Env = reserveEnvFromKeys(job.Spec.Template.Spec.Containers[0].Env, reservedAIWorkerTelemetryEnvNames())
			env, err := b.applyAgentCodeExecSettings(ctx, job.Spec.Template.Spec.Containers[0].Env, task.Namespace, agent)
			if err != nil {
				return err
			}
			job.Spec.Template.Spec.Containers[0].Env = env
		}
		job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "agent-secrets",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: secretName,
				},
			},
		})
		job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			job.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "agent-secrets",
				MountPath: "/secrets/agent",
				ReadOnly:  true,
			},
		)
	}
	return nil
}

func reserveEnvFromKeys(envVars []corev1.EnvVar, names []string) []corev1.EnvVar {
	present := make(map[string]struct{}, len(envVars)+len(names))
	for _, envVar := range envVars {
		present[envVar.Name] = struct{}{}
	}
	for _, name := range names {
		if _, ok := present[name]; ok {
			continue
		}
		present[name] = struct{}{}
		envVars = append(envVars, corev1.EnvVar{Name: name})
	}
	return envVars
}

func controllerOwnedWorkerEnvNames() []string {
	names := []string{
		workerenv.OutboundAccessTrustedGatewayServices,
		workerenv.OutboundAccessTrustedTokenEndpointServices,
		workerenv.TransactionTokenFile,
		workerenv.ContextTokenSubjectTokenFile,
		workerenv.ServiceAccountToken,
		workerenv.ServiceAccountTokenPath,
		workerenv.TransactionCredentialAuthorizationEnforced,
		workerenv.AllowPrivateToolEndpoints,
	}
	names = append(names, contextTokenTTSEnvNames()...)
	return append(names, transactionEnvNames()...)
}

func (b *JobBuilder) applyAgentCodeExecSettings(ctx context.Context, envVars []corev1.EnvVar, namespace string, agent *corev1alpha1.Agent) ([]corev1.EnvVar, error) {
	settings, err := b.agentCodeExecSettings(ctx, namespace, agent)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(settings.accepted))
	for name := range settings.accepted {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		envVars = setControllerEnv(envVars, name, literalKubernetesPrompt(settings.accepted[name]))
	}
	envVars = reserveEnvFromKeys(envVars, reservedAIWorkerCodeExecEnvNames())
	return reserveEnvFromKeys(envVars, settings.keys), nil
}

func AIWorkerCodeExecEnvFromProcess(getenv func(string) string) map[string]string {
	values := map[string]string{}
	for _, name := range reservedAIWorkerCodeExecEnvNames() {
		if name == workerenv.CodeExecBackend {
			continue
		}
		if value := strings.TrimSpace(getenv(name)); value != "" {
			values[name] = value
		}
	}
	return values
}

func reservedAIWorkerCodeExecEnvNames() []string {
	return []string{
		workerenv.CodeExecBackend,
		workerenv.CodeExecLocalCPUSeconds,
		workerenv.CodeExecLocalMemoryKB,
		workerenv.CodeExecLocalMaxProcesses,
		workerenv.CodeExecKubernetesImage,
		workerenv.CodeExecKubernetesPythonImage,
		workerenv.CodeExecKubernetesNodeImage,
		workerenv.CodeExecKubernetesBashImage,
		workerenv.CodeExecKubernetesCPURequest,
		workerenv.CodeExecKubernetesCPULimit,
		workerenv.CodeExecKubernetesMemoryRequest,
		workerenv.CodeExecKubernetesMemoryLimit,
		workerenv.CodeExecKubernetesNetworkPolicy,
		workerenv.CodeExecKubernetesRuntimeClass,
		workerenv.CodeExecKubernetesAppArmor,
		workerenv.CodeExecKubernetesHostUsers,
		workerenv.CodeExecKubernetesSuppStrict,
	}
}

func transactionEnvNames() []string {
	return []string{
		workerenv.TransactionID,
		workerenv.TransactionProfile,
		workerenv.TransactionIssuer,
		workerenv.TransactionSubject,
		workerenv.TransactionRequestingWorkload,
		workerenv.TransactionScope,
		workerenv.TransactionScopes,
		workerenv.TransactionContextDigest,
		workerenv.TransactionRequesterContextDigest,
		workerenv.TransactionCredentialSecret,
		workerenv.TransactionCredentialReadScopes,
	}
}

func reservedAIWorkerTelemetryEnvNames() []string {
	return []string{
		workerenv.EnableTelemetry,
		workerenv.TraceParent,
		workerenv.TraceState,
		workerenv.TraceBaggage,
		runtimePoolTelemetryEndpointEnv,
		runtimePoolTracesEndpointEnv,
		runtimePoolMetricsEndpointEnv,
		"OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_EXPORTER_OTLP_METRICS_INSECURE",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS",
		"OTEL_EXPORTER_OTLP_TIMEOUT",
		"OTEL_EXPORTER_OTLP_TRACES_TIMEOUT",
		"OTEL_EXPORTER_OTLP_METRICS_TIMEOUT",
		"OTEL_EXPORTER_OTLP_COMPRESSION",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION",
		"OTEL_EXPORTER_OTLP_METRICS_COMPRESSION",
		"OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_CLIENT_KEY",
		"OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY",
		"OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY",
		"OTEL_RESOURCE_ATTRIBUTES",
	}
}

func scopedAgentRuntimeSecretCoordinates(task *corev1alpha1.Task, agent *corev1alpha1.Agent) (namespace, name string, err error) {
	if task == nil {
		return "", "", nil
	}
	if repositoryMonitorTaskUsesPinnedRuntimeAuth(task) {
		namespace = strings.TrimSpace(task.Spec.SecretRef.Namespace)
		if namespace == "" {
			namespace = task.Namespace
		}
		if namespace != task.Namespace {
			return "", "", fmt.Errorf("runtime-auth-only task secretRef namespace %q does not match task namespace %q", namespace, task.Namespace)
		}
		return namespace, strings.TrimSpace(task.Spec.SecretRef.Name), nil
	}
	if agent == nil || agent.Spec.SecretRef == nil || strings.TrimSpace(agent.Spec.SecretRef.Name) == "" {
		return "", "", nil
	}
	return task.Namespace, strings.TrimSpace(agent.Spec.SecretRef.Name), nil
}

func repositoryMonitorTaskUsesPinnedRuntimeAuth(task *corev1alpha1.Task) bool {
	return task != nil && taskRequestsRuntimeAuthOnly(task) && task.Spec.SecretRef != nil &&
		strings.TrimSpace(task.Spec.SecretRef.Name) != "" &&
		strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationActionKind]) == repositoryMonitorIssueActionImplementation &&
		strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationRuntimeAgentGeneration]) != "" &&
		strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthFields]) != ""
}

func validateScopedRuntimeSecretBinding(task *corev1alpha1.Task, secret *corev1.Secret) error {
	if task == nil || !taskRequestsRuntimeAuthOnly(task) {
		return nil
	}
	expectedUID := strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthUID])
	pinnedFields := strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthFields])
	if expectedUID == "" && pinnedFields == "" {
		return nil
	}
	if secret == nil {
		return fmt.Errorf("%w: runtime auth snapshot is missing", errRepositoryMonitorRuntimeAuthBindingInvalid)
	}
	if expectedUID != "" && string(secret.UID) != expectedUID {
		return fmt.Errorf("%w: runtime credential Secret UID changed", errRepositoryMonitorRuntimeAuthBindingInvalid)
	}
	if secret.Immutable == nil || !*secret.Immutable {
		return fmt.Errorf("%w: runtime credential Secret is not immutable", errRepositoryMonitorRuntimeAuthBindingInvalid)
	}
	return nil
}

func repositoryMonitorPinnedRuntimeAuthFields(task *corev1alpha1.Task) []string {
	if task == nil {
		return nil
	}
	var keys []string
	for key := range strings.SplitSeq(task.Annotations[repositoryMonitorIssueAnnotationRuntimeAuthFields], ",") {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func scopedAgentRuntimeSecretKeys(agent *corev1alpha1.Agent) (keys, credentialKeys []string, err error) {
	if agent != nil && agent.Spec.Runtime != nil && agent.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		return nil, nil, fmt.Errorf("scoped agent runtime credentials do not support external runtimeRef %q", agent.Spec.Runtime.RuntimeRef.Name)
	}
	switch readOnlyAgentRuntimeType(agent) {
	case corev1alpha1.AgentRuntimeCodex:
		return []string{workerenv.OpenAIAPIKey, workerenv.CodexAPIKey, workerenv.OpenAIBaseURL}, []string{workerenv.OpenAIAPIKey, workerenv.CodexAPIKey}, nil
	case corev1alpha1.AgentRuntimeClaude:
		return []string{workerenv.AnthropicAPIKey, workerenv.AnthropicBaseURL}, []string{workerenv.AnthropicAPIKey}, nil
	case corev1alpha1.AgentRuntimeCopilot:
		return nil, nil, fmt.Errorf("scoped agent runtime credentials do not support copilot because %s can mutate GitHub", workerenv.GitHubToken)
	case corev1alpha1.AgentRuntimeOpencode:
	}
	return nil, nil, fmt.Errorf("scoped agent runtime credentials do not support runtime %q", readOnlyAgentRuntimeType(agent))
}

func readOnlyAgentRuntimeType(agent *corev1alpha1.Agent) corev1alpha1.AgentRuntimeType {
	if agent == nil || agent.Spec.Runtime == nil {
		return corev1alpha1.AgentRuntimeClaude
	}
	switch agent.Spec.Runtime.Type {
	case corev1alpha1.AgentRuntimeCodex, corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCopilot,
		corev1alpha1.AgentRuntimeOpencode:
		return agent.Spec.Runtime.Type
	default:
		return corev1alpha1.AgentRuntimeClaude
	}
}

func (b *JobBuilder) addSessionVolume(job *batchv1.Job, task *corev1alpha1.Task) {
	sessionName := task.Spec.SessionRef.Name

	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: sessionDataVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})

	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
		job.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      sessionDataVolumeName,
			MountPath: "/session",
			ReadOnly:  true,
		},
	)

	transcriptURL := fmt.Sprintf("%s/internal/v1/sessions/%s/%s/transcript?taskName=%s",
		b.ControllerURL, url.PathEscape(task.Namespace), url.PathEscape(sessionName), url.QueryEscape(task.Name))

	volumeMounts := make([]corev1.VolumeMount, 0, 2)
	volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: sessionDataVolumeName, MountPath: "/session"})
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: "session-token",
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{
						ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
							Path:              defaultACPWorkspaceCredentialKey,
							ExpirationSeconds: new(int64(3600)),
						},
					},
				},
			},
		},
	})
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "session-token",
		MountPath: "/var/run/secrets/kubernetes.io/serviceaccount",
		ReadOnly:  true,
	})

	initContainer := corev1.Container{
		Name:            "fetch-session",
		Image:           b.InitImage,
		ImagePullPolicy: platformImagePullPolicy(b.InitImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{"sh", "-c", sessionTranscriptFetchCommand()},
		Env: []corev1.EnvVar{
			{Name: sessionTranscriptURLEnv, Value: transcriptURL},
			{Name: sessionTranscriptRequiredEnv, Value: strconv.FormatBool(task.Spec.SessionRef.PromptIncluded)},
			{Name: sessionTranscriptMaxAttemptsEnv, Value: sessionTranscriptMaxAttempts(task.Spec.SessionRef.PromptIncluded, task.Spec.Timeout)},
		},
		VolumeMounts: volumeMounts,
	}

	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, initContainer)

	job.Spec.Template.Spec.Containers[0].Env = append(
		job.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: workerenv.SessionName, Value: sessionName},
		corev1.EnvVar{Name: workerenv.SessionPromptIncluded, Value: strconv.FormatBool(task.Spec.SessionRef.PromptIncluded)},
	)
}

func sessionTranscriptMaxAttempts(promptIncluded bool, timeout *metav1.Duration) string {
	attempts := 5
	if promptIncluded {
		attempts = 300
	}
	if timeout != nil && timeout.Duration > 0 {
		deadlineBudget := max(1, int(timeout.Duration/time.Second)-1)
		if promptIncluded {
			attempts = deadlineBudget
		} else {
			attempts = min(attempts, deadlineBudget)
		}
	}
	return strconv.Itoa(attempts)
}

func sessionTranscriptFetchCommand() string {
	return `set -eu
TOKEN_FILE=/var/run/secrets/kubernetes.io/serviceaccount/token
TMP=/session/transcript.jsonl.tmp
FINAL=/session/transcript.jsonl
: "${ORKA_SESSION_TRANSCRIPT_URL:?}"
: "${ORKA_SESSION_TRANSCRIPT_REQUIRED:?}"
: "${ORKA_SESSION_TRANSCRIPT_MAX_ATTEMPTS:?}"
rm -f "$TMP"
attempt=0
while true; do
  SA_JWT=$(cat "$TOKEN_FILE")
  if wget --header="Authorization: Bearer $SA_JWT" -q -O "$TMP" "$ORKA_SESSION_TRANSCRIPT_URL"; then
    mv "$TMP" "$FINAL"
    exit 0
  fi
  rm -f "$TMP"
  attempt=$((attempt + 1))
  if [ "$attempt" -ge "$ORKA_SESSION_TRANSCRIPT_MAX_ATTEMPTS" ]; then
    if [ "$ORKA_SESSION_TRANSCRIPT_REQUIRED" = "true" ]; then
      exit 1
    fi
    : > "$TMP"
    mv "$TMP" "$FINAL"
    exit 0
  fi
  sleep 1
done`
}

func workerReachableOTLPEndpointConfigured(getenv func(string) string) bool {
	for _, name := range []string{
		runtimePoolTelemetryEndpointEnv,
		runtimePoolTracesEndpointEnv,
		runtimePoolMetricsEndpointEnv,
	} {
		if isWorkerReachableOTLPEndpoint(getenv(name)) {
			return true
		}
	}
	return false
}

func isWorkerReachableOTLPEndpoint(value string) bool {
	host := otlpEndpointHost(value)
	if host == "" {
		return false
	}
	if host == localhostHost {
		return false
	}
	hostWithoutZone, _, _ := strings.Cut(host, "%")
	if ip, err := netip.ParseAddr(hostWithoutZone); err == nil {
		ip = ip.Unmap()
		return !ip.IsLoopback() && !ip.IsUnspecified()
	}
	return true
}

func otlpEndpointHost(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parseValue := value
	if !strings.Contains(value, "://") {
		parseValue = "//" + value
	}
	parsed, err := url.Parse(parseValue)
	if err != nil {
		return ""
	}
	host := parsed.Hostname()
	return strings.ToLower(strings.Trim(host, "[]"))
}

func safeWorkerOTLPEnvValue(name, value string) string {
	if !strings.HasSuffix(name, "_ENDPOINT") {
		return value
	}
	value = strings.TrimSpace(value)
	parseValue := value
	schemeLess := !strings.Contains(value, "://")
	if schemeLess {
		parseValue = "//" + value
	}
	parsed, err := url.Parse(parseValue)
	if err != nil {
		return value
	}
	if parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" {
		return value
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	sanitized := parsed.String()
	if schemeLess {
		return strings.TrimPrefix(sanitized, "//")
	}
	return sanitized
}

func setControllerEnvValue(envVars []corev1.EnvVar, name, value string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(envVars)+1)
	set := false
	for _, envVar := range envVars {
		if envVar.Name != name {
			out = append(out, envVar)
			continue
		}
		if !set {
			out = append(out, corev1.EnvVar{Name: name, Value: value})
			set = true
		}
	}
	if !set {
		out = append(out, corev1.EnvVar{Name: name, Value: value})
	}
	return out
}

func setControllerEnv(envVars []corev1.EnvVar, name, value string) []corev1.EnvVar {
	if value == "" {
		return removeControllerEnv(envVars, name)
	}
	out := make([]corev1.EnvVar, 0, len(envVars)+1)
	set := false
	for _, envVar := range envVars {
		if envVar.Name != name {
			out = append(out, envVar)
			continue
		}
		if !set {
			out = append(out, corev1.EnvVar{Name: name, Value: value})
			set = true
		}
	}
	if !set {
		out = append(out, corev1.EnvVar{Name: name, Value: value})
	}
	return out
}

func removeControllerEnv(envVars []corev1.EnvVar, name string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(envVars))
	for _, envVar := range envVars {
		if envVar.Name != name {
			out = append(out, envVar)
		}
	}
	return out
}

func envVarExists(envVars []corev1.EnvVar, name string) bool {
	for _, envVar := range envVars {
		if envVar.Name == name {
			return true
		}
	}
	return false
}

func (b *JobBuilder) resolveConfigMapValue(ctx context.Context, namespace string, ref *corev1alpha1.ConfigMapKeySelector) string {
	cm := &corev1.ConfigMap{}
	if err := b.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: namespace}, cm); err != nil {
		log.FromContext(ctx).Error(err, "failed to resolve ConfigMap for system prompt",
			"configMap", ref.Name, "namespace", namespace, "key", ref.Key)
		return ""
	}
	return cm.Data[ref.Key]
}

func (b *JobBuilder) addWorkspaceEnvVars(
	envVars []corev1.EnvVar,
	task *corev1alpha1.Task,
) []corev1.EnvVar {
	ws := effectiveWorkspace(task)
	if ws == nil {
		return envVars
	}
	if ws.GitRepo != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.GitRepo, Value: ws.GitRepo,
		})
	}
	envVars = append(envVars,
		corev1.EnvVar{Name: workerenv.GitConfigCount, Value: "1"},
		corev1.EnvVar{Name: workerenv.GitConfigKey0, Value: "safe.directory"},
		corev1.EnvVar{Name: workerenv.GitConfigValue0, Value: workspaceRootPath},
	)
	if ws.Branch != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.GitBranch, Value: ws.Branch,
		})
	}
	if ws.Ref != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.GitRef, Value: ws.Ref,
		})
	}
	if ws.SubPath != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.WorkspaceSubpath, Value: ws.SubPath,
		})
	}
	if ws.PublicationGitRepo != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.ForkRepo, Value: ws.PublicationGitRepo,
		})
	}
	if ws.PRBaseBranch != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.PRBaseBranch, Value: ws.PRBaseBranch,
		})
	}
	if ws.PushBranch != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.PushBranch, Value: ws.PushBranch,
		})
		envVars = append(envVars, corev1.EnvVar{
			Name: workerenv.RequirePushBranch, Value: scheduledRunLabelValue,
		})
	}
	return envVars
}

func (b *JobBuilder) addWorkspaceVolumes(ctx context.Context, job *batchv1.Job, task *corev1alpha1.Task, validationTask bool, opts JobBuildOptions) error {
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         taskWorkspaceVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: repositoryMonitorValidationEmptyDir(validationTask, repositoryValidationWorkspaceLimit)},
	})
	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
		job.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      taskWorkspaceVolume,
			MountPath: workspaceRootPath,
			ReadOnly:  validationTask,
		},
	)

	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         runtimePoolHomeVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: repositoryMonitorValidationEmptyDir(validationTask, repositoryValidationHomeSizeLimit)},
	})
	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
		job.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      runtimePoolHomeVolume,
			MountPath: workerHomePath,
		},
	)

	ws := effectiveWorkspace(task)
	if ws == nil {
		return nil
	}
	for _, credential := range []struct {
		volume    string
		reference *corev1alpha1.WorkspaceCredentialReference
	}{
		{gitReadCredentialVolume, ws.ReadCredentialRef},
		{"git-publication-credentials", ws.PublicationCredentialRef},
	} {
		if credential.reference == nil {
			continue
		}
		key, err := b.workspaceCredentialSecretKey(ctx, opts, task.Namespace, credential.volume, credential.reference)
		if err != nil {
			return err
		}
		job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, workspaceCredentialVolume(credential.volume, credential.reference.Name, key))
	}
	if b.directGitCredentialsAllowed(task) && !taskUsesWorkspaceInitContainer(task) {
		if volumeName := mainWorkspaceCredentialVolume(task, ws); volumeName != "" {
			job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
				job.Spec.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: volumeName, MountPath: "/secrets/git", ReadOnly: true},
			)
		}
	}
	return nil
}

var (
	errWorkspaceCredentialUnavailable = errors.New("workspace credential Secret could not be read")
	errWorkspaceCredentialMissing     = errors.New("workspace credential Secret has no token")
)

func (b *JobBuilder) workspaceCredentialSecretKey(ctx context.Context, opts JobBuildOptions, namespace, volume string, reference *corev1alpha1.WorkspaceCredentialReference) (string, error) {
	reader := b.connectorReader(opts)
	if !workspacecredential.UsesDefaultKey(reference.Key) || reader == nil {
		return strings.TrimSpace(reference.Key), nil
	}
	if opts.DispatchedJob != nil {
		return dispatchedWorkspaceCredentialKey(opts.DispatchedJob, volume, reference), nil
	}
	name := strings.TrimSpace(reference.Name)
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("%w: %s/%s does not exist", errWorkspaceCredentialMissing, namespace, name)
		}
		return "", fmt.Errorf("%w: %w", errWorkspaceCredentialUnavailable, err)
	}
	key := workspacecredential.SelectKey(secret.Data, reference.Key, true)
	if _, ok := secret.Data[key]; !ok {
		return "", fmt.Errorf("%w: %s/%s", errWorkspaceCredentialMissing, namespace, name)
	}
	return key, nil
}

func dispatchedWorkspaceCredentialKey(job *batchv1.Job, name string, reference *corev1alpha1.WorkspaceCredentialReference) string {
	for i := range job.Spec.Template.Spec.Volumes {
		volume := &job.Spec.Template.Spec.Volumes[i]
		if volume.Name != name || volume.Secret == nil || len(volume.Secret.Items) != 1 {
			continue
		}
		if key := volume.Secret.Items[0].Key; workspacecredential.KeyMatchesReference(key, reference.Key, true) {
			return key
		}
	}
	return workspacecredential.DefaultKey
}

func addAIOutputWorkspace(job *batchv1.Job) {
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         taskWorkspaceVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	container := &job.Spec.Template.Spec.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name:      taskWorkspaceVolume,
		MountPath: workspaceRootPath,
	})
	if !envVarExists(container.Env, workerArtifactsDirEnv) {
		container.Env = append(container.Env, corev1.EnvVar{Name: workerArtifactsDirEnv, Value: workspaceRootPath})
	}
}

func workspaceCredentialVolume(name, secretName, key string) corev1.Volume {
	key = strings.TrimSpace(key)
	if key == "" {
		key = defaultACPWorkspaceCredentialKey
	}
	volume := corev1.Volume{
		Name:         name,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName}},
	}
	volume.Secret.Items = []corev1.KeyToPath{{Key: key, Path: defaultACPWorkspaceCredentialKey}}
	return volume
}

func mainWorkspaceCredentialVolume(task *corev1alpha1.Task, workspace *corev1alpha1.WorkspaceConfig) string {
	if workspace == nil {
		return ""
	}
	if mainContainerNeedsGitCredentials(task) && workspace.PushBranch != "" {
		if workspace.PublicationCredentialRef != nil {
			return "git-publication-credentials"
		}
		return ""
	}
	if workspace.ReadCredentialRef != nil {
		return gitReadCredentialVolume
	}
	return ""
}

func taskNeedsWorkspace(task *corev1alpha1.Task) bool {
	return task != nil && effectiveWorkspace(task) != nil
}

func validateContainerPublicationWorkspace(task *corev1alpha1.Task) error {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeContainer {
		return nil
	}
	workspace := effectiveWorkspace(task)
	if workspace == nil {
		return nil
	}

	if strings.TrimSpace(workspace.ExpectedRemoteSHA) != "" {
		return fmt.Errorf("container Tasks do not support workspace.expectedRemoteSHA")
	}
	if workspace.CreatePR {
		return fmt.Errorf("container Tasks do not support workspace.createPR")
	}
	if field := unsupportedContainerWorkspacePolicyField(workspace); field != "" {
		return fmt.Errorf("container Tasks do not support clean-room workspace publication policy field %s", field)
	}
	if strings.TrimSpace(workspace.PushBranch) == "" {
		return nil
	}
	if strings.TrimSpace(task.Spec.Image) != "" {
		return fmt.Errorf("custom-image container Tasks do not support workspace.pushBranch publication")
	}
	if workspace.PublicationCredentialRef == nil || strings.TrimSpace(workspace.PublicationCredentialRef.Name) == "" {
		return fmt.Errorf("container workspace pushBranch requires publicationCredentialRef")
	}
	return nil
}

func unsupportedContainerWorkspacePolicyField(workspace *corev1alpha1.WorkspaceConfig) string {
	switch {
	case workspace == nil:
		return ""
	case workspace.MaxChangedFiles != nil:
		return "workspace.maxChangedFiles"
	case len(workspace.AllowedPaths) > 0:
		return "workspace.allowedPaths"
	case workspace.DenyRepositoryControlPaths:
		return "workspace.denyRepositoryControlPaths"
	case workspace.RejectBinaryFiles:
		return "workspace.rejectBinaryFiles"
	case workspace.RejectSecretLikeContent:
		return "workspace.rejectSecretLikeContent"
	default:
		return ""
	}
}

func taskNeedsWorkspaceInitContainer(task *corev1alpha1.Task) bool {
	workspace := effectiveWorkspace(task)
	if workspace == nil || isPublicationCheck(task) {
		return false
	}
	if taskUsesWorkspaceInitContainer(task) {
		return true
	}
	return task != nil && task.Spec.Type == corev1alpha1.TaskTypeContainer && (task.Spec.Image != "" || workspace.PushBranch != "")
}

func taskUsesWorkspaceInitContainer(task *corev1alpha1.Task) bool {
	return task != nil && task.Annotations[labels.AnnotationWorkspaceInitContainer] == scheduledRunLabelValue
}

func taskRequestsReadOnlyAgent(task *corev1alpha1.Task) bool {
	return task != nil && task.Annotations[labels.AnnotationAgentReadOnly] == scheduledRunLabelValue
}

func taskRequestsRuntimeAuthOnly(task *corev1alpha1.Task) bool {
	return task != nil && task.Annotations[labels.AnnotationAgentRuntimeAuthOnly] == scheduledRunLabelValue
}

func readOnlyAgentAllowedTools() []string {
	return []string{
		"Read(/workspace/**)",
		"Glob(/workspace/**)",
		"Grep(/workspace/**)",
		"LS(/workspace/**)",
	}
}

func effectiveWorkspace(task *corev1alpha1.Task) *corev1alpha1.WorkspaceConfig {
	if task == nil {
		return nil
	}
	return task.Spec.Workspace
}

func (b *JobBuilder) addWorkspaceInitContainer(job *batchv1.Job, task *corev1alpha1.Task, validationTask bool) {
	initContainer := corev1.Container{
		Name:            workspacePreparationInitContainerName,
		Image:           b.GeneralWorkerImage,
		ImagePullPolicy: platformImagePullPolicy(b.GeneralWorkerImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{workerBinaryPath},
		Args:            []string{"--prepare-workspace-only"},
		Env:             b.workspaceInitEnvVars(task, validationTask),
		VolumeMounts: []corev1.VolumeMount{
			{Name: taskWorkspaceVolume, MountPath: workspaceRootPath},
			{Name: runtimePoolHomeVolume, MountPath: workerHomePath},
			{Name: runtimePoolTempVolume, MountPath: workerTempPath},
		},
	}
	if workspace := effectiveWorkspace(task); workspace != nil && workspace.ReadCredentialRef != nil {
		initContainer.VolumeMounts = append(initContainer.VolumeMounts, corev1.VolumeMount{
			Name:      gitReadCredentialVolume,
			MountPath: "/secrets/git",
			ReadOnly:  true,
		})
	}
	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, initContainer)
}

func (b *JobBuilder) addValidationWorkspaceDeltaInit(job *batchv1.Job, task *corev1alpha1.Task) error {
	if task == nil || task.Annotations == nil {
		return nil
	}
	deltaDigest := strings.TrimSpace(task.Annotations[labels.AnnotationValidationDeltaDigest])
	if deltaDigest == "" {
		return nil
	}
	deltaSize := strings.TrimSpace(task.Annotations[labels.AnnotationValidationDeltaSize])
	requestDigest := strings.TrimSpace(task.Annotations[labels.AnnotationValidationDeltaRequestDigest])
	capabilitySecret := strings.TrimSpace(task.Annotations[labels.AnnotationValidationDeltaCapabilitySecret])
	if deltaSize == "" || requestDigest == "" || capabilitySecret == "" {
		return fmt.Errorf("validation workspace delta annotations are incomplete")
	}
	if strings.TrimSpace(b.ControllerURL) == "" {
		return fmt.Errorf("controller URL is required to download validation workspace delta")
	}
	delta := validationArtifactInit{
		name: repositoryMonitorValidationDeltaApplyContainer, volume: repositoryMonitorValidationDeltaCapabilityVolume,
		secret: capabilitySecret, key: repositoryMonitorValidationDeltaCapabilityKey,
		digest: deltaDigest, size: deltaSize, requestDigest: requestDigest, root: strings.TrimSpace(task.Annotations[labels.AnnotationValidationDeltaRelativeRoot]),
	}
	if isPublicationCheck(task) {
		baseline := validationBaseline(task)
		request := task.Annotations[labels.AnnotationValidationBaselineRequestDigest]
		if baseline == nil || baseline.SizeBytes <= 0 || artifactcap.ValidateObjectDigest(baseline.Digest) != nil || !artifactcap.IsRequestDigest(request) || delta.root != "" {
			return fmt.Errorf("invalid validation baseline")
		}
		b.addValidationArtifactInit(job, validationArtifactInit{
			name: workspacePreparationInitContainerName, volume: "validation-baseline-capability",
			secret: capabilitySecret, key: publicationCheckBaselineKey,
			digest: baseline.Digest, size: strconv.FormatInt(baseline.SizeBytes, 10), requestDigest: request, mediaType: baseline.MediaType,
		})
		delta.mediaType = artifactcap.MediaTypeWorkspaceDelta
	}
	b.addValidationArtifactInit(job, delta)
	return nil
}

type validationArtifactInit struct {
	name, volume, secret, key                    string
	digest, size, requestDigest, root, mediaType string
}

func (b *JobBuilder) addValidationArtifactInit(job *batchv1.Job, input validationArtifactInit) {
	mode := int32(0o400)
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: input.volume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  input.secret,
			DefaultMode: &mode,
			Items: []corev1.KeyToPath{{
				Key:  input.key,
				Path: repositoryMonitorValidationDeltaCapabilityKey,
			}},
		}},
	})
	init := corev1.Container{
		Name:            input.name,
		Image:           b.GeneralWorkerImage,
		ImagePullPolicy: platformImagePullPolicy(b.GeneralWorkerImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{workerBinaryPath},
		Args:            []string{repositoryMonitorValidationDeltaApplyWorkerMode, workspaceRootPath},
		Env: []corev1.EnvVar{
			{Name: "ORKA_DELTA_ARTIFACT_API_URL", Value: b.ControllerURL},
			{Name: "ORKA_DELTA_OBJECT_DIGEST", Value: input.digest},
			{Name: "ORKA_DELTA_CONTENT_LENGTH", Value: input.size},
			{Name: "ORKA_DELTA_REQUEST_DIGEST", Value: input.requestDigest},
			{Name: "ORKA_DELTA_RELATIVE_ROOT", Value: input.root},
			{Name: "ORKA_DELTA_CAPABILITY_FILE", Value: path.Join(repositoryMonitorValidationDeltaCapabilityMount, repositoryMonitorValidationDeltaCapabilityKey)},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: taskWorkspaceVolume, MountPath: workspaceRootPath},
			{Name: input.volume, MountPath: repositoryMonitorValidationDeltaCapabilityMount, ReadOnly: true},
		},
	}
	if input.mediaType != "" {
		init.Env = append(init.Env, corev1.EnvVar{Name: "ORKA_DELTA_MEDIA_TYPE", Value: input.mediaType})
	}
	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, init)
}

func (b *JobBuilder) addRepositoryMonitorValidationNetworkGate(job *batchv1.Job, task *corev1alpha1.Task) error {
	probeAddress, err := repositoryMonitorValidationProbeAddress(task)
	if err != nil {
		return err
	}
	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, corev1.Container{
		Name:            repositoryMonitorValidationNetworkProbeContainer,
		Image:           b.GeneralWorkerImage,
		ImagePullPolicy: platformImagePullPolicy(b.GeneralWorkerImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{workerBinaryPath},
		Args: []string{
			repositoryMonitorValidationNetworkProbeWorkerMode,
			probeAddress,
		},
	})
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: repositoryMonitorValidationNetworkGateVolume,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: task.Name},
			Items: []corev1.KeyToPath{{
				Key:  repositoryMonitorValidationNetworkGateKey,
				Path: repositoryMonitorValidationNetworkGateKey,
			}},
		}},
	})
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         repositoryMonitorValidationNetworkSandboxVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	gateArgs := []string{
		repositoryMonitorValidationNetworkGateWorkerMode,
		path.Join(repositoryMonitorValidationNetworkGateMount, repositoryMonitorValidationNetworkGateKey),
		path.Join(repositoryMonitorValidationNetworkSandboxMount, repositoryMonitorValidationNetworkSandboxBinary),
	}
	if usesEnvtestSandbox(task) {
		reachedAddress := path.Join(repositoryMonitorValidationNetworkSandboxMount, "reached-address")
		gateArgs = append(gateArgs, reachedAddress)
		probe := &job.Spec.Template.Spec.InitContainers[len(job.Spec.Template.Spec.InitContainers)-1]
		probe.Args = append(probe.Args, reachedAddress)
		probe.VolumeMounts = append(probe.VolumeMounts, corev1.VolumeMount{
			Name:      repositoryMonitorValidationNetworkSandboxVolume,
			MountPath: repositoryMonitorValidationNetworkSandboxMount,
		})
	}
	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, corev1.Container{
		Name:            repositoryMonitorValidationNetworkGateContainer,
		Image:           b.GeneralWorkerImage,
		ImagePullPolicy: platformImagePullPolicy(b.GeneralWorkerImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{workerBinaryPath},
		Args:            gateArgs,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      repositoryMonitorValidationNetworkGateVolume,
				MountPath: repositoryMonitorValidationNetworkGateMount,
				ReadOnly:  true,
			},
			{
				Name:      repositoryMonitorValidationNetworkSandboxVolume,
				MountPath: repositoryMonitorValidationNetworkSandboxMount,
			},
		},
	})
	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(job.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      repositoryMonitorValidationNetworkSandboxVolume,
		MountPath: repositoryMonitorValidationNetworkSandboxMount,
		ReadOnly:  true,
	})
	return nil
}

func (b *JobBuilder) addRepositoryMonitorValidationCommand(job *batchv1.Job, task *corev1alpha1.Task) error {
	commandDigest := strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationCommandDigest])
	if commandDigest == "" {
		return fmt.Errorf("repository validation command digest is required")
	}
	mode := int32(0o400)
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: repositoryMonitorValidationCommandSourceVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  tools.RepositoryValidationCommandSecretName(task.Name),
			DefaultMode: &mode,
			Items: []corev1.KeyToPath{{
				Key:  tools.RepositoryValidationCommandSecretKey,
				Path: repositoryMonitorValidationCommandFile,
			}},
		}},
	})
	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: repositoryMonitorValidationCommandVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: repositoryMonitorValidationEmptyDir(
			true,
			repositoryValidationCommandLimit,
		)},
	})
	sourcePath := path.Join(repositoryMonitorValidationCommandSourceMount, repositoryMonitorValidationCommandFile)
	destinationPath := path.Join(repositoryMonitorValidationCommandMount, repositoryMonitorValidationCommandFile)
	job.Spec.Template.Spec.InitContainers = append(job.Spec.Template.Spec.InitContainers, corev1.Container{
		Name:            repositoryMonitorValidationCommandContainer,
		Image:           b.GeneralWorkerImage,
		ImagePullPolicy: platformImagePullPolicy(b.GeneralWorkerImage),
		SecurityContext: b.buildContainerSecurityContext(),
		Command:         []string{workerBinaryPath},
		Args: []string{
			repositoryMonitorValidationCommandWorkerMode,
			sourcePath,
			destinationPath,
			commandDigest,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: repositoryMonitorValidationCommandSourceVolume, MountPath: repositoryMonitorValidationCommandSourceMount, ReadOnly: true},
			{Name: repositoryMonitorValidationCommandVolume, MountPath: repositoryMonitorValidationCommandMount},
		},
	})
	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(job.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      repositoryMonitorValidationCommandVolume,
		MountPath: repositoryMonitorValidationCommandMount,
		ReadOnly:  true,
	})
	return nil
}

func repositoryMonitorValidationProbeAddress(task *corev1alpha1.Task) (string, error) {
	workspace := effectiveWorkspace(task)
	if workspace == nil {
		return "", fmt.Errorf("repository validation requires a workspace")
	}
	parsed, err := url.Parse(strings.TrimSpace(workspace.GitRepo))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return "", fmt.Errorf("repository validation requires an HTTPS repository endpoint for network-policy enforcement")
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(parsed.Hostname(), port), nil
}

func (b *JobBuilder) workspaceInitEnvVars(task *corev1alpha1.Task, validationTask bool) []corev1.EnvVar {
	envVars := []corev1.EnvVar{
		{Name: TaskNameEnvVar, Value: task.Name},
		{Name: TaskNamespaceEnvVar, Value: task.Namespace},
		{Name: ControllerURLEnvVar, Value: b.ControllerURL},
	}
	envVars = append(envVars, workspaceInitPassthroughEnv(task.Spec.Env)...)
	if task.Spec.PriorTaskRef != nil {
		envVars = append(envVars, corev1.EnvVar{Name: workerenv.PriorTask, Value: task.Spec.PriorTaskRef.Name})
		priorNS := task.Spec.PriorTaskRef.Namespace
		if priorNS == "" {
			priorNS = task.Namespace
		}
		envVars = append(envVars, corev1.EnvVar{Name: workerenv.PriorTaskNamespace, Value: priorNS})
	}
	envVars = b.addWorkspaceEnvVars(envVars, task)
	if validationTask {
		envVars = append(envVars, corev1.EnvVar{Name: workerenv.GitRefShallow, Value: scheduledRunLabelValue})
	}
	return envVars
}

func workspaceInitPassthroughEnv(env []corev1.EnvVar) []corev1.EnvVar {
	var out []corev1.EnvVar
	for _, envVar := range env {
		if envVar.Name == workerenv.PriorTaskDiffSHA256 {
			out = append(out, envVar)
			continue
		}
		switch strings.ToUpper(envVar.Name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY":
			out = append(out, envVar)
		}
	}
	return out
}

func workspaceWorkingDir(task *corev1alpha1.Task) string {
	ws := effectiveWorkspace(task)
	if ws != nil && ws.SubPath != "" {
		return path.Join(workspaceRootPath, ws.SubPath)
	}
	return workspaceRootPath
}

func (b *JobBuilder) addSkillVolumes(ctx context.Context, job *batchv1.Job, task *corev1alpha1.Task, agent *corev1alpha1.Agent) error {
	logger := log.FromContext(ctx)
	if task.Spec.AI != nil && task.Spec.AI.MemoryConsolidation != nil {
		return nil
	}

	var skillRefs []corev1alpha1.SkillReference
	if agent != nil {
		skillRefs = append(skillRefs, agent.Spec.Skills...)
	}
	if task.Spec.AI != nil {
		skillRefs = append(skillRefs, task.Spec.AI.Skills...)
	}

	seen := make(map[string]bool)
	deduped := make([]corev1alpha1.SkillReference, 0, len(skillRefs))
	for _, ref := range skillRefs {
		var key string
		switch {
		case ref.Name != "":
			key = "skill:" + ref.Name
		case ref.ConfigMapRef != nil:
			key = "configmap:" + ref.ConfigMapRef.Name + "/" + ref.ConfigMapRef.Key
		}
		if key != "" && !seen[key] {
			seen[key] = true
			deduped = append(deduped, ref)
		}
	}
	skillRefs = deduped

	if len(skillRefs) == 0 {
		return nil
	}

	cmData := make(map[string]string)
	items := make([]corev1.KeyToPath, 0, len(skillRefs)+1)
	promptParts := make([]string, 0, len(skillRefs))

	for idx, ref := range skillRefs {
		switch {
		case ref.Name != "":
			skill := &corev1alpha1.Skill{}
			skillName := ref.Name
			if err := b.Get(ctx, client.ObjectKey{Name: skillName, Namespace: task.Namespace}, skill); err != nil {
				return fmt.Errorf("failed to get Skill %q: %w", skillName, err)
			}

			metrics.SkillsLoaded.WithLabelValues(skill.Name, task.Namespace).Inc()

			promptParts = append(promptParts, strings.TrimSpace(skill.Spec.Content.Inline))

			inlineKey := fmt.Sprintf("skill-%d-inline", idx)
			cmData[inlineKey] = skill.Spec.Content.Inline
			items = append(items, corev1.KeyToPath{
				Key:  inlineKey,
				Path: path.Join(skillName, "SKILL.md"),
			})

			filePaths := make([]string, 0, len(skill.Spec.Content.Files))
			for filePath := range skill.Spec.Content.Files {
				filePaths = append(filePaths, filePath)
			}
			sort.Strings(filePaths)
			for i, filePath := range filePaths {
				fileKey := fmt.Sprintf("skill-%d-file-%d", idx, i)
				cmData[fileKey] = skill.Spec.Content.Files[filePath]
				items = append(items, corev1.KeyToPath{
					Key:  fileKey,
					Path: path.Join(skillName, filePath),
				})
			}
		case ref.ConfigMapRef != nil:
			cm := &corev1.ConfigMap{}
			if err := b.Get(ctx, client.ObjectKey{Name: ref.ConfigMapRef.Name, Namespace: task.Namespace}, cm); err != nil {
				return fmt.Errorf("failed to get skill ConfigMap %q: %w", ref.ConfigMapRef.Name, err)
			}
			content, ok := cm.Data[ref.ConfigMapRef.Key]
			if !ok {
				return fmt.Errorf("key %q not found in skill ConfigMap %q", ref.ConfigMapRef.Key, ref.ConfigMapRef.Name)
			}

			metrics.SkillsLoaded.WithLabelValues(ref.ConfigMapRef.Name, task.Namespace).Inc()

			promptParts = append(promptParts, strings.TrimSpace(content))

			inlineKey := fmt.Sprintf("skill-%d-inline", idx)
			cmData[inlineKey] = content
			items = append(items, corev1.KeyToPath{
				Key:  inlineKey,
				Path: path.Join(ref.ConfigMapRef.Name+"-"+ref.ConfigMapRef.Key, "SKILL.md"),
			})
		default:
			return fmt.Errorf("skill reference must set either name or configMapRef")
		}
	}

	prompt := strings.TrimSpace(strings.Join(promptParts, "\n\n"))
	if prompt == "" {
		return nil
	}
	cmData["system-prompt"] = prompt
	items = append(items, corev1.KeyToPath{Key: "system-prompt", Path: "PROMPT.md"})

	skillCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-skills",
			Namespace: job.Namespace,
			Labels: map[string]string{
				labels.LabelTask:    labels.SelectorValue(task.Name),
				labels.LabelPurpose: skillsVolumeName,
				labels.LabelManaged: scheduledRunLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(task, corev1alpha1.GroupVersion.WithKind("Task")),
			},
		},
		Data: cmData,
	}

	if err := b.Create(ctx, skillCM); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create skill ConfigMap: %w", err)
		}
		existing := &corev1.ConfigMap{}
		if getErr := b.Get(ctx, client.ObjectKey{Name: skillCM.Name, Namespace: skillCM.Namespace}, existing); getErr != nil {
			return fmt.Errorf("failed to get existing skill ConfigMap: %w", getErr)
		}
		if !reflect.DeepEqual(existing.Data, cmData) {
			existing.Data = cmData
			if updateErr := b.Update(ctx, existing); updateErr != nil {
				return fmt.Errorf("failed to update existing skill ConfigMap: %w", updateErr)
			}
		}
	} else {
		logger.Info("Created skill ConfigMap", "configmap", skillCM.Name, skillsVolumeName, len(skillRefs))
	}

	job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{
		Name: skillsVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: skillCM.Name,
				},
				Items: items,
			},
		},
	})
	job.Spec.Template.Spec.Containers[0].VolumeMounts = append(
		job.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      skillsVolumeName,
			MountPath: "/workspace/.skills",
			ReadOnly:  true,
		},
	)

	return nil
}

const maxContainerDeliveredPromptBytes = 110 * 1024

func (b *JobBuilder) validateContainerDeliveredPromptSize(ctx context.Context, task *corev1alpha1.Task, agent *corev1alpha1.Agent, promptOverride ...string) error {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeAI {
		return nil
	}
	prompt := ""
	if task.Spec.AI != nil {
		prompt = task.Spec.AI.Prompt
	}
	if prompt == "" {
		prompt = task.Spec.Prompt
	}
	systemPrompt := ""
	if task.Spec.AI != nil {
		systemPrompt = task.Spec.AI.SystemPrompt
	}
	if len(promptOverride) > 0 {
		systemPrompt = promptOverride[0]
	}
	if systemPrompt == "" && agent != nil && agent.Spec.SystemPrompt != nil {
		systemPrompt = agent.Spec.SystemPrompt.Inline
		if systemPrompt == "" && agent.Spec.SystemPrompt.ConfigMapRef != nil {
			systemPrompt = b.resolveConfigMapValue(ctx, agent.Namespace, agent.Spec.SystemPrompt.ConfigMapRef)
		}
	}
	for name, value := range map[string]string{"prompt": prompt, "system prompt": systemPrompt} {
		if len(value) > maxContainerDeliveredPromptBytes {
			return fmt.Errorf(
				"%s is %d bytes; container-delivered prompts are limited to %d bytes because they are passed as process environment (Linux MAX_ARG_STRLEN). Shorten the %s or supply the content through the workspace instead",
				name, len(value), maxContainerDeliveredPromptBytes, name)
		}
	}
	return nil
}

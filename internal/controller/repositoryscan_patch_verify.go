/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	patchVerifyPhaseBase        = "base"
	patchVerifyPhasePatched     = "patched"
	patchVerifyTimeout          = 30 * time.Minute
	patchVerifyStatusVerify     = "verified"
	patchVerifyStatusFailed     = "failed"
	patchVerifyStatusUnavail    = "unavailable"
	patchVerifyShell            = "/bin/sh"
	patchVerifyArtifactSuffix   = ".controller-verification.json"
	patchVerifyMaxExitCode      = 125
	patchVerifyMaxTaskNameBytes = 63
)

func isRepositoryScanPatchVerifyTask(task *corev1alpha1.Task) bool {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeContainer {
		return false
	}
	if task.Labels[labels.LabelCreatedBy] != repositorySecurityTaskCreator ||
		task.Labels[labels.LabelSecurityStage] != security.StagePatchVerify {
		return false
	}
	owner := metav1.GetControllerOf(task)
	return owner != nil &&
		owner.APIVersion == corev1alpha1.GroupVersion.String() &&
		owner.Kind == repositoryScanResourceKind
}

func validateRepositoryScanPatchVerificationSpecWithCatalog(
	spec *corev1alpha1.RepositoryScanPatchVerificationSpec,
	catalog *security.VerificationProfileCatalog,
) string {
	if spec == nil {
		return ""
	}
	profile := strings.TrimSpace(spec.Profile)
	image := strings.TrimSpace(spec.Image)
	command := strings.TrimSpace(spec.Command)
	if profile != "" {
		if image != "" || command != "" {
			return "controller patch verification policy is invalid: profile is mutually exclusive with image and command"
		}
		if catalog != nil {
			if _, ok := catalog.Lookup(profile); !ok {
				return fmt.Sprintf("controller patch verification policy is invalid: unknown verification profile %q", profile)
			}
		}
		return validateRepositoryScanDependencyResolutionSpec(spec.DependencyResolution)
	}
	if !tools.ValidRepositoryValidationImage(image) {
		return "controller patch verification policy is invalid: image must be a digest-pinned OCI reference"
	}
	if command == "" {
		return "controller patch verification policy is invalid: command is required"
	}
	return validateRepositoryScanDependencyResolutionSpec(spec.DependencyResolution)
}

func resolvePatchVerificationStepFromSpec(
	spec *corev1alpha1.RepositoryScanPatchVerificationSpec,
	catalog *security.VerificationProfileCatalog,
) (patchVerificationStep, string) {
	if spec == nil {
		return patchVerificationStep{}, ""
	}
	if errMsg := validateRepositoryScanPatchVerificationSpecWithCatalog(spec, catalog); errMsg != "" {
		return patchVerificationStep{}, errMsg
	}
	if profileName := strings.TrimSpace(spec.Profile); profileName != "" {
		if catalog == nil {
			return patchVerificationStep{}, fmt.Sprintf("controller patch verification profile %q requires an operator-configured verification profile catalog", profileName)
		}
		profile, ok := catalog.Lookup(profileName)
		if !ok {
			return patchVerificationStep{}, fmt.Sprintf("controller patch verification policy is invalid: unknown verification profile %q", profileName)
		}
		command := profile.Command
		if spec.DependencyResolution != nil &&
			security.NormalizeDependencyEcosystem(spec.DependencyResolution.Ecosystem) == security.DependencyEcosystemGoMod {
			command = security.WithReadonlyGoModules(command)
		}
		return patchVerificationStep{
			backend:               profile.Backend,
			profile:               profile.Name,
			harness:               profile.Harness,
			image:                 profile.Image,
			platform:              profile.Platform,
			command:               security.WithGoTestJSON(command),
			requireFailBeforePass: spec.RequireFailBeforePass,
			timeout:               patchVerifyTimeout,
			dependencyResolution:  spec.DependencyResolution,
		}, ""
	}
	return patchVerificationStep{
		backend:               security.VerificationBackendConfinedK8sJob,
		image:                 strings.TrimSpace(spec.Image),
		command:               security.WithGoTestJSON(strings.TrimSpace(spec.Command)),
		requireFailBeforePass: spec.RequireFailBeforePass,
		timeout:               patchVerifyTimeout,
		dependencyResolution:  spec.DependencyResolution,
	}, ""
}

func patchVerifyTaskExitCodeAndReason(task *corev1alpha1.Task) (*int, string) {
	if task == nil {
		return nil, ""
	}
	if task.Status.ExecutionOutcome != nil {
		var codePtr *int
		if task.Status.ExecutionOutcome.ExitCode != nil {
			code := int(*task.Status.ExecutionOutcome.ExitCode)
			codePtr = &code
		}
		reason := strings.TrimSpace(task.Status.ExecutionOutcome.TerminationReason)
		if codePtr != nil || reason != "" {
			return codePtr, reason
		}
	}
	if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		zero := 0
		return &zero, "Completed"
	}
	msg := strings.TrimSpace(task.Status.Message)
	if strings.Contains(msg, "OOMKilled") {
		killed := 137
		return &killed, "OOMKilled"
	}
	const prefix = "job failed: container exited with code "
	if !strings.HasPrefix(msg, prefix) {
		return nil, ""
	}
	rest := strings.TrimPrefix(msg, prefix)
	codeText, tail, _ := strings.Cut(rest, " ")
	code, err := strconv.Atoi(codeText)
	if err != nil {
		return nil, ""
	}
	reason := ""
	if _, rawReason, ok := strings.Cut(tail, "reason="); ok {
		rawReason = strings.TrimSuffix(strings.TrimSpace(rawReason), ")")
		reason, _, _ = strings.Cut(rawReason, ")")
		reason, _, _ = strings.Cut(reason, " ")
	}
	return &code, strings.TrimSpace(reason)
}

func (r *RepositoryScanReconciler) verificationTaskOutput(ctx context.Context, task *corev1alpha1.Task) (string, error) {
	if r.ResultStore == nil || task == nil || task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return "", nil
	}
	raw, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read verification task %s result: %w", task.Name, err)
	}
	return string(raw), nil
}

func (r *RepositoryScanReconciler) assessPatchVerifyTaskPhase(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	phase string,
	commitSHA string,
	plan patchVerificationStep,
) (*security.VerificationPhaseEvidence, security.VerificationExitAssessment, error) {
	exitCode, termReason := patchVerifyTaskExitCodeAndReason(task)
	if task != nil && task.Status.Phase == corev1alpha1.TaskPhaseFailed && !pocTaskMessageHasDisallowedFailureReason(task) {
		if podCode, executed, err := r.pocTaskWorkerPodExitCode(ctx, task); err != nil {
			return nil, security.VerificationExitAssessment{}, err
		} else if executed {
			code := podCode
			exitCode = &code
		}
	}
	stdout, err := r.verificationTaskOutput(ctx, task)
	if err != nil {
		return nil, security.VerificationExitAssessment{}, err
	}
	classificationHarness := strings.TrimSpace(plan.harness)
	if strings.EqualFold(classificationHarness, security.PoCHarnessShell) {
		classificationHarness = ""
	}
	assessment := security.ClassifyVerificationExit(security.VerificationExitInput{
		Harness:           classificationHarness,
		Command:           plan.command,
		Succeeded:         task != nil && task.Status.Phase == corev1alpha1.TaskPhaseSucceeded,
		Cancelled:         task != nil && task.Status.Phase == corev1alpha1.TaskPhaseCancelled,
		ExitCode:          exitCode,
		TerminationReason: termReason,
		TaskMessage:       taskStatusMessage(task),
		Stdout:            stdout,
		RequireTestPass:   phase == patchVerifyPhasePatched && plan.requireFailBeforePass,
	})
	subPath := ""
	if scan != nil {
		subPath = strings.TrimSpace(scan.Spec.SubPath)
	}
	if task != nil {
		if ws := effectiveWorkspace(task); ws != nil {
			subPath = strings.TrimSpace(ws.SubPath)
		}
	}
	backend := plan.backend
	if backend == "" {
		backend = security.VerificationBackendConfinedK8sJob
	}
	platform := strings.TrimSpace(plan.platform)
	evidence := &security.VerificationPhaseEvidence{
		Phase:               phase,
		TaskName:            taskObjectName(task),
		CommitSHA:           strings.TrimSpace(commitSHA),
		SubPath:             subPath,
		Backend:             backend,
		Profile:             strings.TrimSpace(plan.profile),
		Image:               strings.TrimSpace(plan.image),
		DependencyDigest:    strings.TrimSpace(plan.dependencyDigest),
		Platform:            platform,
		TestIdentity:        assessment.TestIdentity,
		Command:             strings.TrimSpace(plan.command),
		ExitCode:            exitCode,
		TerminationReason:   termReason,
		Classification:      assessment.Classification,
		TestsExecuted:       assessment.TestsExecuted,
		TestsFailed:         assessment.TestsFailed,
		ValidAssertionProof: assessment.ValidAssertionProof,
		Message:             assessment.Message,
	}
	return evidence, assessment, nil
}

func taskStatusMessage(task *corev1alpha1.Task) string {
	if task == nil {
		return ""
	}
	return strings.TrimSpace(task.Status.Message)
}

func taskObjectName(task *corev1alpha1.Task) string {
	if task == nil {
		return ""
	}
	return task.Name
}

func patchVerifyBaseCommandExitedNonZero(task *corev1alpha1.Task) bool {
	return patchVerifyBaseCommandExitedNonZeroWithOutput(task, "", "")
}

func patchVerifyBaseCommandExitedNonZeroWithOutput(task *corev1alpha1.Task, harness, stdout string) bool {
	if task == nil || task.Status.Phase != corev1alpha1.TaskPhaseFailed {
		return false
	}
	exitCode, termReason := patchVerifyTaskExitCodeAndReason(task)
	assessment := security.ClassifyVerificationExit(security.VerificationExitInput{
		Harness:           harness,
		Command:           strings.Join(task.Spec.Args, " "),
		Succeeded:         false,
		Cancelled:         false,
		ExitCode:          exitCode,
		TerminationReason: termReason,
		TaskMessage:       task.Status.Message,
		Stdout:            stdout,
	})
	return assessment.ValidAssertionProof
}

func patchVerifyStatusForClassification(classification string) string {
	switch classification {
	case security.VerificationFailureClassMissingDeps,
		security.VerificationFailureClassTimeout,
		security.VerificationFailureClassOOMKilled,
		security.VerificationFailureClassZeroTests,
		security.VerificationFailureClassSetupFailed,
		security.VerificationFailureClassInfraFailed,
		security.VerificationFailureClassUnavailable:
		return patchVerifyStatusUnavail
	default:
		return patchVerifyStatusFailed
	}
}

func patchVerifyTaskName(scanName, findingID, patchTaskName, phase, commitSHA, image, command string, timeout time.Duration) string {
	return patchVerifyTaskNameWithPlatform(scanName, findingID, patchTaskName, phase, commitSHA, image, command, "", timeout)
}

func patchVerifyTaskNameWithPlatform(scanName, findingID, patchTaskName, phase, commitSHA, image, command, platform string, timeout time.Duration) string {
	return patchVerifyTaskNameWithBindings(scanName, findingID, patchTaskName, phase, commitSHA, image, command, platform, "", "", "", "", timeout)
}

func patchVerifyTaskNameWithBindings(scanName, findingID, patchTaskName, phase, commitSHA, image, command, platform, backend, depClaim, depEcosystem, depDigest string, timeout time.Duration) string {
	if timeout <= 0 {
		timeout = patchVerifyTimeout
	}
	parts := []string{
		scanName,
		findingID,
		patchTaskName,
		phase,
		strings.TrimSpace(commitSHA),
		strings.TrimSpace(image),
		strings.TrimSpace(command),
		timeout.String(),
	}
	if trimmedPlatform := strings.ToLower(strings.TrimSpace(platform)); trimmedPlatform != "" {
		parts = append(parts, trimmedPlatform)
	}
	if trimmedBackend := strings.ToLower(strings.TrimSpace(backend)); trimmedBackend != "" && trimmedBackend != security.VerificationBackendConfinedK8sJob {
		parts = append(parts, trimmedBackend)
	}
	if strings.TrimSpace(depDigest) != "" || strings.TrimSpace(depClaim) != "" || strings.TrimSpace(depEcosystem) != "" {
		parts = append(parts,
			strings.TrimSpace(depClaim),
			security.NormalizeDependencyEcosystem(depEcosystem),
			strings.TrimSpace(depDigest),
		)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	suffix := hex.EncodeToString(sum[:8])
	prefix := strings.ToLower(strings.TrimSpace(scanName)) + "-pv-" + phase + "-"
	maxPrefix := patchVerifyMaxTaskNameBytes - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if !strings.HasSuffix(prefix, "-") && len(prefix) < maxPrefix {
			prefix += "-"
		}
	}
	return prefix + suffix
}

func controllerVerificationArtifactName(summaryArtifact string) string {
	summaryArtifact = strings.TrimSpace(summaryArtifact)
	if summaryArtifact == "" {
		return ""
	}
	return strings.TrimSuffix(summaryArtifact, ".json") + patchVerifyArtifactSuffix
}

type patchVerificationStep struct {
	backend               string
	profile               string
	harness               string
	image                 string
	dependencyDigest      string
	platform              string
	command               string
	controlCommand        string
	requireFailBeforePass bool
	fromPoC               bool
	expectedBaseExitCode  int
	timeout               time.Duration
	dependencyResolution  *corev1alpha1.RepositoryScanDependencyResolutionSpec
}

func effectivePatchVerificationPlans(scan *corev1alpha1.RepositoryScan, finding *store.Finding) ([]patchVerificationStep, string) {
	return effectivePatchVerificationPlansWithCatalog(scan, finding, nil)
}

func effectivePatchVerificationPlansWithCatalog(
	scan *corev1alpha1.RepositoryScan,
	finding *store.Finding,
	catalog *security.VerificationProfileCatalog,
) ([]patchVerificationStep, string) {
	var plans []patchVerificationStep
	if scan != nil && scan.Spec.PatchVerification != nil {
		step, errMsg := resolvePatchVerificationStepFromSpec(scan.Spec.PatchVerification, catalog)
		if errMsg != "" {
			return nil, errMsg
		}
		plans = append(plans, step)
	}
	if pocHarness, pocCmd, controlCmd, expectedExitCode, pocProblem, ok := validatedFindingPoCCommandWithCatalog(scan, finding, catalog); pocProblem != "" {
		return nil, pocProblem
	} else if ok {
		img := effectivePoCVerificationImage(scan)
		if !tools.ValidRepositoryValidationImage(img) {
			return nil, "controller PoC patch verification requires a digest-pinned image in spec.pocExecution.image or explicit spec.patchVerification.image"
		}
		pocTimeout := effectivePoCVerificationTimeout(nil)
		if scan != nil && scan.Spec.PoCExecution != nil {
			pocTimeout = effectivePoCVerificationTimeout(scan.Spec.PoCExecution)
		}
		duplicate := false
		for i := range plans {
			if plans[i].image == img && plans[i].command == pocCmd {
				if plans[i].harness == "" {
					plans[i].harness = pocHarness
				}
				plans[i].requireFailBeforePass = true
				plans[i].fromPoC = true
				plans[i].controlCommand = controlCmd
				plans[i].expectedBaseExitCode = expectedExitCode
				plans[i].timeout = pocTimeout
				duplicate = true
				break
			}
		}
		if !duplicate {
			var depResolution *corev1alpha1.RepositoryScanDependencyResolutionSpec
			var pocPlatform, pocBackend string
			if scan != nil && scan.Spec.PatchVerification != nil {
				if scan.Spec.PatchVerification.DependencyResolution != nil {
					depResolution = scan.Spec.PatchVerification.DependencyResolution.DeepCopy()
				}
				if profileName := strings.TrimSpace(scan.Spec.PatchVerification.Profile); profileName != "" && catalog != nil {
					if profile, ok := catalog.Lookup(profileName); ok && strings.TrimSpace(profile.Image) == img {
						pocPlatform = profile.Platform
						pocBackend = profile.Backend
					}
				}
			}
			plans = append(plans, patchVerificationStep{
				backend:               pocBackend,
				harness:               pocHarness,
				image:                 img,
				platform:              pocPlatform,
				command:               pocCmd,
				controlCommand:        controlCmd,
				requireFailBeforePass: true,
				fromPoC:               true,
				expectedBaseExitCode:  expectedExitCode,
				timeout:               pocTimeout,
				dependencyResolution:  depResolution,
			})
		}
	}
	return plans, ""
}

func (r *RepositoryScanReconciler) evaluateControllerPatchVerification(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	finding *store.Finding,
	publication securityPatchPublicationReceipt,
	verified patchVerificationResult,
) (bool, string, error) {
	plans, problem := effectivePatchVerificationPlansWithCatalog(scan, finding, r.VerificationProfileCatalog)
	if problem != "" {
		return false, problem, nil
	}
	if len(plans) == 0 {
		return false, "", nil
	}
	patchedCommit := ""
	baseCommit := ""
	if publication.publication != nil {
		patchedCommit = strings.TrimSpace(publication.publication.ExpectedCommitSHA)
		baseCommit = strings.TrimSpace(publication.publication.SourceBaselineSHA)
	}
	if patchedCommit == "" || store.ValidateGitObjectID("patched commit", patchedCommit) != nil {
		return false, "controller patch verification requires a valid published commit SHA", nil
	}
	var results []*security.PatchControllerVerification
	for _, plan := range plans {
		pending, stepVerification, stepProblem, err := r.evaluatePatchVerificationStep(ctx, scan, patchTask, finding, baseCommit, patchedCommit, plan)
		if err != nil {
			return false, "", err
		}
		if pending {
			return true, "", nil
		}
		if stepProblem != "" {
			if stepVerification != nil {
				if persistErr := r.persistControllerVerificationArtifact(ctx, patchTask, verified.summaryArtifact, stepVerification); persistErr != nil {
					return false, "", persistErr
				}
			}
			return false, stepProblem, nil
		}
		if stepVerification != nil {
			results = append(results, stepVerification)
		}
	}
	if len(results) > 0 {
		aggregate := aggregatePatchControllerVerifications(results)
		if err := r.persistControllerVerificationArtifact(ctx, patchTask, verified.summaryArtifact, aggregate); err != nil {
			return false, "", err
		}
	}
	return false, "", nil
}

func aggregatePatchControllerVerifications(results []*security.PatchControllerVerification) *security.PatchControllerVerification {
	if len(results) == 1 {
		return results[0]
	}
	steps := make([]security.PatchControllerVerification, 0, len(results))
	requireFailBeforePass := false
	for _, item := range results {
		if item == nil {
			continue
		}
		steps = append(steps, *item)
		if item.RequireFailBeforePass {
			requireFailBeforePass = true
		}
	}
	last := results[len(results)-1]
	return &security.PatchControllerVerification{
		Status:                patchVerifyStatusVerify,
		RequireFailBeforePass: requireFailBeforePass,
		BaseCommit:            last.BaseCommit,
		PatchedCommit:         last.PatchedCommit,
		Steps:                 steps,
	}
}

func newPatchControllerVerificationRecord(
	scan *corev1alpha1.RepositoryScan,
	plan patchVerificationStep,
	status string,
	baseCommit string,
	patchedCommit string,
) *security.PatchControllerVerification {
	subPath := ""
	if scan != nil {
		subPath = strings.TrimSpace(scan.Spec.SubPath)
	}
	backend := plan.backend
	if backend == "" {
		backend = security.VerificationBackendConfinedK8sJob
	}
	platform := strings.TrimSpace(plan.platform)
	return &security.PatchControllerVerification{
		Status:                status,
		Backend:               backend,
		Profile:               strings.TrimSpace(plan.profile),
		Image:                 strings.TrimSpace(plan.image),
		SubPath:               subPath,
		DependencyDigest:      strings.TrimSpace(plan.dependencyDigest),
		Platform:              platform,
		Command:               plan.command,
		RequireFailBeforePass: plan.requireFailBeforePass,
		BaseCommit:            baseCommit,
		PatchedCommit:         patchedCommit,
	}
}

func (r *RepositoryScanReconciler) evaluatePatchVerificationStep(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	finding *store.Finding,
	baseCommit string,
	patchedCommit string,
	plan patchVerificationStep,
) (bool, *security.PatchControllerVerification, string, error) {
	if plan.requireFailBeforePass && (baseCommit == "" || store.ValidateGitObjectID("base commit", baseCommit) != nil) {
		return false, nil, "controller fail->pass verification requires a valid publication source baseline SHA", nil
	}

	var baseTask *corev1alpha1.Task
	var basePassed *bool
	var baseEvidence *security.VerificationPhaseEvidence
	var controlEvidence *security.VerificationPhaseEvidence
	if plan.requireFailBeforePass {
		basePlan := plan
		if plan.dependencyResolution != nil {
			depPending, depDigest, depProblem, depErr := r.ensureDependencyBundleResolved(ctx, scan, plan.dependencyResolution, patchVerifyPhaseBase, baseCommit, false, patchTask.CreationTimestamp.Time)
			if depErr != nil {
				return false, nil, "", depErr
			}
			if depProblem != "" {
				failedVerification := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusUnavail, baseCommit, patchedCommit)
				failedVerification.DependencyDigest = depDigest
				return false, failedVerification, depProblem, nil
			}
			if depPending {
				return true, nil, "", nil
			}
			basePlan.dependencyDigest = depDigest
		}
		pending, baseResult, problem, err := r.evaluatePatchVerificationBasePhase(ctx, scan, patchTask, finding, baseCommit, patchedCommit, basePlan)
		if err != nil || pending || problem != "" {
			return pending, baseResult.verification, problem, err
		}
		baseTask = baseResult.baseTask
		basePassed = baseResult.basePassed
		baseEvidence = baseResult.baseEvidence
		controlEvidence = baseResult.controlEvidence
	}

	patchedPlan := plan
	if plan.dependencyResolution != nil {
		depPending, depDigest, depProblem, depErr := r.ensureDependencyBundleResolved(ctx, scan, plan.dependencyResolution, patchVerifyPhasePatched, patchedCommit, true, patchTask.CreationTimestamp.Time)
		if depErr != nil {
			return false, nil, "", depErr
		}
		if depProblem != "" {
			failedVerification := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusUnavail, baseCommit, patchedCommit)
			failedVerification.DependencyDigest = depDigest
			failedVerification.BaseTaskName = taskObjectName(baseTask)
			failedVerification.BasePassed = basePassed
			failedVerification.BaseEvidence = baseEvidence
			failedVerification.ControlEvidence = controlEvidence
			return false, failedVerification, depProblem, nil
		}
		if depPending {
			return true, nil, "", nil
		}
		patchedPlan.dependencyDigest = depDigest
		plan.dependencyDigest = depDigest
	}
	patchedTask, problem, err := r.ensurePatchVerifyTaskWithPlan(ctx, scan, patchTask, finding, patchVerifyPhasePatched, patchedCommit, patchedPlan.command, patchedPlan, true)
	if err != nil {
		return false, nil, "", err
	}
	if problem != "" {
		return false, nil, problem, nil
	}
	if !patchedTask.Status.Phase.IsTerminal() {
		return true, nil, "", nil
	}
	patchedEvidence, patchedAssessment, err := r.assessPatchVerifyTaskPhase(ctx, scan, patchedTask, patchVerifyPhasePatched, patchedCommit, patchedPlan)
	if err != nil {
		return false, nil, "", err
	}
	if patchedTask.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		cancelled := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusFailed, baseCommit, patchedCommit)
		cancelled.PatchedTaskName = patchedTask.Name
		cancelled.BasePassed = basePassed
		cancelled.BaseEvidence = baseEvidence
		cancelled.PatchedEvidence = patchedEvidence
		cancelled.ControlEvidence = controlEvidence
		if baseTask != nil {
			cancelled.BaseTaskName = baseTask.Name
		}
		return false, cancelled, "controller patched verification task was cancelled", nil
	}
	patchedPassed := patchedTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded &&
		patchedAssessment.Classification == security.VerificationFailureClassPassed
	verification := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusVerify, baseCommit, patchedCommit)
	verification.PatchedTaskName = patchedTask.Name
	verification.BasePassed = basePassed
	verification.PatchedPassed = &patchedPassed
	verification.BaseEvidence = baseEvidence
	verification.PatchedEvidence = patchedEvidence
	verification.ControlEvidence = controlEvidence
	if patchedEvidence != nil && patchedEvidence.TestIdentity != "" {
		verification.TestIdentity = patchedEvidence.TestIdentity
	} else if baseEvidence != nil && baseEvidence.TestIdentity != "" {
		verification.TestIdentity = baseEvidence.TestIdentity
	}
	if baseTask != nil {
		verification.BaseTaskName = baseTask.Name
	}
	if !patchedPassed {
		verification.Status = patchVerifyStatusForClassification(patchedAssessment.Classification)
		return false, verification, fmt.Sprintf("controller patch verification failed on patched commit (%s): %s", patchedAssessment.Classification, patchedAssessment.Message), nil
	}
	problem, err = r.verifyPatchedPoCExecution(ctx, patchedTask, plan, verification)
	return false, verification, problem, err
}

type patchVerifyBasePhaseResult struct {
	baseTask        *corev1alpha1.Task
	basePassed      *bool
	baseEvidence    *security.VerificationPhaseEvidence
	controlEvidence *security.VerificationPhaseEvidence
	verification    *security.PatchControllerVerification
}

func (r *RepositoryScanReconciler) evaluatePatchVerificationBasePhase(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	finding *store.Finding,
	baseCommit string,
	patchedCommit string,
	plan patchVerificationStep,
) (bool, patchVerifyBasePhaseResult, string, error) {
	baseTask, problem, err := r.ensurePatchVerifyTaskWithPlan(ctx, scan, patchTask, finding, patchVerifyPhaseBase, baseCommit, plan.command, plan, false)
	if err != nil {
		return false, patchVerifyBasePhaseResult{}, "", err
	}
	if problem != "" {
		return false, patchVerifyBasePhaseResult{}, problem, nil
	}
	if !baseTask.Status.Phase.IsTerminal() {
		return true, patchVerifyBasePhaseResult{}, "", nil
	}
	baseEvidence, baseAssessment, err := r.assessPatchVerifyTaskPhase(ctx, scan, baseTask, patchVerifyPhaseBase, baseCommit, plan)
	if err != nil {
		return false, patchVerifyBasePhaseResult{}, "", err
	}
	if baseTask.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		cancelled := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusFailed, baseCommit, patchedCommit)
		cancelled.BaseTaskName = baseTask.Name
		cancelled.BaseEvidence = baseEvidence
		return false, patchVerifyBasePhaseResult{verification: cancelled}, "controller base verification task was cancelled", nil
	}
	if baseTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		passed := baseAssessment.Classification == security.VerificationFailureClassPassed
		basePassed := &passed
		failedVerification := newPatchControllerVerificationRecord(scan, plan, patchVerifyStatusForClassification(baseAssessment.Classification), baseCommit, patchedCommit)
		failedVerification.BaseTaskName = baseTask.Name
		failedVerification.BasePassed = basePassed
		failedVerification.BaseEvidence = baseEvidence
		failedVerification.TestIdentity = baseEvidence.TestIdentity
		if baseAssessment.Classification == security.VerificationFailureClassZeroTests {
			return false, patchVerifyBasePhaseResult{verification: failedVerification}, "controller fail->pass verification rejected: base task executed zero tests (test absent on base is not fail->pass)", nil
		}
		if !passed {
			return false, patchVerifyBasePhaseResult{verification: failedVerification}, fmt.Sprintf("controller fail->pass verification rejected (%s): wrapper exited successfully despite failed verification (%s)", baseAssessment.Classification, baseAssessment.Message), nil
		}
		return false, patchVerifyBasePhaseResult{verification: failedVerification}, "controller fail->pass verification rejected: command already passed on unpatched base commit", nil
	}
	passed := false
	basePassed := &passed
	baseTriggered, execErr := r.basePhaseTriggeredAssertion(ctx, baseTask, plan, baseAssessment)
	if execErr != nil {
		return false, patchVerifyBasePhaseResult{}, "", execErr
	}
	if !baseTriggered {
		status := patchVerifyStatusForClassification(baseAssessment.Classification)
		failedVerification := newPatchControllerVerificationRecord(scan, plan, status, baseCommit, patchedCommit)
		failedVerification.BaseTaskName = baseTask.Name
		failedVerification.BasePassed = basePassed
		failedVerification.BaseEvidence = baseEvidence
		failedVerification.TestIdentity = baseEvidence.TestIdentity
		if plan.expectedBaseExitCode > 0 {
			return false, patchVerifyBasePhaseResult{verification: failedVerification}, fmt.Sprintf("controller fail->pass verification rejected (%s): base task did not exit with expected PoC exit code %d", baseAssessment.Classification, plan.expectedBaseExitCode), nil
		}
		return false, patchVerifyBasePhaseResult{verification: failedVerification}, fmt.Sprintf("controller fail->pass verification rejected (%s): %s", baseAssessment.Classification, baseAssessment.Message), nil
	}
	var controlEvidence *security.VerificationPhaseEvidence
	if strings.TrimSpace(plan.controlCommand) != "" {
		controlTask, controlProblem, controlErr := r.ensurePatchVerifyTaskWithPlan(ctx, scan, patchTask, finding, pocVerifyPhaseControl, baseCommit, plan.controlCommand, plan, false)
		if controlErr != nil {
			return false, patchVerifyBasePhaseResult{}, "", controlErr
		}
		if controlProblem != "" {
			return false, patchVerifyBasePhaseResult{}, controlProblem, nil
		}
		if !controlTask.Status.Phase.IsTerminal() {
			return true, patchVerifyBasePhaseResult{}, "", nil
		}
		controlPlan := plan
		controlPlan.command = plan.controlCommand
		var controlAssessment security.VerificationExitAssessment
		controlEvidence, controlAssessment, controlErr = r.assessPatchVerifyTaskPhase(ctx, scan, controlTask, pocVerifyPhaseControl, baseCommit, controlPlan)
		if controlErr != nil {
			return false, patchVerifyBasePhaseResult{}, "", controlErr
		}
		if controlTask.Status.Phase != corev1alpha1.TaskPhaseSucceeded || controlAssessment.Classification != security.VerificationFailureClassPassed {
			status := patchVerifyStatusForClassification(controlAssessment.Classification)
			failedVerification := newPatchControllerVerificationRecord(scan, plan, status, baseCommit, patchedCommit)
			failedVerification.BaseTaskName = baseTask.Name
			failedVerification.BasePassed = basePassed
			failedVerification.BaseEvidence = baseEvidence
			failedVerification.ControlEvidence = controlEvidence
			return false, patchVerifyBasePhaseResult{verification: failedVerification}, fmt.Sprintf("controller fail->pass verification rejected (%s): PoC benign control command failed on publication baseline", controlAssessment.Classification), nil
		}
	}
	return false, patchVerifyBasePhaseResult{
		baseTask:        baseTask,
		basePassed:      basePassed,
		baseEvidence:    baseEvidence,
		controlEvidence: controlEvidence,
	}, "", nil
}

func (r *RepositoryScanReconciler) basePhaseTriggeredAssertion(
	ctx context.Context,
	baseTask *corev1alpha1.Task,
	plan patchVerificationStep,
	baseAssessment security.VerificationExitAssessment,
) (bool, error) {
	if !plan.fromPoC && plan.expectedBaseExitCode <= 0 {
		return baseAssessment.ValidAssertionProof, nil
	}
	if baseTask.Status.Phase != corev1alpha1.TaskPhaseFailed || pocTaskMessageHasDisallowedFailureReason(baseTask) {
		return false, nil
	}
	exitCode, executed, execErr := r.pocTaskWorkerPodExitCode(ctx, baseTask)
	if execErr != nil {
		return false, execErr
	}
	return executed && pocAssertionProven(baseAssessment, plan.harness, plan.command) &&
		pocExitCodeMatches(exitCode, plan.harness, plan.expectedBaseExitCode), nil
}

func pocAssertionProven(assessment security.VerificationExitAssessment, harness, command string) bool {
	if assessment.ValidAssertionProof {
		return true
	}
	normalized := strings.ToLower(strings.TrimSpace(harness))
	if normalized != "" && normalized != security.PoCHarnessShell {
		return false
	}
	inferred := security.InferVerificationHarnessFromCommand(command)
	switch assessment.Classification {
	case security.VerificationFailureClassAssertionFailed:
		return normalized == security.PoCHarnessShell || inferred != security.PoCHarnessCargoTest
	case security.VerificationFailureClassUnknownNonZero:
		return inferred == ""
	default:
		return false
	}
}

func (r *RepositoryScanReconciler) verifyPatchedPoCExecution(
	ctx context.Context,
	patchedTask *corev1alpha1.Task,
	plan patchVerificationStep,
	verification *security.PatchControllerVerification,
) (string, error) {
	if !plan.fromPoC && plan.expectedBaseExitCode <= 0 {
		return "", nil
	}
	executed, execErr := r.pocTaskWorkerPodExecutedWithExitCode(ctx, patchedTask, 0)
	if execErr != nil {
		return "", execErr
	}
	if !executed {
		passed := false
		verification.Status = patchVerifyStatusFailed
		verification.PatchedPassed = &passed
		return "controller patch verification failed: patched task pod did not prove exit code 0 against desired spec", nil
	}
	return "", nil
}

func buildDesiredPatchVerifyTask(
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	finding *store.Finding,
	phase string,
	commitSHA string,
	image string,
	command string,
	timeoutDuration time.Duration,
	useTargetRepo bool,
) *corev1alpha1.Task {
	if timeoutDuration <= 0 {
		timeoutDuration = patchVerifyTimeout
	}
	taskName := patchVerifyTaskName(scan.Name, finding.ID, patchTask.Name, phase, commitSHA, image, command, timeoutDuration)
	workspace := repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, commitSHA)
	if useTargetRepo {
		if strings.TrimSpace(scan.Spec.ForkRepo) != "" {
			workspace.GitRepo = security.CanonicalRepositoryCloneURL(scan.Spec.ForkRepo)
			workspace.Branch = ""
		}
		if scan.Spec.PublicationReadCredentialRef != nil {
			workspace.ReadCredentialRef = workspaceCredentialReference(scan.Spec.PublicationReadCredentialRef)
		}
	}
	timeout := metav1.Duration{Duration: timeoutDuration}
	priority := int32(740)
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           scheduledRunLabelValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    patchVerifyScanRunID(patchTask, finding),
				labels.LabelSecurityMode:      phase,
				labels.LabelSecurityStage:     security.StagePatchVerify,
				labels.LabelSecurityFindingID: finding.ID,
			},
			Annotations: map[string]string{
				labels.AnnotationWorkspaceInitContainer: scheduledRunLabelValue,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(scan, corev1alpha1.GroupVersion.WithKind(repositoryScanResourceKind))},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeContainer,
			Image:     strings.TrimSpace(image),
			Command:   []string{patchVerifyShell, "-c"},
			Args:      []string{strings.TrimSpace(command)},
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: workspace,
		},
	}
}

func patchVerifyScanRunID(patchTask *corev1alpha1.Task, finding *store.Finding) string {
	if runID := strings.TrimSpace(patchTask.Labels[labels.LabelSecurityScanID]); runID != "" {
		return runID
	}
	return finding.ScanRunID
}

func patchVerifyTaskMatchesDesired(scan *corev1alpha1.RepositoryScan, existing, desired *corev1alpha1.Task) bool {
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
		labels.AnnotationVerificationBackend,
	} {
		if existing.Annotations[key] != desired.Annotations[key] {
			return false
		}
	}
	have := taskSpecWithServerDefaults(existing.Spec)
	want := taskSpecWithServerDefaults(desired.Spec)
	return reflect.DeepEqual(have, want)
}

func (r *RepositoryScanReconciler) ensurePatchVerifyTaskWithPlan(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	patchTask *corev1alpha1.Task,
	finding *store.Finding,
	phase string,
	commitSHA string,
	command string,
	plan patchVerificationStep,
	useTargetRepo bool,
) (*corev1alpha1.Task, string, error) {
	desired := buildDesiredPatchVerifyTask(scan, patchTask, finding, phase, commitSHA, plan.image, command, plan.timeout, useTargetRepo)
	depClaim, depEco := "", ""
	if plan.dependencyResolution != nil {
		depClaim = plan.dependencyResolution.BundleClaimName
		depEco = plan.dependencyResolution.Ecosystem
	}
	if strings.TrimSpace(plan.platform) != "" ||
		strings.TrimSpace(plan.dependencyDigest) != "" ||
		(strings.TrimSpace(plan.backend) != "" && strings.TrimSpace(plan.backend) != security.VerificationBackendConfinedK8sJob) {
		desired.Name = patchVerifyTaskNameWithBindings(scan.Name, finding.ID, patchTask.Name, phase, commitSHA, plan.image, command, plan.platform, plan.backend, depClaim, depEco, plan.dependencyDigest, plan.timeout)
	}
	applyVerificationPlatformExecution(desired, plan.platform)
	applyVerificationBackendAnnotation(desired, plan.backend)
	applyDependencyBundleAnnotations(desired, plan.dependencyResolution, plan.dependencyDigest)
	return r.reconcileDesiredPatchVerifyTask(ctx, scan, desired)
}

func (r *RepositoryScanReconciler) reconcileDesiredPatchVerifyTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	desired *corev1alpha1.Task,
) (*corev1alpha1.Task, string, error) {
	existing := &corev1alpha1.Task{}
	err := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: desired.Name}, existing)
	if err == nil {
		if !patchVerifyTaskMatchesDesired(scan, existing, desired) {
			return nil, fmt.Sprintf("controller patch verification task %s does not match expected owner or spec", desired.Name), nil
		}
		return existing, "", nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, "", err
	}
	if err := r.Create(ctx, desired); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if getErr := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: desired.Name}, existing); getErr == nil {
				if !patchVerifyTaskMatchesDesired(scan, existing, desired) {
					return nil, fmt.Sprintf("controller patch verification task %s does not match expected owner or spec", desired.Name), nil
				}
				return existing, "", nil
			}
		}
		return nil, "", err
	}
	return desired, "", nil
}

func (r *RepositoryScanReconciler) persistControllerVerificationArtifact(
	ctx context.Context,
	patchTask *corev1alpha1.Task,
	summaryArtifact string,
	verification *security.PatchControllerVerification,
) error {
	if verification == nil {
		return nil
	}
	artifactName := controllerVerificationArtifactName(summaryArtifact)
	if r.ArtifactStore != nil && artifactName != "" {
		owner := store.ArtifactOwner{
			Namespace: patchTask.Namespace,
			TaskName:  patchTask.Name,
			TaskUID:   string(patchTask.UID),
		}
		data, err := json.Marshal(verification)
		if err != nil {
			return err
		}
		if err := r.ArtifactStore.SaveArtifact(ctx, store.SaveArtifactRequest{
			Owner:       owner,
			Filename:    artifactName,
			ContentType: artifactContentTypeJSON,
			Data:        data,
		}); err != nil {
			return err
		}
	}
	switch verification.Status {
	case patchVerifyStatusVerify:
		metrics.RecordSecurityPatchVerification("controller_verified", "ok")
	case patchVerifyStatusUnavail:
		metrics.RecordSecurityPatchVerification("controller_unavailable", "verification_unavailable")
	case patchVerifyStatusFailed:
		metrics.RecordSecurityPatchVerification("controller_failed", "verification_failed")
	}
	return nil
}

func (r *RepositoryScanReconciler) loadControllerVerificationArtifact(
	ctx context.Context,
	patchTask *corev1alpha1.Task,
	summaryArtifact string,
) *security.PatchControllerVerification {
	artifactName := controllerVerificationArtifactName(summaryArtifact)
	if r.ArtifactStore == nil || artifactName == "" {
		return nil
	}
	owner := store.ArtifactOwner{
		Namespace: patchTask.Namespace,
		TaskName:  patchTask.Name,
		TaskUID:   string(patchTask.UID),
	}
	data, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: owner, Filename: artifactName})
	if err != nil {
		return nil
	}
	var verification security.PatchControllerVerification
	if err := json.Unmarshal(data, &verification); err != nil {
		return nil
	}
	return &verification
}

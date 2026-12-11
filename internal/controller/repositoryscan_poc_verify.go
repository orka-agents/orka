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
	"fmt"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	pocVerifyPhasePoC        = "poc"
	pocVerifyPhaseControl    = "control"
	pocVerifyDefaultTimeout  = 5 * time.Minute
	pocVerifyMaxTimeout      = 30 * time.Minute
	pocVerifyStatusVerified  = "poc_verified"
	pocVerifyStatusFailed    = "poc_failed"
	pocVerifyStatusSkipped   = "poc_skipped"
	pocVerifyMaxTaskNameSize = 63
)

func repositoryScanValidationExecution(scan *corev1alpha1.RepositoryScan) *corev1alpha1.ExecutionSpec {
	if scan == nil || scan.Spec.PoCExecution == nil || scan.Spec.PoCExecution.SandboxWorkspaceClassRef == nil {
		return nil
	}
	return &corev1alpha1.ExecutionSpec{
		Workspace: &corev1alpha1.ExecutionWorkspaceSpec{
			ClassRef: &corev1alpha1.WorkspaceClassReference{
				Name: strings.TrimSpace(scan.Spec.PoCExecution.SandboxWorkspaceClassRef.Name),
			},
		},
	}
}

func validatedFindingPoCCommand(scan *corev1alpha1.RepositoryScan, finding *store.Finding) (harness, command, controlCommand string, expectedExitCode int, problem string, ok bool) {
	return validatedFindingPoCCommandWithCatalog(scan, finding, nil)
}

func validatedFindingPoCCommandWithCatalog(scan *corev1alpha1.RepositoryScan, finding *store.Finding, catalog *security.VerificationProfileCatalog) (harness, command, controlCommand string, expectedExitCode int, problem string, ok bool) {
	if finding == nil || strings.TrimSpace(finding.ValidationJSON) == "" {
		return "", "", "", 0, "", false
	}
	var artifact security.ValidationArtifact
	if err := json.Unmarshal([]byte(finding.ValidationJSON), &artifact); err != nil {
		return "", "", "", 0, "", false
	}
	if artifact.PoC == nil {
		return "", "", "", 0, "", false
	}
	if artifact.PoCVerification == nil {
		if scan != nil && scan.Spec.PoCExecution != nil {
			return "", "", "", 0, "finding PoC has not been controller-verified under spec.pocExecution; re-validate finding before patching", false
		}
		return "", "", "", 0, "", false
	}
	if status := strings.TrimSpace(artifact.PoCVerification.Status); status != pocVerifyStatusVerified {
		if scan != nil && scan.Spec.PoCExecution != nil {
			return "", "", "", 0, fmt.Sprintf("finding PoC verification status is %q (requires %q under spec.pocExecution); re-validate finding before patching", status, pocVerifyStatusVerified), false
		}
		return "", "", "", 0, "", false
	}
	cmd := strings.TrimSpace(artifact.PoC.Command)
	if cmd == "" {
		return "", "", "", 0, "", false
	}
	controlCmd := strings.TrimSpace(artifact.PoC.ControlCommand)
	if scan == nil || scan.Spec.PoCExecution == nil {
		return "", "", "", 0, "", false
	}
	if !pocHarnessAllowed(scan.Spec.PoCExecution, artifact.PoC.Harness) {
		return "", "", "", 0, fmt.Sprintf("finding PoC harness %q is no longer permitted by spec.pocExecution.allowedHarnesses; re-validate finding before patching", artifact.PoC.Harness), false
	}
	if !pocCommandMatchesHarness(artifact.PoC.Harness, cmd) || (controlCmd != "" && !pocCommandMatchesHarness(artifact.PoC.Harness, controlCmd)) {
		return "", "", "", 0, fmt.Sprintf("finding PoC command no longer matches harness %q; re-validate finding before patching", artifact.PoC.Harness), false
	}
	currentDigest := pocExecutionPolicyDigestWithCatalog(scan, catalog)
	if artifact.PoCVerification.PolicyDigest != "" && artifact.PoCVerification.PolicyDigest != currentDigest {
		return "", "", "", 0, "finding PoC verification predates current spec.pocExecution policy; re-validate finding before patching", false
	}
	expectedExitCode = artifact.PoC.ExpectedExitCode
	normalizedHarness := strings.ToLower(strings.TrimSpace(artifact.PoC.Harness))
	if normalizedHarness == security.PoCHarnessPytest && expectedExitCode <= 0 {
		expectedExitCode = 1
	}
	return normalizedHarness, cmd, controlCmd, expectedExitCode, "", true
}

func pocExecutionPolicyDigest(scan *corev1alpha1.RepositoryScan) string {
	return pocExecutionPolicyDigestWithCatalog(scan, nil)
}

func pocExecutionPolicyDigestWithCatalog(scan *corev1alpha1.RepositoryScan, catalog *security.VerificationProfileCatalog) string {
	if scan == nil || scan.Spec.PoCExecution == nil {
		return ""
	}
	return pocExecutionPolicyDigestForSubPathWithCatalog(scan, scan.Spec.SubPath, catalog)
}

func pocExecutionPolicyDigestForSubPath(scan *corev1alpha1.RepositoryScan, subPath string) string {
	return pocExecutionPolicyDigestForSubPathWithCatalog(scan, subPath, nil)
}

func pocExecutionPolicyDigestForSubPathWithCatalog(scan *corev1alpha1.RepositoryScan, subPath string, catalog *security.VerificationProfileCatalog) string {
	if scan == nil || scan.Spec.PoCExecution == nil {
		return ""
	}
	allowed := make([]string, 0, len(scan.Spec.PoCExecution.AllowedHarnesses))
	for _, h := range scan.Spec.PoCExecution.AllowedHarnesses {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
			allowed = append(allowed, trimmed)
		}
	}
	slices.Sort(allowed)
	image := effectivePoCVerificationImage(scan)
	parts := []string{
		image,
		effectivePoCVerificationTimeout(scan.Spec.PoCExecution).String(),
		strings.Join(allowed, ","),
		strings.Trim(strings.TrimSpace(subPath), "/"),
	}
	bindings := resolvePoCVerifyExecutionBindingsWithCatalog(scan, image, catalog)
	if strings.TrimSpace(bindings.platform) != "" ||
		(strings.TrimSpace(bindings.backend) != "" && strings.TrimSpace(bindings.backend) != security.VerificationBackendConfinedK8sJob) ||
		bindings.dependencyResolution != nil {
		parts = append(parts,
			strings.TrimSpace(bindings.platform),
			strings.TrimSpace(bindings.backend),
			pocDependencyResolutionDigestKey(bindings.dependencyResolution),
		)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func pocDependencyResolutionDigestKey(spec *corev1alpha1.RepositoryScanDependencyResolutionSpec) string {
	if spec == nil {
		return ""
	}
	timeout := ""
	if spec.Timeout != nil {
		timeout = spec.Timeout.Duration.String()
	}
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(spec.Ecosystem)),
		strings.TrimSpace(spec.MirrorURL),
		strings.TrimSpace(spec.ResolverImage),
		strings.TrimSpace(spec.BundleClaimName),
		timeout,
	}, "|")
}

func preserveVerifiedPoCAcrossRevalidation(source *store.Finding, artifact *security.ValidationArtifact) {
	if source == nil || artifact == nil || artifact.PoC != nil || strings.TrimSpace(source.ValidationJSON) == "" {
		return
	}
	var prior security.ValidationArtifact
	if err := json.Unmarshal([]byte(source.ValidationJSON), &prior); err != nil {
		return
	}
	if prior.PoC == nil {
		return
	}
	if prior.PoCVerification != nil && strings.TrimSpace(prior.PoCVerification.CommitSHA) != "" &&
		strings.TrimSpace(source.CommitSHA) != "" &&
		strings.TrimSpace(prior.PoCVerification.CommitSHA) != strings.TrimSpace(source.CommitSHA) {
		return
	}
	if strings.TrimSpace(prior.FindingID) != strings.TrimSpace(source.ID) &&
		strings.TrimSpace(prior.FindingID) != strings.TrimSpace(artifact.FindingID) {
		return
	}
	copied := *prior.PoC
	artifact.PoC = &copied
}

func (r *RepositoryScanReconciler) reconcileValidationPoC(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	finding *store.Finding,
	canonical *store.Finding,
	artifact *security.ValidationArtifact,
) (bool, error) {
	preserveVerifiedPoCAcrossRevalidation(finding, artifact)
	if canonical != nil && canonical != finding {
		preserveVerifiedPoCAcrossRevalidation(canonical, artifact)
	}
	existing := preservedValidationPoCVerificationWithCatalog(scan, finding, artifact, r.VerificationProfileCatalog)
	if existing == nil && canonical != nil && canonical != finding {
		existing = preservedValidationPoCVerificationWithCatalog(scan, canonical, artifact, r.VerificationProfileCatalog)
	}
	if existing != nil {
		artifact.PoCVerification = existing
		return false, nil
	}
	pendingPoC, pocVerification, pocErr := r.evaluateControllerPoCVerification(ctx, scan, task, finding, artifact)
	if pocErr != nil || pendingPoC {
		return pendingPoC, pocErr
	}
	artifact.PoCVerification = pocVerification
	return false, nil
}

func preservedValidationPoCVerification(scan *corev1alpha1.RepositoryScan, source *store.Finding, artifact *security.ValidationArtifact) *security.ValidationPoCVerification {
	return preservedValidationPoCVerificationWithCatalog(scan, source, artifact, nil)
}

func preservedValidationPoCVerificationWithCatalog(scan *corev1alpha1.RepositoryScan, source *store.Finding, artifact *security.ValidationArtifact, catalog *security.VerificationProfileCatalog) *security.ValidationPoCVerification {
	if source == nil || artifact == nil || strings.TrimSpace(source.ValidationJSON) == "" {
		return nil
	}
	var prior security.ValidationArtifact
	if err := json.Unmarshal([]byte(source.ValidationJSON), &prior); err != nil {
		return nil
	}
	if prior.PoCVerification == nil || strings.TrimSpace(prior.PoCVerification.Status) == "" {
		return nil
	}
	if strings.TrimSpace(prior.FindingID) != strings.TrimSpace(source.ID) &&
		strings.TrimSpace(prior.FindingID) != strings.TrimSpace(artifact.FindingID) {
		return nil
	}
	if prior.PoCVerification.CommitSHA != "" && strings.TrimSpace(source.CommitSHA) != "" &&
		strings.TrimSpace(prior.PoCVerification.CommitSHA) != strings.TrimSpace(source.CommitSHA) {
		return nil
	}
	if !reflect.DeepEqual(prior.PoC, artifact.PoC) {
		return nil
	}
	if scan != nil && scan.Spec.PoCExecution != nil {
		currentDigest := pocExecutionPolicyDigestWithCatalog(scan, catalog)
		if prior.PoCVerification.PolicyDigest != "" && prior.PoCVerification.PolicyDigest != currentDigest {
			return nil
		}
		if prior.PoCVerification.Status == pocVerifyStatusSkipped && prior.PoCVerification.PolicyDigest != currentDigest {
			return nil
		}
	}
	return prior.PoCVerification
}

func isRepositoryScanPoCVerifyTask(task *corev1alpha1.Task) bool {
	if task == nil || task.Spec.Type != corev1alpha1.TaskTypeContainer {
		return false
	}
	if task.Labels[labels.LabelCreatedBy] != repositorySecurityTaskCreator ||
		task.Labels[labels.LabelSecurityStage] != security.StagePoCVerify {
		return false
	}
	owner := metav1.GetControllerOf(task)
	return owner != nil &&
		owner.APIVersion == corev1alpha1.GroupVersion.String() &&
		owner.Kind == repositoryScanResourceKind
}

func effectivePoCVerificationImage(scan *corev1alpha1.RepositoryScan) string {
	if scan == nil || scan.Spec.PoCExecution == nil {
		return ""
	}
	if img := strings.TrimSpace(scan.Spec.PoCExecution.Image); img != "" {
		return img
	}
	if scan.Spec.PatchVerification != nil && strings.TrimSpace(scan.Spec.PatchVerification.Profile) == "" {
		return strings.TrimSpace(scan.Spec.PatchVerification.Image)
	}
	return ""
}

func effectivePoCVerificationTimeout(spec *corev1alpha1.RepositoryScanPoCExecutionSpec) time.Duration {
	if spec != nil && spec.Timeout != nil && spec.Timeout.Duration > 0 {
		if spec.Timeout.Duration > pocVerifyMaxTimeout {
			return pocVerifyMaxTimeout
		}
		return spec.Timeout.Duration
	}
	return pocVerifyDefaultTimeout
}

func pocHarnessAllowed(spec *corev1alpha1.RepositoryScanPoCExecutionSpec, harness string) bool {
	harness = strings.ToLower(strings.TrimSpace(harness))
	if !security.ValidPoCHarness(harness) {
		return false
	}
	if spec == nil || len(spec.AllowedHarnesses) == 0 {
		switch harness {
		case security.PoCHarnessGoTest, security.PoCHarnessPytest, security.PoCHarnessShell:
			return true
		default:
			return false
		}
	}
	for _, allowed := range spec.AllowedHarnesses {
		if strings.ToLower(strings.TrimSpace(allowed)) == harness {
			return true
		}
	}
	return false
}

func validateRepositoryScanPoCExecutionSpec(scan *corev1alpha1.RepositoryScan) string {
	if scan == nil || scan.Spec.PoCExecution == nil {
		return ""
	}
	image := effectivePoCVerificationImage(scan)
	if !tools.ValidRepositoryValidationImage(image) {
		return "controller PoC verification policy is invalid: image must be a digest-pinned OCI reference"
	}
	for _, harness := range scan.Spec.PoCExecution.AllowedHarnesses {
		if !security.ValidPoCHarness(harness) {
			return fmt.Sprintf("controller PoC verification policy is invalid: unsupported harness %q", harness)
		}
	}
	if scan.Spec.PoCExecution.Timeout != nil && scan.Spec.PoCExecution.Timeout.Duration < time.Second {
		return "controller PoC verification policy is invalid: timeout must be at least 1s"
	}
	return ""
}

func pocCommandMatchesHarness(harness, command string) bool {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case security.PoCHarnessGoTest:
		if strings.ContainsAny(trimmed, ";|&`$()<>'\"\\*?[]{}~#\r\n") {
			return false
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
			return false
		}
		return goTestArgsAllowed(fields[2:])
	case security.PoCHarnessPytest:
		if strings.ContainsAny(trimmed, ";|&`$()<>'\"\\*?[]{}~#\r\n") {
			return false
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 1 && fields[0] == "pytest" {
			return pytestArgsAllowed(fields[1:])
		}
		if len(fields) >= 3 && (fields[0] == "python" || fields[0] == "python3") && fields[1] == "-m" && fields[2] == "pytest" {
			return pytestArgsAllowed(fields[3:])
		}
		return false
	case security.PoCHarnessCargoTest:
		if strings.ContainsAny(trimmed, ";|&`$()<>'\"\\*?[]{}~#\r\n") {
			return false
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 || fields[0] != "cargo" || fields[1] != "test" {
			return false
		}
		return cargoTestArgsAllowed(fields[2:])
	case security.PoCHarnessShell:
		return true
	default:
		return false
	}
}

const cargoTestQuietFlag = "--quiet"

func cargoTestArgsAllowed(args []string) bool {
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if afterDoubleDash {
			switch arg {
			case "--nocapture", "--exact", "--ignored", "--include-ignored", cargoTestQuietFlag:
				continue
			default:
				if strings.HasPrefix(arg, "-") {
					return false
				}
				continue
			}
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		switch arg {
		case "--offline", "--locked", "--frozen", "--lib", "--bins", "--tests", "--all-targets", "--workspace", "--no-fail-fast", cargoTestQuietFlag, "-q":
			continue
		case "-p", "--package", "--test", "--bin", "--features":
			if i+1 >= len(args) {
				return false
			}
			i++
			if strings.TrimSpace(args[i]) == "" || strings.HasPrefix(args[i], "-") {
				return false
			}
		default:
			if strings.HasPrefix(arg, "--package=") || strings.HasPrefix(arg, "--test=") || strings.HasPrefix(arg, "--bin=") || strings.HasPrefix(arg, "--features=") {
				_, val, _ := strings.Cut(arg, "=")
				if strings.TrimSpace(val) == "" || strings.HasPrefix(val, "-") {
					return false
				}
				continue
			}
			return false
		}
	}
	return true
}

func pytestArgsAllowed(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		if arg == "-" || arg == "--" {
			return false
		}
		switch arg {
		case "-q", "-v", "-vv", "-x", "-s", "--exitfirst", "--quiet", "--verbose":
			continue
		case "-k", "-m":
			if i+1 >= len(args) {
				return false
			}
			i++
			if strings.TrimSpace(args[i]) == "" || strings.HasPrefix(args[i], "-") {
				return false
			}
		default:
			if strings.HasPrefix(arg, "-k=") || strings.HasPrefix(arg, "-m=") {
				_, val, _ := strings.Cut(arg, "=")
				if strings.TrimSpace(val) == "" || strings.HasPrefix(val, "-") {
					return false
				}
				continue
			}
			if strings.HasPrefix(arg, "--maxfail=") {
				_, val, _ := strings.Cut(arg, "=")
				n, err := strconv.Atoi(strings.TrimSpace(val))
				if err != nil || n < 1 {
					return false
				}
				continue
			}
			return false
		}
	}
	return true
}

func goTestArgsAllowed(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		if arg == "-" || arg == "--" {
			return false
		}
		flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		name, value, hasEq := strings.Cut(flag, "=")
		switch name {
		case "v", "race", "short", "failfast", "json":
			if hasEq && value != repositoryMonitorValidationNetworkGateReady && value != "false" {
				return false
			}
		case "run", "skip", "tags":
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				i++
				value = args[i]
			}
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return false
			}
		case "count", "parallel":
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				i++
				value = args[i]
			}
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 1 {
				return false
			}
		case repositoryMonitorReviewContextErrorTimeout:
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				i++
				value = args[i]
			}
			d, err := time.ParseDuration(strings.TrimSpace(value))
			if err != nil || d < time.Second {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func pocVerifyTaskName(scanName, findingID, validationTaskName, phase, repoURL, subPath, commitSHA, image, command string, timeout time.Duration) string {
	return pocVerifyTaskNameWithBindings(scanName, findingID, validationTaskName, phase, repoURL, subPath, commitSHA, image, command, "", "", "", "", "", timeout)
}

func pocVerifyTaskNameWithBindings(scanName, findingID, validationTaskName, phase, repoURL, subPath, commitSHA, image, command, platform, backend, depClaim, depEcosystem, depDigest string, timeout time.Duration) string {
	parts := []string{
		scanName,
		findingID,
		validationTaskName,
		phase,
		strings.TrimSpace(repoURL),
		strings.TrimSpace(subPath),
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
	prefix := strings.ToLower(strings.TrimSpace(scanName)) + "-poc-" + phase + "-"
	maxPrefix := pocVerifyMaxTaskNameSize - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if !strings.HasSuffix(prefix, "-") && len(prefix) < maxPrefix {
			prefix += "-"
		}
	}
	return prefix + suffix
}

func pocTaskCommandExitCode(task *corev1alpha1.Task) (int, bool) {
	if task == nil || task.Status.Phase != corev1alpha1.TaskPhaseFailed {
		return 0, false
	}
	msg := strings.TrimSpace(task.Status.Message)
	const prefix = "job failed: container exited with code "
	if !strings.HasPrefix(msg, prefix) {
		return 0, false
	}
	if strings.Contains(msg, "reason=StartError") || strings.Contains(msg, "reason=ContainerCannotRun") || strings.Contains(msg, "Evicted") {
		return 0, false
	}
	rest := strings.TrimPrefix(msg, prefix)
	codeText, _, _ := strings.Cut(rest, " ")
	code, err := strconv.Atoi(codeText)
	if err != nil || code < 1 || code > patchVerifyMaxExitCode || code == workerenv.RepositoryValidationUnavailableExitCode {
		return 0, false
	}
	return code, true
}

func containerEnvValue(env []corev1.EnvVar, name string) (string, bool) {
	for i := range env {
		if env[i].Name == name {
			if env[i].ValueFrom != nil {
				return "", false
			}
			return env[i].Value, true
		}
	}
	return "", false
}

func pocWorkerEnvAllowed(envVar corev1.EnvVar, task *corev1alpha1.Task) bool {
	if envVar.ValueFrom != nil || task == nil {
		return false
	}
	if pocWorkerTaskMetaEnvAllowed(envVar, task) {
		return true
	}
	return pocWorkerWorkspaceOrGitEnvAllowed(envVar, task)
}

func pocWorkerTaskMetaEnvAllowed(envVar corev1.EnvVar, task *corev1alpha1.Task) bool {
	switch envVar.Name {
	case workerenv.TaskName:
		return envVar.Value == task.Name
	case workerenv.TaskNamespace:
		return envVar.Value == task.Namespace
	case workerenv.TaskUID:
		return envVar.Value == string(task.UID)
	case workerenv.AITools, workerenv.GatewayReplyEnabled, workerenv.CoordinationEnabled,
		workerenv.AutonomousMode, workerenv.ResolvedApprovals, workerenv.ApprovalRequiredTools,
		workerenv.ConnectionBindings:
		return envVar.Value == ""
	case workerenv.ResultEndpoint:
		suffix := fmt.Sprintf("/internal/v1/results/%s/%s", task.Namespace, task.Name)
		return strings.HasSuffix(envVar.Value, suffix)
	case workerenv.ControllerURL:
		return envVar.Value != ""
	case workerenv.TraceParent:
		return task.Annotations != nil && task.Annotations[labels.AnnotationTraceParent] != "" &&
			envVar.Value == task.Annotations[labels.AnnotationTraceParent]
	case workerenv.TraceState:
		return task.Annotations != nil && task.Annotations[labels.AnnotationTraceState] != "" &&
			envVar.Value == task.Annotations[labels.AnnotationTraceState]
	case workerenv.TransactionCredentialAuthorizationEnforced:
		return envVar.Value == "false" || (task.Spec.Transaction != nil && envVar.Value == repositoryMonitorValidationNetworkGateReady)
	default:
		return false
	}
}

func pocWorkerWorkspaceOrGitEnvAllowed(envVar corev1.EnvVar, task *corev1alpha1.Task) bool {
	ws := effectiveWorkspace(task)
	switch envVar.Name {
	case workerenv.GitRepo:
		return ws != nil && ws.GitRepo != "" && envVar.Value == ws.GitRepo
	case workerenv.GitBranch:
		return ws != nil && ws.Branch != "" && envVar.Value == ws.Branch
	case workerenv.GitRef:
		return ws != nil && ws.Ref != "" && envVar.Value == ws.Ref
	case workerenv.WorkspaceSubpath:
		return ws != nil && ws.SubPath != "" && envVar.Value == ws.SubPath
	case "HOME":
		return envVar.Value == workerHomePath
	case workerenv.GitConfigCount:
		return envVar.Value == "1"
	case workerenv.GitConfigKey0:
		return envVar.Value == "safe.directory"
	case workerenv.GitConfigValue0:
		return envVar.Value == workspaceRootPath
	default:
		return pocWorkerDependencyEnvAllowed(envVar, task)
	}
}

func pocWorkerDependencyEnvAllowed(envVar corev1.EnvVar, task *corev1alpha1.Task) bool {
	if task == nil || task.Annotations == nil || envVar.ValueFrom != nil {
		return false
	}
	ecosystem := security.NormalizeDependencyEcosystem(task.Annotations[labels.AnnotationDependencyBundleEcosystem])
	if ecosystem == "" ||
		strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim]) == "" ||
		strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleDigest]) == "" {
		return false
	}
	for _, allowed := range security.OfflineDependencyBundleEnv(ecosystem) {
		if envVar.Name == allowed.Name && envVar.Value == allowed.Value {
			return true
		}
	}
	return false
}

func pocWorkerRequiredDependencyEnvPresent(env []corev1.EnvVar, task *corev1alpha1.Task) bool {
	if task == nil || task.Annotations == nil {
		return true
	}
	claim := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim])
	digest := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleDigest])
	if claim == "" && digest == "" {
		return true
	}
	ecosystem := security.NormalizeDependencyEcosystem(task.Annotations[labels.AnnotationDependencyBundleEcosystem])
	required := security.OfflineDependencyBundleEnv(ecosystem)
	if len(required) == 0 {
		return false
	}
	for _, want := range required {
		val, ok := containerEnvValue(env, want.Name)
		if !ok || val != want.Value {
			return false
		}
	}
	return true
}

func pocWorkerMountsAllowed(mounts []corev1.VolumeMount, task *corev1alpha1.Task) bool {
	hasReadOnlyWorkspace := false
	hasReadOnlySandbox := false
	hasReadOnlyDepBundle := false
	expectedDepSubPath := ""
	if task != nil && task.Annotations != nil &&
		strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim]) != "" &&
		strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleDigest]) != "" {
		expectedDepSubPath = security.DependencyBundleSubDir(task.Annotations[labels.AnnotationDependencyBundleDigest])
	}
	for _, m := range mounts {
		cleaned := path.Clean(m.MountPath)
		switch cleaned {
		case workspaceRootPath:
			if !m.ReadOnly {
				return false
			}
			hasReadOnlyWorkspace = true
		case repositoryMonitorValidationNetworkSandboxMount:
			if !m.ReadOnly {
				return false
			}
			hasReadOnlySandbox = true
		case security.DependencyBundleMountPath:
			if expectedDepSubPath == "" || !m.ReadOnly || m.Name != dependencyBundleVolumeName || m.SubPath != expectedDepSubPath {
				return false
			}
			hasReadOnlyDepBundle = true
		case workerTempPath, workerHomePath:
			continue
		default:
			return false
		}
	}
	if expectedDepSubPath != "" && !hasReadOnlyDepBundle {
		return false
	}
	return hasReadOnlyWorkspace && hasReadOnlySandbox
}

func pocDependencyBundleVolumeAllowed(volumes []corev1.Volume, task *corev1alpha1.Task) bool {
	if task == nil || task.Annotations == nil {
		return true
	}
	claimName := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleClaim])
	digest := strings.TrimSpace(task.Annotations[labels.AnnotationDependencyBundleDigest])
	if claimName == "" && digest == "" {
		return true
	}
	if claimName == "" || digest == "" {
		return false
	}
	for _, v := range volumes {
		if v.Name != dependencyBundleVolumeName {
			continue
		}
		return v.PersistentVolumeClaim != nil &&
			v.PersistentVolumeClaim.ClaimName == claimName &&
			v.PersistentVolumeClaim.ReadOnly
	}
	return false
}

func pocPodSpecConfinementInitPresent(spec corev1.PodSpec) bool {
	hasProbe := false
	hasGate := false
	for i := range spec.InitContainers {
		switch spec.InitContainers[i].Name {
		case repositoryMonitorValidationNetworkProbeContainer:
			hasProbe = true
		case repositoryMonitorValidationNetworkGateContainer:
			hasGate = true
		}
	}
	return hasProbe && hasGate
}

func pocPodSpecMatchesTask(spec corev1.PodSpec, task *corev1alpha1.Task) bool {
	if task == nil || len(task.Spec.Command) == 0 || len(task.Spec.Args) == 0 || strings.TrimSpace(task.Spec.Image) == "" {
		return false
	}
	wantSandboxMode := repositoryMonitorValidationSandboxWorkerMode
	if (isRepositoryScanPatchVerifyTask(task) || isRepositoryScanPoCVerifyTask(task)) &&
		strings.TrimSpace(task.Annotations[labels.AnnotationVerificationBackend]) == security.VerificationBackendEnvtestK8sJob {
		wantSandboxMode = repositoryMonitorValidationLoopbackSandboxWorkerMode
	}
	wantCommand := []string{path.Join(repositoryMonitorValidationNetworkSandboxMount, repositoryMonitorValidationNetworkSandboxBinary)}
	wantArgs := make([]string, 0, 1+len(task.Spec.Command)+len(task.Spec.Args))
	wantArgs = append(wantArgs, wantSandboxMode)
	wantArgs = append(wantArgs, task.Spec.Command...)
	wantArgs = append(wantArgs, task.Spec.Args...)
	wantWorkingDir := workspaceWorkingDir(task)

	workerMatched := false
	for i := range spec.Containers {
		c := &spec.Containers[i]
		if c.Name != workerContainerName {
			continue
		}
		if c.Image != task.Spec.Image ||
			!slices.Equal(c.Command, wantCommand) ||
			!slices.Equal(c.Args, wantArgs) ||
			c.WorkingDir != wantWorkingDir ||
			len(c.EnvFrom) > 0 ||
			!pocWorkerMountsAllowed(c.VolumeMounts, task) {
			return false
		}
		for _, envVar := range c.Env {
			if !pocWorkerEnvAllowed(envVar, task) {
				return false
			}
		}
		if !pocWorkerRequiredDependencyEnvPresent(c.Env, task) {
			return false
		}
		workerMatched = true
		break
	}
	if !workerMatched || !pocPodSpecConfinementInitPresent(spec) || !pocDependencyBundleVolumeAllowed(spec.Volumes, task) {
		return false
	}
	return pocPodSpecWorkspaceInitMatchesTask(spec.InitContainers, effectiveWorkspace(task))
}

func pocPodSpecWorkspaceInitMatchesTask(initContainers []corev1.Container, ws *corev1alpha1.WorkspaceConfig) bool {
	if ws == nil {
		return false
	}
	for i := range initContainers {
		ic := &initContainers[i]
		if ic.Name != workspacePreparationInitContainerName {
			continue
		}
		repo, okRepo := containerEnvValue(ic.Env, workerenv.GitRepo)
		ref, okRef := containerEnvValue(ic.Env, workerenv.GitRef)
		subPath, hasSubPath := containerEnvValue(ic.Env, workerenv.WorkspaceSubpath)
		if !okRepo || repo != ws.GitRepo || !okRef || ref != ws.Ref {
			return false
		}
		if ws.SubPath != "" {
			return hasSubPath && subPath == ws.SubPath
		}
		return !hasSubPath || subPath == ""
	}
	return false
}

func pocExitCodeMatches(code int, harness string, expectedExitCode int) bool {
	if code < 1 || code > patchVerifyMaxExitCode || code == workerenv.RepositoryValidationUnavailableExitCode {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(harness), security.PoCHarnessPytest) && code != 1 {
		return false
	}
	if expectedExitCode > 0 {
		return code == expectedExitCode
	}
	return true
}

func pocTaskMessageHasDisallowedFailureReason(task *corev1alpha1.Task) bool {
	if task == nil {
		return true
	}
	msg := strings.TrimSpace(task.Status.Message)
	if msg != "" && !strings.HasPrefix(msg, "job failed") {
		return true
	}
	return strings.Contains(msg, "reason=StartError") ||
		strings.Contains(msg, "reason=ContainerCannotRun") ||
		strings.Contains(msg, "Evicted") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "DeadlineExceeded") ||
		strings.Contains(msg, "confinement failed")
}

func (r *RepositoryScanReconciler) pocTaskWorkerPodExitCode(ctx context.Context, task *corev1alpha1.Task) (int, bool, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if task == nil || reader == nil {
		return 0, false, nil
	}
	if strings.TrimSpace(task.Status.JobName) == "" {
		return 0, false, nil
	}
	job := &batchv1.Job{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Status.JobName}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if !metav1.IsControlledBy(job, task) {
		return 0, false, nil
	}
	if strings.TrimSpace(task.Status.JobUID) != "" && string(job.UID) != strings.TrimSpace(task.Status.JobUID) {
		return 0, false, nil
	}
	if !pocPodSpecMatchesTask(job.Spec.Template.Spec, task) {
		return 0, false, nil
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(task.Namespace), client.MatchingLabels{
		batchv1.JobNameLabel: job.Name,
	}); err != nil {
		return 0, false, err
	}
	if len(pods.Items) == 0 {
		return 0, false, nil
	}
	var controlled []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, job) {
			continue
		}
		if err := validateRepositoryMonitorValidationPodAgainstJob(pod, job); err != nil {
			return 0, false, nil
		}
		if repositoryMonitorValidationPodDisrupted(pod) {
			return 0, false, nil
		}
		if !pocPodSpecMatchesTask(pod.Spec, task) {
			return 0, false, nil
		}
		controlled = append(controlled, *pod)
	}
	if len(controlled) != 1 || len(pods.Items) != 1 {
		return 0, false, nil
	}
	selectedPod := &controlled[0]
	for j := range selectedPod.Status.ContainerStatuses {
		status := &selectedPod.Status.ContainerStatuses[j]
		if status.Name != workerContainerName || status.State.Terminated == nil {
			continue
		}
		if !repositoryMonitorValidationTerminationExecuted(status.State.Terminated) {
			return 0, false, nil
		}
		if status.State.Terminated.Reason == "OOMKilled" {
			return 0, false, nil
		}
		code := int(status.State.Terminated.ExitCode)
		if code < 0 || code > patchVerifyMaxExitCode || code == workerenv.RepositoryValidationUnavailableExitCode {
			return 0, false, nil
		}
		return code, true, nil
	}
	return 0, false, nil
}

func (r *RepositoryScanReconciler) pocTaskWorkerPodExecuted(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	expectedCode, hasExpectedCode := pocTaskCommandExitCode(task)
	if !hasExpectedCode {
		return false, nil
	}
	return r.pocTaskWorkerPodExecutedWithExitCode(ctx, task, expectedCode)
}

func (r *RepositoryScanReconciler) pocTaskWorkerPodExecutedWithExitCode(ctx context.Context, task *corev1alpha1.Task, expectedCode int) (bool, error) {
	code, ok, err := r.pocTaskWorkerPodExitCode(ctx, task)
	if err != nil || !ok {
		return false, err
	}
	return code == expectedCode, nil
}

func pocCommandTriggered(task *corev1alpha1.Task, harness string, expectedExitCode int) bool {
	code, ok := pocTaskCommandExitCode(task)
	if !ok {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(harness), security.PoCHarnessPytest) && code != 1 {
		return false
	}
	if expectedExitCode > 0 {
		return code == expectedExitCode
	}
	return true
}

func pocVerifyWorkspace(scan *corev1alpha1.RepositoryScan, validationTask *corev1alpha1.Task, commitSHA string) *corev1alpha1.WorkspaceConfig {
	workspace := repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, commitSHA)
	if workspace == nil {
		return nil
	}
	if validationTask != nil {
		if frozen := effectiveWorkspace(validationTask); frozen != nil {
			if repo := strings.TrimSpace(frozen.GitRepo); repo != "" {
				workspace.GitRepo = repo
			}
			if branch := strings.TrimSpace(frozen.Branch); branch != "" {
				workspace.Branch = branch
			}
			workspace.SubPath = frozen.SubPath
		}
	}
	return workspace
}

func buildDesiredPoCVerifyTask(
	scan *corev1alpha1.RepositoryScan,
	validationTask *corev1alpha1.Task,
	finding *store.Finding,
	phase string,
	commitSHA string,
	image string,
	command string,
) *corev1alpha1.Task {
	timeoutDur := effectivePoCVerificationTimeout(scan.Spec.PoCExecution)
	workspace := pocVerifyWorkspace(scan, validationTask, commitSHA)
	repoURL, subPath := "", ""
	if workspace != nil {
		repoURL = workspace.GitRepo
		subPath = workspace.SubPath
	}
	taskName := pocVerifyTaskName(scan.Name, finding.ID, validationTask.Name, phase, repoURL, subPath, commitSHA, image, command, timeoutDur)
	timeout := metav1.Duration{Duration: timeoutDur}
	priority := int32(730)
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:           scheduledRunLabelValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    finding.ScanRunID,
				labels.LabelSecurityMode:      phase,
				labels.LabelSecurityStage:     security.StagePoCVerify,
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

type pocVerifyExecutionBindings struct {
	platform             string
	backend              string
	dependencyResolution *corev1alpha1.RepositoryScanDependencyResolutionSpec
	dependencyDigest     string
}

func pocVerifyTaskMatchesDesired(scan *corev1alpha1.RepositoryScan, existing, desired *corev1alpha1.Task) bool {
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

func (r *RepositoryScanReconciler) resolvePoCVerifyExecutionBindings(
	scan *corev1alpha1.RepositoryScan,
	image string,
) pocVerifyExecutionBindings {
	return resolvePoCVerifyExecutionBindingsWithCatalog(scan, image, r.VerificationProfileCatalog)
}

func resolvePoCVerifyExecutionBindingsWithCatalog(
	scan *corev1alpha1.RepositoryScan,
	image string,
	catalog *security.VerificationProfileCatalog,
) pocVerifyExecutionBindings {
	var bindings pocVerifyExecutionBindings
	if scan == nil || scan.Spec.PatchVerification == nil {
		return bindings
	}
	if scan.Spec.PatchVerification.DependencyResolution != nil {
		bindings.dependencyResolution = scan.Spec.PatchVerification.DependencyResolution.DeepCopy()
	}
	if profileName := strings.TrimSpace(scan.Spec.PatchVerification.Profile); profileName != "" && catalog != nil {
		if profile, ok := catalog.Lookup(profileName); ok && strings.TrimSpace(profile.Image) == strings.TrimSpace(image) {
			bindings.platform = profile.Platform
			bindings.backend = profile.Backend
		}
	}
	return bindings
}

func (r *RepositoryScanReconciler) ensurePoCVerifyTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	validationTask *corev1alpha1.Task,
	finding *store.Finding,
	phase string,
	commitSHA string,
	image string,
	command string,
	bindings pocVerifyExecutionBindings,
) (*corev1alpha1.Task, string, error) {
	desired := buildDesiredPoCVerifyTask(scan, validationTask, finding, phase, commitSHA, image, command)
	depClaim, depEco := "", ""
	if bindings.dependencyResolution != nil {
		depClaim = bindings.dependencyResolution.BundleClaimName
		depEco = bindings.dependencyResolution.Ecosystem
	}
	if strings.TrimSpace(bindings.platform) != "" ||
		strings.TrimSpace(bindings.dependencyDigest) != "" ||
		(strings.TrimSpace(bindings.backend) != "" && strings.TrimSpace(bindings.backend) != security.VerificationBackendConfinedK8sJob) {
		repoURL, subPath := "", ""
		if desired.Spec.Workspace != nil {
			repoURL = desired.Spec.Workspace.GitRepo
			subPath = desired.Spec.Workspace.SubPath
		}
		timeoutDur := effectivePoCVerificationTimeout(scan.Spec.PoCExecution)
		desired.Name = pocVerifyTaskNameWithBindings(
			scan.Name,
			finding.ID,
			validationTask.Name,
			phase,
			repoURL,
			subPath,
			commitSHA,
			image,
			command,
			bindings.platform,
			bindings.backend,
			depClaim,
			depEco,
			bindings.dependencyDigest,
			timeoutDur,
		)
	}
	applyVerificationPlatformExecution(desired, bindings.platform)
	applyVerificationBackendAnnotation(desired, bindings.backend)
	applyDependencyBundleAnnotations(desired, bindings.dependencyResolution, bindings.dependencyDigest)
	existing := &corev1alpha1.Task{}
	err := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: desired.Name}, existing)
	if err == nil {
		if !pocVerifyTaskMatchesDesired(scan, existing, desired) {
			return nil, fmt.Sprintf("controller PoC verification task %s does not match expected owner or spec", desired.Name), nil
		}
		return existing, "", nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, "", err
	}
	if err := r.Create(ctx, desired); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if getErr := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: desired.Name}, existing); getErr == nil {
				if !pocVerifyTaskMatchesDesired(scan, existing, desired) {
					return nil, fmt.Sprintf("controller PoC verification task %s does not match expected owner or spec", desired.Name), nil
				}
				return existing, "", nil
			}
		}
		return nil, "", err
	}
	return desired, "", nil
}

func preflightControllerPoCVerification(
	scan *corev1alpha1.RepositoryScan,
	finding *store.Finding,
	poc *security.ValidationPoC,
	policyDigest string,
) *security.ValidationPoCVerification {
	if problem := validateRepositoryScanPoCExecutionSpec(scan); problem != "" {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       problem,
		}
	}
	if !pocHarnessAllowed(scan.Spec.PoCExecution, poc.Harness) {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       fmt.Sprintf("PoC harness %q is not permitted by spec.pocExecution.allowedHarnesses", poc.Harness),
		}
	}
	if !pocCommandMatchesHarness(poc.Harness, poc.Command) ||
		(strings.TrimSpace(poc.ControlCommand) != "" && !pocCommandMatchesHarness(poc.Harness, poc.ControlCommand)) {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       fmt.Sprintf("PoC command does not match declared harness %q", poc.Harness),
		}
	}
	if strings.EqualFold(strings.TrimSpace(poc.Harness), security.PoCHarnessPytest) && poc.ExpectedExitCode > 1 {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       "pytest PoC verification only accepts test-failure exit code 1 (usage/internal/collection errors 2-5 are not valid PoC triggers)",
		}
	}
	if strings.EqualFold(strings.TrimSpace(poc.Harness), security.PoCHarnessShell) && strings.TrimSpace(poc.ControlCommand) == "" {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       "shell PoC verification requires control_command so the finding-specific oracle is distinguished from generic non-zero exits",
		}
	}
	if poc.ExpectedExitCode <= 0 && strings.TrimSpace(poc.ControlCommand) == "" {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       "PoC verification requires either expected_exit_code or control_command to avoid accepting arbitrary failures",
		}
	}
	commitSHA := strings.TrimSpace(finding.CommitSHA)
	if commitSHA == "" || store.ValidateGitObjectID("finding commit", commitSHA) != nil {
		return &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			PolicyDigest: policyDigest,
			Reason:       "controller PoC verification requires a valid finding commit SHA",
		}
	}
	return nil
}

func (r *RepositoryScanReconciler) evaluateControllerPoCVerification(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	validationTask *corev1alpha1.Task,
	finding *store.Finding,
	artifact *security.ValidationArtifact,
) (bool, *security.ValidationPoCVerification, error) {
	if scan == nil || scan.Spec.PoCExecution == nil || artifact == nil || artifact.PoC == nil {
		return false, nil, nil
	}
	if strings.TrimSpace(artifact.Status) != findingValidationStatusValidated {
		return false, nil, nil
	}
	if artifact.GitHistoryCheck != nil &&
		strings.EqualFold(strings.TrimSpace(artifact.GitHistoryCheck.Verdict), security.GitHistoryVerdictAlreadyFixed) {
		return false, nil, nil
	}
	poc := artifact.PoC
	executedSubPath := scan.Spec.SubPath
	if validationTask != nil {
		if frozen := effectiveWorkspace(validationTask); frozen != nil {
			executedSubPath = frozen.SubPath
		}
	}
	policyDigest := pocExecutionPolicyDigestForSubPathWithCatalog(scan, executedSubPath, r.VerificationProfileCatalog)
	if rejected := preflightControllerPoCVerification(scan, finding, poc, policyDigest); rejected != nil {
		return false, rejected, nil
	}
	commitSHA := strings.TrimSpace(finding.CommitSHA)
	image := effectivePoCVerificationImage(scan)
	bindings := r.resolvePoCVerifyExecutionBindings(scan, image)
	if bindings.dependencyResolution != nil {
		if depErrMsg := validateRepositoryScanDependencyResolutionSpec(bindings.dependencyResolution); depErrMsg != "" {
			return false, &security.ValidationPoCVerification{
				Status:       pocVerifyStatusSkipped,
				Harness:      poc.Harness,
				CommitSHA:    commitSHA,
				PolicyDigest: policyDigest,
				Reason:       depErrMsg,
			}, nil
		}
		depPending, depDigest, depProblem, depErr := r.ensureDependencyBundleResolvedWithSubPath(ctx, scan, bindings.dependencyResolution, pocVerifyPhasePoC, commitSHA, executedSubPath, false)
		if depErr != nil {
			return false, nil, depErr
		}
		if depProblem != "" {
			return false, &security.ValidationPoCVerification{
				Status:       pocVerifyStatusSkipped,
				Harness:      poc.Harness,
				CommitSHA:    commitSHA,
				PolicyDigest: policyDigest,
				Reason:       depProblem,
			}, nil
		}
		if depPending {
			return true, nil, nil
		}
		bindings.dependencyDigest = depDigest
	}

	pocTask, problem, err := r.ensurePoCVerifyTask(ctx, scan, validationTask, finding, pocVerifyPhasePoC, commitSHA, image, poc.Command, bindings)
	if err != nil {
		return false, nil, err
	}
	if problem != "" {
		return false, &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			CommitSHA:    commitSHA,
			PolicyDigest: policyDigest,
			Reason:       problem,
		}, nil
	}
	if !pocTask.Status.Phase.IsTerminal() {
		return true, nil, nil
	}
	if pocTask.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		return false, &security.ValidationPoCVerification{
			Status:       pocVerifyStatusSkipped,
			Harness:      poc.Harness,
			CommitSHA:    commitSHA,
			PolicyDigest: policyDigest,
			PoCTaskName:  pocTask.Name,
			Reason:       "controller PoC verification task was cancelled",
		}, nil
	}
	executed, triggered, skipReason, failReason, err := r.evaluatePoCTaskOutcome(ctx, pocTask, poc)
	if err != nil {
		return false, nil, err
	}
	result := &security.ValidationPoCVerification{
		Status:       pocVerifyStatusVerified,
		Harness:      poc.Harness,
		CommitSHA:    commitSHA,
		PolicyDigest: policyDigest,
		PoCTaskName:  pocTask.Name,
		PoCTriggered: &triggered,
	}
	if !executed {
		result.Status = pocVerifyStatusSkipped
		if skipReason != "" {
			result.Reason = skipReason
		} else {
			result.Reason = "controller PoC verification pod did not execute cleanly"
		}
		return false, result, nil
	}
	if !triggered {
		result.Status = pocVerifyStatusFailed
		if pocTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
			result.Reason = "PoC command exited 0 on vulnerable commit instead of reproducing the failure"
		} else if failReason != "" {
			result.Reason = failReason
		} else {
			result.Reason = "PoC command did not exit with the expected non-zero code on vulnerable commit"
		}
		return false, result, nil
	}

	if strings.TrimSpace(poc.ControlCommand) != "" {
		return r.evaluateControllerPoCControlStep(ctx, scan, validationTask, finding, poc, commitSHA, image, bindings, result)
	}

	return false, result, nil
}

func (r *RepositoryScanReconciler) evaluatePoCTaskOutcome(
	ctx context.Context,
	pocTask *corev1alpha1.Task,
	poc *security.ValidationPoC,
) (bool, bool, string, string, error) {
	if pocTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		ran, err := r.pocTaskWorkerPodExecutedWithExitCode(ctx, pocTask, 0)
		return ran, false, "", "", err
	}
	if pocTask.Status.Phase != corev1alpha1.TaskPhaseFailed || pocTaskMessageHasDisallowedFailureReason(pocTask) {
		return false, false, "", "", nil
	}
	exitCode, ran, err := r.pocTaskWorkerPodExitCode(ctx, pocTask)
	if err != nil {
		return false, false, "", "", err
	}
	if ran && isPoCHarnessUnavailableExitCode(poc.Harness, exitCode) {
		return false, false, "", "", nil
	}
	triggered := ran && pocExitCodeMatches(exitCode, poc.Harness, poc.ExpectedExitCode)
	if !triggered || !strings.EqualFold(strings.TrimSpace(poc.Harness), security.PoCHarnessCargoTest) {
		return ran, triggered, "", "", nil
	}
	assessment, assertErr := r.assessCargoPoCTaskResult(ctx, pocTask, poc.Command, false, exitCode)
	if assertErr != nil {
		return false, false, "", "", assertErr
	}
	if assessment.Classification == security.VerificationFailureClassMissingDeps || assessment.Classification == security.VerificationFailureClassUnavailable {
		return false, false, assessment.Message, "", nil
	}
	failReason := ""
	if !assessment.ValidAssertionProof && strings.TrimSpace(assessment.Message) != "" {
		failReason = fmt.Sprintf("Cargo PoC verification rejected (%s): %s", assessment.Classification, assessment.Message)
	}
	return ran, assessment.ValidAssertionProof, "", failReason, nil
}

func (r *RepositoryScanReconciler) assessCargoPoCTaskResult(ctx context.Context, task *corev1alpha1.Task, command string, succeeded bool, exitCode int) (security.VerificationExitAssessment, error) {
	if r.ResultStore == nil || task == nil || task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return security.VerificationExitAssessment{
			Classification: security.VerificationFailureClassUnavailable,
			Message:        "cargo PoC verification result output is unavailable",
		}, nil
	}
	raw, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	if err != nil {
		return security.VerificationExitAssessment{}, fmt.Errorf("read PoC verification task %s result: %w", task.Name, err)
	}
	return security.ClassifyVerificationExit(security.VerificationExitInput{
		Harness:     security.PoCHarnessCargoTest,
		Command:     command,
		Succeeded:   succeeded,
		ExitCode:    &exitCode,
		TaskMessage: task.Status.Message,
		Stdout:      string(raw),
	}), nil
}

func (r *RepositoryScanReconciler) evaluateControllerPoCControlStep(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	validationTask *corev1alpha1.Task,
	finding *store.Finding,
	poc *security.ValidationPoC,
	commitSHA string,
	image string,
	bindings pocVerifyExecutionBindings,
	result *security.ValidationPoCVerification,
) (bool, *security.ValidationPoCVerification, error) {
	controlTask, problem, err := r.ensurePoCVerifyTask(ctx, scan, validationTask, finding, pocVerifyPhaseControl, commitSHA, image, poc.ControlCommand, bindings)
	if err != nil {
		return false, nil, err
	}
	if problem != "" {
		result.Status = pocVerifyStatusSkipped
		result.Reason = problem
		return false, result, nil
	}
	if !controlTask.Status.Phase.IsTerminal() {
		return true, nil, nil
	}
	result.ControlTaskName = controlTask.Name
	if controlTask.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		result.Status = pocVerifyStatusSkipped
		result.Reason = "PoC benign control verification task was cancelled"
		return false, result, nil
	}
	controlPassed := false
	controlExecuted := false
	controlSkipReason := ""
	if controlTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		ran, err := r.pocTaskWorkerPodExecutedWithExitCode(ctx, controlTask, 0)
		if err != nil {
			return false, nil, err
		}
		controlExecuted = ran
		controlPassed = ran
		if ran && strings.EqualFold(strings.TrimSpace(poc.Harness), security.PoCHarnessCargoTest) {
			assessment, assessErr := r.assessCargoPoCTaskResult(ctx, controlTask, poc.ControlCommand, true, 0)
			if assessErr != nil {
				return false, nil, assessErr
			}
			if assessment.Classification == security.VerificationFailureClassMissingDeps || assessment.Classification == security.VerificationFailureClassUnavailable {
				controlExecuted = false
				controlPassed = false
				controlSkipReason = assessment.Message
			} else {
				controlPassed = assessment.Classification == security.VerificationFailureClassPassed
			}
		}
	} else if controlTask.Status.Phase == corev1alpha1.TaskPhaseFailed && !pocTaskMessageHasDisallowedFailureReason(controlTask) {
		exitCode, ran, err := r.pocTaskWorkerPodExitCode(ctx, controlTask)
		if err != nil {
			return false, nil, err
		}
		controlExecuted = ran && !isPoCHarnessUnavailableExitCode(poc.Harness, exitCode)
		if controlExecuted && strings.EqualFold(strings.TrimSpace(poc.Harness), security.PoCHarnessCargoTest) {
			assessment, assessErr := r.assessCargoPoCTaskResult(ctx, controlTask, poc.ControlCommand, false, exitCode)
			if assessErr != nil {
				return false, nil, assessErr
			}
			if assessment.Classification == security.VerificationFailureClassMissingDeps || assessment.Classification == security.VerificationFailureClassUnavailable {
				controlExecuted = false
				controlSkipReason = assessment.Message
			}
		}
	}
	if !controlExecuted {
		result.Status = pocVerifyStatusSkipped
		if controlSkipReason != "" {
			result.Reason = controlSkipReason
		} else {
			result.Reason = "PoC benign control verification pod did not execute cleanly"
		}
		return false, result, nil
	}
	result.ControlPassed = &controlPassed
	if !controlPassed {
		result.Status = pocVerifyStatusFailed
		result.Reason = "PoC benign control command failed on the pinned commit"
		return false, result, nil
	}
	return false, result, nil
}

func isPoCHarnessUnavailableExitCode(harness string, exitCode int) bool {
	return strings.EqualFold(strings.TrimSpace(harness), security.PoCHarnessPytest) && exitCode > 1
}

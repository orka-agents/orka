package security

import (
	"encoding/json"
	"strings"
)

const (
	VerificationFailureClassPassed          = "passed"
	VerificationFailureClassAssertionFailed = "assertion_failed"
	VerificationFailureClassBuildFailed     = "build_failed"
	VerificationFailureClassMissingDeps     = "missing_dependencies"
	VerificationFailureClassZeroTests       = "zero_tests"
	VerificationFailureClassTimeout         = "timeout"
	VerificationFailureClassOOMKilled       = "oom_killed"
	VerificationFailureClassUnavailable     = "unavailable"
	VerificationFailureClassSetupFailed     = "setup_failed"
	VerificationFailureClassCancelled       = "cancelled"
	VerificationFailureClassInfraFailed     = "infra_failed"
	VerificationFailureClassUnknownNonZero  = "unknown_nonzero"
	VerificationBackendConfinedK8sJob       = "confined_k8s_job"
	VerificationBackendEnvtestK8sJob        = "envtest_k8s_job"
	VerificationBackendDisposableRemote     = "disposable_remote_vm"
	maxVerificationPhaseMessageBytes        = 512
	maxVerificationTestIdentityBytes        = 256
	maxVerificationOutputSampleEvents       = 4096
	verificationUnavailableExitCode         = 125
	verificationShellCommandNotExecutable   = 126
	verificationShellCommandNotFound        = 127
	verificationExitCodeSignalThreshold     = 128
	verificationExitCodeSIGKILL             = 137
	verificationExitCodeSIGTERM             = 143
	verificationPytestUsageErrorExitCode    = 4
	verificationPytestNoTestsExitCode       = 5
	verificationPytestInterruptedExitCode   = 2
	verificationPytestInternalErrorExitCode = 3
	verificationGoTestBuildFailureExitCode  = 2
)

type VerificationPhaseEvidence struct {
	Phase               string `json:"phase"`
	TaskName            string `json:"taskName,omitempty"`
	CommitSHA           string `json:"commitSha,omitempty"`
	SubPath             string `json:"subPath,omitempty"`
	Backend             string `json:"backend,omitempty"`
	Profile             string `json:"profile,omitempty"`
	Image               string `json:"image,omitempty"`
	DependencyDigest    string `json:"dependencyDigest,omitempty"`
	Platform            string `json:"platform,omitempty"`
	TestIdentity        string `json:"testIdentity,omitempty"`
	Command             string `json:"command,omitempty"`
	ExitCode            *int   `json:"exitCode,omitempty"`
	TerminationReason   string `json:"terminationReason,omitempty"`
	Classification      string `json:"classification"`
	TestsExecuted       *int   `json:"testsExecuted,omitempty"`
	TestsFailed         *int   `json:"testsFailed,omitempty"`
	ValidAssertionProof bool   `json:"validAssertionProof,omitempty"`
	Message             string `json:"message,omitempty"`
}

type VerificationExitInput struct {
	Harness           string
	Command           string
	Succeeded         bool
	Cancelled         bool
	ExitCode          *int
	TerminationReason string
	TaskMessage       string
	Stdout            string
}

type VerificationExitAssessment struct {
	Classification      string
	ValidAssertionProof bool
	TestsExecuted       *int
	TestsFailed         *int
	TestIdentity        string
	Message             string
}

func ClassifyVerificationExit(input VerificationExitInput) VerificationExitAssessment {
	if env, matched := classifyVerificationEnvironmentFailure(input); matched {
		return env
	}
	harness := strings.ToLower(strings.TrimSpace(input.Harness))
	if harness == "" {
		harness = inferVerificationHarnessFromCommand(input.Command)
	}
	if harness == PoCHarnessGoTest && strings.TrimSpace(input.Stdout) != "" {
		if parsed, ok := classifyGoTestJSONOutput(input.Stdout, input.Succeeded, input.ExitCode); ok {
			return parsed
		}
	}
	if looksLikeMissingDependencies(input.Stdout) || looksLikeMissingDependencies(input.TaskMessage) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "verification could not run because dependencies are missing in the offline environment",
		}
	}
	if input.Succeeded {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassPassed,
			Message:        "verification command succeeded",
		}
	}
	if input.ExitCode == nil {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        "verification task failed without a recorded container exit code",
		}
	}
	return classifyNonZeroVerificationExit(harness, *input.ExitCode)
}

func classifyVerificationEnvironmentFailure(input VerificationExitInput) (VerificationExitAssessment, bool) {
	if input.Cancelled {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassCancelled,
			Message:        "verification task was cancelled",
		}, true
	}
	if strings.EqualFold(strings.TrimSpace(input.TerminationReason), "OOMKilled") ||
		strings.Contains(input.TaskMessage, "OOMKilled") {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassOOMKilled,
			Message:        "verification container was OOMKilled",
		}, true
	}
	msgLower := strings.ToLower(strings.TrimSpace(input.TaskMessage))
	if strings.Contains(msgLower, "deadlineexceeded") || strings.Contains(msgLower, "timed out") || strings.Contains(msgLower, "timeout") {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassTimeout,
			Message:        "verification task timed out",
		}, true
	}
	if strings.Contains(msgLower, "reason=starterror") ||
		strings.Contains(msgLower, "reason=containercannotrun") ||
		strings.Contains(msgLower, "evicted") ||
		strings.Contains(msgLower, "confinement failed") {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        truncateUTF8(singleLine(input.TaskMessage), maxVerificationPhaseMessageBytes),
		}, true
	}
	return VerificationExitAssessment{}, false
}

func classifyNonZeroVerificationExit(harness string, code int) VerificationExitAssessment {
	switch {
	case code == verificationUnavailableExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassUnavailable,
			Message:        "verification runtime reported environment unavailable (exit 125)",
		}
	case code == verificationShellCommandNotExecutable || code == verificationShellCommandNotFound:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "verification command could not be started or found in the container",
		}
	case code == verificationExitCodeSIGKILL:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassOOMKilled,
			Message:        "verification container was killed with SIGKILL (exit 137)",
		}
	case code == verificationExitCodeSIGTERM:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassTimeout,
			Message:        "verification container was terminated with SIGTERM (exit 143)",
		}
	case code >= verificationExitCodeSignalThreshold:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        "verification container exited due to a signal",
		}
	case code == 0:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        "verification task failed despite container exit code 0",
		}
	}

	switch harness {
	case PoCHarnessPytest:
		return classifyPytestExitCode(code)
	case PoCHarnessGoTest:
		if code == verificationGoTestBuildFailureExitCode {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassBuildFailed,
				Message:        "go test exited with code 2 (build, vet, or setup failure)",
			}
		}
		if code == 1 {
			return VerificationExitAssessment{
				Classification:      VerificationFailureClassAssertionFailed,
				ValidAssertionProof: true,
				Message:             "go test exited with code 1 (test assertion failure)",
			}
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "go test exited with non-assertion status",
		}
	default:
		if code == 1 {
			return VerificationExitAssessment{
				Classification:      VerificationFailureClassAssertionFailed,
				ValidAssertionProof: true,
				Message:             "verification command exited with code 1",
			}
		}
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassUnknownNonZero,
			ValidAssertionProof: false,
			Message:             "verification command exited with non-zero status outside standard assertion failure",
		}
	}
}

func classifyPytestExitCode(code int) VerificationExitAssessment {
	switch code {
	case 1:
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: true,
			Message:             "pytest exited with code 1 (test assertion failure)",
		}
	case verificationPytestNoTestsExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			Message:        "pytest collected zero matching tests (exit 5)",
		}
	case verificationPytestInterruptedExitCode, verificationPytestInternalErrorExitCode, verificationPytestUsageErrorExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "pytest failed before test assertions ran (collection/usage/internal error)",
		}
	default:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "pytest exited with non-assertion error code",
		}
	}
}

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

func classifyGoTestJSONOutput(stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
	parsedEvents := 0
	testsRun := 0
	testsFailed := 0
	buildFailed := false
	missingDeps := false
	var firstFailedTest string
	var firstRunTest string

	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			if looksLikeMissingDependencies(trimmed) {
				missingDeps = true
			}
			continue
		}
		var ev goTestJSONEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
			continue
		}
		if ev.Action == "" {
			continue
		}
		parsedEvents++
		if parsedEvents > maxVerificationOutputSampleEvents {
			break
		}
		if looksLikeMissingDependencies(ev.Output) {
			missingDeps = true
		}
		switch ev.Action {
		case "build-fail":
			buildFailed = true
		case "run":
			if ev.Test != "" {
				testsRun++
				if firstRunTest == "" {
					firstRunTest = formatGoTestIdentity(ev.Package, ev.Test)
				}
			}
		case "fail":
			if ev.Test != "" {
				testsFailed++
				if firstFailedTest == "" {
					firstFailedTest = formatGoTestIdentity(ev.Package, ev.Test)
				}
			} else if testsRun == 0 {
				buildFailed = true
			}
		}
	}

	if parsedEvents == 0 {
		return VerificationExitAssessment{}, false
	}

	runCount := testsRun
	failCount := testsFailed
	identity := firstFailedTest
	if identity == "" {
		identity = firstRunTest
	}

	if missingDeps {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test could not resolve dependencies in the offline environment",
		}, true
	}
	if buildFailed {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test failed during build or setup before test assertions ran",
		}, true
	}
	if testsFailed > 0 && !succeeded {
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: true,
			TestsExecuted:       &runCount,
			TestsFailed:         &failCount,
			TestIdentity:        identity,
			Message:             "go test recorded failing test assertions",
		}, true
	}
	if testsRun == 0 {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test executed zero matching tests",
		}, true
	}
	if succeeded {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassPassed,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test assertions passed",
		}, true
	}
	if exitCode != nil && *exitCode == verificationGoTestBuildFailureExitCode {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test exited with code 2 without failing test assertions",
		}, true
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassSetupFailed,
		TestsExecuted:  &runCount,
		TestsFailed:    &failCount,
		TestIdentity:   identity,
		Message:        "go test failed without recording a failing test assertion",
	}, true
}

func formatGoTestIdentity(pkg, testName string) string {
	pkg = strings.TrimSpace(pkg)
	testName = strings.TrimSpace(testName)
	var out string
	switch {
	case pkg != "" && testName != "":
		out = pkg + "::" + testName
	case testName != "":
		out = testName
	default:
		out = pkg
	}
	return truncateUTF8(singleLine(out), maxVerificationTestIdentityBytes)
}

func inferVerificationHarnessFromCommand(command string) string {
	fields := strings.Fields(strings.TrimSpace(command))
	if len(fields) == 0 {
		return ""
	}
	if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" {
		return PoCHarnessGoTest
	}
	if fields[0] == "pytest" || (len(fields) >= 3 && (fields[0] == "python" || fields[0] == "python3") && fields[1] == "-m" && fields[2] == "pytest") {
		return PoCHarnessPytest
	}
	return ""
}

func looksLikeMissingDependencies(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"module lookup disabled by goproxy=off",
		"inconsistent vendoring",
		"cannot find package",
		"missing go.sum entry",
		"go.mod file not found",
		"no required module provides package",
		"failed to select a version for the requirement",
		"no matching package named",
		"failed to get `",
		"cannot find module",
		"modulenotfounderror",
		"importerror:",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

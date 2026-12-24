package security

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strconv"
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
	maxVerificationPhaseMessageBytes        = 512
	maxVerificationTestIdentityBytes        = 256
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
	verificationGoTestBuildFailAction       = "build-fail"
	verificationGoTestBuildOutputAction     = "build-output"
	verificationPytestSkippedLabel          = "skipped"
	verificationPytestErrorLabel            = "error"
	verificationCargoTestExitCode           = 101
	verificationCargoTestNoSummaryMessage   = "cargo test succeeded without any test result summary"
	verificationTestSubcommand              = "test"
	minDefectExitCode                       = 10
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
	RequireTestPass   bool
	ExpectedExitCode  int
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
	if !input.Succeeded {
		if input.ExitCode == nil {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassInfraFailed,
				Message:        "verification task failed without a recorded container exit code",
			}
		}
		if term, matched := classifyTerminalExitCode(*input.ExitCode); matched {
			return term
		}
	}
	if hasTruncatedVerificationLogMarker(input.Stdout) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "verification log output was truncated before classification completed",
		}
	}
	harness := strings.ToLower(strings.TrimSpace(input.Harness))
	if harness == "" {
		harness = directTestHarness(input.Command)
	}
	script := harness == "" || harness == PoCHarnessShell
	if !input.Succeeded && (looksLikeMissingDependencies(input.TaskMessage) ||
		(harness != PoCHarnessCargoTest && looksLikeUnattributedMissingDependencies(input.Stdout)) ||
		(script && looksLikeUnattributedCargoMissingDependencies(input.Stdout))) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "verification could not run because dependencies are missing in the offline environment",
		}
	}
	if script {
		if input.Succeeded {
			return classifyScriptSuccess(input)
		}
		return classifyScriptFailure(input, harness == PoCHarnessShell)
	}
	if parsed, ok := classifyVerificationHarnessOutput(harness, input); ok {
		return parsed
	}
	if !input.Succeeded {
		return classifyNonZeroVerificationExit(harness, *input.ExitCode)
	}
	if strings.TrimSpace(input.Stdout) == "" {
		return missingTestEvidence(harness)
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassSetupFailed,
		Message:        harness + " succeeded without recognized passing test output",
	}
}

func classifyScriptSuccess(input VerificationExitInput) VerificationExitAssessment {
	input.RequireTestPass = false
	for _, harness := range []string{PoCHarnessGoTest, PoCHarnessPytest, PoCHarnessCargoTest} {
		if harness == PoCHarnessCargoTest && !showsCargoTestRun(input.Stdout) {
			continue
		}
		if parsed, ok := classifyVerificationHarnessOutput(harness, input); ok && parsed.Classification != VerificationFailureClassPassed {
			return parsed
		}
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassPassed,
		Message:        "verification command succeeded",
	}
}

func isDefectExitCode(code int) bool {
	return code >= minDefectExitCode && code < verificationUnavailableExitCode && code != verificationCargoTestExitCode
}

func classifyScriptFailure(input VerificationExitInput, poc bool) VerificationExitAssessment {
	code := *input.ExitCode
	declaredDefect := poc && code == input.ExpectedExitCode && isDefectExitCode(code)
	var proof, noFailure *VerificationExitAssessment
	for _, candidate := range []struct {
		harness  string
		exitCode int
	}{
		{PoCHarnessGoTest, 1},
		{PoCHarnessPytest, 1},
		{PoCHarnessCargoTest, verificationCargoTestExitCode},
	} {
		attempt := input
		attempt.ExitCode = &candidate.exitCode
		parsed, ok := classifyVerificationHarnessOutput(candidate.harness, attempt)
		if !ok {
			continue
		}
		switch parsed.Classification {
		case VerificationFailureClassBuildFailed, VerificationFailureClassMissingDeps:
			return parsed
		case VerificationFailureClassTimeout:
			if !declaredDefect {
				return parsed
			}
		case VerificationFailureClassSetupFailed:
			if !declaredDefect && scriptToolSetupFailed(candidate.harness, attempt) {
				return parsed
			}
			noFailure = cmp.Or(noFailure, &parsed)
		case VerificationFailureClassZeroTests:
			noFailure = cmp.Or(noFailure, &parsed)
		case VerificationFailureClassAssertionFailed:
			if parsed.ValidAssertionProof && proof == nil {
				proof = &parsed
			}
		}
	}
	switch {
	case proof != nil:
		return *proof
	case declaredDefect:
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: true,
			Message:             fmt.Sprintf("proof of concept exited with its declared defect exit code %d", code),
		}
	case poc:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message: fmt.Sprintf("script exited with code %d without a recognized failing test; a script must report the defect with an expected_exit_code between %d and 124 other than %d",
				code, minDefectExitCode, verificationCargoTestExitCode),
		}
	case code == 1 && noFailure != nil:
		return *noFailure
	case code == 1:
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: true,
			Message:             "verification command exited with code 1",
		}
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassUnknownNonZero,
		Message:        fmt.Sprintf("verification command exited with code %d without a recognized failing go test, pytest or cargo test result", code),
	}
}

func showsCargoTestRun(stdout string) bool {
	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSpace(stripANSIEscapes(line))
		if strings.HasPrefix(line, "test result:") || isCargoBuildFailureLine(line) || isCargoSetupFailureLine(line) ||
			(strings.HasPrefix(line, "error:") && looksLikeCargoMissingDependencies(line)) {
			return true
		}
	}
	return false
}

func scriptToolSetupFailed(harness string, attempt VerificationExitInput) bool {
	if harness == PoCHarnessCargoTest && !showsCargoTestRun(attempt.Stdout) {
		return false
	}
	attempt.Succeeded = true
	parsed, ok := classifyVerificationHarnessOutput(harness, attempt)
	return ok && parsed.Classification != VerificationFailureClassPassed && parsed.Classification != VerificationFailureClassZeroTests
}

func classifyNonZeroVerificationExit(harness string, code int) VerificationExitAssessment {
	switch {
	case harness == PoCHarnessPytest:
		return classifyPytestExitCode(code)
	case harness == PoCHarnessGoTest && code == verificationGoTestBuildFailureExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			Message:        "go test exited with code 2 (build, vet, or setup failure)",
		}
	case harness == PoCHarnessGoTest && code == 1:
		return missingTestEvidence(harness)
	case harness == PoCHarnessCargoTest && code == verificationCargoTestExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "cargo test exited with code 101 without structured failing test summary",
		}
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassSetupFailed,
		Message:        fmt.Sprintf("%s exited with non-assertion code %d", harness, code),
	}
}

func classifyTerminalExitCode(code int) (VerificationExitAssessment, bool) {
	switch {
	case code == verificationUnavailableExitCode:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassUnavailable,
			Message:        "verification runtime reported environment unavailable (exit 125)",
		}, true
	case code == verificationShellCommandNotExecutable || code == verificationShellCommandNotFound:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "verification command could not be started or found in the container",
		}, true
	case code == verificationExitCodeSIGKILL:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassOOMKilled,
			Message:        "verification container was killed with SIGKILL (exit 137)",
		}, true
	case code == verificationExitCodeSIGTERM:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassTimeout,
			Message:        "verification container was terminated with SIGTERM (exit 143)",
		}, true
	case code >= verificationExitCodeSignalThreshold:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        "verification container exited due to a signal",
		}, true
	case code == 0:
		return VerificationExitAssessment{
			Classification: VerificationFailureClassInfraFailed,
			Message:        "verification task failed despite container exit code 0",
		}, true
	default:
		return VerificationExitAssessment{}, false
	}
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

func missingTestEvidence(harness string) VerificationExitAssessment {
	return VerificationExitAssessment{
		Classification: VerificationFailureClassUnavailable,
		Message:        harness + " did not produce recognizable test evidence",
	}
}

func classifyPytestExitCode(code int) VerificationExitAssessment {
	switch code {
	case 1:
		return missingTestEvidence(PoCHarnessPytest)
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
	Action     string `json:"Action"`
	Package    string `json:"Package"`
	ImportPath string `json:"ImportPath"`
	Test       string `json:"Test"`
	Output     string `json:"Output"`
}

func isRecognizedGoTestJSONEvent(ev goTestJSONEvent) bool {
	switch ev.Action {
	case "start", "run", "pause", "cont", "pass", "bench", "fail", "output", "skip":
		return ev.Package != "" || ev.Test != ""
	case verificationGoTestBuildOutputAction, verificationGoTestBuildFailAction:
		return ev.ImportPath != "" || ev.Package != "" || ev.Output != ""
	default:
		return false
	}
}

type goTestJSONSummary struct {
	parsedEvents    int
	testsRun        int
	testsPassed     int
	testsFailed     int
	pkgTestsRun     map[string]int
	pkgTestsFailed  map[string]int
	activePackages  map[string]int
	activeTests     map[string]int
	packageFailed   bool
	pkgFailedNoTest bool
	buildFailed     bool
	missingDeps     bool
	timedOut        bool
	truncated       bool
	crashed         bool
	pkgCrashes      map[string]bool
	pkgCrashed      bool
	firstFailedTest string
	firstPassedTest string
	firstRunTest    string
}

func parseGoTestJSONSummary(stdout string) goTestJSONSummary {
	summary := goTestJSONSummary{
		pkgTestsRun:    map[string]int{},
		pkgTestsFailed: map[string]int{},
		activePackages: map[string]int{},
		activeTests:    map[string]int{},
		pkgCrashes:     map[string]bool{},
		truncated:      hasTruncatedVerificationLogMarker(stdout),
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			if looksLikeMissingDependencies(trimmed) {
				summary.missingDeps = true
			}
			if isGoTestRunnerTimeoutLine(trimmed) {
				summary.timedOut = true
			}
			continue
		}
		var ev goTestJSONEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || !strings.Contains(trimmed, `"Action"`) || !isRecognizedGoTestJSONEvent(ev) {
			continue
		}
		summary.parsedEvents++
		if (ev.Action == verificationGoTestBuildOutputAction || ev.Action == verificationGoTestBuildFailAction || ev.Test == "") && looksLikeMissingDependencies(ev.Output) {
			summary.missingDeps = true
		}
		if isGoTestRunnerTimeoutLine(ev.Output) {
			summary.timedOut = true
		}
		if ev.Action == "output" && isGoTestCrashLine(ev.Output) {
			summary.crashed = true
			if ev.Test == "" {
				summary.pkgCrashes[ev.Package] = true
			}
		}
		recordGoTestJSONEvent(&summary, ev)
	}
	return summary
}

func isGoTestRunnerTimeoutLine(line string) bool {
	return strings.HasPrefix(line, "panic: test timed out")
}

const goTestCrashMessage = "go test process crashed before a test could report a failure; run the crashing case in a subprocess so the test itself can fail"

func isGoTestCrashLine(line string) bool {
	return (strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ")) && !isGoTestRunnerTimeoutLine(line)
}

func recordGoTestJSONEvent(summary *goTestJSONSummary, ev goTestJSONEvent) {
	switch ev.Action {
	case verificationGoTestBuildFailAction:
		summary.buildFailed = true
	case "start":
		if ev.Package != "" {
			summary.activePackages[ev.Package]++
		}
	case "run":
		if ev.Test != "" {
			summary.testsRun++
			summary.pkgTestsRun[ev.Package]++
			summary.activeTests[goTestKey(ev.Package, ev.Test)]++
			if summary.firstRunTest == "" {
				summary.firstRunTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		}
	case "pass":
		if ev.Test != "" {
			summary.testsPassed++
			decrementActiveCount(summary.activeTests, goTestKey(ev.Package, ev.Test))
			if summary.firstPassedTest == "" {
				summary.firstPassedTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		} else if ev.Package != "" {
			decrementActiveCount(summary.activePackages, ev.Package)
			delete(summary.pkgTestsRun, ev.Package)
			delete(summary.pkgTestsFailed, ev.Package)
			delete(summary.pkgCrashes, ev.Package)
		}
	case "skip":
		if ev.Test != "" {
			decrementActiveCount(summary.activeTests, goTestKey(ev.Package, ev.Test))
		} else if ev.Package != "" {
			decrementActiveCount(summary.activePackages, ev.Package)
			delete(summary.pkgTestsRun, ev.Package)
			delete(summary.pkgTestsFailed, ev.Package)
			delete(summary.pkgCrashes, ev.Package)
		}
	case "fail":
		if ev.Test != "" {
			summary.testsFailed++
			summary.pkgTestsFailed[ev.Package]++
			decrementActiveCount(summary.activeTests, goTestKey(ev.Package, ev.Test))
			if summary.firstFailedTest == "" {
				summary.firstFailedTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		} else {
			summary.packageFailed = true
			summary.pkgCrashed = summary.pkgCrashed || summary.pkgCrashes[ev.Package]
			if ev.Package != "" {
				decrementActiveCount(summary.activePackages, ev.Package)
			}
			if summary.pkgTestsRun[ev.Package] == 0 {
				summary.buildFailed = true
			} else if summary.pkgTestsFailed[ev.Package] == 0 {
				summary.pkgFailedNoTest = true
			}
			delete(summary.pkgTestsRun, ev.Package)
			delete(summary.pkgTestsFailed, ev.Package)
			delete(summary.pkgCrashes, ev.Package)
		}
	}
}

func goTestKey(pkg, testName string) string {
	return pkg + "\x00" + testName
}

func decrementActiveCount(counts map[string]int, key string) {
	if counts[key] > 1 {
		counts[key]--
		return
	}
	delete(counts, key)
}

func classifyGoTestJSONOutput(stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
	summary := parseGoTestJSONSummary(stdout)
	if summary.parsedEvents == 0 {
		return VerificationExitAssessment{}, false
	}

	runCount := summary.testsRun
	failCount := summary.testsFailed
	result := VerificationExitAssessment{
		TestsExecuted: &runCount,
		TestsFailed:   &failCount,
		TestIdentity:  cmp.Or(summary.firstFailedTest, summary.firstPassedTest, summary.firstRunTest),
	}
	switch {
	case summary.missingDeps:
		result.Classification = VerificationFailureClassMissingDeps
		result.Message = "go test could not resolve dependencies in the offline environment"
	case summary.timedOut:
		result.Classification = VerificationFailureClassTimeout
		result.Message = "go test timed out before completing test execution"
	case summary.buildFailed:
		result.Classification = VerificationFailureClassBuildFailed
		result.Message = "go test failed during build or setup before test assertions ran"
	case !summary.truncated && summary.crashed && summary.packageFailed && len(summary.activeTests) > 0:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = goTestCrashMessage
	case !summary.truncated && summary.pkgCrashed:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "go test process crashed outside a test, so its failures are not evidence"
	case summary.truncated || len(summary.activeTests) > 0 || len(summary.activePackages) > 0:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "go test JSON stream was truncated or ended with incomplete test or package execution"
	case summary.pkgFailedNoTest:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "go test recorded a package-level failure without a failing test assertion in that package"
	case summary.testsFailed > 0:
		result.Classification = VerificationFailureClassAssertionFailed
		result.Message = "go test recorded failing test assertions"
		result.ValidAssertionProof = !succeeded && exitCode != nil && *exitCode == 1
	case summary.testsRun == 0 || (succeeded && !summary.packageFailed && summary.testsPassed == 0):
		result.Classification = VerificationFailureClassZeroTests
		result.Message = "go test executed zero passing tests"
	case summary.packageFailed:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "go test recorded a package-level failure without a failing test assertion"
	case succeeded:
		result.Classification = VerificationFailureClassPassed
		result.Message = "go test assertions passed"
	case exitCode != nil && *exitCode == verificationGoTestBuildFailureExitCode:
		result.Classification = VerificationFailureClassBuildFailed
		result.Message = "go test exited with code 2 without failing test assertions"
	default:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "go test failed without recording a failing test assertion"
	}
	return result, true
}

type plainGoTestScanState struct {
	sawNoTests     bool
	sawExecutedPkg bool
	sawVerbosePass bool
	sawVerboseSkip bool
	sawFail        bool
	sawTestFailure bool
	sawBuildFail   bool
	sawSetupFail   bool
	sawMissingDeps bool
	sawTimeout     bool
	sawCrash       bool
}

func scanPlainGoTestOutput(stdout string, succeeded bool) plainGoTestScanState {
	var s plainGoTestScanState
	crashPending := false
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{") {
			continue
		}
		if isGoTestRunnerTimeoutLine(line) {
			s.sawTimeout = true
		}
		switch {
		case isGoTestCrashLine(line) && !strings.Contains(line, "[recovered"):
			crashPending = true
		case crashPending && strings.Contains(line, "[recovered"):
			crashPending = false
		case crashPending && strings.HasPrefix(line, "goroutine "):
			s.sawCrash = true
			crashPending = false
		}
		if !succeeded && looksLikeMissingDependencies(trimmed) {
			s.sawMissingDeps = true
		} else if succeeded && isPlainGoRunnerMissingDepLine(trimmed) {
			s.sawMissingDeps = true
		}
		if isGoToolchainCompatibilityLine(trimmed) {
			s.sawSetupFail = true
		}
		if strings.HasPrefix(trimmed, "FAIL\t") || strings.HasPrefix(trimmed, "FAIL ") {
			if strings.Contains(trimmed, "[build failed]") || strings.Contains(trimmed, "[setup failed]") {
				s.sawBuildFail = true
			} else {
				s.sawFail = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "--- FAIL: ") {
			s.sawTestFailure = true
			s.sawFail = true
			continue
		}
		if trimmed == "FAIL" {
			s.sawFail = true
			continue
		}
		if strings.Contains(trimmed, "[no tests to run]") || strings.Contains(trimmed, "[no test files]") || strings.Contains(trimmed, "testing: warning: no tests to run") {
			s.sawNoTests = true
			continue
		}
		if strings.HasPrefix(trimmed, "--- PASS:") {
			s.sawVerbosePass = true
			s.sawExecutedPkg = true
			continue
		}
		if strings.HasPrefix(trimmed, "--- SKIP:") {
			s.sawVerboseSkip = true
			continue
		}
		if strings.HasPrefix(trimmed, "ok\t") || strings.HasPrefix(trimmed, "ok ") {
			s.sawExecutedPkg = true
		}
	}
	s.sawCrash = s.sawCrash || crashPending
	return s
}

func classifyPlainGoTestOutput(input VerificationExitInput) (VerificationExitAssessment, bool) {
	s := scanPlainGoTestOutput(input.Stdout, input.Succeeded)
	if s.sawTimeout {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassTimeout,
			Message:        "go test timed out before completing test execution",
		}, true
	}
	if s.sawMissingDeps {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "go test could not resolve dependencies in the offline environment",
		}, true
	}
	if s.sawBuildFail {
		msg := "go test failed during build or setup before test assertions ran"
		if input.Succeeded {
			msg = "go test reported build or setup failure despite a zero exit status"
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			Message:        msg,
		}, true
	}
	if s.sawSetupFail {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "go test failed due to incompatible local Go toolchain version",
		}, true
	}
	if !input.Succeeded {
		if s.sawTestFailure && !s.sawCrash && input.ExitCode != nil {
			return VerificationExitAssessment{
				Classification:      VerificationFailureClassAssertionFailed,
				ValidAssertionProof: *input.ExitCode == 1,
				Message:             "go test recorded a failing test",
			}, true
		}
		if !s.sawFail && (s.sawExecutedPkg || s.sawNoTests || s.sawVerboseSkip) {
			return VerificationExitAssessment{
				Classification:      VerificationFailureClassSetupFailed,
				ValidAssertionProof: false,
				Message:             "go test exited non-zero without recording a failing test assertion",
			}, true
		}
		if s.sawCrash && s.sawFail {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassSetupFailed,
				Message:        goTestCrashMessage,
			}, true
		}
		return VerificationExitAssessment{}, false
	}
	if s.sawFail {
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: false,
			Message:             "go test reported failing tests despite a zero exit status",
		}, true
	}
	if (s.sawNoTests && !s.sawExecutedPkg) || (s.sawVerboseSkip && !s.sawVerbosePass) {
		zero := 0
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &zero,
			TestsFailed:    &zero,
			Message:        "go test executed zero passing tests",
		}, true
	}
	if input.RequireTestPass && s.sawExecutedPkg && !s.sawVerbosePass {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassUnavailable,
			Message:        "go test output does not show which tests ran, so skipped tests cannot be ruled out; add -json to the command",
		}, true
	}
	if s.sawExecutedPkg || s.sawVerbosePass {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassPassed,
			Message:        "go test assertions passed",
		}, true
	}
	return VerificationExitAssessment{}, false
}

type pytestSummaryCounts struct {
	passed     int
	failed     int
	errors     int
	skipped    int
	xfailed    int
	xpassed    int
	deselected int
	noTestsRan bool
}

func classifyPytestOutput(stdout string, singleRun, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
	var lastSummary pytestSummaryCounts
	sawSummary := false
	anyZeroTests := false
	anyErrors := 0
	anyFailed := 0
	totalExecuted := 0
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, " in ") {
			continue
		}
		counts, ok := parsePytestSummaryCounts(trimmed)
		if !ok {
			continue
		}
		if singleRun {
			anyZeroTests, anyErrors, anyFailed, totalExecuted = false, 0, 0, 0
		}
		sawSummary = true
		lastSummary = counts
		if counts.passed == 0 && counts.failed == 0 && counts.errors == 0 && counts.xpassed == 0 {
			anyZeroTests = true
		}
		anyErrors += counts.errors
		anyFailed += counts.failed
		totalExecuted += counts.passed + counts.failed + counts.xfailed + counts.xpassed
	}
	if !sawSummary {
		return VerificationExitAssessment{}, false
	}
	executed := totalExecuted
	failedTotal := anyFailed
	if !succeeded && looksLikeMissingDependencies(stdout) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			TestsExecuted:  &executed,
			TestsFailed:    &failedTotal,
			Message:        "pytest failed due to missing offline Python dependencies",
		}, true
	}
	if anyErrors > 0 {
		msg := "pytest reported setup or collection errors"
		if succeeded {
			msg = "pytest reported setup or collection errors despite a zero exit status"
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failedTotal,
			Message:        msg,
		}, true
	}
	if anyFailed > 0 {
		validProof := !succeeded && exitCode != nil && *exitCode == 1
		msg := "pytest recorded failing test assertions"
		if succeeded {
			msg = "pytest reported failing tests despite a zero exit status"
		}
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: validProof,
			TestsExecuted:       &executed,
			TestsFailed:         &failedTotal,
			Message:             msg,
		}, true
	}
	if !succeeded {
		if exitCode != nil && *exitCode == verificationPytestNoTestsExitCode {
			return classifyPytestExitCode(*exitCode), true
		}
		if anyZeroTests {
			zero := 0
			return VerificationExitAssessment{
				Classification: VerificationFailureClassZeroTests,
				TestsExecuted:  &zero,
				TestsFailed:    &zero,
				Message:        "pytest completed without any passing test (no tests ran, or all selected tests skipped/deselected/expected-failed)",
			}, true
		}
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassSetupFailed,
			ValidAssertionProof: false,
			TestsExecuted:       &executed,
			TestsFailed:         &failedTotal,
			Message:             "pytest exited non-zero without recording a failing test assertion",
		}, true
	}
	if anyZeroTests || lastSummary.passed == 0 {
		zero := 0
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &zero,
			TestsFailed:    &zero,
			Message:        "pytest completed without any passing test (no tests ran, or all selected tests skipped/deselected/expected-failed)",
		}, true
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassPassed,
		TestsExecuted:  &executed,
		TestsFailed:    &failedTotal,
		Message:        "pytest assertions passed",
	}, true
}

func parsePytestSummaryCounts(line string) (pytestSummaryCounts, bool) {
	plain := stripANSIEscapes(line)
	if strings.HasPrefix(plain, "test result:") {
		return pytestSummaryCounts{}, false
	}
	cleaned := strings.Trim(plain, "= \t")
	beforeIn, afterIn, hasIn := strings.Cut(cleaned, " in ")
	if !hasIn || !isPytestSummaryDuration(afterIn) {
		return pytestSummaryCounts{}, false
	}
	var counts pytestSummaryCounts
	matched := false
	for part := range strings.SplitSeq(beforeIn, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if strings.EqualFold(item, "no tests ran") {
			counts.noTestsRan = true
			matched = true
			continue
		}
		number, label, _ := strings.Cut(item, " ")
		n, err := strconv.Atoi(number)
		if err != nil {
			return pytestSummaryCounts{}, false
		}
		if !applyPytestSummaryCount(&counts, strings.ToLower(strings.TrimSpace(label)), n) {
			return pytestSummaryCounts{}, false
		}
		matched = true
	}
	return counts, matched
}

func isPytestSummaryDuration(afterIn string) bool {
	fields := strings.Fields(afterIn)
	if len(fields) == 0 || !strings.HasSuffix(fields[0], "s") {
		return false
	}
	secs := strings.TrimSuffix(fields[0], "s")
	if _, err := strconv.ParseFloat(secs, 64); err != nil {
		return false
	}
	if len(fields) == 1 {
		return true
	}
	if len(fields) == 2 && strings.HasPrefix(fields[1], "(") && strings.HasSuffix(fields[1], ")") {
		return true
	}
	return false
}

func applyPytestSummaryCount(counts *pytestSummaryCounts, label string, n int) bool {
	switch label {
	case "passed":
		counts.passed += n
	case "failed", "subtests failed":
		counts.failed += n
	case verificationPytestErrorLabel, "errors":
		counts.errors += n
	case verificationPytestSkippedLabel:
		counts.skipped += n
	case "xfailed":
		counts.xfailed += n
	case "xpassed":
		counts.xpassed += n
	case "deselected":
		counts.deselected += n
	case "warning", "warnings", "rerun", "reruns", "subtests passed", "subtests skipped", "subtests xfailed":
		return true
	default:
		return false
	}
	return true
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

func classifyVerificationHarnessOutput(harness string, input VerificationExitInput) (VerificationExitAssessment, bool) {
	switch harness {
	case PoCHarnessCargoTest:
		return classifyCargoTestOutput(input.Stdout, input.Succeeded, input.ExitCode)
	case PoCHarnessGoTest:
		if strings.TrimSpace(input.Stdout) == "" {
			return VerificationExitAssessment{}, false
		}
		if parsed, ok := classifyGoTestJSONOutput(input.Stdout, input.Succeeded, input.ExitCode); ok {
			if parsed.Classification == VerificationFailureClassPassed || parsed.Classification == VerificationFailureClassAssertionFailed {
				if plain, plainOK := classifyPlainGoTestOutput(input); plainOK &&
					plain.Classification != VerificationFailureClassPassed {
					if parsed.Classification == VerificationFailureClassPassed ||
						plain.Classification == VerificationFailureClassBuildFailed ||
						plain.Classification == VerificationFailureClassSetupFailed ||
						plain.Classification == VerificationFailureClassTimeout ||
						plain.Classification == VerificationFailureClassMissingDeps {
						return plain, true
					}
				}
			}
			if parsed.Classification == VerificationFailureClassSetupFailed && input.Succeeded {
				if plain, plainOK := classifyPlainGoTestOutput(input); plainOK &&
					plain.Classification != VerificationFailureClassPassed &&
					plain.Classification != VerificationFailureClassSetupFailed {
					return plain, true
				}
			}
			return parsed, true
		}
		return classifyPlainGoTestOutput(input)
	case PoCHarnessPytest:
		if strings.TrimSpace(input.Stdout) == "" {
			return VerificationExitAssessment{}, false
		}
		return classifyPytestOutput(input.Stdout, directTestHarness(input.Command) == PoCHarnessPytest, input.Succeeded, input.ExitCode)
	default:
		return VerificationExitAssessment{}, false
	}
}

func hasTruncatedVerificationLogMarker(stdout string) bool {
	trimmed := strings.TrimRight(stdout, "\r\n")
	if trimmed == "[truncated]" {
		return true
	}
	return strings.HasSuffix(trimmed, "\n[truncated]")
}

func stripANSIEscapes(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func looksLikeUnattributedMissingDependencies(stdout string) bool {
	if strings.TrimSpace(stdout) == "" {
		return false
	}
	lines := strings.Split(stdout, "\n")
	cleaned := make([]string, len(lines))
	lastSummaryIdx := -1
	for i, line := range lines {
		cleaned[i] = stripANSIEscapes(line)
		if strings.HasPrefix(strings.TrimSpace(cleaned[i]), "test result:") {
			lastSummaryIdx = i
		}
	}
	sectionTrailers := findCargoSectionListTrailers(cleaned)
	inCargoCaptured := false
	for i, line := range cleaned {
		trimmed := strings.TrimSpace(line)
		if _, ok := parseCargoFailureStdoutSectionName(trimmed); ok {
			inCargoCaptured = true
			continue
		}
		if sectionTrailers[i] || i == lastSummaryIdx {
			inCargoCaptured = false
		}
		if inCargoCaptured || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			var ev goTestJSONEvent
			if err := json.Unmarshal([]byte(trimmed), &ev); err == nil && isRecognizedGoTestJSONEvent(ev) {
				if (ev.Action == verificationGoTestBuildOutputAction || ev.Action == verificationGoTestBuildFailAction || ev.Test == "") &&
					looksLikeMissingDependencies(ev.Output) {
					return true
				}
				continue
			}
		}
		if looksLikeMissingDependencies(trimmed) {
			return true
		}
	}
	return false
}

func looksLikeUnattributedCargoMissingDependencies(stdout string) bool {
	if strings.TrimSpace(stdout) == "" {
		return false
	}
	lines := strings.Split(stdout, "\n")
	cleaned := make([]string, len(lines))
	lastSummaryIdx := -1
	for i, line := range lines {
		cleaned[i] = stripANSIEscapes(line)
		if strings.HasPrefix(strings.TrimSpace(cleaned[i]), "test result:") {
			lastSummaryIdx = i
		}
	}
	sectionTrailers := findCargoSectionListTrailers(cleaned)
	inCargoCaptured := false
	for i, line := range cleaned {
		trimmed := strings.TrimSpace(line)
		if _, ok := parseCargoFailureStdoutSectionName(trimmed); ok {
			inCargoCaptured = true
			continue
		}
		if sectionTrailers[i] || i == lastSummaryIdx {
			inCargoCaptured = false
		}
		if inCargoCaptured || trimmed == "" {
			continue
		}
		if isCargoDiagnosticLine(trimmed) && looksLikeCargoMissingDependencies(trimmed) {
			return true
		}
	}
	return false
}

func isPlainGoRunnerMissingDepLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "go:") && !strings.HasPrefix(trimmed, "go ") {
		return false
	}
	return looksLikeMissingDependencies(trimmed)
}

func isGoToolchainCompatibilityLine(trimmed string) bool {
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, "invalid go version") || (strings.HasPrefix(lower, "go: ") &&
		(strings.Contains(lower, "requires go >=") || strings.Contains(lower, "gotoolchain=local")))
}

type cargoTestScanState struct {
	passedTotal                          int
	failedTotal                          int
	sawSummary                           bool
	buildFailed                          bool
	setupFailed                          bool
	missingDeps                          bool
	activeSuiteRunning                   bool
	pendingCargoProcessError             bool
	sawAbnormalProcessExit               bool
	sawUnexpectedProcessExit             bool
	firstFailedTest                      string
	passedTests                          map[string]bool
	pendingCompilerError                 bool
	inFailureSection                     bool
	inDocTestFailureSection              bool
	suiteSawPassingCompileFail           bool
	suiteDocTestFailedAfterCompilerError bool
}

func scanCargoTestOutput(stdout string) cargoTestScanState {
	state := cargoTestScanState{passedTests: map[string]bool{}}
	lines := strings.Split(stdout, "\n")
	cleaned := make([]string, len(lines))
	lastSummaryIdx := -1
	for i, line := range lines {
		cleaned[i] = stripANSIEscapes(line)
		if strings.HasPrefix(strings.TrimSpace(cleaned[i]), "test result:") {
			lastSummaryIdx = i
		}
	}
	sectionListTrailers := findCargoSectionListTrailers(cleaned)
	for i, line := range cleaned {
		trimmed := strings.TrimSpace(line)
		state.observeLine(line, trimmed, i == lastSummaryIdx, sectionListTrailers[i])
	}
	if state.pendingCompilerError || (state.suiteDocTestFailedAfterCompilerError && !state.suiteSawPassingCompileFail) {
		state.buildFailed = true
	}
	if state.activeSuiteRunning {
		state.setupFailed = true
	}
	return state
}

func findCargoSectionListTrailers(cleaned []string) []bool {
	trailers := make([]bool, len(cleaned))
	canReachSummary := false
	hasIndentedName := false
	sawBlankAfterNames := false
	for i := len(cleaned) - 1; i >= 0; i-- {
		raw := cleaned[i]
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "test result:") {
			canReachSummary = true
			hasIndentedName = false
			sawBlankAfterNames = false
			continue
		}
		if !canReachSummary {
			continue
		}
		if trimmed == "" {
			if hasIndentedName {
				sawBlankAfterNames = true
			}
			continue
		}
		if raw == "failures:" || raw == "successes:" {
			if hasIndentedName {
				trailers[i] = true
			}
			canReachSummary = false
			hasIndentedName = false
			sawBlankAfterNames = false
			continue
		}
		if !sawBlankAfterNames && strings.HasPrefix(raw, "    ") {
			hasIndentedName = true
			continue
		}
		canReachSummary = false
		hasIndentedName = false
		sawBlankAfterNames = false
	}
	return trailers
}

func (s *cargoTestScanState) observeLine(raw, trimmed string, isFinalSummary, isFailureListTrailer bool) {
	if name, ok := parseCargoFailureStdoutSectionName(trimmed); ok {
		s.inFailureSection = true
		s.inDocTestFailureSection = isCargoDocTestName(name) && !s.passedTests[name]
		return
	}
	if isFailureListTrailer {
		s.inFailureSection = false
		s.inDocTestFailureSection = false
	}
	if !s.inFailureSection && !s.activeSuiteRunning && isCargoSuiteStartLine(raw) {
		if s.pendingCompilerError {
			s.buildFailed = true
			s.pendingCompilerError = false
		}
		s.activeSuiteRunning = true
		s.inFailureSection = false
		s.inDocTestFailureSection = false
	}
	if !s.inFailureSection {
		s.observeOutsideFailureSectionLine(trimmed)
	} else if s.inDocTestFailureSection {
		if isCargoBuildFailureLine(trimmed) {
			s.buildFailed = true
		}
		if isCargoDocTestSetupFailureLine(trimmed) {
			s.setupFailed = true
		}
	}
	if strings.HasPrefix(trimmed, "error[E") {
		if s.inDocTestFailureSection {
			s.buildFailed = true
		} else if !s.inFailureSection {
			s.pendingCompilerError = true
		}
	}
	if name, ok := parseCargoPassedTestName(trimmed); ok && !s.inFailureSection {
		s.passedTests[name] = true
	}
	if isCargoPassingCompileFailLine(trimmed) {
		s.pendingCompilerError = false
		s.suiteSawPassingCompileFail = true
	}
	if name, ok := parseCargoFailedTestName(trimmed); ok {
		if !s.inFailureSection {
			delete(s.passedTests, cargoTestBaseName(name))
		}
		if s.firstFailedTest == "" {
			s.firstFailedTest = truncateUTF8(singleLine(name), maxVerificationTestIdentityBytes)
		}
		if s.pendingCompilerError && isCargoDocTestName(name) {
			s.suiteDocTestFailedAfterCompilerError = true
		}
		s.pendingCompilerError = false
	}
	if (!s.inFailureSection || isFinalSummary) && strings.HasPrefix(trimmed, "test result:") {
		s.observeSummary(trimmed)
	}
}

func (s *cargoTestScanState) observeOutsideFailureSectionLine(trimmed string) {
	if s.activeSuiteRunning {
		if strings.HasPrefix(trimmed, "Couldn't compile the test.") {
			s.buildFailed = true
		} else if isCargoDocTestSetupFailureLine(trimmed) {
			s.setupFailed = true
		} else if isCargoAbnormalExitLine(trimmed) {
			s.pendingCargoProcessError = true
			return
		} else if s.pendingCargoProcessError && trimmed == "Caused by:" {
			return
		} else if isCargoExplicitUnexpectedProcessExitLine(trimmed) ||
			(s.pendingCargoProcessError && isCargoUnexpectedProcessExitLine(trimmed)) {
			s.sawUnexpectedProcessExit = true
			s.activeSuiteRunning = false
			s.pendingCargoProcessError = false
		} else if trimmed != "" {
			s.pendingCargoProcessError = false
		}
		return
	}
	s.pendingCargoProcessError = false
	if isCargoDiagnosticLine(trimmed) && looksLikeCargoMissingDependencies(trimmed) {
		s.missingDeps = true
	}
	if isCargoBuildFailureLine(trimmed) {
		s.buildFailed = true
	} else if isCargoSetupFailureLine(trimmed) {
		s.setupFailed = true
	} else if isCargoUnexpectedProcessExitLine(trimmed) {
		s.sawUnexpectedProcessExit = true
	} else if isCargoAbnormalExitLine(trimmed) {
		s.sawAbnormalProcessExit = true
	} else if strings.HasPrefix(trimmed, "error:") {
		s.setupFailed = true
	}
}

func (s *cargoTestScanState) observeSummary(trimmed string) {
	s.sawSummary = true
	s.activeSuiteRunning = false
	s.pendingCargoProcessError = false
	s.inFailureSection = false
	s.inDocTestFailureSection = false
	p, f := parseCargoTestResultCounts(trimmed)
	s.passedTotal += p
	s.failedTotal += f
	if s.suiteDocTestFailedAfterCompilerError && !s.suiteSawPassingCompileFail {
		s.buildFailed = true
	}
	s.pendingCompilerError = false
	s.suiteSawPassingCompileFail = false
	s.suiteDocTestFailedAfterCompilerError = false
}

func classifyCargoTestOutput(stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
	state := scanCargoTestOutput(stdout)
	if state.missingDeps {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "cargo test failed due to missing offline crates or registry dependencies",
		}, true
	}
	if !state.sawSummary {
		if state.buildFailed {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassBuildFailed,
				Message:        "cargo test failed to compile crate or test target",
			}, true
		}
		if state.setupFailed {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassSetupFailed,
				Message:        "cargo test could not start test executable",
			}, true
		}
		if succeeded {
			zero := 0
			return VerificationExitAssessment{
				Classification: VerificationFailureClassZeroTests,
				TestsExecuted:  &zero,
				TestsFailed:    &zero,
				Message:        verificationCargoTestNoSummaryMessage,
			}, true
		}
		return VerificationExitAssessment{}, false
	}
	executed := state.passedTotal + state.failedTotal
	failed := state.failedTotal
	if state.buildFailed {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test failed to compile a test target",
		}, true
	}
	if state.setupFailed {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test could not start a test executable",
		}, true
	}
	if state.sawUnexpectedProcessExit {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test binary exited abnormally without completing test execution",
		}, true
	}
	if state.failedTotal > 0 {
		if state.firstFailedTest == "" {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassSetupFailed,
				TestsExecuted:  &executed,
				TestsFailed:    &failed,
				Message:        "cargo test reported a failed summary without a recognized failing test identity",
			}, true
		}
		validProof := !succeeded && exitCode != nil && *exitCode == verificationCargoTestExitCode
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: validProof,
			TestsExecuted:       &executed,
			TestsFailed:         &failed,
			TestIdentity:        state.firstFailedTest,
			Message:             "cargo test recorded failing test assertions",
		}, true
	}
	if state.sawAbnormalProcessExit {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test binary exited abnormally without recording a failing test assertion",
		}, true
	}
	if executed == 0 {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test executed zero tests",
		}, true
	}
	if succeeded {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassPassed,
			TestsExecuted:  &executed,
			TestsFailed:    &failed,
			Message:        "cargo test assertions passed",
		}, true
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassSetupFailed,
		TestsExecuted:  &executed,
		TestsFailed:    &failed,
		Message:        "cargo test failed without recording a failing test assertion",
	}, true
}

func isCargoSuiteStartLine(raw string) bool {
	rest, ok := strings.CutPrefix(raw, "running ")
	if !ok {
		return false
	}
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		return false
	}
	if _, err := strconv.Atoi(fields[0]); err != nil {
		return false
	}
	return fields[1] == verificationTestSubcommand || fields[1] == "tests"
}

func isCargoDocTestName(name string) bool {
	return strings.Contains(name, " - ") && strings.Contains(name, "(line ")
}

func parseCargoFailureStdoutSectionName(trimmed string) (string, bool) {
	rest, ok := strings.CutPrefix(trimmed, "---- ")
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(rest, " stdout ----")
	if !ok {
		return "", false
	}
	name = strings.TrimSpace(name)
	return name, name != ""
}

func isCargoPassingCompileFailLine(trimmed string) bool {
	if rest, ok := strings.CutPrefix(trimmed, "test "); ok {
		return strings.Contains(rest, "compile fail") && strings.HasSuffix(rest, "... ok")
	}
	return strings.Contains(trimmed, "compile fail") && strings.HasSuffix(trimmed, "--- ok")
}

func isCargoDiagnosticLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "error:") ||
		strings.HasPrefix(trimmed, "Caused by:") ||
		strings.HasPrefix(trimmed, "warning:")
}

func isCargoBuildFailureLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "error: could not compile") ||
		strings.HasPrefix(trimmed, "error: failed to run custom build command for") ||
		strings.HasPrefix(trimmed, "Couldn't compile the test.")
}

func isCargoDocTestSetupFailureLine(trimmed string) bool {
	if strings.HasPrefix(trimmed, "Couldn't run the test:") ||
		strings.HasPrefix(trimmed, "Couldn't create directory for doctest executables:") {
		return true
	}
	if strings.HasPrefix(trimmed, "Test executable failed (") &&
		(strings.Contains(trimmed, "signal:") ||
			strings.Contains(trimmed, "terminated by signal") ||
			strings.Contains(trimmed, "exit status: 126") ||
			strings.Contains(trimmed, "exit status: 127") ||
			strings.Contains(trimmed, "exit code: 126") ||
			strings.Contains(trimmed, "exit code: 127")) {
		return true
	}
	return false
}

func isCargoSetupFailureLine(trimmed string) bool {
	return isCargoDocTestSetupFailureLine(trimmed) ||
		strings.HasPrefix(trimmed, "error: failed to parse manifest at ") ||
		strings.HasPrefix(trimmed, "error: no bin target named") ||
		strings.HasPrefix(trimmed, "error: no test target named") ||
		strings.HasPrefix(trimmed, "error: no bench target named") ||
		strings.HasPrefix(trimmed, "error: no example target named") ||
		strings.HasPrefix(trimmed, "error: no library targets found") ||
		strings.HasPrefix(trimmed, "error: package ID specification")
}

func isCargoExplicitUnexpectedProcessExitLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "error: process didn't exit successfully:") ||
		strings.HasPrefix(trimmed, "Caused by: process didn't exit successfully:")
}

func isCargoUnexpectedProcessExitLine(trimmed string) bool {
	return isCargoExplicitUnexpectedProcessExitLine(trimmed) ||
		strings.HasPrefix(trimmed, "process didn't exit successfully:")
}

func isCargoAbnormalExitLine(trimmed string) bool {
	if strings.HasPrefix(trimmed, "error: test failed, to rerun pass") ||
		strings.HasPrefix(trimmed, "error: doctest failed, to rerun pass") {
		return true
	}
	if rest, ok := strings.CutPrefix(trimmed, "error: "); ok {
		fields := strings.Fields(rest)
		if len(fields) >= 3 && (fields[1] == "target" || fields[1] == "targets" || fields[1] == "target(s)") && strings.HasPrefix(fields[2], "failed") {
			if _, err := strconv.Atoi(fields[0]); err == nil {
				return true
			}
		}
	}
	return false
}

func parseCargoPassedTestName(trimmed string) (string, bool) {
	rest, ok := strings.CutPrefix(trimmed, "test ")
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(rest, " ... ok")
	return cargoTestBaseName(name), ok && name != ""
}

func cargoTestBaseName(name string) string {
	for _, mode := range []string{" - compile fail", " - should panic", " - compile"} {
		name = strings.TrimSuffix(name, mode)
	}
	return strings.TrimSpace(name)
}

func parseCargoFailedTestName(trimmed string) (string, bool) {
	if rest, ok := strings.CutPrefix(trimmed, "test "); ok {
		if name, ok := strings.CutSuffix(rest, "... FAILED"); ok {
			name = strings.TrimSpace(name)
			if name != "" {
				return name, true
			}
		}
	}
	if name, ok := strings.CutSuffix(trimmed, " --- FAILED"); ok {
		name = strings.TrimSpace(name)
		if name != "" {
			return name, true
		}
	}
	return "", false
}

func parseCargoTestResultCounts(line string) (passed, failed int) {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		n, err := strconv.Atoi(fields[i])
		if err != nil {
			continue
		}
		label := strings.TrimRight(fields[i+1], ";,.")
		switch label {
		case "passed":
			passed += n
		case "failed":
			failed += n
		}
	}
	return passed, failed
}

func looksLikeCargoMissingDependencies(text string) bool {
	if looksLikeMissingDependencies(text) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(text))
	for _, needle := range []string{
		"failed to select a version for the requirement",
		"no matching package named",
		"failed to get `",
		"attempting to make an http request, but --offline was specified",
		"failed to download",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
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

package security

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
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
	harnesses := resolveVerificationHarnesses(input)
	if hasTruncatedVerificationLogMarker(input.Stdout) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "verification log output was truncated before classification completed",
		}
	}
	if !input.Succeeded && (looksLikeMissingDependencies(input.TaskMessage) ||
		(!slices.Contains(harnesses, PoCHarnessCargoTest) && looksLikeUnattributedMissingDependencies(input.Stdout)) ||
		(len(harnesses) == 0 && looksLikeUnattributedCargoMissingDependencies(input.Stdout))) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "verification could not run because dependencies are missing in the offline environment",
		}
	}
	if len(harnesses) == 1 {
		if parsed, ok := classifyVerificationHarnessOutput(harnesses[0], input); ok {
			return parsed
		}
	} else if len(harnesses) > 1 {
		if assessment, ok := classifyCompoundVerificationHarnesses(harnesses, input); ok {
			return assessment
		}
	}
	if !input.Succeeded && len(harnesses) > 1 && slices.Contains(harnesses, PoCHarnessCargoTest) && looksLikeUnattributedMissingDependencies(input.Stdout) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			Message:        "verification could not run because dependencies are missing in the offline environment",
		}
	}
	harness := ""
	if len(harnesses) == 1 {
		harness = harnesses[0]
	} else if len(harnesses) > 1 && !input.Succeeded {
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassSetupFailed,
			ValidAssertionProof: false,
			Message:             "compound verification command exited non-zero without recording a failing test assertion",
		}
	}
	if input.Succeeded && (harness == PoCHarnessPytest || harness == PoCHarnessGoTest) {
		if strings.TrimSpace(input.Stdout) == "" {
			return missingTestEvidence(harness)
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        harness + " succeeded without recognized passing test output",
		}
	}
	if input.Succeeded {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassPassed,
			Message:        "verification command succeeded",
		}
	}
	if len(harnesses) == 0 {
		return classifyOpaqueNonZeroExit(input)
	}
	return classifyNonZeroVerificationExit(harness, *input.ExitCode)
}

func classifyOpaqueNonZeroExit(input VerificationExitInput) VerificationExitAssessment {
	var proof *VerificationExitAssessment
	for _, candidate := range []struct {
		harness  string
		exitCode int
	}{
		{PoCHarnessGoTest, 1},
		{PoCHarnessPytest, 1},
		{PoCHarnessCargoTest, verificationCargoTestExitCode},
	} {
		attempt := input
		attempt.Command = ""
		attempt.ExitCode = &candidate.exitCode
		parsed, ok := classifyVerificationHarnessOutput(candidate.harness, attempt)
		if !ok {
			continue
		}
		switch parsed.Classification {
		case VerificationFailureClassBuildFailed, VerificationFailureClassMissingDeps, VerificationFailureClassTimeout:
			return parsed
		case VerificationFailureClassSetupFailed:
			if opaqueToolSetupFailed(candidate.harness, attempt) {
				return parsed
			}
		case VerificationFailureClassAssertionFailed:
			if parsed.ValidAssertionProof && proof == nil {
				proof = &parsed
			}
		}
	}
	if proof != nil {
		return *proof
	}
	if *input.ExitCode == 1 {
		return classifyNonZeroVerificationExit("", 1)
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassUnknownNonZero,
		Message:        fmt.Sprintf("verification command exited with code %d without a recognized failing go test, pytest or cargo test result", *input.ExitCode),
	}
}

func opaqueToolSetupFailed(harness string, attempt VerificationExitInput) bool {
	if harness == PoCHarnessCargoTest && !strings.Contains(attempt.Stdout, "test result:") {
		return false
	}
	attempt.Succeeded = true
	parsed, ok := classifyVerificationHarnessOutput(harness, attempt)
	return ok && parsed.Classification != VerificationFailureClassPassed && parsed.Classification != VerificationFailureClassZeroTests
}

func CommandEmitsGoTestJSON(command string) bool {
	return countGoTestInvocations(command) > 0 && strings.Contains(command, "-json")
}

func WithReadonlyGoModules(command string) string {
	const vendored = "-mod=vendor"
	trimmed := strings.TrimSpace(command)
	fields := strings.Fields(trimmed)
	if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" || strings.ContainsAny(trimmed, ";|&`$()<>'\"\\\r\n") {
		return command
	}
	for i, field := range fields {
		if field == "-args" || field == "--args" {
			break
		}
		if strings.TrimPrefix(field, "-") == vendored || field == vendored {
			fields[i] = "-mod=readonly"
		}
	}
	return strings.Join(fields, " ")
}

func WithGoTestJSON(command string) string {
	trimmed := strings.TrimSpace(command)
	rest, ok := strings.CutPrefix(trimmed, "go test")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') || strings.ContainsAny(trimmed, ";|&`$()<>\r\n") {
		return command
	}
	for _, token := range splitShellTokens(rest) {
		if !strings.HasPrefix(token, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(token, "-"), "=")
		switch name {
		case "json", "c", "list", "args":
			return command
		}
	}
	return "go test -json" + rest
}

func classifyCompoundVerificationHarnesses(harnesses []string, input VerificationExitInput) (VerificationExitAssessment, bool) {
	var passedAssessment *VerificationExitAssessment
	var assertionAssessment *VerificationExitAssessment
	var nonPassedAssessment *VerificationExitAssessment
	unrecognizedHarness := false
	for _, harness := range harnesses {
		subInput := input
		if !input.Succeeded {
			subInput.Succeeded = true
		}
		parsed, ok := classifyVerificationHarnessOutput(harness, subInput)
		if !ok {
			unrecognizedHarness = true
			continue
		}
		if parsed.Classification == VerificationFailureClassPassed {
			copied := parsed
			passedAssessment = &copied
			continue
		}
		if missingDep, ok := compoundPytestMissingDependencyAssessment(harness, input, parsed); ok {
			if nonPassedAssessment == nil {
				nonPassedAssessment = &missingDep
			}
			continue
		}
		if !input.Succeeded && parsed.Classification == VerificationFailureClassAssertionFailed {
			copied := parsed
			expectedCode := 1
			if harness == PoCHarnessCargoTest {
				expectedCode = verificationCargoTestExitCode
			}
			copied.ValidAssertionProof = input.ExitCode != nil && *input.ExitCode == expectedCode &&
				(harness != PoCHarnessCargoTest || compoundHarnessDeterminesExitCode(input.Command, harness))
			if assertionAssessment == nil || (copied.ValidAssertionProof && !assertionAssessment.ValidAssertionProof) {
				assertionAssessment = &copied
			}
			continue
		}
		if !input.Succeeded && harness == PoCHarnessCargoTest && parsed.Classification == VerificationFailureClassZeroTests &&
			parsed.Message == verificationCargoTestNoSummaryMessage {
			continue
		}
		if nonPassedAssessment == nil {
			copied := parsed
			nonPassedAssessment = &copied
		}
	}
	if !input.Succeeded {
		if nonPassedAssessment != nil {
			return *nonPassedAssessment, true
		}
		if assertionAssessment != nil {
			return *assertionAssessment, true
		}
		return VerificationExitAssessment{}, false
	}
	if nonPassedAssessment != nil {
		return *nonPassedAssessment, true
	}
	if unrecognizedHarness {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "compound verification command succeeded without recognized output from every detected test harness",
		}, true
	}
	if passedAssessment != nil {
		return *passedAssessment, true
	}
	return VerificationExitAssessment{}, false
}

func compoundPytestMissingDependencyAssessment(harness string, input VerificationExitInput, parsed VerificationExitAssessment) (VerificationExitAssessment, bool) {
	if input.Succeeded || harness != PoCHarnessPytest {
		return VerificationExitAssessment{}, false
	}
	if parsed.Classification != VerificationFailureClassAssertionFailed && parsed.Classification != VerificationFailureClassSetupFailed {
		return VerificationExitAssessment{}, false
	}
	if !looksLikeUnattributedMissingDependencies(input.Stdout) {
		return VerificationExitAssessment{}, false
	}
	return VerificationExitAssessment{
		Classification: VerificationFailureClassMissingDeps,
		TestsExecuted:  parsed.TestsExecuted,
		TestsFailed:    parsed.TestsFailed,
		Message:        "pytest failed due to missing offline Python dependencies",
	}, true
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

func classifyNonZeroVerificationExit(harness string, code int) VerificationExitAssessment {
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
			return missingTestEvidence(harness)
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "go test exited with non-assertion status",
		}
	case PoCHarnessCargoTest:
		if code == verificationCargoTestExitCode {
			return VerificationExitAssessment{
				Classification:      VerificationFailureClassSetupFailed,
				ValidAssertionProof: false,
				Message:             "cargo test exited with code 101 without structured failing test summary",
			}
		}
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "cargo test exited with non-assertion error code",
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
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || !isRecognizedGoTestJSONEvent(ev) {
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
		}
	case "skip":
		if ev.Test != "" {
			decrementActiveCount(summary.activeTests, goTestKey(ev.Package, ev.Test))
		} else if ev.Package != "" {
			decrementActiveCount(summary.activePackages, ev.Package)
			delete(summary.pkgTestsRun, ev.Package)
			delete(summary.pkgTestsFailed, ev.Package)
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

func classifyGoTestJSONOutput(command, stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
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
	case succeeded && !summary.packageFailed && countGoTestInvocations(command) > 1:
		result.Classification = VerificationFailureClassSetupFailed
		result.Message = "multiple chained go test invocations cannot be independently verified from one combined output stream"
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
	if countGoTestInvocations(input.Command) > 1 {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			Message:        "multiple chained go test invocations cannot be independently verified from one combined output stream",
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

func classifyPytestOutput(command, stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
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
	if countPytestInvocations(command) > 1 {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassSetupFailed,
			TestsExecuted:  &executed,
			TestsFailed:    &failedTotal,
			Message:        "multiple chained pytest invocations cannot be independently verified from one combined output stream",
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
		fields := strings.Fields(item)
		if len(fields) != 2 {
			return pytestSummaryCounts{}, false
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil {
			return pytestSummaryCounts{}, false
		}
		if !applyPytestSummaryCount(&counts, strings.ToLower(fields[1]), n) {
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
	case "failed":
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
	case "warning", "warnings", "rerun", "reruns":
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

func resolveVerificationHarnesses(input VerificationExitInput) []string {
	harness := strings.ToLower(strings.TrimSpace(input.Harness))
	if harness != "" && harness != PoCHarnessShell {
		return []string{harness}
	}
	return inferVerificationHarnessesFromCommand(input.Command)
}

func classifyVerificationHarnessOutput(harness string, input VerificationExitInput) (VerificationExitAssessment, bool) {
	switch harness {
	case PoCHarnessCargoTest:
		return classifyCargoTestOutput(input.Command, input.Stdout, input.Succeeded, input.ExitCode)
	case PoCHarnessGoTest:
		if strings.TrimSpace(input.Stdout) == "" {
			return VerificationExitAssessment{}, false
		}
		if parsed, ok := classifyGoTestJSONOutput(input.Command, input.Stdout, input.Succeeded, input.ExitCode); ok {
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
		return classifyPytestOutput(input.Command, input.Stdout, input.Succeeded, input.ExitCode)
	default:
		return VerificationExitAssessment{}, false
	}
}

func countGoTestInvocations(command string) int {
	return countHarnessInvocationsDepth(command, PoCHarnessGoTest, 0)
}

func countPytestInvocations(command string) int {
	return countHarnessInvocationsDepth(command, PoCHarnessPytest, 0)
}

func countCargoTestInvocations(command string) int {
	return countHarnessInvocationsDepth(command, PoCHarnessCargoTest, 0)
}

func countHarnessInvocationsDepth(command, harness string, depth int) int {
	if depth > 2 {
		return 0
	}
	count := 0
	for _, seg := range splitShellCommandSegments(command) {
		if inner, ok := extractWrappedShellCommand(seg); ok {
			count += countHarnessInvocationsDepth(inner, harness, depth+1)
			continue
		}
		if inferVerificationHarnessFromSimpleCommand(seg) == harness {
			count++
		}
	}
	return count
}

func InferVerificationHarnessFromCommand(command string) string {
	harnesses := inferVerificationHarnessesFromCommand(command)
	if len(harnesses) == 1 {
		return harnesses[0]
	}
	return ""
}

func inferVerificationHarnessesFromCommand(command string) []string {
	var detected []string
	seen := map[string]struct{}{}
	collectVerificationHarnesses(command, 0, seen, &detected)
	return detected
}

func collectVerificationHarnesses(command string, depth int, seen map[string]struct{}, detected *[]string) {
	if depth > 2 {
		return
	}
	for _, seg := range splitShellCommandSegments(command) {
		if inner, ok := extractWrappedShellCommand(seg); ok {
			collectVerificationHarnesses(inner, depth+1, seen, detected)
			continue
		}
		harness := inferVerificationHarnessFromSimpleCommand(seg)
		if harness == "" {
			continue
		}
		if _, ok := seen[harness]; ok {
			continue
		}
		seen[harness] = struct{}{}
		*detected = append(*detected, harness)
	}
}

func extractWrappedShellCommand(segment string) (string, bool) {
	tokens := skipShellCommandPrefixes(splitShellTokens(segment), false)
	if len(tokens) < 3 {
		return "", false
	}
	shell := tokens[0]
	if i := strings.LastIndex(shell, "/"); i >= 0 {
		shell = shell[i+1:]
	}
	if shell != "sh" && shell != "bash" && shell != "dash" && shell != "ash" {
		return "", false
	}
	for i := 1; i+1 < len(tokens); i++ {
		tok := tokens[i]
		if tok == "--" || !strings.HasPrefix(tok, "-") || tok == "-" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			continue
		}
		flags := tok[1:]
		if strings.ContainsRune(flags, 'c') {
			return tokens[i+1], true
		}
		if strings.HasSuffix(flags, "o") {
			i++
		}
	}
	return "", false
}

func splitShellTokens(segment string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	escaped := false
	inTok := false
	for i := 0; i < len(segment); i++ {
		ch := segment[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			inTok = true
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			inTok = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			inTok = true
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			inTok = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			if inTok {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		cur.WriteByte(ch)
		inTok = true
	}
	if inTok {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func compoundHarnessDeterminesExitCode(command, harness string) bool {
	return compoundHarnessDeterminesExitCodeDepth(command, harness, 0)
}

func compoundHarnessDeterminesExitCodeDepth(command, harness string, depth int) bool {
	if depth > 2 || commandHasUnquotedShellGroupOrNegation(command) {
		return false
	}
	parts, ops := splitShellCommandSegmentsWithOps(command)
	found := false
	for i, seg := range parts {
		isTarget := false
		if inner, ok := extractWrappedShellCommand(seg); ok {
			if depth >= 2 {
				return false
			}
			if countHarnessInvocationsDepth(inner, harness, depth+1) > 0 {
				if !compoundHarnessDeterminesExitCodeDepth(inner, harness, depth+1) {
					return false
				}
				isTarget = true
			}
		} else {
			isTarget = inferVerificationHarnessFromSimpleCommand(seg) == harness
		}
		if !isTarget {
			continue
		}
		found = true
		for j := i; j < len(ops); j++ {
			if ops[j] != "&&" {
				return false
			}
		}
	}
	return found
}

const maxEnvSplitStringExpansions = 4

func skipShellCommandPrefixes(fields []string, allowGroupAndNegation bool) []string {
	remaining := append([]string(nil), fields...)
	envSplitExpansions := 0
	for len(remaining) > 0 {
		tok := remaining[0]
		if allowGroupAndNegation {
			tok = strings.TrimLeft(tok, "({")
			tok = strings.TrimRight(tok, ")}")
			if tok == "" {
				remaining = remaining[1:]
				continue
			}
			remaining[0] = tok
			if tok == "!" {
				remaining = remaining[1:]
				continue
			}
		}
		base := commandBaseName(tok)
		if base == "env" {
			remaining = skipEnvWrapperArgs(remaining[1:], &envSplitExpansions)
			continue
		}
		if tok == "exec" || tok == "time" || isEnvAssignmentToken(tok) {
			remaining = remaining[1:]
			continue
		}
		break
	}
	return remaining
}

func skipEnvWrapperArgs(args []string, splitExpansions *int) []string {
	for len(args) > 0 {
		tok := args[0]
		if tok == "--" {
			return args[1:]
		}
		if isEnvAssignmentToken(tok) {
			args = args[1:]
			continue
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			return args
		}
		if raw, ok := strings.CutPrefix(tok, "--split-string="); ok {
			if *splitExpansions >= maxEnvSplitStringExpansions {
				return args[1:]
			}
			*splitExpansions++
			args = append(splitShellTokens(raw), args[1:]...)
			continue
		}
		if tok == "--split-string" {
			if len(args) < 2 {
				return nil
			}
			if *splitExpansions >= maxEnvSplitStringExpansions {
				return args[2:]
			}
			*splitExpansions++
			args = append(splitShellTokens(args[1]), args[2:]...)
			continue
		}
		switch tok {
		case "-u", "--unset", "-C", "--chdir":
			if len(args) < 2 {
				return nil
			}
			args = args[2:]
			continue
		}
		if !strings.HasPrefix(tok, "--") {
			if next, handled := consumeShortEnvFlag(args, splitExpansions); handled {
				args = next
				continue
			}
		}
		args = args[1:]
	}
	return nil
}

func consumeShortEnvFlag(args []string, splitExpansions *int) ([]string, bool) {
	flags := args[0][1:]
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case 'i', '0', 'v':
			continue
		case 'u', 'C':
			if i+1 < len(flags) {
				return args[1:], true
			}
			if len(args) < 2 {
				return nil, true
			}
			return args[2:], true
		case 'S':
			raw := flags[i+1:]
			rest := args[1:]
			if raw == "" {
				if len(args) < 2 {
					return nil, true
				}
				raw = args[1]
				rest = args[2:]
			}
			if *splitExpansions >= maxEnvSplitStringExpansions {
				return rest, true
			}
			*splitExpansions++
			return append(splitShellTokens(raw), rest...), true
		default:
			return nil, false
		}
	}
	return args[1:], true
}

func commandHasNonShortCircuitShellOperators(command string) bool {
	return commandHasNonShortCircuitShellOperatorsDepth(command, 0)
}

func commandHasNonShortCircuitShellOperatorsDepth(command string, depth int) bool {
	if depth > 2 || commandHasUnquotedShellGroupOrNegation(command) {
		return true
	}
	parts, ops := splitShellCommandSegmentsWithOps(command)
	for _, op := range ops {
		if op != "&&" {
			return true
		}
	}
	for _, seg := range parts {
		if inner, ok := extractWrappedShellCommand(seg); ok {
			if commandHasNonShortCircuitShellOperatorsDepth(inner, depth+1) {
				return true
			}
		}
	}
	return false
}

func commandHasUnquotedShellGroupOrNegation(command string) bool {
	var quote byte
	escaped := false
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '(' || ch == ')' || ch == '{' || ch == '}' {
			return true
		}
		if ch == '!' {
			prevOK := i == 0 || command[i-1] == ' ' || command[i-1] == '\t' || command[i-1] == ';' || command[i-1] == '\n' || command[i-1] == '&' || command[i-1] == '|'
			nextOK := i+1 < len(command) && (command[i+1] == ' ' || command[i+1] == '\t' || command[i+1] == '(' || command[i+1] == '{')
			if prevOK && nextOK {
				return true
			}
		}
	}
	return false
}

func splitShellCommandSegmentsWithOps(command string) ([]string, []string) {
	var segments []string
	var ops []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			cur.WriteByte(ch)
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ';' || ch == '\n' {
			if ch == '\n' && strings.TrimSpace(cur.String()) == "" && len(ops) > 0 {
				lastOp := ops[len(ops)-1]
				if lastOp == "&&" || lastOp == "||" || lastOp == "|" {
					cur.Reset()
					continue
				}
			}
			segments = append(segments, cur.String())
			ops = append(ops, string(ch))
			cur.Reset()
			continue
		}
		if ch == '&' {
			if isShellRedirectionAmpersand(command, i) {
				cur.WriteByte(ch)
				continue
			}
			segments = append(segments, cur.String())
			op := "&"
			if i+1 < len(command) && command[i+1] == '&' {
				op = "&&"
				i++
			}
			ops = append(ops, op)
			cur.Reset()
			continue
		}
		if ch == '|' {
			segments = append(segments, cur.String())
			op := "|"
			if i+1 < len(command) && command[i+1] == '|' {
				op = "||"
				i++
			}
			ops = append(ops, op)
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		segments = append(segments, cur.String())
	}
	return segments, ops
}

func splitShellCommandSegments(command string) []string {
	segments, _ := splitShellCommandSegmentsWithOps(command)
	return segments
}

func isShellRedirectionAmpersand(command string, idx int) bool {
	if idx > 0 && (command[idx-1] == '>' || command[idx-1] == '<') {
		return true
	}
	if idx+1 < len(command) && command[idx+1] == '>' && (idx == 0 || command[idx-1] != '&') {
		return true
	}
	return false
}

func inferVerificationHarnessFromSimpleCommand(segment string) string {
	fields := skipShellCommandPrefixes(splitShellTokens(strings.TrimSpace(segment)), true)
	if len(fields) == 0 {
		return ""
	}
	cmd := commandBaseName(fields[0])
	if cmd == "go" {
		subIdx := 1
		if subIdx < len(fields) {
			if fields[subIdx] == "-C" {
				subIdx += 2
			} else if strings.HasPrefix(fields[subIdx], "-C=") {
				subIdx++
			}
		}
		if subIdx < len(fields) && fields[subIdx] == verificationTestSubcommand {
			return PoCHarnessGoTest
		}
		return ""
	}
	if cmd == "pytest" || (len(fields) >= 3 && isPythonCommandName(cmd) && fields[1] == "-m" && fields[2] == "pytest") {
		return PoCHarnessPytest
	}
	if cmd == "cargo" {
		sub := cargoSubcommand(fields[1:])
		if sub == verificationTestSubcommand || sub == "t" {
			return PoCHarnessCargoTest
		}
		return ""
	}
	return ""
}

func cargoSubcommand(args []string) string {
	idx := 0
	if idx < len(args) && strings.HasPrefix(args[idx], "+") {
		idx++
	}
	for idx < len(args) {
		tok := args[idx]
		if tok == "--" {
			return ""
		}
		if !strings.HasPrefix(tok, "-") {
			return tok
		}
		switch tok {
		case "-C", "--config", "--color", "-Z":
			idx += 2
			continue
		}
		idx++
	}
	return ""
}

func commandBaseName(cmd string) string {
	if i := strings.LastIndex(cmd, "/"); i >= 0 {
		return cmd[i+1:]
	}
	return cmd
}

func isPythonCommandName(cmd string) bool {
	return cmd == "python" || cmd == "python3" || strings.HasPrefix(cmd, "python3.")
}

func isEnvAssignmentToken(token string) bool {
	name, _, ok := strings.Cut(token, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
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
	return strings.Contains(lower, "requires go >=") ||
		strings.Contains(lower, "gotoolchain=local") ||
		strings.Contains(lower, "invalid go version")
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

func classifyCargoTestOutput(command, stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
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
		if validProof && strings.TrimSpace(command) != "" {
			if countCargoTestInvocations(command) > 0 {
				if !compoundHarnessDeterminesExitCode(command, PoCHarnessCargoTest) {
					validProof = false
				}
			} else if commandHasNonShortCircuitShellOperators(command) {
				validProof = false
			}
		}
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
		if countCargoTestInvocations(command) > 1 {
			return VerificationExitAssessment{
				Classification: VerificationFailureClassSetupFailed,
				TestsExecuted:  &executed,
				TestsFailed:    &failed,
				Message:        "multiple chained cargo test invocations cannot be independently verified from one combined output stream",
			}, true
		}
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

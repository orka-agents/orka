package security

import (
	"encoding/json"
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
	VerificationBackendDisposableRemote     = "disposable_remote_vm"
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
	verificationPytestSkippedLabel          = "skipped"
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
	harness := strings.ToLower(strings.TrimSpace(input.Harness))
	if harness == "" {
		harness = inferVerificationHarnessFromCommand(input.Command)
	}
	if (harness == PoCHarnessGoTest || harness == "") && strings.TrimSpace(input.Stdout) != "" {
		if parsed, ok := classifyGoTestJSONOutput(input.Stdout, input.Succeeded, input.ExitCode); ok {
			return parsed
		}
		if harness == PoCHarnessGoTest {
			if parsed, ok := classifyPlainGoTestOutput(input.Stdout, input.Succeeded); ok {
				return parsed
			}
		}
	}
	if harness == PoCHarnessPytest && strings.TrimSpace(input.Stdout) != "" {
		if parsed, ok := classifyPytestOutput(input.Stdout, input.Succeeded); ok {
			return parsed
		}
	}
	if !input.Succeeded && (looksLikeMissingDependencies(input.Stdout) || looksLikeMissingDependencies(input.TaskMessage)) {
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
	return classifyNonZeroVerificationExit(harness, *input.ExitCode)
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

func classifyNonZeroVerificationExit(harness string, code int) VerificationExitAssessment {
	if term, matched := classifyTerminalExitCode(code); matched {
		return term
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
	case "build-output", "build-fail":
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
	buildFailed     bool
	missingDeps     bool
	timedOut        bool
	firstFailedTest string
	firstPassedTest string
	firstRunTest    string
}

func parseGoTestJSONSummary(stdout string, succeeded bool) goTestJSONSummary {
	summary := goTestJSONSummary{
		pkgTestsRun: map[string]int{},
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			if !succeeded && looksLikeMissingDependencies(trimmed) {
				summary.missingDeps = true
			}
			if !succeeded && strings.Contains(trimmed, "panic: test timed out") {
				summary.timedOut = true
			}
			continue
		}
		var ev goTestJSONEvent
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || !isRecognizedGoTestJSONEvent(ev) {
			continue
		}
		summary.parsedEvents++
		if !succeeded && (ev.Action == "build-output" || ev.Action == "build-fail" || ev.Test == "") && looksLikeMissingDependencies(ev.Output) {
			summary.missingDeps = true
		}
		if !succeeded && strings.Contains(ev.Output, "panic: test timed out") {
			summary.timedOut = true
		}
		recordGoTestJSONEvent(&summary, ev)
	}
	return summary
}

func recordGoTestJSONEvent(summary *goTestJSONSummary, ev goTestJSONEvent) {
	switch ev.Action {
	case "build-fail":
		summary.buildFailed = true
	case "run":
		if ev.Test != "" {
			summary.testsRun++
			summary.pkgTestsRun[ev.Package]++
			if summary.firstRunTest == "" {
				summary.firstRunTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		}
	case "pass":
		if ev.Test != "" {
			summary.testsPassed++
			if summary.firstPassedTest == "" {
				summary.firstPassedTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		}
	case "fail":
		if ev.Test != "" {
			summary.testsFailed++
			if summary.firstFailedTest == "" {
				summary.firstFailedTest = formatGoTestIdentity(ev.Package, ev.Test)
			}
		} else if summary.pkgTestsRun[ev.Package] == 0 {
			summary.buildFailed = true
		}
	}
}

func classifyGoTestJSONOutput(stdout string, succeeded bool, exitCode *int) (VerificationExitAssessment, bool) {
	summary := parseGoTestJSONSummary(stdout, succeeded)
	if summary.parsedEvents == 0 {
		return VerificationExitAssessment{}, false
	}

	runCount := summary.testsRun
	failCount := summary.testsFailed
	identity := summary.firstFailedTest
	if identity == "" {
		identity = summary.firstPassedTest
	}
	if identity == "" {
		identity = summary.firstRunTest
	}

	if summary.missingDeps {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassMissingDeps,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test could not resolve dependencies in the offline environment",
		}, true
	}
	if summary.timedOut {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassTimeout,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test timed out before completing test execution",
		}, true
	}
	if summary.buildFailed {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassBuildFailed,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test failed during build or setup before test assertions ran",
		}, true
	}
	if summary.testsFailed > 0 {
		validProof := !succeeded && exitCode != nil && *exitCode == 1
		return VerificationExitAssessment{
			Classification:      VerificationFailureClassAssertionFailed,
			ValidAssertionProof: validProof,
			TestsExecuted:       &runCount,
			TestsFailed:         &failCount,
			TestIdentity:        identity,
			Message:             "go test recorded failing test assertions",
		}, true
	}
	if summary.testsRun == 0 || (succeeded && summary.testsPassed == 0) {
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &runCount,
			TestsFailed:    &failCount,
			TestIdentity:   identity,
			Message:        "go test executed zero passing tests",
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

func classifyPlainGoTestOutput(stdout string, succeeded bool) (VerificationExitAssessment, bool) {
	if !succeeded {
		return VerificationExitAssessment{}, false
	}
	sawNoTests := false
	sawExecutedPkg := false
	sawVerbosePass := false
	sawVerboseSkip := false
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "[no tests to run]") || strings.Contains(trimmed, "[no test files]") || strings.Contains(trimmed, "testing: warning: no tests to run") {
			sawNoTests = true
			continue
		}
		if strings.HasPrefix(trimmed, "--- PASS:") {
			sawVerbosePass = true
			sawExecutedPkg = true
			continue
		}
		if strings.HasPrefix(trimmed, "--- SKIP:") {
			sawVerboseSkip = true
			continue
		}
		if strings.HasPrefix(trimmed, "ok\t") || strings.HasPrefix(trimmed, "ok ") {
			sawExecutedPkg = true
		}
	}
	if (sawNoTests && !sawExecutedPkg) || (sawVerboseSkip && !sawVerbosePass) {
		zero := 0
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &zero,
			TestsFailed:    &zero,
			Message:        "go test executed zero passing tests",
		}, true
	}
	return VerificationExitAssessment{}, false
}

func classifyPytestOutput(stdout string, succeeded bool) (VerificationExitAssessment, bool) {
	if !succeeded {
		return VerificationExitAssessment{}, false
	}
	sawSummary := false
	passed := 0
	skipped := 0
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, " in ") {
			continue
		}
		p, s, ok := parsePytestSummaryCounts(trimmed)
		if !ok {
			continue
		}
		sawSummary = true
		passed += p
		skipped += s
	}
	if sawSummary && passed == 0 && skipped > 0 {
		zero := 0
		return VerificationExitAssessment{
			Classification: VerificationFailureClassZeroTests,
			TestsExecuted:  &zero,
			TestsFailed:    &zero,
			Message:        "pytest skipped all selected tests without passing any test",
		}, true
	}
	return VerificationExitAssessment{}, false
}

func parsePytestSummaryCounts(line string) (passed, skipped int, ok bool) {
	cleaned := strings.Trim(line, "= \t")
	beforeIn, afterIn, hasIn := strings.Cut(cleaned, " in ")
	afterFields := strings.Fields(afterIn)
	if !hasIn || len(afterFields) == 0 || !strings.HasSuffix(afterFields[0], "s") {
		return 0, 0, false
	}
	fields := strings.Fields(beforeIn)
	for i := 0; i+1 < len(fields); i++ {
		n, err := strconv.Atoi(fields[i])
		if err != nil {
			continue
		}
		label := strings.TrimRight(fields[i+1], ",.;")
		switch label {
		case "passed":
			passed += n
			ok = true
		case verificationPytestSkippedLabel:
			skipped += n
			ok = true
		}
	}
	return passed, skipped, ok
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
	idx := 0
	for idx < len(fields) {
		tok := fields[idx]
		if tok == "env" {
			idx++
			continue
		}
		if isEnvAssignmentToken(tok) {
			idx++
			continue
		}
		break
	}
	fields = fields[idx:]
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

package security

import (
	"testing"
)

func TestClassifyVerificationExit(t *testing.T) {
	t.Parallel()

	intPtr := func(v int) *int { return &v }

	cases := []struct {
		name               string
		input              VerificationExitInput
		wantClass          string
		wantAssertionProof bool
		wantIdentity       string
	}{
		{
			name: "go test json assertion failure counts as valid fail-before-pass",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./pkg/auth -run TestAuthBypass",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/app/pkg/auth\",\"Test\":\"TestAuthBypass\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/app/pkg/auth\",\"Test\":\"TestAuthBypass\"}\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "example.com/app/pkg/auth::TestAuthBypass",
		},
		{
			name: "go test json build failure is not assertion failure",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./...",
				ExitCode: intPtr(2),
				Stdout:   "{\"Action\":\"build-output\",\"Package\":\"example.com/app/pkg/auth\",\"Output\":\"undefined: foo\\n\"}\n{\"Action\":\"build-fail\",\"Package\":\"example.com/app/pkg/auth\"}\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json missing dependencies classified as missing_dependencies",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"build-output\",\"Package\":\"example.com/app\",\"Output\":\"go: module lookup disabled by GOPROXY=off\\n\"}\n{\"Action\":\"build-fail\",\"Package\":\"example.com/app\"}\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "go test json zero tests on base is not valid fail-before-pass or pass",
			input: VerificationExitInput{
				Harness:   PoCHarnessGoTest,
				Command:   "go test -json ./pkg/auth -run TestNewFix",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"output\",\"Package\":\"example.com/app/pkg/auth\",\"Output\":\"testing: warning: no tests to run\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app/pkg/auth\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test multi-package with one unmatched package passes when another package executes test",
			input: VerificationExitInput{
				Harness:   PoCHarnessGoTest,
				Command:   "go test -json ./... -run TestAuthBypass",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"output\",\"Package\":\"example.com/app/other\",\"Output\":\"testing: warning: no tests to run\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app/other\"}\n{\"Action\":\"run\",\"Package\":\"example.com/app/auth\",\"Test\":\"TestAuthBypass\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app/auth\",\"Test\":\"TestAuthBypass\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app/auth\"}\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
			wantIdentity:       "example.com/app/auth::TestAuthBypass",
		},
		{
			name: "go test all-skipped run rejected as zero_tests",
			input: VerificationExitInput{
				Harness:   PoCHarnessGoTest,
				Command:   "go test -json ./...",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"run\",\"Package\":\"example.com/app/auth\",\"Test\":\"TestSkipped\"}\n{\"Action\":\"skip\",\"Package\":\"example.com/app/auth\",\"Test\":\"TestSkipped\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app/auth\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test plain output with no tests to run rejected as zero_tests",
			input: VerificationExitInput{
				Harness:   PoCHarnessGoTest,
				Command:   "go test ./pkg/auth -run TestAbsent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "testing: warning: no tests to run\nPASS\nok  \texample.com/app/pkg/auth\t0.002s [no tests to run]\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test json with failed test followed by SIGKILL 137 is oom_killed not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./...",
				ExitCode: intPtr(137),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/app\",\"Test\":\"TestFlaky\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/app\",\"Test\":\"TestFlaky\"}\n",
			},
			wantClass:          VerificationFailureClassOOMKilled,
			wantAssertionProof: false,
		},
		{
			name: "passing go test logging missing module text still passes",
			input: VerificationExitInput{
				Harness:   PoCHarnessGoTest,
				Command:   "go test -json ./...",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"run\",\"Package\":\"example.com/app\",\"Test\":\"TestErrMsg\"}\n{\"Action\":\"output\",\"Package\":\"example.com/app\",\"Test\":\"TestErrMsg\",\"Output\":\"cannot find module foo\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/app\",\"Test\":\"TestErrMsg\"}\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
			wantIdentity:       "example.com/app::TestErrMsg",
		},
		{
			name: "go test exit code 2 without json is build_failed",
			input: VerificationExitInput{
				Command:  "go test ./...",
				ExitCode: intPtr(2),
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest exit code 5 is zero_tests",
			input: VerificationExitInput{
				Command:  "pytest tests/test_new.py",
				ExitCode: intPtr(5),
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "pytest exit code 2 is setup_failed",
			input: VerificationExitInput{
				Command:  "pytest tests/test_broken.py",
				ExitCode: intPtr(2),
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest exit code 1 without summary is unavailable",
			input: VerificationExitInput{
				Command:  "pytest tests/test_vuln.py",
				ExitCode: intPtr(1),
			},
			wantClass: VerificationFailureClassUnavailable,
		},
		{
			name:               "Go named test failure proves an assertion",
			input:              VerificationExitInput{Command: "go test ./...", ExitCode: intPtr(1), Stdout: "--- FAIL: TestSum (0.00s)\nFAIL\n"},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
		},
		{
			name:      "Go package failure alone is insufficient",
			input:     VerificationExitInput{Command: "go test ./...", ExitCode: intPtr(1), Stdout: "FAIL\texample.com/math\n"},
			wantClass: VerificationFailureClassUnavailable,
		},
		{
			name: "exit 125 is unavailable",
			input: VerificationExitInput{
				Command:  "go test ./...",
				ExitCode: intPtr(125),
			},
			wantClass:          VerificationFailureClassUnavailable,
			wantAssertionProof: false,
		},
		{
			name: "exit 127 is setup_failed",
			input: VerificationExitInput{
				Command:  "go test ./...",
				ExitCode: intPtr(127),
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "OOMKilled termination reason is oom_killed",
			input: VerificationExitInput{
				Command:           "go test ./...",
				ExitCode:          intPtr(137),
				TerminationReason: "OOMKilled",
			},
			wantClass:          VerificationFailureClassOOMKilled,
			wantAssertionProof: false,
		},
		{
			name: "timeout message is timeout",
			input: VerificationExitInput{
				Command:     "go test ./...",
				TaskMessage: "job failed: DeadlineExceeded",
			},
			wantClass:          VerificationFailureClassTimeout,
			wantAssertionProof: false,
		},
		{
			name: "pytest all-skipped output rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "pytest tests/test_vuln.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "collected 1 item\ntests/test_vuln.py s [100%]\n============================== 1 skipped in 0.01s ==============================\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test verbose all-skipped output rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "GOPROXY=off go test -v ./pkg/auth",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "=== RUN   TestOnlySkipped\n--- SKIP: TestOnlySkipped (0.00s)\nPASS\nok\tgithub.com/example/repo/pkg/auth\t0.002s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "env-prefixed go test json zero tests rejected",
			input: VerificationExitInput{
				Command:   "GOPROXY=off CGO_ENABLED=1 go test -json ./... -run TestAbsent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "pytest quiet all-skipped output rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_vuln.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "s [100%]\n1 skipped in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "compound shell command emitting go test json zero tests rejected",
			input: VerificationExitInput{
				Command:   "cd services/api && go test -json ./... -run TestAbsent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test json with failed test followed by runner timeout panic is timeout",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json -timeout 1s ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"output\",\"Package\":\"example.com/p\",\"Output\":\"panic: test timed out after 1s\\n\"}\n",
			},
			wantClass:          VerificationFailureClassTimeout,
			wantAssertionProof: false,
		},
		{
			name: "unrelated json action log does not trigger go test zero_tests",
			input: VerificationExitInput{
				Command:   "./verify.sh",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"action\":\"verified\",\"status\":\"ok\"}\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "go test json package failure without tests in second package is build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestFail\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\",\"Test\":\"TestFail\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/b\"}\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json piped through tee exiting 0 with failed test does not pass",
			input: VerificationExitInput{
				Command:   "go test -json ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestPass\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/a\",\"Test\":\"TestPass\"}\n{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestFail\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\",\"Test\":\"TestFail\"}\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json package failure after passing test piped through tee does not pass",
			input: VerificationExitInput{
				Command:   "go test -json ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestPass\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/a\",\"Test\":\"TestPass\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\"}\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json assertion quoting panic test timed out stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json ./pkg/auth -run TestTimeoutMessage",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestTimeoutMessage\"}\n{\"Action\":\"output\",\"Package\":\"example.com/p\",\"Test\":\"TestTimeoutMessage\",\"Output\":\"    auth_test.go:18: expected panic: test timed out in logs\\n\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestTimeoutMessage\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "example.com/p::TestTimeoutMessage",
		},
		{
			name: "go test json test-attributed runner timeout panic is timeout",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json -timeout 1s ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestHang\"}\n{\"Action\":\"output\",\"Package\":\"example.com/p\",\"Test\":\"TestHang\",\"Output\":\"panic: test timed out after 1s\\n\"}\n",
			},
			wantClass:          VerificationFailureClassTimeout,
			wantAssertionProof: false,
		},
		{
			name: "plain go test compile failure exiting 1 is build_failed not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test ./...",
				ExitCode: intPtr(1),
				Stdout:   "# example.com/app/pkg/auth [example.com/app/pkg/auth.test]\npkg/auth/auth_test.go:12:2: undefined: missingSymbol\nFAIL\texample.com/app/pkg/auth [build failed]\nFAIL\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "plain go test timeout panic exiting 1 is timeout not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -timeout 1s ./...",
				ExitCode: intPtr(1),
				Stdout:   "panic: test timed out after 1s\ngoroutine 1 [running]:\n",
			},
			wantClass:          VerificationFailureClassTimeout,
			wantAssertionProof: false,
		},
		{
			name: "pytest fixture setup error exiting 1 is setup_failed not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessPytest,
				Command:  "pytest -q tests/test_fixture.py",
				ExitCode: intPtr(1),
				Stdout:   "E\n1 error in 0.02s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "sh -c wrapped go test json zero tests is rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "sh -c 'go test -json ./... -run TestAbsent'",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "compound passing go test json before failing pytest preserves valid baseline assertion proof",
			input: VerificationExitInput{
				Command:  "pytest -q tests/test_smoke.py && go test -json ./... && pytest -q tests/test_poc.py",
				ExitCode: intPtr(1),
				Stdout:   "1 passed in 0.01s\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n1 failed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
		},
		{
			name: "go test json passing smoke followed by plain go test failure piped through tee is rejected",
			input: VerificationExitInput{
				Command:   "go test -json ./smoke; go test ./auth | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"run\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\"}\n--- FAIL: TestAuth (0.00s)\nFAIL\nFAIL\texample.com/auth\t0.002s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
		},
		{
			name: "absolute pytest binary path all-skipped is rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "/opt/venv/bin/pytest -q tests/test_poc.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "s [100%]\n1 skipped in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go -C dir test -json zero tests is rejected as zero_tests",
			input: VerificationExitInput{
				Command:   "go -C services/api test -json ./... -run TestAbsent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "plain go test verbose failure piped through tee is rejected",
			input: VerificationExitInput{
				Command:   "go test -v ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "=== RUN   TestBad\n--- FAIL: TestBad (0.00s)\nFAIL\nFAIL\texample.com/p\t0.002s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest deselected zero tests piped through tee is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q -k Missing | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "1 deselected in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "pytest no tests ran piped through tee is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q tests/empty.py | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "no tests ran in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "mixed go test and pytest compound command rejects zero_tests",
			input: VerificationExitInput{
				Command:   "go test -json ./... -run TestAbsent && pytest -q tests/test_skipped.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\ns [100%]\n1 skipped in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "custom script logging json overlapping go action does not trigger go zero_tests",
			input: VerificationExitInput{
				Command:   "./verify.sh",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"action\":\"start\",\"package\":\"release\"}\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "pytest wrapped with tee exiting 0 on failed summary is rejected",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_poc.py | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "F [100%]\n1 failed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest wrapped with or true exiting 0 on error summary is setup_failed",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_poc.py || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "E\n1 error in 0.02s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest xfailed-only summary exiting 0 is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_poc.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "x [100%]\n1 xfailed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "pytest terminal skipped summary overrides earlier stdout log line",
			input: VerificationExitInput{
				Command:   "pytest -q -s tests/test_poc.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "1 passed in 0.01s\ns [100%]\n1 skipped in 0.02s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "pytest chained failing suite before passing suite is rejected",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_bad.py; pytest -q tests/test_good.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "F [100%]\n1 failed in 0.01s\n. [100%]\n1 passed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
		},
		{
			name: "compound shell command invoking python -m pytest all-skipped is zero_tests",
			input: VerificationExitInput{
				Command:   "cd services/api && python -m pytest -q tests/test_checks.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "s [100%]\n1 skipped in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test json truncated stream behind tee is rejected as setup_failed",
			input: VerificationExitInput{
				Command:   "go test -json ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\",\"Test\":\"TestOne\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestTwo\"}\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json assertion failure followed by plain build failure is build_failed",
			input: VerificationExitInput{
				Command:  "go test -json ./p; go test ./other",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\"}\nFAIL\texample.com/other [build failed]\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "sh -euc wrapper recognizes go test zero_tests",
			input: VerificationExitInput{
				Command:   "sh -euc 'go test -json ./... -run TestAbsent'",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "quoted env assignment before go test preserves harness detection",
			input: VerificationExitInput{
				Command:   "GOFLAGS='-mod=vendor -count=1' go test -json ./... -run TestAbsent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "compound pytest failure followed by go missing go.mod is missing_dependencies",
			input: VerificationExitInput{
				Command:  "pytest -q tests/test_security.py; go test ./...",
				ExitCode: intPtr(1),
				Stdout:   "F [100%]\n1 failed in 0.02s\ngo: go.mod file not found in current directory or any parent directory\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "go test json failed test followed by unfinished test or truncated marker is setup_failed",
			input: VerificationExitInput{
				Command:  "go test -json ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestLater\"}\n[truncated]\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest ModuleNotFoundError inside test body is missing_dependencies not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessPytest,
				Command:  "pytest tests/test_security.py",
				ExitCode: intPtr(1),
				Stdout:   "F [100%]\nE       ModuleNotFoundError: No module named 'cryptography'\n1 failed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "truncated pytest output exiting 0 is rejected as setup_failed",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_poc.py | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "s [100%]\n[truncated]\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json package B TestMain failure is not masked by package A failing test",
			input: VerificationExitInput{
				Command:  "go test -json ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/a\"}\n{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\"}\n{\"Action\":\"start\",\"Package\":\"example.com/b\"}\n{\"Action\":\"run\",\"Package\":\"example.com/b\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/b\",\"Test\":\"TestOK\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/b\"}\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest ANSI colored skipped-only summary exiting 0 is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest --color=yes tests/test_poc.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "s [100%]\n\x1b[33m======================== 1 skipped in 0.01s ========================\x1b[0m\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test json assertion logging cannot find module keeps assertion_failed proof",
			input: VerificationExitInput{
				Command:  "go test -json ./...",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestErrMsg\"}\n{\"Action\":\"output\",\"Package\":\"example.com/p\",\"Test\":\"TestErrMsg\",\"Output\":\"expected cannot find module, got nil\\n\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestErrMsg\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "example.com/p::TestErrMsg",
		},
		{
			name: "pytest chained zero-tests suite before passing smoke suite is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_regression.py; pytest -q tests/test_smoke.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "no tests ran in 0.01s\n. [100%]\n1 passed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test json passing smoke followed by plain no tests to run is zero_tests",
			input: VerificationExitInput{
				Command:   "go test -json ./smoke && go test ./auth -run TestRegression",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/smoke\"}\n{\"Action\":\"run\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\"}\ntesting: warning: no tests to run\nok  \texample.com/auth\t0.001s [no tests to run]\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test GOTOOLCHAIN=local version incompatibility exiting 1 is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessGoTest,
				Command:  "go test -json -mod=vendor ./...",
				ExitCode: intPtr(1),
				Stdout:   "go: go.mod requires go >= 1.26.0 (running go 1.25.0; GOTOOLCHAIN=local)\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test GOTOOLCHAIN=local piped through tee exiting 0 is setup_failed",
			input: VerificationExitInput{
				Command:   "go test -json ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "go: go.mod requires go >= 1.26.0 (running go 1.25.0; GOTOOLCHAIN=local)\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "compound go test GOTOOLCHAIN=local error followed by failing pytest is setup_failed",
			input: VerificationExitInput{
				Command:  "go test ./...; pytest -q tests/test_poc.py",
				ExitCode: intPtr(1),
				Stdout:   "go: go.mod requires go >= 1.26.0 (running go 1.25.0; GOTOOLCHAIN=local)\nF [100%]\n1 failed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "chained go test json smoke passing then regression zero tests is setup_failed",
			input: VerificationExitInput{
				Command:   "go test -json ./smoke && go test -json ./auth -run TestRegression",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/smoke\"}\n{\"Action\":\"run\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\"}\n{\"Action\":\"start\",\"Package\":\"example.com/auth\"}\n{\"Action\":\"output\",\"Package\":\"example.com/auth\",\"Output\":\"testing: warning: no tests to run\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/auth\"}\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "chained plain go test smoke passing then regression zero tests is setup_failed",
			input: VerificationExitInput{
				Command:   "go test ./smoke && go test ./auth -run TestRegression",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "ok  \texample.com/smoke\t0.010s\ntesting: warning: no tests to run\nok  \texample.com/auth\t0.001s [no tests to run]\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "single go test json invocation with one unmatched package and one passing package still passes",
			input: VerificationExitInput{
				Command:   "go test -json ./...",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/smoke\"}\n{\"Action\":\"run\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\",\"Test\":\"TestSmoke\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/smoke\"}\n{\"Action\":\"start\",\"Package\":\"example.com/empty\"}\n{\"Action\":\"output\",\"Package\":\"example.com/empty\",\"Output\":\"?   \\texample.com/empty\\t[no test files]\\n\"}\n{\"Action\":\"skip\",\"Package\":\"example.com/empty\"}\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
			wantIdentity:       "example.com/smoke::TestSmoke",
		},
		{
			name: "single plain go test invocation with one unmatched package and one passing package still passes",
			input: VerificationExitInput{
				Command:   "go test ./...",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "?   \texample.com/empty\t[no test files]\nok  \texample.com/smoke\t0.010s\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "plain go test passing output followed by failing helper exiting 1 is setup_failed",
			input: VerificationExitInput{
				Command:  "go test ./... && false",
				ExitCode: intPtr(1),
				Stdout:   "ok  \texample.com/smoke\t0.010s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test missing go.mod piped through tee exiting 0 is missing_dependencies",
			input: VerificationExitInput{
				Command:   "go test ./... | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "go: go.mod file not found in current directory or any parent directory; see 'go help modules'\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "pytest bad option piped through tee exiting 0 without summary is setup_failed",
			input: VerificationExitInput{
				Command:   "pytest --badoption | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "ERROR: usage: pytest [options] [file_or_dir]\npytest: error: unrecognized arguments: --badoption\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "subshell grouped go test json zero tests exiting 0 is zero_tests",
			input: VerificationExitInput{
				Command:   "(go test -json ./... -run TestAbsent)",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"output\",\"Package\":\"example.com/p\",\"Output\":\"testing: warning: no tests to run\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "compound passing go test json and pytest bad option piped through tee is setup_failed",
			input: VerificationExitInput{
				Command:   "go test -json ./... && pytest --badoption | tee log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\npytest: error: unrecognized arguments: --badoption\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest warning-only summary exiting 0 is zero_tests",
			input: VerificationExitInput{
				Command:   "pytest -q | tee log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "1 warning in 0.01s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "passing pytest printing expected ModuleNotFoundError in stdout still passes",
			input: VerificationExitInput{
				Command:   "pytest -q -s tests/test_errors.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "expected ModuleNotFoundError: No module named 'optional_dep'\n.\n1 passed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "pytest passing summary followed by failing trailing command exiting 1 is setup_failed",
			input: VerificationExitInput{
				Command:  "pytest tests/test_ok.py && false",
				ExitCode: intPtr(1),
				Stdout:   ". [100%]\n1 passed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest test log line with skipped text does not poison passing summary",
			input: VerificationExitInput{
				Command:   "pytest -q -s tests/test_ok.py",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "Loaded 1 skipped in 0.01s\n.\n1 passed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "chained pytest invocations exiting 0 with second usage error piped through tee is setup_failed",
			input: VerificationExitInput{
				Command:   "pytest -q tests/test_smoke.py; pytest --badoption | tee log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    ". [100%]\n1 passed in 0.01s\nERROR: usage: pytest [options] [file_or_dir]\npytest: error: unrecognized arguments: --badoption\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "go test json repeated package execution where second fails in TestMain is setup_failed",
			input: VerificationExitInput{
				Command:  "go test -json ./pkg/a; go test -json ./pkg/a",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/a\"}\n{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\"}\n{\"Action\":\"start\",\"Package\":\"example.com/a\"}\n{\"Action\":\"run\",\"Package\":\"example.com/a\",\"Test\":\"TestOK\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/a\",\"Test\":\"TestOK\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/a\"}\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "non-terminal [truncated] line inside complete test output does not fail passing command",
			input: VerificationExitInput{
				Command:   "custom-check.sh",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "banner\n[truncated]\nall assertions passed\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "unknown nonzero exit code 42 does not claim assertion proof",
			input: VerificationExitInput{
				Command:  "custom-check.sh",
				ExitCode: intPtr(42),
			},
			wantClass:          VerificationFailureClassUnknownNonZero,
			wantAssertionProof: false,
		},
		{
			name: "cargo test assertion failure",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\ntest auth::tests::rejects_guest ... FAILED\ntest auth::tests::allows_admin ... ok\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo test terse quiet failure records failing test identity",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --quiet",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\n.F\nfailures:\n    auth::tests::rejects_guest --- FAILED\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo test wrapped with or true exiting 0 with failed summary is rejected",
			input: VerificationExitInput{
				Command:   "cargo test --offline || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo test assertion printing failed to download stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest net::tests::rejects_bad_download ... FAILED\n\nfailures:\n---- net::tests::rejects_bad_download stdout ----\nassertion `left == right` failed\n  left: \"failed to download\"\n right: \"ok\"\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "net::tests::rejects_bad_download",
		},
		{
			name: "cargo test custom build script failure is build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error: failed to run custom build command for `demo-sys v0.1.0`\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo test wrapped passing suite followed by offline dependency error is missing_dependencies",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline -p broken || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: failed to download `serde v1.0.219`\nCaused by:\n  attempting to make an HTTP request, but --offline was specified\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "cargo test wrapped passing suite followed by compile error is build_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline -p broken || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: could not compile `broken` (lib test) due to 1 previous error\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo passing compile_fail doctest with nocapture error code still passes",
			input: VerificationExitInput{
				Harness:   PoCHarnessCargoTest,
				Command:   "cargo test --offline -- --nocapture",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\nerror[E0382]: borrow of moved value: `x`\ntest src/lib.rs - guard (line 5) - compile fail ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "cargo nocapture passing compile_fail doctest with failing runtime assertion stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\nerror[E0382]: borrow of moved value: `x`\ntest src/lib.rs - guard (line 5) - compile fail ... ok\ntest src/lib.rs - auth_check (line 19) ... FAILED\n\nfailures:\n---- src/lib.rs - auth_check (line 19) stdout ----\nassertion `left == right` failed\n  left: false\n right: true\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "src/lib.rs - auth_check (line 19)",
		},
		{
			name: "cargo nocapture passing compile_fail doctest with parallel runtime doctest failure stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\nerror[E0382]: borrow of moved value: `x`\ntest src/lib.rs - auth_check (line 19) ... FAILED\ntest src/lib.rs - guard (line 5) - compile fail ... ok\n\nfailures:\n---- src/lib.rs - auth_check (line 19) stdout ----\nassertion `left == right` failed\n  left: false\n right: true\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "src/lib.rs - auth_check (line 19)",
		},
		{
			name: "cargo nocapture passing compile_fail doctest alongside another failing compile doctest is build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\nerror[E0382]: borrow of moved value: `x`\ntest src/lib.rs - guard (line 5) - compile fail ... ok\ntest src/lib.rs - broken (line 19) ... FAILED\n\nfailures:\n---- src/lib.rs - broken (line 19) stdout ----\nerror[E0425]: cannot find value `missing` in this scope\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "pytest failing assertion mentioning failed to download stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessPytest,
				Command:  "pytest tests/test_net.py",
				ExitCode: intPtr(1),
				Stdout:   "E       AssertionError: assert 'failed to download' == 'ok'\n1 failed in 0.01s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
		},
		{
			name: "cargo wrapped passing suite followed by missing bin target is setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline --bin missing || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: no bin target named `missing`.\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo rustdoc test launch failure is setup_failed not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "test src/lib.rs - bar (line 7) ... FAILED\nCouldn't run the test: Permission denied (os error 13)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo test assertion quoting rustdoc compile marker stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest doc::tests::formats_msg ... FAILED\n\nfailures:\n---- doc::tests::formats_msg stdout ----\nassertion `left == right` failed\n  left: \"Couldn't compile the test.\"\n right: \"ok\"\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "doc::tests::formats_msg",
		},
		{
			name: "cargo test compile failure rejected as build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error[E0425]: cannot find value `missing` in this scope\nerror: could not compile `demo` (lib test) due to 1 previous error\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo test missing offline crate rejected as missing_dependencies",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error: failed to select a version for the requirement `serde = \"^1\"`\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "cargo test offline download miss rejected as missing_dependencies",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error: failed to download `serde v1.0.219`\nCaused by:\n  attempting to make an HTTP request, but --offline was specified\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "cargo doctest compile error with failed summary rejected as build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error[E0425]: cannot find value `x` in this scope\ntest src/lib.rs - foo (line 3) ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo rustdoc syntax error rejected as build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "error: expected expression, found `}`\nCouldn't compile the test.\ntest src/lib.rs - bar (line 7) ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo test zero tests rejected",
			input: VerificationExitInput{
				Harness:   PoCHarnessCargoTest,
				Command:   "cargo test --offline",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "cargo test no test targets (empty output) rejected as zero_tests",
			input: VerificationExitInput{
				Harness:   PoCHarnessCargoTest,
				Command:   "cargo test --offline",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "Finished `test` profile [unoptimized + debuginfo] target(s) in 0.12s\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "cargo test assertion failure before pytest in compound command preserves valid assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline && pytest -q",
				ExitCode: intPtr(101),
				Stdout:   "running 2 tests\ntest auth::tests::rejects_guest ... FAILED\ntest auth::tests::allows_admin ... ok\n\ntest result: FAILED. 1 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "go test assertion failure short-circuiting cargo test in compound command preserves valid assertion proof",
			input: VerificationExitInput{
				Command:  "go test -json ./... && cargo test --offline",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"run\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\",\"Test\":\"TestBug\"}\n{\"Action\":\"fail\",\"Package\":\"example.com/p\"}\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "example.com/p::TestBug",
		},
		{
			name: "absolute cargo path zero tests rejected",
			input: VerificationExitInput{
				Command:   "/usr/local/bin/cargo test --offline -- --exact nonexistent_test",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "go test and cargo test both zero tests before false is rejected as zero_tests",
			input: VerificationExitInput{
				Command:  "go test -json ./... -run Absent && cargo test --offline -- --exact absent && false",
				ExitCode: intPtr(1),
				Stdout:   "{\"Action\":\"start\",\"Package\":\"example.com/p\"}\n{\"Action\":\"pass\",\"Package\":\"example.com/p\"}\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "cargo test wrapped passing target followed by abnormal process exit is setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: test failed, to rerun pass `--test crash`\nCaused by:\n  process didn't exit successfully: `target/debug/deps/crash-123` (signal: 11, SIGSEGV: invalid memory reference)\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo test assertion printing cargo error diagnostics inside captured stdout stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest build_log::tests::parses_diagnostics ... FAILED\n\nfailures:\n---- build_log::tests::parses_diagnostics stdout ----\nerror: failed to download `serde v1.0.219`\nerror: could not compile `fixture` (lib test)\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    build_log::tests::parses_diagnostics\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "build_log::tests::parses_diagnostics",
		},
		{
			name: "cargo global offline flag before test subcommand rejects zero tests",
			input: VerificationExitInput{
				Command:   "cargo --offline test -- --exact absent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "cargo nocapture rustdoc compile marker without newline is build_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\nCouldn't compile the test.test src/lib.rs - broken (line 3) ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo truncated output exiting 0 is rejected as setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline | tee test.log",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n[truncated]\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo empty target before false and pytest in compound command does not grant assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline && false && pytest -q",
				ExitCode: intPtr(1),
				Stdout:   "Finished `test` profile [unoptimized + debuginfo] target(s) in 0.05s\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo wrapped passing suite followed by manifest parse error is setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline -p broken || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: failed to parse manifest at `/workspace/broken/Cargo.toml`\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo t alias rejects zero tests",
			input: VerificationExitInput{
				Command:   "cargo t --offline -- --exact absent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "cargo test printing running regression test inside captured stdout stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::regression ... FAILED\n\nfailures:\n---- auth::tests::regression stdout ----\nrunning regression test\nrunning 1 test\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    auth::tests::regression\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::regression",
		},
		{
			name: "cargo test failed summary with exit 143 is timeout not assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(143),
				Stdout:   "test auth::tests::rejects_guest ... FAILED\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassTimeout,
			wantAssertionProof: false,
		},
		{
			name: "cargo ANSI colored compile failure after passing suite is build_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline --color=always -p broken || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n\x1b[1m\x1b[31merror\x1b[0m: could not compile `broken` (lib test) due to 1 previous error\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo passing suite followed by unexpected CLI argument error is setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p good; cargo test --offline --orka-invalid-option || true",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest ok_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: unexpected argument '--orka-invalid-option' found\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo rustdoc directory creation error inside captured section is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest src/lib.rs - bar (line 7) ... FAILED\n\nfailures:\n---- src/lib.rs - bar (line 7) stdout ----\nCouldn't create directory for doctest executables: Read-only file system (os error 30)\n\nfailures:\n    src/lib.rs - bar (line 7)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo rustdoc signalled executable under nocapture is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\nTest executable failed (signal: 11 (SIGSEGV) (core dumped)).\ntest src/lib.rs - crash (line 3) ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo rustdoc normal assertion exit status stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest src/lib.rs - check (line 3) ... FAILED\n\nfailures:\n---- src/lib.rs - check (line 3) stdout ----\nTest executable failed (exit status: 101).\n\nstderr:\nthread 'main' panicked at src/lib.rs:5:5:\nassertion failed\n\nfailures:\n    src/lib.rs - check (line 3)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "src/lib.rs - check (line 3)",
		},
		{
			name: "cargo test printing test result and download error inside captured stdout stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest parser::tests::handles_logs ... FAILED\n\nfailures:\n---- parser::tests::handles_logs stdout ----\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nerror: failed to download `fixture v0.1.0`\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    parser::tests::handles_logs\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::tests::handles_logs",
		},
		{
			name: "chained cargo test passing smoke then zero-test regression is setup_failed",
			input: VerificationExitInput{
				Command:   "cargo test --offline -p smoke && cargo test --offline -p regression -- --exact absent",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest smoke_ok ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "single cargo test invocation with empty target and passing target still passes",
			input: VerificationExitInput{
				Command:   "cargo test --offline",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 1 test\ntest real_test ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "cargo doctest failure with doctest rerun trailer stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --doc",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest src/lib.rs - check (line 3) ... FAILED\n\nfailures:\n---- src/lib.rs - check (line 3) stdout ----\nTest executable failed (exit status: 101).\n\nfailures:\n    src/lib.rs - check (line 3)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: doctest failed, to rerun pass `--doc`\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "src/lib.rs - check (line 3)",
		},
		{
			name: "cargo no-fail-fast multi-target failure trailer stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --no-fail-fast",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 1 test\ntest api::tests::rejects_bypass ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: 2 targets failed:\n    `--lib`\n    `--test integration`\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo captured stdout printing failures delimiter before download error stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest parser::tests::handles_embedded_failures ... FAILED\n\nfailures:\n---- parser::tests::handles_embedded_failures stdout ----\nfailures:\nerror: failed to download `serde v1.0.219`\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    parser::tests::handles_embedded_failures\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::tests::handles_embedded_failures",
		},
		{
			name: "cargo merged rustdoc terminated by signal is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --doc",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest src/lib.rs - merged_crash (line 3) ... FAILED\n\nfailures:\n---- src/lib.rs - merged_crash (line 3) stdout ----\nTest executable failed (terminated by signal).\n\nfailures:\n    src/lib.rs - merged_crash (line 3)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: doctest failed, to rerun pass `--doc`\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo show-output passing lib test followed by empty doctest suite passes",
			input: VerificationExitInput{
				Command:   "cargo test --offline -- --show-output",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\ntest auth::tests::ok ... ok\n\nsuccesses:\n\n---- auth::tests::ok stdout ----\nhello\n\nsuccesses:\n    auth::tests::ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "cargo failed summary without named failing test identity is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo no-fail-fast assertion failure alongside abnormal target process exit is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --no-fail-fast",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: test failed, to rerun pass `--lib`\nCaused by:\n  process didn't exit successfully: `target/debug/deps/integration-123` (exit status: 127)\nerror: 2 targets failed:\n    `--lib`\n    `--test integration`\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo captured stdout containing ImportError or cannot find module stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest parser::tests::handles_foreign_error ... FAILED\n\nfailures:\n---- parser::tests::handles_foreign_error stdout ----\nImportError: No module named demo\ncannot find module providing package example.com/missing\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    parser::tests::handles_foreign_error\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::tests::handles_foreign_error",
		},
		{
			name: "opaque shell wrapper failing with cargo missing package diagnostic is missing_dependencies",
			input: VerificationExitInput{
				Command:  "./ci/test.sh",
				ExitCode: intPtr(1),
				Stdout:   "error: no matching package named `serde` found\nlocation searched: registry `crates-io`\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "passing cargo nocapture test printing cargo download and compile diagnostics still passes",
			input: VerificationExitInput{
				Command:   "cargo test --offline -- --nocapture",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\nerror: failed to download `fixture v0.1.0`\nerror: could not compile `fixture` (lib test)\ntest parser::tests::logs_diagnostics ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "cargo doctest failing with loader exit status 127 or 126 is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --doc",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest src/lib.rs - missing_so (line 3) ... FAILED\n\nfailures:\n---- src/lib.rs - missing_so (line 3) stdout ----\nTest executable failed (exit status: 127).\n\nstderr:\nerror while loading shared libraries: libfoo.so: cannot open shared object file\n\nfailures:\n    src/lib.rs - missing_so (line 3)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: doctest failed, to rerun pass `--doc`\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "cargo captured stdout printing nested test result before ImportError stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest parser::tests::handles_nested_summary ... FAILED\n\nfailures:\n---- parser::tests::handles_nested_summary stdout ----\ntest result: ok. 0 passed; 0 failed\nImportError: No module named nested_fixture\nassertion `left == right` failed\n  left: 1\n right: 2\n\nfailures:\n    parser::tests::handles_nested_summary\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::tests::handles_nested_summary",
		},
		{
			name: "cargo nocapture failed test printing ImportError stays assertion_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline -- --nocapture",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\nImportError: No module named fixture_python_dep\ntest parser::tests::handles_python_fixture ... FAILED\n\nfailures:\n    parser::tests::handles_python_fixture\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::tests::handles_python_fixture",
		},
		{
			name: "passing cargo nocapture test printing literal running 1 test line still passes",
			input: VerificationExitInput{
				Harness:   PoCHarnessCargoTest,
				Command:   "cargo test --offline -- --nocapture",
				Succeeded: true,
				ExitCode:  intPtr(0),
				Stdout:    "running 1 test\nrunning 1 test\ntest parser::tests::logs_runner_banner ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "compound semicolon cargo failure followed by later helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline; pytest -q; exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n1 passed in 0.05s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "compound short-circuit && cargo failure preserves valid assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline && pytest -q",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "compound negated cargo failure before && helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "! cargo test --offline && pytest -q && exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n1 passed in 0.05s\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "single-harness cargo semicolon helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline; exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "single-harness negated cargo && helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "! cargo test --offline && exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "compound negated subshell group cargo failure before && helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "! ( pytest -q && cargo test --offline ) && exit 101",
				ExitCode: intPtr(101),
				Stdout:   "1 passed in 0.05s\nrunning 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "nested negated subshell group cargo failure before && helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "! ( ( true ) && cargo test --offline ) && exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "env -C cargo test followed by semicolon helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "env -C . cargo test --offline; exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "declared cargo-test opaque wrapper followed by semicolon helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "./ci/run-cargo-tests.sh; exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "declared cargo-test standalone opaque wrapper preserves valid assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "./ci/run-cargo-tests.sh",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "declared cargo-test sh -c wrapper with semicolon helper exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "sh -c './ci/run-cargo-tests.sh; exit 101'",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo test with 2>&1 redirection preserves valid assertion proof",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline 2>&1",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "masked wrapped cargo failure followed by zero-test cargo and exit 101 is not valid assertion proof",
			input: VerificationExitInput{
				Command:  "sh -c 'cargo test --offline || true' && cargo test --offline -- --exact absent && exit 101",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "cargo no-fail-fast target crash before summary followed by assertion failure is setup_failed",
			input: VerificationExitInput{
				Harness:  PoCHarnessCargoTest,
				Command:  "cargo test --offline --no-fail-fast",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\nerror: test failed, to rerun pass `--test crash`\nCaused by:\n  process didn't exit successfully: `target/debug/deps/crash-123` (signal: 11, SIGSEGV)\nrunning 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nerror: 2 targets failed:\n    `--test crash`\n    `--lib`\n",
			},
			wantClass:          VerificationFailureClassSetupFailed,
			wantAssertionProof: false,
		},
		{
			name: "shell harness still infers go test build failure",
			input: VerificationExitInput{
				Harness:  PoCHarnessShell,
				Command:  "go test ./... || exit 42",
				ExitCode: intPtr(42),
				Stdout:   "FAIL\texample.com/pkg [build failed]\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "shell harness still infers go test zero tests on success",
			input: VerificationExitInput{
				Harness:   PoCHarnessShell,
				Command:   "go test ./... -run TestMissing",
				Succeeded: true,
				Stdout:    "ok  \texample.com/pkg\t0.001s [no tests to run]\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "shell harness still infers cargo test compile failure",
			input: VerificationExitInput{
				Harness:  PoCHarnessShell,
				Command:  "cargo test --offline || exit 42",
				ExitCode: intPtr(42),
				Stdout:   "error[E0425]: cannot find value `x` in this scope\nerror: could not compile `demo` (lib test) due to 1 previous error\n",
			},
			wantClass:          VerificationFailureClassBuildFailed,
			wantAssertionProof: false,
		},
		{
			name: "shell harness preserves cargo assertion failure classification for custom exit code",
			input: VerificationExitInput{
				Harness:  PoCHarnessShell,
				Command:  "cargo test --offline || exit 42",
				ExitCode: intPtr(42),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "shell harness still infers cargo zero tests on success",
			input: VerificationExitInput{
				Harness:   PoCHarnessShell,
				Command:   "cargo test --offline -- --exact benign_control",
				Succeeded: true,
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "env -S wrapped cargo zero tests on success is classified as zero_tests",
			input: VerificationExitInput{
				Command:   "env -S 'cargo test --offline -- --exact absent'",
				Succeeded: true,
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "env --split-string wrapped cargo assertion failure keeps valid assertion proof",
			input: VerificationExitInput{
				Command:  "env --split-string='-u BAR FOO=1 cargo test --offline'",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "env -iS wrapped sh -c masked cargo failure is not valid assertion proof",
			input: VerificationExitInput{
				Command:  `env -iS 'sh -c "cargo test --offline || true"' && cargo test --offline -- --exact absent && exit 101`,
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\nrunning 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: false,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "env --default-signal without value still infers cargo zero tests on success",
			input: VerificationExitInput{
				Command:   "env --default-signal cargo test --offline -- --exact absent",
				Succeeded: true,
				Stdout:    "running 0 tests\n\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassZeroTests,
			wantAssertionProof: false,
		},
		{
			name: "multiline && continuation preserves cargo valid assertion proof",
			input: VerificationExitInput{
				Command:  "cargo test --offline &&\necho after",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest auth::tests::rejects_guest ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "auth::tests::rejects_guest",
		},
		{
			name: "passing cargo --nocapture output printing process exit fixture is still passed",
			input: VerificationExitInput{
				Harness:   PoCHarnessCargoTest,
				Command:   "cargo test --offline -- --nocapture",
				Succeeded: true,
				Stdout:    "running 1 test\ntest diagnostics::renders_saved_error ... process didn't exit successfully: `demo` (exit status: 1)\nprocess didn't exit successfully: `saved-fixture` (signal: 11, SIGSEGV)\nok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassPassed,
			wantAssertionProof: false,
		},
		{
			name: "mixed cargo and pytest command does not let cargo fixture ImportError mask failing cargo assertion",
			input: VerificationExitInput{
				Command:  "cargo test --offline -- --nocapture && pytest -q",
				ExitCode: intPtr(101),
				Stdout:   "running 1 test\ntest parser::rejects_python_error ... FAILED\nImportError: synthetic fixture\n\nfailures:\n\n    parser::rejects_python_error\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n",
			},
			wantClass:          VerificationFailureClassAssertionFailed,
			wantAssertionProof: true,
			wantIdentity:       "parser::rejects_python_error",
		},
		{
			name: "mixed cargo and pytest command still classifies real pytest missing dependency after cargo passes",
			input: VerificationExitInput{
				Command:  "cargo test --offline && pytest -q",
				ExitCode: intPtr(4),
				Stdout:   "running 1 test\ntest auth::ok ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nModuleNotFoundError: No module named 'missing_dep'\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "mixed cargo and pytest command classifies pytest ModuleNotFoundError with failed summary as missing_dependencies",
			input: VerificationExitInput{
				Command:  "cargo test --offline && pytest -q",
				ExitCode: intPtr(1),
				Stdout:   "running 1 test\ntest auth::ok ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nE   ModuleNotFoundError: No module named 'missing_dep'\n1 failed in 0.02s\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
		{
			name: "mixed cargo and pytest command classifies pytest ModuleNotFoundError collection error summary as missing_dependencies",
			input: VerificationExitInput{
				Command:  "cargo test --offline && pytest -q",
				ExitCode: intPtr(2),
				Stdout:   "running 1 test\ntest auth::ok ... ok\n\ntest result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\nE   ModuleNotFoundError: No module named 'missing_dep'\n1 error in 0.02s\n",
			},
			wantClass:          VerificationFailureClassMissingDeps,
			wantAssertionProof: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyVerificationExit(tc.input)
			if got.Classification != tc.wantClass {
				t.Fatalf("Classification = %q, want %q (msg=%q)", got.Classification, tc.wantClass, got.Message)
			}
			if got.ValidAssertionProof != tc.wantAssertionProof {
				t.Fatalf("ValidAssertionProof = %v, want %v", got.ValidAssertionProof, tc.wantAssertionProof)
			}
			if tc.wantIdentity != "" && got.TestIdentity != tc.wantIdentity {
				t.Fatalf("TestIdentity = %q, want %q", got.TestIdentity, tc.wantIdentity)
			}
		})
	}
}

func TestVerificationRequiresRunnerOutput(t *testing.T) {
	for _, command := range []string{"go test -json ./...", "pytest -q"} {
		for _, code := range []int{0, 1} {
			got := ClassifyVerificationExit(VerificationExitInput{Command: command, Succeeded: code == 0, ExitCode: &code, Stdout: "  \n"})
			if got.Classification != VerificationFailureClassUnavailable || got.ValidAssertionProof {
				t.Errorf("%s with empty output and exit %d: %+v", command, code, got)
			}
		}
	}
}

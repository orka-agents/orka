package security

import (
	"strings"
	"testing"
)

func TestClassifyOpaqueCommandUsesRecognizedTestEvidence(t *testing.T) {
	goFail := "--- FAIL: TestX (0.00s)\n    x_test.go:5: got 1\nFAIL\nFAIL\texample.com/x\t0.1s\n"
	makeTail := "make: *** [Makefile:2: test] Error 1\n"
	for name, tc := range map[string]struct {
		code   int
		stdout string
		class  string
		proof  bool
	}{
		"make with a failing go test":                 {2, goFail + makeTail, VerificationFailureClassAssertionFailed, true},
		"make with other passing packages":            {2, "ok  \texample.com/a\t0.1s\n" + goFail + makeTail, VerificationFailureClassAssertionFailed, true},
		"make with a failing pytest":                  {2, "1 failed, 3 passed in 0.10s\n" + makeTail, VerificationFailureClassAssertionFailed, true},
		"make with a failing cargo test":              {2, "running 1 test\ntest a::b ... FAILED\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n" + makeTail, VerificationFailureClassAssertionFailed, true},
		"make with a compile error":                   {2, "# example.com/x\nx.go:3:1: undefined: y\nFAIL\texample.com/x [build failed]\n" + makeTail, VerificationFailureClassBuildFailed, false},
		"make with failure and compile error":         {2, goFail + "FAIL\texample.com/z [build failed]\n" + makeTail, VerificationFailureClassBuildFailed, false},
		"make without the target":                     {2, "make: *** No rule to make target 'test'.  Stop.\n", VerificationFailureClassUnknownNonZero, false},
		"failing go test and pytest collection error": {2, goFail + "1 error in 0.10s\n" + makeTail, VerificationFailureClassSetupFailed, false},
		"failing pytest and go process crash":         {2, "1 failed in 0.10s\npanic: boom\n\ngoroutine 7 [running]:\nFAIL\texample.com/x\t0.1s\n" + makeTail, VerificationFailureClassSetupFailed, false},
		"failing go test and passing pytest":          {2, goFail + "3 passed in 0.10s\n" + makeTail, VerificationFailureClassAssertionFailed, true},
		"failing pytest and passing go test":          {2, "ok  \texample.com/a\t0.1s\n1 failed in 0.10s\n" + makeTail, VerificationFailureClassAssertionFailed, true},
		"failing go test beside an error log line":    {2, "error: expected by the test\n" + goFail + makeTail, VerificationFailureClassAssertionFailed, true},
		"make with a missing module":                  {2, "x.go:3:8: no required module provides package example.com/y\n" + makeTail, VerificationFailureClassMissingDeps, false},
		"exit 1 with a compile error":                 {1, "FAIL\texample.com/x [build failed]\n", VerificationFailureClassBuildFailed, false},
		"exit 1 with a pytest fixture error":          {1, "1 error in 0.10s\n", VerificationFailureClassSetupFailed, false},
		"exit 1 with an unrecognized message":         {1, "the check failed\n", VerificationFailureClassAssertionFailed, true},
		"opaque exit 1 stays accepted":                {1, "", VerificationFailureClassAssertionFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{Command: "make test", ExitCode: &tc.code, Stdout: tc.stdout})
			if got.Classification != tc.class || got.ValidAssertionProof != tc.proof {
				t.Fatalf("got %+v, want class %s proof %v", got, tc.class, tc.proof)
			}
		})
	}
}

func TestClassifyGoTestCrashExplainsHowToProveIt(t *testing.T) {
	one := 1
	for name, stdout := range map[string]string{
		"json":  `{"Action":"start","Package":"x"}` + "\n" + `{"Action":"run","Package":"x","Test":"TestA"}` + "\n" + `{"Action":"output","Package":"x","Test":"TestA","Output":"panic: assignment to entry in nil map\n"}` + "\n" + `{"Action":"fail","Package":"x"}` + "\n",
		"fatal": `{"Action":"start","Package":"x"}` + "\n" + `{"Action":"run","Package":"x","Test":"TestA"}` + "\n" + `{"Action":"output","Package":"x","Test":"TestA","Output":"fatal error: stack overflow\n"}` + "\n" + `{"Action":"fail","Package":"x"}` + "\n",
		"plain": "panic: assignment to entry in nil map\n\ngoroutine 19 [running]:\nFAIL\tx\t0.005s\nFAIL\n",
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{Harness: PoCHarnessGoTest, Command: "go test ./...", ExitCode: &one, Stdout: stdout})
			if got.Classification != VerificationFailureClassSetupFailed || got.ValidAssertionProof || !strings.Contains(got.Message, "subprocess") {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestClassifyPlainGoPanics(t *testing.T) {
	one := 1
	trace := "\ngoroutine 7 [running]:\nFAIL\tx\t0.005s\nFAIL\n"
	for name, tc := range map[string]struct {
		stdout string
		proof  bool
	}{
		"panic in the test":                {"--- FAIL: TestB (0.00s)\npanic: runtime error: index out of range [3] with length 0 [recovered, repanicked]\n" + trace, true},
		"multi-line panic in the test":     {"--- FAIL: TestB (0.00s)\npanic: one\n\ttwo [recovered, repanicked]\n" + trace, true},
		"failure, then a background panic": {"--- FAIL: TestA (0.00s)\n    x_test.go:4: assertion\npanic: bg\n" + trace, false},
		"failure, then a fatal error":      {"--- FAIL: TestA (0.00s)\nfatal error: stack overflow\n\nruntime stack:\n" + trace, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, input := range []VerificationExitInput{
				{Harness: PoCHarnessGoTest, Command: "go test .", ExitCode: &one, Stdout: tc.stdout},
				{Command: "./verify.sh", ExitCode: &one, Stdout: tc.stdout},
			} {
				got := ClassifyVerificationExit(input)
				if got.ValidAssertionProof != tc.proof || (!tc.proof && got.Classification != VerificationFailureClassSetupFailed) {
					t.Fatalf("%s: got %+v, want proof %v", input.Command, got, tc.proof)
				}
			}
		})
	}
}

func TestClassifyRequiresVisibleGoTestPass(t *testing.T) {
	zero := 0
	for name, tc := range map[string]struct {
		stdout  string
		require bool
		class   string
	}{
		"package result only":          {"ok  \texample.com/x\t0.1s\n", true, VerificationFailureClassUnavailable},
		"package result not required":  {"ok  \texample.com/x\t0.1s\n", false, VerificationFailureClassPassed},
		"verbose pass":                 {"--- PASS: TestX (0.00s)\nPASS\nok  \texample.com/x\t0.1s\n", true, VerificationFailureClassPassed},
		"verbose skip":                 {"--- SKIP: TestX (0.00s)\nPASS\nok  \texample.com/x\t0.1s\n", true, VerificationFailureClassZeroTests},
		"json pass":                    {`{"Action":"run","Package":"x","Test":"T"}` + "\n" + `{"Action":"pass","Package":"x","Test":"T"}` + "\n" + `{"Action":"pass","Package":"x"}`, true, VerificationFailureClassPassed},
		"json skip of the only test":   {`{"Action":"run","Package":"x","Test":"T"}` + "\n" + `{"Action":"skip","Package":"x","Test":"T"}` + "\n" + `{"Action":"pass","Package":"x"}`, true, VerificationFailureClassZeroTests},
		"json stream cut at the limit": {`{"Action":"run","Package":"x","Test":"T"}` + "\n" + `{"Action":"pass","Package":"x","Test":"T"}` + "\n[truncated]", true, VerificationFailureClassSetupFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{
				Harness: PoCHarnessGoTest, Command: "go test ./...", Succeeded: true, ExitCode: &zero, Stdout: tc.stdout, RequireTestPass: tc.require,
			})
			if got.Classification != tc.class {
				t.Fatalf("got %+v, want %s", got, tc.class)
			}
		})
	}
}

func TestWithGoTestJSON(t *testing.T) {
	for command, want := range map[string]string{
		"go test ./...":                         "go test -json ./...",
		" go test ./a -run '^(TestX|TestY)$' ":  "go test -json ./a -run '^(TestX|TestY)$'",
		"go test ./a -run \"$NAME\"":            "go test ./a -run \"$NAME\"",
		"go test ./a -run TestX":                "go test -json ./a -run TestX",
		"go test":                               "go test -json",
		"go test -json ./...":                   "go test -json ./...",
		"go test --json=true ./...":             "go test --json=true ./...",
		"go test -c ./a":                        "go test -c ./a",
		"go test ./json/...":                    "go test -json ./json/...",
		"go test ./a && go test ./b":            "go test ./a && go test ./b",
		"go tests ./a":                          "go tests ./a",
		"make test":                             "make test",
		"sh -c 'go test ./...'":                 "sh -c 'go test ./...'",
		"CGO_ENABLED=0 go test ./...":           "CGO_ENABLED=0 go test -json ./...",
		"GOFLAGS='-count=1 -v' go test ./a":     "GOFLAGS='-count=1 -v' go test -json ./a",
		"A= go -C sub test ./a":                 "A= go -C sub test -json ./a",
		"go -C=sub test ./a":                    "go -C=sub test -json ./a",
		"go -C test build ./a":                  "go -C test build ./a",
		"go test ./a -run TestX -args --custom": "go test ./a -run TestX -args --custom",
	} {
		if got := WithGoTestJSON(command); got != want {
			t.Errorf("WithGoTestJSON(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestWithReadonlyGoModules(t *testing.T) {
	for command, want := range map[string]string{
		"go test -json -mod=vendor ./...":             "go test -json -mod=readonly ./...",
		"go test --mod=vendor ./...":                  "go test -mod=readonly ./...",
		"go test ./a -args -mod=vendor":               "go test ./a -args -mod=vendor",
		"go test -mod=vendor ./... -run '^TestX$'":    "go test -mod=readonly ./... -run '^TestX$'",
		"go test -mod=vendor ./a -run \"it's|b\"":     `go test -mod=readonly ./a -run "it's|b"`,
		"CGO_ENABLED=0 go test -mod=vendor ./...":     "CGO_ENABLED=0 go test -mod=readonly ./...",
		"go -C sub test -mod=vendor ./...":            "go -C sub test -mod=readonly ./...",
		"X=-mod=vendor go test ./...":                 "X=-mod=vendor go test ./...",
		"go test -skip bench -mod=vendor ./...":       "go test -skip bench -mod=readonly ./...",
		"go test ./a -run '-mod=vendor'":              "go test ./a -run '-mod=vendor'",
		"cat docs/-mod=vendor && go test -mod=vendor": "cat docs/-mod=vendor && go test -mod=vendor",
	} {
		if got := WithReadonlyGoModules(command); got != want {
			t.Errorf("WithReadonlyGoModules(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestClassifyCargoShownOutputOfPassingDocTest(t *testing.T) {
	diagnostic := "error[E0308]: mismatched types\n --> src/lib.rs:2:14\n\nerror: aborting due to 1 previous error\n\n"
	pass := "running 2 tests\ntest src/lib.rs - f (line 5) ... ok\ntest src/lib.rs - f (line 1) - compile fail ... ok\n\nsuccesses:\n\n" +
		"---- src/lib.rs - f (line 1) stdout ----\n" + diagnostic +
		"\nsuccesses:\n    src/lib.rs - f (line 1)\n    src/lib.rs - f (line 5)\n\ntest result: ok. 2 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out\n"
	fail := "running 1 test\ntest src/lib.rs - f (line 1) ... FAILED\n\nfailures:\n\n" +
		"---- src/lib.rs - f (line 1) stdout ----\n" + diagnostic + "Couldn't compile the test.\n" +
		"\nfailures:\n    src/lib.rs - f (line 1)\n\ntest result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out\n"
	for name, tc := range map[string]struct {
		code   int
		stdout string
		class  string
	}{
		"passing compile_fail":                         {0, pass, VerificationFailureClassPassed},
		"same name fails to compile in the next crate": {101, pass + fail, VerificationFailureClassBuildFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{
				Harness: PoCHarnessCargoTest, Command: "cargo test --offline -- --show-output", Succeeded: tc.code == 0, ExitCode: &tc.code, Stdout: tc.stdout,
			})
			if got.Classification != tc.class {
				t.Fatalf("got %+v, want %s", got, tc.class)
			}
		})
	}
}

func TestDirectTestHarness(t *testing.T) {
	for command, want := range map[string]string{
		"go test ./...": PoCHarnessGoTest,
		"CGO_ENABLED=1 go test -run '^TestX$' ./...": PoCHarnessGoTest,
		"go -C=sub test ./...":                       PoCHarnessGoTest,
		"go --C sub test ./...":                      PoCHarnessGoTest,
		"go --C=sub test ./...":                      PoCHarnessGoTest,
		"go -C":                                      "",
		"cargo --offline --locked test":              PoCHarnessCargoTest,
		"cargo --offline build":                      "",
		"python3 -B -m pytest -q":                    PoCHarnessPytest,
		"python3 -B script.py":                       "",
		"go -C sub test ./...":                       PoCHarnessGoTest,
		"/usr/local/go/bin/go test .":                PoCHarnessGoTest,
		"python3 -m pytest -q":                       PoCHarnessPytest,
		"cargo +stable test --offline":               PoCHarnessCargoTest,
		"cargo t":                                    PoCHarnessCargoTest,
		"go vet ./...":                               "",
		"make test":                                  "",
		"cd sub && go test ./...":                    "",
		"go test ./... | tee log":                    "",
		"go test ./... || exit 42":                   "",
		"sh -c 'go test ./...'":                      "",
		"go test ./a -run \"$NAME\"":                 "",
		"go test ./a -run 'TestX":                    "",
		"cat > /tmp/a.go <<'EOF'\n// it can't happen\nEOF\ngo test ./...": "",
	} {
		if got := directTestHarness(command); got != want {
			t.Errorf("directTestHarness(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestClassifyScriptEvidence(t *testing.T) {
	goFail := "--- FAIL: TestX (0.00s)\nFAIL\nFAIL\tx\t0.1s\n"
	compile := "# command-line-arguments\n/tmp/poc/main.go:5:15: undefined: x\n"
	heredoc := "cat > /tmp/a_test.go <<'EOF'\n// it can't happen\nEOF\ngo test ./p -run TestPoC"
	for name, tc := range map[string]struct {
		harness, command string
		code, expected   int
		stdout, class    string
		proof            bool
	}{
		"declared defect code":                   {PoCHarnessShell, "/tmp/poc", 42, 42, "", VerificationFailureClassAssertionFailed, true},
		"declared code from a crash":             {PoCHarnessShell, "/tmp/poc", 42, 42, "panic: boom\n\ngoroutine 1 [running]:\nFAIL\tx\t0.1s\n", VerificationFailureClassAssertionFailed, true},
		"declared code hides a build failure":    {PoCHarnessShell, "go test . || exit 42", 42, 42, "FAIL\tx [build failed]\n", VerificationFailureClassBuildFailed, false},
		"declared code hides a missing module":   {PoCHarnessShell, "go test . || exit 42", 42, 42, "x.go:3:8: module lookup disabled by GOPROXY=off\n", VerificationFailureClassMissingDeps, false},
		"highest declared code":                  {PoCHarnessShell, "/tmp/poc", 124, 124, "", VerificationFailureClassAssertionFailed, true},
		"undeclared code":                        {PoCHarnessShell, "/tmp/poc", 42, 0, "", VerificationFailureClassSetupFailed, false},
		"another code":                           {PoCHarnessShell, "/tmp/poc", 43, 42, "", VerificationFailureClassSetupFailed, false},
		"generic code cannot be declared":        {PoCHarnessShell, "/tmp/poc", 1, 1, "", VerificationFailureClassSetupFailed, false},
		"rust panic code cannot be declared":     {PoCHarnessShell, "/tmp/poc", 101, 101, "", VerificationFailureClassSetupFailed, false},
		"go run compile error":                   {PoCHarnessShell, "go run /tmp/poc/main.go", 1, 0, compile, VerificationFailureClassSetupFailed, false},
		"wrapped failing go test":                {PoCHarnessShell, "cd a && go test .", 1, 0, goFail, VerificationFailureClassAssertionFailed, true},
		"wrapped passing go test":                {PoCHarnessShell, "cd a && go test .", 0, 42, "ok  \tx\t0.1s\n", VerificationFailureClassPassed, false},
		"wrapped go test without tests":          {PoCHarnessShell, heredoc, 0, 42, "ok  \tx\t0.1s [no tests to run]\n", VerificationFailureClassZeroTests, false},
		"operator script without tests":          {"", heredoc, 0, 0, "ok  \tx\t0.1s [no tests to run]\n", VerificationFailureClassZeroTests, false},
		"operator script hides a failure":        {"", "go test . | tee log", 0, 0, goFail, VerificationFailureClassAssertionFailed, false},
		"operator script fails after tests pass": {"", "go test . && ./lint.sh", 1, 0, "ok  \tx\t0.1s\n", VerificationFailureClassSetupFailed, false},
		"pipe hides a cargo compile error":       {"", "cargo test --offline | tee log", 0, 0, "   Compiling x v0.1.0\nerror[E0308]: mismatched types\nerror: could not compile `x` (lib test) due to 1 previous error\n", VerificationFailureClassBuildFailed, false},
		"pipe hides a colored compile error":     {"", "cargo test | tee log", 0, 0, "\x1b[1m\x1b[31merror\x1b[0m\x1b[1m: could not compile\x1b[0m `x`\n", VerificationFailureClassBuildFailed, false},
		"pipe hides a cargo manifest error":      {"", "cargo test | tee log", 0, 0, "error: failed to parse manifest at `/workspace/Cargo.toml`\n", VerificationFailureClassSetupFailed, false},
		"pipe hides a missing crate":             {"", "cargo test --offline | tee log", 0, 0, "error: no matching package named `itoa` found\n", VerificationFailureClassMissingDeps, false},
		"script prints an unrelated error":       {"", "./verify.sh", 0, 0, "error: expected rejection seen\n", VerificationFailureClassPassed, false},
		"go failure beside a manifest error":     {"", "make test", 2, 0, goFail + "error: failed to parse manifest at `/workspace/Cargo.toml`\nmake: *** Error 1\n", VerificationFailureClassSetupFailed, false},
		"make echoes the toolchain setting":      {"", "make test", 0, 0, "GOTOOLCHAIN=local go test ./...\nok  \tx\t0.1s\n", VerificationFailureClassPassed, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{
				Harness: tc.harness, Command: tc.command, Succeeded: tc.code == 0, ExitCode: &tc.code,
				ExpectedExitCode: tc.expected, Stdout: tc.stdout, RequireTestPass: true,
			})
			if got.Classification != tc.class || got.ValidAssertionProof != tc.proof {
				t.Fatalf("got %+v, want class %s proof %v", got, tc.class, tc.proof)
			}
		})
	}
}

func TestClassifyPytestSubtests(t *testing.T) {
	for name, tc := range map[string]struct {
		code    int
		summary string
		class   string
	}{
		"passing subtests":      {0, "1 passed, 2 subtests passed in 0.00s", VerificationFailureClassPassed},
		"failing with subtests": {1, "=== 1 failed, 1 passed, 3 subtests passed in 0.03s ===", VerificationFailureClassAssertionFailed},
		"test prints a summary": {0, "1 failed in 0.01s\n1 passed in 0.02s", VerificationFailureClassPassed},
		"plugin subtests fail":  {1, "2 subtests failed, 1 passed in 0.03s", VerificationFailureClassAssertionFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{Harness: PoCHarnessPytest, Command: "pytest", Succeeded: tc.code == 0, ExitCode: &tc.code, Stdout: tc.summary + "\n"})
			if got.Classification != tc.class {
				t.Fatalf("got %+v, want %s", got, tc.class)
			}
		})
	}
}

func TestRewritesKeepTheOriginalArguments(t *testing.T) {
	command := `A= B='x y' go -C sub test -mod=vendor ./cmd/* -run "it's|b" -skip '$x' ''`
	want := `A= B='x y' go -C sub test -json -mod=readonly ./cmd/* -run "it's|b" -skip '$x' ''`
	if got := WithGoTestJSON(WithReadonlyGoModules(command)); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestClassifyGoJSONCrashOutsideATest(t *testing.T) {
	one := 1
	failed := `{"Action":"start","Package":"x"}` + "\n" + `{"Action":"run","Package":"x","Test":"T"}` + "\n" + `{"Action":"fail","Package":"x","Test":"T"}` + "\n"
	other := `{"Action":"start","Package":"y"}` + "\n" + `{"Action":"run","Package":"y","Test":"T"}` + "\n" + `{"Action":"pass","Package":"y","Test":"T"}` + "\n"
	panicIn := func(pkg string) string {
		return `{"Action":"output","Package":"` + pkg + `","Output":"panic: after\n"}` + "\n"
	}
	end := `{"Action":"fail","Package":"x"}` + "\n"
	for name, tc := range map[string]struct {
		stdout string
		proof  bool
	}{
		"failure only":                          {failed + end, true},
		"crash after the tests":                 {failed + panicIn("x") + end, false},
		"same package failed after a clean run": {strings.ReplaceAll(other, `"y"`, `"x"`) + panicIn("x") + `{"Action":"pass","Package":"x"}` + "\n" + failed + end, true},
		"crash, then a clean failing run":       {failed + panicIn("x") + end + failed + end, false},
		"passing package prints a panic header": {other + panicIn("y") + `{"Action":"pass","Package":"y"}` + "\n" + failed + end, true},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyVerificationExit(VerificationExitInput{Harness: PoCHarnessGoTest, Command: "go test -json ./...", ExitCode: &one, Stdout: tc.stdout})
			if got.ValidAssertionProof != tc.proof || (!tc.proof && got.Classification != VerificationFailureClassSetupFailed) {
				t.Fatalf("got %+v, want proof %v", got, tc.proof)
			}
		})
	}
}

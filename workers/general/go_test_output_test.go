/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/security"
)

func compactGoTestOutput(t *testing.T, raw []byte, chunk int) string {
	t.Helper()
	var out bytes.Buffer
	compactor := newGoTestOutputCompactor(&out)
	for len(raw) > 0 {
		n := min(chunk, len(raw))
		written, err := compactor.Write(raw[:n])
		require.NoError(t, err)
		require.Equal(t, n, written)
		raw = raw[n:]
	}
	require.NoError(t, compactor.Close())
	return out.String()
}

func TestGoTestOutputCompactorKeepsTheVerdictOfRealRuns(t *testing.T) {
	const source = `package x
import ("fmt"; "os"; "strings"; "testing"; "time")
func TestPass(t *testing.T) {
	for i := range 300 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { t.Log(strings.Repeat("noise ", 60)) })
	}
}
func TestSkip(t *testing.T) { t.Skip("later") }
func TestMode(t *testing.T) {
	switch os.Getenv("MODE") {
	case "fail": t.Log("the reason"); t.Fatal("assertion")
	case "crash": go func() { var m map[string]int; m["a"] = 1 }(); time.Sleep(10 * time.Second)
	}
}
`
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n\ngo 1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x_test.go"), []byte(source), 0o644))
	for mode, tc := range map[string]struct{ run, class string }{
		"pass":  {".", security.VerificationFailureClassPassed},
		"skip":  {"TestSkip", security.VerificationFailureClassZeroTests},
		"fail":  {".", security.VerificationFailureClassAssertionFailed},
		"crash": {".", security.VerificationFailureClassSetupFailed},
	} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command("go", "test", "-json", "-run", tc.run, ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "MODE="+mode, "GOFLAGS=", "GOWORK=off")
			raw, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				code = 1
			}
			compact := compactGoTestOutput(t, raw, 7)
			classify := func(stdout string) security.VerificationExitAssessment {
				return security.ClassifyVerificationExit(security.VerificationExitInput{
					Harness: security.PoCHarnessGoTest, Command: "go test -json .",
					Succeeded: code == 0, ExitCode: &code, Stdout: stdout, RequireTestPass: true,
				})
			}
			want := classify(string(raw))
			require.Equal(t, tc.class, want.Classification)
			require.Equal(t, want, classify(compact))
			if tc.run == "." {
				require.Less(t, len(compact), len(raw)/3)
				require.NotContains(t, compact, "noise")
			}
			if mode == "fail" {
				require.Contains(t, compact, "the reason")
			}
			if mode == "crash" {
				require.Contains(t, compact, "panic: assignment to entry in nil map")
			}
		})
	}
}

func TestGoTestOutputCompactorPassesOtherOutputThrough(t *testing.T) {
	long := strings.Repeat("x", goTestOutputMaxLineBytes+10)
	raw := "go: downloading x\n{not json}\n{\"other\":true}\n" + long + "\nno newline at the end"
	require.Equal(t, raw, compactGoTestOutput(t, []byte(raw), 4096))
}

func TestGoTestOutputCompactorBoundsFailureOutput(t *testing.T) {
	var raw strings.Builder
	raw.WriteString(`{"Action":"run","Package":"x","Test":"T"}` + "\n")
	for i := range 5000 {
		fmt.Fprintf(&raw, `{"Action":"output","Package":"x","Test":"T","Output":"line %d\n"}`+"\n", i)
	}
	raw.WriteString(`{"Action":"fail","Package":"x","Test":"T"}` + "\n")
	compact := compactGoTestOutput(t, []byte(raw.String()), 1000)
	require.Contains(t, compact, "line 4999")
	require.NotContains(t, compact, "line 0\\n")
	require.Less(t, len(compact), 20*goTestOutputMaxPerTestBytes)
}

func TestGoTestOutputCompactorBoundsAllHeldOutput(t *testing.T) {
	compactor := newGoTestOutputCompactor(io.Discard)
	line := strings.Repeat("x", goTestOutputMaxPerTestBytes)
	for i := range 2 * goTestOutputMaxHeldBytes / goTestOutputMaxPerTestBytes {
		_, err := fmt.Fprintf(compactor, `{"Action":"output","Package":"x","Test":"T%d","Output":%q}`+"\n", i, line)
		require.NoError(t, err)
	}
	require.LessOrEqual(t, compactor.bytes, goTestOutputMaxHeldBytes)
}

func TestGoTestOutputCompactorKeepsTheCrashHeaderOfALongTrace(t *testing.T) {
	var raw strings.Builder
	raw.WriteString(`{"Action":"start","Package":"x"}` + "\n" + `{"Action":"run","Package":"x","Test":"T"}` + "\n")
	raw.WriteString(`{"Action":"output","Package":"x","Test":"T","Output":"fatal error: stack overflow\n"}` + "\n")
	for i := range 2000 {
		fmt.Fprintf(&raw, `{"Action":"output","Package":"x","Test":"T","Output":"frame %d\n"}`+"\n", i)
	}
	raw.WriteString(`{"Action":"fail","Package":"x"}` + "\n")
	code := 1
	got := security.ClassifyVerificationExit(security.VerificationExitInput{
		Harness: security.PoCHarnessGoTest, ExitCode: &code, Stdout: compactGoTestOutput(t, []byte(raw.String()), 999),
	})
	require.Contains(t, got.Message, "subprocess")
}

func TestCompactGoTestOutputKeepsTheCommandExitCode(t *testing.T) {
	for script, want := range map[string]int{"exit 0": 0, "echo hi; exit 1": 1, "exit 125": 125, "exit 42": 42} {
		var out bytes.Buffer
		err := runVerificationCommandWithCompactGoTestOutput([]string{"/bin/sh", "-c", script}, &out)
		if want == 0 {
			require.NoError(t, err)
			continue
		}
		require.Equal(t, want, generalWorkerExitCode(err), script)
	}
}

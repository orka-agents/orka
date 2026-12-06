//go:build linux

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	validationOutputTailSeccompProbeEnv = "ORKA_VALIDATION_OUTPUT_TAIL_SECCOMP_PROBE"
	validationOutputTailSocketChildEnv  = "ORKA_VALIDATION_OUTPUT_TAIL_SOCKET_CHILD"
	validationOutputTailLogEnv          = "ORKA_VALIDATION_OUTPUT_TAIL_LOG"
	validationOutputTailReaperProbeEnv  = "ORKA_VALIDATION_OUTPUT_TAIL_REAPER_PROBE"
)

func stubValidationOutputTailSandbox(t *testing.T) string {
	t.Helper()
	originalProcessLimit := validationProcessLimitInstall
	originalInstall := validationNetworkSandboxInstall
	originalExec := validationNetworkSandboxExec
	originalStart := validationOutputTailStart
	originalLog := validationTerminationLogPath
	t.Cleanup(func() {
		validationProcessLimitInstall = originalProcessLimit
		validationNetworkSandboxInstall = originalInstall
		validationNetworkSandboxExec = originalExec
		validationOutputTailStart = originalStart
		validationTerminationLogPath = originalLog
	})
	validationProcessLimitInstall = func() error { return nil }
	validationNetworkSandboxInstall = func() error { return nil }
	validationNetworkSandboxExec = func(string, []string, []string) error {
		t.Fatal("output tail mode must not exec over the capturing process")
		return nil
	}
	validationTerminationLogPath = filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(validationTerminationLogPath, []byte("written by the command"), 0o600); err != nil {
		t.Fatal(err)
	}
	return validationTerminationLogPath
}

func readValidationTerminationLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRunValidationNetworkSandboxOutputTailKeepsLineAlignedTail(t *testing.T) {
	logPath := stubValidationOutputTailSandbox(t)
	script := `i=0; while [ $i -lt 64 ]; do printf 'line %02d\n' $i; i=$((i+1)); done; echo "go:13:1: gofmt" >&2`

	err := runValidationNetworkSandbox(validationTailArgsBytes(64, script))
	if err != nil {
		t.Fatalf("runValidationNetworkSandbox() error = %v", err)
	}
	got := readValidationTerminationLog(t, logPath)
	want := "line 58\nline 59\nline 60\nline 61\nline 62\nline 63\ngo:13:1: gofmt\n"
	if got != want {
		t.Fatalf("termination log = %q, want %q", got, want)
	}
	if len(got) > 64 {
		t.Fatalf("termination log has %d bytes, want at most 64", len(got))
	}
}

func TestRunValidationNetworkSandboxOutputTailRedactsAcrossTheCut(t *testing.T) {
	logPath := stubValidationOutputTailSandbox(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	script := fmt.Sprintf(`printf 'header\n'; printf 'Authorization: Bearer %s trailing\n'`, secret)

	if err := runValidationNetworkSandbox(validationTailArgsBytes(64, script)); err != nil {
		t.Fatalf("runValidationNetworkSandbox() error = %v", err)
	}
	got := readValidationTerminationLog(t, logPath)
	if strings.Contains(got, "aaaaaaaa") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("termination log = %q, want the straddling credential redacted before the cut", got)
	}
	if len(got) > 64 {
		t.Fatalf("termination log has %d bytes, want at most 64", len(got))
	}
}

func TestRenderValidationOutputTailDropsPartialFirstLineAfterWrap(t *testing.T) {
	got := renderValidationOutputTail([]byte("en=abc123\nnext line\n"), true, 64)
	if got != "next line\n" {
		t.Fatalf("renderValidationOutputTail() = %q, want the partial first line dropped", got)
	}
	got = renderValidationOutputTail([]byte("\xff\xfeok\n"), false, 64)
	if got != "�ok\n" {
		t.Fatalf("renderValidationOutputTail() = %q, want invalid UTF-8 replaced", got)
	}
}

func TestValidationOutputTailBufferKeepsOnlyTheLimit(t *testing.T) {
	buffer := newValidationOutputTailBuffer(8)
	for _, chunk := range []string{"abc", "defgh", "ij", strings.Repeat("z", 20) + "tail1234"} {
		if n, err := buffer.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	data, wrapped := buffer.contents()
	if string(data) != "tail1234" || !wrapped {
		t.Fatalf("contents() = %q, %v, want tail1234, true", data, wrapped)
	}
}

func TestRunValidationNetworkSandboxOutputTailPassesThroughExitStatus(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   int
	}{
		{name: "command failure", script: "echo failing; exit 3", want: 3},
		{name: "killed by signal", script: "echo killed; kill -KILL $$", want: 137},
		{name: "unavailable status cannot be forged", script: "exit 125", want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logPath := stubValidationOutputTailSandbox(t)
			err := runValidationNetworkSandbox(validationTailArgsBytes(128, tt.script))
			var exitErr validationCommandExitError
			if !errors.As(err, &exitErr) || errors.Is(err, errValidationCommandUnavailable) {
				t.Fatalf("runValidationNetworkSandbox() error = %v, want a command exit status", err)
			}
			if got := generalWorkerExitCode(err); got != tt.want {
				t.Fatalf("generalWorkerExitCode() = %d, want %d", got, tt.want)
			}
			if got := readValidationTerminationLog(t, logPath); strings.Contains(got, "written by the command") {
				t.Fatalf("termination log = %q, want it replaced by the captured tail", got)
			}
		})
	}
}

func TestRunValidationNetworkSandboxOutputTailStartFailureIsUnavailable(t *testing.T) {
	stubValidationOutputTailSandbox(t)
	startErr := errors.New("shell missing")
	validationOutputTailStart = func(*exec.Cmd) error { return startErr }

	err := runValidationNetworkSandbox(validationTailArgsBytes(64, "true"))
	if !errors.Is(err, startErr) || !errors.Is(err, errValidationCommandUnavailable) {
		t.Fatalf("runValidationNetworkSandbox() error = %v, want start failure", err)
	}
	if got := generalWorkerExitCode(err); got != workerenv.RepositoryValidationUnavailableExitCode {
		t.Fatalf("generalWorkerExitCode() = %d, want %d", got, workerenv.RepositoryValidationUnavailableExitCode)
	}
}

func TestRunValidationNetworkSandboxRejectsInvalidOutputTail(t *testing.T) {
	stubValidationOutputTailSandbox(t)
	for _, flag := range []string{"=0", "=4097", "=-1", "=x", ""} {
		err := runValidationNetworkSandbox([]string{workerenv.RepositoryValidationOutputTailFlag + flag, "/bin/true"})
		if !errors.Is(err, errValidationCommandUnavailable) {
			t.Fatalf("flag %q error = %v, want unavailable", flag, err)
		}
	}
}

func TestRunValidationNetworkSandboxOutputTailReapsOrphansAsInit(t *testing.T) {
	if os.Getenv(validationOutputTailReaperProbeEnv) == "1" {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationReapsOrphans = func() bool { return true }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `i=0; while [ $i -lt 40 ]; do (sleep 0.01 &); i=$((i+1)); done; sleep 0.5; echo finished`
		if err := runValidationNetworkSandbox(validationTailArgsBytes(64, script)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		pid, err := unix.Wait4(-1, nil, unix.WNOHANG, nil)
		if err == nil && pid > 0 {
			fmt.Fprintf(os.Stderr, "orphan %d was left unreaped\n", pid)
			os.Exit(4)
		}
		os.Exit(0)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "termination-log")
	command := exec.Command(executable, "-test.run=^TestRunValidationNetworkSandboxOutputTailReapsOrphansAsInit$")
	command.Env = append(os.Environ(), validationOutputTailReaperProbeEnv+"=1", validationOutputTailLogEnv+"="+logPath)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("orphan reaper probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); got != "finished\n" {
		t.Fatalf("termination log = %q, want finished", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailChildKeepsSeccompFilter(t *testing.T) {
	if os.Getenv(validationOutputTailSocketChildEnv) == "1" {
		socket, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			_ = unix.Close(socket)
			fmt.Println("AF_INET socket was allowed")
			os.Exit(1)
		}
		if !errors.Is(err, unix.ENETUNREACH) {
			fmt.Printf("AF_INET socket error = %v\n", err)
			os.Exit(1)
		}
		fmt.Println("AF_INET socket refused")
		os.Exit(0)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(validationOutputTailSeccompProbeEnv) == "1" {
		runtime.LockOSThread()
		validationProcessLimitInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		err := runValidationNetworkSandbox([]string{
			workerenv.RepositoryValidationOutputTailFlag + "=256",
			"/usr/bin/env", validationOutputTailSocketChildEnv + "=1",
			executable, "-test.run=^TestRunValidationNetworkSandboxOutputTailChildKeepsSeccompFilter$",
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(generalWorkerExitCode(err))
		}
		os.Exit(0)
	}

	logPath := filepath.Join(t.TempDir(), "termination-log")
	command := exec.Command(executable, "-test.run=^TestRunValidationNetworkSandboxOutputTailChildKeepsSeccompFilter$")
	command.Env = append(os.Environ(), validationOutputTailSeccompProbeEnv+"=1", validationOutputTailLogEnv+"="+logPath)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("seccomp output tail probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); !strings.Contains(got, "AF_INET socket refused") {
		t.Fatalf("termination log = %q, want the child's socket refusal", got)
	}
}

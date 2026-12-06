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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	validationTailHardeningProbeEnv = "ORKA_VALIDATION_TAIL_HARDENING_PROBE"
	validationTailReadyFileEnv      = "ORKA_VALIDATION_TAIL_READY_FILE"
)

func runValidationTailHardeningProbe(t *testing.T, test, mode string, env ...string) (*exec.Cmd, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "termination-log")
	command := exec.Command(executable, "-test.run=^"+test+"$")
	command.Env = append(os.Environ(), validationTailHardeningProbeEnv+"="+mode, validationOutputTailLogEnv+"="+logPath)
	command.Env = append(command.Env, env...)
	return command, logPath
}

func validationTailArgs(script string, args ...string) []string {
	return validationTailArgsBytes(64, script, args...)
}

func validationTailArgsBytes(outputTailBytes int, script string, args ...string) []string {
	flag := workerenv.RepositoryValidationOutputTailFlag + "=" + strconv.Itoa(outputTailBytes)
	command := []string{flag, "/bin/sh", "-c", script}
	if len(args) > 0 {
		command = append(append(command, "sh"), args...)
	}
	return command
}

func validationTailProbe(mode string) bool {
	return os.Getenv(validationTailHardeningProbeEnv) == mode
}

func exitValidationTailProbe(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(generalWorkerExitCode(err))
	}
	os.Exit(0)
}

func TestValidationNetworkSandboxFiltersEveryThread(t *testing.T) {
	if validationTailProbe("tsync") {
		runtime.LockOSThread()
		for range 8 {
			go func() { time.Sleep(time.Second) }()
		}
		if err := installValidationNetworkSandbox(); err != nil {
			exitValidationTailProbe(err)
		}
		tasks, err := os.ReadDir("/proc/self/task")
		if err != nil {
			exitValidationTailProbe(err)
		}
		for _, task := range tasks {
			status, err := os.ReadFile(filepath.Join("/proc/self/task", task.Name(), "status"))
			if err != nil {
				exitValidationTailProbe(err)
			}
			if !strings.Contains(string(status), "\nSeccomp:\t2\n") {
				fmt.Fprintf(os.Stderr, "thread %s runs without the seccomp filter\n", task.Name())
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	command, _ := runValidationTailHardeningProbe(t, "TestValidationNetworkSandboxFiltersEveryThread", "tsync")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("thread filter probe failed: %v\n%s", err, output)
	}
}

func TestRunValidationNetworkSandboxOutputTailSupervisorIsNotInspectable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any process's environment")
	}
	if validationTailProbe("dumpable") {
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `if cat "/proc/$PPID/environ" >/dev/null 2>&1; then echo readable; else echo protected; fi`
		exitValidationTailProbe(runValidationNetworkSandbox(validationTailArgs(script)))
	}
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "dumpable")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("dumpable probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); got != "protected\n" {
		t.Fatalf("command saw the supervisor as %q, want protected", got)
	}
}

func killValidationTestChildren() {
	pid := strconv.Itoa(os.Getpid())
	children, err := os.ReadFile(filepath.Join("/proc", pid, "task", pid, "children"))
	if err != nil {
		return
	}
	for field := range strings.FieldsSeq(string(children)) {
		if child, err := strconv.Atoi(field); err == nil {
			_ = unix.Kill(child, unix.SIGKILL)
		}
	}
}

func TestRunValidationNetworkSandboxOutputTailStopsDescendantsBeforeWriting(t *testing.T) {
	if validationTailProbe("descendants") {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			exitValidationTailProbe(err)
		}
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationReapsOrphans = func() bool { return true }
		validationKillDescendants = killValidationTestChildren
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `log="$1"; (sleep 1; echo forged >"$log") & (sleep 30 &); echo before`
		started := time.Now()
		err := runValidationNetworkSandbox(validationTailArgs(script, validationTerminationLogPath))
		if err == nil && time.Since(started) > 1500*time.Millisecond {
			err = fmt.Errorf("validation waited %s for lingering descendants", time.Since(started))
		}
		if err == nil {
			if pid, waitErr := unix.Wait4(-1, nil, unix.WNOHANG, nil); waitErr == nil && pid > 0 {
				err = fmt.Errorf("descendant %d was left unreaped", pid)
			}
		}
		time.Sleep(1500 * time.Millisecond)
		exitValidationTailProbe(err)
	}
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "descendants")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("descendant probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); got != "before\n" {
		t.Fatalf("termination log = %q, want the captured tail, not a descendant's rewrite", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailDoesNotHangOnBackgroundWriter(t *testing.T) {
	logPath := stubValidationOutputTailSandbox(t)
	started := time.Now()
	err := runValidationNetworkSandbox(validationTailArgs("sleep 8 & echo done"))
	if err != nil {
		t.Fatalf("runValidationNetworkSandbox() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("validation took %s with a background writer holding the pipe", elapsed)
	}
	if got := readValidationTerminationLog(t, logPath); got != "done\n" {
		t.Fatalf("termination log = %q, want done", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailForwardsTermination(t *testing.T) {
	if validationTailProbe("sigterm") {
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `trap 'echo terminated; exit 143' TERM; echo started; touch "$1"; sleep 30 & wait $!`
		ready := os.Getenv(validationTailReadyFileEnv)
		exitValidationTailProbe(runValidationNetworkSandbox(validationTailArgs(script, ready)))
	}
	ready := filepath.Join(t.TempDir(), "ready")
	readyEnv := validationTailReadyFileEnv + "=" + ready
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "sigterm", readyEnv)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			t.Fatal("validation command never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := command.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 143 {
		t.Fatalf("supervisor exit = %v, want 143 from the forwarded termination", err)
	}
	if got := readValidationTerminationLog(t, logPath); got != "started\nterminated\n" {
		t.Fatalf("termination log = %q, want the tail written after termination", got)
	}
}

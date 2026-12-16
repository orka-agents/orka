//go:build linux

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunValidationNetworkSandboxOutputTailSurvivesSignalsFromTheCommand(t *testing.T) {
	if validationTailProbe("signals") {
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `printf 'forged\n' >"$1"; kill -HUP $PPID; kill -QUIT $PPID; sleep 0.2; echo survived`
		exitValidationTailProbe(runValidationNetworkSandbox(validationTailArgs(script, validationTerminationLogPath)))
	}
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "signals")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("signal probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); got != "survived\n" {
		t.Fatalf("termination log = %q, want the supervisor's redacted tail", got)
	}
}

func TestRenderValidationOutputTailDropsOverlongLine(t *testing.T) {
	input := []byte(strings.Repeat("x", 100))
	for _, wrapped := range []bool{false, true} {
		for _, limit := range []int{1, 16, 64} {
			want := ""
			if limit >= len(validationOutputTailTruncated) {
				want = validationOutputTailTruncated
			}
			if got := renderValidationOutputTail(input, wrapped, limit); got != want || len(got) > limit {
				t.Fatalf("renderValidationOutputTail(wrapped=%v, limit=%d) = %q, want %q", wrapped, limit, got, want)
			}
		}
	}
	if got := renderValidationOutputTail([]byte("ok"), false, 2); got != "ok" {
		t.Fatalf("renderValidationOutputTail() = %q, want the complete short line", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailDropsCredentialCutByTheBuffer(t *testing.T) {
	logPath := stubValidationOutputTailSandbox(t)
	header := "eyJhbGciOiJIUzI1NiJ9"
	script := `printf 'start\n'; printf '%s.' "$1"; i=0; ` +
		`while [ $i -lt 40 ]; do printf 'payloadpayload'; i=$((i+1)); done; printf '.signaturesignature'`
	if err := runValidationNetworkSandbox(validationTailArgs(script, header)); err != nil {
		t.Fatalf("runValidationNetworkSandbox() error = %v", err)
	}
	got := readValidationTerminationLog(t, logPath)
	if got != validationOutputTailTruncated {
		t.Fatal("expected only the truncation marker when the capture buffer wrapped")
	}
}

func TestRenderValidationOutputTailOmitsWrappedPrivateKeyBlock(t *testing.T) {
	buffer := newValidationOutputTailBuffer(256)
	output := "-----BEGIN PRIVATE KEY-----\n" +
		strings.Repeat("synthetic-key-body\n", 20) +
		"-----END PRIVATE KEY-----\nok\n"
	if _, err := buffer.Write([]byte(output)); err != nil {
		t.Fatal(err)
	}
	data, wrapped := buffer.contents()
	if !wrapped || strings.Contains(string(data), "BEGIN PRIVATE KEY") {
		t.Fatal("expected the opening delimiter to be evicted")
	}
	if got := renderValidationOutputTail(data, wrapped, 64); got != validationOutputTailTruncated {
		t.Fatal("expected only the truncation marker when redaction context was lost")
	}
}

func TestValidationOutputTailBufferExactLimitIsNotWrapped(t *testing.T) {
	buffer := newValidationOutputTailBuffer(8)
	if _, err := buffer.Write([]byte("line one")); err != nil {
		t.Fatal(err)
	}
	if data, wrapped := buffer.contents(); string(data) != "line one" || wrapped {
		t.Fatalf("contents() = %q, %v, want the complete write unwrapped", data, wrapped)
	}
}

func TestRunValidationNetworkSandboxOutputTailAsNamespaceInit(t *testing.T) {
	if validationTailProbe("init") {
		if os.Getpid() != 1 {
			os.Exit(7)
		}
		validationProcessLimitInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		script := `log="$1"; (sleep 1; echo forged >"$log") & (sleep 30 &); echo before`
		started := time.Now()
		err := runValidationNetworkSandbox(validationTailArgs(script, validationTerminationLogPath))
		if err == nil && time.Since(started) > 1500*time.Millisecond {
			os.Exit(8)
		}
		time.Sleep(1500 * time.Millisecond)
		exitValidationTailProbe(err)
	}
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "init")
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}},
	}
	output, err := command.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Skipf("user and PID namespaces are unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("namespace init probe failed: %v\n%s", err, output)
	}
	if got := readValidationTerminationLog(t, logPath); got != "before\n" {
		t.Fatalf("termination log = %q, want the captured tail, not a descendant's rewrite", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailForwardsTerminationToNestedCommand(t *testing.T) {
	if validationTailProbe("nested-sigterm") {
		validationProcessLimitInstall = func() error { return nil }
		validationNetworkSandboxInstall = func() error { return nil }
		validationTerminationLogPath = os.Getenv(validationOutputTailLogEnv)
		inner := `trap 'echo inner terminated; exit 0' TERM; touch "$0"; while :; do sleep 0.05; done`
		script := `/bin/sh -c "$2" "$1"; echo outer done`
		ready := os.Getenv(validationTailReadyFileEnv)
		exitValidationTailProbe(runValidationNetworkSandbox(validationTailArgs(script, ready, inner)))
	}
	ready := filepath.Join(t.TempDir(), "ready")
	readyEnv := validationTailReadyFileEnv + "=" + ready
	command, logPath := runValidationTailHardeningProbe(t, t.Name(), "nested-sigterm", readyEnv)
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
			t.Fatal("nested validation command never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		_ = command.Process.Kill()
		t.Fatal("supervisor did not exit after TERM; the nested command kept running")
	}
	if got := readValidationTerminationLog(t, logPath); !strings.Contains(got, "inner terminated\n") {
		t.Fatalf("termination log = %q, want the nested command to handle the forwarded TERM", got)
	}
}

func TestRunValidationNetworkSandboxOutputTailFailsClosedWhenTheTailCannotBeWritten(t *testing.T) {
	stubValidationOutputTailSandbox(t)
	validationTerminationLogPath = filepath.Join(t.TempDir(), "missing", "termination-log")
	err := runValidationNetworkSandbox(validationTailArgs(`echo ok`))
	if !errors.Is(err, errValidationCommandUnavailable) {
		t.Fatalf("runValidationNetworkSandbox() error = %v, want the command reported unavailable", err)
	}
}

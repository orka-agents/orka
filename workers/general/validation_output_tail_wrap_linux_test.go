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

func TestRenderValidationOutputTailDropsWrappedLineWithoutBoundary(t *testing.T) {
	jwtTail := strings.Repeat("A", 40) + ".eyJzdWIiOiJ2YWxpZGF0aW9uIn0.c2lnbmF0dXJlc2lnbmF0dXJl"
	if got := renderValidationOutputTail([]byte(jwtTail), true, 64); got != validationOutputTailTruncatedLine {
		t.Fatalf("renderValidationOutputTail() = %q, want the truncated-line marker", got)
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
	if strings.Contains(got, "payload") || strings.Contains(got, "signature") {
		t.Fatalf("termination log = %q, want no fragment of a credential cut by the capture buffer", got)
	}
}

func TestRenderValidationOutputTailRedactsMultiLineSecretAcrossTheDroppedLine(t *testing.T) {
	got := renderValidationOutputTail([]byte("nt_secret:\n  s3cr3tvalue\nok\n"), true, 64)
	if strings.Contains(got, "s3cr3tvalue") || !strings.Contains(got, "ok\n") {
		t.Fatalf("renderValidationOutputTail() = %q, want the value under the dropped key line redacted", got)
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

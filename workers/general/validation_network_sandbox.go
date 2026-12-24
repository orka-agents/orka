/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	validationOutputTailBufferFactor = 4
	validationOutputDrainTimeout     = 2 * time.Second
)

var (
	validationProcessLimitInstall    = installValidationProcessLimit
	validationNetworkSandboxInstall  = installValidationNetworkSandbox
	validationLoopbackSandboxInstall = installValidationLoopbackSandbox
	validationNetworkSandboxExec     = execValidationNetworkSandbox
	validationOutputTailStart        = func(cmd *exec.Cmd) error { return cmd.Start() }
	validationTerminationLogPath     = "/dev/termination-log"
	errValidationCommandUnavailable  = errors.New("validation command unavailable")
)

type validationCommandExitError struct {
	code int
}

func (e validationCommandExitError) Error() string {
	return fmt.Sprintf("validation command exited with status %d", e.code)
}

func runValidationNetworkSandbox(args []string) error {
	return runValidationSandbox(args, validationNetworkSandboxInstall)
}

func runValidationLoopbackSandbox(args []string) error {
	return runValidationSandbox(args, validationLoopbackSandboxInstall)
}

func runValidationSandbox(args []string, install func() error) error {
	outputTailBytes, command, err := parseValidationOutputTail(args)
	if err != nil {
		return fmt.Errorf("%w: %w", errValidationCommandUnavailable, err)
	}
	compactGoTestOutput := len(command) > 0 && command[0] == workerenv.VerificationCompactGoTestOutputFlag
	if compactGoTestOutput {
		command = command[1:]
	}
	if len(command) == 0 || command[0] == "" {
		return fmt.Errorf("%w: validation network sandbox requires a command", errValidationCommandUnavailable)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := validationProcessLimitInstall(); err != nil {
		return fmt.Errorf("%w: install validation process limit: %w", errValidationCommandUnavailable, err)
	}
	if err := install(); err != nil {
		return fmt.Errorf("%w: install validation network sandbox: %w", errValidationCommandUnavailable, err)
	}
	if outputTailBytes > 0 {
		return runValidationCommandWithOutputTail(command, outputTailBytes)
	}
	if compactGoTestOutput {
		return runVerificationCommandWithCompactGoTestOutput(command, os.Stdout)
	}
	if err := validationNetworkSandboxExec(command[0], command, os.Environ()); err != nil {
		return fmt.Errorf("%w: execute validation command in network sandbox: %w", errValidationCommandUnavailable, err)
	}
	return nil
}

func parseValidationOutputTail(args []string) (int, []string, error) {
	if len(args) == 0 {
		return 0, args, nil
	}
	value, ok := strings.CutPrefix(args[0], workerenv.RepositoryValidationOutputTailFlag+"=")
	if !ok {
		if strings.HasPrefix(args[0], workerenv.RepositoryValidationOutputTailFlag) {
			return 0, nil, fmt.Errorf("%s requires a value", workerenv.RepositoryValidationOutputTailFlag)
		}
		return 0, args, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 || parsed > workerenv.RepositoryValidationMaxOutputTailBytes {
		return 0, nil, fmt.Errorf("%s must be between 1 and %d",
			workerenv.RepositoryValidationOutputTailFlag, workerenv.RepositoryValidationMaxOutputTailBytes)
	}
	return parsed, args[1:], nil
}

func runValidationCommandWithOutputTail(command []string, outputTailBytes int) error {
	tail := newValidationOutputTailBuffer(validationOutputTailBufferFactor * outputTailBytes)
	code, waitErr, err := superviseValidationCommand(command, tail)
	if err != nil {
		return err
	}

	captured, wrapped := tail.contents()
	output := renderValidationOutputTail(captured, wrapped, outputTailBytes)
	if err := os.WriteFile(validationTerminationLogPath, []byte(output), 0o644); err != nil {
		return fmt.Errorf("%w: write validation output tail: %w", errValidationCommandUnavailable, err)
	}

	if waitErr != nil {
		return fmt.Errorf("%w: wait for validation command: %w", errValidationCommandUnavailable, waitErr)
	}
	if code == 0 {
		return nil
	}
	if code == workerenv.RepositoryValidationUnavailableExitCode {
		code = 1
	}
	return validationCommandExitError{code: code}
}

func runVerificationCommandWithCompactGoTestOutput(command []string, output io.Writer) error {
	compactor := newGoTestOutputCompactor(output)
	code, waitErr, err := superviseValidationCommand(command, compactor)
	if err != nil {
		return err
	}
	if err := compactor.Close(); err != nil {
		return fmt.Errorf("%w: write verification output: %w", errValidationCommandUnavailable, err)
	}
	if waitErr != nil {
		return fmt.Errorf("%w: wait for verification command: %w", errValidationCommandUnavailable, waitErr)
	}
	if code == 0 {
		return nil
	}
	return validationCommandExitError{code: code}
}

func superviseValidationCommand(command []string, sink io.Writer) (code int, waitErr, err error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return 0, nil, fmt.Errorf("%w: create validation output pipe: %w", errValidationCommandUnavailable, err)
	}
	if err := protectValidationOutputTailSupervisor(); err != nil {
		_ = writer.Close()
		_ = reader.Close()
		return 0, nil, fmt.Errorf("%w: %w", errValidationCommandUnavailable, err)
	}
	signals := make(chan os.Signal, 16)
	signal.Notify(signals)
	defer signal.Stop(signals)
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = os.Environ()
	cmd.Stdin = os.Stdin
	cmd.Stdout = writer
	cmd.Stderr = writer
	configureValidationCommandProcessGroup(cmd)
	if err := validationOutputTailStart(cmd); err != nil {
		_ = writer.Close()
		_ = reader.Close()
		return 0, nil, fmt.Errorf("%w: start validation command in network sandbox: %w", errValidationCommandUnavailable, err)
	}
	_ = writer.Close()

	drained := make(chan struct{})
	go func() {
		_, _ = io.Copy(sink, reader)
		close(drained)
	}()
	process := cmd.Process
	stopForwarding := make(chan struct{})
	forwarding := make(chan struct{})
	go forwardValidationCommandSignals(process, signals, stopForwarding, forwarding)
	defer func() {
		close(stopForwarding)
		<-forwarding
	}()
	code, waitErr = validationWaitCommand(cmd)
	select {
	case <-drained:
	case <-time.After(validationOutputDrainTimeout):
	}
	_ = reader.Close()
	<-drained
	return code, waitErr, nil
}

func forwardValidationCommandSignals(
	process *os.Process,
	signals <-chan os.Signal,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)
	for {
		select {
		case <-stop:
			return
		case sig := <-signals:
			if sig == syscall.SIGTERM || sig == syscall.SIGINT {
				signalValidationCommandProcessGroup(process, sig)
			}
		}
	}
}

func validationWaitCommandDirect(cmd *exec.Cmd) (int, error) {
	waitErr := cmd.Wait()
	return validationCommandExitCode(cmd.ProcessState, waitErr)
}

func validationCommandExitCode(state *os.ProcessState, waitErr error) (int, error) {
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return 0, waitErr
	}
	if state == nil {
		return 0, errors.New("validation command state is unavailable")
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	if code := state.ExitCode(); code >= 0 {
		return code, nil
	}
	return 0, errors.New("validation command exit status is unavailable")
}

type validationOutputTailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
	seen  int64
}

func newValidationOutputTailBuffer(limit int) *validationOutputTailBuffer {
	return &validationOutputTailBuffer{limit: limit, data: make([]byte, 0, limit)}
}

func (b *validationOutputTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	written := len(p)
	b.seen += int64(len(p))
	if len(p) >= b.limit {
		b.data = append(b.data[:0], p[len(p)-b.limit:]...)
		return written, nil
	}
	if overflow := len(b.data) + len(p) - b.limit; overflow > 0 {
		b.data = append(b.data[:0], b.data[overflow:]...)
	}
	b.data = append(b.data, p...)
	return written, nil
}

func (b *validationOutputTailBuffer) contents() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data), b.seen > int64(b.limit)
}

const validationOutputTailTruncated = "[validation output truncated]\n"

func renderValidationOutputTail(output []byte, wrapped bool, limit int) string {
	marker := ""
	if len(validationOutputTailTruncated) <= limit {
		marker = validationOutputTailTruncated
	}
	if wrapped {
		return marker
	}
	if limit <= 0 {
		return ""
	}
	text := redact.SensitiveText(strings.ToValidUTF8(string(output), "�"))
	if len(text) > limit {
		start := len(text) - limit
		if text[start-1] != '\n' {
			newline := strings.IndexByte(text[start:], '\n')
			if newline < 0 || start+newline+1 == len(text) {
				return marker
			}
			start += newline + 1
		}
		text = text[start:]
	}
	return strings.ToValidUTF8(text, "")
}

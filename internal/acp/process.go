package acp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultStopGrace         = 10 * time.Second
	DefaultExecHelperCommand = "/usr/local/bin/orka-acp-exec-helper"

	cleanupProofObservationInterval = 25 * time.Millisecond
	cleanupPollInterval             = 10 * time.Millisecond
	cleanupKillSettleTimeout        = time.Second
	sessionProcessPollInterval      = 10 * time.Millisecond
	sessionThawVerificationTimeout  = time.Second
)

type ProcessConfig struct {
	Command           string
	Args              []string
	Environment       []string
	Paths             SessionPaths
	UID               int
	GID               int
	ClientOptions     Options
	ExecHelperCommand string
}

type Process struct {
	cmd    *exec.Cmd
	client *Client
	uid    int

	done     chan struct{}
	waitMu   sync.Mutex
	waitErr  error
	stopOnce sync.Once
}

type CleanupStatus struct {
	Proven        bool
	RemainingPIDs []int
}

func StartProcess(cfg ProcessConfig) (*Process, error) {
	cfg.Command = strings.TrimSpace(cfg.Command)
	if cfg.Command == "" || !filepath.IsAbs(cfg.Command) {
		return nil, fmt.Errorf("ACP adapter command must be an absolute path")
	}
	if cfg.Paths.Workspace == "" || !filepath.IsAbs(cfg.Paths.Workspace) {
		return nil, fmt.Errorf("ACP adapter workspace must be absolute")
	}
	if cfg.UID <= 0 || cfg.GID <= 0 {
		return nil, fmt.Errorf("ACP adapter requires a non-root UID and GID")
	}
	if os.Geteuid() != 0 && (cfg.UID != os.Getuid() || cfg.GID != os.Getgid()) {
		return nil, fmt.Errorf("non-root supervisor can only launch the adapter as its own identity")
	}
	cmd, err := newChildCommand(cfg)
	if err != nil {
		return nil, err
	}
	cmd.Dir = cfg.Paths.Workspace
	cmd.Env = append([]string(nil), cfg.Environment...)

	stdout, childStdout, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create ACP adapter stdout: %w", err)
	}
	defer func() { _ = childStdout.Close() }()
	cmd.Stdout = childStdout
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("create ACP adapter stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start ACP adapter: %w", err)
	}
	process := &Process{
		cmd:    cmd,
		client: NewClient(stdout, stdin, cfg.ClientOptions),
		uid:    cfg.UID,
		done:   make(chan struct{}),
	}
	go func() {
		<-process.client.Done()
		_ = stdout.Close()
	}()
	go func() {
		err := cmd.Wait()
		_ = stdout.SetReadDeadline(time.Now().Add(DefaultStopGrace))
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			slog.Info("ACP adapter exited", "pid", process.PID(), "exitCode", exitErr.ExitCode())
		}
		process.waitMu.Lock()
		process.waitErr = err
		process.waitMu.Unlock()
		_ = stdin.Close()
		close(process.done)
	}()
	return process, nil
}

func (p *Process) Client() *Client {
	if p == nil {
		return nil
	}
	return p.client
}

func (p *Process) PID() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *Process) Done() <-chan struct{} {
	if p == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return p.done
}

func (p *Process) Wait(ctx context.Context) error {
	if p == nil {
		return fmt.Errorf("ACP adapter process is required")
	}
	select {
	case <-p.done:
		p.waitMu.Lock()
		defer p.waitMu.Unlock()
		return p.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Process) Stop(ctx context.Context, grace time.Duration) (CleanupStatus, error) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return CleanupStatus{Proven: true}, nil
	}
	if grace <= 0 {
		grace = DefaultStopGrace
	}
	p.stopOnce.Do(func() { p.signalForStop(terminateSignal()) })

	status, complete, err := p.waitForCleanup(ctx, grace)
	if err != nil {
		p.signalForStop(killSignal())
		return status, err
	}
	if complete {
		return status, nil
	}

	p.signalForStop(killSignal())
	status, complete, err = p.waitForCleanup(ctx, cleanupKillSettleTimeout)
	if err != nil {
		return status, err
	}
	if !complete {
		return status, fmt.Errorf("ACP adapter descendant cleanup could not be proven")
	}
	return status, nil
}

func (p *Process) waitForCleanup(ctx context.Context, timeout time.Duration) (CleanupStatus, bool, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(cleanupPollInterval)
	defer ticker.Stop()

	done := p.done
	leaderExited := false
	select {
	case <-done:
		leaderExited = true
		done = nil
	default:
	}
	status := CleanupStatus{Proven: false}
	for {
		if leaderExited {
			status = p.cleanupStatus()
			if status.Proven {
				return status, true, nil
			}
		}
		select {
		case <-ctx.Done():
			return status, false, ctx.Err()
		case <-timer.C:
			return status, false, nil
		case <-done:
			leaderExited = true
			done = nil
		case <-ticker.C:
		}
	}
}

func (p *Process) signalForStop(signal os.Signal) {
	if p.usesUIDProcessScope() {
		_, _ = signalProcessesForUID(p.uid, signal)
		return
	}
	select {
	case <-p.done:
		return
	default:
		_ = signalProcessGroup(p.cmd.Process.Pid, signal)
	}
}

func (p *Process) cleanupStatus() CleanupStatus {
	return proveProcessCleanup(
		p.uid,
		reapExitedProcessesForUID,
		processesForUID,
		func() { time.Sleep(cleanupProofObservationInterval) },
	)
}

func proveProcessCleanup(
	uid int,
	reap func(int),
	inventory func(int) ([]int, bool),
	betweenObservations func(),
) CleanupStatus {
	reap(uid)
	remaining, supported := inventory(uid)
	if !supported {
		return CleanupStatus{Proven: false}
	}
	if len(remaining) != 0 {
		return CleanupStatus{Proven: false, RemainingPIDs: append([]int(nil), remaining...)}
	}

	betweenObservations()
	reap(uid)
	remaining, supported = inventory(uid)
	if !supported {
		return CleanupStatus{Proven: false}
	}
	return CleanupStatus{
		Proven:        len(remaining) == 0,
		RemainingPIDs: append([]int(nil), remaining...),
	}
}

func (p *Process) Freeze(ctx context.Context) error {
	if p == nil || p.PID() <= 0 {
		return fmt.Errorf("ACP adapter process is not running")
	}
	select {
	case <-p.done:
		return fmt.Errorf("ACP adapter exited while freezing")
	default:
	}
	ticker := time.NewTicker(sessionProcessPollInterval)
	defer ticker.Stop()
	for {
		if err := p.signalSessionProcesses(stopSignal()); err != nil {
			return fmt.Errorf("stop ACP session processes: %w", err)
		}
		reapExitedProcessesForUIDExcept(p.uid, p.PID())
		stopped, supported, err := processesStoppedForUID(p.uid, p.PID())
		if err != nil {
			return err
		}
		if !supported {
			return fmt.Errorf("process-freeze verification is unsupported on this platform")
		}
		if stopped {
			select {
			case <-p.done:
				return fmt.Errorf("ACP adapter exited while freezing")
			default:
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return fmt.Errorf("ACP adapter exited while freezing")
		case <-ticker.C:
		}
	}
}

func (p *Process) Thaw() error {
	if p == nil || p.PID() <= 0 {
		return fmt.Errorf("ACP adapter process is not running")
	}
	select {
	case <-p.done:
		return fmt.Errorf("ACP adapter exited while thawing")
	default:
	}
	if err := p.signalSessionProcesses(continueSignal()); err != nil {
		return fmt.Errorf("continue ACP session processes: %w", err)
	}
	uidScoped := p.usesUIDProcessScope()
	ticker := time.NewTicker(sessionProcessPollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(sessionThawVerificationTimeout)
	defer timer.Stop()
	for {
		resumed, supported, err := processesResumedForUID(p.uid, p.PID())
		if err != nil {
			return err
		}
		if !supported {
			if uidScoped {
				return fmt.Errorf("process-thaw verification is unsupported on this platform")
			}
			return nil
		}
		if resumed {
			select {
			case <-p.done:
				return fmt.Errorf("ACP adapter exited while thawing")
			default:
				return nil
			}
		}
		select {
		case <-p.done:
			return fmt.Errorf("ACP adapter exited while thawing")
		case <-timer.C:
			return fmt.Errorf("ACP session process thaw could not be proven")
		case <-ticker.C:
			if err := p.signalSessionProcesses(continueSignal()); err != nil {
				return fmt.Errorf("continue ACP session processes: %w", err)
			}
		}
	}
}

func (p *Process) usesUIDProcessScope() bool {
	return os.Geteuid() == 0 && p.uid != os.Getuid()
}

func (p *Process) signalSessionProcesses(signal os.Signal) error {
	if p.usesUIDProcessScope() {
		supported, err := signalProcessesForUID(p.uid, signal)
		if err != nil {
			return err
		}
		if !supported {
			return fmt.Errorf("UID-scoped process signaling is unsupported on this platform")
		}
		return nil
	}
	return signalProcessGroup(p.PID(), signal)
}

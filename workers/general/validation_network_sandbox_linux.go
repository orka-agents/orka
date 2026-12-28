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
	"runtime"
	"unsafe"

	"github.com/orka-agents/orka/internal/workerenv"
	"golang.org/x/sys/unix"
)

const (
	seccompDataSyscallOffset = 0
	seccompDataArchOffset    = 4
	seccompDataArg0Offset    = 16
	seccompDataArg2Offset    = 32
	x32SyscallBit            = 0x40000000
)

func installValidationProcessLimit() error {
	limit := uint64(workerenv.RepositoryValidationMaxProcesses)
	if err := unix.Setrlimit(unix.RLIMIT_NPROC, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
		return fmt.Errorf("set max processes to %d: %w", limit, err)
	}
	return nil
}

func installValidationNetworkSandbox() error {
	return installValidationSocketSeccompFilter(false)
}

func installValidationLoopbackSandbox() error {
	return installValidationSocketSeccompFilter(true)
}

func installValidationSocketSeccompFilter(allowInet bool) error {
	auditArch, err := validationNetworkSandboxAuditArch()
	if err != nil {
		return err
	}
	deny := uint32(unix.SECCOMP_RET_ERRNO) | uint32(unix.ENETUNREACH)
	filters := []unix.SockFilter{
		validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArchOffset),
		validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, auditArch, 1, 0),
		validationSandboxStatement(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
		validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataSyscallOffset),
		validationSandboxJump(unix.BPF_JMP|unix.BPF_JSET|unix.BPF_K, x32SyscallBit, 0, 1),
		validationSandboxStatement(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),
	}
	if allowInet {
		filters = append(filters,
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(unix.SYS_SOCKET), 0, 8),
			validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArg0Offset),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_UNIX, 6, 0),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_INET, 5, 0),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_INET6, 4, 0),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_NETLINK, 0, 2),
			validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArg2Offset),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.NETLINK_ROUTE, 1, 0),
			validationSandboxStatement(unix.BPF_RET|unix.BPF_K, deny),
		)
	} else {
		filters = append(filters,
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(unix.SYS_SOCKET), 0, 3),
			validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArg0Offset),
			validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_UNIX, 1, 0),
			validationSandboxStatement(unix.BPF_RET|unix.BPF_K, deny),
		)
	}
	filters = append(filters,
		validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(unix.SYS_SOCKETPAIR), 0, 3),
		validationSandboxStatement(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, seccompDataArg0Offset),
		validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AF_UNIX, 1, 0),
		validationSandboxStatement(unix.BPF_RET|unix.BPF_K, deny),
		validationSandboxJump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, uint32(unix.SYS_IO_URING_SETUP), 0, 1),
		validationSandboxStatement(unix.BPF_RET|unix.BPF_K, deny),
		validationSandboxStatement(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_ALLOW),
	)
	program := unix.SockFprog{Len: uint16(len(filters)), Filter: &filters[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no-new-privileges: %w", err)
	}
	thread, _, errno := unix.Syscall(
		unix.SYS_SECCOMP,
		unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC,
		uintptr(unsafe.Pointer(&program)),
	)
	runtime.KeepAlive(&program)
	if errno != 0 {
		return fmt.Errorf("install seccomp network filter: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("install seccomp network filter: thread %d could not be synchronized", thread)
	}
	return nil
}

func protectValidationOutputTailSupervisor() error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("make validation supervisor non-dumpable: %w", err)
	}
	return nil
}

func killValidationDescendants() {
	if os.Getpid() == 1 {
		_ = unix.Kill(-1, unix.SIGKILL)
	}
}

func configureValidationCommandProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &unix.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func signalValidationCommandProcessGroup(process *os.Process, sig os.Signal) {
	if process == nil {
		return
	}
	if number, ok := sig.(unix.Signal); ok && process.Pid > 0 {
		if err := unix.Kill(-process.Pid, number); err == nil || errors.Is(err, unix.ESRCH) {
			return
		}
	}
	_ = process.Signal(sig)
}

func execValidationNetworkSandbox(path string, args, env []string) error {
	return unix.Exec(path, args, env)
}

var (
	validationWaitCommand       = waitValidationCommandReapingOrphans
	validationReapsOrphans      = func() bool { return os.Getpid() == 1 }
	validationKillDescendants   = killValidationDescendants
	errValidationChildNotReaped = errors.New("validation command exited without being reaped")
)

func waitValidationCommandReapingOrphans(cmd *exec.Cmd) (int, error) {
	if !validationReapsOrphans() {
		return validationWaitCommandDirect(cmd)
	}
	pid := cmd.Process.Pid
	for {
		var status unix.WaitStatus
		reaped, err := unix.Wait4(-1, &status, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			if errors.Is(err, unix.ECHILD) {
				return 0, errValidationChildNotReaped
			}
			return 0, err
		}
		if reaped != pid {
			continue
		}
		var code int
		switch {
		case status.Signaled():
			code = 128 + int(status.Signal())
		case status.Exited():
			code = status.ExitStatus()
		default:
			continue
		}
		validationKillDescendants()
		reapValidationDescendants()
		return code, nil
	}
}

func reapValidationDescendants() {
	for {
		_, err := unix.Wait4(-1, nil, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
	}
}

func validationNetworkSandboxAuditArch() (uint32, error) {
	switch runtime.GOARCH {
	case "amd64":
		return unix.AUDIT_ARCH_X86_64, nil
	case "arm64":
		return unix.AUDIT_ARCH_AARCH64, nil
	default:
		return 0, fmt.Errorf("validation network sandbox does not support Linux architecture %s", runtime.GOARCH)
	}
}

func validationSandboxStatement(code uint16, value uint32) unix.SockFilter {
	return unix.SockFilter{Code: code, K: value}
}

func validationSandboxJump(code uint16, value uint32, onTrue, onFalse uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: onTrue, Jf: onFalse, K: value}
}

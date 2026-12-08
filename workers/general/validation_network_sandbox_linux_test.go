//go:build linux

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	validationNetworkSandboxSocketProbeEnv  = "ORKA_VALIDATION_SOCKET_PROBE"
	validationLoopbackSandboxSocketProbeEnv = "ORKA_VALIDATION_LOOPBACK_PROBE"
	validationLoopbackEnvtestProbeEnv       = "ORKA_VALIDATION_ENVTEST_PROBE"
)

func TestValidationNetworkSandboxAllowsOnlyUnixSockets(t *testing.T) {
	if os.Getenv(validationNetworkSandboxSocketProbeEnv) == "1" {
		runtime.LockOSThread()
		if err := runValidationNetworkSandboxSocketProbe(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve validation socket sandbox probe executable: %v", err)
	}
	command := exec.Command(executable, "-test.run=^TestValidationNetworkSandboxAllowsOnlyUnixSockets$")
	command.Env = append(os.Environ(), validationNetworkSandboxSocketProbeEnv+"=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("validation socket sandbox probe failed: %v\n%s", err, output)
	}
}

func runValidationNetworkSandboxSocketProbe() error {
	if err := installValidationNetworkSandbox(); err != nil {
		return err
	}
	unixSocket, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("create allowed Unix-domain socket: %w", err)
	}
	if err := unix.Close(unixSocket); err != nil {
		return fmt.Errorf("close Unix-domain socket: %w", err)
	}
	unixSocketPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("create allowed Unix-domain socket pair: %w", err)
	}
	for _, socket := range unixSocketPair {
		if err := unix.Close(socket); err != nil {
			return fmt.Errorf("close Unix-domain socket pair: %w", err)
		}
	}
	for _, family := range []int{unix.AF_INET, unix.AF_INET6, unix.AF_NETLINK, unix.AF_VSOCK, unix.AF_TIPC} {
		socket, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			_ = unix.Close(socket)
			return fmt.Errorf("network-capable socket family %d was allowed", family)
		}
		if !errors.Is(err, unix.ENETUNREACH) {
			return fmt.Errorf("network-capable socket family %d error = %w, want ENETUNREACH", family, err)
		}
		socketPair, err := unix.Socketpair(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			for _, socket := range socketPair {
				_ = unix.Close(socket)
			}
			return fmt.Errorf("network-capable socketpair family %d was allowed", family)
		}
		if !errors.Is(err, unix.ENETUNREACH) {
			return fmt.Errorf("network-capable socketpair family %d error = %w, want ENETUNREACH", family, err)
		}
	}
	return nil
}

func TestValidationLoopbackSandboxAllowsLoopbackTCPAndBlocksOtherFamilies(t *testing.T) {
	if os.Getenv(validationLoopbackSandboxSocketProbeEnv) == "1" {
		runtime.LockOSThread()
		if err := runValidationLoopbackSandboxSocketProbe(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve loopback socket sandbox probe executable: %v", err)
	}
	command := exec.Command(executable, "-test.run=^TestValidationLoopbackSandboxAllowsLoopbackTCPAndBlocksOtherFamilies$")
	command.Env = append(os.Environ(), validationLoopbackSandboxSocketProbeEnv+"=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("validation loopback sandbox probe failed: %v\n%s", err, output)
	}
}

func runValidationLoopbackSandboxSocketProbe() error {
	if err := installValidationLoopbackSandbox(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen on loopback tcp failed: %w", err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			_ = conn.Close()
		}
		accepted <- acceptErr
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		return fmt.Errorf("dial loopback tcp failed: %w", err)
	}
	_ = conn.Close()
	if err := <-accepted; err != nil {
		return fmt.Errorf("accept loopback tcp failed: %w", err)
	}
	nlRoute, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("create allowed NETLINK_ROUTE socket: %w", err)
	}
	_ = unix.Close(nlRoute)
	if nlAudit, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_AUDIT); err == nil {
		_ = unix.Close(nlAudit)
		return fmt.Errorf("non-route netlink protocol NETLINK_AUDIT was allowed in loopback sandbox")
	} else if !errors.Is(err, unix.ENETUNREACH) {
		return fmt.Errorf("NETLINK_AUDIT error = %w, want ENETUNREACH", err)
	}
	for _, family := range []int{unix.AF_VSOCK, unix.AF_TIPC} {
		socket, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			_ = unix.Close(socket)
			return fmt.Errorf("disallowed socket family %d was allowed in loopback sandbox", family)
		}
		if !errors.Is(err, unix.ENETUNREACH) {
			return fmt.Errorf("disallowed socket family %d error = %w, want ENETUNREACH", family, err)
		}
	}
	return nil
}

func TestValidationLoopbackSandboxStartsEnvtest(t *testing.T) {
	if os.Getenv(validationLoopbackEnvtestProbeEnv) == "1" {
		runtime.LockOSThread()
		if err := installValidationLoopbackSandbox(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		env := &envtest.Environment{}
		cfg, err := env.Start()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "envtest start failed: %v\n", err)
			os.Exit(1)
		}
		if cfg == nil || strings.TrimSpace(cfg.Host) == "" {
			_, _ = fmt.Fprintln(os.Stderr, "envtest returned empty rest.Config")
			_ = env.Stop()
			os.Exit(1)
		}
		if err := env.Stop(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "envtest stop failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if strings.TrimSpace(os.Getenv("KUBEBUILDER_ASSETS")) == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve envtest sandbox probe executable: %v", err)
	}
	command := exec.Command(executable, "-test.run=^TestValidationLoopbackSandboxStartsEnvtest$")
	command.Env = append(os.Environ(), validationLoopbackEnvtestProbeEnv+"=1")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("validation loopback sandbox envtest probe failed: %v\n%s", err, output)
	}
}

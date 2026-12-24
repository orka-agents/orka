/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	validationNetworkBlockedProbes    = 3
	validationNetworkBlockedMaxProbes = 60
)

var (
	validationNetworkProbeInterval = time.Second
	validationNetworkReadGate      = os.ReadFile
	validationNetworkDial          = func(ctx context.Context, address string) (net.Conn, error) {
		dialer := net.Dialer{Timeout: time.Second}
		return dialer.DialContext(ctx, "tcp", address)
	}
	validationNetworkExecutable     = os.Executable
	validationNetworkInstallSandbox = installValidationNetworkSandboxBinary
)

func waitForValidationNetworkAccess(ctx context.Context, args []string) error {
	if len(args) != 1 && len(args) != 2 {
		return fmt.Errorf("validation network access probe requires a probe address and optional record file")
	}
	probeAddress := strings.TrimSpace(args[0])
	if probeAddress == "" {
		return fmt.Errorf("validation network access probe address must not be empty")
	}

	for {
		reached, dialErr := reachValidationNetworkAddress(ctx, probeAddress)
		if dialErr == nil {
			if len(args) == 2 {
				return os.WriteFile(args[1], []byte(reached), 0o600)
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := waitForValidationNetworkProbe(ctx); err != nil {
			return err
		}
	}
}

func waitForValidationNetworkPolicy(ctx context.Context, args []string) error {
	if len(args) != 2 && len(args) != 3 {
		return fmt.Errorf("validation network gate requires a gate file, sandbox destination and optional record file")
	}
	gateFile := strings.TrimSpace(args[0])
	sandboxDestination := strings.TrimSpace(args[1])
	if gateFile == "" || sandboxDestination == "" {
		return fmt.Errorf("validation network gate inputs must not be empty")
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := validationNetworkReadGate(gateFile)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read validation network gate: %w", err)
		}
		if strings.TrimSpace(string(state)) != "true" {
			if err := waitForValidationNetworkProbe(ctx); err != nil {
				return err
			}
			continue
		}
		if len(args) == 3 {
			if err := waitForValidationNetworkBlocked(ctx, args[2]); err != nil {
				return err
			}
		}
		return validationNetworkInstallSandbox(sandboxDestination)
	}
}

func reachValidationNetworkAddress(ctx context.Context, address string) (string, error) {
	connection, err := validationNetworkDial(ctx, address)
	if err != nil {
		return "", err
	}
	defer func() { _ = connection.Close() }()
	return connection.RemoteAddr().String(), nil
}

func waitForValidationNetworkBlocked(ctx context.Context, recordFile string) error {
	recorded, err := os.ReadFile(recordFile)
	if err != nil {
		return fmt.Errorf("read the address reached before the NetworkPolicy: %w", err)
	}
	address, err := netip.ParseAddrPort(strings.TrimSpace(string(recorded)))
	if err != nil {
		return fmt.Errorf("address reached before the NetworkPolicy: %w", err)
	}
	blocked := 0
	var dialErr error
	for range validationNetworkBlockedMaxProbes {
		_, dialErr = reachValidationNetworkAddress(ctx, address.String())
		if err := ctx.Err(); err != nil {
			return err
		}
		if !isValidationNetworkBlockedError(dialErr) {
			blocked = 0
		} else if blocked++; blocked == validationNetworkBlockedProbes {
			return nil
		}
		if err := waitForValidationNetworkProbe(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("NetworkPolicy is not enforced: %s was not blocked (last dial error: %v)", address, dialErr)
}

func isValidationNetworkBlockedError(err error) bool {
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return true
	}
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}

func installValidationNetworkSandboxBinary(destination string) error {
	source, err := validationNetworkExecutable()
	if err != nil {
		return fmt.Errorf("resolve validation network sandbox executable: %w", err)
	}
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open validation network sandbox executable: %w", err)
	}
	defer func() { _ = input.Close() }()

	destinationDir := filepath.Dir(destination)
	temporary, err := os.CreateTemp(destinationDir, ".validation-network-sandbox-*")
	if err != nil {
		return fmt.Errorf("create validation network sandbox executable: %w", err)
	}
	temporaryName := temporary.Name()
	defer func() { _ = os.Remove(temporaryName) }()

	if _, err := io.Copy(temporary, input); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("copy validation network sandbox executable: %w", err)
	}
	if err := temporary.Chmod(0o555); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("make validation network sandbox executable: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close validation network sandbox executable: %w", err)
	}
	if err := os.Rename(temporaryName, destination); err != nil {
		return fmt.Errorf("install validation network sandbox executable: %w", err)
	}
	return nil
}

func waitForValidationNetworkProbe(ctx context.Context) error {
	timer := time.NewTimer(validationNetworkProbeInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

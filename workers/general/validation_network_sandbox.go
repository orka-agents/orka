/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

var (
	validationProcessLimitInstall    = installValidationProcessLimit
	validationNetworkSandboxInstall  = installValidationNetworkSandbox
	validationLoopbackSandboxInstall = installValidationLoopbackSandbox
	validationNetworkSandboxExec     = execValidationNetworkSandbox
	errValidationCommandUnavailable  = errors.New("validation command unavailable")
)

func runValidationNetworkSandbox(command []string) error {
	return runValidationSandbox(command, validationNetworkSandboxInstall)
}

func runValidationLoopbackSandbox(command []string) error {
	return runValidationSandbox(command, validationLoopbackSandboxInstall)
}

func runValidationSandbox(command []string, install func() error) error {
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
	if err := validationNetworkSandboxExec(command[0], command, os.Environ()); err != nil {
		return fmt.Errorf("%w: execute validation command in network sandbox: %w", errValidationCommandUnavailable, err)
	}
	return nil
}

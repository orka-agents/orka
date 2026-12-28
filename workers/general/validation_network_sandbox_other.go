//go:build !linux

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

var validationWaitCommand = validationWaitCommandDirect

func protectValidationOutputTailSupervisor() error {
	return fmt.Errorf("validation output capture requires Linux, current OS is %s", runtime.GOOS)
}

func installValidationProcessLimit() error {
	return fmt.Errorf("validation process limit requires Linux, current OS is %s", runtime.GOOS)
}

func installValidationNetworkSandbox() error {
	return fmt.Errorf("validation network sandbox requires Linux, current OS is %s", runtime.GOOS)
}

func installValidationLoopbackSandbox() error {
	return fmt.Errorf("validation loopback sandbox requires Linux, current OS is %s", runtime.GOOS)
}

func execValidationNetworkSandbox(string, []string, []string) error {
	return fmt.Errorf("validation network sandbox requires Linux, current OS is %s", runtime.GOOS)
}

func configureValidationCommandProcessGroup(*exec.Cmd) {}

func signalValidationCommandProcessGroup(process *os.Process, sig os.Signal) {
	if process != nil {
		_ = process.Signal(sig)
	}
}

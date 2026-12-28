//go:build linux

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompactGoTestOutputKeepsTheCommandExitCode(t *testing.T) {
	for script, want := range map[string]int{"exit 0": 0, "echo hi; exit 1": 1, "exit 125": 125, "exit 42": 42} {
		var out bytes.Buffer
		err := runVerificationCommandWithCompactGoTestOutput([]string{"/bin/sh", "-c", script}, &out)
		if want == 0 {
			require.NoError(t, err)
			continue
		}
		require.Equal(t, want, generalWorkerExitCode(err), script)
	}
}

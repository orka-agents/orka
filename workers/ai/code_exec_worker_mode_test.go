/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"testing"

	"github.com/orka-agents/orka/internal/tools"
)

func TestRunUsesCodeExecWorkerMode(t *testing.T) {
	t.Setenv("ORKA_AI_PROVIDER", "nonexistent-provider")
	t.Setenv("ORKA_AI_MODEL", "test-model")
	t.Setenv("ORKA_AI_PROMPT", "hello")

	if err := run(""); err == nil {
		t.Fatal("run() error = nil, want an unknown provider error")
	}
	if !tools.CodeExecWorkerModeEnabled() {
		t.Fatal("run() left code_exec outside worker mode; want scoped variants and the in-process backend off")
	}
}

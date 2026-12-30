package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

func TestRefreshWorkspaceGitIndexIgnoresGitWarnings(t *testing.T) {
	root := t.TempDir()
	runDeltaGit := func(args ...string) string {
		t.Helper()
		out, err := runDeltaGitCommand(t.Context(), root, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	runDeltaGit("init", "--quiet")
	alternates := filepath.Join(root, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(filepath.Join(root, "missing")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	applied := workspacedelta.ApplyResult{
		Upserts: []workspacedelta.AppliedIndexEntry{{Path: "app.go", GitMode: "100644", Content: []byte("package app\n")}},
	}
	if err := refreshWorkspaceGitIndex(t.Context(), root, "", applied); err != nil {
		t.Fatalf("refreshWorkspaceGitIndex() error = %v", err)
	}
	if got := runDeltaGit("ls-files"); got != "app.go\n" {
		t.Fatalf("tracked files = %q, want app.go", got)
	}
	if err := refreshWorkspaceGitIndex(t.Context(), root, "absent", applied); err == nil {
		t.Fatal("a Git warning was taken for a tracked file")
	}
}

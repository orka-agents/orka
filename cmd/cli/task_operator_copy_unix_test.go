//go:build unix

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
)

func TestCopyOutRefusesToReplaceASpecialFile(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetErr(io.Discard)
	copied := false
	copyFrom := func(context.Context, string, string, int64, io.Writer) (int64, error) {
		copied = true
		return 0, nil
	}
	err := copyOutOfWorkspace(t.Context(), cmd, copyFrom, "t", "main.go", pipe, 0)
	if err == nil || !strings.Contains(err.Error(), "is not a regular file") || copied {
		t.Fatalf("copy onto a named pipe = %v (copied %v), want a refusal before the copy", err, copied)
	}
	info, err := os.Lstat(pipe)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("destination after the refused copy: %v %v, want the named pipe", info, err)
	}
}

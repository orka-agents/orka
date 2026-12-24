/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	shellShebang   = regexp.MustCompile(`^#!.*\b(?:bash|sh)\b`)
	quietGrepInput = regexp.MustCompile(`\|\s*[ef]?grep\s+(?:-\S+\s+)*(?:-[A-Za-z]*q[A-Za-z]*|--quiet|--silent)(?:\s|$)`)
)

func quietGrepLines(data []byte) []int {
	if !bytes.Contains(data, []byte("pipefail")) && bytes.HasPrefix(data, []byte("#!")) {
		return nil
	}
	var lines []int
	previousPipes := false
	for i, line := range strings.Split(string(data), "\n") {
		candidate := line
		if previousPipes {
			candidate = "| " + strings.TrimSpace(line)
		}
		if quietGrepInput.MatchString(candidate) {
			lines = append(lines, i+1)
		}
		previousPipes = strings.HasSuffix(strings.TrimSpace(strings.TrimSuffix(line, `\`)), "|")
	}
	return lines
}

func TestQuietGrepLines(t *testing.T) {
	for script, want := range map[string]int{
		"set -o pipefail\nkubectl logs x | grep -q token\n":            1,
		"set -o pipefail\nkubectl logs x | grep -E -Fxq \"$t\"\n":      1,
		"set -o pipefail\nkubectl logs x |\n  grep --quiet token\n":    1,
		"set -o pipefail\nkubectl logs x | grep -F token >/dev/null\n": 0,
		"set -o pipefail\ngrep -q token file\n":                        0,
		"set -o pipefail\ngrep -q token <<<\"${logs}\"\n":              0,
		"#!/bin/sh\nset -e\nps | grep -q token\n":                      0,
		"kind get clusters | grep -qx name\n":                          1,
	} {
		if got := len(quietGrepLines([]byte(script))); got != want {
			t.Errorf("quietGrepLines(%q) found %d, want %d", script, got, want)
		}
	}
}

func TestShellPipesDoNotEndInQuietGrep(t *testing.T) {
	root := repoRoot(t)
	for _, f := range trackedFiles(t, root) {
		if (f.mode != "100644" && f.mode != "100755") || strings.HasPrefix(f.path, ".agents/skills/autoreview/") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, f.path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(f.path, ".sh") && !shellShebang.Match(data) {
			continue
		}
		for _, line := range quietGrepLines(data) {
			t.Errorf("%s:%d: under pipefail, grep -q can stop reading early, the writer dies of SIGPIPE, "+
				"and a match is reported as a failure. Use grep PATTERN >/dev/null, or grep -q PATTERN <<<\"${text}\".",
				f.path, line)
		}
	}
}

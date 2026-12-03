/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	wrongOrkaDomainPattern  = regexp.MustCompile(`\b(?:[a-z0-9-]+\.)?orka\.(?:io|dev|sh|com|org|net|app|cloud)\b`)
	labelPrefixOrkaPattern  = regexp.MustCompile(`"((?:[a-z0-9-]+\.)?orka\.[a-z]{2,})/`)
	dockerfileLabelKeyToken = regexp.MustCompile(`(?:^|\s)["']?((?:[a-z0-9-]+\.)?orka\.ai[./][a-z0-9._-]+)["']?=`)
	apiGroupMarkerPattern   = regexp.MustCompile(`^//\s*\+groupName=(\S+)$`)
)

func TestOrkaDomainConventions(t *testing.T) {
	root := repoRoot(t)
	for _, f := range trackedFiles(t, root) {
		if f.mode != "100644" && f.mode != "100755" {
			continue
		}
		if !isDomainCheckPath(f.path) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, f.path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		checkFileDomainConventions(t, f.path, data)
	}
}

func isDomainCheckPath(path string) bool {
	if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
		for _, prefix := range []string{"api/", "internal/", "cmd/", "workers/"} {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
	}
	base := filepath.Base(path)
	return base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
}

func checkFileDomainConventions(t *testing.T, path string, data []byte) {
	t.Helper()
	base := filepath.Base(path)
	isDockerfile := base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
	isGroupVersion := strings.HasPrefix(path, "api/") && base == "groupversion_info.go"
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	inLabel := false
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if isDockerfile {
			if strings.HasPrefix(strings.ToUpper(trimmed), "LABEL ") {
				inLabel = true
			}
			if inLabel {
				for _, m := range dockerfileLabelKeyToken.FindAllStringSubmatch(line, -1) {
					t.Errorf(
						"%s:%d: Dockerfile label key uses %q; use ai.orka.* for Docker labels",
						path, lineNo, m[1],
					)
				}
				if !strings.HasSuffix(trimmed, `\`) {
					inLabel = false
				}
			}
			continue
		}
		if strings.HasPrefix(path, "api/") || strings.HasPrefix(path, "internal/labels/") {
			for _, match := range wrongOrkaDomainPattern.FindAllString(line, -1) {
				t.Errorf(
					"%s:%d: uses %q; Orka API groups and labels must use orka.ai (or *.orka.ai)",
					path, lineNo, match,
				)
			}
		}
		for _, m := range labelPrefixOrkaPattern.FindAllStringSubmatch(line, -1) {
			if m[1] != "orka.ai" && !strings.HasSuffix(m[1], ".orka.ai") {
				t.Errorf(
					"%s:%d: label/annotation prefix %q must use orka.ai (or *.orka.ai)",
					path, lineNo, m[1],
				)
			}
		}
		if isGroupVersion {
			if m := apiGroupMarkerPattern.FindStringSubmatch(trimmed); m != nil {
				group := m[1]
				if group != "orka.ai" && !strings.HasSuffix(group, ".orka.ai") {
					t.Errorf("%s:%d: +groupName=%s must use orka.ai or *.orka.ai", path, lineNo, group)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("%s: scan: %v", path, err)
	}
}

func TestOrkaDomainConventionsMatcher(t *testing.T) {
	for _, bad := range []string{
		"core.orka.io/task",
		"orka.dev/finalizer",
		"gateway.orka.sh/v1alpha1",
		"orka.net/task",
	} {
		if !wrongOrkaDomainPattern.MatchString(bad) {
			t.Errorf("expected wrongOrkaDomainPattern to reject %q", bad)
		}
	}
	if m := labelPrefixOrkaPattern.FindStringSubmatch(`"orka.xyz/task"`); m == nil || m[1] == "orka.ai" {
		t.Errorf("expected labelPrefixOrkaPattern to reject non-orka.ai label prefix")
	}
	for _, good := range []string{
		"core.orka.ai/task",
		"orka.ai/cleanup",
		"workspace.orka.ai/attachment-for",
		"ai.orka.acp.provider",
		"orka.harness.v2",
	} {
		if wrongOrkaDomainPattern.MatchString(good) {
			t.Errorf("unexpected rejection of %q", good)
		}
	}
	for _, badLabel := range []string{
		`LABEL orka.ai.provider="codex" org.opencontainers.image.source="https://github.com/orka-agents/orka"`,
		`LABEL orka.ai.provider="https://example.com"`,
		`LABEL "orka.ai.provider"="codex"`,
		`LABEL 'orka.ai.provider'='codex'`,
	} {
		if m := dockerfileLabelKeyToken.FindStringSubmatch(badLabel); m == nil {
			t.Errorf("expected dockerfileLabelKeyToken to reject %s", badLabel)
		}
	}
	for _, goodLabel := range []string{
		`LABEL ai.orka.acp.provider="core.orka.ai/task"`,
		`LABEL ai.orka.app.version="1"`,
		`LABEL ai.orka.cloud.provider="azure"`,
	} {
		if m := dockerfileLabelKeyToken.FindStringSubmatch(goodLabel); m != nil {
			t.Errorf("did not expect dockerfileLabelKeyToken to reject %s, got %q", goodLabel, m[1])
		}
	}
}

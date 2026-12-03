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
	wrongOrkaDomainPattern     = regexp.MustCompile(`\b(?:[a-z0-9-]+\.)?orka\.(?:io|dev|sh|com|org)\b`)
	dockerfileOrkaLabelPattern = regexp.MustCompile(`\b(?:[a-z0-9-]+\.)?orka\.ai[./][a-z0-9._-]+`)
	apiGroupMarkerPattern      = regexp.MustCompile(`^//\s*\+groupName=(\S+)$`)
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
	if strings.HasPrefix(path, "api/") && strings.HasSuffix(path, ".go") {
		return true
	}
	if strings.HasPrefix(path, "internal/labels/") && strings.HasSuffix(path, ".go") {
		return true
	}
	base := filepath.Base(path)
	if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") {
		return true
	}
	return false
}

func checkFileDomainConventions(t *testing.T, path string, data []byte) {
	t.Helper()
	isDockerfile := filepath.Base(path) == "Dockerfile" || strings.HasPrefix(filepath.Base(path), "Dockerfile.")
	isGroupVersion := strings.HasPrefix(path, "api/") && filepath.Base(path) == "groupversion_info.go"
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if match := wrongOrkaDomainPattern.FindString(line); match != "" {
			t.Errorf("%s:%d: uses %q; Orka Kubernetes API groups and label/annotation prefixes must use orka.ai (or *.orka.ai)", path, lineNo, match)
		}
		if isGroupVersion {
			if m := apiGroupMarkerPattern.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				group := m[1]
				if group != "orka.ai" && !strings.HasSuffix(group, ".orka.ai") {
					t.Errorf("%s:%d: +groupName=%s must use orka.ai or a *.orka.ai subdomain", path, lineNo, group)
				}
			}
		}
		if isDockerfile && strings.Contains(line, "LABEL") || (isDockerfile && strings.Contains(line, "orka.ai")) {
			if match := dockerfileOrkaLabelPattern.FindString(line); match != "" && !strings.Contains(line, "https://") && !strings.Contains(line, "http://") {
				t.Errorf("%s:%d: Dockerfile uses %q; Docker reverse-domain labels must use ai.orka.*", path, lineNo, match)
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
	} {
		if !wrongOrkaDomainPattern.MatchString(bad) {
			t.Errorf("expected wrongOrkaDomainPattern to match %q", bad)
		}
	}
	for _, good := range []string{
		"core.orka.ai/task",
		"orka.ai/cleanup",
		"workspace.orka.ai/attachment-for",
		"ai.orka.acp.provider",
	} {
		if wrongOrkaDomainPattern.MatchString(good) {
			t.Errorf("did not expect wrongOrkaDomainPattern to match %q", good)
		}
	}
	if !dockerfileOrkaLabelPattern.MatchString(`LABEL orka.ai.provider="codex"`) {
		t.Errorf("expected dockerfileOrkaLabelPattern to match orka.ai.provider")
	}
	if dockerfileOrkaLabelPattern.MatchString(`LABEL ai.orka.acp.provider="codex"`) {
		t.Errorf("did not expect dockerfileOrkaLabelPattern to match ai.orka.acp.provider")
	}
}

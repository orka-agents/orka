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
	dockerfileLabelKeyToken = regexp.MustCompile(`(?:^|\s)((?:[a-z0-9-]+\.)?orka\.ai[./][a-z0-9._-]+)=`)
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
	inLabel := false
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		for _, match := range wrongOrkaDomainPattern.FindAllString(line, -1) {
			t.Errorf("%s:%d: uses %q; Orka Kubernetes API groups and label/annotation prefixes must use orka.ai (or *.orka.ai)", path, lineNo, match)
		}
		if strings.HasPrefix(path, "internal/labels/") {
			for _, m := range labelPrefixOrkaPattern.FindAllStringSubmatch(line, -1) {
				if m[1] != "orka.ai" && !strings.HasSuffix(m[1], ".orka.ai") {
					t.Errorf("%s:%d: label/annotation prefix %q must use orka.ai (or *.orka.ai)", path, lineNo, m[1])
				}
			}
		}
		if isGroupVersion {
			if m := apiGroupMarkerPattern.FindStringSubmatch(trimmed); m != nil {
				group := m[1]
				if group != "orka.ai" && !strings.HasSuffix(group, ".orka.ai") {
					t.Errorf("%s:%d: +groupName=%s must use orka.ai or a *.orka.ai subdomain", path, lineNo, group)
				}
			}
		}
		if isDockerfile {
			if strings.HasPrefix(strings.ToUpper(trimmed), "LABEL ") {
				inLabel = true
			}
			if inLabel {
				for _, m := range dockerfileLabelKeyToken.FindAllStringSubmatch(line, -1) {
					t.Errorf("%s:%d: Dockerfile label key uses %q; Docker reverse-domain labels must use ai.orka.*", path, lineNo, m[1])
				}
				if !strings.HasSuffix(trimmed, `\`) {
					inLabel = false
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
	if m := dockerfileLabelKeyToken.FindStringSubmatch(`LABEL orka.ai.provider="codex" org.opencontainers.image.source="https://github.com/orka-agents/orka"`); m == nil {
		t.Errorf("expected dockerfileLabelKeyToken to reject orka.ai.provider even when a URL is on the same line")
	}
	if m := dockerfileLabelKeyToken.FindStringSubmatch(`LABEL orka.ai.provider="https://example.com"`); m == nil {
		t.Errorf("expected dockerfileLabelKeyToken to reject orka.ai.provider with URL value")
	}
	if m := dockerfileLabelKeyToken.FindStringSubmatch(`LABEL ai.orka.acp.provider="core.orka.ai/task"`); m != nil {
		t.Errorf("did not expect dockerfileLabelKeyToken to reject ai.orka.acp.provider with orka.ai value, got %q", m[1])
	}
}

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
	wrongOrkaDomainPattern  = regexp.MustCompile(`\b(?:[a-z0-9-]+\.)*orka\.(?:io|dev|sh|com|org|net|app|cloud)\b`)
	labelPrefixOrkaPattern  = regexp.MustCompile("[\"`]((?:[a-z0-9-]+\\.)*orka\\.[a-z]{2,})/")
	yamlOrkaKeyPattern      = regexp.MustCompile(`^\s*["']?((?:[a-z0-9-]+\.)*orka\.[a-z]{2,})/[a-z0-9._-]+["']?\s*:`)
	yamlOrkaGroupValPattern = regexp.MustCompile(
		`^\s*(?:apiVersion|group)\s*:\s*["']?((?:[a-z0-9-]+\.)*orka\.[a-z]{2,})(?:/|\s|$|["'])`,
	)
	orkaDockerKeyPattern    = regexp.MustCompile(`(^|\.)orka(\.|$)`)
	apiGroupMarkerPattern   = regexp.MustCompile(`^//\s*\+groupName=(\S+)$`)
	dockerParserDirectiveRe = regexp.MustCompile(`(?i)^#\s*[a-z]+\s*=`)
	dockerEscapeDirectiveRe = regexp.MustCompile(`(?i)^#\s*escape\s*=\s*(\\|` + "`" + `)\s*$`)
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
		for _, prefix := range []string{"api/", "pkg/", "internal/", "cmd/", "workers/"} {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
	}
	if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
		for _, prefix := range []string{"config/", "cmd/", "charts/", "deploy/", "manifest_staging/"} {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
	}
	base := filepath.Base(path)
	return base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
}

func stripDockerLabelPrefix(line string) (string, bool) {
	s := strings.TrimSpace(line)
	if len(s) >= 8 && strings.EqualFold(s[:8], "ONBUILD ") {
		s = strings.TrimSpace(s[8:])
	}
	if len(s) >= 6 && strings.EqualFold(s[:6], "LABEL ") {
		return strings.TrimSpace(s[6:]), true
	}
	return s, false
}

func extractDockerfileLabelKeys(line string, escape byte) []string {
	s, isLabel := stripDockerLabelPrefix(line)
	s = strings.TrimSuffix(s, string(escape))
	var keys []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		key, next := readDockerToken(s, i, true, escape)
		i = next
		if i >= len(s) || s[i] != '=' {
			if isLabel && len(keys) == 0 && key != "" {
				return []string{key}
			}
			for i < len(s) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			continue
		}
		keys = append(keys, key)
		i++
		_, i = readDockerToken(s, i, false, escape)
	}
	return keys
}

func readDockerToken(s string, start int, stopAtEq bool, escape byte) (string, int) {
	i := start
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		quote := s[i]
		i++
		var b strings.Builder
		for i < len(s) && s[i] != quote {
			if s[i] == escape && i+1 < len(s) {
				i++
			}
			b.WriteByte(s[i])
			i++
		}
		if i < len(s) && s[i] == quote {
			i++
		}
		return b.String(), i
	}
	var b strings.Builder
	for i < len(s) && s[i] != ' ' && s[i] != '\t' && (!stopAtEq || s[i] != '=') {
		if s[i] == escape && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), i
}

func isInvalidOrkaDockerLabelKey(key string) bool {
	lower := strings.ToLower(key)
	if strings.HasPrefix(lower, "ai.orka.") {
		return false
	}
	return orkaDockerKeyPattern.MatchString(lower)
}

type dockerLogicalLine struct {
	startLine int
	text      string
}

func parseDockerfileLogicalLines(data []byte) ([]dockerLogicalLine, byte, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	escape := byte('\\')
	allowDirectives := true
	var lines []dockerLogicalLine
	var current strings.Builder
	startLine := 0
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if allowDirectives {
			if m := dockerEscapeDirectiveRe.FindStringSubmatch(trimmed); m != nil {
				escape = m[1][0]
				continue
			}
			if !dockerParserDirectiveRe.MatchString(trimmed) {
				allowDirectives = false
			}
		}
		if startLine > 0 {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if before, continued := strings.CutSuffix(trimmed, string(escape)); continued {
				current.WriteString(before)
				continue
			}
			current.WriteString(trimmed)
			lines = append(lines, dockerLogicalLine{startLine: startLine, text: current.String()})
			current.Reset()
			startLine = 0
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if before, continued := strings.CutSuffix(trimmed, string(escape)); continued {
			startLine = lineNo
			current.WriteString(before)
			continue
		}
		lines = append(lines, dockerLogicalLine{startLine: lineNo, text: trimmed})
	}
	if startLine > 0 {
		lines = append(lines, dockerLogicalLine{startLine: startLine, text: current.String()})
	}
	return lines, escape, scanner.Err()
}

func checkDockerfileDomainConventions(t *testing.T, path string, data []byte) {
	t.Helper()
	lines, escape, err := parseDockerfileLogicalLines(data)
	if err != nil {
		t.Fatalf("%s: scan: %v", path, err)
	}
	for _, instr := range lines {
		if _, isLabel := stripDockerLabelPrefix(instr.text); !isLabel {
			continue
		}
		for _, key := range extractDockerfileLabelKeys(instr.text, escape) {
			if isInvalidOrkaDockerLabelKey(key) {
				t.Errorf(
					"%s:%d: Dockerfile label key %q must use ai.orka.*",
					path, instr.startLine, key,
				)
			}
		}
	}
}

func checkFileDomainConventions(t *testing.T, path string, data []byte) {
	t.Helper()
	base := filepath.Base(path)
	if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") {
		checkDockerfileDomainConventions(t, path, data)
		return
	}
	isYAML := strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")
	isGroupVersion := strings.HasPrefix(path, "api/") && base == "groupversion_info.go"
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if isYAML {
			if m := yamlOrkaKeyPattern.FindStringSubmatch(line); m != nil {
				if m[1] != "orka.ai" && !strings.HasSuffix(m[1], ".orka.ai") {
					t.Errorf(
						"%s:%d: manifest label/annotation prefix %q must use orka.ai (or *.orka.ai)",
						path, lineNo, m[1],
					)
				}
			}
			if m := yamlOrkaGroupValPattern.FindStringSubmatch(line); m != nil {
				if m[1] != "orka.ai" && !strings.HasSuffix(m[1], ".orka.ai") {
					t.Errorf(
						"%s:%d: manifest API group %q must use orka.ai (or *.orka.ai)",
						path, lineNo, m[1],
					)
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
	for _, badQuoted := range []string{
		`"orka.xyz/task"`,
		"`orka.xyz/task`",
		`"acp.workspace.orka.io/execution-workspace"`,
	} {
		if m := labelPrefixOrkaPattern.FindStringSubmatch(badQuoted); m == nil || m[1] == "orka.ai" {
			t.Errorf("expected labelPrefixOrkaPattern to reject %s", badQuoted)
		}
	}
	for _, badYAMLKey := range []string{
		`    orka.io/platform-identity: "true"`,
		`    acp.workspace.orka.io/execution-workspace: "ws-1"`,
	} {
		if m := yamlOrkaKeyPattern.FindStringSubmatch(badYAMLKey); m == nil ||
			m[1] == "orka.ai" || strings.HasSuffix(m[1], ".orka.ai") {
			t.Errorf("expected yamlOrkaKeyPattern to match invalid manifest label prefix in %s", badYAMLKey)
		}
	}
	for _, badYAMLGroup := range []string{
		`apiVersion: core.orka.io/v1alpha1`,
		`  group: core.orka.dev`,
	} {
		if m := yamlOrkaGroupValPattern.FindStringSubmatch(badYAMLGroup); m == nil || m[1] == "orka.ai" {
			t.Errorf("expected yamlOrkaGroupValPattern to match %s", badYAMLGroup)
		}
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
}

func TestDockerfileLabelConventionsMatcher(t *testing.T) {
	for _, badLabel := range []string{
		`LABEL orka.ai.provider="codex" org.opencontainers.image.source="https://github.com/orka-agents/orka"`,
		`LABEL orka.ai.provider="https://example.com"`,
		`LABEL "orka.ai.provider"="codex"`,
		`LABEL 'orka.ai.provider'='codex'`,
		`LABEL orka.io.provider="codex"`,
		`LABEL core.orka.dev.provider="codex"`,
		`LABEL io.orka.provider="codex"`,
		`LABEL orka.io.provider codex`,
		`ONBUILD LABEL orka.io.provider="codex"`,
	} {
		keys := extractDockerfileLabelKeys(badLabel, '\\')
		rejected := false
		for _, k := range keys {
			if isInvalidOrkaDockerLabelKey(k) {
				rejected = true
			}
		}
		if !rejected {
			t.Errorf("expected Dockerfile label checker to reject %s (keys=%v)", badLabel, keys)
		}
	}
	for _, goodLabel := range []string{
		`LABEL ai.orka.acp.provider="core.orka.ai/task"`,
		`LABEL ai.orka.app.version="1"`,
		`LABEL ai.orka.cloud.provider="azure"`,
		`LABEL org.opencontainers.image.description="example orka.ai.provider=codex inside value"`,
		`LABEL description=hello\ orka.io.provider=foo`,
	} {
		for _, k := range extractDockerfileLabelKeys(goodLabel, '\\') {
			if isInvalidOrkaDockerLabelKey(k) {
				t.Errorf("did not expect Dockerfile label checker to reject key %q in %s", k, goodLabel)
			}
		}
	}
	for _, multilineBad := range []string{
		"LABEL or\\\nka.io.provider=x\n",
		"LABEL \\\norka.io.provider codex\n",
		"LABEL ai.orka.provider=x \\\n\n  orka.io.provider=y\n",
		"LABEL ai.orka.provider=x \\\n  # comment\n  orka.io.provider=y\n",
	} {
		lines, esc, err := parseDockerfileLogicalLines([]byte(multilineBad))
		if err != nil || len(lines) != 1 {
			t.Fatalf("parseDockerfileLogicalLines(%q) = %v, %v", multilineBad, lines, err)
		}
		rejected := false
		for _, k := range extractDockerfileLabelKeys(lines[0].text, esc) {
			if isInvalidOrkaDockerLabelKey(k) {
				rejected = true
			}
		}
		if !rejected {
			t.Errorf("expected multiline Dockerfile label to be rejected: %q (joined=%q)", multilineBad, lines[0].text)
		}
	}
	backtickLine := "LABEL ai.orka.acp.provider=\"codex\" `"
	if keys := extractDockerfileLabelKeys(backtickLine, '`'); len(keys) != 1 || keys[0] != "ai.orka.acp.provider" {
		t.Errorf("unexpected keys with backtick escape: %v", keys)
	}
	if !dockerEscapeDirectiveRe.MatchString("# escape=`") {
		t.Errorf("expected dockerEscapeDirectiveRe to match backtick escape directive")
	}
}

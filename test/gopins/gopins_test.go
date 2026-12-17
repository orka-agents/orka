package gopins

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/dockerfilecheck"
	"mvdan.cc/sh/v3/shell"
)

var (
	toolchainLine = regexp.MustCompile(`^toolchain go(\S+)\s*$`)
	golangImage   = regexp.MustCompile(`^(?:[\w.-]+(?::\d+)?/)*golang(?::([^@]*))?(@.*)?$`)
	sha256Digest  = regexp.MustCompile(`^@sha256:[0-9a-f]{64}$`)
	goVersionKey  = regexp.MustCompile(`^\s*go-version:\s*["']?([^"'\s#]+)`)
	tagVersion    = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(?:-[\w.]+)?$`)
	goBuilderRow  = regexp.MustCompile("^\\|\\s*Go builder\\s*\\|\\s*`([^`]+)`\\s*\\|")
)

var skippedDirs = map[string]bool{
	".git":         true,
	".claude":      true,
	"bin":          true,
	"node_modules": true,
	"vendor":       true,
}

type pin struct {
	file      string
	line      int
	source    string
	version   string
	minorOnly bool
	atLeast   bool
}

type checker struct {
	root     string
	expected string
	pins     []pin
	problems []string
	digests  map[string]string
}

func TestGoVersionPinsAgree(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	c := &checker{root: root}

	c.expected = c.toolchain("go.mod")
	if c.expected == "" {
		t.Fatalf("go.mod has no toolchain line; it sets the Go version every other pin must match")
	}
	c.toolchain(filepath.Join("pkg", "storage", "go.mod"))
	c.dockerfiles()
	c.workflows()
	c.docs(filepath.Join("website", "docs", "development", "development.md"))
	c.images(filepath.Join("workers", "acp", "images", "README.md"), "documented Go builder", documentedImage)

	c.checkVersions()
	if len(c.problems) > 0 {
		t.Errorf("Go version pins disagree; update every pin together:\n  %s", strings.Join(c.problems, "\n  "))
	}
}

func (c *checker) checkVersions() {
	for _, p := range c.pins {
		expected := c.expected
		switch {
		case p.atLeast:
			if !samePatchOrNewer(p.version, expected) {
				c.problems = append(c.problems, fmt.Sprintf("%s:%d: %s is %q, want %s.x at or above %q (go.mod toolchain)",
					p.file, p.line, p.source, p.version, majorMinor(expected), expected))
			}
			continue
		case p.minorOnly:
			expected = majorMinor(expected)
		}
		if p.version != expected {
			c.problems = append(c.problems, fmt.Sprintf("%s:%d: %s is %q, want %q (go.mod toolchain)",
				p.file, p.line, p.source, p.version, expected))
		}
	}
}

func (c *checker) rel(path string) string {
	rel, err := filepath.Rel(c.root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func (c *checker) lines(rel string) []string {
	data, err := os.ReadFile(filepath.Join(c.root, rel))
	if err != nil {
		c.problems = append(c.problems, fmt.Sprintf("%s: %v", filepath.ToSlash(rel), err))
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
}

func (c *checker) missing(rel, what string) {
	c.problems = append(c.problems, fmt.Sprintf("%s: no %s found; update this check if the file changed shape",
		filepath.ToSlash(rel), what))
}

func (c *checker) toolchain(rel string) string {
	found := ""
	for i, line := range c.lines(rel) {
		if m := toolchainLine.FindStringSubmatch(line); m != nil {
			found = m[1]
			c.pins = append(c.pins, pin{file: filepath.ToSlash(rel), line: i + 1, source: "toolchain", version: m[1]})
		}
	}
	if found == "" {
		c.missing(rel, "toolchain line")
	}
	return found
}

func (c *checker) images(rel, source string, reference func(string) string) {
	count := 0
	for index, line := range c.lines(rel) {
		if c.recordImage(rel, index+1, source, reference(line), false) {
			count++
		}
	}
	if count == 0 {
		c.missing(rel, "golang image")
	}
}

func (c *checker) recordImage(rel string, line int, source, ref string, sameDigest bool) bool {
	match := golangImage.FindStringSubmatch(ref)
	if match == nil {
		return false
	}
	file := filepath.ToSlash(rel)
	tag, digest := match[1], match[2]
	if !sha256Digest.MatchString(digest) {
		c.problems = append(c.problems, fmt.Sprintf("%s:%d: %s %q is not pinned by @sha256 digest",
			file, line, source, ref))
	} else if sameDigest && tag != "" {
		c.checkDigest(file, line, tag, digest)
	}
	version := tag
	if v := tagVersion.FindStringSubmatch(tag); v != nil {
		version = v[1]
	}
	c.pins = append(c.pins, pin{file: file, line: line, source: source + " " + ref, version: version, atLeast: true})
	return true
}

func (c *checker) checkDigest(file string, line int, tag, digest string) {
	if c.digests == nil {
		c.digests = make(map[string]string)
	}
	location := fmt.Sprintf("%s:%d", file, line)
	first, seen := c.digests[tag]
	if !seen {
		c.digests[tag] = digest + " " + location
		return
	}
	if want, at, _ := strings.Cut(first, " "); want != digest {
		c.problems = append(c.problems, fmt.Sprintf("%s: golang:%s digest %s differs from %s at %s",
			location, tag, digest, want, at))
	}
}

func (c *checker) scanDockerImages(rel string) int {
	instructions, err := dockerfilecheck.Parse(c.lines(rel))
	if err != nil {
		c.problems = append(c.problems, fmt.Sprintf("%s:%v", rel, err))
		return 0
	}
	defaults := make(map[string]dockerArg)
	stages := make(map[string]bool)
	seenFrom := false
	count := 0
	for _, instruction := range instructions {
		switch {
		case instruction.Name == "ARG" && !seenFrom:
			key, value, hasDefault := strings.Cut(instruction.Args, "=")
			if !hasDefault {
				if _, declared := defaults[key]; !declared {
					defaults[key] = dockerArg{unresolved: key, callerSupplied: true}
				}
				continue
			}
			arg, err := expandDockerWord(value, defaults)
			if err != nil {
				c.problems = append(c.problems, fmt.Sprintf("%s:%d: cannot resolve global ARG %s", rel, instruction.Line, key))
				arg = dockerArg{unresolved: key}
			}
			defaults[key] = arg
		case instruction.Name == "FROM":
			seenFrom = true
			ref, err := dockerBase(rel, instruction.Args, stages, defaults)
			if err != nil {
				c.problems = append(c.problems, fmt.Sprintf("%s:%d: cannot resolve FROM: %v", rel, instruction.Line, err))
			} else if c.recordImage(rel, instruction.Line, "golang image", ref, true) {
				count++
			}
		}
	}
	return count
}

type dockerArg struct {
	value          string
	unresolved     string
	callerSupplied bool
}

func expandDockerWord(word string, defaults map[string]dockerArg) (dockerArg, error) {
	var result dockerArg
	fields, err := shell.Fields(word, func(key string) string {
		arg, ok := defaults[key]
		if !ok {
			arg.unresolved = key
		}
		if result.unresolved == "" {
			result.unresolved = arg.unresolved
		}
		return arg.value
	})
	if err != nil {
		return result, err
	}
	if len(fields) > 1 {
		return result, fmt.Errorf("%q expanded to multiple words", word)
	}
	result.value = strings.Join(fields, "")
	return result, nil
}

var callerSuppliedRuntimeArgs = map[string]string{
	"examples/fibey-custom-agent-demo/Dockerfile.foundry": "AGENTKIT_IMAGE",
	"workers/acp/images/agentkit/Dockerfile":              "AGENTKIT_RUNTIME_IMAGE",
	"workers/acp/images/foundry/Dockerfile":               "FOUNDRY_RUNTIME_IMAGE",
}

func dockerBase(rel, args string, stages map[string]bool, defaults map[string]dockerArg) (string, error) {
	operands := strings.Fields(args)
	for len(operands) > 0 && strings.HasPrefix(operands[0], "--") {
		operands = operands[1:]
	}
	if len(operands) == 0 {
		return "", errors.New("missing base image")
	}
	if len(operands) == 3 && strings.EqualFold(operands[1], "AS") {
		defer func() { stages[strings.ToLower(operands[2])] = true }()
	}
	runtimeArg := callerSuppliedRuntimeArgs[rel]
	if defaults[runtimeArg].callerSupplied && operands[0] == "${"+runtimeArg+"}" {
		return "", nil
	}
	arg, err := expandDockerWord(operands[0], defaults)
	if err != nil {
		return "", err
	}
	if arg.unresolved != "" {
		return "", fmt.Errorf("base image %q depends on unresolved build argument %s", operands[0], arg.unresolved)
	}
	if arg.value == "" {
		return "", fmt.Errorf("base image %q expanded to an empty reference", operands[0])
	}
	if stages[strings.ToLower(arg.value)] {
		return "", nil
	}
	return arg.value, nil
}

func documentedImage(line string) string {
	if match := goBuilderRow.FindStringSubmatch(line); match != nil {
		return match[1]
	}
	return ""
}

func TestScanDockerImages(t *testing.T) {
	pinned := "golang:1.27.4@sha256:" + strings.Repeat("a", 64)
	withAlias := "# Use golang\nFROM --platform=$BUILDPLATFORM " + pinned +
		" AS golang\nFROM golang\nCOPY --from=golang /a /b"
	for _, test := range []struct {
		name         string
		line         string
		wantVersion  string
		wantProblems int
	}{
		{name: "without digest", line: "FROM golang AS builder", wantProblems: 1},
		{name: "with digest", line: "FROM docker.io/library/golang@sha256:" + strings.Repeat("a", 64)},
		{name: "only the base image is a pin", line: withAlias, wantVersion: "1.27.4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			if got := check.scanDockerImages("Dockerfile"); got != 1 {
				t.Fatalf("found %d Go images, want 1", got)
			}
			if len(check.pins) != 1 || check.pins[0].version != test.wantVersion {
				t.Fatalf("got pins %v, want one pin with version %q", check.pins, test.wantVersion)
			}
			if len(check.problems) != test.wantProblems {
				t.Errorf("got problems %v, want %d", check.problems, test.wantProblems)
			}
		})
	}
}

func TestScanDockerfileInstructions(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, test := range []struct {
		name         string
		contents     string
		wantVersion  string
		wantProblems int
		wantLine     int
	}{
		{
			name:        "image on the line after a continuation",
			contents:    "# syntax\nFROM \\\n  --platform=$BUILDPLATFORM \\\n  golang:1.27.4" + digest + " AS builder\n",
			wantVersion: "1.27.4",
			wantLine:    2,
		},
		{
			name:         "continued image without a digest",
			contents:     "FROM \\\n  golang:1.27.4 AS builder\n",
			wantVersion:  "1.27.4",
			wantProblems: 1,
			wantLine:     1,
		},
		{
			name:        "comment inside a continuation",
			contents:    "FROM \\\n  # pinned\n  golang:1.27.4" + digest + "\nRUN true \\\n  && true\n",
			wantVersion: "1.27.4",
			wantLine:    1,
		},
		{
			name:        "backslash in a standalone comment",
			contents:    "# this comment does not continue \\\nFROM golang:1.27.4" + digest + "\n",
			wantVersion: "1.27.4",
			wantLine:    2,
		},
		{
			name: "heredoc body is not a Dockerfile instruction",
			contents: "FROM scratch\nRUN <<'SCRIPT' <<-MORE\nFROM golang:1.27.3\nSCRIPT\n" +
				"FROM golang:1.27.2\n\tMORE\nFROM golang:1.27.4" + digest + "\n",
			wantVersion: "1.27.4",
			wantLine:    7,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			if got := check.scanDockerImages("Dockerfile"); got != 1 {
				t.Fatalf("found %d Go images, want 1", got)
			}
			if len(check.pins) != 1 || check.pins[0].version != test.wantVersion || check.pins[0].line != test.wantLine {
				t.Fatalf("got pins %v, want one pin with version %q at line %d", check.pins, test.wantVersion, test.wantLine)
			}
			if len(check.problems) != test.wantProblems {
				t.Errorf("got problems %v, want %d", check.problems, test.wantProblems)
			}
		})
	}
}

func TestScanDockerImagesResolvesGlobalArgDefault(t *testing.T) {
	root := t.TempDir()
	contents := "ARG GO_TAG=1.27.3\nARG GO_IMAGE=\"golang:$GO_TAG\"\nFROM ${GO_IMAGE}\n"
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	check := &checker{root: root, expected: "1.27.4"}
	if got := check.scanDockerImages("Dockerfile"); got != 1 {
		t.Fatalf("found %d Go images, want 1", got)
	}
	check.checkVersions()
	if len(check.problems) != 2 || !strings.Contains(check.problems[0], "not pinned by @sha256 digest") ||
		!strings.Contains(check.problems[1], "at or above") {
		t.Errorf("got problems %v, want missing digest and outdated version", check.problems)
	}
}

func TestScanDockerImagesRejectsUnresolvedArgs(t *testing.T) {
	for _, test := range []struct {
		name     string
		contents string
		line     int
	}{
		{"tag", "ARG GO_VERSION\nFROM golang:${GO_VERSION}\n", 2},
		{"indirect", "ARG GO_VERSION\nARG GO_TAG=$GO_VERSION\nARG GO_IMAGE=golang:$GO_TAG\nFROM $GO_IMAGE\n", 4},
		{"whole image", "FROM $GO_VERSION\n", 1},
		{"inline fallback", "ARG GO_VERSION\nFROM golang:${GO_VERSION:-1.27.4}\n", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			if got := check.scanDockerImages("Dockerfile"); got != 0 {
				t.Fatalf("found %d Go images, want no resolved Go images", got)
			}
			want := fmt.Sprintf("Dockerfile:%d: cannot resolve FROM:", test.line)
			if len(check.problems) != 1 || !strings.HasPrefix(check.problems[0], want) ||
				!strings.Contains(check.problems[0], "unresolved build argument GO_VERSION") {
				t.Errorf("got problems %v, want one unresolved GO_VERSION diagnostic at FROM", check.problems)
			}
		})
	}
}

func TestCallerSuppliedRuntimeExemptionIsExact(t *testing.T) {
	const rel = "workers/acp/images/foundry/Dockerfile"
	const refArg = "${FOUNDRY_RUNTIME_IMAGE}"
	defaults := map[string]dockerArg{
		"FOUNDRY_RUNTIME_IMAGE": {unresolved: "FOUNDRY_RUNTIME_IMAGE", callerSupplied: true},
	}
	stages := make(map[string]bool)
	ref, err := dockerBase(rel, "--platform=$TARGETPLATFORM "+refArg+" AS foundry", stages, defaults)
	if ref != "" || err != nil || !stages["foundry"] {
		t.Fatalf("runtime stage: got reference %q, stages %v, error %v", ref, stages, err)
	}
	if _, err := dockerBase("Dockerfile", refArg, stages, defaults); err == nil {
		t.Error("exempted a reference in a different Dockerfile")
	}
	if _, err := dockerBase(rel, "golang:"+refArg, stages, defaults); err == nil {
		t.Error("exempted a partial reference")
	}
	defaults["FOUNDRY_RUNTIME_IMAGE"] = dockerArg{value: "golang:1.27.3"}
	if ref, err := dockerBase(rel, refArg, stages, defaults); ref != "golang:1.27.3" || err != nil {
		t.Errorf("runtime with default: got reference %q, error %v", ref, err)
	}
}

func TestDocumentedDigestMayLag(t *testing.T) {
	root := t.TempDir()
	image := "golang:1.27.4-bookworm@sha256:"
	files := map[string]string{
		"Dockerfile": "FROM " + image + strings.Repeat("b", 64) + "\n",
		"README.md":  "| Go builder | `" + image + strings.Repeat("a", 64) + "` |\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := &checker{root: root}
	check.images("README.md", "documented Go builder", documentedImage)
	check.scanDockerImages("Dockerfile")
	if len(check.problems) != 0 {
		t.Errorf("a Dockerfile digest refresh must not need a README edit: %v", check.problems)
	}
}

func TestImagesAllowNewerPatch(t *testing.T) {
	for version, want := range map[string]bool{
		"1.27.4": true,
		"1.27.5": true,
		"1.27.3": false,
		"1.28.0": false,
		"1.26.9": false,
		"1.27":   false,
		"":       false,
	} {
		check := &checker{expected: "1.27.4", pins: []pin{{file: "Dockerfile", line: 1, source: "golang image",
			version: version, atLeast: true}}}
		check.checkVersions()
		if got := len(check.problems) == 0; got != want {
			t.Errorf("image version %q accepted = %v, want %v (problems %v)", version, got, want, check.problems)
		}
	}
}

func TestSameTagNeedsSameDigest(t *testing.T) {
	image := func(digit string) string {
		return "FROM golang:1.27.4-bookworm@sha256:" + strings.Repeat(digit, 64) + "\n"
	}
	for _, test := range []struct {
		name         string
		contents     string
		wantProblems int
	}{
		{name: "matching digests", contents: image("a") + image("a")},
		{name: "stale digest", contents: image("a") + image("b"), wantProblems: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			check.scanDockerImages("Dockerfile")
			if len(check.problems) != test.wantProblems {
				t.Errorf("got problems %v, want %d", check.problems, test.wantProblems)
			}
		})
	}
}

func TestDocumentedVersions(t *testing.T) {
	const versions = "toolchain go1.27.4. Go downloads 1.27.4. CI builds on 1.27."
	staleMinor := strings.ReplaceAll(versions, "CI builds on 1.27", "CI builds on 1.26")
	for _, test := range []struct {
		name        string
		contents    string
		wantProblem string
	}{
		{name: "matching versions", contents: versions},
		{
			name:        "stale minor after long line",
			contents:    strings.Repeat("x", 1024*1024) + "\n" + staleMinor,
			wantProblem: `documented CI Go version is "1.26", want "1.27"`,
		},
		{
			name:        "missing download version",
			contents:    strings.ReplaceAll(versions, "Go downloads", "Go fetches"),
			wantProblem: "no documented Go download version found",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			const rel = "development.md"
			check := &checker{root: t.TempDir(), expected: "1.27.4"}
			if err := os.WriteFile(filepath.Join(check.root, rel), []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			check.docs(rel)
			check.checkVersions()
			if test.wantProblem == "" {
				if len(check.problems) != 0 {
					t.Errorf("unexpected problems: %v", check.problems)
				}
			} else if len(check.problems) != 1 || !strings.Contains(check.problems[0], test.wantProblem) {
				t.Errorf("got problems %v, want %q", check.problems, test.wantProblem)
			}
		})
	}
}

func isDockerfile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".dockerignore") {
		return false
	}
	for _, base := range []string{"dockerfile", "containerfile"} {
		if lower == base || strings.HasPrefix(lower, base+".") || strings.HasSuffix(lower, "."+base) {
			return true
		}
	}
	return false
}

func (c *checker) dockerfiles() {
	var found []string
	err := filepath.WalkDir(c.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != c.root && skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if isDockerfile(d.Name()) {
			found = append(found, c.rel(path))
		}
		return nil
	})
	if err != nil {
		c.problems = append(c.problems, fmt.Sprintf("walking the repository for Dockerfiles: %v", err))
		return
	}
	images := 0
	for _, rel := range found {
		images += c.scanDockerImages(rel)
	}
	if images == 0 {
		c.missing(".", "golang image in any Dockerfile")
	}
}

func (c *checker) workflows() {
	dir := filepath.Join(".github", "workflows")
	entries, err := os.ReadDir(filepath.Join(c.root, dir))
	if err != nil {
		c.problems = append(c.problems, fmt.Sprintf("%s: %v", filepath.ToSlash(dir), err))
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) {
			continue
		}
		rel := filepath.Join(dir, name)
		for i, line := range c.lines(rel) {
			if m := goVersionKey.FindStringSubmatch(line); m != nil {
				c.pins = append(c.pins, pin{file: filepath.ToSlash(rel), line: i + 1, source: "go-version",
					version: m[1], minorOnly: m[1] == majorMinor(m[1])})
			}
		}
	}
}

func (c *checker) docs(rel string) {
	lines := c.lines(rel)
	for _, field := range documentedVersions {
		found := false
		for i, line := range lines {
			for _, m := range field.pattern.FindAllStringSubmatch(line, -1) {
				found = true
				c.pins = append(c.pins, pin{file: filepath.ToSlash(rel), line: i + 1, source: field.name,
					version: m[1], minorOnly: field.minorOnly})
			}
		}
		if !found {
			c.missing(rel, field.name)
		}
	}
}

var documentedVersions = []struct {
	name      string
	pattern   *regexp.Regexp
	minorOnly bool
}{
	{name: "documented Go toolchain version", pattern: regexp.MustCompile(`toolchain go(\d+\.\d+\.\d+)\b`)},
	{name: "documented Go download version", pattern: regexp.MustCompile(`Go downloads (\d+\.\d+\.\d+)\b`)},
	{
		name:      "documented CI Go version",
		pattern:   regexp.MustCompile(`CI builds on (\d+\.\d+(?:\.\d+)?)\b`),
		minorOnly: true,
	},
}

func samePatchOrNewer(version, toolchain string) bool {
	if majorMinor(version) != majorMinor(toolchain) {
		return false
	}
	have, ok := patch(version)
	if !ok {
		return false
	}
	want, ok := patch(toolchain)
	return ok && have >= want
}

func patch(version string) (int, bool) {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) != 3 {
		return 0, false
	}
	n, err := strconv.Atoi(parts[2])
	return n, err == nil
}

func majorMinor(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return version
	}
	return parts[0] + "." + parts[1]
}

package gopins

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	toolchainLine = regexp.MustCompile(`^toolchain go(\S+)\s*$`)
	golangImage   = regexp.MustCompile(`^(?:[\w.-]+(?::\d+)?/)*golang(?::([^@]+))?(@.*)?$`)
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
	if c.scanImages(rel, source, reference, false) == 0 {
		c.missing(rel, "golang image")
	}
}

type instruction struct {
	line int
	text string
}

func (c *checker) scanImages(rel, source string, reference func(string) string, dockerfile bool) int {
	lines := c.lines(rel)
	entries := make([]instruction, 0, len(lines))
	if dockerfile {
		entries = dockerInstructions(lines)
	} else {
		for i, line := range lines {
			entries = append(entries, instruction{line: i + 1, text: line})
		}
	}
	count := 0
	for _, entry := range entries {
		if c.recordImage(rel, entry.line, source, reference(entry.text), dockerfile) {
			count++
		}
	}
	return count
}

func dockerInstructions(lines []string) []instruction {
	var entries []instruction
	var current strings.Builder
	start := 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if start != 0 && (trimmed == "" || strings.HasPrefix(trimmed, "#")) {
			continue
		}
		if start == 0 {
			start = i + 1
		}
		continued := strings.HasSuffix(trimmed, "\\")
		if continued {
			trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, "\\"))
		}
		if current.Len() > 0 && trimmed != "" {
			current.WriteByte(' ')
		}
		current.WriteString(trimmed)
		if !continued {
			entries = append(entries, instruction{line: start, text: current.String()})
			current.Reset()
			start = 0
		}
	}
	if start != 0 {
		entries = append(entries, instruction{line: start, text: current.String()})
	}
	return entries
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

func dockerImage() func(string) string {
	stages := make(map[string]bool)
	return func(line string) string {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
			return ""
		}
		operands := fields[1:]
		for len(operands) > 0 && strings.HasPrefix(operands[0], "--") {
			operands = operands[1:]
		}
		if len(operands) == 0 {
			return ""
		}
		ref := operands[0]
		isStage := stages[strings.ToLower(ref)]
		if len(operands) == 3 && strings.EqualFold(operands[1], "AS") {
			stages[strings.ToLower(operands[2])] = true
		}
		if isStage {
			return ""
		}
		return ref
	}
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
			if got := check.scanImages("Dockerfile", "golang image", dockerImage(), true); got != 1 {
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

func TestScanContinuedDockerImages(t *testing.T) {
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
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			if got := check.scanImages("Dockerfile", "golang image", dockerImage(), true); got != 1 {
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
	check.scanImages("Dockerfile", "golang image", dockerImage(), true)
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
			check.scanImages("Dockerfile", "golang image", dockerImage(), true)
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
		images += c.scanImages(rel, "golang image", dockerImage(), true)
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

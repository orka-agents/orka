package gopins

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

var (
	toolchainLine = regexp.MustCompile(`^toolchain go(\S+)\s*$`)
	golangImage   = regexp.MustCompile(`^(?:[\w.-]+(?::\d+)?/)*golang(?::([^@]+))?(@.*)?$`)
	sha256Digest  = regexp.MustCompile(`^@sha256:[0-9a-f]{64}$`)
	goVersionKey  = regexp.MustCompile(`^\s*go-version:\s*["']?([^"'\s#]+)`)
	tagVersion    = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(?:-[\w.]+)?$`)
	docsToolchain = regexp.MustCompile(`toolchain go(\d+\.\d+\.\d+)`)
	docsDownloads = regexp.MustCompile(`Go downloads (\d+\.\d+\.\d+)`)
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
}

type checker struct {
	root     string
	expected string
	pins     []pin
	problems []string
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
	c.images(filepath.Join("scripts", "security-scan-e2e.sh"), "heredoc Dockerfile")
	c.images(filepath.Join(".devcontainer", "devcontainer.json"), "devcontainer image")
	c.workflows()
	c.docs(filepath.Join("website", "docs", "development", "development.md"), docsToolchain, docsDownloads)
	c.images(filepath.Join("workers", "acp", "images", "README.md"), "documented Go builder")

	for _, p := range c.pins {
		if p.version == c.expected {
			continue
		}
		if p.minorOnly && p.version == majorMinor(c.expected) {
			continue
		}
		c.problems = append(c.problems, fmt.Sprintf("%s:%d: %s is %q, want %q (go.mod toolchain)",
			p.file, p.line, p.source, p.version, c.expected))
	}
	if len(c.problems) > 0 {
		t.Errorf("Go version pins disagree; update every pin together:\n  %s", strings.Join(c.problems, "\n  "))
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
	var out []string
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		out = append(out, scanner.Text())
	}
	return out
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

func (c *checker) images(rel, source string) {
	if c.scanImages(rel, source) == 0 {
		c.missing(rel, "golang image")
	}
}

func (c *checker) scanImages(rel, source string) int {
	count := 0
	file := filepath.ToSlash(rel)
	for i, line := range c.lines(rel) {
		for ref := range strings.FieldsFuncSeq(line, imageTokenSeparator) {
			match := golangImage.FindStringSubmatch(ref)
			if match == nil {
				continue
			}
			count++
			tag, digest := match[1], match[2]
			if !sha256Digest.MatchString(digest) {
				c.problems = append(c.problems, fmt.Sprintf("%s:%d: %s %q is not pinned by @sha256 digest",
					file, i+1, source, ref))
			}
			version := tag
			if v := tagVersion.FindStringSubmatch(tag); v != nil {
				version = v[1]
			}
			c.pins = append(c.pins, pin{file: file, line: i + 1, source: source + " " + ref, version: version})
		}
	}
	return count
}

func imageTokenSeparator(char rune) bool {
	return unicode.IsSpace(char) || strings.ContainsRune("=\"'`|,()<>", char)
}

func TestScanImagesRecognizesTaglessGoImages(t *testing.T) {
	for _, test := range []struct {
		name         string
		line         string
		wantProblems int
	}{
		{name: "without digest", line: "FROM golang AS builder", wantProblems: 1},
		{name: "with digest", line: "FROM docker.io/library/golang@sha256:" + strings.Repeat("a", 64)},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(test.line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			check := &checker{root: root}
			if got := check.scanImages("Dockerfile", "golang image"); got != 1 {
				t.Fatalf("found %d Go images, want 1", got)
			}
			if len(check.pins) != 1 || check.pins[0].version != "" {
				t.Fatalf("got pins %v, want one pin with a missing version", check.pins)
			}
			if len(check.problems) != test.wantProblems {
				t.Errorf("got problems %v, want %d", check.problems, test.wantProblems)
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
		images += c.scanImages(rel, "golang image")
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
					version: m[1], minorOnly: true})
			}
		}
	}
}

func (c *checker) docs(rel string, patterns ...*regexp.Regexp) {
	count := 0
	for i, line := range c.lines(rel) {
		for _, re := range patterns {
			for _, m := range re.FindAllStringSubmatch(line, -1) {
				count++
				c.pins = append(c.pins, pin{file: filepath.ToSlash(rel), line: i + 1, source: "documented Go version",
					version: m[1]})
			}
		}
	}
	if count == 0 {
		c.missing(rel, "documented Go toolchain version")
	}
}

func majorMinor(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return version
	}
	return parts[0] + "." + parts[1]
}

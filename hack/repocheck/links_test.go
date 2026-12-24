/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package repocheck

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const mainTreeURL = "https://github.com/orka-agents/orka/"

var (
	markdownLink = regexp.MustCompile(`\]\(<?([^)\s>]+)>?(?:\s+"[^"]*")?\)`)
	fencedCode   = regexp.MustCompile("(?ms)^[ \t]*(```|~~~).*?^[ \t]*(```|~~~)[ \t]*$")
	inlineCode   = regexp.MustCompile("`[^`\n]*`")
)

func repositoryLinkTarget(file, link string) string {
	link, _, _ = strings.Cut(link, "#")
	link, _, _ = strings.Cut(link, "?")
	for _, prefix := range []string{"blob/main/", "tree/main/"} {
		if target, ok := strings.CutPrefix(link, mainTreeURL+prefix); ok {
			return path.Clean(target)
		}
	}
	if link == "" || strings.Contains(link, ":") || strings.HasPrefix(link, "/") {
		return ""
	}
	return path.Join(path.Dir(file), link)
}

func TestRepositoryLinkTarget(t *testing.T) {
	for link, want := range map[string]string{
		"../a.md#part":                 "docs/a.md",
		mainTreeURL + "blob/main/x.go": "x.go",
		mainTreeURL + "blob/v1.0.0/x":  "",
		"https://example.com":          "",
		"mailto:a@example.com":         "",
		"#part":                        "",
		"/docs/overview":               "",
	} {
		if got := repositoryLinkTarget("docs/guides/b.md", link); got != want {
			t.Errorf("repositoryLinkTarget(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestMarkdownLinksResolve(t *testing.T) {
	root := repoRoot(t)
	for _, f := range trackedFiles(t, root) {
		if !strings.HasSuffix(f.path, ".md") || strings.Contains(f.path, "/testdata/") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, f.path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		text := inlineCode.ReplaceAllString(fencedCode.ReplaceAllString(string(data), ""), "")
		for _, match := range markdownLink.FindAllStringSubmatch(text, -1) {
			target := repositoryLinkTarget(f.path, match[1])
			if target == "" {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(target))); err != nil {
				t.Errorf("%s: link %s points at %s, which does not exist", f.path, match[1], target)
			}
		}
	}
}

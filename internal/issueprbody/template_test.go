package issueprbody

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type templateTransport func(*http.Request) (*http.Response, error)

func (transport templateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func contentsFile(markdown string) string {
	return fmt.Sprintf(`{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(markdown)))
}

func templateClient(t *testing.T, ref string, fixtures map[string]string, visited *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: templateTransport(func(req *http.Request) (*http.Response, error) {
		path, ok := strings.CutPrefix(req.URL.Path, "/repos/org/repo/contents/")
		if !ok || req.Method != http.MethodGet || req.URL.Query().Get("ref") != ref || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatalf("unexpected Contents request: %s %s", req.Method, req.URL)
		}
		*visited = append(*visited, path)
		body, ok := fixtures[path]
		status := http.StatusOK
		if !ok {
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestFindTemplateUsesBaseRef(t *testing.T) {
	t.Parallel()
	const baseRef = "release/v2+stable"
	path := ".github/" + templateFile
	var visited []string
	client := templateClient(t, baseRef, map[string]string{path: contentsFile("## Summary\n")}, &visited)
	got := FindTemplate(t.Context(), client, "https://example.com/repos/org/repo", "fixture", baseRef)
	if !slices.Equal(got, []Heading{{2, "Summary"}}) || !slices.Equal(visited, []string{path}) {
		t.Fatalf("headings = %v, requests = %v", got, visited)
	}
}

func TestFindTemplatePrecedenceAndFallback(t *testing.T) {
	t.Parallel()
	single, upper, dir := ".github/"+templateFile, ".github/"+upperTemplateFile, strings.TrimSuffix(templateDir, "/")
	first, second := templateDir+"a.md", templateDir+"z.md"
	docs := "docs/" + templateFile
	listing := `[{"name":"z.md","type":"file"},{"name":"0.md","type":"symlink"},{"name":"a.md","type":"file"}]`
	for _, tc := range []struct {
		name     string
		fixtures map[string]string
		visited  []string
		title    string
	}{
		{"single file", map[string]string{single: contentsFile("## Single"), dir: listing}, []string{single}, "Single"},
		{"uppercase file", map[string]string{upper: contentsFile("## Uppercase"), dir: listing}, []string{single, upper}, "Uppercase"},
		{"first usable directory file", map[string]string{dir: listing, first: contentsFile("Prose only"), second: contentsFile("## Directory"), templateFile: contentsFile("## Root")},
			[]string{single, upper, dir, first, second}, "Directory"},
		{"docs fallback", map[string]string{single: "malformed", templateFile: contentsFile(strings.Repeat("x", maxTemplateBytes+1)), docs: contentsFile("## Docs")},
			[]string{single, upper, dir, templateFile, upperTemplateFile, docs}, "Docs"},
		{"none", nil, []string{single, upper, dir, templateFile, upperTemplateFile, docs, "docs/" + upperTemplateFile}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visited []string
			client := templateClient(t, "main", tc.fixtures, &visited)
			got := FindTemplate(t.Context(), client, "https://example.com/repos/org/repo", "fixture", "main")
			var expected []Heading
			if tc.title != "" {
				expected = []Heading{{2, tc.title}}
			}
			if !slices.Equal(got, expected) || !slices.Equal(visited, tc.visited) {
				t.Fatalf("headings = %v (want %v), requests = %v (want %v)", got, expected, visited, tc.visited)
			}
		})
	}
}

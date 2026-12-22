package issueprbody

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/orka-agents/orka/internal/security"
)

const (
	templateFile          = "pull_request_template.md"
	upperTemplateFile     = "PULL_REQUEST_TEMPLATE.md"
	templateDir           = ".github/PULL_REQUEST_TEMPLATE/"
	maxContentsBytes      = 128 << 10
	maxTemplateBytes      = 32 << 10
	maxTemplateCandidates = 8
	maxHeadings           = 24
)

type Heading struct {
	Level int
	Title string
}

type contentsEntry struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Encoding     string `json:"encoding"`
	Content      string `json:"content"`
	SubmoduleURL string `json:"submodule_git_url"`
}

func FindTemplate(ctx context.Context, client *http.Client, repoURL, token, baseRef string) []Heading {
	if strings.TrimSpace(baseRef) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	lookupClient := *client
	lookupClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	query := url.Values{"ref": {baseRef}}.Encode()
	get := func(path string, result any) bool {
		return readContents(ctx, &lookupClient, repoURL+"/contents/"+path+"?"+query, token, result)
	}
	for _, name := range []string{templateFile, upperTemplateFile} {
		if headings := readTemplate(get, ".github/"+name); len(headings) > 0 {
			return headings
		}
	}
	var entries []contentsEntry
	if get(strings.TrimSuffix(templateDir, "/"), &entries) {
		for _, name := range templateNames(entries) {
			if headings := readTemplate(get, templateDir+url.PathEscape(name)); len(headings) > 0 {
				return headings
			}
		}
	}
	for _, path := range []string{templateFile, upperTemplateFile, "docs/" + templateFile, "docs/" + upperTemplateFile} {
		if headings := readTemplate(get, path); len(headings) > 0 {
			return headings
		}
	}
	return nil
}

func templateNames(entries []contentsEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type == "file" && entry.SubmoduleURL == "" && !strings.ContainsAny(entry.Name, "/\\") &&
			strings.HasSuffix(strings.ToLower(entry.Name), ".md") {
			names = append(names, entry.Name)
		}
	}
	slices.Sort(names)
	return names[:min(len(names), maxTemplateCandidates)]
}

func readContents(ctx context.Context, client *http.Client, endpoint, token string, result any) bool {
	if ctx.Err() != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxContentsBytes+1))
	return err == nil && len(data) <= maxContentsBytes && json.Unmarshal(data, result) == nil
}

func readTemplate(get func(string, any) bool, path string) []Heading {
	var file contentsEntry
	if !get(path, &file) || file.Type != "file" || file.SubmoduleURL != "" || file.Encoding != "base64" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil || len(data) > maxTemplateBytes {
		return nil
	}
	return parseHeadings(data)
}

func parseHeadings(source []byte) []Heading {
	document := goldmark.DefaultParser().Parse(text.NewReader(source))
	var headings []Heading
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		heading, ok := node.(*ast.Heading)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		title := strings.Join(strings.Fields(string(heading.Lines().Value(source))), " ")
		if title != "" {
			if security.LooksLikeSecret(title) {
				title = "Redacted heading"
			}
			headings = append(headings, Heading{Level: heading.Level, Title: title})
		}
		if len(headings) == maxHeadings {
			return ast.WalkStop, nil
		}
		return ast.WalkSkipChildren, nil
	})
	return headings
}

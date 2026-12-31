package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

func TestValidatedURLAllowsPinnedGitHubReleaseRedirects(t *testing.T) {
	t.Parallel()
	accepted := []string{
		"https://github.com/github/copilot-cli/releases/download/v1.0.74/copilot-linux-x64.tar.gz",
		"https://release-assets.githubusercontent.com/github-production-release-asset/object?sig=ephemeral",
		"https://raw.githubusercontent.com/github/copilot-cli/commit/LICENSE.md",
		"https://snapshot.debian.org/file/096560a159a8be70155f16209d91777019011677",
		"https://deb.debian.org/debian/pool/main/r/rust-ripgrep/ripgrep_15.2.0-1_amd64.deb",
	}
	for _, rawURL := range accepted {
		if _, err := validatedURL(rawURL); err != nil {
			t.Errorf("validatedURL(%q) error = %v", rawURL, err)
		}
	}

	rejected := []string{
		"http://github.com/github/copilot-cli/releases/download/v1.0.74/copilot-linux-x64.tar.gz",
		"https://github.com/github/copilot-cli/releases/download/v1.0.74/copilot-linux-x64.tar.gz?cache=bypass",
		"https://example.com/copilot.tar.gz",
		"https://github.com/other/project/releases/download/v1/artifact.tar.gz",
		"https://release-assets.githubusercontent.com/other/path?sig=ephemeral",
		"https://github.com/github/copilot-cli/releases/download/../../../../other/project/releases/download/v1/a",
		"https://github.com/github/copilot-cli/releases/download/%2e%2e/%2e%2e/a",
		"https://github.com/github/copilot-cli/releases/download/a%2Fb",
		"https://user@github.com/github/copilot-cli/releases/download/v1/copilot.tar.gz",
		"https://snapshot.debian.org/file/not-a-digest",
		"https://snapshot.debian.org/file/096560a159a8be70155f16209d91777019011677/extra",
		"https://snapshot.debian.org/file/096560a159a8be70155f16209d91777019011677?download=1",
		"https://deb.debian.org/debian/pool/main/r/other/package.deb",
		"https://deb.debian.org/debian/pool/main/r/rust-ripgrep/not-ripgrep.txt",
	}
	for _, rawURL := range rejected {
		if _, err := validatedURL(rawURL); err == nil {
			t.Errorf("validatedURL(%q) unexpectedly succeeded", rawURL)
		}
	}
}

func TestRedactDownloadErrorRemovesSignedQuery(t *testing.T) {
	t.Parallel()
	original := &url.Error{
		Op: "Get",
		URL: "https://release-assets.githubusercontent.com/github-production-release-asset/object" +
			"?alpha=opaque-marker&beta=opaque-marker",
		Err: errors.New(`failed to parse Location header "https://release-assets.githubusercontent.com/object` +
			`?alpha=opaque-marker"`),
	}
	redacted := redactDownloadError(original)
	message := redacted.Error()
	if strings.Contains(message, "alpha=") || strings.Contains(message, "beta=") ||
		strings.Contains(message, "opaque-marker") {
		t.Fatalf("redacted error exposed signed query: %q", message)
	}
	if !strings.Contains(message, "release-assets.githubusercontent.com/github-production-release-asset/object") ||
		!strings.Contains(message, "request failed") {
		t.Fatalf("redacted error lost safe diagnostics: %q", message)
	}
	if !strings.Contains(original.URL, "alpha=opaque-marker") {
		t.Fatal("redaction mutated the original url.Error")
	}
}

type artifactTransport func(*http.Request) (*http.Response, error)

func (f artifactTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDownloadRetriesOnlyTransientFailures(t *testing.T) {
	const source = "https://raw.githubusercontent.com/example/repo/rev/file"
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, tc := range []struct {
		name     string
		statuses []int
		wantErr  string
	}{
		{"recovers", []int{503, 502, 200}, ""},
		{"dropped body", []int{0, 200}, ""},
		{"dropped connection", []int{-1, 200}, ""},
		{"bounded", []int{503, 503, 503}, "HTTP 503"},
		{"not found", []int{404}, "HTTP 404"},
		{"invalid contents", []int{200}, "SHA-256 mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "artifact")
			attempts := 0
			synctest.Test(t, func(t *testing.T) {
				http.DefaultTransport = artifactTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != source || attempts >= len(tc.statuses) {
						t.Fatalf("unexpected request on attempt %d", attempts+1)
					}
					status := tc.statuses[attempts]
					attempts++
					if status == -1 {
						return nil, io.EOF
					}
					if status == 0 {
						body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
						return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
					}
					body := "unavailable"
					if status == 200 && tc.wantErr == "" {
						body = "verified"
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				err := download(source, fmt.Sprintf("%x", sha256.Sum256([]byte("verified"))), output, 64)
				if tc.wantErr == "" && err != nil {
					t.Fatal(err)
				}
				if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Fatalf("download error = %v, want %q", err, tc.wantErr)
				}
			})
			if attempts != len(tc.statuses) {
				t.Fatalf("attempts = %d, want %d", attempts, len(tc.statuses))
			}
			data, err := os.ReadFile(output)
			if tc.wantErr != "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("artifact published on failure: %v", err)
				}
			} else if err != nil || string(data) != "verified" {
				t.Fatalf("unexpected output %q, error %v", data, err)
			}
		})
	}
}

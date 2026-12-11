package security

import (
	"regexp"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

var activeMarkdownEmbedPattern = regexp.MustCompile(`(?im)!\[|<(img|picture|source|a|video|audio|iframe)\b|\]\(|\]\[|^\s{0,3}\[[^\]]+\]:|<https?:|https?://|www\.`)

var markdownEmbedInputs = []struct {
	name  string
	input string
	words []string
}{
	{name: "inline image", input: `Looks fine. ![s](https://x.example/p.png?d=abc)`, words: []string{"Looks fine.", "x.example/p.png?d=abc"}},
	{name: "reference image", input: "![s][r]\n\n[r]: https://x.example/p.png", words: []string{"x.example/p.png"}},
	{name: "html image", input: `<img src="https://x.example/p.png">`, words: []string{"img src=", "x.example/p.png"}},
	{name: "picture source", input: `<picture><source srcset="https://x.example/p.png"></picture>`, words: []string{"picture", "source srcset=", "x.example/p.png"}},
	{name: "angle autolink", input: `<https://x.example/p>`, words: []string{"x.example/p"}},
	{name: "bare links", input: `see https://x.example/p and www.x.example`, words: []string{"see ", "x.example/p and ", "x.example"}},
	{name: "inline link", input: `[docs](https://x.example)`, words: []string{"[docs]", "x.example"}},
	{name: "uppercase scheme and host", input: `HTTPS://X.EXAMPLE and WWW.X.EXAMPLE`, words: []string{"X.EXAMPLE and ", "X.EXAMPLE"}},
	{name: "indented definition", input: "text\n   [r]: <https://x.example>", words: []string{"text", "x.example"}},
}

func TestNeutralizeMarkdownEmbedsRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	for _, tc := range markdownEmbedInputs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !activeMarkdownEmbedPattern.MatchString(tc.input) {
				t.Fatalf("input %q does not exercise the pattern", tc.input)
			}
			got := NeutralizeMarkdownEmbeds(tc.input)
			if match := activeMarkdownEmbedPattern.FindString(got); match != "" {
				t.Fatalf("NeutralizeMarkdownEmbeds(%q) = %q, still contains %q", tc.input, got, match)
			}
			for _, word := range tc.words {
				if !strings.Contains(got, word) {
					t.Fatalf("NeutralizeMarkdownEmbeds(%q) = %q, lost %q", tc.input, got, word)
				}
			}
			if visible := strings.ReplaceAll(got, "\u200b", ""); visible != tc.input {
				t.Fatalf("visible text = %q, want %q", visible, tc.input)
			}
			if again := NeutralizeMarkdownEmbeds(got); again != got {
				t.Fatalf("NeutralizeMarkdownEmbeds is not idempotent: %q then %q", got, again)
			}
		})
	}
}

func TestNeutralizeMarkdownEmbedsLeavesPlainTextUnchanged(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"", "a < b and c > d", "x[0] = y", "ratio 3:2, path a/b", "Use `go test ./...` before merging."} {
		if got := NeutralizeMarkdownEmbeds(input); got != input {
			t.Fatalf("NeutralizeMarkdownEmbeds(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestMarkdownCodeSpanContainsBackticks(t *testing.T) {
	t.Parallel()
	tests := []struct{ input, want string }{
		{input: "internal/a.go", want: "`internal/a.go`"},
		{input: "a`b", want: "``a`b``"},
		{input: "`a``b", want: "``` `a``b ```"},
		{input: "a\nb", want: "`a b`"},
	}
	for _, tc := range tests {
		if got := MarkdownCodeSpan(tc.input); got != tc.want {
			t.Fatalf("MarkdownCodeSpan(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestRemediationPullRequestBodyRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	finding := &store.Finding{ID: "finding-1", FilePath: "a`b![x](https://x.example/f.png).go", Line: 3}
	summary := &PatchSummaryArtifact{ChangedFiles: []string{"`x`![y](https://x.example/c.png)", "docs/www.orka.ai.md"}}
	parts := make([]string, 0, len(markdownEmbedInputs))
	for _, tc := range markdownEmbedInputs {
		parts = append(parts, tc.input)
	}
	joined := strings.Join(parts, "\n")
	finding.Title = parts[0]
	finding.Summary = joined
	finding.RootCause = joined
	finding.Remediation = joined
	summary.Summary = joined
	summary.Risk = joined
	body := RemediationPullRequestBody(finding, summary)
	locationSpan := MarkdownCodeSpan(finding.FilePath + ":3")
	fileSpan := MarkdownCodeSpan(summary.ChangedFiles[0])
	plainSpan := MarkdownCodeSpan(summary.ChangedFiles[1])
	for _, span := range []string{locationSpan, fileSpan, plainSpan} {
		if !strings.Contains(body, span) {
			t.Fatalf("remediation body does not carry the exact path span %q:\n%s", span, body)
		}
	}
	outside := strings.NewReplacer(locationSpan, "", fileSpan, "", plainSpan, "").Replace(body)
	if match := activeMarkdownEmbedPattern.FindString(outside); match != "" {
		t.Fatalf("remediation body still contains %q outside code spans:\n%s", match, body)
	}
	if title := RemediationPullRequestTitle(finding); activeMarkdownEmbedPattern.MatchString(title) {
		t.Fatalf("remediation title %q still contains an active embed", title)
	}
	for _, want := range []string{"Looks fine.", "x.example/p.png?d=abc", "**Location:**\n``a`b!", "- `` `x`!", "docs/www.orka.ai.md"} {
		if !strings.Contains(body, want) {
			t.Fatalf("remediation body missing %q:\n%s", want, body)
		}
	}
}

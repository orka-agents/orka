package controller

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

var repositoryMonitorActiveEmbedPattern = regexp.MustCompile(`(?im)!\[|<(img|picture|source|a|video|audio|iframe)\b|\]\(|\]\[|^\s{0,3}\[[^\]]+\]:|<https?:|https?://|www\.`)

const repositoryMonitorEmbedSample = "Looks fine. ![s](https://x.example/p.png?d=abc)\n" +
	"![s][r]\n\n[r]: https://x.example/p.png\n" +
	`<img src="https://x.example/p.png">` + "\n" +
	`<picture><source srcset="https://x.example/p.png"></picture>` + "\n" +
	"<https://x.example/p>\n" +
	"see https://x.example/p and www.x.example\n" +
	"[docs](https://x.example)"

func requireRepositoryMonitorTextInert(t *testing.T, label, rendered string, words ...string) {
	t.Helper()
	if match := repositoryMonitorActiveEmbedPattern.FindString(rendered); match != "" {
		t.Fatalf("%s still contains %q:\n%s", label, match, rendered)
	}
	for _, word := range append([]string{"Looks fine.", "x.example/p.png?d=abc", "see "}, words...) {
		if !strings.Contains(rendered, word) {
			t.Fatalf("%s lost %q:\n%s", label, word, rendered)
		}
	}
}

func TestRenderRepositoryMonitorReviewBodyRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorReviewIngestTestMonitor("published-embeds")
	item := &store.MonitorItem{Number: 1}
	task := repositoryMonitorReviewIngestTestTask("published-embeds-task", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	findings := []repositoryMonitorReviewFinding{
		{ID: "f1", Priority: "P1", File: "internal/a.go", Line: 4, Title: "![t](https://x.example/t.png)", Body: repositoryMonitorEmbedSample, Recommendation: repositoryMonitorEmbedSample},
		{ID: "f2", Priority: "P2", OutsideChanges: true, Title: "outside www.x.example", Body: repositoryMonitorEmbedSample},
	}
	encoded, err := json.Marshal(findings)
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ReviewRecord{
		ID: "review-1", HeadSHA: repositoryMonitorTestHeadSHA,
		Verdict: "<img src=https://x.example/v.png>", Confidence: "[c](https://x.example)",
		Summary: repositoryMonitorEmbedSample, FindingsJSON: string(encoded),
		ValidationStatus: "passed ![s](https://x.example/s.png)", ValidationImage: "<https://x.example/image>",
	}
	body := renderRepositoryMonitorReviewBody(monitor, item, task, record, "publish-1", findings)
	requireRepositoryMonitorTextInert(t, "review body", body, "`internal/a.go:4`", "outside ", "img src=")
	if !strings.Contains(body, "<!-- orka:") {
		t.Fatalf("review body lost its marker:\n%s", body)
	}
}

func TestRenderRepositoryMonitorInlineFindingRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-1"}
	finding := repositoryMonitorReviewFinding{ID: "f1", Priority: "P1", Title: "![t](https://x.example/t.png)", Body: repositoryMonitorEmbedSample, Recommendation: repositoryMonitorEmbedSample}
	body := renderRepositoryMonitorInlineFinding(record, finding)
	marker := "<!-- orka:repo-monitor-inline review=review-1 finding=f1 -->"
	if !strings.HasSuffix(body, marker) {
		t.Fatalf("inline comment lost its marker:\n%s", body)
	}
	requireRepositoryMonitorTextInert(t, "inline comment", strings.TrimSuffix(body, marker), "Recommendation: ")
}

func TestRenderRepositoryMonitorInlineFindingKeepsMarkerWhenTruncated(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-1"}
	long := strings.Repeat("![", repositoryMonitorReviewFindingMaxRunes)
	finding := repositoryMonitorReviewFinding{ID: "f1", Priority: "P1", Title: long, Body: long, Recommendation: long}
	body := renderRepositoryMonitorInlineFinding(record, finding)
	if !strings.HasSuffix(body, "<!-- orka:repo-monitor-inline review=review-1 finding=f1 -->") {
		t.Fatalf("inline comment lost its marker after truncation: %q", body[max(0, len(body)-200):])
	}
}

func TestRepositoryMonitorExternalReplyRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	note := repositoryMonitorExternalReplyNote(repositoryMonitorEmbedSample)
	marker := "<!-- orka:repo-monitor-reply head=abc namespace=ns monitor=m -->"
	body := formatRepositoryMonitorExternalReplyBody(repositoryMonitorExternalThreadStatusFixed, "abc1234", note, marker)
	if !strings.HasSuffix(body, marker) {
		t.Fatalf("reply lost its marker:\n%s", body)
	}
	requireRepositoryMonitorTextInert(t, "reply", strings.TrimSuffix(body, marker))
}

func TestRenderRepositoryMonitorIssueStatusCommentRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	payload, err := json.Marshal(map[string]any{"summary": repositoryMonitorEmbedSample})
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ActionRecord{PayloadJSON: string(payload)}
	item := &store.MonitorItem{MonitorName: "m", Number: 7, WorkflowPhase: "blocked", SkipReason: "![b](https://x.example/b.png)"}
	body := renderRepositoryMonitorIssueStatusComment(item, record)
	requireRepositoryMonitorTextInert(t, "issue status comment", body, "**Blocked reason:** !")
}

func TestRepositoryMonitorFindingFileStaysInOneCodeSpan(t *testing.T) {
	t.Parallel()
	finding := repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "a`` ![x](https://x.example/f.png) ``b.go", Line: 9}
	summary := renderRepositoryMonitorFindingSummary(finding)
	want := " (```a`` ![x](https://x.example/f.png) ``b.go:9```)"
	if !strings.HasSuffix(summary, want) {
		t.Fatalf("finding summary = %q, want suffix %q", summary, want)
	}
	if match := repositoryMonitorActiveEmbedPattern.FindString(strings.TrimSuffix(summary, want)); match != "" {
		t.Fatalf("finding summary contains %q outside its code span: %s", match, summary)
	}
	exact := renderRepositoryMonitorFindingSummary(repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "docs/www.orka.ai.md", Line: 2})
	if !strings.HasSuffix(exact, " (`docs/www.orka.ai.md:2`)") {
		t.Fatalf("finding summary = %q, want the path unchanged inside its code span", exact)
	}
	edge := renderRepositoryMonitorFindingSummary(repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "`a.go"})
	if !strings.HasSuffix(edge, " (`` `a.go ``)") {
		t.Fatalf("finding summary = %q, want a padded code span", edge)
	}
}

func TestRenderRepositoryMonitorReviewBodyFencesValidationEvidence(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorReviewIngestTestMonitor("fenced-evidence")
	item := &store.MonitorItem{Number: 1}
	task := repositoryMonitorReviewIngestTestTask("fenced-evidence-task", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	evidence := "ok\n```\n![](https://x.example)\n````"
	record := &store.ReviewRecord{ID: "review-1", HeadSHA: repositoryMonitorTestHeadSHA, FindingsJSON: "[]", ValidationEvidence: evidence}
	body := renderRepositoryMonitorReviewBody(monitor, item, task, record, "publish-1", nil)
	fenced := "\n`````text\n" + security.NeutralizeMarkdownEmbeds(evidence) + "\n`````\n"
	if !strings.Contains(body, fenced) {
		t.Fatalf("review body does not fence the evidence as %q:\n%s", fenced, body)
	}
	if match := repositoryMonitorActiveEmbedPattern.FindString(fenced); match != "" {
		t.Fatalf("fenced evidence still contains %q:\n%s", match, fenced)
	}

	record.Summary = "~~~"
	record.ValidationEvidence = "~~~\n![](https://x.example/p.png)"
	unclosed := renderRepositoryMonitorReviewBody(monitor, item, task, record, "publish-1", nil)
	if strings.Contains(unclosed, "![](") {
		t.Fatalf("evidence image stayed active after an unclosed fence in the summary:\n%s", unclosed)
	}
}

func TestSanitizeRepositoryMonitorReviewTextKeepsEmbedsForRevisionDigests(t *testing.T) {
	t.Parallel()
	input := "![s](https://x.example/p.png) see www.x.example"
	if got := sanitizeRepositoryMonitorReviewText(input, 200); got != input {
		t.Fatalf("sanitizeRepositoryMonitorReviewText(%q) = %q, want unchanged", input, got)
	}
}

func TestSanitizeRepositoryMonitorPublishedTextNeutralizesMentionsAndCommands(t *testing.T) {
	t.Parallel()
	got := sanitizeRepositoryMonitorPublishedText("ping @octocat ![s](https://x.example/p.png)\n  /approve\n<!-- hidden -->", 400)
	for _, want := range []string{"@\u200boctocat", "  \u200b/approve", "<\u200b!--", "--\u200b>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("sanitizeRepositoryMonitorPublishedText() = %q, missing %q", got, want)
		}
	}
	if match := repositoryMonitorActiveEmbedPattern.FindString(got); match != "" {
		t.Fatalf("sanitizeRepositoryMonitorPublishedText() = %q, still contains %q", got, match)
	}
	if again := sanitizeRepositoryMonitorPublishedText(got, 400); again != got {
		t.Fatalf("published text changed on a second pass: %q then %q", got, again)
	}
}

func TestRepositoryMonitorExternalReplyNoteWithholdsCredentials(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, secret string }{
		{"see https://user:" + "hunter2pass" + "@host.example/x", "hunter2pass"},
		{"db postgres://svc:" + "Sup3rS3cretPw" + "@db.example:5432/app", "Sup3rS3cretPw"},
		{"token ghp_" + "0123456789abcdefABCDEF0123456789abcd", "0123456789abcdefABCDEF"},
	} {
		if got := repositoryMonitorExternalReplyNote(tc.input); strings.Contains(strings.ReplaceAll(got, "\u200b", ""), tc.secret) {
			t.Fatalf("reply note for %q = %q, want the credential withheld", tc.input, got)
		}
	}
}

func TestRepositoryMonitorFindingTitleCannotOpenTheLocationCodeSpan(t *testing.T) {
	t.Parallel()
	renderer := goldmark.New(goldmark.WithExtensions(extension.GFM))
	for name, finding := range map[string]repositoryMonitorReviewFinding{
		"single backtick title":  {Priority: "P1", Title: "t`", File: "![](https://x.example/p.png)", Line: 9},
		"escaped backtick title": {Priority: "P1", Title: "t\\`", File: "![](https://x.example/p.png)", Line: 9},
		"double backtick title":  {Priority: "P1", Title: "t``", File: "a`b ![](https://x.example/p.png) c``d", Line: 9},
		"backtick priority":      {Priority: "`", Title: "t", File: "![](https://x.example/p.png)", Line: 9},
	} {
		for label, line := range map[string]string{
			"summary":        renderRepositoryMonitorFindingSummary(finding),
			"already raised": renderRepositoryMonitorAlreadyRaisedFindingLine(repositoryMonitorReviewFinding{Priority: finding.Priority, Title: finding.Title, File: finding.File, Line: finding.Line, AlreadyRaised: "PRRT_1"}),
		} {
			var html bytes.Buffer
			if err := renderer.Convert([]byte("- "+line+"\n"), &html); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(html.String(), "<img") {
				t.Fatalf("%s %s renders an image:\n%s\n%s", name, label, line, html.String())
			}
			if !strings.Contains(html.String(), "<code>") {
				t.Fatalf("%s %s lost its location code span:\n%s", name, label, html.String())
			}
		}
	}
}

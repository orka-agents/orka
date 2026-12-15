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

var repositoryMonitorDefaultArtMarkup = regexp.MustCompile(`<a href="` + regexp.QuoteMeta(repositoryMonitorCommentImagesURL) + `"><img alt="[A-Za-z0-9 ]+" height="20" align="absmiddle" src="https://orka-agents\.github\.io/orka/bot/v1/badge-[a-z0-9-]+\.svg"></a>|` +
	`<a href="https://orka-agents\.github\.io/orka/"><picture><source media="\(prefers-color-scheme: dark\)" srcset="https://orka-agents\.github\.io/orka/bot/v1/panel-[a-z-]+-dark\.svg"><img alt="[A-Za-z ]+" width="760" src="https://orka-agents\.github\.io/orka/bot/v1/panel-[a-z-]+-light\.svg"></picture></a>`)

var repositoryMonitorPublishedTextArts = map[string]repositoryMonitorCommentArt{
	"text labels":    {},
	"default images": newRepositoryMonitorCommentArt(RepositoryMonitorDefaultCommentAssetBaseURL),
}

func withoutRepositoryMonitorArtMarkup(rendered string) string {
	return repositoryMonitorDefaultArtMarkup.ReplaceAllString(rendered, "")
}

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
	for name, art := range repositoryMonitorPublishedTextArts {
		body := renderRepositoryMonitorReviewBody(art, monitor, item, task, record, "publish-1", findings)
		requireRepositoryMonitorTextInert(t, name+" review body", withoutRepositoryMonitorArtMarkup(body), "`internal/a.go:4`", "outside ", "img src=")
		if !strings.Contains(body, "<!-- orka:") {
			t.Fatalf("%s review body lost its marker:\n%s", name, body)
		}
	}
}

func TestRenderRepositoryMonitorInlineFindingRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-1"}
	finding := repositoryMonitorReviewFinding{ID: "f1", Priority: "P1", Title: "![t](https://x.example/t.png)", Body: repositoryMonitorEmbedSample, Recommendation: repositoryMonitorEmbedSample}
	marker := "<!-- orka:repo-monitor-inline review=review-1 finding=f1 -->"
	for name, art := range repositoryMonitorPublishedTextArts {
		body := renderRepositoryMonitorInlineFinding(art, record, finding)
		if !strings.HasSuffix(body, marker) {
			t.Fatalf("%s inline comment lost its marker:\n%s", name, body)
		}
		requireRepositoryMonitorTextInert(t, name+" inline comment", withoutRepositoryMonitorArtMarkup(strings.TrimSuffix(body, marker)), "**Suggested fix:**")
	}
}

func TestRenderRepositoryMonitorInlineFindingKeepsMarkerWhenTruncated(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-1"}
	long := strings.Repeat("![", repositoryMonitorReviewFindingMaxRunes)
	finding := repositoryMonitorReviewFinding{ID: "f1", Priority: "P1", Title: long, Body: long, Recommendation: long}
	for name, art := range repositoryMonitorPublishedTextArts {
		body := renderRepositoryMonitorInlineFinding(art, record, finding)
		if !strings.HasSuffix(body, "<!-- orka:repo-monitor-inline review=review-1 finding=f1 -->") {
			t.Fatalf("%s inline comment lost its marker after truncation: %q", name, body[max(0, len(body)-200):])
		}
	}
}

func TestRepositoryMonitorExternalReplyRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	note := repositoryMonitorExternalReplyNote(repositoryMonitorEmbedSample)
	marker := "<!-- orka:repo-monitor-reply head=abc namespace=ns monitor=m -->"
	for name, art := range repositoryMonitorPublishedTextArts {
		body := formatRepositoryMonitorExternalReplyBody(art, repositoryMonitorExternalThreadStatusFixed, "abc1234", note, marker)
		if !strings.HasSuffix(body, marker) {
			t.Fatalf("%s reply lost its marker:\n%s", name, body)
		}
		requireRepositoryMonitorTextInert(t, name+" reply", withoutRepositoryMonitorArtMarkup(strings.TrimSuffix(body, marker)))
	}
}

func TestRenderRepositoryMonitorIssueStatusCommentRendersEmbedsAsText(t *testing.T) {
	t.Parallel()
	payload, err := json.Marshal(map[string]any{"summary": repositoryMonitorEmbedSample})
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ActionRecord{PayloadJSON: string(payload)}
	item := &store.MonitorItem{MonitorName: "m", Number: 7, WorkflowPhase: "blocked", SkipReason: "![b](https://x.example/b.png)"}
	for name, art := range repositoryMonitorPublishedTextArts {
		body := renderRepositoryMonitorIssueStatusComment(art, item, record, "", true)
		requireRepositoryMonitorTextInert(t, name+" issue status comment", withoutRepositoryMonitorArtMarkup(body), "**Blocked:** !")
	}
}

func TestRenderRepositoryMonitorIssuePlanDetailsRenderEmbedsAsText(t *testing.T) {
	t.Parallel()
	payload, err := json.Marshal(map[string]any{
		"summary":            "~~~",
		"steps":              []string{repositoryMonitorEmbedSample},
		"acceptanceCriteria": []string{repositoryMonitorEmbedSample},
		"validationCommands": []string{"go test ./..."},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := &store.ActionRecord{ActionKind: repositoryMonitorIssueActionPlan, PayloadJSON: string(payload)}
	item := &store.MonitorItem{MonitorName: "m", Number: 7, WorkflowPhase: repositoryMonitorIssuePhasePlanReady}
	for name, art := range repositoryMonitorPublishedTextArts {
		body := renderRepositoryMonitorIssueStatusComment(art, item, record, "", true)
		requireRepositoryMonitorTextInert(t, name+" issue plan", withoutRepositoryMonitorArtMarkup(body), "1. Looks fine.", "- Looks fine.", "go test ./...")
	}
}

func TestRepositoryMonitorFindingFileStaysInOneCodeSpan(t *testing.T) {
	t.Parallel()
	finding := repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "a`` ![x](https://x.example/f.png) ``b.go", Line: 9}
	for name, art := range repositoryMonitorPublishedTextArts {
		summary := renderRepositoryMonitorFindingSummary(art, finding, "")
		want := " · ```a`` ![x](https://x.example/f.png) ``b.go:9```"
		if !strings.HasSuffix(summary, want) {
			t.Fatalf("%s finding summary = %q, want suffix %q", name, summary, want)
		}
		if match := repositoryMonitorActiveEmbedPattern.FindString(withoutRepositoryMonitorArtMarkup(strings.TrimSuffix(summary, want))); match != "" {
			t.Fatalf("%s finding summary contains %q outside its code span: %s", name, match, summary)
		}
		exact := renderRepositoryMonitorFindingSummary(art, repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "docs/www.orka.ai.md", Line: 2}, "")
		if !strings.HasSuffix(exact, " · `docs/www.orka.ai.md:2`") {
			t.Fatalf("%s finding summary = %q, want the path unchanged inside its code span", name, exact)
		}
		edge := renderRepositoryMonitorFindingSummary(art, repositoryMonitorReviewFinding{Priority: "P1", Title: "t", File: "`a.go"}, "")
		if !strings.HasSuffix(edge, " · `` `a.go ``") {
			t.Fatalf("%s finding summary = %q, want a padded code span", name, edge)
		}
	}
}

func TestRenderRepositoryMonitorReviewBodyFencesValidationEvidence(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorReviewIngestTestMonitor("fenced-evidence")
	item := &store.MonitorItem{Number: 1}
	task := repositoryMonitorReviewIngestTestTask("fenced-evidence-task", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	evidence := "ok\n```\n![](https://x.example)\n````"
	record := &store.ReviewRecord{ID: "review-1", HeadSHA: repositoryMonitorTestHeadSHA, FindingsJSON: "[]", ValidationEvidence: evidence}
	body := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, item, task, record, "publish-1", nil)
	fenced := "\n`````text\n" + security.NeutralizeMarkdownEmbeds(evidence) + "\n`````\n"
	if !strings.Contains(body, fenced) {
		t.Fatalf("review body does not fence the evidence as %q:\n%s", fenced, body)
	}
	if match := repositoryMonitorActiveEmbedPattern.FindString(fenced); match != "" {
		t.Fatalf("fenced evidence still contains %q:\n%s", match, fenced)
	}

	record.Summary = "~~~"
	record.ValidationEvidence = "~~~\n![](https://x.example/p.png)"
	unclosed := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, item, task, record, "publish-1", nil)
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
		"single backtick title":                         {Priority: "P1", Title: "t`", File: "![](https://x.example/p.png)", Line: 9},
		"escaped backtick title":                        {Priority: "P1", Title: "t\\`", File: "![](https://x.example/p.png)", Line: 9},
		"double backtick title":                         {Priority: "P1", Title: "t``", File: "a`b ![](https://x.example/p.png) c``d", Line: 9},
		"backtick priority":                             {Priority: "`", Title: "t", File: "![](https://x.example/p.png)", Line: 9},
		"backtick priority with a double-backtick path": {Priority: "`", Title: "t", File: "a``b ![](https://x.example/p.png)", Line: 9},
		"blank priority with a double-backtick path":    {Priority: "  ", Title: "t", File: "a``b ![](https://x.example/p.png)", Line: 9},
	} {
		for artName, art := range repositoryMonitorPublishedTextArts {
			for label, line := range map[string]string{
				"summary":        renderRepositoryMonitorFindingSummary(art, finding, ""),
				"already raised": renderRepositoryMonitorAlreadyRaisedFindingLine(art, repositoryMonitorReviewFinding{Priority: finding.Priority, Title: finding.Title, File: finding.File, Line: finding.Line, AlreadyRaised: "PRRT_1"}),
			} {
				var html bytes.Buffer
				if err := renderer.Convert([]byte("- "+line+"\n"), &html); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(html.String(), "<img") {
					t.Fatalf("%s %s %s renders an image:\n%s\n%s", artName, name, label, line, html.String())
				}
				if !strings.Contains(html.String(), "<code>") {
					t.Fatalf("%s %s %s lost its location code span:\n%s", artName, name, label, html.String())
				}
			}
		}
	}
}

package retrieval

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func checkPassages(t *testing.T, docs []Document, passages []Passage) {
	t.Helper()
	if passages == nil || len(passages) > maxPassages {
		t.Fatalf("got %d passages (nil: %t), want a non-nil slice of at most %d",
			len(passages), passages == nil, maxPassages)
	}
	for _, p := range passages {
		if p.Start < 0 || p.End <= p.Start || p.End-p.Start > maxPassageBytes {
			t.Fatalf("invalid passage bounds [%d,%d)", p.Start, p.End)
		}
		if len(strings.Fields(p.Text)) > windowWords {
			t.Fatalf("passage has %d words", len(strings.Fields(p.Text)))
		}
		if !slices.ContainsFunc(docs, func(d Document) bool {
			return d.Path == p.Path && p.End <= len(d.Text) && d.Text[p.Start:p.End] == p.Text &&
				(utf8.ValidString(p.Text) || !utf8.ValidString(d.Text))
		}) {
			t.Fatalf("passage [%d,%d) is not an exact UTF-8 safe excerpt of %q", p.Start, p.End, p.Path)
		}
	}
}

func TestRankSelectsRelevantDocuments(t *testing.T) {
	docs := []Document{
		{Path: "weather.md", Text: "Sunny with a light breeze."},
		{Path: "partial.md", Text: "The gateway listens on a port."},
		{Path: "best.md", Text: "Restart the gateway after rotating the certificate."},
		{Path: "docs/webhook-setup.md", Text: "Follow these steps."},
	}
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{"more matching terms first", "gateway certificate", []string{"best.md", "partial.md"}},
		{"filename only", "webhook", []string{"docs/webhook-setup.md"}},
		{"stop words ignored", "how is the breeze", []string{"weather.md"}},
		{"stop words alone", "what is the", []string{}},
		{"no match", "kangaroo", []string{}},
		{"empty", "", []string{}},
		{"punctuation", "?! ___ \xff", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passages := Rank(tc.query, docs)
			checkPassages(t, docs, passages)
			got := make([]string, 0, len(passages))
			for _, p := range passages {
				got = append(got, p.Path)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRankMatchesIdentifiersAndUnicode(t *testing.T) {
	for _, tc := range []struct{ query, text string }{
		{"agent runtime", "set spec.agentRuntimeRef here"},
		{"max_tokens", "maxTokens: 10"},
		{"HTTPServer", "http_server = true"},
		{"server", "type HTTPServer struct{}"},
		{"ÉCOLE", "une école"},
		{"ΟΔΟΣ", "οδος"},
		{"配置网络", "请在此处配置网络策略。"},
		{"сервер", "Перезапустите СЕРВЕР"},
	} {
		docs := []Document{{Path: "other.md", Text: "unrelated"}, {Path: "match.md", Text: tc.text}}
		passages := Rank(tc.query, docs)
		checkPassages(t, docs, passages)
		if len(passages) != 1 || passages[0].Path != "match.md" {
			t.Errorf("query %q: got %+v", tc.query, passages)
		}
	}
}

func TestRankWindowsOverlap(t *testing.T) {
	words := make([]string, 500)
	for i := range words {
		words[i] = fmt.Sprintf("w%03d", i)
	}
	docs := []Document{{Path: "long.md", Text: strings.Join(words, " ")}}
	passages := Rank("w170", docs)
	checkPassages(t, docs, passages)
	if len(passages) != 2 || passages[0].Start != 0 || passages[0].End != 999 ||
		passages[1].Start != 825 || passages[1].End != 1824 {
		t.Fatalf("unexpected windows: %+v", passages)
	}
}

func TestRankPreservesSourceAndJSONShape(t *testing.T) {
	text := "\r\n\t# Título\r\n\r\n  needle:\tvalue\n\n\n- last  \n"
	docs := []Document{{Path: "a.md", Text: text}}
	passages := Rank("needle", docs)
	checkPassages(t, docs, passages)
	if len(passages) != 1 || passages[0].Text != strings.TrimSpace(text) || passages[0].Start != 3 {
		t.Fatalf("source not preserved: %+v", passages)
	}
	encoded, err := json.Marshal(Passage{Path: "a", Start: 1, End: 2, Text: "b"})
	if err != nil || string(encoded) != `{"path":"a","start":1,"end":2,"text":"b"}` {
		t.Fatalf("got %s, %v", encoded, err)
	}
}

func TestRankBreaksTiesDeterministically(t *testing.T) {
	docs := []Document{{"f", "needle"}, {"c", "needle"}, {"e", "needle"}, {"b", "needle"}, {"d", "needle"}}
	for range 2 {
		passages := Rank("needle", docs)
		checkPassages(t, docs, passages)
		got := make([]string, 0, len(passages))
		for _, p := range passages {
			got = append(got, p.Path)
		}
		if !slices.Equal(got, []string{"b", "c", "d", "e"}) {
			t.Fatalf("got order %q", got)
		}
		slices.Reverse(docs)
	}
}

func TestRankFindsTermsAcrossChunkBoundaries(t *testing.T) {
	for pad := range 2100 {
		docs := []Document{{Path: "min.js", Text: strings.Repeat(".", pad) + "needle" + strings.Repeat(".", 2000)}}
		passages := Rank("needle", docs)
		checkPassages(t, docs, passages)
		if len(passages) == 0 || !strings.Contains(passages[0].Text, "needle") {
			t.Fatalf("term lost at offset %d", pad)
		}
	}
}

func TestRankHandlesPathologicalInput(t *testing.T) {
	const size = 1 << 20
	for name, filler := range map[string]string{
		"minified":       `{"k":1},`,
		"multibyte":      "界",
		"emoji":          "🚀",
		"combining":      "é",
		"invalid":        "\x80",
		"whitespace":     " \n",
		"tiny words":     "a\n",
		"dense matches":  "needle ",
		"case alternate": "aB",
	} {
		t.Run(name, func(t *testing.T) {
			half := strings.Repeat(filler, size/2/len(filler)-8)
			docs := []Document{{Path: "big", Text: half + " needle " + half}}
			passages := Rank("needle", docs)
			checkPassages(t, docs, passages)
			if len(passages) == 0 || !strings.Contains(passages[0].Text, "needle") {
				t.Fatalf("match not found: %d passages", len(passages))
			}
		})
	}
}

func FuzzRank(f *testing.F) {
	f.Add("needle", "a needle\r\nin text")
	f.Add("网络", strings.Repeat("配置网络", 600))
	f.Add("aB_c", strings.Repeat("aB_c\xff", 700))
	f.Fuzz(func(t *testing.T, query, text string) {
		docs := []Document{{Path: "a.md", Text: text}, {Path: "b.md", Text: query}}
		passages := Rank(query, docs)
		checkPassages(t, docs, passages)
		if !slices.Equal(passages, Rank(query, docs)) {
			t.Fatal("ranking is not deterministic")
		}
	})
}

package retrieval

import (
	"cmp"
	"math"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPassages     = 4
	maxPassageBytes = 1600
	windowWords     = 200
	overlapWords    = 35
	chunkBytes      = 512
	bm25K1          = 1.2
	bm25B           = 0.75
)

var stopWords = strings.Fields("a an and are as at be by can do does for from how i in is it of on or that the " +
	"this to was what when where which who why with you")

type Document struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

type Passage struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	Text  string `json:"text"`
}

type span struct{ start, end int }

type hit struct {
	span
	term int
}

type window struct {
	Passage
	counts []int
	length int
	score  float64
}

func Rank(query string, docs []Document) []Passage {
	terms := queryTerms(query)
	windows := make([]window, 0, len(docs))
	for _, doc := range docs {
		windows = append(windows, indexDocument(doc, terms)...)
	}
	scoreWindows(windows, len(terms))
	windows = slices.DeleteFunc(windows, func(w window) bool { return w.score <= 0 })
	slices.SortStableFunc(windows, func(a, b window) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Start, b.Start))
	})
	passages := make([]Passage, 0, maxPassages)
	for _, w := range windows[:min(maxPassages, len(windows))] {
		passages = append(passages, w.Passage)
	}
	return passages
}

func scoreWindows(windows []window, termCount int) {
	total := 0
	for _, w := range windows {
		total += w.length
	}
	count := float64(len(windows))
	for term := range termCount {
		matches := 0.0
		for _, w := range windows {
			if w.counts[term] > 0 {
				matches++
			}
		}
		idf := math.Log(1 + (count-matches+0.5)/(matches+0.5))
		for i := range windows {
			frequency := float64(windows[i].counts[term])
			relativeLength := float64(windows[i].length) * count / float64(total)
			norm := bm25K1 * (1 - bm25B + bm25B*relativeLength)
			windows[i].score += idf * frequency * (bm25K1 + 1) / (frequency + norm)
		}
	}
}

func indexDocument(doc Document, terms map[string]int) []window {
	name := path.Base(doc.Path)
	nameCounts := make([]int, len(terms))
	for _, h := range findHits(name, terms) {
		nameCounts[h.term]++
	}
	hits := findHits(doc.Text, terms)
	spans := coverSplitHits(splitWindows(doc.Text), hits)
	windows := make([]window, 0, len(spans))
	for _, s := range spans {
		for len(hits) > 0 && hits[0].end <= s.start {
			hits = hits[1:]
		}
		counts := slices.Clone(nameCounts)
		for _, h := range hits {
			if h.end > s.end {
				break
			}
			if h.start >= s.start {
				counts[h.term]++
			}
		}
		passage := Passage{Path: doc.Path, Start: s.start, End: s.end, Text: doc.Text[s.start:s.end]}
		windows = append(windows, window{Passage: passage, counts: counts, length: len(name) + len(passage.Text)})
	}
	return windows
}

func coverSplitHits(windows []span, hits []hit) []span {
	original := len(windows)
	next := 0
	for _, h := range hits {
		for next < original && windows[next].end < h.end {
			next++
		}
		covered := next < original && windows[next].start <= h.start
		if covered || h.end-h.start > maxPassageBytes {
			continue
		}
		for len(windows) > original && windows[len(windows)-1].start >= h.start {
			windows = windows[:len(windows)-1]
		}
		windows = append(windows, h.span)
	}
	if len(windows) > original {
		slices.SortFunc(windows, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	}
	return windows
}

func splitWindows(text string) []span {
	var windows []span
	pieces := splitPieces(text)
	for first, last := 0, 0; last < len(pieces); {
		for last < len(pieces) && last-first < windowWords && pieces[last].end-pieces[first].start <= maxPassageBytes {
			last++
		}
		windows = append(windows, span{pieces[first].start, pieces[last-1].end})
		first = last - min(overlapWords, (last-first+2)/4)
		for last < len(pieces) && pieces[last].end-pieces[first].start > maxPassageBytes {
			first++
		}
	}
	return windows
}

func splitPieces(text string) []span {
	var pieces []span
	start := 0
	for i, r := range text {
		space := unicode.IsSpace(r)
		if i > start && (space || i-start >= chunkBytes) {
			pieces = append(pieces, span{start, i})
			start = i
		}
		if space {
			start = i + utf8.RuneLen(r)
		}
	}
	if start < len(text) {
		pieces = append(pieces, span{start, len(text)})
	}
	return pieces
}

func queryTerms(query string) map[string]int {
	terms := map[string]int{}
	scanTokens(query, func(start, end int) {
		term := fold(query[start:end])
		if _, seen := terms[term]; !seen && term != "" && !slices.Contains(stopWords, term) {
			terms[term] = len(terms)
		}
	})
	return terms
}

func findHits(text string, terms map[string]int) []hit {
	var hits []hit
	scanTokens(text, func(start, end int) {
		if term, ok := terms[fold(text[start:end])]; ok {
			hits = append(hits, hit{span{start, end}, term})
		}
	})
	return hits
}

func scanTokens(text string, emit func(start, end int)) {
	word, part, previous := 0, 0, ' '
	flush := func(end int) {
		if part > word {
			emit(part, end)
		}
		if end > word {
			emit(word, end)
		}
	}
	for i, r := range text {
		_, size := utf8.DecodeRuneInString(text[i:])
		next, _ := utf8.DecodeRuneInString(text[i+size:])
		unspaced := isUnspaced(r)
		if unspaced || !isWord(r) {
			flush(i)
			word, part = i+size, i+size
		} else if i > word && (r == '_' || previous == '_' ||
			unicode.IsUpper(r) && (!unicode.IsUpper(previous) || unicode.IsLower(next))) {
			emit(part, i)
			part = i
		}
		if unspaced {
			emit(i, i+size)
			if isUnspaced(previous) {
				emit(i-utf8.RuneLen(previous), i+size)
			}
		}
		previous = r
	}
	flush(len(text))
}

func isUnspaced(r rune) bool {
	return r > unicode.MaxLatin1 && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana,
		unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

func isWord(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func fold(token string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' {
			return -1
		}
		return unicode.ToLower(unicode.ToUpper(r))
	}, token)
}

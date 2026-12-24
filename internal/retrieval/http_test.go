package retrieval

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	handlerTestRevision = "0123456789abcdef0123456789abcdef01234567"
	handlerTestMarker   = "SENTINEL"
	handlerTestQuery    = `{"query":"alpha"}`
	handlerTestSource   = `{"source":"docs/a.md","revision":"` + handlerTestRevision + `"}`
)

func handlerTestDocuments() []Document {
	return []Document{
		{Path: "docs/a.md", Text: "alpha <b>&\nsecond line"},
		{Path: "docs/b.md", Text: "beta gamma"},
	}
}

func newTestReadHandler(tb testing.TB, docs []Document) *readHandler {
	tb.Helper()
	created, err := NewHandler(handlerTestRevision, docs)
	if err != nil {
		tb.Fatalf("NewHandler: %v", err)
	}
	h, ok := created.(*readHandler)
	if !ok {
		tb.Fatalf("handler type = %T", created)
	}
	return h
}

func postRead(h http.Handler, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/read", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder
}

func requireReadResponse(t *testing.T, got *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if got.Code != status || got.Body.String() != body {
		t.Fatalf("response = %d %s, want %d %s", got.Code, got.Body, status, body)
	}
}

func TestHandlerSource(t *testing.T) {
	docs := handlerTestDocuments()
	h := newTestReadHandler(t, docs)
	docs[0] = Document{Path: "docs/changed.md", Text: "changed"}

	got := postRead(h, handlerTestSource)
	requireReadResponse(t, got, http.StatusOK,
		`{"revision":"`+handlerTestRevision+`","source":"docs/a.md","text":"alpha <b>&\nsecond line"}`)
	for name, want := range map[string]string{
		"Content-Type":           "application/json",
		"Content-Length":         strconv.Itoa(got.Body.Len()),
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	} {
		if value := got.Header().Get(name); value != want {
			t.Errorf("%s = %q, want %q", name, value, want)
		}
	}
}

func TestHandlerQueryContract(t *testing.T) {
	h := newTestReadHandler(t, handlerTestDocuments())
	h.rank = func(query string, _ []Document) []Passage {
		if query != "alpha" {
			t.Errorf("query = %q", query)
		}
		return []Passage{
			{Path: "docs/b.md", Start: 1, End: 1, Text: "beta"},
			{Path: "docs/a.md", Start: 1, End: 2, Text: "<b>&"},
			{Path: "docs/b.md", Start: 2, End: 2, Text: "gamma"},
		}
	}
	requireReadResponse(t, postRead(h, handlerTestQuery), http.StatusOK,
		`{"revision":"`+handlerTestRevision+`","passages":[`+
			`{"path":"docs/b.md","start":1,"end":1,"text":"beta"},`+
			`{"path":"docs/a.md","start":1,"end":2,"text":"<b>&"},`+
			`{"path":"docs/b.md","start":2,"end":2,"text":"gamma"}],`+
			`"sources":["docs/b.md","docs/a.md"]}`)

	h.rank = func(string, []Document) []Passage { return nil }
	requireReadResponse(t, postRead(h, handlerTestQuery), http.StatusOK,
		`{"revision":"`+handlerTestRevision+`","passages":[],"sources":[]}`)
}

func TestHandlerQueryUsesRank(t *testing.T) {
	got := postRead(newTestReadHandler(t, handlerTestDocuments()), handlerTestQuery)
	if got.Code != http.StatusOK {
		t.Fatalf("status = %d", got.Code)
	}
	var response queryResponse
	if err := json.Unmarshal(got.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if want := Rank("alpha", handlerTestDocuments()); !slices.Equal(response.Passages, want) {
		t.Fatalf("passages = %+v, want %+v", response.Passages, want)
	}
}

func TestHandlerCitesTermsAcrossPassageBoundaries(t *testing.T) {
	for name, term := range map[string]string{
		"long":              strings.Repeat("z", 800),
		"maximum":           strings.Repeat("z", readMaxQueryBytes),
		"multibyte":         strings.Repeat("é", readMaxQueryBytes/2),
		"nested identifier": "a_" + strings.Repeat("z", 800),
	} {
		t.Run(name, func(t *testing.T) {
			padding := strings.Repeat(".", 800)
			docs := []Document{{Path: "docs/a.md", Text: padding + term + padding}}
			got := postRead(newTestReadHandler(t, docs), `{"query":"`+term+`"}`)
			var response queryResponse
			if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &response) != nil {
				t.Fatalf("invalid search response, status %d", got.Code)
			}
			checkPassages(t, docs, response.Passages)
			if !slices.Equal(response.Sources, []string{docs[0].Path}) ||
				len(response.Passages) != 1 || !strings.Contains(response.Passages[0].Text, term) {
				t.Fatalf("lost %d-byte term, got %d passages and sources %v", len(term), len(response.Passages), response.Sources)
			}
		})
	}
}

func TestHandlerIsolatesCatalogFromRank(t *testing.T) {
	h := newTestReadHandler(t, handlerTestDocuments())
	h.rank = func(_ string, docs []Document) []Passage {
		clear(docs)
		return nil
	}
	postRead(h, handlerTestQuery)
	if !slices.Equal(h.docs, handlerTestDocuments()) {
		t.Fatalf("catalog changed: %+v", h.docs)
	}
}

func TestHandlerRejectsOversizedQueryResponse(t *testing.T) {
	h := newTestReadHandler(t, handlerTestDocuments())
	h.rank = func(string, []Document) []Passage {
		return []Passage{{Path: "docs/a.md", Text: strings.Repeat("x", readMaxResponseBytes)}}
	}
	requireReadResponse(t, postRead(h, handlerTestQuery), http.StatusInternalServerError,
		`{"error":"response_unavailable"}`)
}

func TestHandlerAcceptsBoundaryRequests(t *testing.T) {
	h := newTestReadHandler(t, handlerTestDocuments())
	for name, body := range map[string]string{
		"query bytes":   `{"query":"` + strings.Repeat("q", readMaxQueryBytes) + `"}`,
		"request bytes": handlerTestQuery + strings.Repeat(" ", readMaxRequestBytes-len(handlerTestQuery)),
		"whitespace":    " {\n\"query\" : \"alpha\"\t} ",
		"key order":     `{"revision":"` + handlerTestRevision + `","source":"docs/a.md"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := postRead(h, body); got.Code != http.StatusOK {
				t.Fatalf("response = %d %s", got.Code, got.Body)
			}
		})
	}
}

func TestHandlerRejectsBodies(t *testing.T) {
	const pin = `"revision":"` + handlerTestRevision + `"`
	tests := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"empty", "", http.StatusBadRequest, "invalid_request"},
		{"empty object", `{}`, http.StatusBadRequest, "invalid_request"},
		{"null", `null`, http.StatusBadRequest, "invalid_request"},
		{"array", `["SENTINEL"]`, http.StatusBadRequest, "invalid_request"},
		{"truncated", `{"query":"SENTINEL"`, http.StatusBadRequest, "invalid_request"},
		{"mismatched close", `{"query":"SENTINEL"]`, http.StatusBadRequest, "invalid_request"},
		{"trailing comma", `{"query":"SENTINEL",}`, http.StatusBadRequest, "invalid_request"},
		{"missing colon", `{"query" "SENTINEL"}`, http.StatusBadRequest, "invalid_request"},
		{"trailing object", `{"query":"SENTINEL"}{}`, http.StatusBadRequest, "invalid_request"},
		{"trailing text", `{"query":"alpha"} SENTINEL`, http.StatusBadRequest, "invalid_request"},
		{"trailing brace", `{"query":"SENTINEL"}}`, http.StatusBadRequest, "invalid_request"},
		{"unknown key", `{"query":"alpha","SENTINEL":"x"}`, http.StatusBadRequest, "invalid_request"},
		{"key case", `{"Query":"SENTINEL"}`, http.StatusBadRequest, "invalid_request"},
		{"duplicate query", `{"query":"alpha","query":"SENTINEL"}`, http.StatusBadRequest, "invalid_request"},
		{"escaped duplicate", `{"query":"alpha","\u0071uery":"SENTINEL"}`, http.StatusBadRequest, "invalid_request"},
		{"duplicate revision", `{"source":"docs/a.md",` + pin + `,` + pin + `}`, http.StatusBadRequest, "invalid_request"},
		{"number", `{"query":1}`, http.StatusBadRequest, "invalid_request"},
		{"null query", `{"query":null}`, http.StatusBadRequest, "invalid_request"},
		{"nested query", `{"query":{"query":"SENTINEL"}}`, http.StatusBadRequest, "invalid_request"},
		{"empty query", `{"query":""}`, http.StatusBadRequest, "invalid_request"},
		{"blank query", `{"query":" \t\n\u00a0"}`, http.StatusBadRequest, "invalid_request"},
		{"long query", `{"query":"` + strings.Repeat("q", readMaxQueryBytes+1) + `"}`, http.StatusBadRequest, "invalid_request"},
		{"invalid utf8", "{\"query\":\"SENTINEL\xff\"}", http.StatusBadRequest, "invalid_request"},
		{"query with revision", `{"query":"SENTINEL",` + pin + `}`, http.StatusBadRequest, "invalid_request"},
		{"query with source", `{"query":"SENTINEL","source":"docs/a.md"}`, http.StatusBadRequest, "invalid_request"},
		{"source without revision", `{"source":"docs/a.md"}`, http.StatusBadRequest, "invalid_request"},
		{"revision without source", `{` + pin + `}`, http.StatusBadRequest, "invalid_request"},
		{"oversized", handlerTestQuery + strings.Repeat(" ", readMaxRequestBytes), http.StatusRequestEntityTooLarge, "request_too_large"},
		{"stale revision", `{"source":"docs/a.md","revision":"` + strings.Repeat("0", 40) + `"}`, http.StatusConflict, "stale_revision"},
		{"malformed revision", `{"source":"docs/a.md","revision":"SENTINEL"}`, http.StatusConflict, "stale_revision"},
		{"stale unknown source", `{"source":"SENTINEL","revision":""}`, http.StatusConflict, "stale_revision"},
		{"unknown source", `{"source":"SENTINEL",` + pin + `}`, http.StatusNotFound, "source_not_found"},
		{"traversal", `{"source":"docs/../docs/a.md",` + pin + `}`, http.StatusNotFound, "source_not_found"},
		{"absolute", `{"source":"/docs/a.md",` + pin + `}`, http.StatusNotFound, "source_not_found"},
		{"source case", `{"source":"docs/A.md",` + pin + `}`, http.StatusNotFound, "source_not_found"},
	}
	h := newTestReadHandler(t, handlerTestDocuments())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireReadResponse(t, postRead(h, tt.body), tt.status, `{"error":"`+tt.code+`"}`)
		})
	}
}

func TestHandlerRejectsEnvelope(t *testing.T) {
	jsonType := []string{"application/json"}
	tests := []struct {
		name         string
		method       string
		target       string
		contentTypes []string
		status       int
	}{
		{"get", http.MethodGet, "/read", jsonType, http.StatusMethodNotAllowed},
		{"put", http.MethodPut, "/read", jsonType, http.StatusMethodNotAllowed},
		{"options", http.MethodOptions, "/read", jsonType, http.StatusMethodNotAllowed},
		{"root", http.MethodPost, "/", jsonType, http.StatusNotFound},
		{"other path", http.MethodPost, "/SENTINEL", jsonType, http.StatusNotFound},
		{"trailing slash", http.MethodPost, "/read/", jsonType, http.StatusNotFound},
		{"double slash", http.MethodPost, "//read", jsonType, http.StatusNotFound},
		{"dot segment", http.MethodPost, "/SENTINEL/../read", jsonType, http.StatusNotFound},
		{"encoded path", http.MethodPost, "/%72ead", jsonType, http.StatusNotFound},
		{"query parameter", http.MethodPost, "/read?q=SENTINEL", jsonType, http.StatusBadRequest},
		{"empty query string", http.MethodPost, "/read?", jsonType, http.StatusBadRequest},
		{"missing type", http.MethodPost, "/read", nil, http.StatusUnsupportedMediaType},
		{"text type", http.MethodPost, "/read", []string{"text/SENTINEL"}, http.StatusUnsupportedMediaType},
		{"type suffix", http.MethodPost, "/read", []string{"application/json-SENTINEL"}, http.StatusUnsupportedMediaType},
		{"type parameter", http.MethodPost, "/read", []string{"application/json; charset=utf-8"}, http.StatusUnsupportedMediaType},
		{"repeated type", http.MethodPost, "/read", []string{"application/json", "application/json"}, http.StatusUnsupportedMediaType},
	}
	h := newTestReadHandler(t, handlerTestDocuments())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(tt.method, tt.target, strings.NewReader(handlerTestQuery))
			request.Header["Content-Type"] = tt.contentTypes
			got := httptest.NewRecorder()
			h.ServeHTTP(got, request)
			if got.Code != tt.status {
				t.Fatalf("status = %d, want %d", got.Code, tt.status)
			}
			if disclosed := fmt.Sprint(got.Header(), got.Body); strings.Contains(disclosed, handlerTestMarker) {
				t.Fatalf("response discloses input: %s", disclosed)
			}
			wantAllow := ""
			if tt.status == http.StatusMethodNotAllowed {
				wantAllow = http.MethodPost
			}
			if allow := got.Header().Get("Allow"); allow != wantAllow {
				t.Fatalf("Allow = %q, want %q", allow, wantAllow)
			}
		})
	}
}

func TestNewHandlerValidation(t *testing.T) {
	tooMany := make([]Document, catalogMaxDocuments+1)
	for i := range tooMany {
		tooMany[i].Path = fmt.Sprintf("%d.md", i)
	}
	type invalidCatalog struct {
		name     string
		revision string
		docs     []Document
		want     error
	}
	tests := []invalidCatalog{
		{"empty revision", "", nil, errCatalogRevision},
		{"short revision", handlerTestRevision[1:], nil, errCatalogRevision},
		{"long revision", handlerTestRevision + "0", nil, errCatalogRevision},
		{"uppercase revision", strings.ToUpper(handlerTestRevision), nil, errCatalogRevision},
		{"non-hex revision", strings.Repeat("a", 20) + "g" + strings.Repeat("a", 19), nil, errCatalogRevision},
		{"too many documents", handlerTestRevision, tooMany, errCatalogCount},
		{"duplicate path", handlerTestRevision, []Document{{Path: "a"}, {Path: "a"}}, errCatalogDuplicate},
		{"oversized text", handlerTestRevision, []Document{{Path: "a", Text: strings.Repeat("x", catalogMaxDocumentBytes+1)}}, errCatalogText},
		{"invalid utf8", handlerTestRevision, []Document{{Path: "a", Text: "\xff"}}, errCatalogText},
		{"oversized encoding", handlerTestRevision, []Document{{Path: "a", Text: strings.Repeat("\x01", catalogMaxDocumentBytes)}}, errReadResponseSize},
	}
	paths := []string{
		"", ".", "..", "/a", "a/", "a//b", "./a", "a/./b", "../a", "a/../b", "a/..",
		`a\b`, "C:/a", "a b", "a\x00b", "a\nb", "a%2fb", "é.md", strings.Repeat("a", catalogMaxPathBytes+1),
	}
	tests = slices.Grow(tests, len(paths))
	for _, name := range paths {
		tests = append(tests, invalidCatalog{fmt.Sprintf("path %q", name), handlerTestRevision, []Document{{Path: name}}, errCatalogPath})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := NewHandler(tt.revision, tt.docs)
			if h != nil || !errors.Is(err, tt.want) {
				t.Fatalf("NewHandler = %v, %v; want %v", h, err, tt.want)
			}
		})
	}
}

func TestHandlerServesLargestCatalog(t *testing.T) {
	docs := make([]Document, catalogMaxDocuments)
	for i := range docs {
		docs[i] = Document{
			Path: fmt.Sprintf("%0*d", catalogMaxPathBytes, i),
			Text: strings.Repeat(`"`, catalogMaxDocumentBytes),
		}
	}
	h := newTestReadHandler(t, docs)
	for _, doc := range docs {
		got := postRead(h, `{"source":"`+doc.Path+`","revision":"`+handlerTestRevision+`"}`)
		if got.Code != http.StatusOK || got.Body.Len() > readMaxResponseBytes {
			t.Fatalf("status = %d, bytes = %d", got.Code, got.Body.Len())
		}
		var response sourceResponse
		if err := json.Unmarshal(got.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response != (sourceResponse{Revision: handlerTestRevision, Source: doc.Path, Text: doc.Text}) {
			t.Fatal("source response does not round-trip")
		}
	}
}

func TestHandlerConcurrentRequests(t *testing.T) {
	h := newTestReadHandler(t, handlerTestDocuments())
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 50 {
				for _, body := range []string{handlerTestQuery, handlerTestSource} {
					if got := postRead(h, body); got.Code != http.StatusOK {
						t.Errorf("status = %d", got.Code)
					}
				}
			}
		})
	}
	group.Wait()
}

func BenchmarkHandler(b *testing.B) {
	docs := make([]Document, catalogMaxDocuments)
	for i := range docs {
		docs[i] = Document{
			Path: fmt.Sprintf("docs/%02d.md", i),
			Text: strings.Repeat("alpha beta gamma delta\n", 2000),
		}
	}
	docs[0].Path = "docs/a.md"
	h := newTestReadHandler(b, docs)
	for _, bm := range []struct {
		name   string
		body   string
		status int
	}{
		{"source", handlerTestSource, http.StatusOK},
		{"query", handlerTestQuery, http.StatusOK},
		{"reject", `{"query":"alpha","query":"beta"}`, http.StatusBadRequest},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := postRead(h, bm.body); got.Code != bm.status {
					b.Fatalf("status = %d, want %d", got.Code, bm.status)
				}
			}
		})
	}
}

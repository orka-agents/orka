package retrieval

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const pageTestTarget = "/pages/retry.md"

func pageTestDocuments() []Document {
	return []Document{
		{Path: "retry.md", Text: "retry <b>&\nsecond line"},
		{Path: "docs/retry.md", Text: "nested"},
		{Path: "Upper.md", Text: "upper"},
		{Path: "under_score.md", Text: "underscore"},
		{Path: "1retry.md", Text: "digit"},
		{Path: "-retry.md", Text: "hyphen"},
		{Path: "retry.txt", Text: "text"},
		{Path: "retry.v2.md", Text: "dotted"},
		{Path: strings.Repeat("a", 48) + ".md", Text: "longest"},
		{Path: strings.Repeat("a", 49) + ".md", Text: "too long"},
		{Path: "a.md", Text: "shortest"},
		{Path: "retry-2-b.md", Text: "mixed"},
	}
}

func requestPage(h http.Handler, method, target, body string, contentTypes ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Header["Content-Type"] = contentTypes
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder
}

func postPage(h http.Handler, target, body string) *httptest.ResponseRecorder {
	return requestPage(h, http.MethodPost, target, body, readContentType)
}

func TestPageMatchesFullRead(t *testing.T) {
	h := newTestReadHandler(t, pageTestDocuments())
	requireReadResponse(t, postPage(h, pageTestTarget, "{}"), http.StatusOK,
		`{"revision":"`+handlerTestRevision+`","source":"retry.md","text":"retry <b>&\nsecond line"}`)

	for _, source := range []string{"retry.md", "a.md", "retry-2-b.md", strings.Repeat("a", 48) + ".md"} {
		t.Run(source, func(t *testing.T) {
			want := postRead(h, `{"source":"`+source+`","revision":"`+handlerTestRevision+`"}`)
			if want.Code != http.StatusOK {
				t.Fatalf("full read = %d %s", want.Code, want.Body)
			}
			got := postPage(h, "/pages/"+source, "{}")
			requireReadResponse(t, got, want.Code, want.Body.String())
			if !reflect.DeepEqual(got.Header(), want.Header()) {
				t.Fatalf("headers = %v, want %v", got.Header(), want.Header())
			}
		})
	}
}

func TestPageServesConfiguredRevision(t *testing.T) {
	revision := strings.Repeat("a", catalogRevisionBytes)
	h, err := NewHandler(revision, []Document{{Path: "retry.md", Text: "updated"}})
	if err != nil {
		t.Fatal(err)
	}
	requireReadResponse(t, postPage(h, pageTestTarget, "{}"), http.StatusOK,
		`{"revision":"`+revision+`","source":"retry.md","text":"updated"}`)
}

func TestPageRejectsPaths(t *testing.T) {
	h := newTestReadHandler(t, pageTestDocuments())
	for _, target := range []string{
		"/pages",
		"/pages/",
		"/pages/.md",
		"/pages/retry",
		"/pages/retry.txt",
		"/pages/retry.MD",
		"/pages/retry.v2.md",
		"/pages/Upper.md",
		"/pages/under_score.md",
		"/pages/1retry.md",
		"/pages/-retry.md",
		"/pages/" + strings.Repeat("a", 49) + ".md",
		"/pages/docs/retry.md",
		"/pages/docs%2Fretry.md",
		"/pages/%72etry.md",
		"/pages/retry%2Emd",
		"/pages/retry%2emd",
		"/pages/retry.md%0A",
		"/pages/retry.md%00",
		"/pages/retry.md/",
		"/pages//retry.md",
		"//pages/retry.md",
		"/pages/./retry.md",
		"/pages/../retry.md",
		"/pages/../pages/retry.md",
		"/%70ages/retry.md",
		"/Pages/retry.md",
		"/read/retry.md",
		"/retry.md",
	} {
		t.Run(target, func(t *testing.T) {
			requireReadResponse(t, postPage(h, target, "{}"), http.StatusNotFound, `{"error":"not_found"}`)
		})
	}
	requireReadResponse(t, postPage(h, "/pages/missing.md", "{}"), http.StatusNotFound,
		`{"error":"source_not_found"}`)
}

func TestPageRejectsBodies(t *testing.T) {
	h := newTestReadHandler(t, pageTestDocuments())
	for _, body := range []string{
		"",
		" {}",
		"{} ",
		"{}\n",
		"{ }",
		"{}{}",
		"null",
		"[]",
		`"{}"`,
		`{"SENTINEL":"x"}`,
		handlerTestQuery,
		`{"source":"retry.md","revision":"` + handlerTestRevision + `"}`,
		"{}" + strings.Repeat(" ", readMaxRequestBytes-2),
	} {
		t.Run(fmt.Sprintf("%.24q", body), func(t *testing.T) {
			requireReadResponse(t, postPage(h, pageTestTarget, body), http.StatusBadRequest,
				`{"error":"invalid_request"}`)
		})
	}
	requireReadResponse(t, postPage(h, pageTestTarget, "{}"+strings.Repeat(" ", readMaxRequestBytes)),
		http.StatusRequestEntityTooLarge, `{"error":"request_too_large"}`)
}

func TestPageRejectsEnvelope(t *testing.T) {
	jsonType := []string{readContentType}
	h := newTestReadHandler(t, pageTestDocuments())
	for _, tt := range []struct {
		name         string
		method       string
		target       string
		contentTypes []string
		status       int
		code         string
	}{
		{"get", http.MethodGet, pageTestTarget, jsonType, http.StatusMethodNotAllowed, "method_not_allowed"},
		{"put", http.MethodPut, pageTestTarget, jsonType, http.StatusMethodNotAllowed, "method_not_allowed"},
		{"query parameter", http.MethodPost, pageTestTarget + "?q=SENTINEL", jsonType, http.StatusBadRequest, "query_parameters_not_allowed"},
		{"empty query string", http.MethodPost, pageTestTarget + "?", jsonType, http.StatusBadRequest, "query_parameters_not_allowed"},
		{"missing type", http.MethodPost, pageTestTarget, nil, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"text type", http.MethodPost, pageTestTarget, []string{"text/plain"}, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"type parameter", http.MethodPost, pageTestTarget, []string{"application/json; charset=utf-8"}, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"repeated type", http.MethodPost, pageTestTarget, []string{readContentType, readContentType}, http.StatusUnsupportedMediaType, "unsupported_media_type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := requestPage(h, tt.method, tt.target, "{}", tt.contentTypes...)
			requireReadResponse(t, got, tt.status, `{"error":"`+tt.code+`"}`)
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

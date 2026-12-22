package retrieval

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	readEndpoint    = "/read"
	readContentType = "application/json"
	pageRequestBody = "{}"

	catalogMaxDocuments     = 16
	catalogMaxBytes         = 1 << 20
	catalogMaxDocumentBytes = 60 << 10
	catalogMaxPathBytes     = 160
	catalogRevisionBytes    = 40

	readMaxRequestBytes  = 4096
	readMaxQueryBytes    = 1024
	readMaxResponseBytes = 128 << 10

	catalogRevisionAlphabet = "0123456789abcdef"
	catalogPathAlphabet     = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-/"
)

const _ uint = catalogMaxBytes - catalogMaxDocuments*(catalogMaxDocumentBytes+catalogMaxPathBytes)

var pagePathPattern = regexp.MustCompile(`^/pages/([a-z][a-z0-9-]{0,47}\.md)$`)

var (
	errCatalogRevision  = errors.New("retrieval: revision must be 40 lowercase hex characters")
	errCatalogCount     = errors.New("retrieval: too many documents")
	errCatalogPath      = errors.New("retrieval: invalid document path")
	errCatalogDuplicate = errors.New("retrieval: duplicate document path")
	errCatalogText      = errors.New("retrieval: document text is too large or not valid UTF-8")
	errReadResponseSize = errors.New("retrieval: response exceeds size limit")
)

type readHandler struct {
	revision string
	docs     []Document
	sources  map[string][]byte
	rank     func(string, []Document) []Passage
}

type readRequest struct {
	query    *string
	source   *string
	revision *string
}

type queryResponse struct {
	Revision string    `json:"revision"`
	Passages []Passage `json:"passages"`
	Sources  []string  `json:"sources"`
}

type sourceResponse struct {
	Revision string `json:"revision"`
	Source   string `json:"source"`
	Text     string `json:"text"`
}

func NewHandler(revision string, docs []Document) (http.Handler, error) {
	if len(revision) != catalogRevisionBytes || strings.Trim(revision, catalogRevisionAlphabet) != "" {
		return nil, errCatalogRevision
	}
	if len(docs) > catalogMaxDocuments {
		return nil, errCatalogCount
	}
	h := &readHandler{
		revision: revision,
		docs:     slices.Clone(docs),
		sources:  make(map[string][]byte, len(docs)),
		rank:     Rank,
	}
	for _, doc := range h.docs {
		if !validCatalogPath(doc.Path) {
			return nil, errCatalogPath
		}
		if _, exists := h.sources[doc.Path]; exists {
			return nil, errCatalogDuplicate
		}
		if len(doc.Text) > catalogMaxDocumentBytes || !utf8.ValidString(doc.Text) {
			return nil, errCatalogText
		}
		body, err := encodeReadResponse(sourceResponse{Revision: revision, Source: doc.Path, Text: doc.Text})
		if err != nil {
			return nil, err
		}
		h.sources[doc.Path] = body
	}
	return h, nil
}

func (h *readHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, body := h.respond(w, r)
	header := w.Header()
	header.Set("Content-Type", readContentType)
	header.Set("Content-Length", strconv.Itoa(len(body)))
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusMethodNotAllowed {
		header.Set("Allow", http.MethodPost)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (h *readHandler) respond(w http.ResponseWriter, r *http.Request) (int, []byte) {
	path := r.URL.EscapedPath()
	page, isPage := pageSource(path)
	if path != readEndpoint && !isPage {
		return readFailure(http.StatusNotFound, "not_found")
	}
	if r.Method != http.MethodPost {
		return readFailure(http.StatusMethodNotAllowed, "method_not_allowed")
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		return readFailure(http.StatusBadRequest, "query_parameters_not_allowed")
	}
	contentTypes := r.Header.Values("Content-Type")
	if len(contentTypes) != 1 || !strings.EqualFold(contentTypes[0], readContentType) {
		return readFailure(http.StatusUnsupportedMediaType, "unsupported_media_type")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, readMaxRequestBytes))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return readFailure(http.StatusRequestEntityTooLarge, "request_too_large")
		}
		return readFailure(http.StatusBadRequest, "invalid_request")
	}
	if isPage {
		if string(body) != pageRequestBody {
			return readFailure(http.StatusBadRequest, "invalid_request")
		}
		return h.respondSource(page, h.revision)
	}
	request, ok := decodeReadRequest(body)
	if !ok {
		return readFailure(http.StatusBadRequest, "invalid_request")
	}
	if request.query != nil {
		return h.respondQuery(*request.query)
	}
	return h.respondSource(*request.source, *request.revision)
}

func (h *readHandler) respondQuery(query string) (int, []byte) {
	passages := h.rank(query, slices.Clone(h.docs))
	if passages == nil {
		passages = []Passage{}
	}
	sources := make([]string, 0, min(len(passages), len(h.docs)))
	for _, passage := range passages {
		if !slices.Contains(sources, passage.Path) {
			sources = append(sources, passage.Path)
		}
	}
	body, err := encodeReadResponse(queryResponse{Revision: h.revision, Passages: passages, Sources: sources})
	if err != nil {
		return readFailure(http.StatusInternalServerError, "response_unavailable")
	}
	return http.StatusOK, body
}

func (h *readHandler) respondSource(source, revision string) (int, []byte) {
	if revision != h.revision {
		return readFailure(http.StatusConflict, "stale_revision")
	}
	body, ok := h.sources[source]
	if !ok {
		return readFailure(http.StatusNotFound, "source_not_found")
	}
	return http.StatusOK, body
}

func pageSource(path string) (string, bool) {
	match := pagePathPattern.FindStringSubmatch(path)
	if match == nil {
		return "", false
	}
	return match[1], true
}

func decodeReadRequest(body []byte) (readRequest, bool) {
	var request readRequest
	if !utf8.Valid(body) {
		return request, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return request, false
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return request, false
		}
		var field **string
		switch key {
		case "query":
			field = &request.query
		case "source":
			field = &request.source
		case "revision":
			field = &request.revision
		default:
			return request, false
		}
		token, err := decoder.Token()
		value, isString := token.(string)
		if err != nil || !isString || *field != nil {
			return request, false
		}
		*field = &value
	}
	if _, err := decoder.Token(); err != nil {
		return request, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return request, false
	}
	return request, request.valid()
}

func (r readRequest) valid() bool {
	if r.query != nil {
		return r.source == nil && r.revision == nil &&
			len(*r.query) <= readMaxQueryBytes && strings.TrimSpace(*r.query) != ""
	}
	return r.source != nil && r.revision != nil
}

func validCatalogPath(name string) bool {
	return len(name) <= catalogMaxPathBytes && name != "." && fs.ValidPath(name) &&
		strings.Trim(name, catalogPathAlphabet) == ""
}

func encodeReadResponse(response any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(response); err != nil {
		return nil, err
	}
	body := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	if len(body) > readMaxResponseBytes {
		return nil, errReadResponseSize
	}
	return body, nil
}

func readFailure(status int, code string) (int, []byte) {
	return status, []byte(`{"error":"` + code + `"}`)
}

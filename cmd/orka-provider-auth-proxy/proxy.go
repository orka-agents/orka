/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/providerproxy"
)

const (
	healthPath                   = "/healthz"
	readinessPath                = "/readyz"
	defaultMaxRequestBytes       = 32 << 20
	defaultMaxResponseBytes      = 64 << 20
	defaultResponseHeaderTimeout = 2 * time.Minute
	defaultReadHeaderTimeout     = 5 * time.Second
	defaultIdleTimeout           = 30 * time.Second
	defaultMaxConcurrentRequests = 32
	codexRejectionDetailTimeout  = 250 * time.Millisecond
	codexRejectionWriteGrace     = time.Second
	authorizationHeader          = "Authorization"
)

var errRequestBodyTooLarge = errors.New("provider request body exceeds limit")
var errCodexRetryPrecondition = errors.New("the Codex retry route is no longer qualified")

type proxyConfig struct {
	UpstreamBaseURL       string
	Codex429RetryBaseURL  string
	Codex429RetryModel    string
	MaxRequestBytes       int64
	MaxResponseBytes      int64
	ResponseHeaderTimeout time.Duration
	MaxConcurrentRequests int
	UpstreamEntra         upstreamEntraConfig
	UpstreamRetry         bool
	UpstreamRetryBuffer   int64
}

type providerAuthProxy struct {
	upstreamBase     *url.URL
	codex429RouteID  string
	codex429Target   string
	codex429Model    string
	tokens           *bearerTokenStore
	maxRequestBytes  int64
	maxResponseBytes int64
	client           *http.Client
	requestSlots     chan struct{}
	failureLog       *log.Logger
	upstreamEntra    *upstreamEntra
	upstreamRetry    *upstreamRetry
}

func newProviderAuthProxyWithTokenStore(cfg proxyConfig, tokens *bearerTokenStore) (*providerAuthProxy, error) {
	normalized, upstream, err := normalizeProxyConfig(cfg)
	if err != nil {
		return nil, err
	}
	if tokens == nil {
		return nil, fmt.Errorf("provider auth token store is required")
	}
	var entra *upstreamEntra
	if cfg.UpstreamEntra.enabled() {
		if entra, err = newUpstreamEntra(cfg.UpstreamEntra, upstream); err != nil {
			return nil, err
		}
	}
	routeID, err := providerproxy.Codex429EgressID(upstream, normalized.Codex429RetryBaseURL, normalized.Codex429RetryModel)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      false,
		DisableKeepAlives:      false,
		MaxIdleConns:           normalized.MaxConcurrentRequests,
		MaxIdleConnsPerHost:    normalized.MaxConcurrentRequests,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  normalized.ResponseHeaderTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
	}
	return &providerAuthProxy{
		upstreamBase:     upstream,
		codex429RouteID:  routeID,
		codex429Target:   normalized.Codex429RetryBaseURL + "/v1/responses",
		codex429Model:    normalized.Codex429RetryModel,
		tokens:           tokens,
		maxRequestBytes:  normalized.MaxRequestBytes,
		maxResponseBytes: normalized.MaxResponseBytes,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		requestSlots:  make(chan struct{}, normalized.MaxConcurrentRequests),
		failureLog:    log.Default(),
		upstreamEntra: entra,
		upstreamRetry: newUpstreamRetry(normalized.UpstreamRetry, normalized.UpstreamRetryBuffer),
	}, nil
}

func normalizeProxyConfig(cfg proxyConfig) (proxyConfig, *url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(cfg.UpstreamBaseURL))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return proxyConfig{}, nil, fmt.Errorf("provider upstream base URL is invalid")
	}
	if strings.HasPrefix(parsed.Host, "[") && net.ParseIP(parsed.Hostname()) == nil {
		return proxyConfig{}, nil, fmt.Errorf("provider upstream base URL is invalid")
	}
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	if providerproxy.HasUnsafePathSegment(parsed.Path) {
		return proxyConfig{}, nil, fmt.Errorf("provider upstream base URL is invalid")
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = defaultMaxRequestBytes
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = defaultMaxResponseBytes
	}
	if cfg.ResponseHeaderTimeout <= 0 {
		cfg.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	}
	if cfg.MaxConcurrentRequests <= 0 {
		cfg.MaxConcurrentRequests = defaultMaxConcurrentRequests
	}
	cfg.UpstreamBaseURL = parsed.String()
	return cfg, parsed, nil
}

func validateBearerToken(token []byte) error {
	if len(token) < 32 || len(token) > maxBearerTokenBytes {
		return fmt.Errorf("provider auth bearer token is invalid")
	}
	for _, value := range token {
		if value <= ' ' || value == 0x7f {
			return fmt.Errorf("provider auth bearer token is invalid")
		}
	}
	return nil
}

func (p *providerAuthProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == healthPath {
		serveHealth(w, r)
		return
	}
	if r.URL.Path == readinessPath {
		if !p.tokens.isReady() {
			providerproxy.WriteError(w, http.StatusServiceUnavailable, "provider proxy authentication is unavailable")
			return
		}
		serveHealth(w, r)
		return
	}
	if !p.authorized(r.Header) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="orka-provider-auth-proxy"`)
		providerproxy.WriteError(w, http.StatusUnauthorized, "provider proxy authentication required")
		return
	}
	if !providerproxy.TryAcquireSlot(p.requestSlots) {
		providerproxy.WriteError(w, http.StatusTooManyRequests, "provider proxy request capacity is exhausted")
		return
	}
	defer providerproxy.ReleaseSlot(p.requestSlots)
	if status, message := p.refusedRequest(r); status != 0 {
		providerproxy.WriteError(w, status, message)
		return
	}

	target := providerproxy.Target(p.upstreamBase, r.URL.Path, r.URL.RawQuery)
	body, challenge, retryBody, err := p.requestBody(r, target)
	if err != nil {
		switch {
		case errors.Is(err, errRequestBodyTooLarge):
			providerproxy.WriteError(w, http.StatusRequestEntityTooLarge, errRequestBodyTooLarge.Error())
		case errors.Is(err, errCodexRetryPrecondition):
			providerproxy.WriteError(w, http.StatusPreconditionFailed, errCodexRetryPrecondition.Error())
		default:
			providerproxy.WriteError(w, http.StatusBadRequest, "provider request body could not be read")
		}
		return
	}
	defer retryBody.release()
	ctx := r.Context()
	var cancel context.CancelFunc
	if challenge != "" {
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
	}
	contentLength := r.ContentLength
	if retryBody != nil {
		body, contentLength = retryBody.reader(), int64(len(retryBody.data))
	}
	upstreamRequest, err := http.NewRequestWithContext(ctx, r.Method, target.String(), body)
	if err != nil {
		_ = body.Close()
		p.logUpstreamFailure(r, "request could not be prepared", upstreamErrorCause(err))
		providerproxy.WriteError(w, http.StatusBadGateway, "provider request could not be prepared")
		return
	}
	upstreamRequest.ContentLength = contentLength
	providerproxy.CopyRequestHeaders(upstreamRequest.Header, r.Header)
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	if p.upstreamEntra != nil {
		if err := p.upstreamEntra.authenticate(ctx, upstreamRequest); err != nil {
			_ = body.Close()
			log.Printf("provider upstream authentication failed: %v", err)
			providerproxy.WriteError(w, http.StatusServiceUnavailable, "provider upstream authentication is unavailable")
			return
		}
	}

	response, err := p.sendWithRetry(upstreamRequest, retryBody)
	retryBody.release()
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			providerproxy.WriteError(w, http.StatusRequestEntityTooLarge, "provider request body exceeds limit")
			return
		}
		p.logUpstreamFailure(r, "request failed", upstreamErrorCause(err))
		providerproxy.WriteError(w, http.StatusBadGateway, "provider upstream request failed")
		return
	}
	defer response.Body.Close() //nolint:errcheck
	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		p.logUpstreamFailure(r, "redirect refused", fmt.Sprintf("HTTP %d", response.StatusCode))
		providerproxy.WriteError(w, http.StatusBadGateway, "provider upstream redirects are forbidden")
		return
	}
	if providerproxy.HasDisallowedContentEncoding(response.Header) {
		p.logUpstreamFailure(r, "compressed response refused", fmt.Sprintf("Content-Encoding %q", loggableContentEncodings(response.Header.Values("Content-Encoding"))))
		providerproxy.WriteError(w, http.StatusBadGateway, "compressed provider responses are forbidden")
		return
	}
	if response.ContentLength > p.maxResponseBytes {
		p.logUpstreamFailure(r, "response refused as too large", fmt.Sprintf("declared %d bytes, limit %d", response.ContentLength, p.maxResponseBytes))
		providerproxy.WriteError(w, http.StatusBadGateway, "provider upstream response exceeds limit")
		return
	}
	providerproxy.CopyResponseHeaders(w.Header(), response.Header)
	confirmedRejection := challenge != "" && response.StatusCode == http.StatusTooManyRequests
	if confirmedRejection {
		deadline := time.Now().Add(codexRejectionDetailTimeout + codexRejectionWriteGrace)
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
		timer := time.AfterFunc(codexRejectionDetailTimeout, cancel)
		defer timer.Stop()
		w.Header().Del("Content-Length")
		w.Header().Set(providerproxy.Codex429RouteHeader, challenge)
	}
	w.WriteHeader(response.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	if confirmedRejection {
		limit := min(providerproxy.Codex429RejectionDetailBytes, p.maxResponseBytes)
		_ = providerproxy.StreamBoundedResponse(w, io.LimitReader(response.Body, limit), limit, flusher)
		return
	}
	if err := providerproxy.StreamBoundedResponse(w, response.Body, p.maxResponseBytes, flusher); err != nil {
		if r.Context().Err() == nil {
			p.logUpstreamFailure(r, "response stream aborted", upstreamErrorCause(err))
		}
		panic(http.ErrAbortHandler)
	}
}

func (p *providerAuthProxy) logUpstreamFailure(r *http.Request, failure string, cause any) {
	p.failureLog.Printf("provider upstream %s: %s %s: %v", failure, loggableRequestMethod(r.Method), loggableRequestPath(r.URL.Path), cause)
}

var knownRequestMethods = map[string]bool{
	http.MethodDelete: true, http.MethodGet: true, http.MethodHead: true, http.MethodOptions: true,
	http.MethodPatch: true, http.MethodPost: true, http.MethodPut: true,
}

func loggableRequestMethod(method string) string {
	if knownRequestMethods[method] {
		return method
	}
	return "(unlisted method)"
}

var knownProviderRequestPaths = map[string]bool{
	"/chat/completions": true, "/models": true, "/responses": true, "/responses/compact": true,
	"/v1/chat/completions": true, "/v1/messages": true, "/v1/messages/count_tokens": true, "/v1/models": true,
	"/v1/responses": true, "/v1/responses/compact": true,
}

func loggableRequestPath(path string) string {
	if knownProviderRequestPaths[path] {
		return strconv.Quote(path)
	}
	return "(unlisted path)"
}

const withheldUpstreamErrorCause = "unrecognized error (details withheld)"

func upstreamErrorCause(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	var opErr *net.OpError
	var netErr net.Error
	switch {
	case errors.Is(err, providerproxy.ErrResponseTooLarge):
		return providerproxy.ErrResponseTooLarge.Error()
	case errors.Is(err, providerproxy.ErrDestinationWrite):
		return providerproxy.ErrDestinationWrite.Error()
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.As(err, &dnsErr):
		return dnsErr.Error()
	case errors.As(err, &certErr):
		return "TLS certificate verification failed: " + certificateFailureReason(certErr)
	case errors.As(err, &recordErr):
		return recordErr.Error()
	case errors.As(err, &opErr):
		return opErr.Error()
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "connection closed before a complete response"
	default:
		return withheldUpstreamErrorCause
	}
}

func certificateFailureReason(err error) string {
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &unknownAuthority):
		return "unknown authority"
	case errors.As(err, &hostname):
		return "certificate not valid for the upstream host"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "certificate expired or not yet valid"
	default:
		return "certificate rejected"
	}
}

var knownContentEncodings = map[string]bool{
	"br": true, "compress": true, "deflate": true, "gzip": true, "identity": true, "x-compress": true, "x-gzip": true, "zstd": true,
}

func loggableContentEncodings(values []string) []string {
	var names []string
	seen := make(map[string]bool, len(knownContentEncodings)+1)
	for _, value := range values {
		for token := range strings.SplitSeq(value, ",") {
			name := strings.ToLower(strings.TrimSpace(token))
			if !knownContentEncodings[name] {
				name = "unrecognized"
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

func (p *providerAuthProxy) refusedRequest(r *http.Request) (int, string) {
	switch {
	case r.Method == http.MethodConnect || r.Method == http.MethodTrace:
		return http.StatusMethodNotAllowed, "provider request method is not allowed"
	case providerproxy.HasUnsafePathSegment(r.URL.Path):
		return http.StatusBadRequest, "provider request path is invalid"
	case p.upstreamEntra != nil && !entraPermitsOperation(r.Method, r.URL.Path):
		return http.StatusForbidden, "provider request path or method is not allowed"
	case providerproxy.HasDisallowedContentEncoding(r.Header):
		return http.StatusUnsupportedMediaType, "compressed provider requests are forbidden"
	case r.ContentLength > p.maxRequestBytes:
		return http.StatusRequestEntityTooLarge, "provider request body exceeds limit"
	}
	return 0, ""
}

func (p *providerAuthProxy) requestBody(r *http.Request, target *url.URL) (io.ReadCloser, string, *retryableBody, error) {
	var body io.ReadCloser = &boundedReadCloser{ReadCloser: r.Body, remaining: p.maxRequestBytes}
	var challenge string
	if r.Method == http.MethodPost && !r.URL.ForceQuery && target.String() == p.codex429Target && r.URL.RawPath == "" && providerproxy.DirectCodexHeaders(r.Header) {
		challenge = providerproxy.Codex429Challenge(r.Header, p.codex429RouteID)
	}
	if challenge != "" {
		data, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			return nil, "", nil, err
		}
		if !providerproxy.DirectCodexBody(data, p.codex429Model) {
			challenge = ""
		}
		body = io.NopCloser(bytes.NewReader(data))
	}
	if retry := r.Header.Values(providerproxy.Codex429RetryHeader); len(retry) > 0 && (len(retry) != 1 || retry[0] != "1" || challenge == "") {
		return nil, "", nil, errCodexRetryPrecondition
	}
	if challenge != "" {
		return body, challenge, nil, nil
	}
	body, retryBody, err := p.upstreamRetry.buffer(r, body)
	if err != nil {
		return nil, "", nil, err
	}
	return body, "", retryBody, nil
}

func (p *providerAuthProxy) authorized(h http.Header) bool {
	auth := h.Values(authorizationHeader)
	if retry := h.Values(providerproxy.Codex429RetryHeader); len(retry) > 0 {
		return len(retry) == 1 && retry[0] == "1" && p.tokens.authorizedScheme(auth, providerproxy.Codex429RetryAuthScheme)
	}
	return p.tokens.authorized(auth)
}

func serveHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		providerproxy.WriteError(w, http.StatusMethodNotAllowed, "health probe method is not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, "ok\n")
	}
}

type boundedReadCloser struct {
	io.ReadCloser
	remaining int64
	sawEOF    bool
}

func (r *boundedReadCloser) Read(buffer []byte) (int, error) {
	if r.sawEOF {
		return 0, io.EOF
	}
	if r.remaining < 0 {
		return 0, errRequestBodyTooLarge
	}
	maxRead := min(int64(len(buffer)), r.remaining+1)
	n, err := r.ReadCloser.Read(buffer[:maxRead])
	if int64(n) > r.remaining {
		allowed := int(r.remaining)
		r.remaining = -1
		return allowed, errRequestBodyTooLarge
	}
	r.remaining -= int64(n)
	r.sawEOF = err == io.EOF
	return n, err
}

func newProxyHTTPServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    32 << 10,
		BaseContext: func(net.Listener) context.Context {
			return context.Background()
		},
	}
}

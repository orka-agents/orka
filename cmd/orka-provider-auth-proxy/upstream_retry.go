/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/orka-agents/orka/internal/providerproxy"
)

const (
	upstreamRetryMaxSends           = 3
	upstreamRetryBudget             = 60 * time.Second
	upstreamRetryBaseDelay          = 500 * time.Millisecond
	upstreamRetryMaxBodyBytes       = 4 << 20
	defaultUpstreamRetryBufferBytes = 32 << 20
	upstreamRetryStreamProbeBytes   = 1 << 20
	upstreamRetryStreamProbeChunk   = 32 << 10
	upstreamRetryStreamProbeTimeout = 10 * time.Second
)

type upstreamRetry struct {
	budget       *retryBufferBudget
	window       time.Duration
	base         time.Duration
	probeTimeout time.Duration
	now          func() time.Time
	sleep        func(context.Context, time.Duration) bool
	logf         func(string, ...any)
}

func newUpstreamRetry(enabled bool, bufferBytes int64) *upstreamRetry {
	if !enabled {
		return nil
	}
	if bufferBytes <= 0 {
		bufferBytes = defaultUpstreamRetryBufferBytes
	}
	return &upstreamRetry{
		budget:       &retryBufferBudget{limit: bufferBytes},
		window:       upstreamRetryBudget,
		base:         upstreamRetryBaseDelay,
		probeTimeout: upstreamRetryStreamProbeTimeout,
		now:          time.Now,
		sleep:        sleepContext,
		logf:         log.Printf,
	}
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type retryBufferBudget struct {
	mu    sync.Mutex
	used  int64
	limit int64
}

func (b *retryBufferBudget) tryReserve(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}

func (b *retryBufferBudget) release(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
}

func (b *retryBufferBudget) inUse() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

type retryableBody struct {
	data     []byte
	reserved int64
	budget   *retryBufferBudget
	once     sync.Once
}

func (b *retryableBody) release() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		b.budget.release(b.reserved)
		b.data = nil
	})
}

func (b *retryableBody) reader() io.ReadCloser {
	return &releasingReader{data: b.data}
}

type releasingReader struct {
	data []byte
	off  int
}

func (r *releasingReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *releasingReader) Close() error {
	r.data = nil
	r.off = 0
	return nil
}

func (u *upstreamRetry) buffer(r *http.Request, body io.ReadCloser) (io.ReadCloser, *retryableBody, error) {
	if u == nil || len(r.Header.Values(providerproxy.Codex429RetryHeader)) > 0 || r.ContentLength > upstreamRetryMaxBodyBytes {
		return body, nil, nil
	}
	reserve := r.ContentLength
	if reserve < 0 {
		reserve = upstreamRetryMaxBodyBytes
	}
	if !u.budget.tryReserve(reserve) {
		return body, nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(body, reserve+1))
	if err != nil {
		u.budget.release(reserve)
		_ = body.Close()
		return nil, nil, err
	}
	if int64(len(data)) > reserve {
		return &prefixedReadCloser{Reader: io.MultiReader(bytes.NewReader(data), body), body: body, release: func() { u.budget.release(reserve) }}, nil, nil
	}
	_ = body.Close()
	u.budget.release(reserve - int64(len(data)))
	return nil, &retryableBody{data: data, reserved: int64(len(data)), budget: u.budget}, nil
}

type prefixedReadCloser struct {
	io.Reader
	body    io.Closer
	release func()
	once    sync.Once
}

func (p *prefixedReadCloser) Close() error {
	p.once.Do(p.release)
	return p.body.Close()
}

func (p *providerAuthProxy) sendWithRetry(request *http.Request, body *retryableBody) (*http.Response, error) {
	if body == nil || p.upstreamRetry == nil {
		return p.client.Do(request)
	}
	u := p.upstreamRetry
	ctx := request.Context()
	deadline := u.now().Add(u.window)
	for attempt := 1; ; attempt++ {
		var written atomic.Bool
		trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
			written.Store(true)
		}}
		send := request.Clone(httptrace.WithClientTrace(ctx, trace))
		send.Body = body.reader()
		send.ContentLength = int64(len(body.data))
		send.GetBody = nil
		response, err := p.client.Do(send)
		if attempt >= upstreamRetryMaxSends || ctx.Err() != nil {
			return response, err
		}
		status, reason := 0, ""
		var delay time.Duration
		switch {
		case err != nil:
			if written.Load() || errors.Is(err, errRequestBodyTooLarge) {
				return nil, err
			}
			delay = u.backoff(attempt)
		case response.StatusCode == http.StatusTooManyRequests:
			status = response.StatusCode
			delay = u.hintOrBackoff(response.Header, attempt)
		default:
			if !u.streamRefused(ctx, response, deadline) {
				return response, nil
			}
			status, reason = response.StatusCode, " stream=rate_limited"
			delay = u.hintOrBackoff(response.Header, attempt)
		}
		if delay >= deadline.Sub(u.now()) {
			return response, err
		}
		u.logf("provider upstream request retry: attempt=%d status=%d%s delay=%s", attempt+1, status, reason, delay)
		slept := u.sleep(ctx, delay)
		if slept && !u.now().Before(deadline) {
			return response, err
		}
		if response != nil {
			_ = response.Body.Close()
		}
		if !slept {
			return nil, ctx.Err()
		}
	}
}

func (u *upstreamRetry) backoff(attempt int) time.Duration {
	delay := u.base << (attempt - 1)
	return delay + time.Duration(rand.Int64N(int64(delay)/4+1))
}

func (u *upstreamRetry) hintOrBackoff(header http.Header, attempt int) time.Duration {
	if hint, ok := providerproxy.RetryAfter(header, u.now()); ok {
		return hint
	}
	return u.backoff(attempt)
}

func (u *upstreamRetry) streamRefused(ctx context.Context, response *http.Response, deadline time.Time) bool {
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices ||
		!eventStream(response.Header) || providerproxy.HasDisallowedContentEncoding(response.Header) {
		return false
	}
	wait := min(u.probeTimeout, deadline.Sub(u.now()))
	if wait <= 0 || !u.budget.tryReserve(upstreamRetryStreamProbeChunk) {
		return false
	}
	stream := &heldStream{
		body:     response.Body,
		budget:   u.budget,
		reserved: upstreamRetryStreamProbeChunk,
		buffer:   make([]byte, upstreamRetryStreamProbeChunk),
	}
	response.Body = stream
	return stream.probe(ctx, wait)
}

func eventStream(header http.Header) bool {
	values := header.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(values[0])
	return err == nil && mediaType == "text/event-stream"
}

type heldRead struct {
	data []byte
	err  error
}

type heldStream struct {
	body     io.ReadCloser
	budget   *retryBufferBudget
	reserved int64
	buffer   []byte
	chunks   [][]byte
	held     int
	pending  chan heldRead
	err      error
	once     sync.Once
}

func (s *heldStream) probe(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var prelude providerproxy.StreamPrelude
	for prelude.Verdict() == providerproxy.PreludePending && s.err == nil && s.held < upstreamRetryStreamProbeBytes {
		if s.pending == nil {
			s.readAhead(min(len(s.buffer), upstreamRetryStreamProbeBytes-s.held))
		}
		select {
		case result := <-s.pending:
			s.pending = nil
			s.err = result.err
			if len(result.data) == 0 {
				continue
			}
			if !s.budget.tryReserve(int64(len(result.data))) {
				s.chunks = append(s.chunks, result.data)
				return false
			}
			s.reserved += int64(len(result.data))
			s.chunks = append(s.chunks, bytes.Clone(result.data))
			s.held += len(result.data)
			_, _ = prelude.Write(result.data)
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return prelude.Verdict() == providerproxy.PreludeRateLimited
}

func (s *heldStream) readAhead(size int) {
	pending := make(chan heldRead, 1)
	s.pending = pending
	go func(body io.Reader, buffer []byte) {
		n, err := body.Read(buffer)
		pending <- heldRead{data: buffer[:n], err: err}
	}(s.body, s.buffer[:size])
}

func (s *heldStream) Read(p []byte) (int, error) {
	if len(s.chunks) == 0 && s.pending != nil {
		result := <-s.pending
		s.pending = nil
		if len(result.data) > 0 {
			s.chunks = append(s.chunks, result.data)
		}
		if s.err == nil {
			s.err = result.err
		}
	}
	if len(s.chunks) > 0 {
		n := copy(p, s.chunks[0])
		s.chunks[0] = s.chunks[0][n:]
		if len(s.chunks[0]) == 0 {
			s.chunks[0] = nil
			s.chunks = s.chunks[1:]
		}
		return n, nil
	}
	s.done()
	if s.err != nil {
		return 0, s.err
	}
	return s.body.Read(p)
}

func (s *heldStream) Close() error {
	err := s.body.Close()
	s.chunks = nil
	s.done()
	return err
}

func (s *heldStream) done() {
	s.once.Do(func() {
		s.budget.release(s.reserved)
		s.buffer = nil
	})
}

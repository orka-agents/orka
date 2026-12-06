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
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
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
	upstreamRetryDiscardBytes       = 4 << 10
	defaultUpstreamRetryBufferBytes = 32 << 20
)

type upstreamRetry struct {
	budget *retryBufferBudget
	window time.Duration
	base   time.Duration
	now    func() time.Time
	sleep  func(context.Context, time.Duration) bool
	logf   func(string, ...any)
}

func newUpstreamRetry(enabled bool, bufferBytes int64) *upstreamRetry {
	if !enabled {
		return nil
	}
	if bufferBytes <= 0 {
		bufferBytes = defaultUpstreamRetryBufferBytes
	}
	return &upstreamRetry{
		budget: &retryBufferBudget{limit: bufferBytes},
		window: upstreamRetryBudget,
		base:   upstreamRetryBaseDelay,
		now:    time.Now,
		sleep:  sleepContext,
		logf:   log.Printf,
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
	if len(b.data) == 0 {
		return http.NoBody
	}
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
		trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		}}
		send := request.Clone(httptrace.WithClientTrace(ctx, trace))
		send.Body = body.reader()
		send.ContentLength = int64(len(body.data))
		send.GetBody = nil
		response, err := p.client.Do(send)
		if attempt >= upstreamRetryMaxSends || ctx.Err() != nil {
			return response, err
		}
		status := 0
		var delay time.Duration
		switch {
		case err != nil:
			if written.Load() || errors.Is(err, errRequestBodyTooLarge) {
				return nil, err
			}
			delay = u.backoff(attempt)
		case response.StatusCode == http.StatusTooManyRequests:
			status = response.StatusCode
			hint, ok := upstreamRetryAfter(response.Header, u.now())
			if !ok {
				hint = u.backoff(attempt)
			}
			delay = hint
		default:
			return response, nil
		}
		if delay >= deadline.Sub(u.now()) {
			return response, err
		}
		if response != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, upstreamRetryDiscardBytes))
			_ = response.Body.Close()
		}
		u.logf("provider upstream request retry: attempt=%d status=%d delay=%s", attempt+1, status, delay)
		if !u.sleep(ctx, delay) {
			return nil, ctx.Err()
		}
	}
}

func (u *upstreamRetry) backoff(attempt int) time.Duration {
	delay := u.base << (attempt - 1)
	return delay + time.Duration(rand.Int64N(int64(delay)/4+1))
}

func upstreamRetryAfter(header http.Header, now time.Time) (time.Duration, bool) {
	longest := time.Duration(-1)
	for _, name := range [...]string{"Retry-After-Ms", "X-Ms-Retry-After-Ms"} {
		for _, raw := range header.Values(name) {
			ms, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil || ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
				continue
			}
			if ms >= float64(math.MaxInt64/int64(time.Millisecond)) {
				return math.MaxInt64, true
			}
			longest = max(longest, time.Duration(math.Ceil(ms))*time.Millisecond)
		}
	}
	for _, raw := range header.Values("Retry-After") {
		value := strings.TrimSpace(raw)
		if at, err := http.ParseTime(value); err == nil {
			longest = max(longest, at.Sub(now), 0)
			continue
		}
		seconds, err := strconv.ParseUint(value, 10, 64)
		if errors.Is(err, strconv.ErrRange) || (err == nil && seconds >= uint64(math.MaxInt64/int64(time.Second))) {
			return math.MaxInt64, true
		}
		if err == nil {
			longest = max(longest, time.Duration(seconds)*time.Second)
		}
	}
	return longest, longest >= 0
}

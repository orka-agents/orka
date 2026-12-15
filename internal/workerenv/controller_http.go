/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package workerenv

import (
	"net"
	"net/http"
	"sync"
	"time"
)

var controllerTransportCache struct {
	mu        sync.Mutex
	base      *http.Transport
	fallback  bool
	transport *http.Transport
}

func ControllerTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = nil
	}
	controllerTransportCache.mu.Lock()
	defer controllerTransportCache.mu.Unlock()
	cached := controllerTransportCache.transport
	if cached != nil && controllerTransportCache.base == base && controllerTransportCache.fallback == (base == nil) {
		return cached
	}
	transport := newControllerTransport(base)
	controllerTransportCache.base = base
	controllerTransportCache.fallback = base == nil
	controllerTransportCache.transport = transport
	return transport
}

func newControllerTransport(base *http.Transport) *http.Transport {
	if base != nil {
		clone := base.Clone()
		clone.Proxy = nil
		return clone
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func ControllerHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: ControllerTransport()}
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package workerenv

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

type countingRoundTripper struct {
	calls atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{StatusCode: http.StatusTeapot, Body: http.NoBody, Header: make(http.Header)}, nil
}

func newCountingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func replaceDefaultTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })
}

func TestControllerHTTPClientIgnoresDefaultTransportProxy(t *testing.T) {
	controller, controllerCalls := newCountingServer(t)
	proxy, proxyCalls := newCountingServer(t)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	proxied := base.Clone()
	proxied.Proxy = http.ProxyURL(proxyURL)
	replaceDefaultTransport(t, proxied)

	client := ControllerHTTPClient(5 * time.Second)
	if client.Timeout != 5*time.Second {
		t.Fatalf("Timeout = %s, want 5s", client.Timeout)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatalf("controller transport = %T with proxy set %v, want *http.Transport without proxy", client.Transport, ok && transport.Proxy != nil)
	}
	resp, err := client.Get(controller.URL)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	_ = resp.Body.Close()
	if controllerCalls.Load() != 1 || proxyCalls.Load() != 0 {
		t.Fatalf("controller calls = %d, proxy calls = %d, want 1 and 0", controllerCalls.Load(), proxyCalls.Load())
	}
	if proxied.Proxy == nil {
		t.Fatal("ControllerTransport() changed the process default transport")
	}
}

func TestControllerTransportFailsClosedForCustomDefaultTransport(t *testing.T) {
	controller, controllerCalls := newCountingServer(t)
	custom := &countingRoundTripper{}
	replaceDefaultTransport(t, custom)

	transport := ControllerTransport()
	if transport.Proxy != nil {
		t.Fatal("fallback controller transport consults a proxy")
	}
	resp, err := (&http.Client{Transport: transport}).Get(controller.URL)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	_ = resp.Body.Close()
	if custom.calls.Load() != 0 || controllerCalls.Load() != 1 {
		t.Fatalf("custom transport calls = %d, controller calls = %d, want 0 and 1", custom.calls.Load(), controllerCalls.Load())
	}
}

func TestControllerTransportReusesCloneUntilDefaultTransportChanges(t *testing.T) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	first := base.Clone()
	replaceDefaultTransport(t, first)
	cached := ControllerTransport()
	if again := ControllerTransport(); again != cached {
		t.Fatal("ControllerTransport() built a new transport for an unchanged default transport")
	}

	second := base.Clone()
	http.DefaultTransport = second
	if ControllerTransport() == cached {
		t.Fatal("ControllerTransport() reused a clone of a replaced default transport")
	}

	http.DefaultTransport = &countingRoundTripper{}
	fallback := ControllerTransport()
	if again := ControllerTransport(); again != fallback || fallback.Proxy != nil {
		t.Fatal("fallback controller transport is not reused or consults a proxy")
	}
}

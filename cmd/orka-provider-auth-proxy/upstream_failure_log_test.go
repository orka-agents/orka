/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bufio"
	"bytes"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProviderAuthProxyLogsEachUpstreamFailureCauseWithoutTheQueryOrCredentials(t *testing.T) {
	const querySecret = "query-secret-0123456789"
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	for name, tc := range map[string]struct {
		upstream         http.HandlerFunc
		rawResponse      string
		maxResponseBytes int64
		want             string
	}{
		"unreachable upstream": {want: `provider upstream request failed: POST "/v1/responses": dial tcp`},
		"redirect": {upstream: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://elsewhere.example/?"+querySecret)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, want: `provider upstream redirect refused: POST "/v1/responses": HTTP 307`},
		"compressed": {upstream: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, "compressed")
		}, want: `provider upstream compressed response refused: POST "/v1/responses": Content-Encoding ["gzip"]`},
		"compressed with an unrecognized encoding": {upstream: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "GZIP, "+querySecret)
			_, _ = io.WriteString(w, "compressed")
		}, want: `provider upstream compressed response refused: POST "/v1/responses": Content-Encoding ["gzip" "unrecognized"]`},
		"declared too large": {upstream: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "16")
			_, _ = io.WriteString(w, strings.Repeat("x", 16))
		}, maxResponseBytes: 4, want: `provider upstream response refused as too large: POST "/v1/responses": declared 16 bytes, limit 4`},
		"stream too large": {upstream: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, strings.Repeat("x", 16))
		}, maxResponseBytes: 4, want: `provider upstream response stream aborted: POST "/v1/responses": provider upstream response exceeds limit`},
		"malformed header line": {
			rawResponse: "HTTP/1.1 200 OK\r\nReflected " + querySecret + "\r\nContent-Length: 0\r\n\r\n",
			want:        `provider upstream request failed: POST "/v1/responses": ` + withheldUpstreamErrorCause,
		},
		"malformed status line": {
			rawResponse: "HTTP/1.1 " + querySecret + " OK\r\nContent-Length: 0\r\n\r\n",
			want:        `provider upstream request failed: POST "/v1/responses": ` + withheldUpstreamErrorCause,
		},
	} {
		t.Run(name, func(t *testing.T) {
			upstreamURL := closedURL
			switch {
			case tc.rawResponse != "":
				upstreamURL = rawResponseUpstream(t, tc.rawResponse)
			case tc.upstream != nil:
				upstream := httptest.NewServer(tc.upstream)
				t.Cleanup(upstream.Close)
				upstreamURL = upstream.URL
			}
			proxy, err := newProviderAuthProxy(proxyConfig{UpstreamBaseURL: upstreamURL, MaxResponseBytes: tc.maxResponseBytes}, []byte(testSharedProviderToken))
			if err != nil {
				t.Fatal(err)
			}
			var logged bytes.Buffer
			proxy.failureLog = log.New(&logged, "", 0)
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)

			request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses?api-version=1&sig="+querySecret, strings.NewReader(`{"model":"m"}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(authorizationHeader, "Bearer "+testSharedProviderToken)
			if response, err := server.Client().Do(request); err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			server.Close()

			line := logged.String()
			if !strings.Contains(line, tc.want) {
				t.Fatalf("log = %q, want it to contain %q", line, tc.want)
			}
			for _, secret := range []string{querySecret, testSharedProviderToken, "api-version"} {
				if strings.Contains(line, secret) {
					t.Fatalf("log = %q, leaked %q", line, secret)
				}
			}
		})
	}
}

func rawResponseUpstream(t *testing.T, response string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				request, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, request.Body)
				_, _ = io.WriteString(conn, response)
			}()
		}
	}()
	return "http://" + listener.Addr().String()
}

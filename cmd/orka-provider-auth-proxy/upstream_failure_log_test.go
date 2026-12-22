/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProviderAuthProxyLogsEachUpstreamFailureCauseWithoutTheQueryOrCredentials(t *testing.T) {
	const querySecret = "query-secret-0123456789"
	for name, tc := range map[string]struct {
		upstream         http.HandlerFunc
		rawResponse      string
		tlsCertificate   string
		path             string
		method           string
		maxResponseBytes int64
		want             string
	}{
		"unreachable upstream": {want: `provider upstream request failed: POST "/v1/responses": dial tcp`},
		"unlisted path carrying a credential": {
			path: "/v1/responses/" + testSharedProviderToken,
			want: `provider upstream request failed: POST (unlisted path): dial tcp`,
		},
		"unlisted method carrying a credential": {
			method: "X" + testSharedProviderToken,
			want:   `provider upstream request failed: (unlisted method) "/v1/responses": dial tcp`,
		},
		"untrusted certificate naming the query": {
			tlsCertificate: "untrusted",
			want:           `provider upstream request failed: POST "/v1/responses": TLS certificate verification failed: unknown authority`,
		},
		"trusted certificate for another host naming the query": {
			tlsCertificate: "trusted",
			want:           `provider upstream request failed: POST "/v1/responses": TLS certificate verification failed: certificate not valid for the upstream host`,
		},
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
			upstreamURL := "http://127.0.0.1:1"
			var trusted *x509.CertPool
			switch {
			case tc.tlsCertificate != "":
				upstreamURL, trusted = certificateNamingUpstream(t, querySecret+".example", tc.tlsCertificate == "untrusted")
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
			transport := proxy.client.Transport.(*http.Transport)
			if tc.tlsCertificate == "trusted" {
				transport.TLSClientConfig = &tls.Config{RootCAs: trusted, MinVersion: tls.VersionTLS12}
			}
			if tc.tlsCertificate == "" && tc.rawResponse == "" && tc.upstream == nil {
				transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
				}
			}
			var logged bytes.Buffer
			proxy.failureLog = log.New(&logged, "", 0)
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)

			path := tc.path
			if path == "" {
				path = "/v1/responses"
			}
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			request, err := http.NewRequest(method, server.URL+path+"?api-version=1&sig="+querySecret, strings.NewReader(`{"model":"m"}`))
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

func TestLoggableContentEncodingsDeduplicatesLabels(t *testing.T) {
	values := []string{"GZIP," + strings.Repeat(",", 60<<10), "gzip, br, opaque, BR"}
	if got := strings.Join(loggableContentEncodings(values), ","); got != "gzip,unrecognized,br" {
		t.Fatal("expected each encoding label at most once")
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

func certificateNamingUpstream(t *testing.T, dnsName string, coversLoopback bool) (string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dnsName}, DNSNames: []string{dnsName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if coversLoopback {
		template.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewUnstartedServer(http.NotFoundHandler())
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return upstream.URL, pool
}

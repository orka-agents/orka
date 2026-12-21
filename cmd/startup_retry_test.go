/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
)

func newTestManager(t *testing.T, config *rest.Config) (ctrl.Manager, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return ctrl.NewManager(config, ctrl.Options{
		Scheme:                 scheme,
		Logger:                 logr.Discard(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache: cache.Options{ByObject: map[crclient.Object]cache.ByObject{
			&appsv1.Deployment{}: {},
			&corev1.Service{}:    {},
		}},
	})
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func discoveryHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[]}`)
	})
	mux.HandleFunc("/apis", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps",`+
			`"versions":[{"groupVersion":"apps/v1","version":"v1"}],`+
			`"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`)
	})
	mux.HandleFunc("/api/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"kind":"APIResourceList","groupVersion":"v1","resources":[`+
			`{"name":"services","singularName":"service","namespaced":true,"kind":"Service","verbs":["get","list","watch"]}]}`)
	})
	mux.HandleFunc("/apis/apps/v1", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[`+
			`{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment",`+
			`"verbs":["get","list","watch"]}]}`)
	})
	return mux
}

func statusHandler(code int, reason string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, code, fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure",`+
			`"message":%q,"reason":%q,"code":%d}`, strings.ToLower(reason), reason, code))
	})
}

func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func failingDial(err error) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, network, address string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Addr: &net.TCPAddr{}, Err: err}
	}
}

func TestIsTransientConnectErrorClassifiesManagerFailures(t *testing.T) {
	api := httptest.NewServer(discoveryHandler())
	t.Cleanup(api.Close)
	tlsAPI := httptest.NewTLSServer(discoveryHandler())
	t.Cleanup(tlsAPI.Close)
	unauthorized := httptest.NewServer(statusHandler(http.StatusUnauthorized, "Unauthorized"))
	t.Cleanup(unauthorized.Close)
	forbidden := httptest.NewServer(statusHandler(http.StatusForbidden, "Forbidden"))
	t.Cleanup(forbidden.Close)

	tests := []struct {
		name      string
		config    *rest.Config
		wantErr   string
		is        func(error) bool
		transient bool
	}{
		{
			name:      "connection refused",
			config:    &rest.Config{Host: "http://" + closedAddress(t)},
			wantErr:   "connect: connection refused",
			transient: true,
		},
		{
			name: "dial timeout",
			config: &rest.Config{Host: api.URL, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{Timeout: time.Nanosecond}).DialContext(ctx, network, address)
			}},
			wantErr:   "i/o timeout",
			transient: true,
		},
		{
			name:      "no route to host",
			config:    &rest.Config{Host: api.URL, Dial: failingDial(os.NewSyscallError("connect", syscall.EHOSTUNREACH))},
			wantErr:   "connect: no route to host",
			transient: true,
		},
		{
			name:      "network unreachable",
			config:    &rest.Config{Host: api.URL, Dial: failingDial(os.NewSyscallError("connect", syscall.ENETUNREACH))},
			wantErr:   "connect: network is unreachable",
			transient: true,
		},
		{
			name: "temporary DNS failure",
			config: &rest.Config{Host: api.URL, Dial: failingDial(&net.DNSError{
				Err: "server misbehaving", Name: "kubernetes.default.svc", IsTemporary: true,
			})},
			wantErr:   "server misbehaving",
			transient: true,
		},
		{
			name: "unknown DNS name",
			config: &rest.Config{Host: api.URL, Dial: failingDial(&net.DNSError{
				Err: "no such host", Name: "kubernetes.example.invalid", IsNotFound: true,
			})},
			wantErr: "no such host",
		},
		{
			name:    "untrusted server certificate",
			config:  &rest.Config{Host: tlsAPI.URL},
			wantErr: "x509: certificate signed by unknown authority",
		},
		{
			name:    "unauthorized",
			config:  &rest.Config{Host: unauthorized.URL},
			wantErr: "the server has asked for the client to provide credentials",
			is:      apierrors.IsUnauthorized,
		},
		{
			name:   "forbidden",
			config: &rest.Config{Host: forbidden.URL},
			is:     apierrors.IsForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr, err := newTestManager(t, tt.config)
			if err == nil {
				t.Fatalf("NewManager succeeded with %T, want an error", mgr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) || (tt.is != nil && !tt.is(err)) {
				t.Fatalf("NewManager failed with %q, not the %s failure this case sets up", err, tt.name)
			}
			if got := isTransientConnectError(err); got != tt.transient {
				t.Fatalf("isTransientConnectError(%q) = %v, want %v", err, got, tt.transient)
			}
		})
	}

	if _, err := newTestManager(t, &rest.Config{Host: api.URL}); err != nil {
		t.Fatalf("NewManager against the reachable discovery server: %v", err)
	}
}

func TestIsTransientConnectErrorClassifiesWrappedErrors(t *testing.T) {
	wrap := func(err error) error {
		return fmt.Errorf("failed to determine if *v1.Service is namespaced: %w",
			fmt.Errorf("failed to get restmapping: %w", fmt.Errorf("failed to get server groups: %w", err)))
	}
	resource := schema.GroupResource{Group: "apps", Resource: "deployments"}
	tests := []struct {
		name      string
		err       error
		transient bool
	}{
		{name: "nil", err: nil},
		{name: "configuration", err: errors.New("must specify Config")},
		{
			name: "connection reset",
			err: wrap(&url.Error{Op: "Get", URL: "https://10.96.0.1:443/api", Err: &net.OpError{
				Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET),
			}}),
			transient: true,
		},
		{name: "unauthorized", err: wrap(apierrors.NewUnauthorized("token expired"))},
		{name: "forbidden", err: wrap(apierrors.NewForbidden(resource, "", errors.New("denied")))},
		{name: "service unavailable", err: wrap(apierrors.NewServiceUnavailable("starting"))},
		{name: "server timeout", err: wrap(apierrors.NewTimeoutError("slow", 1))},
	}
	for _, tt := range tests {
		if got := isTransientConnectError(tt.err); got != tt.transient {
			t.Errorf("%s: isTransientConnectError(%v) = %v, want %v", tt.name, tt.err, got, tt.transient)
		}
	}
}

func TestRetryStartupStepCreatesManagerOnceAPIServerIsReachable(t *testing.T) {
	api := httptest.NewServer(discoveryHandler())
	t.Cleanup(api.Close)
	unrouted := closedAddress(t)

	const unreachableAttempts = 2
	var attempts atomic.Int32
	config := &rest.Config{Host: api.URL, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		if attempts.Load() <= unreachableAttempts {
			address = unrouted
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}

	var mu sync.Mutex
	var logged []string
	log := funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, args)
	}, funcr.Options{})

	retry := testStartupRetry(log, 10*time.Second, time.Millisecond, 5*time.Millisecond)
	mgr, err := retryStartupStep(context.Background(), retry, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			attempts.Add(1)
			return newTestManager(t, config)
		})
	if err != nil {
		t.Fatalf("retryStartupStep: %v", err)
	}
	if mgr == nil {
		t.Fatal("retryStartupStep returned a nil manager")
	}
	if got := attempts.Load(); got != unreachableAttempts+1 {
		t.Fatalf("attempts = %d, want %d", got, unreachableAttempts+1)
	}
	mapping, err := mgr.GetRESTMapper().RESTMapping(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "v1")
	if err != nil || mapping.Resource.Resource != "deployments" {
		t.Fatalf("RESTMapping(Deployment) = %v, %v; want deployments", mapping, err)
	}

	mu.Lock()
	defer mu.Unlock()
	var retries int
	for _, line := range logged {
		if strings.Contains(line, "not reachable yet; retrying") {
			retries++
			if !strings.Contains(line, `"Kubernetes API server"`) || !strings.Contains(line, `"attempt"`) ||
				!strings.Contains(line, "connection-refused") {
				t.Errorf("retry log %s lacks the dependency, attempt or connection error", line)
			}
		}
	}
	if retries != unreachableAttempts {
		t.Fatalf("logged %d retries, want %d: %q", retries, unreachableAttempts, logged)
	}
}

func TestRetryStartupStepReturnsNonTransientErrorsImmediately(t *testing.T) {
	unauthorized := fmt.Errorf("failed to get restmapping: %w", apierrors.NewUnauthorized("token expired"))
	var calls int
	retry := testStartupRetry(logr.Discard(), time.Minute, time.Millisecond, time.Millisecond)
	_, err := retryStartupStep(context.Background(), retry, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			calls++
			return nil, unauthorized
		})
	if !errors.Is(err, unauthorized) {
		t.Fatalf("error = %v, want %v", err, unauthorized)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRetryStartupStepStopsAtTheDeadline(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	start := time.Now()
	retry := startupRetry{
		log: logr.Discard(), deadline: start.Add(100 * time.Millisecond),
		initialDelay: 10 * time.Millisecond, maxDelay: 20 * time.Millisecond,
	}
	var calls int
	_, err := retryStartupStep(context.Background(), retry, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			calls++
			return nil, refused
		})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want %v", err, refused)
	}
	if calls < 2 {
		t.Fatalf("calls = %d, want at least one retry", calls)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond+time.Second {
		t.Fatalf("gave up after %s, want about the 100ms deadline", elapsed)
	}

	calls = 0
	if _, err := retryStartupStep(context.Background(), startupRetry{}, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			calls++
			return nil, refused
		}); !errors.Is(err, refused) || calls != 1 {
		t.Fatalf("zero startupRetry: error = %v after %d calls, want the refused error after 1", err, calls)
	}
}

func TestRetryStartupStepRechecksTheDeadlineAfterWaiting(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	slowLog := funcr.New(func(_, _ string) { time.Sleep(100 * time.Millisecond) }, funcr.Options{})
	var calls int
	retry := testStartupRetry(slowLog, 50*time.Millisecond, time.Millisecond, time.Millisecond)
	_, err := retryStartupStep(context.Background(), retry, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			calls++
			return nil, refused
		})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want %v", err, refused)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1: no attempt may start after the deadline", calls)
	}
}

func TestRetryStartupStepStopsWhenContextIsCancelled(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	start := time.Now()
	retry := testStartupRetry(logr.Discard(), 2*time.Hour, time.Hour, time.Hour)
	_, err := retryStartupStep(ctx, retry, "Kubernetes API server", isTransientConnectError,
		func() (ctrl.Manager, error) {
			calls++
			time.AfterFunc(10*time.Millisecond, cancel)
			return nil, refused
		})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want %v", err, refused)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("returned after %s, want prompt return on cancellation", elapsed)
	}
}

func testStartupRetry(log logr.Logger, within, initialDelay, maxDelay time.Duration) startupRetry {
	return startupRetry{log: log, deadline: time.Now().Add(within), initialDelay: initialDelay, maxDelay: maxDelay}
}

func setPublisherEnv(t *testing.T, baseURL string) {
	t.Helper()
	dir := t.TempDir()
	bearerPath := filepath.Join(dir, "controller-token")
	capabilityPath := filepath.Join(dir, "capability-secret")
	if err := os.WriteFile(bearerPath, []byte("controller-token-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capabilityPath, []byte("capability-secret-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_URL", baseURL)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CONTROLLER_TOKEN_FILE", bearerPath)
	t.Setenv("ORKA_WORKSPACE_PUBLISHER_CAPABILITY_SECRET_FILE", capabilityPath)
	t.Setenv("ORKA_ACP_ARTIFACT_CAPABILITY_SECRET_FILE", "")
}

func TestPublisherRetryHandlesStalledFirstRead(t *testing.T) {
	t.Run("headers", func(t *testing.T) { checkStalledPublisherRead(t, false) })
	t.Run("body", func(t *testing.T) { checkStalledPublisherRead(t, true) })
}

func checkStalledPublisherRead(t *testing.T, flushHeaders bool) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected mutation")
			return
		}
		if attempts.Add(1) == 1 {
			if flushHeaders {
				w.WriteHeader(http.StatusOK)
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{
			Protocol: publisherservice.ProtocolVersion,
			Limits:   publisherservice.CapabilityLimits{MaxWorkspaceArtifactBytes: 4096},
		})
	}))
	t.Cleanup(server.Close)
	setPublisherEnv(t, server.URL)
	retry := newStartupRetry(logr.Discard(), time.Now())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client, _, limit, err := workspacePublisherClientFromEnv(ctx, retry)
	if err != nil || client == nil || limit != 4096 || attempts.Load() != 2 {
		t.Fatal("stalled startup capability read did not recover on the next attempt")
	}
}

func publisherProbeError(t *testing.T, cause error) error {
	t.Helper()
	client, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL:          "http://publisher.invalid",
		BearerToken:      []byte(strings.Repeat("a", 32)),
		CapabilitySecret: []byte(strings.Repeat("b", publisherservice.MinSecretBytes)),
		HTTPClient:       &http.Client{Transport: &http.Transport{DialContext: failingDial(cause)}},
	})
	if err != nil {
		t.Fatal("failed to build synthetic client")
	}
	_, err = client.Capabilities(t.Context())
	if !errors.Is(publisherservice.TransportCause(err), cause) {
		t.Fatal("missing underlying transport failure")
	}
	return err
}

func TestPublisherProbePreservesResolverSchedule(t *testing.T) {
	const wait = 100 * time.Millisecond
	probe := publisherProbe{window: publisherInitialWindow, initialDelay: wait}
	for i, cause := range []error{
		context.DeadlineExceeded,
		&net.DNSError{IsTimeout: true},
		&net.DNSError{IsTemporary: true, UnwrapErr: syscall.ECONNREFUSED},
		context.DeadlineExceeded,
	} {
		err := publisherProbeError(t, cause)
		if !isTransientPublisherError(err) {
			t.Fatal("transient transport rejected")
		}
		if probe.window != publisherInitialWindow<<i {
			t.Fatal("timeout-only startup changed read cadence")
		}
		if got := probe.nextDelay(err, wait<<i); got != wait<<i || !probe.until.IsZero() || probe.shortWaits != 0 {
			t.Fatal("resolver failure triggered fast polling")
		}
	}
	if probe.window != 4*time.Second {
		t.Fatal("fifth read window changed")
	}
	err := publisherProbeError(t, &net.DNSError{IsNotFound: true, IsTemporary: true, UnwrapErr: syscall.ECONNREFUSED})
	if isTransientPublisherError(err) {
		t.Fatal("permanent DNS failure was retried")
	}
}

func TestPublisherProbeStartsOnlyOnce(t *testing.T) {
	const wait = 100 * time.Millisecond
	refusal := publisherProbeError(t, syscall.ECONNREFUSED)
	timeout := publisherProbeError(t, context.DeadlineExceeded)
	probe := publisherProbe{window: 2 * time.Second, initialDelay: wait}
	if delay := probe.nextDelay(refusal, 800*time.Millisecond); delay != wait || probe.window != publisherInitialWindow {
		t.Fatal("refusal did not reset read window and delay")
	}
	until := probe.until
	if !until.After(time.Now()) || until.After(time.Now().Add(2*time.Second)) {
		t.Fatal("probe time limit changed")
	}
	for i := 1; i < 20; i++ {
		if probe.nextDelay(timeout, 2*wait) != wait || probe.window != publisherInitialWindow {
			t.Fatal("expected bounded fast retries")
		}
	}
	if probe.nextDelay(refusal, 2*wait) != 2*wait || probe.window != publisherInitialWindow || !probe.until.Equal(until) {
		t.Fatal("refusal extended the bounded probe")
	}
	probe.shortWaits = 1
	probe.until = time.Now().Add(-time.Second)
	if probe.nextDelay(refusal, 2*wait) != 2*wait || probe.window != publisherInitialWindow {
		t.Fatal("expired probe was restarted")
	}
	if probe.nextDelay(timeout, 4*wait) != 4*wait || probe.window != 2*publisherInitialWindow {
		t.Fatal("ordinary retry growth did not resume")
	}
}

func TestPublisherProbeRecoversAfterFourRefusalsAndStalledRead(t *testing.T) {
	address := closedAddress(t)
	setPublisherEnv(t, "http://"+address)
	var refusals int
	var requests atomic.Int32
	log := funcr.New(func(_, line string) {
		if !strings.Contains(line, "connection-refused") {
			return
		}
		refusals++
		if refusals != 4 {
			return
		}
		listener, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatal("failed to bind synthetic publisher")
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Error("unexpected mutation")
				return
			}
			if requests.Add(1) == 1 {
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{
				Protocol: publisherservice.ProtocolVersion,
				Limits:   publisherservice.CapabilityLimits{MaxWorkspaceArtifactBytes: 4096},
			})
		}))
		_ = server.Listener.Close()
		server.Listener = listener
		server.Start()
		t.Cleanup(server.Close)
	}, funcr.Options{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client, _, limit, err := workspacePublisherClientFromEnv(ctx, newStartupRetry(log, time.Now()))
	if err != nil || client == nil || limit != 4096 || refusals != 4 || requests.Load() != 2 {
		t.Fatal("startup did not recover from confirmed refusals and a stalled read")
	}
}

func TestPublisherReadTimeoutRespectsSharedDeadline(t *testing.T) {
	retry := newStartupRetry(logr.Discard(), time.Now())
	if retry.publisherReadTimeout(250*time.Millisecond) != 250*time.Millisecond {
		t.Fatal("initial window was not applied")
	}
	retry.deadline = time.Now().Add(time.Second)
	if retry.publisherReadTimeout(2*time.Second) > time.Second {
		t.Fatal("read could exceed the shared deadline")
	}
	retry.deadline = time.Now().Add(-time.Second)
	if retry.publisherReadTimeout(2*time.Second) > 0 {
		t.Fatal("read still has time after the deadline")
	}
	if (startupRetry{}).publisherReadTimeout(time.Millisecond) != 10*time.Second {
		t.Fatal("single attempt unexpectedly shortened")
	}
}

func TestPublisherDNSTransportClassification(t *testing.T) {
	for _, c := range []struct {
		dns       *net.DNSError
		transient bool
		reason    string
	}{
		{&net.DNSError{IsTimeout: true}, true, "dns"},
		{&net.DNSError{IsTemporary: true}, true, "dns"},
		{&net.DNSError{IsNotFound: true}, false, "dns-not-found"},
		{&net.DNSError{}, false, "dns-permanent"},
	} {
		client, err := publisherservice.NewClient(publisherservice.ClientConfig{
			BaseURL:          "http://publisher.invalid",
			BearerToken:      []byte(strings.Repeat("a", 32)),
			CapabilitySecret: []byte(strings.Repeat("b", publisherservice.MinSecretBytes)),
			HTTPClient:       &http.Client{Transport: &http.Transport{DialContext: failingDial(c.dns)}},
		})
		if err != nil {
			t.Fatal("failed to construct Publisher fixture")
		}
		_, err = client.Capabilities(t.Context())
		if !errors.Is(publisherservice.TransportCause(err), c.dns) || errors.Is(err, c.dns) {
			t.Fatal("unexpected Publisher transport wrapping")
		}
		if isTransientPublisherError(err) != c.transient || startupFailureClass(err) != c.reason {
			t.Fatalf("unexpected retry classification for %s", c.reason)
		}
	}
}

func TestPublisherRetryKeepsSharedDeadlineAndLimit(t *testing.T) {
	now := time.Now()
	base := newStartupRetry(logr.Discard(), now)
	publisher := base.forPublisher()
	if publisher.initialDelay != 100*time.Millisecond || base.initialDelay != time.Second ||
		publisher.maxDelay != base.maxDelay || !publisher.deadline.Equal(base.deadline) ||
		!publisher.deadline.Equal(now.Add(startupRetryBudget)) {
		t.Fatal("Publisher tuning changed the shared retry policy")
	}
	base.initialDelay = time.Millisecond
	if base.forPublisher().initialDelay != base.initialDelay {
		t.Fatal("Publisher tuning extended a shorter wait")
	}
}

func TestWorkspacePublisherClientFromEnvWaitsForPublisher(t *testing.T) {
	const wantLimit = int64(64 << 20)
	address := closedAddress(t)
	setPublisherEnv(t, "http://"+address)

	var publisher *httptest.Server
	t.Cleanup(func() {
		if publisher != nil {
			publisher.Close()
		}
	})
	log := funcr.New(func(_, args string) {
		if publisher != nil || !strings.Contains(args, "not reachable yet; retrying") {
			return
		}
		if !strings.Contains(args, `"Workspace/Publisher"`) || !strings.Contains(args, "connection-refused") {
			t.Errorf("retry log %s lacks the dependency or the error", args)
		}
		listener, err := net.Listen("tcp", address)
		if err != nil {
			t.Errorf("listen on %s: %v", address, err)
			return
		}
		publisher = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{
				Protocol: publisherservice.ProtocolVersion,
				Limits:   publisherservice.CapabilityLimits{MaxWorkspaceArtifactBytes: wantLimit},
			})
		}))
		_ = publisher.Listener.Close()
		publisher.Listener = listener
		publisher.Start()
	}, funcr.Options{})

	retry := testStartupRetry(log, 10*time.Second, 10*time.Millisecond, 20*time.Millisecond)
	client, _, gotLimit, err := workspacePublisherClientFromEnv(context.Background(), retry)
	if err != nil {
		t.Fatalf("workspacePublisherClientFromEnv: %v", err)
	}
	if publisher == nil {
		t.Fatal("the first attempt succeeded; want it refused and retried")
	}
	if client == nil || gotLimit != wantLimit {
		t.Fatalf("client = %v, limit = %d; want a client and limit %d", client, gotLimit, wantLimit)
	}
}

func TestWorkspacePublisherClientFromEnvDoesNotRetryPublisherResponses(t *testing.T) {
	var requests atomic.Int32
	publisher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"unauthorized","message":"bad token"}`)
	}))
	t.Cleanup(publisher.Close)
	setPublisherEnv(t, publisher.URL)

	retry := testStartupRetry(logr.Discard(), time.Minute, time.Millisecond, time.Millisecond)
	if _, _, _, err := workspacePublisherClientFromEnv(context.Background(), retry); err == nil {
		t.Fatal("workspacePublisherClientFromEnv succeeded against a Publisher that rejects the controller")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("Publisher requests = %d, want 1", got)
	}
}

func TestACPToolboxPolicyValidatesFlagsWithoutAnAPIServer(t *testing.T) {
	if _, err := resolveACPToolboxPolicy(true, "", "", "", "bogus"); err == nil {
		t.Fatal("an invalid mount method was accepted")
	}
	if _, err := resolveACPToolboxPolicy(true, "", "", "not-a-label", "copy"); err == nil {
		t.Fatal("an invalid node selector was accepted")
	}
	copyPolicy, err := resolveACPToolboxPolicy(true, "registry.example", "", "", "copy")
	if err != nil {
		t.Fatal(err)
	}
	if got := checkACPToolboxImageVolumeSupport(nil, copyPolicy); got.UnavailableReason != "" {
		t.Fatalf("copy toolboxes marked unavailable: %s", got.UnavailableReason)
	}

	for gitVersion, wantUnavailable := range map[string]bool{"v1.35.2": true, "v1.36.0": false} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"gitVersion":%q}`, gitVersion))
		}))
		policy, err := resolveACPToolboxPolicy(true, "registry.example", "", "", "imageVolume")
		if err != nil {
			t.Fatal(err)
		}
		got := checkACPToolboxImageVolumeSupport(&rest.Config{Host: api.URL}, policy)
		api.Close()
		if (got.UnavailableReason != "") != wantUnavailable {
			t.Fatalf("API server %s: UnavailableReason = %q, want unavailable %v",
				gitVersion, got.UnavailableReason, wantUnavailable)
		}
	}
}

func TestStartupTimingClassDoesNotLogTransportDetails(t *testing.T) {
	for _, tc := range []struct {
		cause error
		class string
	}{
		{syscall.ECONNREFUSED, "connection-refused"},
		{syscall.ECONNRESET, "connection-reset"},
		{syscall.ENETUNREACH, "unreachable"},
		{syscall.EHOSTUNREACH, "unreachable"},
		{context.DeadlineExceeded, "timeout"},
		{context.Canceled, "cancelled"},
		{&net.DNSError{Name: "hidden.orka.ai", IsTemporary: true}, "dns"},
		{errors.New("hidden.orka.ai"), "other"},
	} {
		var logLine string
		log := funcr.New(func(_, args string) { logLine = args }, funcr.Options{})
		retry := testStartupRetry(log, time.Second, time.Millisecond, time.Millisecond)
		wrapped := fmt.Errorf("hidden.orka.ai: %w", tc.cause)
		_, err := retryStartupStep(t.Context(), retry, "Kubernetes discovery",
			func(error) bool { return false }, func() (int, error) { return 0, wrapped })
		if err != wrapped || strings.Contains(logLine, "hidden.orka.ai") ||
			!strings.Contains(logLine, tc.class) || !strings.Contains(logLine, "elapsed") {
			t.Errorf("unexpected startup diagnostics for %s", tc.class)
		}
	}
}

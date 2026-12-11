package adapterkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	testAudience     = "storage.adapterkit.test"
	controllerUser   = "system:serviceaccount:orka-system:orka-controller-manager"
	firstAdapterAuth = "adapter-token-1"
)

type identity struct {
	username  string
	audiences []string
}

type recordedReview struct {
	authorization string
	token         string
	audiences     []string
}

type fakeAPIServer struct {
	server    *httptest.Server
	caFile    string
	tokenFile string

	mu           sync.Mutex
	adapterToken string
	identities   map[string]identity
	reviews      []recordedReview
	answer       http.HandlerFunc
	hold         chan struct{}
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{adapterToken: firstAdapterAuth, identities: map[string]identity{}}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	dir := t.TempDir()
	f.caFile, f.tokenFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw}), 0o600))
	require.NoError(t, os.WriteFile(f.tokenFile, []byte(firstAdapterAuth+"\n"), 0o600))
	return f
}

func (f *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != tokenReviewPath {
		http.NotFound(w, r)
		return
	}
	var request tokenReviewRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Kind != tokenReviewKind {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.reviews = append(f.reviews, recordedReview{authorization: r.Header.Get("Authorization"), token: request.Spec.Token, audiences: request.Spec.Audiences})
	answer, hold, adapterToken := f.answer, f.hold, f.adapterToken
	who, known := f.identities[request.Spec.Token]
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if answer != nil {
		answer(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+adapterToken {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	status := map[string]any{"authenticated": false, "error": "invalid bearer token"}
	if known {
		status = map[string]any{"authenticated": true, "audiences": who.audiences, "user": map[string]any{"username": who.username}}
	}
	writeReview(w, http.StatusCreated, request.Spec, status)
}

func writeReview(w http.ResponseWriter, code int, spec tokenReviewSpec, status map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"apiVersion": tokenReviewAPIVersion, "kind": tokenReviewKind, "spec": spec, "status": status,
	})
}

func (f *fakeAPIServer) accept(token string, who identity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identities[token] = who
}

func (f *fakeAPIServer) forget(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.identities, token)
}

func (f *fakeAPIServer) setAnswer(answer http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func (f *fakeAPIServer) recorded() []recordedReview {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedReview(nil), f.reviews...)
}

func (f *fakeAPIServer) api() kubernetesAPI {
	return kubernetesAPI{server: func() (string, error) { return f.server.URL, nil }, caFile: f.caFile, tokenFile: f.tokenFile}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(by)
}

type reviewerTest struct {
	api      *fakeAPIServer
	reviewer *tokenReviewer
	metrics  *metrics
	logs     *lockedBuffer
	clock    *testClock
}

func newReviewerTest(t *testing.T) *reviewerTest {
	t.Helper()
	api := newFakeAPIServer(t)
	test := &reviewerTest{api: api, metrics: newMetrics(), logs: &lockedBuffer{}, clock: &testClock{now: time.Now()}}
	config := (&ServiceAccountTokens{Audiences: []string{testAudience}, AllowedServiceAccounts: []string{controllerUser}}).applyDefaults()
	logger := slog.New(slog.NewTextHandler(test.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reviewer, err := newTokenReviewer(*config, api.api(), test.metrics, logger)
	require.NoError(t, err)
	reviewer.now = test.clock.Now
	reviewer.timeout = 10 * time.Second
	reviewer.useRootCAs(certPool(t, api.server.Certificate()))
	test.reviewer = reviewer
	return test
}

func certPool(t *testing.T, certificate *x509.Certificate) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return pool
}

func (r *reviewerTest) call(ctx context.Context, token string) error {
	return r.reviewer.authenticate(ctx, metadata.Pairs("authorization", "Bearer "+token))
}

func (r *reviewerTest) counts() (reviews, hits uint64, refusals map[string]uint64) {
	r.metrics.mu.Lock()
	defer r.metrics.mu.Unlock()
	refusals = map[string]uint64{}
	maps.Copy(refusals, r.metrics.tokenRefusals)
	return r.metrics.tokenReviews, r.metrics.tokenCacheHits, refusals
}

func serviceAccountToken(expires time.Time) string {
	return jwtWithClaims(map[string]any{"exp": expires.Unix(), "sub": controllerUser})
}

func jwtWithClaims(claims map[string]any) string {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	claims["jti"] = hex.EncodeToString(nonce)
	payload, _ := json.Marshal(claims)
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + encode(payload) + "." + encode([]byte("signature"))
}

func refusalReason(t *testing.T, err error) string {
	t.Helper()
	refusal, ok := errors.AsType[*tokenRefusal](err)
	require.True(t, ok, "the error is a token refusal: %v", err)
	return refusal.reason
}

func TestTokenReviewAcceptsAllowedServiceAccounts(t *testing.T) {
	test := newReviewerTest(t)
	token := serviceAccountToken(test.clock.Now().Add(time.Hour))
	test.api.accept(token, identity{username: controllerUser, audiences: []string{testAudience}})

	require.NoError(t, test.call(t.Context(), token))
	reviews := test.api.recorded()
	require.Len(t, reviews, 1)
	require.Equal(t, "Bearer "+firstAdapterAuth, reviews[0].authorization, "the adapter authenticates with its own token")
	require.Equal(t, token, reviews[0].token)
	require.Equal(t, []string{testAudience}, reviews[0].audiences, "the review names the adapter's audiences")

	require.NoError(t, test.call(t.Context(), token))
	require.Len(t, test.api.recorded(), 1, "an accepted token is served from the cache")
	performed, hits, _ := test.counts()
	require.Equal(t, uint64(1), performed)
	require.Equal(t, uint64(1), hits)
	_, cached := test.reviewer.cache[sha256.Sum256([]byte(token))]
	require.True(t, cached, "the cache is keyed by the token's digest")
}

func TestTokenReviewRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		who     *identity
		header  metadata.MD
		reason  string
		reviews int
	}{
		"not authenticated": {reason: refusedUnauthenticated, reviews: 2},
		"another audience": {
			who: &identity{username: controllerUser, audiences: []string{"another-service"}}, reason: refusedAudience, reviews: 2,
		},
		"no audience": {who: &identity{username: controllerUser}, reason: refusedAudience, reviews: 2},
		"another ServiceAccount": {
			who:    &identity{username: "system:serviceaccount:tenant:intruder", audiences: []string{testAudience}},
			reason: refusedSubject, reviews: 2,
		},
		"no bearer token":     {header: metadata.MD{}, reason: refusedUnauthenticated},
		"another scheme":      {header: metadata.Pairs("authorization", "Basic dXNlcjpwYXNz"), reason: refusedUnauthenticated},
		"two bearer tokens":   {header: metadata.Pairs("authorization", "Bearer a", "authorization", "Bearer b"), reason: refusedUnauthenticated},
		"an oversized token":  {header: metadata.Pairs("authorization", "Bearer "+strings.Repeat("a", maxPresentedTokenBytes+1)), reason: refusedUnauthenticated},
		"an empty bearer":     {header: metadata.Pairs("authorization", "Bearer "), reason: refusedUnauthenticated},
		"a lowercase scheme":  {header: metadata.Pairs("authorization", "bearer abc"), reason: refusedUnauthenticated},
		"a token on its own":  {header: metadata.Pairs("authorization", "abc"), reason: refusedUnauthenticated},
		"no header value set": {header: metadata.Pairs("authorization", ""), reason: refusedUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			test := newReviewerTest(t)
			token := serviceAccountToken(test.clock.Now().Add(time.Hour))
			if tc.who != nil {
				test.api.accept(token, *tc.who)
			}
			header := tc.header
			if header == nil {
				header = metadata.Pairs("authorization", "Bearer "+token)
			}
			for range 2 {
				err := test.reviewer.authenticate(t.Context(), header)
				require.Error(t, err)
				require.NotErrorIs(t, err, storagev1.ErrUnavailable, "a decision is not an outage")
				require.Equal(t, tc.reason, refusalReason(t, err))
				require.NotContains(t, err.Error(), token)
			}
			require.Len(t, test.api.recorded(), tc.reviews, "a refused token is reviewed again")
			_, _, refusals := test.counts()
			require.Equal(t, uint64(2), refusals[tc.reason])
			require.NotContains(t, test.logs.String(), token)
		})
	}
}

func TestTokenReviewWithoutADecisionIsUnavailable(t *testing.T) {
	redirected := make(chan struct{}, 1)
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected <- struct{}{} }))
	t.Cleanup(elsewhere.Close)
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, http.StatusText(code), code) }
	}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		setup  func(t *testing.T, test *reviewerTest)
	}{
		"an internal error":          {answer: status(http.StatusInternalServerError)},
		"an unavailable server":      {answer: status(http.StatusServiceUnavailable)},
		"throttling":                 {answer: status(http.StatusTooManyRequests)},
		"an unauthenticated adapter": {answer: status(http.StatusUnauthorized)},
		"a forbidden review":         {answer: status(http.StatusForbidden)},
		"no TokenReview API":         {answer: status(http.StatusNotFound)},
		"a redirect": {answer: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+tokenReviewPath, http.StatusTemporaryRedirect)
		}},
		"invalid JSON": {answer: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("{not json"))
		}},
		"another kind": {answer: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":{"authenticated":true}}`))
		}},
		"no status": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q}`, tokenReviewAPIVersion, tokenReviewKind)
		}},
		"a null status": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"status":null}`, tokenReviewAPIVersion, tokenReviewKind)
		}},
		"an oversized answer": {answer: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"status":{"authenticated":true},"padding":"%s"}`,
				tokenReviewAPIVersion, tokenReviewKind, strings.Repeat("x", maxTokenReviewResponseBytes))
		}},
		"a slow answer": {setup: func(t *testing.T, test *reviewerTest) {
			test.reviewer.timeout = 100 * time.Millisecond
			test.reviewer.useRootCAs(certPool(t, test.api.server.Certificate()))
			release := make(chan struct{})
			test.api.mu.Lock()
			test.api.hold = release
			test.api.mu.Unlock()
			t.Cleanup(func() { close(release) })
		}},
		"an unreachable server": {setup: func(t *testing.T, test *reviewerTest) {
			closed := httptest.NewTLSServer(http.NotFoundHandler())
			closed.Close()
			test.reviewer.server = closed.URL
		}},
		"an untrusted server": {setup: func(_ *testing.T, test *reviewerTest) {
			test.reviewer.useRootCAs(x509.NewCertPool())
		}},
		"no adapter token": {setup: func(t *testing.T, test *reviewerTest) {
			require.NoError(t, os.Remove(test.api.tokenFile))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			test := newReviewerTest(t)
			token := serviceAccountToken(test.clock.Now().Add(time.Hour))
			test.api.accept(token, identity{username: controllerUser, audiences: []string{testAudience}})
			test.api.setAnswer(tc.answer)
			if tc.setup != nil {
				tc.setup(t, test)
			}

			err := test.call(t.Context(), token)
			require.ErrorIs(t, err, storagev1.ErrUnavailable)
			require.Equal(t, refusedUnavailable, refusalReason(t, err))
			require.NotContains(t, err.Error(), token)
			require.NotContains(t, err.Error(), firstAdapterAuth)
			require.Empty(t, test.reviewer.cache, "a review without a decision is not cached")
			_, _, refusals := test.counts()
			require.Equal(t, uint64(1), refusals[refusedUnavailable])
			select {
			case <-redirected:
				t.Fatal("the reviewer followed a redirect")
			default:
			}
			logs := test.logs.String()
			require.Contains(t, logs, "cannot review ServiceAccount tokens")
			require.NotContains(t, logs, token)
			require.NotContains(t, logs, firstAdapterAuth)
		})
	}

	test := newReviewerTest(t)
	token := serviceAccountToken(test.clock.Now().Add(time.Hour))
	test.api.accept(token, identity{username: controllerUser, audiences: []string{testAudience}})
	test.api.setAnswer(status(http.StatusServiceUnavailable))
	require.ErrorIs(t, test.call(t.Context(), token), storagev1.ErrUnavailable)
	require.ErrorIs(t, test.call(t.Context(), token), storagev1.ErrUnavailable)
	require.Equal(t, 1, strings.Count(test.logs.String(), "level=ERROR"), "a run of failures is logged as an error once")
	test.api.setAnswer(nil)
	require.NoError(t, test.call(t.Context(), token))
	require.Len(t, test.api.recorded(), 3)
	require.Contains(t, test.logs.String(), "reviews ServiceAccount tokens again")
}

func TestTokenReviewCacheEndsAtTheTokenExpiry(t *testing.T) {
	test := newReviewerTest(t)
	who := identity{username: controllerUser, audiences: []string{testAudience}}

	shortLived := serviceAccountToken(test.clock.Now().Add(30 * time.Second))
	test.api.accept(shortLived, who)
	require.NoError(t, test.call(t.Context(), shortLived))
	test.clock.advance(29 * time.Second)
	require.NoError(t, test.call(t.Context(), shortLived))
	require.Len(t, test.api.recorded(), 1, "the token is cached until it expires")
	test.clock.advance(2 * time.Second)
	test.api.forget(shortLived)
	err := test.call(t.Context(), shortLived)
	require.Equal(t, refusedUnauthenticated, refusalReason(t, err), "an expired token is reviewed again, not served from the cache")
	require.Len(t, test.api.recorded(), 2)

	longLived := serviceAccountToken(test.clock.Now().Add(24 * time.Hour))
	test.api.accept(longLived, who)
	require.NoError(t, test.call(t.Context(), longLived))
	test.clock.advance(DefaultServiceAccountTokenCacheTTL - time.Second)
	require.NoError(t, test.call(t.Context(), longLived))
	require.Len(t, test.api.recorded(), 3, "a token is cached for CacheTTL")
	test.clock.advance(2 * time.Second)
	require.NoError(t, test.call(t.Context(), longLived))
	require.Len(t, test.api.recorded(), 4, "the cache entry ends after CacheTTL")

	expired := serviceAccountToken(test.clock.Now().Add(-time.Minute))
	for _, token := range []string{expired, "opaque-token", jwtWithClaims(map[string]any{"exp": "tomorrow"})} {
		test.api.accept(token, who)
		before := len(test.api.recorded())
		require.NoError(t, test.call(t.Context(), token))
		require.NoError(t, test.call(t.Context(), token))
		require.Len(t, test.api.recorded(), before+2, "a token without a readable future expiry is not cached")
	}
}

func TestTokenReviewCacheIsBounded(t *testing.T) {
	test := newReviewerTest(t)
	test.reviewer.cacheSize = 3
	who := identity{username: controllerUser, audiences: []string{testAudience}}
	token := func(lifetime time.Duration) string {
		value := serviceAccountToken(test.clock.Now().Add(lifetime))
		test.api.accept(value, who)
		return value
	}
	reviewed := func(t *testing.T, value string, want bool) {
		t.Helper()
		before := len(test.api.recorded())
		require.NoError(t, test.call(t.Context(), value))
		require.Equal(t, want, len(test.api.recorded()) > before)
		require.LessOrEqual(t, len(test.reviewer.cache), 3)
	}

	a, b, c, d := token(time.Hour), token(time.Hour), token(time.Hour), token(time.Hour)
	for _, value := range []string{a, b, c, d} {
		reviewed(t, value, true)
	}
	for _, value := range []string{b, c, d} {
		reviewed(t, value, false)
	}
	reviewed(t, a, true)
	reviewed(t, c, false)
	reviewed(t, b, true)

	test.reviewer.mu.Lock()
	clear(test.reviewer.cache)
	test.reviewer.mu.Unlock()
	older, shortLived, newer := token(time.Hour), token(10*time.Second), token(time.Hour)
	for _, value := range []string{older, shortLived, newer} {
		reviewed(t, value, true)
	}
	test.clock.advance(11 * time.Second)
	reviewed(t, token(time.Hour), true)
	reviewed(t, older, false)
	reviewed(t, newer, false)
}

func TestTokenReviewCollapsesConcurrentCalls(t *testing.T) {
	test := newReviewerTest(t)
	test.reviewer.timeout = time.Minute
	test.reviewer.useRootCAs(certPool(t, test.api.server.Certificate()))
	token := serviceAccountToken(test.clock.Now().Add(time.Hour))
	test.api.accept(token, identity{username: controllerUser, audiences: []string{testAudience}})
	release := make(chan struct{})
	test.api.mu.Lock()
	test.api.hold = release
	test.api.mu.Unlock()

	const callers = 16
	results := make(chan error, callers)
	for range callers {
		go func() { results <- test.call(context.Background(), token) }()
	}
	impatient, cancel := context.WithCancel(t.Context())
	abandoned := make(chan error, 1)
	go func() { abandoned <- test.call(impatient, token) }()
	key := sha256.Sum256([]byte(token))
	require.Eventually(t, func() bool {
		test.reviewer.mu.Lock()
		defer test.reviewer.mu.Unlock()
		review := test.reviewer.pending[key]
		return review != nil && review.joined == callers+1
	}, 5*time.Second, 5*time.Millisecond, "every call waits for the review in flight")
	cancel()
	err := <-abandoned
	require.ErrorIs(t, err, storagev1.ErrUnavailable, "a call that ends before the review finishes is refused as unavailable")

	close(release)
	for range callers {
		require.NoError(t, <-results)
	}
	require.Len(t, test.api.recorded(), 1, "the calls shared one review")
	performed, _, _ := test.counts()
	require.Equal(t, uint64(1), performed)
}

func TestTokenReviewBoundsReviewsInFlight(t *testing.T) {
	test := newReviewerTest(t)
	test.reviewer.timeout = time.Minute
	test.reviewer.useRootCAs(certPool(t, test.api.server.Certificate()))
	test.reviewer.maxPending = 2
	release := make(chan struct{})
	test.api.mu.Lock()
	test.api.hold = release
	test.api.mu.Unlock()

	tokens := make([]string, 3)
	for i := range tokens {
		tokens[i] = serviceAccountToken(test.clock.Now().Add(time.Hour + time.Duration(i)*time.Minute))
		test.api.accept(tokens[i], identity{username: controllerUser, audiences: []string{testAudience}})
	}
	results := make(chan error, 3)
	for _, token := range tokens[:2] {
		go func() { results <- test.call(context.Background(), token) }()
	}
	require.Eventually(t, func() bool {
		test.reviewer.mu.Lock()
		defer test.reviewer.mu.Unlock()
		return len(test.reviewer.pending) == 2
	}, 5*time.Second, 5*time.Millisecond)

	err := test.call(context.Background(), tokens[2])
	require.ErrorIs(t, err, storagev1.ErrUnavailable, "a token beyond the bound is refused before it is reviewed")
	go func() { results <- test.call(context.Background(), tokens[0]) }()
	require.Eventually(t, func() bool {
		test.reviewer.mu.Lock()
		defer test.reviewer.mu.Unlock()
		review := test.reviewer.pending[sha256.Sum256([]byte(tokens[0]))]
		return review != nil && review.joined == 2
	}, 5*time.Second, 5*time.Millisecond, "a call joins a review already in flight")

	close(release)
	for range 3 {
		require.NoError(t, <-results)
	}
	require.Len(t, test.api.recorded(), 2, "the refused token was never sent for review")
	require.NoError(t, test.call(context.Background(), tokens[2]), "the bound frees once reviews finish")
}

func TestTokenReviewRereadsTheAdapterToken(t *testing.T) {
	test := newReviewerTest(t)
	who := identity{username: controllerUser, audiences: []string{testAudience}}
	first, second := serviceAccountToken(test.clock.Now().Add(time.Hour)), serviceAccountToken(test.clock.Now().Add(time.Hour))
	test.api.accept(first, who)
	test.api.accept(second, who)
	require.NoError(t, test.call(t.Context(), first))

	require.NoError(t, os.WriteFile(test.api.tokenFile, []byte("adapter-token-2"), 0o600))
	test.api.mu.Lock()
	test.api.adapterToken = "adapter-token-2"
	test.api.mu.Unlock()
	require.NoError(t, test.call(t.Context(), second))

	reviews := test.api.recorded()
	require.Len(t, reviews, 2)
	require.Equal(t, "Bearer "+firstAdapterAuth, reviews[0].authorization)
	require.Equal(t, "Bearer adapter-token-2", reviews[1].authorization)
}

func TestInClusterServer(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	server, err := inClusterServer()
	require.NoError(t, err)
	require.Equal(t, "https://10.0.0.1:443", server)

	t.Setenv("KUBERNETES_SERVICE_HOST", "fd00::1")
	server, err = inClusterServer()
	require.NoError(t, err)
	require.Equal(t, "https://[fd00::1]:443", server)

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	_, err = inClusterServer()
	require.Error(t, err)
}

func TestNewTokenReviewerChecksItsConfiguration(t *testing.T) {
	api := newFakeAPIServer(t)
	config := *(&ServiceAccountTokens{Audiences: []string{testAudience}, AllowedServiceAccounts: []string{controllerUser}}).applyDefaults()
	for name, edit := range map[string]func(*testing.T, *kubernetesAPI){
		"no API server": func(_ *testing.T, k *kubernetesAPI) {
			k.server = func() (string, error) { return "", errors.New("unknown") }
		},
		"a plain http URL": func(_ *testing.T, k *kubernetesAPI) {
			k.server = func() (string, error) { return "http://127.0.0.1:6443", nil }
		},
		"no adapter token": func(t *testing.T, k *kubernetesAPI) { k.tokenFile = filepath.Join(t.TempDir(), "token") },
		"an empty token": func(t *testing.T, k *kubernetesAPI) {
			k.tokenFile = filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(k.tokenFile, []byte(" \n"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			located := api.api()
			edit(t, &located)
			_, err := newTokenReviewer(config, located, newMetrics(), slog.Default())
			require.Error(t, err)
		})
	}
}

func TestServiceAccountTokensValidation(t *testing.T) {
	valid := func() ServiceAccountTokens {
		return ServiceAccountTokens{Audiences: []string{testAudience}, AllowedServiceAccounts: []string{controllerUser}}
	}
	for _, username := range []string{controllerUser, "system:serviceaccount:a:b", "system:serviceaccount:orka-1:sa.with.dots"} {
		config := valid()
		config.AllowedServiceAccounts = []string{username}
		require.Empty(t, config.applyDefaults().validate(), username)
	}
	require.Equal(t, DefaultServiceAccountTokenCacheTTL, valid().applyDefaults().CacheTTL)

	for name, edit := range map[string]func(*ServiceAccountTokens){
		"no audience":          func(c *ServiceAccountTokens) { c.Audiences = nil },
		"an empty audience":    func(c *ServiceAccountTokens) { c.Audiences = []string{testAudience, ""} },
		"no ServiceAccount":    func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = nil },
		"a bare name":          func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"orka-controller-manager"} },
		"a user":               func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:anonymous"} },
		"no namespace":         func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount::name"} },
		"no name":              func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount:ns:"} },
		"an extra segment":     func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount:ns:name:x"} },
		"uppercase":            func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount:NS:name"} },
		"a dotted namespace":   func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount:a.b:name"} },
		"a leading hyphen":     func(c *ServiceAccountTokens) { c.AllowedServiceAccounts = []string{"system:serviceaccount:-ns:name"} },
		"a negative TTL":       func(c *ServiceAccountTokens) { c.CacheTTL = -time.Second },
		"a TTL over the bound": func(c *ServiceAccountTokens) { c.CacheTTL = MaxServiceAccountTokenCacheTTL + time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			config := valid()
			edit(&config)
			require.NotEmpty(t, config.applyDefaults().validate())
		})
	}
}

func TestTokenExpiry(t *testing.T) {
	expires := time.Unix(1_900_000_000, 0)
	got, ok := tokenExpiry(serviceAccountToken(expires))
	require.True(t, ok)
	require.True(t, got.Equal(expires))

	got, ok = tokenExpiry(jwtWithClaims(map[string]any{"exp": 1_900_000_000.5}))
	require.True(t, ok)
	require.True(t, got.Equal(expires.Add(500*time.Millisecond)))

	got, ok = tokenExpiry(jwtWithClaims(map[string]any{"sub": "no-expiry"}))
	require.True(t, ok)
	require.True(t, got.IsZero(), "a JWT without exp has no expiry")

	got, ok = tokenExpiry(jwtWithClaims(map[string]any{"exp": 1e300}))
	require.True(t, ok)
	require.True(t, got.After(expires), "a distant expiry stays in the future")

	for _, token := range []string{
		"opaque", "a.b", "a.b.c.d.e", "header.!!!.signature",
		jwtWithClaims(map[string]any{"exp": "1900000000"}),
		"e30." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".sig",
	} {
		_, ok := tokenExpiry(token)
		require.False(t, ok, token)
	}
}

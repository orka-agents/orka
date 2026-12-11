package adapterkit_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/adapterkit"
)

const controllerAccount = "system:serviceaccount:orka-system:orka-controller-manager"

type tokenReviewAPI struct {
	url       string
	caFile    string
	tokenFile string
	down      atomic.Bool
	reviews   atomic.Int32

	mu       sync.Mutex
	users    map[string]string
	held     string
	reviewed func()
	release  chan struct{}
}

func (a *tokenReviewAPI) hold(token string) (reviewed <-chan struct{}, release func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	signal := make(chan struct{})
	a.held, a.reviewed, a.release = token, sync.OnceFunc(func() { close(signal) }), make(chan struct{})
	held := a.release
	return signal, sync.OnceFunc(func() { close(held) })
}

func newTokenReviewAPI(t *testing.T) *tokenReviewAPI {
	t.Helper()
	api := &tokenReviewAPI{users: map[string]string{}}
	server := httptest.NewTLSServer(http.HandlerFunc(api.serve))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	api.url, api.caFile, api.tokenFile = server.URL, filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	writeFile(t, api.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	writeFile(t, api.tokenFile, []byte("adapter-own-token\n"))
	return api
}

func (a *tokenReviewAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.reviews.Add(1)
	if a.down.Load() {
		http.Error(w, "etcdserver: request timed out", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" || r.Header.Get("Authorization") != "Bearer adapter-own-token" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var review struct {
		Spec struct {
			Token     string   `json:"token"`
			Audiences []string `json:"audiences"`
		} `json:"spec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	username, ok := a.users[review.Spec.Token]
	held, reviewed, release := review.Spec.Token == a.held, a.reviewed, a.release
	a.mu.Unlock()
	if held {
		reviewed()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	status := map[string]any{"authenticated": false}
	if ok {
		status = map[string]any{"authenticated": true, "audiences": review.Spec.Audiences, "user": map[string]any{"username": username}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "spec": review.Spec, "status": status,
	})
}

func (a *tokenReviewAPI) issue(username string) string {
	claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "sub": username, "jti": randomHex(8)})
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"RS256"}`)) + "." + encode(claims) + "." + encode([]byte("signature"))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.users[token] = username
	return token
}

func (f *fixture) serviceAccountConfig(t *testing.T, api *tokenReviewAPI, provider storagev1.ArtifactProvider) adapterkit.Config {
	t.Helper()
	t.Cleanup(adapterkit.SetKubernetesAPI(api.url, api.caFile, api.tokenFile))
	config := f.bearerConfig(provider)
	config.BearerTokenDir = ""
	config.ServiceAccountTokens = &adapterkit.ServiceAccountTokens{
		Audiences: []string{serverName}, AllowedServiceAccounts: []string{controllerAccount},
	}
	return config
}

func TestServeAuthenticatesServiceAccountTokens(t *testing.T) {
	api := newTokenReviewAPI(t)
	f := newFixture(t)
	provider := newMemoryArtifacts()
	running := start(t, f, f.serviceAccountConfig(t, api, provider))
	ctx := t.Context()
	owner := storagev1.ArtifactOwner{Namespace: "tenant-a", TaskName: "task-1"}

	token := api.issue(controllerAccount)
	client := bind(t, running.dial(t, nil, newTokenSource(token)))
	require.NoError(t, client.SaveArtifact(ctx, storagev1.SaveArtifactRequest{
		Owner: owner, Filename: "report.txt", ContentType: "text/plain", Data: []byte("report")}))
	got, _, err := client.GetArtifact(ctx, storagev1.ArtifactKey{Owner: owner, Filename: "report.txt"})
	require.NoError(t, err)
	require.Equal(t, []byte("report"), got)
	require.Equal(t, int32(1), api.reviews.Load(), "the accepted token is served from the cache")

	for name, refused := range map[string]string{
		"a token the API server does not accept": "not-a-service-account-token",
		"a token of another ServiceAccount":      api.issue("system:serviceaccount:tenant-a:intruder"),
	} {
		err := wire.NewClient(running.dial(t, nil, newTokenSource(refused)), wire.ClientConfig{}).HealthCheck(ctx)
		require.ErrorIs(t, err, storagev1.ErrUnauthenticated, name)
	}

	api.down.Store(true)
	require.NoError(t, client.HealthCheck(ctx), "a cached token needs no review")
	fresh := api.issue(controllerAccount)
	freshClient := wire.NewClient(running.dial(t, nil, newTokenSource(fresh)), wire.ClientConfig{Dataset: provider.dataset})
	request := storagev1.SaveArtifactRequest{Owner: owner, Filename: "retried.txt", Data: []byte("retried")}
	err = freshClient.SaveArtifact(ctx, request)
	require.ErrorIs(t, err, storagev1.ErrUnavailable)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, "a call refused before the provider ran committed nothing")
	_, _, err = client.GetArtifact(ctx, storagev1.ArtifactKey{Owner: owner, Filename: "retried.txt"})
	require.ErrorIs(t, err, storagev1.ErrNotFound, "the provider never ran")

	api.down.Store(false)
	require.NoError(t, freshClient.SaveArtifact(ctx, request), "the retry is reviewed and accepted")

	_, metrics := running.get(t, "/metrics")
	for _, line := range []string{
		`orka_storage_server_requests_total{method="SaveArtifact",code="Unavailable",reason="UNAVAILABLE"} 1`,
		`orka_storage_server_requests_total{method="HealthCheck",code="Unauthenticated",reason="UNAUTHENTICATED"} 2`,
		fmt.Sprintf("orka_storage_server_token_reviews_total %d", api.reviews.Load()),
		`orka_storage_server_token_refusals_total{reason="unauthenticated"} 1`,
		`orka_storage_server_token_refusals_total{reason="subject"} 1`,
		`orka_storage_server_token_refusals_total{reason="unavailable"} 1`,
		`orka_storage_server_token_refusals_total{reason="audience"} 0`,
		`orka_storage_server_credential_reloads_total{credential="kubernetes-ca",result="success"} 1`,
	} {
		require.Contains(t, metrics, line)
	}
	require.Regexp(t, `orka_storage_server_token_review_cache_hits_total [1-9]`, metrics)
	for _, secret := range []string{token, fresh, "adapter-own-token"} {
		require.NotContains(t, metrics, secret)
	}
}

type contextToken struct{}

type tokenFromContext struct{}

func (tokenFromContext) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	token, _ := ctx.Value(contextToken{}).(string)
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (tokenFromContext) RequireTransportSecurity() bool { return true }

func TestServeKeepsAConnectionResponsiveWhileATokenIsReviewed(t *testing.T) {
	api := newTokenReviewAPI(t)
	f := newFixture(t)
	running := start(t, f, f.serviceAccountConfig(t, api, newMemoryArtifacts()))
	client := wire.NewClient(running.dial(t, nil, tokenFromContext{}), wire.ClientConfig{})
	cached := api.issue(controllerAccount)
	require.NoError(t, client.HealthCheck(context.WithValue(t.Context(), contextToken{}, cached)))

	slow := api.issue(controllerAccount)
	reviewed, release := api.hold(slow)
	defer release()
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- client.HealthCheck(context.WithValue(t.Context(), contextToken{}, slow))
	}()
	select {
	case <-reviewed:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow token was never reviewed")
	}

	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), contextToken{}, cached), 2*time.Second)
	defer cancel()
	require.NoError(t, client.HealthCheck(ctx), "a call with a cached token waits for no other call's review")

	release()
	require.NoError(t, <-slowDone, "the slow token is accepted once its review answers")
}

func TestServeRequiresCertificateAndServiceAccountToken(t *testing.T) {
	api := newTokenReviewAPI(t)
	f := newFixture(t)
	config := f.serviceAccountConfig(t, api, newMemoryArtifacts())
	config.ClientCAFile, config.AllowedClientURIs = f.caFile, []string{f.clientURI}
	running := start(t, f, config)
	allowed := f.clientCA.clientCertificate(t, f.clientURI)
	token := api.issue(controllerAccount)

	require.NoError(t, wire.NewClient(running.dial(t, allowed, newTokenSource(token)), wire.ClientConfig{}).HealthCheck(t.Context()))
	err := wire.NewClient(running.dial(t, allowed, nil), wire.ClientConfig{}).HealthCheck(t.Context())
	require.ErrorIs(t, err, storagev1.ErrUnauthenticated, "a certificate without a token is refused")
	err = wire.NewClient(running.dial(t, allowed, newTokenSource("unknown")), wire.ClientConfig{}).HealthCheck(t.Context())
	require.ErrorIs(t, err, storagev1.ErrUnauthenticated)

	reviews := api.reviews.Load()
	other := f.clientCA.clientCertificate(t, "spiffe://orka.test/ns/tenant/sa/other")
	err = wire.NewClient(running.dial(t, other, newTokenSource(api.issue(controllerAccount))), wire.ClientConfig{}).HealthCheck(t.Context())
	require.ErrorIs(t, err, storagev1.ErrUnauthenticated)
	require.Equal(t, reviews, api.reviews.Load(), "a call refused for its certificate is not reviewed")
}

func TestServeReloadsTheKubernetesCABundle(t *testing.T) {
	api := newTokenReviewAPI(t)
	f := newFixture(t)
	running := start(t, f, f.serviceAccountConfig(t, api, newMemoryArtifacts()))
	require.NoError(t, wire.NewClient(running.dial(t, nil, newTokenSource(api.issue(controllerAccount))), wire.ClientConfig{}).HealthCheck(t.Context()))

	writeFile(t, api.caFile, f.serverCA.pem)
	require.Eventually(t, func() bool {
		_, metrics := running.get(t, "/metrics")
		return strings.Contains(metrics, `orka_storage_server_credential_reloads_total{credential="kubernetes-ca",result="success"} 2`)
	}, 5*time.Second, 10*time.Millisecond)
	err := wire.NewClient(running.dial(t, nil, newTokenSource(api.issue(controllerAccount))), wire.ClientConfig{}).HealthCheck(t.Context())
	require.ErrorIs(t, err, storagev1.ErrUnavailable, "the API server's certificate no longer chains to the bundle")
}

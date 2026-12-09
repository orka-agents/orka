package adapterkit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/metadata"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	DefaultServiceAccountTokenCacheTTL = time.Minute
	MaxServiceAccountTokenCacheTTL     = 10 * time.Minute
)

type ServiceAccountTokens struct {
	Audiences              []string
	AllowedServiceAccounts []string
	CacheTTL               time.Duration
}

func (s ServiceAccountTokens) applyDefaults() *ServiceAccountTokens {
	tokens := s
	tokens.Audiences = slices.Clone(s.Audiences)
	tokens.AllowedServiceAccounts = slices.Clone(s.AllowedServiceAccounts)
	if tokens.CacheTTL == 0 {
		tokens.CacheTTL = DefaultServiceAccountTokenCacheTTL
	}
	return &tokens
}

func (s *ServiceAccountTokens) validate() []error {
	var problems []error
	if len(s.Audiences) == 0 {
		problems = append(problems, errors.New("ServiceAccount token authentication requires at least one audience"))
	}
	if slices.Contains(s.Audiences, "") {
		problems = append(problems, errors.New("a ServiceAccount token audience must not be empty"))
	}
	if len(s.AllowedServiceAccounts) == 0 {
		problems = append(problems, errors.New("ServiceAccount token authentication requires at least one allowed ServiceAccount"))
	}
	for _, username := range s.AllowedServiceAccounts {
		if !isServiceAccountUsername(username) {
			problems = append(problems, fmt.Errorf("allowed ServiceAccount %q is not of the form system:serviceaccount:<namespace>:<name>", username))
		}
	}
	if s.CacheTTL < 0 || s.CacheTTL > MaxServiceAccountTokenCacheTTL {
		problems = append(problems, fmt.Errorf("the ServiceAccount token cache TTL must be between zero and %s", MaxServiceAccountTokenCacheTTL))
	}
	return problems
}

func isServiceAccountUsername(username string) bool {
	rest, ok := strings.CutPrefix(username, "system:serviceaccount:")
	if !ok {
		return false
	}
	namespace, name, ok := strings.Cut(rest, ":")
	return ok && isDNSName(namespace, 63, false) && isDNSName(name, 253, true)
}

func isDNSName(value string, limit int, dots bool) bool {
	if value == "" || len(value) > limit {
		return false
	}
	labels := []string{value}
	if dots {
		labels = strings.Split(value, ".")
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

type kubernetesAPI struct {
	server    func() (string, error)
	caFile    string
	tokenFile string
}

var inCluster = kubernetesAPI{
	server:    inClusterServer,
	caFile:    "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
	tokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
}

func inClusterServer() (string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return "", errors.New("the Kubernetes API server is unknown: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are unset outside a Pod")
	}
	return "https://" + net.JoinHostPort(host, port), nil
}

const (
	tokenReviewTimeout          = 5 * time.Second
	tokenReviewCacheSize        = 1024
	maxPendingTokenReviews      = 64
	maxPresentedTokenBytes      = 16 << 10
	maxTokenReviewResponseBytes = 1 << 20
	tokenReviewPath             = "/apis/authentication.k8s.io/v1/tokenreviews"
	tokenReviewAPIVersion       = "authentication.k8s.io/v1"
	tokenReviewKind             = "TokenReview"
)

const (
	refusedUnauthenticated = "unauthenticated"
	refusedAudience        = "audience"
	refusedSubject         = "subject"
	refusedUnavailable     = "unavailable"
)

var tokenRefusalReasons = []string{refusedAudience, refusedSubject, refusedUnauthenticated, refusedUnavailable}

type tokenRefusal struct {
	reason string
	detail string
}

func (e *tokenRefusal) Error() string {
	return "ServiceAccount token authentication refused the call: " + e.detail
}

func (e *tokenRefusal) Unwrap() error {
	if e.reason == refusedUnavailable {
		return storagev1.ErrUnavailable
	}
	return nil
}

type tokenReviewer struct {
	config     ServiceAccountTokens
	server     string
	caFile     string
	tokenFile  string
	metrics    *metrics
	logger     *slog.Logger
	now        func() time.Time
	timeout    time.Duration
	cacheSize  int
	maxPending int

	client atomic.Pointer[http.Client]

	mu       sync.Mutex
	cache    map[[sha256.Size]byte]cachedReview
	sequence uint64
	pending  map[[sha256.Size]byte]*pendingReview
	failing  bool
}

type cachedReview struct {
	added   uint64
	expires time.Time
}

type pendingReview struct {
	done   chan struct{}
	err    error
	joined int
}

func newTokenReviewer(config ServiceAccountTokens, api kubernetesAPI, metrics *metrics, logger *slog.Logger) (*tokenReviewer, error) {
	server, err := api.server()
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(server)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.New("the Kubernetes API server address is not an https URL")
	}
	r := &tokenReviewer{
		config: config, server: strings.TrimSuffix(server, "/"), caFile: api.caFile, tokenFile: api.tokenFile,
		metrics: metrics, logger: logger, now: time.Now, timeout: tokenReviewTimeout, cacheSize: tokenReviewCacheSize,
		maxPending: maxPendingTokenReviews,
		cache:      map[[sha256.Size]byte]cachedReview{}, pending: map[[sha256.Size]byte]*pendingReview{},
	}
	if _, err := r.adapterToken(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *tokenReviewer) useRootCAs(roots *x509.CertPool) {
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: r.timeout,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout:       r.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if previous := r.client.Swap(client); previous != nil {
		previous.CloseIdleConnections()
	}
}

func (r *tokenReviewer) authenticateWithoutWaiting(header metadata.MD) (bool, error) {
	token, err := presentedToken(header)
	if err != nil {
		r.metrics.tokenRefused(refusedUnauthenticated)
		return true, err
	}
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	hit := r.cachedLocked(key)
	r.mu.Unlock()
	if hit {
		r.metrics.tokenCacheHit()
	}
	return hit, nil
}

func (r *tokenReviewer) cachedLocked(key [sha256.Size]byte) bool {
	entry, ok := r.cache[key]
	if !ok {
		return false
	}
	if r.now().Before(entry.expires) {
		return true
	}
	delete(r.cache, key)
	return false
}

func (r *tokenReviewer) authenticate(ctx context.Context, header metadata.MD) error {
	token, err := presentedToken(header)
	if err != nil {
		r.metrics.tokenRefused(refusedUnauthenticated)
		return err
	}
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	if r.cachedLocked(key) {
		r.mu.Unlock()
		r.metrics.tokenCacheHit()
		return nil
	}
	review, ok := r.pending[key]
	if !ok {
		if len(r.pending) >= r.maxPending {
			r.mu.Unlock()
			r.metrics.tokenRefused(refusedUnavailable)
			return &tokenRefusal{reason: refusedUnavailable, detail: "too many tokens are already under review"}
		}
		review = &pendingReview{done: make(chan struct{})}
		r.pending[key] = review
		go r.run(key, token, review)
	}
	review.joined++
	r.mu.Unlock()

	select {
	case <-review.done:
	case <-ctx.Done():
		r.metrics.tokenRefused(refusedUnavailable)
		return &tokenRefusal{reason: refusedUnavailable, detail: "the call ended before its token was reviewed"}
	}
	if refusal, ok := errors.AsType[*tokenRefusal](review.err); ok {
		r.metrics.tokenRefused(refusal.reason)
	}
	return review.err
}

func presentedToken(header metadata.MD) (string, error) {
	values := header.Get("authorization")
	if len(values) != 1 {
		return "", &tokenRefusal{reason: refusedUnauthenticated, detail: "the call must carry exactly one bearer token"}
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || token == "" {
		return "", &tokenRefusal{reason: refusedUnauthenticated, detail: "the call carries no bearer token"}
	}
	if len(token) > maxPresentedTokenBytes {
		return "", &tokenRefusal{reason: refusedUnauthenticated, detail: "the bearer token is too long"}
	}
	return token, nil
}

func (r *tokenReviewer) run(key [sha256.Size]byte, token string, review *pendingReview) {
	err := r.review(token)
	var ttl time.Duration
	if err == nil {
		ttl = r.cacheTTL(token)
	}
	r.mu.Lock()
	delete(r.pending, key)
	if ttl > 0 {
		r.remember(key, ttl)
	}
	r.mu.Unlock()
	review.err = err
	close(review.done)
}

func (r *tokenReviewer) cacheTTL(token string) time.Duration {
	expiry, ok := tokenExpiry(token)
	if !ok {
		return 0
	}
	if expiry.IsZero() {
		return r.config.CacheTTL
	}
	return min(r.config.CacheTTL, expiry.Sub(r.now()))
}

func tokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, false
	}
	if claims.Exp == nil {
		return time.Time{}, true
	}
	whole, fraction := math.Modf(max(min(*claims.Exp, 1e12), 0))
	return time.Unix(int64(whole), int64(fraction*float64(time.Second))), true
}

func (r *tokenReviewer) remember(key [sha256.Size]byte, ttl time.Duration) {
	now := r.now()
	if _, ok := r.cache[key]; !ok && len(r.cache) >= r.cacheSize {
		for cached, entry := range r.cache {
			if !now.Before(entry.expires) {
				delete(r.cache, cached)
			}
		}
		for len(r.cache) >= r.cacheSize {
			var oldest [sha256.Size]byte
			first := true
			var oldestAdded uint64
			for cached, entry := range r.cache {
				if first || entry.added < oldestAdded {
					oldest, oldestAdded, first = cached, entry.added, false
				}
			}
			delete(r.cache, oldest)
		}
	}
	r.sequence++
	r.cache[key] = cachedReview{added: r.sequence, expires: now.Add(ttl)}
}

type tokenReviewRequest struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Spec       tokenReviewSpec `json:"spec"`
}

type tokenReviewSpec struct {
	Token     string   `json:"token"`
	Audiences []string `json:"audiences"`
}

type tokenReviewResponse struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	Status     *tokenReviewStatus `json:"status"`
}

type tokenReviewStatus struct {
	Authenticated bool     `json:"authenticated"`
	Audiences     []string `json:"audiences"`
	User          struct {
		Username string `json:"username"`
	} `json:"user"`
}

func (r *tokenReviewer) review(token string) error {
	r.metrics.tokenReviewed()
	status, err := r.send(token)
	if err != nil {
		r.setFailing(err)
		return &tokenRefusal{reason: refusedUnavailable, detail: "the token could not be reviewed"}
	}
	r.setFailing(nil)
	switch {
	case !status.Authenticated:
		return &tokenRefusal{reason: refusedUnauthenticated, detail: "the Kubernetes API server did not authenticate the token"}
	case !slices.ContainsFunc(status.Audiences, func(audience string) bool { return slices.Contains(r.config.Audiences, audience) }):
		return &tokenRefusal{reason: refusedAudience, detail: "the token is not issued for this adapter"}
	case !slices.Contains(r.config.AllowedServiceAccounts, status.User.Username):
		r.logger.Debug("storage adapter refused a ServiceAccount that is not allowed", "username", status.User.Username)
		return &tokenRefusal{reason: refusedSubject, detail: "the token's ServiceAccount is not allowed"}
	}
	return nil
}

func (r *tokenReviewer) send(token string) (*tokenReviewStatus, error) {
	client := r.client.Load()
	if client == nil {
		return nil, errors.New("the Kubernetes API server's CA bundle is not loaded")
	}
	adapterToken, err := r.adapterToken()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(tokenReviewRequest{
		APIVersion: tokenReviewAPIVersion, Kind: tokenReviewKind,
		Spec: tokenReviewSpec{Token: token, Audiences: r.config.Audiences},
	})
	if err != nil {
		return nil, errors.New("the review request cannot be encoded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.server+tokenReviewPath, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the review request cannot be built")
	}
	request.Header.Set("Authorization", "Bearer "+adapterToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("the Kubernetes API server cannot be reached: %w", transportCause(err))
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxTokenReviewResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the review response cannot be read: %w", transportCause(err))
	}
	switch response.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusUnauthorized:
		return nil, errors.New("the Kubernetes API server did not authenticate the adapter's own ServiceAccount token")
	case http.StatusForbidden:
		return nil, errors.New("the adapter's ServiceAccount may not create tokenreviews; bind it to system:auth-delegator")
	default:
		return nil, fmt.Errorf("the Kubernetes API server answered %d %s", response.StatusCode, http.StatusText(response.StatusCode))
	}
	if len(raw) > maxTokenReviewResponseBytes {
		return nil, fmt.Errorf("the review response exceeds %d bytes", maxTokenReviewResponseBytes)
	}
	var decoded tokenReviewResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, errors.New("the review response is not valid JSON")
	}
	if decoded.APIVersion != tokenReviewAPIVersion || decoded.Kind != tokenReviewKind {
		return nil, errors.New("the review response is not a TokenReview")
	}
	if decoded.Status == nil {
		return nil, errors.New("the review response has no status")
	}
	return decoded.Status, nil
}

func transportCause(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

func (r *tokenReviewer) adapterToken() (string, error) {
	raw, err := os.ReadFile(r.tokenFile)
	if err != nil {
		return "", fmt.Errorf("the adapter's ServiceAccount token cannot be read: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("the adapter's ServiceAccount token file is empty")
	}
	return token, nil
}

func (r *tokenReviewer) setFailing(err error) {
	r.mu.Lock()
	wasFailing := r.failing
	r.failing = err != nil
	r.mu.Unlock()
	switch {
	case err != nil && !wasFailing:
		r.logger.Error("storage adapter cannot review ServiceAccount tokens; calls whose token is not cached are refused as unavailable",
			"error", err)
	case err != nil:
		r.logger.Debug("storage adapter still cannot review ServiceAccount tokens", "error", err)
	case wasFailing:
		r.logger.Info("storage adapter reviews ServiceAccount tokens again")
	}
}

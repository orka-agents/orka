package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorLastSeenHeartbeatInterval = 15 * time.Minute
	repositoryMonitorDefaultRateLimitBackoff   = time.Minute
	repositoryMonitorMaxRateLimitBackoff       = 15 * time.Minute
	repositoryMonitorPollCacheMaxEntries       = 512
	repositoryMonitorPollCacheMaxBytes         = 32 << 20
	repositoryMonitorPollCacheIdleTTL          = 2 * time.Hour
)

type repositoryMonitorGitHubRead struct {
	operation       string
	requestOverride string
	parseOverride   string
}

var (
	repositoryMonitorPullRequestInventoryRead = repositoryMonitorGitHubRead{operation: "pull request inventory", requestOverride: "pull request inventory request"}
	repositoryMonitorPullRequestRead          = repositoryMonitorGitHubRead{operation: "pull request request", parseOverride: "pull request"}
	repositoryMonitorIssueInventoryRead       = repositoryMonitorGitHubRead{operation: "issue inventory"}
	repositoryMonitorIssueRead                = repositoryMonitorGitHubRead{operation: "issue request"}
)

func (read repositoryMonitorGitHubRead) request() string {
	return firstNonEmptyString(read.requestOverride, read.operation)
}

func (read repositoryMonitorGitHubRead) parsed() string {
	return firstNonEmptyString(read.parseOverride, read.operation)
}

type repositoryMonitorHTTPCacheEntry struct {
	etag       string
	payload    []byte
	lastAccess time.Time
}

type repositoryMonitorPollState struct {
	mu                 sync.Mutex
	httpCache          map[string]repositoryMonitorHTTPCacheEntry
	httpCacheBytes     int
	rateLimitedUntil   map[string]time.Time
	httpCacheMaxBytes  int
	httpCacheMaxCount  int
	httpCacheEntryIdle time.Duration
}

func newRepositoryMonitorPollState() *repositoryMonitorPollState {
	return &repositoryMonitorPollState{
		httpCache:          make(map[string]repositoryMonitorHTTPCacheEntry),
		rateLimitedUntil:   make(map[string]time.Time),
		httpCacheMaxBytes:  repositoryMonitorPollCacheMaxBytes,
		httpCacheMaxCount:  repositoryMonitorPollCacheMaxEntries,
		httpCacheEntryIdle: repositoryMonitorPollCacheIdleTTL,
	}
}

func (r *RepositoryMonitorReconciler) getPollState() *repositoryMonitorPollState {
	r.pollStateOnce.Do(func() {
		r.pollState = newRepositoryMonitorPollState()
	})
	return r.pollState
}

func repositoryMonitorCredentialDigest(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:16])
}

func repositoryMonitorHTTPCacheKey(endpoint, token string) string {
	return endpoint + "|" + repositoryMonitorCredentialDigest(token)
}

func repositoryMonitorRateLimitKey(endpoint, token string) string {
	host := endpoint
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
		host = strings.ToLower(parsed.Host)
	}
	return host + "|" + repositoryMonitorCredentialDigest(token)
}

func (s *repositoryMonitorPollState) cachedResponse(cacheKey string, now time.Time) (string, []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.httpCache[cacheKey]
	if !ok {
		return "", nil, false
	}
	if now.Sub(entry.lastAccess) >= s.httpCacheEntryIdle {
		s.dropCachedResponseLocked(cacheKey)
		return "", nil, false
	}
	entry.lastAccess = now
	s.httpCache[cacheKey] = entry
	return entry.etag, entry.payload, true
}

func (s *repositoryMonitorPollState) storeCachedResponse(cacheKey, etag string, payload []byte, now time.Time) {
	etag = strings.TrimSpace(etag)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropCachedResponseLocked(cacheKey)
	if etag == "" || len(payload) > s.httpCacheMaxBytes {
		return
	}
	s.dropIdleCachedResponsesLocked(now)
	for len(s.httpCache) > 0 && (len(s.httpCache) >= s.httpCacheMaxCount || s.httpCacheBytes+len(payload) > s.httpCacheMaxBytes) {
		s.dropLeastRecentCachedResponseLocked()
	}
	s.httpCache[cacheKey] = repositoryMonitorHTTPCacheEntry{etag: etag, payload: bytes.Clone(payload), lastAccess: now}
	s.httpCacheBytes += len(payload)
}

func (s *repositoryMonitorPollState) dropCachedResponseLocked(cacheKey string) {
	if entry, ok := s.httpCache[cacheKey]; ok {
		s.httpCacheBytes -= len(entry.payload)
		delete(s.httpCache, cacheKey)
	}
}

func (s *repositoryMonitorPollState) dropIdleCachedResponsesLocked(now time.Time) {
	for key, entry := range s.httpCache {
		if now.Sub(entry.lastAccess) >= s.httpCacheEntryIdle {
			s.dropCachedResponseLocked(key)
		}
	}
}

func (s *repositoryMonitorPollState) dropLeastRecentCachedResponseLocked() {
	leastRecentKey := ""
	var leastRecent time.Time
	for key, entry := range s.httpCache {
		if leastRecentKey == "" || entry.lastAccess.Before(leastRecent) {
			leastRecentKey, leastRecent = key, entry.lastAccess
		}
	}
	s.dropCachedResponseLocked(leastRecentKey)
}

func repositoryMonitorRateLimitBackoff(headers http.Header, statusCode int, now time.Time) time.Duration {
	if headers == nil {
		return 0
	}
	rateLimitStatus := statusCode == http.StatusTooManyRequests || statusCode == http.StatusForbidden
	if rawRetry := strings.TrimSpace(headers.Get("Retry-After")); rateLimitStatus && rawRetry != "" {
		if secs, err := strconv.Atoi(rawRetry); err == nil && secs > 0 {
			return min(time.Duration(secs)*time.Second, repositoryMonitorMaxRateLimitBackoff)
		}
		if retryAt, err := http.ParseTime(rawRetry); err == nil && retryAt.After(now) {
			return min(retryAt.Sub(now), repositoryMonitorMaxRateLimitBackoff)
		}
	}
	exhausted := strings.TrimSpace(headers.Get("X-RateLimit-Remaining")) == "0"
	var resetAt time.Time
	if epoch, err := strconv.ParseInt(strings.TrimSpace(headers.Get("X-RateLimit-Reset")), 10, 64); err == nil && epoch > 0 {
		resetAt = time.Unix(epoch, 0)
	}
	untilReset := time.Duration(0)
	if resetAt.After(now) {
		untilReset = min(resetAt.Sub(now), repositoryMonitorMaxRateLimitBackoff)
	}
	if statusCode == http.StatusTooManyRequests || (statusCode == http.StatusForbidden && exhausted) {
		if untilReset > 0 {
			return untilReset
		}
		return repositoryMonitorDefaultRateLimitBackoff
	}
	if exhausted {
		return untilReset
	}
	return 0
}

func (s *repositoryMonitorPollState) recordRateLimit(rateLimitKey string, headers http.Header, statusCode int, now time.Time) time.Duration {
	backoff := repositoryMonitorRateLimitBackoff(headers, statusCode, now)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, until := range s.rateLimitedUntil {
		if !until.After(now) {
			delete(s.rateLimitedUntil, key)
		}
	}
	if until := now.Add(backoff); backoff > 0 && until.After(s.rateLimitedUntil[rateLimitKey]) {
		s.rateLimitedUntil[rateLimitKey] = until
	}
	return backoff
}

func (s *repositoryMonitorPollState) activeBackoff(rateLimitKey string, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, ok := s.rateLimitedUntil[rateLimitKey]; ok && until.After(now) {
		return until.Sub(now)
	}
	return 0
}

func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorGitHubJSON(ctx context.Context, endpoint, token string, read repositoryMonitorGitHubRead, out any) error {
	pollState := r.getPollState()
	rateLimitKey := repositoryMonitorRateLimitKey(endpoint, token)
	if backoff := pollState.activeBackoff(rateLimitKey, time.Now()); backoff > 0 {
		return &repositoryMonitorGitHubAPIError{
			Operation:   read.operation,
			StatusCode:  http.StatusTooManyRequests,
			Body:        fmt.Sprintf("request not sent: rate-limit backoff for this credential is active; retry after %s", backoff.Round(time.Second)),
			RateLimited: true,
			RetryAfter:  backoff,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", strings.Join([]string{bearerAuthScheme, strings.TrimSpace(token)}, " "))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	cacheKey := repositoryMonitorHTTPCacheKey(endpoint, token)
	etag, cachedPayload, cached := pollState.cachedResponse(cacheKey, time.Now())
	if cached {
		req.Header.Set("If-None-Match", etag)
	}

	httpClient := r.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub %s failed: %w", read.request(), err)
	}
	defer resp.Body.Close() //nolint:errcheck

	backoff := pollState.recordRateLimit(rateLimitKey, resp.Header, resp.StatusCode, time.Now())
	if resp.StatusCode == http.StatusNotModified && cached {
		if err := json.Unmarshal(cachedPayload, out); err != nil {
			return fmt.Errorf("failed to parse GitHub %s response: %w", read.parsed(), err)
		}
		return nil
	}

	respBody, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &repositoryMonitorGitHubAPIError{
			Operation:   read.operation,
			StatusCode:  resp.StatusCode,
			Body:        string(respBody),
			RateLimited: resp.StatusCode == http.StatusTooManyRequests || backoff > 0,
			RetryAfter:  backoff,
		}
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("failed to parse GitHub %s response: %w", read.parsed(), err)
	}
	pollState.storeCachedResponse(cacheKey, resp.Header.Get("ETag"), respBody, time.Now())
	return nil
}

func monitorItemMeaningfullyChanged(existing, next *store.MonitorItem) bool {
	if existing == nil || next == nil || !next.UpdatedAt.IsZero() {
		return true
	}
	a := *existing
	b := *next
	a.UpdatedAt = time.Time{}
	b.UpdatedAt = time.Time{}
	a.LastSeenAt = time.Time{}
	b.LastSeenAt = time.Time{}
	if b.Kind != repositoryMonitorPullRequestKind && !b.GitHubUpdatedAt.IsZero() && !a.GitHubUpdatedAt.Equal(b.GitHubUpdatedAt) {
		return true
	}
	a.GitHubUpdatedAt = time.Time{}
	b.GitHubUpdatedAt = time.Time{}
	if a.LabelsJSON == "" {
		a.LabelsJSON = "[]"
	}
	if b.LabelsJSON == "" {
		b.LabelsJSON = "[]"
	}
	return a != b
}

func monitorItemNeedsUpsert(existing, next *store.MonitorItem, now time.Time) bool {
	if existing == nil {
		return true
	}
	if monitorItemMeaningfullyChanged(existing, next) {
		return true
	}
	if existing.LastSeenAt.IsZero() {
		return true
	}
	return now.Sub(existing.LastSeenAt) >= repositoryMonitorLastSeenHeartbeatInterval
}

func indexMonitorItemsByKey(items []store.MonitorItem) map[string]*store.MonitorItem {
	index := make(map[string]*store.MonitorItem, len(items))
	for i := range items {
		index[items[i].ItemKey] = &items[i]
	}
	return index
}

func (r *RepositoryMonitorReconciler) lookupRepositoryMonitorItem(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, kind, itemKey string, listed map[string]*store.MonitorItem) (*store.MonitorItem, error) {
	if item, ok := listed[itemKey]; ok {
		snapshot := *item
		return &snapshot, nil
	}
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, kind, itemKey)
	if errorsIsStoreNotFound(err) {
		return nil, nil
	}
	return item, err
}

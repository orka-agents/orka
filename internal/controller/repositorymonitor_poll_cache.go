package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

const (
	// repositoryMonitorLastSeenHeartbeatInterval bounds how often last_seen_at
	// alone triggers a store write when no meaningful monitor item fields changed.
	repositoryMonitorLastSeenHeartbeatInterval = 15 * time.Minute

	// repositoryMonitorDefaultRateLimitBackoff is used when GitHub signals rate
	// limiting without an explicit Retry-After or X-RateLimit-Reset header.
	repositoryMonitorDefaultRateLimitBackoff = time.Minute

	// repositoryMonitorMaxRateLimitBackoff caps calculated rate-limit backoff.
	repositoryMonitorMaxRateLimitBackoff = 15 * time.Minute

	// repositoryMonitorPollCacheMaxEntries caps in-memory HTTP ETag cache entries.
	repositoryMonitorPollCacheMaxEntries = 512
)

type repositoryMonitorHTTPCacheEntry struct {
	etag       string
	payload    []byte
	cachedAt   time.Time
	lastAccess time.Time
}

type repositoryMonitorRateLimitState struct {
	remaining  int
	resetAt    time.Time
	backoffEnd time.Time
	known      bool
}

// repositoryMonitorPollState holds per-reconciler conditional HTTP (ETag) cache
// and GitHub rate-limit budget state. It is lazily initialized and safe for
// concurrent controller reconciles.
type repositoryMonitorPollState struct {
	mu         sync.Mutex
	httpCache  map[string]repositoryMonitorHTTPCacheEntry
	rateLimits map[string]repositoryMonitorRateLimitState
}

func (r *RepositoryMonitorReconciler) getPollState() *repositoryMonitorPollState {
	r.pollStateOnce.Do(func() {
		r.pollState = &repositoryMonitorPollState{
			httpCache:  make(map[string]repositoryMonitorHTTPCacheEntry),
			rateLimits: make(map[string]repositoryMonitorRateLimitState),
		}
	})
	return r.pollState
}

// repositoryMonitorHTTPCacheKey scopes cached ETag payloads to both the exact
// request URL and a cryptographic digest of the bearer token (never storing
// raw credentials) so distinct credentials never share cached responses.
func repositoryMonitorHTTPCacheKey(endpoint, token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return endpoint + "|anon"
	}
	sum := sha256.Sum256([]byte(trimmed))
	return endpoint + "|" + hex.EncodeToString(sum[:8])
}

func (s *repositoryMonitorPollState) lookupETag(cacheKey string) (string, []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.httpCache[cacheKey]
	if !ok || entry.etag == "" {
		return "", nil, false
	}
	entry.lastAccess = time.Now()
	s.httpCache[cacheKey] = entry
	return entry.etag, entry.payload, true
}

func (s *repositoryMonitorPollState) storeETag(cacheKey, etag string, payload []byte) {
	etag = strings.TrimSpace(etag)
	if etag == "" {
		return
	}
	now := time.Now()
	copied := make([]byte, len(payload))
	copy(copied, payload)

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.httpCache) >= repositoryMonitorPollCacheMaxEntries {
		// Evict oldest-accessed entry to keep memory strictly bounded.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.httpCache {
			if oldestKey == "" || v.lastAccess.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastAccess
			}
		}
		if oldestKey != "" {
			delete(s.httpCache, oldestKey)
		}
	}
	s.httpCache[cacheKey] = repositoryMonitorHTTPCacheEntry{
		etag:       etag,
		payload:    copied,
		cachedAt:   now,
		lastAccess: now,
	}
}

func (s *repositoryMonitorPollState) recordRateLimitHeaders(repoKey string, headers http.Header, statusCode int, now time.Time) time.Duration {
	if headers == nil {
		return 0
	}
	var retryAfter time.Duration
	if rawRetry := strings.TrimSpace(headers.Get("Retry-After")); rawRetry != "" {
		if secs, err := strconv.Atoi(rawRetry); err == nil && secs > 0 {
			retryAfter = time.Duration(secs) * time.Second
		} else if parsedTime, err := http.ParseTime(rawRetry); err == nil && parsedTime.After(now) {
			retryAfter = parsedTime.Sub(now)
		}
	}

	remaining := -1
	if rawRem := strings.TrimSpace(headers.Get("X-RateLimit-Remaining")); rawRem != "" {
		if parsed, err := strconv.Atoi(rawRem); err == nil {
			remaining = parsed
		}
	}
	var resetAt time.Time
	if rawReset := strings.TrimSpace(headers.Get("X-RateLimit-Reset")); rawReset != "" {
		if epoch, err := strconv.ParseInt(rawReset, 10, 64); err == nil && epoch > 0 {
			resetAt = time.Unix(epoch, 0)
		}
	}

	backoff := retryAfter
	if backoff == 0 && (statusCode == http.StatusTooManyRequests || (statusCode == http.StatusForbidden && remaining == 0)) {
		if resetAt.After(now) {
			backoff = resetAt.Sub(now)
		} else {
			backoff = repositoryMonitorDefaultRateLimitBackoff
		}
	} else if backoff == 0 && remaining == 0 && resetAt.After(now) {
		backoff = resetAt.Sub(now)
	}
	backoff = min(backoff, repositoryMonitorMaxRateLimitBackoff)

	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.rateLimits[repoKey]
	if remaining >= 0 {
		state.remaining = remaining
		state.known = true
	}
	if !resetAt.IsZero() {
		state.resetAt = resetAt
	}
	if backoff > 0 {
		end := now.Add(backoff)
		if end.After(state.backoffEnd) {
			state.backoffEnd = end
		}
	}
	s.rateLimits[repoKey] = state
	return backoff
}

func (s *repositoryMonitorPollState) activeBackoff(repoKey string, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.rateLimits[repoKey]
	if !ok {
		return 0
	}
	if state.backoffEnd.After(now) {
		return state.backoffEnd.Sub(now)
	}
	if state.known && state.remaining <= 0 && state.resetAt.After(now) {
		return min(state.resetAt.Sub(now), repositoryMonitorMaxRateLimitBackoff)
	}
	return 0
}

// fetchRepositoryMonitorConditionalJSON performs a conditional GET using
// If-None-Match (ETag) when cached and enforces GitHub rate-limit budgets.
// On HTTP 304, out is decoded from the credential-scoped cached payload so
// callers receive identical data without consuming GitHub REST quota or
// transferring unchanged response bodies.
func (r *RepositoryMonitorReconciler) fetchRepositoryMonitorConditionalJSON(
	ctx context.Context,
	repoKey, endpoint, token, operation string,
	out any,
) error {
	pollState := r.getPollState()
	now := time.Now()
	if backoff := pollState.activeBackoff(repoKey, now); backoff > 0 {
		return &repositoryMonitorGitHubAPIError{
			Operation:   operation,
			StatusCode:  http.StatusTooManyRequests,
			Body:        fmt.Sprintf("local rate-limit budget active; retry after %s", backoff.Round(time.Second)),
			RateLimited: true,
			RetryAfter:  backoff,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	cacheKey := repositoryMonitorHTTPCacheKey(endpoint, token)
	etag, cachedPayload, hasCache := pollState.lookupETag(cacheKey)
	if hasCache {
		req.Header.Set("If-None-Match", etag)
	}

	httpClient := r.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if strings.HasSuffix(operation, " request") {
			return fmt.Errorf("GitHub %s failed: %w", operation, err)
		}
		return fmt.Errorf("GitHub %s request failed: %w", operation, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	backoff := pollState.recordRateLimitHeaders(repoKey, resp.Header, resp.StatusCode, time.Now())

	if resp.StatusCode == http.StatusNotModified && hasCache {
		if err := json.Unmarshal(cachedPayload, out); err != nil {
			return fmt.Errorf("failed to parse cached GitHub %s response: %w", operation, err)
		}
		return nil
	}

	respBody, err := readRepositoryMonitorGitHubResponse(resp.Body, repositoryMonitorGitHubResponseLimit)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			backoff > 0 ||
			strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
			strings.TrimSpace(resp.Header.Get("Retry-After")) != ""
		return &repositoryMonitorGitHubAPIError{
			Operation:   operation,
			StatusCode:  resp.StatusCode,
			Body:        string(respBody),
			RateLimited: rateLimited,
			RetryAfter:  backoff,
		}
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("failed to parse GitHub %s response: %w", operation, err)
	}
	if respETag := resp.Header.Get("ETag"); respETag != "" {
		pollState.storeETag(cacheKey, respETag, respBody)
	}
	return nil
}

// monitorItemMeaningfullyChanged reports whether next differs from existing in
// any durable field other than UpdatedAt and LastSeenAt. When false and
// existing.LastSeenAt is within repositoryMonitorLastSeenHeartbeatInterval,
// callers can skip the no-op UpsertMonitorItem write to eliminate lastSeenAt
// write amplification.
func monitorItemMeaningfullyChanged(existing, next *store.MonitorItem) bool {
	if existing == nil || next == nil {
		return true
	}
	a := *existing
	b := *next
	a.UpdatedAt = time.Time{}
	b.UpdatedAt = time.Time{}
	a.LastSeenAt = time.Time{}
	b.LastSeenAt = time.Time{}
	if !b.GitHubUpdatedAt.IsZero() && !a.GitHubUpdatedAt.Equal(b.GitHubUpdatedAt) {
		return true
	}
	a.GitHubUpdatedAt = time.Time{}
	b.GitHubUpdatedAt = time.Time{}
	// Normalize LabelsJSON default ("[]" vs "") and compare durable fields.
	if a.LabelsJSON == "" {
		a.LabelsJSON = "[]"
	}
	if b.LabelsJSON == "" {
		b.LabelsJSON = "[]"
	}
	return a != b
}

// monitorItemNeedsUpsert returns true if next must be persisted to the store:
// either it is new, its meaningful state changed, or its lastSeenAt heartbeat
// interval has elapsed.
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

// indexMonitorItemsByKey builds an O(1) lookup map from a batch-listed slice of
// MonitorItems so inventory loops avoid N+1 GetMonitorItem queries.
func indexMonitorItemsByKey(items []store.MonitorItem) map[string]*store.MonitorItem {
	index := make(map[string]*store.MonitorItem, len(items))
	for i := range items {
		index[items[i].ItemKey] = &items[i]
	}
	return index
}

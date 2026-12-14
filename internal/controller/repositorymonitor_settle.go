package controller

import (
	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorRunTriggerSettle         = "settle"
	repositoryMonitorSkipReasonSettling       = "settling"
	repositoryMonitorEventItemSkipped         = "item_skipped"
	repositoryMonitorSettleDefaultQuietPeriod = 2 * time.Minute
	repositoryMonitorSettleDefaultGrace       = 10 * time.Minute
	repositoryMonitorSettleDefaultMaxWait     = 45 * time.Minute
	repositoryMonitorSettleTimelinePageLimit  = 10
	repositoryMonitorSettleReviewPageLimit    = 10
	repositoryMonitorSettleEventDeadlineField = "settleDeadline"
)

type repositoryMonitorSettleConfig struct {
	quietPeriod   time.Duration
	reviewerGrace time.Duration
	maxWait       time.Duration
}

func repositoryMonitorSettleConfigFor(monitor *corev1alpha1.RepositoryMonitor) (repositoryMonitorSettleConfig, bool) {
	if monitor == nil || !monitor.Spec.Repair.Enabled || monitor.Spec.Repair.Settle == nil {
		return repositoryMonitorSettleConfig{}, false
	}
	spec := monitor.Spec.Repair.Settle
	config := repositoryMonitorSettleConfig{
		quietPeriod:   repositoryMonitorSettleDuration(spec.QuietPeriod, repositoryMonitorSettleDefaultQuietPeriod),
		reviewerGrace: repositoryMonitorSettleDuration(spec.ReviewerGrace, repositoryMonitorSettleDefaultGrace),
		maxWait:       repositoryMonitorSettleDuration(spec.MaxWait, repositoryMonitorSettleDefaultMaxWait),
	}
	return config, config.maxWait > 0
}

func repositoryMonitorSettleDuration(value *metav1.Duration, fallback time.Duration) time.Duration {
	if value == nil {
		return fallback
	}
	return max(value.Duration, 0)
}

type repositoryMonitorHeadObservation struct {
	pushedAt         time.Time
	pendingChecks    []string
	checksIncomplete bool
	missingReviewers []string
}

type repositoryMonitorSettleState struct {
	settled       bool
	reviewReady   bool
	waiting       string
	deadline      time.Time
	pendingChecks []string
}

func evaluateRepositoryMonitorSettle(config repositoryMonitorSettleConfig, obs repositoryMonitorHeadObservation, now time.Time) repositoryMonitorSettleState {
	if obs.pushedAt.IsZero() {
		return repositoryMonitorSettleState{settled: true, reviewReady: true}
	}
	age := now.Sub(obs.pushedAt)
	if age >= config.maxWait {
		return repositoryMonitorSettleState{settled: true, reviewReady: true, pendingChecks: obs.pendingChecks}
	}
	quietLeft := config.quietPeriod - age
	graceLeft := config.reviewerGrace - age
	waitingForReviewers := len(obs.missingReviewers) > 0 && graceLeft > 0
	waitingForChecks := len(obs.pendingChecks) > 0 || obs.checksIncomplete
	state := repositoryMonitorSettleState{pendingChecks: obs.pendingChecks}
	state.reviewReady = quietLeft <= 0 && !waitingForReviewers
	state.settled = state.reviewReady && !waitingForChecks
	if state.settled {
		return state
	}
	state.deadline = obs.pushedAt.Add(config.maxWait)
	var parts []string
	if quietLeft > 0 {
		parts = append(parts, "a quiet period")
		state.deadline = earlierRepositoryMonitorTime(state.deadline, obs.pushedAt.Add(config.quietPeriod))
	}
	if len(obs.pendingChecks) > 0 {
		parts = append(parts, repositoryMonitorSettleCount(len(obs.pendingChecks), "check"))
	} else if obs.checksIncomplete {
		parts = append(parts, "complete check results")
	}
	if waitingForReviewers {
		parts = append(parts, repositoryMonitorSettleCount(len(obs.missingReviewers), "reviewer"))
		state.deadline = earlierRepositoryMonitorTime(state.deadline, obs.pushedAt.Add(config.reviewerGrace))
	}
	state.waiting = "Waiting for " + strings.Join(parts, " and ")
	return state
}

func earlierRepositoryMonitorTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func repositoryMonitorSettleCount(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

type repositoryMonitorSettleCacheKey struct{}

type repositoryMonitorSettleCache struct {
	mu           sync.Mutex
	pushed       map[string]time.Time
	observations map[string]repositoryMonitorHeadObservation
}

func newRepositoryMonitorSettleCache() *repositoryMonitorSettleCache {
	return &repositoryMonitorSettleCache{pushed: map[string]time.Time{}, observations: map[string]repositoryMonitorHeadObservation{}}
}

func (c *repositoryMonitorSettleCache) observation(key string) (repositoryMonitorHeadObservation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obs, ok := c.observations[key]
	return obs, ok
}

func (c *repositoryMonitorSettleCache) pushTime(key string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pushed, ok := c.pushed[key]
	return pushed, ok
}

func (c *repositoryMonitorSettleCache) store(key string, pushed time.Time, obs *repositoryMonitorHeadObservation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushed[key] = pushed
	if obs != nil {
		c.observations[key] = *obs
	}
}

func withRepositoryMonitorSettleCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(repositoryMonitorSettleCacheKey{}).(*repositoryMonitorSettleCache); ok {
		return ctx
	}
	return context.WithValue(ctx, repositoryMonitorSettleCacheKey{}, newRepositoryMonitorSettleCache())
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSettleState(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (repositoryMonitorSettleState, bool, error) {
	return r.repositoryMonitorSettleStateFor(ctx, monitor, pr, false)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSettleStateFor(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, needPending bool) (repositoryMonitorSettleState, bool, error) {
	config, enabled := repositoryMonitorSettleConfigFor(monitor)
	if !enabled {
		return repositoryMonitorSettleState{}, false, nil
	}
	full, ciOnly, _ := repositoryMonitorPullRequestRepairScope(monitor.Spec, pr)
	if !full && !ciOnly {
		return repositoryMonitorSettleState{}, false, nil
	}
	cache, _ := ctx.Value(repositoryMonitorSettleCacheKey{}).(*repositoryMonitorSettleCache)
	if cache == nil {
		cache = newRepositoryMonitorSettleCache()
	}
	key := fmt.Sprintf("%s|%s|%d|%s", strings.ToLower(strings.TrimSpace(monitor.Spec.RepoURL)), monitor.Name, pr.Number, pr.HeadSHA)
	if obs, ok := cache.observation(key); ok {
		return evaluateRepositoryMonitorSettle(config, obs, time.Now()), true, nil
	}
	endpoint, err := r.repositoryMonitorSettleEndpoint(ctx, monitor)
	if err != nil {
		return repositoryMonitorSettleState{}, true, err
	}
	pushed, known := cache.pushTime(key)
	if !known {
		pushed = r.rememberedRepositoryMonitorPushTime(key)
		known = !pushed.IsZero()
	}
	if !known {
		if pushed, err = r.repositoryMonitorHeadPushedAt(ctx, endpoint, pr, config); err != nil {
			return repositoryMonitorSettleState{}, true, err
		}
		r.rememberRepositoryMonitorPushTime(key, pushed)
	}
	cache.store(key, pushed, nil)
	if now := time.Now(); !needPending && !pushed.IsZero() && now.Sub(pushed) >= config.maxWait {
		return repositoryMonitorSettleState{settled: true, reviewReady: true}, true, nil
	}
	obs, err := r.observeRepositoryMonitorHead(ctx, monitor, endpoint, pr, pushed, full)
	if err != nil {
		return repositoryMonitorSettleState{}, true, err
	}
	cache.store(key, pushed, &obs)
	return evaluateRepositoryMonitorSettle(config, obs, time.Now()), true, nil
}

type repositoryMonitorSettleEndpoint struct {
	baseURL, owner, repo, token string
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSettleEndpoint(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (repositoryMonitorSettleEndpoint, error) {
	owner, repo, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		return repositoryMonitorSettleEndpoint{}, err
	}
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return repositoryMonitorSettleEndpoint{}, err
	}
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	return repositoryMonitorSettleEndpoint{baseURL: baseURL, owner: owner, repo: repo, token: token}, nil
}

func (r *RepositoryMonitorReconciler) observeRepositoryMonitorHead(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, endpoint repositoryMonitorSettleEndpoint, pr repositoryMonitorPullRequest, pushed time.Time, full bool) (repositoryMonitorHeadObservation, error) {
	obs := repositoryMonitorHeadObservation{pushedAt: pushed}
	ci, err := r.repositoryMonitorCheckCI(ctx, monitor, pr.HeadSHA)
	if err != nil {
		return obs, err
	}
	for _, check := range append(append([]repositoryMonitorCIFailure{}, ci.pending...), ci.statusPending...) {
		obs.pendingChecks = append(obs.pendingChecks, check.name)
	}
	obs.checksIncomplete = ci.reason == repositoryMonitorCIChecksIncomplete || ci.incomplete
	if full && repositoryMonitorExternalCommentsEnabled(monitor) && len(monitor.Spec.Repair.ExternalComments.AllowedBots) > 0 {
		obs.missingReviewers, err = r.repositoryMonitorMissingReviewers(ctx, endpoint, pr, monitor.Spec.Repair.ExternalComments.AllowedBots)
	}
	return obs, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorHeadPushedAt(ctx context.Context, endpoint repositoryMonitorSettleEndpoint, pr repositoryMonitorPullRequest, config repositoryMonitorSettleConfig) (time.Time, error) {
	pushed, err := r.repositoryMonitorCheckSuitePushTime(ctx, endpoint, pr.HeadSHA)
	if err == nil && pushed.IsZero() {
		pushed, err = r.repositoryMonitorTimelinePushTime(ctx, endpoint, pr, config.maxWait)
	}
	if now := time.Now(); pushed.After(now) {
		pushed = now
	}
	return pushed, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCheckSuitePushTime(ctx context.Context, endpoint repositoryMonitorSettleEndpoint, sha string) (time.Time, error) {
	var earliest time.Time
	for page := 1; page <= repositoryMonitorSettleReviewPageLimit; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-suites?per_page=%d&page=%d", endpoint.baseURL, neturl.PathEscape(endpoint.owner), neturl.PathEscape(endpoint.repo), neturl.PathEscape(sha), repositoryMonitorGitHubPerPage, page)
		var response struct {
			CheckSuites []struct {
				CreatedAt time.Time `json:"created_at"`
			} `json:"check_suites"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, url, endpoint.token, &response); err != nil {
			return time.Time{}, err
		}
		for _, suite := range response.CheckSuites {
			if !suite.CreatedAt.IsZero() && (earliest.IsZero() || suite.CreatedAt.Before(earliest)) {
				earliest = suite.CreatedAt
			}
		}
		if len(response.CheckSuites) < repositoryMonitorGitHubPerPage {
			break
		}
	}
	return earliest, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorTimelinePushTime(ctx context.Context, endpoint repositoryMonitorSettleEndpoint, pr repositoryMonitorPullRequest, window time.Duration) (time.Time, error) {
	var forcePushed, committed time.Time
	now := time.Now()
	for page := 1; page <= repositoryMonitorSettleTimelinePageLimit; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/issues/%d/timeline?per_page=%d&page=%d", endpoint.baseURL, neturl.PathEscape(endpoint.owner), neturl.PathEscape(endpoint.repo), pr.Number, repositoryMonitorGitHubPerPage, page)
		var events []struct {
			Event     string    `json:"event"`
			SHA       string    `json:"sha"`
			CommitID  string    `json:"commit_id"`
			CreatedAt time.Time `json:"created_at"`
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, url, endpoint.token, &events); err != nil {
			return time.Time{}, err
		}
		for _, event := range events {
			switch {
			case event.Event == "head_ref_force_pushed" && event.CommitID == pr.HeadSHA && event.CreatedAt.After(forcePushed):
				forcePushed = event.CreatedAt
			case event.Event == "committed" && event.SHA == pr.HeadSHA && !event.Committer.Date.After(now) && now.Sub(event.Committer.Date) < window && event.Committer.Date.After(committed):
				committed = event.Committer.Date
			}
		}
		if len(events) < repositoryMonitorGitHubPerPage {
			break
		}
	}
	if !forcePushed.IsZero() {
		return forcePushed, nil
	}
	return committed, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorMissingReviewers(ctx context.Context, endpoint repositoryMonitorSettleEndpoint, pr repositoryMonitorPullRequest, allowed []string) ([]string, error) {
	reviewed := map[string]struct{}{}
	for page := 1; page <= repositoryMonitorSettleReviewPageLimit; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?per_page=%d&page=%d", endpoint.baseURL, neturl.PathEscape(endpoint.owner), neturl.PathEscape(endpoint.repo), pr.Number, repositoryMonitorGitHubPerPage, page)
		var reviews []struct {
			CommitID string `json:"commit_id"`
			State    string `json:"state"`
			User     struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, url, endpoint.token, &reviews); err != nil {
			return nil, err
		}
		for _, review := range reviews {
			if review.CommitID == pr.HeadSHA && !strings.EqualFold(review.State, "PENDING") {
				reviewed[repositoryMonitorSettleLogin(review.User.Login)] = struct{}{}
			}
		}
		if len(reviews) < repositoryMonitorGitHubPerPage {
			break
		}
	}
	var missing []string
	for _, login := range allowed {
		if _, ok := reviewed[repositoryMonitorSettleLogin(login)]; !ok && strings.TrimSpace(login) != "" {
			missing = append(missing, login)
		}
	}
	return missing, nil
}

func repositoryMonitorSettleLogin(login string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(login)), "[bot]")
}

func (r *RepositoryMonitorReconciler) holdRepositoryMonitorSettling(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, item *store.MonitorItem, state repositoryMonitorSettleState) error {
	item.SkipReason = repositoryMonitorSkipReasonSettling
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return err
	}
	summary := fmt.Sprintf("Pull request #%d skipped: %s (%s)", pr.Number, repositoryMonitorSkipReasonSettling, state.waiting)
	recent, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ItemKind: repositoryMonitorPullRequestKind, ItemNumber: pr.Number, EventType: repositoryMonitorEventItemSkipped, Limit: 1})
	if err != nil {
		return err
	}
	if len(recent) == 0 || recent[0].ItemSHA != pr.HeadSHA || recent[0].Summary != summary {
		previousID := ""
		if len(recent) > 0 && recent[0].ItemSHA == pr.HeadSHA {
			previousID = recent[0].ID
		}
		if err := r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, repositoryMonitorEventItemSkipped, summary, map[string]any{
			eventReasonField: repositoryMonitorSkipReasonSettling,
			repositoryMonitorSettleEventDeadlineField: state.deadline.UTC().Format(time.RFC3339),
			repositoryMonitorEventOccurredAtField:     repositoryMonitorShortHash(previousID + "|" + summary + "|" + state.deadline.UTC().Format(time.RFC3339)),
		}); err != nil {
			return err
		}
	}
	return r.queueRepositoryMonitorSettleWakeup(ctx, monitor, pr, state.deadline)
}

func (r *RepositoryMonitorReconciler) queueRepositoryMonitorSettleWakeup(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, deadline time.Time) error {
	if deadline.IsZero() || !deadline.After(time.Now()) || repositoryMonitorSuspended(monitor) {
		return nil
	}
	id := "settle-" + repositoryMonitorShortHash(fmt.Sprintf("%s|%d|%d|%s|%d", monitor.UID, monitor.Generation, pr.Number, pr.HeadSHA, deadline.Unix()))
	run := &store.MonitorRun{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: repositoryMonitorRunTriggerSettle, TargetKind: repositoryMonitorPullRequestKind, TargetNumber: pr.Number, TargetSHA: pr.HeadSHA, Phase: repositoryMonitorRunPhaseQueued, StartedAt: deadline}
	if err := r.Store.CreateMonitorRun(ctx, run); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSettledRepairIntent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest, item *store.MonitorItem, full, ciFirst bool) (string, error) {
	var fixErr error
	if !ciFirst {
		var fix bool
		if fix, fixErr = r.repositoryMonitorFixWorkPending(ctx, monitor, owner, repo, pr, item, full); fixErr == nil && fix {
			return repositoryMonitorCommandIntentFix, nil
		}
	}
	broke, err := r.repositoryMonitorPullRequestBrokeCI(ctx, monitor, pr)
	if err != nil {
		return "", err
	}
	if broke {
		return repositoryMonitorCommandIntentFixCI, nil
	}
	return "", fixErr
}

func (r *RepositoryMonitorReconciler) holdUnsettledRepositoryMonitorRepair(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, item *store.MonitorItem, intent string) (held, handled bool, err error) {
	if intent == repositoryMonitorCommandIntentUpdateBranch {
		return false, false, nil
	}
	state, enabled, err := r.repositoryMonitorSettleState(ctx, monitor, pr)
	if err != nil || !enabled || state.settled {
		return false, false, err
	}
	if err := r.holdRepositoryMonitorSettling(ctx, monitor, run, pr, item, state); err != nil {
		return true, true, err
	}
	if !repositoryMonitorPullRequestReviewed(monitor.Spec, pr) {
		return true, true, nil
	}
	fresh, err := r.repositoryMonitorReviewedHeadFresh(ctx, monitor, item, pr.HeadSHA)
	return true, fresh, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorSettleWaiting(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (string, error) {
	state, enabled, err := r.repositoryMonitorSettleState(ctx, monitor, pr)
	if err != nil || !enabled || state.settled {
		return "", err
	}
	return state.waiting, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCIWaitDescription(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) string {
	if waiting, err := r.repositoryMonitorSettleWaiting(ctx, monitor, pr); err == nil && waiting != "" {
		return waiting
	}
	return "Waiting for repository CI to pass."
}

const (
	repositoryMonitorSettlePushCacheLimit = 4096
	repositoryMonitorSettlePushCacheTTL   = 5 * time.Minute
)

func (r *RepositoryMonitorReconciler) rememberedRepositoryMonitorPushTime(key string) time.Time {
	r.settlePushedMu.Lock()
	defer r.settlePushedMu.Unlock()
	remembered, ok := r.settlePushed[key]
	if !ok || time.Since(remembered.at) > repositoryMonitorSettlePushCacheTTL {
		return time.Time{}
	}
	return remembered.pushed
}

func (r *RepositoryMonitorReconciler) rememberRepositoryMonitorPushTime(key string, pushed time.Time) {
	if pushed.IsZero() {
		return
	}
	r.settlePushedMu.Lock()
	defer r.settlePushedMu.Unlock()
	if r.settlePushed == nil || len(r.settlePushed) >= repositoryMonitorSettlePushCacheLimit {
		r.settlePushed = map[string]repositoryMonitorRememberedPush{}
	}
	r.settlePushed[key] = repositoryMonitorRememberedPush{pushed: pushed, at: time.Now()}
}

func (r *RepositoryMonitorReconciler) retireStaleRepositoryMonitorSettleWakeup(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun) (bool, error) {
	if run.Trigger != repositoryMonitorRunTriggerSettle {
		return false, nil
	}
	if _, enabled := repositoryMonitorSettleConfigFor(monitor); enabled && !repositoryMonitorSuspended(monitor) {
		return false, nil
	}
	completedAt := time.Now()
	run.Phase = repositoryMonitorRunPhaseSucceeded
	run.CompletedAt = &completedAt
	return true, r.Store.UpdateMonitorRun(ctx, run)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorWakeupRequeue(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, suspended bool) (time.Duration, bool, error) {
	now := time.Now()
	filter := store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorRunPhaseQueued, OldestFirst: true, Limit: repositoryMonitorRunScanLimit}
	for {
		runs, next, err := r.Store.ListMonitorRuns(ctx, filter)
		if err != nil {
			return 0, false, err
		}
		for _, run := range runs {
			if suspended && run.Trigger == repositoryMonitorRunTriggerSettle {
				continue
			}
			wakeup, err := store.MonitorRunIsWakeup(ctx, r.Store, run)
			if err != nil {
				return 0, false, err
			}
			if wakeup {
				return max(run.StartedAt.Sub(now), time.Second), !run.StartedAt.After(now), nil
			}
		}
		if next == "" {
			return 0, false, nil
		}
		filter.Cursor = next
	}
}

const repositoryMonitorRunScanLimit = 200

func (r *RepositoryMonitorReconciler) firstLiveRepositoryMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, phase string, retireStale bool) (store.MonitorRun, bool, error) {
	cursor := ""
	for {
		runs, next, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: phase, OldestFirst: true, Limit: repositoryMonitorRunScanLimit, Cursor: cursor})
		if err != nil {
			return store.MonitorRun{}, false, err
		}
		retiredAny := false
		for _, run := range runs {
			if retireStale {
				if retired, err := r.retireStaleRepositoryMonitorSettleWakeup(ctx, monitor, &run); err != nil {
					return store.MonitorRun{}, false, err
				} else if retired {
					retiredAny = true
					continue
				}
			}
			dormant, err := store.MonitorRunIsDormantWakeup(ctx, r.Store, run, time.Now())
			if err != nil {
				return store.MonitorRun{}, false, err
			}
			if !dormant {
				return run, true, nil
			}
		}
		if retiredAny {
			continue
		}
		if next == "" {
			return store.MonitorRun{}, false, nil
		}
		cursor = next
	}
}

type repositoryMonitorRememberedPush struct {
	pushed time.Time
	at     time.Time
}

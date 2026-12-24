package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	repositoryMonitorSkipReasonRequesterNotAuthorized = "review_requester_not_authorized"
	repositoryMonitorSkipReasonRequestersUnavailable  = "review_requesters_unavailable"
	repositoryMonitorEventReviewRequestAccepted       = store.RepositoryMonitorEventReviewRequestAccepted
	repositoryMonitorEventReviewFailuresReset         = "review_failures_reset"

	repositoryMonitorReviewRequestersConditionType = "ReviewRequestersReady"
	repositoryMonitorRequestersReasonReady         = "RequestersReadable"
	repositoryMonitorRequestersReasonPermission    = "GitHubPermissionMissing"
	repositoryMonitorRequestersReasonCodeOwners    = "CodeOwnersUnavailable"
	repositoryMonitorRequestersReasonTeam          = "TeamNotVisible"
	repositoryMonitorRequestersReasonEvents        = "EventHistoryIncomplete"
	repositoryMonitorRequestersReasonNoLabels      = "NoReviewLabels"
	repositoryMonitorRequestersReasonNoneChecked   = "NoRequestsChecked"

	repositoryMonitorCodeOwnersRepository = "Repository"
)

var repositoryMonitorCodeOwnersPaths = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}

const repositoryMonitorCodeOwnersMaxBytes = 3 << 20

const repositoryMonitorReviewLabelWatermarkAnnotation = "orka.ai/review-label-watermark"

var (
	repositoryMonitorCodeOwnersLogin    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
	repositoryMonitorCodeOwnersOrg      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repositoryMonitorCodeOwnersTeamSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	repositoryMonitorCodeOwnersEmail    = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
)

type repositoryMonitorRequestersError struct {
	reason  string
	message string
}

func (e *repositoryMonitorRequestersError) Error() string {
	return e.reason + ": " + e.message
}

type repositoryMonitorLabelRequest struct {
	id    int64
	label string
	actor string
	at    time.Time
}

type repositoryMonitorCodeOwners struct {
	users map[string]struct{}
	teams []repositoryMonitorTeamRef
}

type repositoryMonitorTeamRef struct {
	org  string
	slug string
}

func (t repositoryMonitorTeamRef) key() string {
	return strings.ToLower(t.org + "/" + t.slug)
}

type repositoryMonitorRequestersCacheKey struct{}

type repositoryMonitorRequestersCache struct {
	mu         sync.Mutex
	codeOwners map[string]*repositoryMonitorCodeOwners
	teams      map[string]error
	members    map[string]bool
	roles      map[string]string
	problems   map[string]*repositoryMonitorRequestersError
	problem    *repositoryMonitorRequestersError
	evaluated  bool
}

func withRepositoryMonitorRequestersCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(repositoryMonitorRequestersCacheKey{}).(*repositoryMonitorRequestersCache); ok {
		return ctx
	}
	return withFreshRepositoryMonitorRequestersCache(ctx)
}

func withFreshRepositoryMonitorRequestersCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, repositoryMonitorRequestersCacheKey{}, &repositoryMonitorRequestersCache{
		codeOwners: map[string]*repositoryMonitorCodeOwners{},
		teams:      map[string]error{},
		members:    map[string]bool{},
		roles:      map[string]string{},
		problems:   map[string]*repositoryMonitorRequestersError{},
	})
}

func (c *repositoryMonitorRequestersCache) refused(key string) *repositoryMonitorRequestersError {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.problems[key]
}

func (c *repositoryMonitorRequestersCache) refuse(key string, problem *repositoryMonitorRequestersError) *repositoryMonitorRequestersError {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.problems[key] = problem
	return problem
}

func repositoryMonitorRequestersCacheFrom(ctx context.Context) *repositoryMonitorRequestersCache {
	if cache, ok := ctx.Value(repositoryMonitorRequestersCacheKey{}).(*repositoryMonitorRequestersCache); ok {
		return cache
	}
	return &repositoryMonitorRequestersCache{codeOwners: map[string]*repositoryMonitorCodeOwners{}, teams: map[string]error{}, members: map[string]bool{}, roles: map[string]string{}, problems: map[string]*repositoryMonitorRequestersError{}}
}

func (c *repositoryMonitorRequestersCache) record(problem *repositoryMonitorRequestersError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluated = true
	if problem != nil && c.problem == nil {
		c.problem = problem
	}
}

func repositoryMonitorReviewRequestersConfigured(spec corev1alpha1.RepositoryMonitorSpec) bool {
	return spec.Review.Requesters != nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGitHubBaseURL() string {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		return repositoryMonitorDefaultGitHubAPIBaseURL
	}
	return baseURL
}

func (r *RepositoryMonitorReconciler) repositoryMonitorStandingLabelRequests(ctx context.Context, baseURL, token, owner, repo string, number int64, present map[string]struct{}) (map[string]repositoryMonitorLabelRequest, bool, error) {
	requests := map[string]repositoryMonitorLabelRequest{}
	for page := 1; page <= repositoryMonitorIssueEventPageLimit; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/events?per_page=%d&page=%d", baseURL, url.PathEscape(owner), url.PathEscape(repo), number, repositoryMonitorGitHubPerPage, page)
		var events []struct {
			ID    int64  `json:"id"`
			Event string `json:"event"`
			Actor struct {
				Login string `json:"login"`
			} `json:"actor"`
			Label struct {
				Name string `json:"name"`
			} `json:"label"`
			CreatedAt time.Time `json:"created_at"`
		}
		header, err := r.fetchRepositoryMonitorAuthorizedJSONWithHeaders(ctx, endpoint, token, "application/vnd.github+json", &events)
		if err != nil {
			return nil, false, err
		}
		for _, event := range events {
			name := strings.ToLower(strings.TrimSpace(event.Label.Name))
			if _, ok := present[name]; !ok {
				continue
			}
			switch event.Event {
			case "labeled":
				requests[name] = repositoryMonitorLabelRequest{id: event.ID, label: name, actor: strings.TrimSpace(event.Actor.Login), at: event.CreatedAt}
			case "unlabeled":
				delete(requests, name)
			}
		}
		if !slices.ContainsFunc(header.Values("Link"), func(link string) bool { return strings.Contains(link, `rel="next"`) }) {
			return requests, true, nil
		}
	}
	return nil, false, nil
}

func repositoryMonitorPresentLabels(prLabels, configured []string) map[string]struct{} {
	present := map[string]struct{}{}
	for _, label := range prLabels {
		if repositoryMonitorMatchingLabel(configured, []string{label}) != "" {
			present[strings.ToLower(strings.TrimSpace(label))] = struct{}{}
		}
	}
	return present
}

type repositoryMonitorReviewRequestDecision struct {
	gated       bool
	admitted    bool
	requestedBy repositoryMonitorLabelRequest
	watermark   int64
	problem     *repositoryMonitorRequestersError
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRequestDecision(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repo string, pr repositoryMonitorPullRequest) (repositoryMonitorReviewRequestDecision, error) {
	if !repositoryMonitorReviewRequestersConfigured(monitor.Spec) || len(monitor.Spec.Targets.PullRequests.IncludeLabels) == 0 {
		return repositoryMonitorReviewRequestDecision{}, nil
	}
	reviewLabels := repositoryMonitorPresentLabels(pr.Labels, monitor.Spec.Targets.PullRequests.IncludeLabels)
	repairLabels := repositoryMonitorPresentLabels(pr.Labels, monitor.Spec.Repair.IncludeLabels)
	present := maps.Clone(repairLabels)
	maps.Copy(present, reviewLabels)
	if len(present) == 0 {
		return repositoryMonitorReviewRequestDecision{}, nil
	}
	decision := repositoryMonitorReviewRequestDecision{gated: true}
	token, err := r.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return decision, err
	}
	baseURL := r.repositoryMonitorGitHubBaseURL()
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	requests, complete, err := r.repositoryMonitorStandingLabelRequests(ctx, baseURL, token, owner, repo, pr.Number, present)
	if err != nil {
		if problem := repositoryMonitorRequestersProblem(err, "read the pull request's label events"); problem != nil {
			decision.problem = problem
			cache.record(problem)
			return decision, nil
		}
		return decision, err
	}
	if !complete {
		decision.problem = &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonEvents, message: fmt.Sprintf("pull request #%d has more label events than Orka reads", pr.Number)}
		cache.record(decision.problem)
		return decision, nil
	}
	var firstProblem *repositoryMonitorRequestersError
	for _, label := range slices.Sorted(maps.Keys(present)) {
		if request, ok := requests[label]; !ok || strings.TrimSpace(request.actor) == "" {
			firstProblem = &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonEvents, message: fmt.Sprintf("label %q on pull request #%d has no labeled event naming who added it", label, pr.Number)}
			break
		}
	}
	for _, label := range slices.Sorted(maps.Keys(requests)) {
		request := requests[label]
		decision.watermark = max(decision.watermark, request.id)
		admitted, problem, err := r.repositoryMonitorRequesterAdmitted(ctx, monitor, baseURL, token, owner, repo, pr.BaseBranch, request.actor)
		if err != nil {
			return decision, err
		}
		if problem != nil && firstProblem == nil {
			firstProblem = problem
		}
		if _, repairLabel := repairLabels[label]; admitted && repairLabel {
			permission, problem, err := r.repositoryMonitorRequesterRepositoryRole(ctx, baseURL, token, owner, repo, request.actor)
			if err != nil {
				return decision, err
			}
			if problem != nil && firstProblem == nil {
				firstProblem = problem
			}
			admitted = problem == nil && repositoryMonitorRepairActorPermissionAllowed(monitor.Spec, permission)
		}
		if admitted && (!decision.admitted || request.at.After(decision.requestedBy.at) ||
			(request.at.Equal(decision.requestedBy.at) && request.id > decision.requestedBy.id)) {
			decision.admitted = true
			decision.requestedBy = request
		}
	}
	cache.record(firstProblem)
	if !decision.admitted {
		decision.problem = firstProblem
	}
	return decision, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRequesterAdmitted(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, baseURL, token, owner, repo, baseRef, login string) (bool, *repositoryMonitorRequestersError, error) {
	return r.repositoryMonitorRequesterPolicyAdmitted(ctx, monitor.Spec.Review.Requesters, baseURL, token, owner, repo, baseRef, login)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRequesterPolicyAdmitted(ctx context.Context, requesters *corev1alpha1.RepositoryMonitorReviewRequestersSpec, baseURL, token, owner, repo, baseRef, login string) (bool, *repositoryMonitorRequestersError, error) {
	login = strings.TrimSpace(login)
	if requesters == nil || login == "" {
		return false, nil, nil
	}
	var firstProblem *repositoryMonitorRequestersError
	note := func(problem *repositoryMonitorRequestersError) {
		if firstProblem == nil {
			firstProblem = problem
		}
	}
	teams := make([]repositoryMonitorTeamRef, 0, len(requesters.Teams))
	for _, team := range requesters.Teams {
		org, slug, ok := strings.Cut(strings.TrimSpace(team), "/")
		if ok && org != "" && slug != "" {
			teams = append(teams, repositoryMonitorTeamRef{org: org, slug: slug})
		}
	}
	member, problem, err := r.repositoryMonitorMemberOfAnyTeam(ctx, baseURL, token, teams, login)
	if err != nil {
		return false, nil, err
	}
	if problem != nil {
		note(problem)
	}
	if member {
		return true, firstProblem, nil
	}
	if strings.TrimSpace(requesters.CodeOwners) != repositoryMonitorCodeOwnersRepository {
		return false, firstProblem, nil
	}
	owners, problem, err := r.repositoryMonitorCodeOwnersForBase(ctx, baseURL, token, owner, repo, baseRef)
	if err != nil {
		return false, nil, err
	}
	if problem != nil {
		note(problem)
		return false, firstProblem, nil
	}
	_, codeOwner := owners.users[strings.ToLower(login)]
	if !codeOwner {
		codeOwner, problem, err = r.repositoryMonitorMemberOfWritableOwnerTeam(ctx, baseURL, token, owner, repo, owners.teams, login)
		if err != nil {
			return false, nil, err
		}
		if problem != nil {
			note(problem)
		}
	}
	if !codeOwner {
		return false, firstProblem, nil
	}
	permission, problem, err := r.repositoryMonitorRequesterRepositoryRole(ctx, baseURL, token, owner, repo, login)
	if err != nil {
		return false, nil, err
	}
	if problem != nil {
		note(problem)
		return false, firstProblem, nil
	}
	switch permission {
	case githubPermissionWrite, githubPermissionMaintain, githubPermissionAdmin:
		return true, firstProblem, nil
	}
	return false, firstProblem, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRequesterRepositoryRole(ctx context.Context, baseURL, token, owner, repo, login string) (string, *repositoryMonitorRequestersError, error) {
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	roleKey := strings.ToLower(owner + "/" + repo + "|" + login)
	if problem := cache.refused("role|" + roleKey); problem != nil {
		return "", problem, nil
	}
	cache.mu.Lock()
	permission, known := cache.roles[roleKey]
	cache.mu.Unlock()
	if known {
		return permission, nil, nil
	}
	permission, err := r.repositoryMonitorCollaboratorPermission(ctx, baseURL, owner, repo, token, login)
	if err != nil {
		if problem := repositoryMonitorRequestersProblem(err, "read the requester's repository permission"); problem != nil {
			return "", cache.refuse("role|"+roleKey, problem), nil
		}
		return "", nil, err
	}
	cache.mu.Lock()
	cache.roles[roleKey] = permission
	cache.mu.Unlock()
	return permission, nil, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorMemberOfWritableOwnerTeam(ctx context.Context, baseURL, token, owner, repo string, teams []repositoryMonitorTeamRef, login string) (bool, *repositoryMonitorRequestersError, error) {
	var firstProblem *repositoryMonitorRequestersError
	note := func(problem *repositoryMonitorRequestersError) {
		if problem != nil && firstProblem == nil {
			firstProblem = problem
		}
	}
	seen := map[string]struct{}{}
	for _, team := range teams {
		if _, ok := seen[team.key()]; ok || !strings.EqualFold(team.org, owner) {
			continue
		}
		seen[team.key()] = struct{}{}
		member, problem, err := r.repositoryMonitorActiveTeamMember(ctx, baseURL, token, team, login)
		if err != nil {
			return false, nil, err
		}
		note(problem)
		if !member {
			continue
		}
		writable, problem, err := r.repositoryMonitorCodeOwnerTeamWritable(ctx, baseURL, token, team, owner, repo)
		if err != nil {
			return false, nil, err
		}
		note(problem)
		if writable {
			return true, firstProblem, nil
		}
	}
	return false, firstProblem, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCodeOwnerTeamWritable(ctx context.Context, baseURL, token string, team repositoryMonitorTeamRef, owner, repo string) (bool, *repositoryMonitorRequestersError, error) {
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	key := "ownerteam|" + team.key() + "|" + strings.ToLower(owner+"/"+repo)
	if problem := cache.refused(key); problem != nil {
		return false, problem, nil
	}
	cache.mu.Lock()
	role, known := cache.roles[key]
	cache.mu.Unlock()
	if !known {
		var err error
		role, err = r.repositoryMonitorCodeOwnerTeamRole(ctx, baseURL, token, team, owner, repo)
		if err != nil {
			var apiErr *repositoryMonitorGitHubAPIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
				return false, cache.refuse(key, &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonTeam, message: fmt.Sprintf("team %s/%s is not visible to the monitor credential", team.org, team.slug)}), nil
			}
			if problem := repositoryMonitorRequestersProblem(err, fmt.Sprintf("read the repository access of team %s/%s", team.org, team.slug)); problem != nil {
				return false, cache.refuse(key, problem), nil
			}
			return false, nil, err
		}
		cache.mu.Lock()
		cache.roles[key] = role
		cache.mu.Unlock()
	}
	return role == githubPermissionWrite, nil, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCodeOwnerTeamRole(ctx context.Context, baseURL, token string, team repositoryMonitorTeamRef, owner, repo string) (string, error) {
	var found struct {
		Privacy string `json:"privacy"`
	}
	teamEndpoint := fmt.Sprintf("%s/orgs/%s/teams/%s", baseURL, url.PathEscape(team.org), url.PathEscape(team.slug))
	if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, teamEndpoint, token, &found); err != nil {
		return "", err
	}
	if found.Privacy != "closed" {
		return "", nil
	}
	var access struct {
		Permissions struct {
			Admin    bool `json:"admin"`
			Maintain bool `json:"maintain"`
			Push     bool `json:"push"`
		} `json:"permissions"`
	}
	endpoint := fmt.Sprintf("%s/orgs/%s/teams/%s/repos/%s/%s", baseURL, url.PathEscape(team.org), url.PathEscape(team.slug), url.PathEscape(owner), url.PathEscape(repo))
	if _, err := r.fetchRepositoryMonitorAuthorizedJSONWithHeaders(ctx, endpoint, token, "application/vnd.github.v3.repository+json", &access); err != nil {
		var apiErr *repositoryMonitorGitHubAPIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	if access.Permissions.Admin || access.Permissions.Maintain || access.Permissions.Push {
		return githubPermissionWrite, nil
	}
	return "", nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorMemberOfAnyTeam(ctx context.Context, baseURL, token string, teams []repositoryMonitorTeamRef, login string) (bool, *repositoryMonitorRequestersError, error) {
	var firstProblem *repositoryMonitorRequestersError
	seen := map[string]struct{}{}
	for _, team := range teams {
		if _, ok := seen[team.key()]; ok {
			continue
		}
		seen[team.key()] = struct{}{}
		member, problem, err := r.repositoryMonitorActiveTeamMember(ctx, baseURL, token, team, login)
		if err != nil {
			return false, nil, err
		}
		if problem != nil {
			if firstProblem == nil {
				firstProblem = problem
			}
			continue
		}
		if member {
			return true, firstProblem, nil
		}
	}
	return false, firstProblem, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCodeOwnersForBase(ctx context.Context, baseURL, token, owner, repo, baseRef string) (*repositoryMonitorCodeOwners, *repositoryMonitorRequestersError, error) {
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	key := strings.ToLower(owner + "/" + repo + "@" + baseRef)
	if problem := cache.refused("codeowners|" + key); problem != nil {
		return nil, problem, nil
	}
	cache.mu.Lock()
	cached, ok := cache.codeOwners[key]
	cache.mu.Unlock()
	if ok {
		if cached == nil {
			return nil, &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonCodeOwners, message: fmt.Sprintf("no readable CODEOWNERS file on base branch %q", baseRef)}, nil
		}
		return cached, nil, nil
	}
	for _, path := range repositoryMonitorCodeOwnersPaths {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s", baseURL, url.PathEscape(owner), url.PathEscape(repo), path, url.QueryEscape(baseRef))
		var file struct {
			Type     string `json:"type"`
			Encoding string `json:"encoding"`
			Content  string `json:"content"`
		}
		if _, err := r.fetchRepositoryMonitorAuthorizedJSONWithHeaders(ctx, endpoint, token, "application/vnd.github.object+json", &file); err != nil {
			var apiErr *repositoryMonitorGitHubAPIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
				continue
			}
			if problem := repositoryMonitorRequestersProblem(err, "read CODEOWNERS"); problem != nil {
				return nil, cache.refuse("codeowners|"+key, problem), nil
			}
			return nil, nil, err
		}
		if file.Type != "file" {
			break
		}
		var data []byte
		var err error
		switch file.Encoding {
		case "base64":
			data, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
		case "none", "":
			data, _, err = r.fetchRepositoryMonitorAuthorizedBody(ctx, endpoint, token, "application/vnd.github.raw+json", repositoryMonitorCodeOwnersMaxBytes+1)
			if err != nil {
				if problem := repositoryMonitorRequestersProblem(err, "read CODEOWNERS"); problem != nil {
					return nil, cache.refuse("codeowners|"+key, problem), nil
				}
				var apiErr *repositoryMonitorGitHubAPIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
					return nil, nil, err
				}
			}
		default:
			err = errors.New("unsupported CODEOWNERS encoding")
		}
		if err != nil || len(data) > repositoryMonitorCodeOwnersMaxBytes {
			break
		}
		owners := parseRepositoryMonitorCodeOwners(string(data))
		cache.mu.Lock()
		cache.codeOwners[key] = owners
		cache.mu.Unlock()
		return owners, nil, nil
	}
	cache.mu.Lock()
	cache.codeOwners[key] = nil
	cache.mu.Unlock()
	return nil, &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonCodeOwners, message: fmt.Sprintf("no readable CODEOWNERS file on base branch %q", baseRef)}, nil
}

func parseRepositoryMonitorCodeOwners(content string) *repositoryMonitorCodeOwners {
	owners := &repositoryMonitorCodeOwners{users: map[string]struct{}{}}
	teamSeen := map[string]struct{}{}
	for line := range strings.SplitSeq(content, "\n") {
		fields := repositoryMonitorCodeOwnersFields(strings.TrimSuffix(line, "\r"))
		if len(fields) < 2 || strings.HasPrefix(fields[0], "!") || strings.Contains(fields[0], "[") {
			continue
		}
		users, teams, valid := repositoryMonitorCodeOwnersLineOwners(fields[1:])
		if !valid {
			continue
		}
		for _, user := range users {
			owners.users[user] = struct{}{}
		}
		for _, team := range teams {
			if _, dup := teamSeen[team.key()]; !dup {
				teamSeen[team.key()] = struct{}{}
				owners.teams = append(owners.teams, team)
			}
		}
	}
	return owners
}

func repositoryMonitorCodeOwnersLineOwners(fields []string) ([]string, []repositoryMonitorTeamRef, bool) {
	var users []string
	var teams []repositoryMonitorTeamRef
	for _, field := range fields {
		name, handle := strings.CutPrefix(field, "@")
		switch {
		case !handle && repositoryMonitorCodeOwnersEmail.MatchString(field):
		case !handle:
			return nil, nil, false
		case repositoryMonitorCodeOwnersLogin.MatchString(name):
			users = append(users, strings.ToLower(name))
		default:
			org, slug, isTeam := strings.Cut(name, "/")
			if !isTeam || !repositoryMonitorCodeOwnersOrg.MatchString(org) || !repositoryMonitorCodeOwnersTeamSlug.MatchString(slug) {
				return nil, nil, false
			}
			teams = append(teams, repositoryMonitorTeamRef{org: org, slug: slug})
		}
	}
	return users, teams, true
}

func repositoryMonitorCodeOwnersFields(line string) []string {
	var fields []string
	var field strings.Builder
	escaped := false
	flush := func() {
		if field.Len() > 0 {
			fields = append(fields, field.String())
			field.Reset()
		}
	}
	for _, char := range line {
		switch {
		case char == '#':
			flush()
			return fields
		case escaped:
			field.WriteRune(char)
			escaped = false
		case char == '\\':
			field.WriteRune(char)
			escaped = true
		case char == ' ' || char == '\t':
			flush()
		default:
			field.WriteRune(char)
		}
	}
	flush()
	return fields
}

func (r *RepositoryMonitorReconciler) repositoryMonitorActiveTeamMember(ctx context.Context, baseURL, token string, team repositoryMonitorTeamRef, login string) (bool, *repositoryMonitorRequestersError, error) {
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	teamKey := team.key()
	cache.mu.Lock()
	visibility, checked := cache.teams[teamKey]
	cache.mu.Unlock()
	if !checked {
		var found struct {
			Slug string `json:"slug"`
		}
		endpoint := fmt.Sprintf("%s/orgs/%s/teams/%s", baseURL, url.PathEscape(team.org), url.PathEscape(team.slug))
		if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &found); err != nil {
			var apiErr *repositoryMonitorGitHubAPIError
			switch {
			case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound:
				visibility = &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonTeam, message: fmt.Sprintf("team %s/%s is not visible to the monitor credential", team.org, team.slug)}
			default:
				problem := repositoryMonitorRequestersProblem(err, fmt.Sprintf("read team %s/%s", team.org, team.slug))
				if problem == nil {
					return false, nil, err
				}
				visibility = problem
			}
		}
		cache.mu.Lock()
		cache.teams[teamKey] = visibility
		cache.mu.Unlock()
	}
	if visibility != nil {
		if problem, ok := errors.AsType[*repositoryMonitorRequestersError](visibility); ok {
			return false, problem, nil
		}
		return false, nil, visibility
	}
	memberKey := teamKey + "|" + strings.ToLower(login)
	if problem := cache.refused("member|" + memberKey); problem != nil {
		return false, problem, nil
	}
	cache.mu.Lock()
	member, known := cache.members[memberKey]
	cache.mu.Unlock()
	if known {
		return member, nil, nil
	}
	var membership struct {
		State string `json:"state"`
	}
	endpoint := fmt.Sprintf("%s/orgs/%s/teams/%s/memberships/%s", baseURL, url.PathEscape(team.org), url.PathEscape(team.slug), url.PathEscape(login))
	if err := r.fetchRepositoryMonitorAuthorizedJSON(ctx, endpoint, token, &membership); err != nil {
		var apiErr *repositoryMonitorGitHubAPIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
			if problem := repositoryMonitorRequestersProblem(err, fmt.Sprintf("read membership of team %s/%s", team.org, team.slug)); problem != nil {
				return false, cache.refuse("member|"+memberKey, problem), nil
			}
			return false, nil, err
		}
	} else {
		member = strings.EqualFold(strings.TrimSpace(membership.State), "active")
	}
	cache.mu.Lock()
	cache.members[memberKey] = member
	cache.mu.Unlock()
	return member, nil, nil
}

func repositoryMonitorRequestersProblem(err error, operation string) *repositoryMonitorRequestersError {
	var apiErr *repositoryMonitorGitHubAPIError
	if !errors.As(err, &apiErr) {
		return nil
	}
	if apiErr.StatusCode == http.StatusForbidden && !apiErr.RateLimited && !repositoryMonitorGitHubErrorLooksRateLimited(apiErr.Body) {
		return &repositoryMonitorRequestersError{reason: repositoryMonitorRequestersReasonPermission, message: fmt.Sprintf("GitHub refused to %s: HTTP 403", operation)}
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRequestState(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, existing *store.MonitorItem, decision repositoryMonitorReviewRequestDecision) (bool, string, error) {
	if !decision.gated || !decision.admitted || decision.requestedBy.id <= 0 || decision.requestedBy.at.IsZero() || r.Store == nil {
		return false, "", nil
	}
	consumed, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: repositoryMonitorReviewRequestEventID(monitor, pr.Number, decision.requestedBy), Limit: 1})
	if err != nil {
		return false, "", err
	}
	if len(consumed) > 0 {
		return false, "", nil
	}
	lastStart, watermark, err := r.repositoryMonitorLastReviewStart(ctx, monitor, pr.Number, existing)
	if err != nil {
		return false, "", err
	}
	request := decision.requestedBy
	key := repositoryMonitorReviewRequestEventID(monitor, pr.Number, request)
	if lastStart.IsZero() {
		return false, key, nil
	}
	fresh := request.at.After(lastStart)
	if watermark > 0 && request.at.Truncate(time.Second).Equal(lastStart.Truncate(time.Second)) {
		fresh = request.id > watermark
	}
	if fresh {
		return true, key, nil
	}
	return false, "", nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorLastReviewStart(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, existing *store.MonitorItem) (time.Time, int64, error) {
	var taskNames []string
	var carriedStart time.Time
	var carriedWatermark int64
	if existing != nil {
		taskNames = append(taskNames, existing.LastReviewID)
	}
	records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: number, Limit: 1})
	if err != nil {
		return time.Time{}, 0, err
	}
	carriedTask := ""
	if len(records) > 0 {
		carriedTask = records[0].TaskName
		link, carried, err := r.repositoryMonitorCarriedReviewRecordLink(ctx, monitor, &records[0])
		if err != nil {
			return time.Time{}, 0, err
		}
		if !link.ReviewStart.IsZero() {
			carriedStart, carriedWatermark = link.ReviewStart, link.RequestWatermark
		} else if carried {
			source, err := r.repositoryMonitorCarrySourceRecord(ctx, monitor, &records[0], link.SourceReviewID)
			if err != nil {
				return time.Time{}, 0, err
			}
			if source != nil {
				records[0] = *source
			}
		}
		taskNames = append(taskNames, records[0].TaskName)
	}
	for _, name := range taskNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		var task corev1alpha1.Task
		err := r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: name}, &task)
		if err == nil && !task.CreationTimestamp.IsZero() {
			if !carriedStart.IsZero() && name == carriedTask && repositoryMonitorReviewTaskCarriesForward(&task) {
				return carriedStart, carriedWatermark, nil
			}
			if start, watermark, ok, carryErr := r.repositoryMonitorCarriedTaskReviewStart(ctx, monitor, number, &task); carryErr != nil {
				return time.Time{}, 0, carryErr
			} else if ok {
				return start, watermark, nil
			}
			if repositoryMonitorReviewTaskCarriesForward(&task) && !carriedStart.IsZero() {
				continue
			}
			watermark, _ := strconv.ParseInt(task.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation], 10, 64)
			return task.CreationTimestamp.Time, watermark, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return time.Time{}, 0, err
		}
	}
	if !carriedStart.IsZero() {
		return carriedStart, carriedWatermark, nil
	}
	if len(records) > 0 {
		return records[0].CreatedAt, 0, nil
	}
	return time.Time{}, 0, nil
}

func repositoryMonitorReviewRequestEventID(monitor *corev1alpha1.RepositoryMonitor, number int64, request repositoryMonitorLabelRequest) string {
	return "mevt-review-request-" + repositoryMonitorShortHash(fmt.Sprintf("%s|%d|%d", monitor.UID, number, request.id))
}

func (r *RepositoryMonitorReconciler) resetRepositoryMonitorReviewFailures(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, runID string, pr repositoryMonitorPullRequest, request repositoryMonitorLabelRequest, taskName string, taskCreatedAt time.Time) error {
	err := r.Store.CreateMonitorEvent(ctx, &store.MonitorEvent{
		ID:               "mevt-review-reset-" + repositoryMonitorShortHash(fmt.Sprintf("%s|%d|%d|%s", monitor.UID, pr.Number, request.id, pr.HeadSHA)),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		RunID:            runID,
		ItemKind:         repositoryMonitorPullRequestKind,
		ItemNumber:       pr.Number,
		ItemSHA:          pr.HeadSHA,
		EventType:        repositoryMonitorEventReviewFailuresReset,
		Actor:            request.actor,
		Summary:          fmt.Sprintf("Pull request #%d review failures reset by %s applying %q", pr.Number, request.actor, request.label),
		MetadataJSON:     fmt.Sprintf(`{"label":%q,"githubEventID":%d,"taskName":%q}`, request.label, request.id, taskName),
		CreatedAt:        taskCreatedAt,
	})
	if errors.Is(err, store.ErrConflict) {
		return nil
	}
	return err
}

func (r *RepositoryMonitorReconciler) consumeRepositoryMonitorReviewRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, runID string, pr repositoryMonitorPullRequest, request repositoryMonitorLabelRequest) error {
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID:               repositoryMonitorReviewRequestEventID(monitor, pr.Number, request),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		RunID:            runID,
		ItemKind:         repositoryMonitorPullRequestKind,
		ItemNumber:       pr.Number,
		ItemSHA:          pr.HeadSHA,
		EventType:        repositoryMonitorEventReviewRequestAccepted,
		Actor:            request.actor,
		Summary:          fmt.Sprintf("Pull request #%d review requested by %s applying %q", pr.Number, request.actor, request.label),
		Metadata:         map[string]any{"label": request.label, "requestedAt": request.at.UTC().Format(time.RFC3339), "githubEventID": request.id},
	})
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, r.Store, event)
}

func (r *RepositoryMonitorReconciler) refuseRepositoryMonitorReviewRequest(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, pr repositoryMonitorPullRequest, existing, item *store.MonitorItem, decision repositoryMonitorReviewRequestDecision) error {
	reason := repositoryMonitorSkipReasonRequesterNotAuthorized
	summary := fmt.Sprintf("Pull request #%d skipped: %s", pr.Number, reason)
	metadata := map[string]any{eventReasonField: reason, objectLabelsField: pr.Labels}
	if decision.problem != nil {
		reason = repositoryMonitorSkipReasonRequestersUnavailable
		summary = fmt.Sprintf("Pull request #%d skipped: %s (%s)", pr.Number, reason, decision.problem.Error())
		metadata[eventReasonField] = reason
		metadata["requestersReason"] = decision.problem.reason
	}
	transition := existing == nil || existing.SkipReason != reason || existing.HeadSHA != pr.HeadSHA
	switch {
	case existing == nil || existing.LastReviewedHeadSHA != pr.HeadSHA:
		item.LastVerdict = repositoryMonitorVerdictSkipped
	case existing.LastVerdict == repositoryMonitorRunPhaseQueued:
		records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, HeadSHA: pr.HeadSHA, Limit: 1})
		if err != nil {
			return err
		}
		item.LastVerdict, item.LastReviewID = repositoryMonitorVerdictSkipped, ""
		if len(records) > 0 && strings.TrimSpace(records[0].Verdict) != "" {
			item.LastVerdict, item.LastReviewID = records[0].Verdict, records[0].ID
		}
	}
	item.SkipReason = reason
	if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
		return err
	}
	if !transition {
		return nil
	}
	return r.createMonitorEvent(ctx, monitor, run.ID, repositoryMonitorPullRequestKind, pr.Number, pr.HeadSHA, "item_skipped", summary, metadata)
}

func (r *RepositoryMonitorReconciler) updateRepositoryMonitorRequestersCondition(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun) error {
	if !repositoryMonitorReviewRequestersConfigured(monitor.Spec) {
		if meta.FindStatusCondition(monitor.Status.Conditions, repositoryMonitorReviewRequestersConditionType) == nil {
			return nil
		}
		return r.updateStatusWithRetry(ctx, monitor, func(m *corev1alpha1.RepositoryMonitor) {
			meta.RemoveStatusCondition(&m.Status.Conditions, repositoryMonitorReviewRequestersConditionType)
		})
	}
	cache := repositoryMonitorRequestersCacheFrom(ctx)
	cache.mu.Lock()
	evaluated, problem := cache.evaluated, cache.problem
	cache.mu.Unlock()
	condition := metav1.Condition{
		Type:               repositoryMonitorReviewRequestersConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             repositoryMonitorRequestersReasonReady,
		Message:            "Review requesters were checked against GitHub",
		ObservedGeneration: monitor.Generation,
	}
	switch {
	case len(monitor.Spec.Targets.PullRequests.IncludeLabels) == 0:
		condition.Status = metav1.ConditionFalse
		condition.Reason = repositoryMonitorRequestersReasonNoLabels
		condition.Message = "spec.targets.pullRequests.includeLabels is empty, so every pull request is reviewed and spec.review.requesters gates only repair labels"
	case problem != nil:
		condition.Status = metav1.ConditionFalse
		condition.Reason = problem.reason
		condition.Message = problem.message
	case !repositoryMonitorRunCoversFullInventory(run):
		return nil
	case !evaluated:
		condition.Status = metav1.ConditionUnknown
		condition.Reason = repositoryMonitorRequestersReasonNoneChecked
		condition.Message = "No labelled pull request needed a requester check"
	}
	return r.updateStatusWithRetry(ctx, monitor, func(m *corev1alpha1.RepositoryMonitor) {
		meta.SetStatusCondition(&m.Status.Conditions, condition)
	})
}

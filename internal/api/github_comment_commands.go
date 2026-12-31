package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/controller"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/store"
)

const (
	githubEventIssueComment            = "issue_comment"
	githubWebhookActionCreated         = "created"
	githubCommandEventSourceComment    = "github_comment"
	githubWebhookUserTypeBot           = "Bot"
	githubCommentCommandMaxCommandWord = 32
	commandIntentAsk                   = "ask"
	githubInstallationTokenPrefix      = "ghs_"
	githubCommandStatusPrefiltered     = "prefiltered"

	repositoryMonitorCommandReasonAssociation = "author_association_not_allowed"
	repositoryMonitorCommentAssociationPolicy = "builtin:comment-author-association"
)

var repositoryMonitorCommentIntents = []string{
	commandIntentAsk,
	githubActionTriage,
	githubActionResearch,
	commandIntentPlan,
	githubActionImplement,
	commandIntentDecompose,
	commandIntentStop,
	commandIntentResume,
}

type githubIssueCommentWebhookPayload struct {
	Action     string                  `json:"action"`
	Issue      *githubWebhookIssue     `json:"issue,omitempty"`
	Comment    githubWebhookComment    `json:"comment"`
	Repository githubWebhookRepository `json:"repository"`
	Sender     githubWebhookUser       `json:"sender"`
}

type githubWebhookComment struct {
	ID                    int64             `json:"id"`
	HTMLURL               string            `json:"html_url"`
	Body                  string            `json:"body"`
	User                  githubWebhookUser `json:"user"`
	AuthorAssociation     string            `json:"author_association"`
	PerformedViaGitHubApp json.RawMessage   `json:"performed_via_github_app,omitempty"`
}

type repositoryMonitorCommentCommand struct {
	Word    string
	Context string
}

type repositoryMonitorCommentCandidate struct {
	Monitor  *corev1alpha1.RepositoryMonitor
	Parsed   repositoryMonitorCommentCommand
	Intent   string
	Recorded bool
}

func (h *Handlers) handleGitHubIssueCommentWebhook(c fiber.Ctx, body []byte) error {
	var payload githubIssueCommentWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid GitHub webhook payload")
	}
	if payload.Action != githubWebhookActionCreated {
		return githubWebhookIgnored(c, fmt.Sprintf("ignored issue_comment action %q", payload.Action))
	}
	if payload.Issue == nil || payload.Comment.ID <= 0 {
		return fiber.NewError(fiber.StatusBadRequest, "GitHub issue_comment payload has no issue or comment")
	}
	if githubCommentFromBot(payload) {
		return githubWebhookIgnored(c, "comment author is a bot")
	}
	if h.repositoryMonitorStore == nil {
		return githubWebhookIgnored(c, "repository monitor store is not configured")
	}
	target, _ := githubLabelWebhookPayload{Repository: payload.Repository, Issue: payload.Issue}.target()
	delivery := strings.TrimSpace(c.Get(githubDeliveryHeader))
	if delivery == "" {
		delivery = githubWebhookReplayKey(body)
	}

	monitors := &corev1alpha1.RepositoryMonitorList{}
	if err := h.client.List(c.Context(), monitors, h.githubWebhookMonitorListOptions()...); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to list repository monitors: %v", err))
	}
	candidates, ignoredReason, err := h.repositoryMonitorCommentCandidates(c, monitors.Items, payload, target)
	if err != nil {
		return err
	}
	if len(candidates) > 0 && !candidates[0].Recorded && githubCommentAssociationRejected(payload.Comment.AuthorAssociation) {
		if err := h.recordRepositoryMonitorCommentAssociationRejection(c.Context(), candidates[0], payload, target); err != nil {
			return err
		}
		return githubWebhookIgnored(c, "comment author association does not permit repository monitor commands")
	}
	candidates, ignoredReason, err = h.repositoryMonitorCommentCandidatesInScope(c.Context(), candidates, ignoredReason, target)
	if err != nil {
		return err
	}
	var result githubRepositoryMonitorEventResult
	var unverifiedMonitors []string
	for _, candidate := range candidates {
		monitor := candidate.Monitor
		self, err := h.repositoryMonitorCommentFromMonitorIdentity(c.Context(), monitor, payload.Comment.User.Login)
		if err != nil {
			unverifiedMonitors = append(unverifiedMonitors, fmt.Sprintf("%s/%s: %v", monitor.Namespace, monitor.Name, err))
			continue
		}
		if self {
			ignoredReason = "comment author is the repository monitor's own identity"
		} else {
			commentResult, err := h.recordRepositoryMonitorCommentCommand(c, monitor, payload, target, candidate.Parsed, candidate.Intent, delivery)
			if err != nil {
				return err
			}
			result = mergeGitHubRepositoryMonitorEventResults(result, commentResult)
		}
		if !candidate.Recorded {
			break
		}
	}
	if len(unverifiedMonitors) > 0 {
		return fiber.NewError(fiber.StatusServiceUnavailable, fmt.Sprintf("failed to verify repository monitor identity for %s", strings.Join(unverifiedMonitors, "; ")))
	}
	if result.Matched > 0 {
		return githubRepositoryMonitorEventResponse(c, result)
	}
	return githubWebhookIgnored(c, ignoredReason)
}

func (h *Handlers) repositoryMonitorCommentCandidates(c fiber.Ctx, monitors []corev1alpha1.RepositoryMonitor, payload githubIssueCommentWebhookPayload, target githubLabelTarget) ([]repositoryMonitorCommentCandidate, string, error) {
	ignoredReason := "comment is not a configured repository monitor command"
	var repositoryMonitors []*corev1alpha1.RepositoryMonitor
	var addressed []repositoryMonitorCommentCandidate
	for i := range monitors {
		monitor := &monitors[i]
		if !repositoryMonitorWebhookRepositoryMatches(monitor, payload.Repository) {
			continue
		}
		repositoryMonitors = append(repositoryMonitors, monitor)
		if !monitor.Spec.Triggers.GitHub.Comments.Enabled || repositoryMonitorWebhookSuspended(monitor) {
			continue
		}
		if parsed, ok := parseRepositoryMonitorCommentCommand(payload.Comment.Body, monitor.Spec.Triggers.GitHub.Comments.Prefix); ok {
			addressed = append(addressed, repositoryMonitorCommentCandidate{Monitor: monitor, Parsed: parsed})
		}
	}
	if len(addressed) == 0 {
		return nil, ignoredReason, nil
	}
	slices.SortFunc(addressed, func(a, b repositoryMonitorCommentCandidate) int {
		return compareRepositoryMonitorCommentPrecedence(a.Monitor, b.Monitor)
	})

	recordedIntents := map[types.NamespacedName]string{}
	for _, monitor := range repositoryMonitors {
		intent, recorded, err := h.recordedRepositoryMonitorCommentIntent(c, monitor, payload.Repository, payload.Comment.ID)
		if err != nil {
			return nil, "", err
		}
		if recorded {
			recordedIntents[types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}] = intent
		}
	}
	if len(recordedIntents) > 0 {
		ignoredReason = "comment was already handled by a repository monitor"
	}

	var candidates []repositoryMonitorCommentCandidate
	for _, candidate := range addressed {
		if len(recordedIntents) > 0 {
			candidate.Intent, candidate.Recorded = recordedIntents[types.NamespacedName{Namespace: candidate.Monitor.Namespace, Name: candidate.Monitor.Name}]
			if !candidate.Recorded {
				continue
			}
		} else {
			intent, ok := repositoryMonitorCommentIntent(candidate.Monitor, candidate.Parsed.Word)
			if !ok {
				ignoredReason = fmt.Sprintf("unknown comment command %q", candidate.Parsed.Word)
				continue
			}
			if target.IsPR && intent != commandIntentAsk {
				ignoredReason = fmt.Sprintf("comment command %q is not supported on pull requests", candidate.Parsed.Word)
				continue
			}
			candidate.Intent = intent
		}
		if repositoryMonitorAcceptsCommentTarget(candidate.Monitor, payload.Repository, target, candidate.Intent) {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, ignoredReason, nil
}

func (h *Handlers) repositoryMonitorCommentCandidatesInScope(ctx context.Context, candidates []repositoryMonitorCommentCandidate, ignoredReason string, target githubLabelTarget) ([]repositoryMonitorCommentCandidate, string, error) {
	if len(candidates) < 2 || candidates[0].Recorded || !target.IsPR {
		return candidates, ignoredReason, nil
	}
	accepts, err := h.repositoryMonitorCommentPullRequestScope(ctx, candidates, int64(target.Number))
	if err != nil {
		return nil, "", fiber.NewError(fiber.StatusServiceUnavailable, "failed to verify pull request scope for repository monitor commands")
	}
	var scoped []repositoryMonitorCommentCandidate
	for _, candidate := range candidates {
		if accepts(candidate.Monitor) {
			scoped = append(scoped, candidate)
		}
	}
	if len(scoped) == 0 {
		ignoredReason = "pull request is not in the scope of a matching repository monitor"
	}
	return scoped, ignoredReason, nil
}

func (h *Handlers) repositoryMonitorCommentPullRequestScope(ctx context.Context, candidates []repositoryMonitorCommentCandidate, number int64) (func(*corev1alpha1.RepositoryMonitor) bool, error) {
	for _, candidate := range candidates {
		token, err := h.repositoryMonitorGitHubToken(ctx, candidate.Monitor)
		if err != nil {
			continue
		}
		return controller.RepositoryMonitorAskPullRequestScope(ctx, monitorGitHubAPIBaseURL(), token, candidate.Monitor, number)
	}
	return nil, errors.New("no repository monitor credential available for scope lookup")
}

func compareRepositoryMonitorCommentPrecedence(a, b *corev1alpha1.RepositoryMonitor) int {
	return cmp.Or(
		a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Name, b.Name),
	)
}

func githubCommentAssociationRejected(association string) bool {
	switch strings.ToUpper(strings.TrimSpace(association)) {
	case "NONE", "CONTRIBUTOR", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "MANNEQUIN":
		return true
	default:
		return false
	}
}

func (h *Handlers) recordRepositoryMonitorCommentAssociationRejection(ctx context.Context, candidate repositoryMonitorCommentCandidate, payload githubIssueCommentWebhookPayload, target githubLabelTarget) error {
	metrics.RecordRepositoryMonitorCommand(candidate.Intent, githubCommandStatusPrefiltered)
	monitor := candidate.Monitor
	author := strings.ToLower(strings.TrimSpace(payload.Comment.User.Login))
	id := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, target.Kind, int64(target.Number), "", store.RepositoryMonitorEventCommandRejected, repositoryMonitorCommandReasonAssociation, author)
	existing, _, err := h.repositoryMonitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: id, Limit: 1})
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to inspect repository monitor comment rejection: %v", err))
	}
	if len(existing) > 0 {
		return nil
	}
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID:               id,
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		ItemKind:         target.Kind,
		ItemNumber:       int64(target.Number),
		EventType:        store.RepositoryMonitorEventCommandRejected,
		Actor:            repositoryMonitorWebhookEventActor,
		Summary:          fmt.Sprintf("Comment commands from %s on %s #%d not run: %s", author, strings.ReplaceAll(target.Kind, "_", " "), target.Number, repositoryMonitorCommandReasonAssociation),
		Metadata: map[string]any{
			store.RepositoryMonitorEventReasonField: repositoryMonitorCommandReasonAssociation,
			repositoryMonitorEventIntentField:       candidate.Intent,
			repositoryMonitorEventSourceField:       githubCommandEventSourceComment,
			repositoryMonitorEventSenderField:       author,
			"authorAssociation":                     strings.ToUpper(strings.TrimSpace(payload.Comment.AuthorAssociation)),
		},
		Policy: repositoryMonitorCommentAssociationPolicy,
	})
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to encode repository monitor comment rejection: %v", err))
	}
	if err := store.RecordRepositoryMonitorEvent(ctx, h.repositoryMonitorStore, event); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to record repository monitor comment rejection: %v", err))
	}
	return nil
}

func (h *Handlers) recordRepositoryMonitorCommentCommand(c fiber.Ctx, monitor *corev1alpha1.RepositoryMonitor, payload githubIssueCommentWebhookPayload, target githubLabelTarget, parsed repositoryMonitorCommentCommand, intent, delivery string) (githubRepositoryMonitorEventResult, error) {
	result := githubRepositoryMonitorEventResult{Matched: 1}
	if monitor.Spec.Triggers.GitHub.Comments.Requesters == nil {
		h.reportRepositoryMonitorCommentRequesters(c.Context(), monitor, false, false, nil)
	}
	commentID := strconv.FormatInt(payload.Comment.ID, 10)
	author := strings.TrimSpace(payload.Comment.User.Login)
	metadata := controller.RepositoryMonitorCommandContextMetadata(controller.SanitizeRepositoryMonitorCommandContext(parsed.Context), author, payload.Comment.HTMLURL)
	command, duplicate, err := h.recordRepositoryMonitorCommand(c, monitor, payload.Repository, target, intent, delivery, repositoryMonitorCommandIntake{
		Source:            githubCommandEventSourceComment,
		Command:           parsed.Word,
		CommentID:         commentID,
		CommentURL:        payload.Comment.HTMLURL,
		Author:            author,
		AuthorAssociation: payload.Comment.AuthorAssociation,
		DedupeKey:         repositoryMonitorCommentCommandDedupeKey(monitor, payload.Repository, commentID),
		PermissionAllowed: func(permission string) bool {
			return repositoryMonitorCommentPermissionAllowed(monitor, permission)
		},
		RequesterAdmitted: h.repositoryMonitorCommentRequesterCheck(monitor, target, author),
		Metadata:          metadata,
	})
	if errors.Is(err, store.ErrCapacity) {
		metrics.RecordRepositoryMonitorCommand(intent, "capacity")
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if duplicate {
		result.Duplicate++
	}
	result.CommandIDs = append(result.CommandIDs, command.ID)
	if command.Status == githubCommandStatusRecording {
		wakeErr := h.annotateRepositoryMonitorRunRequest(c, monitor, &store.MonitorRun{ID: command.ID})
		if err := h.finishRepositoryMonitorCommandRecording(c.Context(), monitor, command, metadata); err != nil {
			if wakeErr != nil {
				_ = h.annotateRepositoryMonitorRunRequest(c, monitor, &store.MonitorRun{ID: command.ID})
			}
			return result, err
		}
	}
	if command.Status != githubCommandStatusAccepted {
		return result, h.upsertRepositoryMonitorCommandWorkAction(c.Context(), monitor, command)
	}
	if command.Intent == commandIntentAsk {
		if err := h.annotateRepositoryMonitorRunRequest(c, monitor, &store.MonitorRun{ID: command.ID}); err != nil {
			return result, err
		}
		if !duplicate {
			result.AsksQueued++
		}
		return result, nil
	}
	run, queued, err := h.queueRepositoryMonitorCommandRunWithMetadata(c, monitor, command, target, metadata)
	if err != nil {
		return result, err
	}
	if queued {
		result.Queued++
		result.RunIDs = append(result.RunIDs, run.ID)
	} else {
		result.SkippedActive++
	}
	return result, nil
}

func (h *Handlers) repositoryMonitorCommentRequesterCheck(monitor *corev1alpha1.RepositoryMonitor, target githubLabelTarget, author string) func(context.Context) (bool, error) {
	if monitor.Spec.Triggers.GitHub.Comments.Requesters == nil {
		return nil
	}
	return func(ctx context.Context) (bool, error) {
		var admitted, skipped bool
		token, err := h.repositoryMonitorGitHubToken(ctx, monitor)
		if err == nil {
			admitted, skipped, err = controller.RepositoryMonitorCommentRequesterAdmitted(ctx, monitorGitHubAPIBaseURL(), token, monitor, target.Kind, int64(target.Number), author)
		}
		h.reportRepositoryMonitorCommentRequesters(ctx, monitor, skipped, admitted, err)
		return admitted, err
	}
}

func repositoryMonitorCommandContextDedupeKey(dedupe string, metadata map[string]any) string {
	digest, _ := metadata[controller.RepositoryMonitorCommandContextDigestMetadataKey].(string)
	if digest == "" {
		return dedupe
	}
	return dedupe + "|context:" + digest
}

func (h *Handlers) finishRepositoryMonitorCommandRecording(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, metadata map[string]any) error {
	command.Status = githubCommandStatusAccepted
	if err := h.upsertRepositoryMonitorCommandWorkActionWithMetadata(ctx, monitor, command, repositoryMonitorCommandRunID(command), metadata); err != nil {
		command.Status = githubCommandStatusRecording
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to record repository monitor command context: %v", err))
	}
	if command.Status != githubCommandStatusAccepted {
		return nil
	}
	if err := h.commitRepositoryMonitorCommentDecision(ctx, monitor, command); err != nil {
		command.Status = githubCommandStatusRecording
		return fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to accept repository monitor command: %v", err))
	}
	metrics.RecordRepositoryMonitorCommand(command.Intent, command.Status)
	return nil
}

func parseRepositoryMonitorCommentCommand(body, prefix string) (repositoryMonitorCommentCommand, bool) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || strings.ContainsFunc(prefix, isASCIISpace) {
		return repositoryMonitorCommentCommand{}, false
	}
	body = strings.TrimPrefix(body, "\ufeff")
	firstLine, rest, _ := strings.Cut(body, "\n")
	firstLine = strings.TrimRight(firstLine, "\r")
	line := strings.TrimLeft(firstLine, " \t")
	separator := strings.IndexAny(line, " \t")
	if separator < 0 || !strings.EqualFold(line[:separator], prefix) {
		return repositoryMonitorCommentCommand{}, false
	}
	line = strings.TrimLeft(line[separator:], " \t")
	end := strings.IndexFunc(line, isASCIISpace)
	word := line
	remainder := ""
	if end >= 0 {
		word, remainder = line[:end], line[end:]
	}
	if word == "" || len(word) > githubCommentCommandMaxCommandWord {
		return repositoryMonitorCommentCommand{}, false
	}
	commandContext := strings.TrimSpace(remainder)
	if rest != "" {
		commandContext = strings.TrimSpace(commandContext + "\n" + rest)
	}
	return repositoryMonitorCommentCommand{Word: strings.ToLower(word), Context: commandContext}, true
}

func isASCIISpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '\v' || r == '\f'
}

func repositoryMonitorCommentIntent(monitor *corev1alpha1.RepositoryMonitor, word string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if monitor == nil || word == "" {
		return "", false
	}
	commands := monitor.Spec.Triggers.GitHub.Comments.Commands
	if len(commands) == 0 {
		for _, intent := range repositoryMonitorCommentIntents {
			if word == intent {
				return intent, repositoryMonitorCommentIntentSupported(monitor, intent)
			}
		}
		return "", false
	}
	for _, command := range commands {
		if strings.EqualFold(strings.TrimSpace(command.Name), word) {
			intent := strings.TrimSpace(command.Intent)
			return intent, repositoryMonitorCommentIntentSupported(monitor, intent)
		}
	}
	return "", false
}

func repositoryMonitorCommentIntentSupported(monitor *corev1alpha1.RepositoryMonitor, intent string) bool {
	if !slices.Contains(repositoryMonitorCommentIntents, intent) {
		return false
	}
	if intent == commandIntentAsk {
		researcher := monitor.Spec.Agents.Researcher
		return researcher != nil && strings.TrimSpace(researcher.Name) != ""
	}
	return true
}

func repositoryMonitorAcceptsCommentTarget(monitor *corev1alpha1.RepositoryMonitor, repo githubWebhookRepository, target githubLabelTarget, intent string) bool {
	if intent != commandIntentAsk || !target.IsPR {
		return repositoryMonitorAcceptsCommandTarget(monitor, repo, target, intent)
	}
	if monitor == nil || repositoryMonitorWebhookSuspended(monitor) || !repositoryMonitorWebhookRepositoryMatches(monitor, repo) {
		return false
	}
	if strings.TrimSpace(target.State) != "" && !strings.EqualFold(strings.TrimSpace(target.State), "open") {
		return false
	}
	return repositoryMonitorPullRequestsEnabled(monitor.Spec)
}

func repositoryMonitorCommentPermissionAllowed(monitor *corev1alpha1.RepositoryMonitor, permission string) bool {
	return monitor != nil && controller.RepositoryMonitorCommentPermissionAllowed(&monitor.Spec, permission)
}

func (h *Handlers) recordedRepositoryMonitorCommentIntent(c fiber.Ctx, monitor *corev1alpha1.RepositoryMonitor, repo githubWebhookRepository, commentID int64) (string, bool, error) {
	commandID := repositoryMonitorCommandID(repositoryMonitorCommentCommandDedupeKey(monitor, repo, strconv.FormatInt(commentID, 10)))
	existing, err := h.repositoryMonitorStore.GetCommandEvent(c.Context(), monitor.Namespace, commandID)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fiber.NewError(fiber.StatusInternalServerError, fmt.Sprintf("failed to inspect repository monitor command: %v", err))
	}
	return existing.Intent, true, nil
}

func repositoryMonitorCommentCommandDedupeKey(monitor *corev1alpha1.RepositoryMonitor, repo githubWebhookRepository, commentID string) string {
	return strings.Join([]string{monitor.Namespace, monitor.Name, githubCommandEventSourceComment, strings.ToLower(strings.TrimSpace(repo.FullName)), commentID}, "|")
}

func repositoryMonitorWebhookRepositoryMatches(monitor *corev1alpha1.RepositoryMonitor, repo githubWebhookRepository) bool {
	owner, repository, err := parseRepositoryMonitorGitHubURL(monitor.Spec.RepoURL)
	return err == nil && strings.EqualFold(strings.TrimSpace(repo.FullName), owner+"/"+repository)
}

func githubCommentFromBot(payload githubIssueCommentWebhookPayload) bool {
	for _, user := range []githubWebhookUser{payload.Comment.User, payload.Sender} {
		if strings.EqualFold(strings.TrimSpace(user.Type), githubWebhookUserTypeBot) || strings.HasSuffix(strings.ToLower(strings.TrimSpace(user.Login)), "[bot]") {
			return true
		}
	}
	app := strings.TrimSpace(string(payload.Comment.PerformedViaGitHubApp))
	return app != "" && app != "null"
}

func (h *Handlers) repositoryMonitorCommentFromMonitorIdentity(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, login string) (bool, error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return false, fmt.Errorf("GitHub comment author is missing")
	}
	token, err := h.repositoryMonitorGitHubToken(ctx, monitor)
	if err != nil {
		return false, err
	}
	if strings.HasPrefix(token, githubInstallationTokenPrefix) {
		return false, nil
	}
	baseURL := monitorGitHubAPIBaseURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/user", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", strings.Join([]string{githubAuthorizationBearer, token}, " "))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("GitHub identity lookup failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("GitHub identity lookup returned %d", resp.StatusCode)
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(data, &user); err != nil || strings.TrimSpace(user.Login) == "" {
		return false, fmt.Errorf("GitHub identity lookup returned no login")
	}
	return strings.EqualFold(strings.TrimSpace(user.Login), login), nil
}

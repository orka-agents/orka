package controller

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	RepositoryMonitorDefaultCommentAssetBaseURL = "https://orka-agents.github.io/orka/bot/v1"
	repositoryMonitorCommentHomeURL             = "https://orka-agents.github.io/orka/"
	repositoryMonitorCommentImagesURL           = repositoryMonitorCommentHomeURL + "docs/repository-monitors#comment-images"
	repositoryMonitorIssueActionPRCreated       = "github_pr_created"

	repositoryMonitorBadgeWorking   = "working"
	repositoryMonitorBadgeDone      = "done"
	repositoryMonitorBadgeFixed     = "fixed"
	repositoryMonitorBadgeNeedsYou  = "needs-you"
	repositoryMonitorBadgeFailed    = "failed"
	repositoryMonitorBadgeNext      = "next"
	repositoryMonitorBadgeSkipped   = "skipped"
	repositoryMonitorBadgeQueued    = "queued"
	repositoryMonitorBadgePaused    = "paused"
	repositoryMonitorBadgeNoChange  = "no-change"
	repositoryMonitorBadgePassed    = "passed"
	repositoryMonitorBadgeChanges   = "changes-requested"
	repositoryMonitorBadgeSecurity  = "security-sensitive"
	repositoryMonitorPanelLive      = "live"
	repositoryMonitorPanelQueued    = "queued"
	repositoryMonitorPanelWaiting   = "waiting"
	repositoryMonitorPanelPaused    = "paused"
	repositoryMonitorPanelNeedsYou  = "needs-you"
	repositoryMonitorPanelFailed    = "failed"
	repositoryMonitorSkipNeedsHuman = "needs_human"
	repositoryMonitorButtonPR       = "pull-request"
	repositoryMonitorButtonThread   = "thread"
	repositoryMonitorButtonQuestion = "question"
	repositoryMonitorSkipDecompose  = "implementation_plan_requires_decomposition"

	repositoryMonitorIssueCommandLimit = 20
)

var repositoryMonitorVerdictBadges = map[string]string{
	repositoryMonitorReviewVerdictPassed:            repositoryMonitorBadgePassed,
	repositoryMonitorReviewVerdictNeedsChanges:      repositoryMonitorBadgeChanges,
	repositoryMonitorReviewVerdictNeedsHuman:        repositoryMonitorBadgeNeedsYou,
	repositoryMonitorReviewVerdictSecuritySensitive: repositoryMonitorBadgeSecurity,
}

var repositoryMonitorButtonLabels = map[string]string{
	repositoryMonitorButtonPR:       "View pull request",
	repositoryMonitorButtonThread:   "View thread",
	repositoryMonitorButtonQuestion: "View question",
}

var repositoryMonitorPanelAlts = map[string]string{
	repositoryMonitorPanelLive:     "Orka is working",
	repositoryMonitorPanelQueued:   "Orka has this queued",
	repositoryMonitorPanelWaiting:  "Orka is waiting",
	repositoryMonitorPanelPaused:   "Orka is paused",
	repositoryMonitorPanelNeedsYou: "Orka needs you",
	repositoryMonitorPanelFailed:   "Orka failed",
}

var (
	repositoryMonitorPriorityBadge = regexp.MustCompile(`^P[0-3]$`)
	repositoryMonitorVerdictToken  = regexp.MustCompile(`^[a-z_]{1,40}$`)
	repositoryMonitorReasonCode    = regexp.MustCompile(`^[a-z0-9_.:-]{1,80}$`)
	repositoryMonitorDetailsTag    = regexp.MustCompile(`(?i)<(/?(?:details|summary)\b)`)
)

type repositoryMonitorCommentArt struct {
	baseURL string
}

func newRepositoryMonitorCommentArt(raw string) repositoryMonitorCommentArt {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" || len(raw) > 200 || strings.ContainsAny(raw, "\"'<>[]`\\?#& \t\r\n") {
		return repositoryMonitorCommentArt{}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != urlSchemeHTTPS || parsed.Host == "" || parsed.User != nil {
		return repositoryMonitorCommentArt{}
	}
	return repositoryMonitorCommentArt{baseURL: raw}
}

func (r *RepositoryMonitorReconciler) commentArt() repositoryMonitorCommentArt {
	return newRepositoryMonitorCommentArt(r.CommentAssetBaseURL)
}

func (a repositoryMonitorCommentArt) image(name, label, href string) string {
	if a.baseURL == "" {
		return "**" + label + "**"
	}
	return fmt.Sprintf(`<a href="%s"><img alt="%s" height="20" align="absmiddle" src="%s/badge-%s.svg"></a>`, html.EscapeString(firstNonEmptyString(href, repositoryMonitorCommentImagesURL)), label, a.baseURL, name)
}

func (a repositoryMonitorCommentArt) badge(name string) string {
	if name == repositoryMonitorBadgeSkipped {
		return "**Skipped**"
	}
	return a.image(name, repositoryMonitorHumanize(name), "")
}

func (a repositoryMonitorCommentArt) panel(name string) string {
	alt := repositoryMonitorPanelAlts[name]
	if a.baseURL == "" || alt == "" {
		return ""
	}
	return fmt.Sprintf(`<a href="%s"><picture><source media="(prefers-color-scheme: dark)" srcset="%s/panel-%s-dark.svg"><img alt="%s" width="760" src="%s/panel-%s-light.svg"></picture></a>`, repositoryMonitorCommentHomeURL, a.baseURL, name, alt, a.baseURL, name)
}

func (a repositoryMonitorCommentArt) linkedBadge(name, href string) string {
	if href == "" || a.baseURL != "" {
		return a.badge(name)
	}
	return "[" + a.badge(name) + "](" + href + ")"
}

func (a repositoryMonitorCommentArt) button(name, href string) string {
	label := repositoryMonitorButtonLabels[name]
	if a.baseURL == "" || label == "" || href == "" || strings.ContainsAny(href, "\"'<>`\\ \t\r\n") {
		return ""
	}
	return fmt.Sprintf(`<a href="%s"><picture><source media="(prefers-color-scheme: dark)" srcset="%s/button-%s-dark.svg"><img alt="%s" height="24" align="absmiddle" src="%s/button-%s-light.svg"></picture></a>`, href, a.baseURL, name, label, a.baseURL, name)
}

func repositoryMonitorWebHost(apiBaseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(apiBaseURL))
	if err != nil || parsed.Scheme != urlSchemeHTTPS || parsed.Host == "" || strings.EqualFold(parsed.Host, "api.github.com") || !strings.HasPrefix(parsed.Path, "/api/") {
		return "github.com"
	}
	return parsed.Host
}

func repositoryMonitorPullRequestLink(raw, webHost, owner, repository string, number int64) string {
	if number <= 0 || owner == "" || repository == "" || strings.ContainsAny(raw, "\"'<>()[]`\\ \t\r\n") {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != urlSchemeHTTPS || !strings.EqualFold(parsed.Host, webHost) || parsed.User != nil ||
		parsed.RawPath != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return ""
	}
	if !strings.EqualFold(parsed.Path, fmt.Sprintf("/%s/%s/pull/%d", owner, repository, number)) {
		return ""
	}
	return parsed.String()
}

func (a repositoryMonitorCommentArt) priority(priority string, href ...string) string {
	priority = strings.ToUpper(repositoryMonitorOneLine(priority))
	if a.baseURL != "" && repositoryMonitorPriorityBadge.MatchString(priority) {
		return a.image(strings.ToLower(priority), priority, firstNonEmptyString(href...))
	}
	return security.MarkdownCodeSpan(firstNonEmptyString(sanitizeRepositoryMonitorReviewText(priority, 16), "P?"))
}

func (a repositoryMonitorCommentArt) inlineTitle(priority, title string) string {
	priority = strings.ToUpper(repositoryMonitorOneLine(priority))
	if a.baseURL != "" && repositoryMonitorPriorityBadge.MatchString(priority) {
		return a.priority(priority) + " **" + title + "**"
	}
	label := strings.NewReplacer("`", "", "*", "").Replace(sanitizeRepositoryMonitorPublishedText(priority, 16))
	return "**" + firstNonEmptyString(strings.TrimSpace(label), "P?") + ": " + title + "**"
}

func (a repositoryMonitorCommentArt) verdict(verdict string) string {
	if name, ok := repositoryMonitorVerdictBadges[strings.TrimSpace(verdict)]; ok {
		return a.badge(name)
	}
	return "**" + firstNonEmptyString(repositoryMonitorHumanize(sanitizeRepositoryMonitorPublishedText(repositoryMonitorOneLine(verdict), 80)), "No verdict") + "**"
}

func repositoryMonitorOneLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func repositoryMonitorHumanize(value string) string {
	value = strings.TrimSpace(strings.NewReplacer("_", " ", "-", " ").Replace(value))
	first, size := utf8.DecodeRuneInString(value)
	if size == 0 {
		return ""
	}
	return string(unicode.ToUpper(first)) + value[size:]
}

func repositoryMonitorFindingLocation(finding repositoryMonitorReviewFinding) string {
	location := sanitizeRepositoryMonitorReviewText(repositoryMonitorOneLine(finding.File), 300)
	if location == "" {
		return ""
	}
	if finding.Line > 0 {
		location = fmt.Sprintf("%s:%d", location, finding.Line)
	}
	return security.MarkdownCodeSpan(location)
}

func repositoryMonitorValidationHeadline(status string) string {
	if status == repositoryMonitorValidationStatusNotRun {
		return "Validation was not run"
	}
	return "Validation " + strings.ToLower(repositoryMonitorHumanize(status))
}

func repositoryMonitorIssueTrack(done int, current string) []string {
	track := make([]string, 3)
	for i := range track {
		switch {
		case i < done:
			track[i] = repositoryMonitorBadgeDone
		case i == done && current != "":
			track[i] = current
		default:
			track[i] = repositoryMonitorBadgeNext
		}
	}
	return track
}

type repositoryMonitorIssueStage struct {
	headline string
	panel    string
	track    []string
}

func repositoryMonitorIssueStageFor(item *store.MonitorItem, actionKind string) repositoryMonitorIssueStage {
	stage := 0
	switch actionKind {
	case repositoryMonitorIssueActionImplementation:
		stage = 1
	case repositoryMonitorIssueActionMutateToPR:
		stage = 2
	}
	tracked := func(headline, panel string, done int, current string) repositoryMonitorIssueStage {
		return repositoryMonitorIssueStage{headline: headline, panel: panel, track: repositoryMonitorIssueTrack(done, current)}
	}
	switch phase := firstNonEmptyString(strings.TrimSpace(item.WorkflowPhase), repositoryMonitorIssuePhaseDiscovered); phase {
	case repositoryMonitorIssuePhasePlanQueued:
		return tracked("Plan queued", repositoryMonitorPanelQueued, 0, repositoryMonitorBadgeQueued)
	case repositoryMonitorIssuePhasePlanning:
		return tracked("Orka is planning this issue", repositoryMonitorPanelLive, 0, repositoryMonitorBadgeWorking)
	case repositoryMonitorIssuePhasePlanReady, repositoryMonitorIssuePhasePlanned:
		return tracked("Plan ready", repositoryMonitorPanelWaiting, 1, "")
	case repositoryMonitorWorkActionStatusQueued:
		return tracked("Implementation queued", repositoryMonitorPanelQueued, 1, repositoryMonitorBadgeQueued)
	case repositoryMonitorIssuePhaseImplementationQueued, repositoryMonitorIssuePhaseImplementing:
		return tracked("Orka is implementing this issue", repositoryMonitorPanelLive, 1, repositoryMonitorBadgeWorking)
	case repositoryMonitorIssuePhasePatchReady, repositoryMonitorIssuePhaseMutationQueued, repositoryMonitorIssuePhaseMutatingToPR:
		return tracked("Orka is opening a pull request", repositoryMonitorPanelLive, 2, repositoryMonitorBadgeWorking)
	case repositoryMonitorIssuePhasePROpened:
		return tracked("Pull request opened", "", 3, "")
	case repositoryMonitorIssuePhaseComplete:
		return tracked("Done", "", 3, "")
	case repositoryMonitorIssuePhasePaused:
		return tracked("Paused", repositoryMonitorPanelPaused, stage, repositoryMonitorBadgePaused)
	case repositoryMonitorIssuePhaseBlocked:
		switch strings.TrimSpace(item.SkipReason) {
		case repositoryMonitorReviewVerdictFailed, repositoryMonitorImplementationRejectedBeforePublication:
			return tracked("This run failed", repositoryMonitorPanelFailed, stage, repositoryMonitorBadgeFailed)
		case repositoryMonitorIssueSkipStoppedByCommand:
			return tracked("Stopped by a maintainer", repositoryMonitorPanelPaused, stage, repositoryMonitorBadgePaused)
		case repositoryMonitorSkipDecompose:
			return tracked("Needs you: this plan is too big for one change", repositoryMonitorPanelNeedsYou, stage, repositoryMonitorBadgeNeedsYou)
		}
		return tracked("Needs you", repositoryMonitorPanelNeedsYou, stage, repositoryMonitorBadgeNeedsYou)
	case repositoryMonitorIssuePhaseTriageQueued, repositoryMonitorIssuePhaseResearchQueued:
		return repositoryMonitorIssueStage{headline: repositoryMonitorHumanize(phase), panel: repositoryMonitorPanelQueued}
	case repositoryMonitorIssuePhaseTriaging, repositoryMonitorIssuePhaseResearching:
		return repositoryMonitorIssueStage{headline: "Orka is " + phase + " this issue", panel: repositoryMonitorPanelLive}
	default:
		return repositoryMonitorIssueStage{headline: repositoryMonitorHumanize(sanitizeRepositoryMonitorPublicCommentText(repositoryMonitorOneLine(phase)))}
	}
}

func repositoryMonitorIssueBlockNote(item *store.MonitorItem) string {
	reason := strings.TrimSpace(item.SkipReason)
	switch reason {
	case "":
		return ""
	case repositoryMonitorSkipDecompose:
		command := "orka "
		if item.MonitorNamespace != "" {
			command += "-n " + item.MonitorNamespace + " "
		}
		command = sanitizeRepositoryMonitorPublicCommentText(fmt.Sprintf("%smonitor issue decompose %s %d", command, item.MonitorName, item.Number))
		return "> [!WARNING]\n> **Split this issue to continue.** Use the monitor decompose API or CLI operation: `" + command + "`."
	case repositoryMonitorReviewVerdictFailed, repositoryMonitorImplementationRejectedBeforePublication:
		return "> [!CAUTION]\n> **This run failed.** The update below says what happened."
	case repositoryMonitorSkipNeedsHuman:
		return "> [!WARNING]\n> **Orka needs a person to decide.** The update below says what is needed."
	case repositoryMonitorIssueSkipStoppedByCommand:
		return "> [!NOTE]\n> **A maintainer stopped Orka on this issue.**"
	case repositoryMonitorImplementationAttemptBudget:
		return "> [!WARNING]\n> **Implementation attempt budget exhausted** (\x60" + reason + "\x60). To reset it, run \x60" + repositoryMonitorIssueResetAttemptsCommand(item) + "\x60."
	}
	note := "> [!WARNING]\n> **Blocked:** " + strings.ToLower(repositoryMonitorHumanize(sanitizeRepositoryMonitorPublicCommentText(repositoryMonitorOneLine(reason))))
	if repositoryMonitorReasonCode.MatchString(reason) && sanitizeRepositoryMonitorPublicCommentText(reason) == reason {
		note += " (`" + reason + "`)"
	}
	return note + "."
}

func repositoryMonitorIssueResetAttemptsCommand(item *store.MonitorItem) string {
	command := "orka "
	if item.MonitorNamespace != "" {
		command += "-n " + item.MonitorNamespace + " "
	}
	return sanitizeRepositoryMonitorPublicCommentText(fmt.Sprintf("%smonitor issue reset-attempts %s %d", command, item.MonitorName, item.Number))
}

func repositoryMonitorIssuePlanDetails(payload map[string]any) []string {
	var sections []string
	if steps := repositoryMonitorIssuePayloadList(payload, "steps", 30); len(steps) > 0 {
		noun := "steps"
		if len(steps) == 1 {
			noun = "step"
		}
		sections = append(sections, repositoryMonitorIssueDetails(fmt.Sprintf("Plan (%d %s)", len(steps), noun), steps, true))
	}
	if criteria := repositoryMonitorIssuePayloadList(payload, "acceptanceCriteria", 30); len(criteria) > 0 {
		sections = append(sections, repositoryMonitorIssueDetails(fmt.Sprintf("Acceptance criteria (%d)", len(criteria)), criteria, false))
	}
	if commands := repositoryMonitorIssuePayloadCommands(payload); commands != "" {
		sections = append(sections, "<details><summary>How it will be checked</summary>\n\n"+commands+"\n\n</details>")
	}
	return sections
}

func repositoryMonitorIssueCommandPublishable(text string) bool {
	return utf8.RuneCountInString(text) <= 500 && !strings.Contains(text, "<!-- orka") && redactRepositoryMonitorReviewText(text) == text
}

func repositoryMonitorIssuePayloadCommands(payload map[string]any) string {
	raw, _ := payload["validationCommands"].([]any)
	var commands []string
	withheld := 0
	for _, entry := range raw {
		text, _ := entry.(string)
		if strings.TrimSpace(text) == "" {
			continue
		}
		switch {
		case !repositoryMonitorIssueCommandPublishable(text):
			withheld++
		case len(commands) < repositoryMonitorIssueCommandLimit:
			commands = append(commands, text)
		}
	}
	var parts []string
	if len(commands) > 0 {
		separator := "\n"
		if slices.ContainsFunc(commands, func(command string) bool { return strings.Contains(command, "\n") }) {
			separator = "\n\n"
		}
		body := strings.Join(commands, separator)
		fence := strings.Repeat("`", max(3, repositoryMonitorLongestBacktickRun(body)+1))
		parts = append(parts, fence+"sh\n"+body+"\n"+fence)
	}
	if withheld > 0 {
		message := fmt.Sprintf("%d commands were withheld because they were too long or contained a credential or an Orka marker.", withheld)
		if withheld == 1 {
			message = "1 command was withheld because it was too long or contained a credential or an Orka marker."
		}
		parts = append(parts, message)
	}
	return strings.Join(parts, "\n\n")
}

func repositoryMonitorIssuePayloadList(payload map[string]any, key string, limit int) []string {
	raw, _ := payload[key].([]any)
	items := make([]string, 0, min(len(raw), limit))
	for _, entry := range raw {
		text, _ := entry.(string)
		if text = sanitizeRepositoryMonitorPublishedText(repositoryMonitorOneLine(text), 500); text != "" {
			items = append(items, text)
		}
		if len(items) == limit {
			break
		}
	}
	return items
}

func repositoryMonitorIssueDetails(summary string, items []string, ordered bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<details><summary>%s</summary>\n\n", summary)
	for i, entry := range items {
		if ordered {
			fmt.Fprintf(&b, "%d. %s\n", i+1, entry)
		} else {
			fmt.Fprintf(&b, "- %s\n", entry)
		}
	}
	b.WriteString("\n</details>")
	return b.String()
}

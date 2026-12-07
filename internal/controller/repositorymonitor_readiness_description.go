package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorReadinessDescriptionLimit = 140
	repositoryMonitorReadinessTargetURLLimit   = 2048
)

func repositoryMonitorReadinessDescription(text string) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if utf8.RuneCountInString(text) <= repositoryMonitorReadinessDescriptionLimit {
		return text
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:repositoryMonitorReadinessDescriptionLimit-1])) + "…"
}

func repositoryMonitorBlockedDescription(item *store.MonitorItem, label string) string {
	if item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
		return "Automation is paused: a maintainer stopped it on this pull request."
	}
	if label == "" {
		return "Automation is paused or blocked by repository policy."
	}
	return repositoryMonitorReadinessDescription("Automation is paused: the " + label + " label is set.")
}

func repositoryMonitorActiveActionDescription(action store.WorkAction) string {
	var what string
	switch action.DesiredAction {
	case "review":
		what = "Reviewing this commit"
	case "repair":
		what = "Repairing review findings on this commit"
	case repositoryMonitorCommandIntentFixCI:
		what = "Repairing failing CI on this commit"
	case repositoryMonitorCommandIntentUpdateBranch:
		what = "Updating this branch from its base"
	default:
		return "Waiting for current-head workflow actions to finish."
	}
	if action.Status == store.RepositoryMonitorWorkActionStatusRetryPending {
		what = "Retrying: " + strings.ToLower(what[:1]) + what[1:]
	}
	if action.Attempt > 1 {
		what = fmt.Sprintf("%s (attempt %d)", what, action.Attempt)
	}
	return repositoryMonitorReadinessDescription(what + ".")
}

func repositoryMonitorRepairInProgressDescription(state string) string {
	if strings.TrimSpace(state) == repositoryMonitorRepairPhaseQueued {
		return "Repair is queued for this commit."
	}
	return "Repair is in progress."
}

func repositoryMonitorReviewOutcomeDescription(verdict string) string {
	switch verdict {
	case repositoryMonitorReviewVerdictNeedsHuman:
		return "Needs you: the review of this commit asks for a person to decide."
	case repositoryMonitorReviewVerdictSecuritySensitive:
		return "Needs you: the review marked this commit security-sensitive."
	default:
		return "The review of this commit did not complete, so readiness is not established."
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReadinessTargetURL(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, headSHA string, sharedHead bool) (string, error) {
	if sharedHead || r.Store == nil || item == nil || strings.TrimSpace(item.LastReviewID) == "" {
		return "", nil
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if record.MonitorName != monitor.Name || record.Kind != repositoryMonitorPullRequestKind || record.Number != item.Number || record.HeadSHA != headSHA {
		return "", nil
	}
	return repositoryMonitorReadinessSafeTargetURL(record.GitHubCommentURL), nil
}

func repositoryMonitorReadinessSafeTargetURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > repositoryMonitorReadinessTargetURLLimit {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != urlSchemeHTTPS || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	return parsed.String()
}

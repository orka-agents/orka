package api

import (
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestRepositoryMonitorPullRequestAuthorsRejectIssueImplementationAPI(t *testing.T) {
	t.Parallel()
	spec := corev1alpha1.RepositoryMonitorSpec{RepoURL: "https://github.com/orka-agents/orka"}
	spec.Targets.PullRequests.Authors = []string{"alice"}
	if err := validateRepositoryMonitorSupportedTargets(spec); err != nil {
		t.Fatalf("authors without issue implementation: %v", err)
	}
	spec.Targets.Issues.Enabled = true
	spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	if err := validateRepositoryMonitorSupportedTargets(spec); err == nil || !strings.Contains(err.Error(), "spec.targets.pullRequests.authors") {
		t.Fatalf("authors with issue implementation error = %v, want rejection", err)
	}
	disabled := false
	spec.IssueWorkflow.Implementation.Enabled = &disabled
	if err := validateRepositoryMonitorSupportedTargets(spec); err != nil {
		t.Fatalf("authors with implementation disabled: %v", err)
	}
}

func TestRepositoryMonitorPullRequestAuthorsWebhookScope(t *testing.T) {
	t.Parallel()
	monitor := &corev1alpha1.RepositoryMonitor{Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: "https://github.com/orka-agents/orka"}}
	monitor.Spec.Review.ExactEventEnabled = true
	monitor.Spec.Repair.Enabled = true
	monitor.Spec.Repair.ExternalComments.Enabled = true
	repo := githubWebhookRepository{FullName: "orka-agents/orka"}
	other := githubLabelTarget{IsPR: true, BaseBranch: "main", Author: "bob"}
	if !repositoryMonitorAcceptsPullRequestEvent(monitor, repo, other, "") || !repositoryMonitorAcceptsExternalReviewCommentEvent(monitor, repo, other) {
		t.Fatal("unset authors must accept every pull request event")
	}

	monitor.Spec.Targets.PullRequests.Authors = []string{"Alice", "dependabot[bot]"}
	if repositoryMonitorAcceptsPullRequestEvent(monitor, repo, other, "") {
		t.Fatal("pull request event from another author was accepted")
	}
	if repositoryMonitorAcceptsExternalReviewCommentEvent(monitor, repo, other) {
		t.Fatal("external review event on a pull request from another author was accepted")
	}
	for _, author := range []string{"alice", "ALICE", "Dependabot[bot]"} {
		own := githubLabelTarget{IsPR: true, BaseBranch: "main", Author: author}
		if !repositoryMonitorAcceptsPullRequestEvent(monitor, repo, own, "") || !repositoryMonitorAcceptsExternalReviewCommentEvent(monitor, repo, own) {
			t.Fatalf("event from selected author %q was rejected", author)
		}
	}

	if !repositoryMonitorWebhookAuthorAdmitted(monitor.Spec, githubLabelTarget{IsPR: true, IncompletePR: true}) {
		t.Fatal("a pull request target without its author must be left to the controller to scope")
	}

	monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
	if repositoryMonitorAcceptsPullRequestEvent(monitor, repo, githubLabelTarget{IsPR: true, BaseBranch: "main", Author: "alice"}, "") {
		t.Fatal("selected author without the include label was accepted")
	}
	if repositoryMonitorAcceptsPullRequestEvent(monitor, repo, githubLabelTarget{IsPR: true, BaseBranch: "main", Author: "bob", Labels: []string{"orka:review"}}, "") {
		t.Fatal("labelled pull request from another author was accepted")
	}
	if !repositoryMonitorAcceptsPullRequestEvent(monitor, repo, githubLabelTarget{IsPR: true, BaseBranch: "main", Author: "alice", Labels: []string{"orka:review"}}, "") {
		t.Fatal("labelled pull request from a selected author was rejected")
	}
}

func TestGitHubWebhookPayloadTargetCarriesPullRequestAuthor(t *testing.T) {
	t.Parallel()
	payload := githubLabelWebhookPayload{PullRequest: &githubWebhookPullRequest{Number: 3, User: githubWebhookUser{Login: "alice"}}}
	target, ok := payload.target()
	if !ok || target.Author != "alice" {
		t.Fatalf("target = %#v ok=%t, want the pull request author", target, ok)
	}
}

func TestRepositoryMonitorCommandsReachControllerForAuthorMismatch(t *testing.T) {
	t.Parallel()
	monitor := &corev1alpha1.RepositoryMonitor{Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: "https://github.com/orka-agents/orka"}}
	monitor.Spec.Triggers.GitHub.Labels.Enabled = true
	monitor.Spec.Targets.PullRequests.Authors = []string{"alice"}
	repo := githubWebhookRepository{FullName: "orka-agents/orka"}
	target := githubLabelTarget{IsPR: true, BaseBranch: "main", State: "open", Author: "bob"}
	if !repositoryMonitorAcceptsLabelCommand(monitor, repo, target, commandIntentFixCI) {
		t.Fatal("a command on a pull request from another author must be recorded so the controller refuses it with a typed reason")
	}
}

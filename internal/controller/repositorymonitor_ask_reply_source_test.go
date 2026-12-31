package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const (
	askSourceMonitoredRepo = "https://github.com/orka-agents/orka"
	askSourceOtherRepo     = "https://github.com/orka-agents/private-plans"
)

func TestRepositoryMonitorGatedAskWithholdsAnAnswerReadFromAnotherSource(t *testing.T) {
	for name, tc := range map[string]struct {
		source corev1alpha1.WorkspaceConfig
		posted bool
	}{
		"monitored repository": {
			source: corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "github-token"}},
			posted: true,
		},
		"another repository": {
			source: corev1alpha1.WorkspaceConfig{GitRepo: askSourceOtherRepo, ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: "github-token"}},
		},
		"another credential": {
			source: corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: repositoryMonitorTestReadCredential}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newGatedAskTestEnv(t)
			env.queue(t)
			target := &repositoryMonitorAskTarget{Kind: repositoryMonitorIssueKind, Number: 77, BaseBranch: "main"}
			task := env.reconciler.buildRepositoryMonitorAskTask(env.monitor, env.command(t, gatedAskID), target, "orka-agents", "orka", corev1alpha1.AgentReference{Name: "researcher"}, nil)
			task.Spec.Workspace.GitRepo = tc.source.GitRepo
			task.Spec.Workspace.ReadCredentialRef = tc.source.ReadCredentialRef
			if err := controllerutil.SetControllerReference(env.monitor, task, env.reconciler.Scheme); err != nil {
				t.Fatalf("own task: %v", err)
			}
			if err := env.reconciler.Create(t.Context(), task); err != nil {
				t.Fatalf("create task: %v", err)
			}
			env.reconcile(t)
			if action := env.action(t, gatedAskID); action.TaskName != task.Name {
				t.Fatalf("action task = %q, want the existing Task adopted", action.TaskName)
			}
			env.answer(t, task, gatedAskPlainAnswer)
			if tc.posted {
				env.reconcile(t)
				if replies := env.github.replyBodies(); len(replies) != 1 {
					t.Fatalf("replies = %d, want one", len(replies))
				}
				return
			}
			env.requireWithheld(t)
			if _, provenance := env.decision(t); !slices.Equal(provenance.Rules, []replypolicy.Rule{replypolicy.RuleScope}) {
				t.Fatalf("provenance rules = %q, want the scope rule only", provenance.Rules)
			}
		})
	}
}

func TestRepositoryMonitorGatedAskPostsAnswersAboutPullRequests(t *testing.T) {
	env := newGatedAskTestEnv(t)
	env.addAsk(t, gatedAskID, repositoryMonitorPullRequestKind, 88, "summarize")
	env.updateLiveMonitor(t, func(live *corev1alpha1.RepositoryMonitor) { live.Spec = env.monitor.DeepCopy().Spec })
	env.updateCommand(t, func(command *store.CommandEvent) {
		command.AuthorAssociation = "MEMBER"
		command.CommentURL = "https://github.com/orka-agents/orka/pull/88#issuecomment-555"
	})
	env.reconcile(t)
	tasks := env.tasks(t)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want one", len(tasks))
	}
	env.answer(t, &tasks[0], gatedAskPlainAnswer)
	env.reconcile(t)
	if replies := env.github.replyBodies(); len(replies) != 1 {
		t.Fatalf("replies = %d, want one", len(replies))
	}
}

func TestRepositoryMonitorAskReadLabelledSource(t *testing.T) {
	const head, fork = "head-sha", "https://github.com/contributor/orka.git"
	credential := func(name, key string) *corev1alpha1.WorkspaceCredentialReference {
		return &corev1alpha1.WorkspaceCredentialReference{Name: name, Key: key}
	}
	for name, tc := range map[string]struct {
		kind      string
		workspace *corev1alpha1.WorkspaceConfig
		want      bool
	}{
		"issue":                       {kind: repositoryMonitorIssueKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, Branch: "main", ReadCredentialRef: credential("reader", "")}, want: true},
		"defaulted credential key":    {kind: repositoryMonitorIssueKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, Branch: "main", ReadCredentialRef: credential("reader", repositoryMonitorTokenKey)}, want: true},
		"another credential key":      {kind: repositoryMonitorIssueKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, Branch: "main", ReadCredentialRef: credential("reader", "other")}},
		"no workspace":                {kind: repositoryMonitorIssueKind},
		"fork read without a secret":  {kind: repositoryMonitorPullRequestKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: fork, Ref: head}, want: true},
		"fork read with a credential": {kind: repositoryMonitorPullRequestKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: fork, Ref: head, ReadCredentialRef: credential("reader", "")}},
		"fork read for an issue":      {kind: repositoryMonitorIssueKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: fork, Ref: head}},
		"wrong issue branch":          {kind: repositoryMonitorIssueKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: askSourceMonitoredRepo, Branch: "other", ReadCredentialRef: credential("reader", "")}},
		"another github fork":         {kind: repositoryMonitorPullRequestKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: askSourceOtherRepo, Ref: head}},
		"another host":                {kind: repositoryMonitorPullRequestKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: "https://git.example/orka.git", Ref: head}},
		"another commit":              {kind: repositoryMonitorPullRequestKind, workspace: &corev1alpha1.WorkspaceConfig{GitRepo: fork, Ref: "other-sha"}},
	} {
		t.Run(name, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("ask-source")
			monitor.Spec.ReadCredentialRef = &corev1.LocalObjectReference{Name: "reader"}
			target := &repositoryMonitorAskTarget{Kind: tc.kind, BaseBranch: "main", GitRepo: askSourceMonitoredRepo}
			if tc.kind == repositoryMonitorPullRequestKind {
				target.pr = &repositoryMonitorPullRequest{HeadRepo: "contributor/orka", HeadRepoURL: fork, HeadSHA: head}
				target.GitRepo = fork
				target.HeadSHA = head
			}
			reply := repositoryMonitorAskReply{
				target:     target,
				monitor:    monitor,
				command:    &store.CommandEvent{Kind: tc.kind},
				action:     &store.WorkAction{TargetSHA: target.HeadSHA},
				task:       &corev1alpha1.Task{Spec: corev1alpha1.TaskSpec{Workspace: tc.workspace}},
				owner:      "orka-agents",
				repository: "orka",
			}
			if got := repositoryMonitorAskReadLabelledSource(reply); got != tc.want {
				t.Fatalf("repositoryMonitorAskReadLabelledSource() = %t, want %t", got, tc.want)
			}
		})
	}
}
